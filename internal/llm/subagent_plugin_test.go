package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/sandbox"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

type jobSession struct {
	scheduledSession
	resolve func(context.Context)
}

func (s *jobSession) Resolve(ctx context.Context, w modelservice.Workload, _ modelservice.Scope) (modelservice.Target, error) {
	if s.resolve != nil {
		s.resolve(ctx)
	}
	if w != modelservice.WorkloadSubagent {
		return modelservice.Target{}, errors.New("wrong workload")
	}
	return modelservice.Target{UpstreamModel: "fixture-model", Capabilities: []string{"text", "tools"}}, nil
}

type jobSandbox struct {
	recordingSandbox
	wait func(context.Context)
}

func (s *jobSandbox) Exec(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	if s.wait != nil {
		s.wait(ctx)
	}
	return s.recordingSandbox.Exec(ctx, req)
}

type jobCommand struct {
	fakeCommandTool
	wait func(context.Context)
}

func (c *jobCommand) ExecuteContext(ctx context.Context, _ string) (string, error) {
	c.wait(ctx)
	return "late result", nil
}

func TestDispatchSubagentsRetiresWithPlugin(t *testing.T) {
	for _, id := range []string{AgentPluginID, "fixture-model"} {
		for _, stage := range []string{"queued", "review", "delivery", "probe", "tool"} {
			t.Run(id+"/"+stage, func(t *testing.T) { testRetireSubagents(t, id, stage) })
		}
	}
}

func testRetireSubagents(t *testing.T, id, stage string) {
	entered := make(chan context.Context, 4)
	cleaning, release := make(chan struct{}, 4), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	wait := func(ctx context.Context) {
		entered <- ctx
		select {
		case <-ctx.Done():
			cleaning <- struct{}{}
			<-release
		case <-release:
		}
	}
	var calls, delivered atomic.Int32
	var recovered atomic.Bool
	model := new(jobSession)
	model.chat = func(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
		caller, ok := pluginlife.ServiceCallerFromContext(ctx)
		if !ok || caller.ConsumerID != AgentPluginID || req.Model != "fixture-model" {
			t.Error("subagent used an unrelated model binding")
		}
		calls.Add(1)
		if !recovered.Load() {
			switch stage {
			case "queued":
				wait(ctx)
			case "tool":
				return toolCallResponse("fixture-call", subagent.ToolExecuteCommand, `{"command":"fixture"}`), nil
			}
		}
		return textResponse("reviewed result"), nil
	}
	controller := security.NewController(t.TempDir())
	if stage == "review" {
		controller.SetMode(security.ControlModeAggressive)
		controller.SetClassifier(&mockGateClassifier{fn: func(ctx context.Context, input security.ClassificationInput) (security.ClassificationResult, error) {
			if !recovered.Load() && input.Stage == security.StageToolResult {
				wait(ctx)
			}
			return security.ClassificationResult{RiskLevel: security.RiskLevelNone}, nil
		}})
	}
	scope, graph, current := registerJobEngine(t, model, controller)
	e := current()
	box := new(jobSandbox)
	if stage == "probe" {
		box.wait = wait
	}
	e.SandboxBackend = box
	e.ToolRegistry = map[string]ToolExecutor{subagent.ToolExecuteCommand: &jobCommand{wait: wait}}
	run := RunContext{ActorPlatform: "fixture", ActorUserID: "sender", SessionID: "fixture-session"}
	run.SubagentCompletion = func(ctx context.Context, _ SubagentTicket, _ SubagentReport, _ *BillingRunState) {
		if stage == "delivery" {
			wait(ctx)
		}
		if ctx.Err() == nil {
			delivered.Add(1)
		}
	}
	parent, interrupt := context.WithCancel(WithRunContext(t.Context(), run))
	defer interrupt()
	tasks, running, wantCalls := dispatchTasks("A"), 1, 1
	if stage == "queued" {
		tasks, running, wantCalls = dispatchTasks("A", "B", "C", "D"), subagentDispatchWorkers, subagentDispatchWorkers
	} else if stage == "probe" {
		wantCalls = 0
	}
	dispatchAndReceiveTickets(t, e, parent, tasks)
	interrupt()
	for range running {
		if ctx := receiveInjection(t, entered); ctx.Err() != nil {
			t.Fatal("origin interruption canceled accepted work")
		}
	}
	disabled := make(chan error, 1)
	go func() { disabled <- graph.Disable(id) }()
	for range running {
		select {
		case <-cleaning:
		case err := <-disabled:
			t.Fatalf("disable returned before worker saw cancellation: %v", err)
		case <-time.After(2 * time.Second):
			t.Fatal("worker missed cancellation")
		}
	}
	select {
	case err := <-disabled:
		t.Fatalf("disable returned before cleanup finished: %v", err)
	case <-time.After(35 * time.Millisecond):
	}
	resume()
	if err := receiveInjection(t, disabled); err != nil {
		t.Fatal(err)
	}
	e.subagentJobs.mu.Lock()
	pending, workers := e.subagentJobs.pending, len(e.subagentJobs.workers)
	e.subagentJobs.mu.Unlock()
	e.sandboxSessions.mu.Lock()
	boxes := len(e.sandboxSessions.sessions)
	e.sandboxSessions.mu.Unlock()
	if scope.Lifetime().Err() != nil || pending != 0 || workers != 0 || boxes != 0 || delivered.Load() != 0 || int(calls.Load()) != wantCalls {
		t.Fatalf("after disable: pending=%d workers=%d sandboxes=%d deliveries=%d calls=%d", pending, workers, boxes, delivered.Load(), calls.Load())
	}
	if id != AgentPluginID {
		if status, ok := graph.Status(AgentPluginID); !ok || status.State != pluginlife.Waiting {
			t.Fatalf("missing dependency: %+v", status)
		}
	}
	recovered.Store(true)
	if err := graph.Enable(t.Context(), id); err != nil || current() == e {
		t.Fatalf("did not activate a fresh generation: %v", err)
	}
	ctx := WithRunContext(t.Context(), run)
	if tickets, err := e.DispatchSubagents(ctx, tasks); !errors.Is(err, context.Canceled) || len(tickets) != 0 {
		t.Fatalf("stale dispatcher: %v %v", tickets, err)
	}
	if _, err := e.RunSubagent(ctx, subagent.Coder, tasks[0].SubagentTask); !errors.Is(err, context.Canceled) {
		t.Fatalf("stale runner: %v", err)
	}
	reports := make(chan SubagentReport, 1)
	run.SubagentCompletion = func(_ context.Context, _ SubagentTicket, report SubagentReport, _ *BillingRunState) {
		reports <- report
	}
	fresh := current()
	dispatchAndReceiveTickets(t, fresh, WithRunContext(t.Context(), run), dispatchTasks("new"))
	if report := receiveInjection(t, reports); report.Status != SubagentStatusOK || report.Report != "reviewed result" || int(calls.Load()) != wantCalls+1 {
		t.Fatalf("new generation: %+v calls=%d", report, calls.Load())
	}
	waitDispatched(t, fresh)
}

func registerJobEngine(t *testing.T, model *jobSession, controller *security.Controller) (*runtimescope.Scope, *pluginlife.Manager, func() *Engine) {
	t.Helper()
	scope := runtimescope.New(nil, nil, nil)
	scope.SetInstanceID("fixture")
	graph := pluginlife.New(scope.Lifetime(), nil)
	t.Cleanup(func() { scope.Cancel(); _ = graph.Close(); scope.Wait() })
	if err := graph.Register(t.Context(), pluginlife.Definition{ID: "fixture-model", Version: "test", Source: pluginlife.Native, ProvidesServices: []string{modelservice.Name}, Activate: func(_ context.Context, run *pluginlife.Run) error {
		return modelservice.Provide(run, func(context.Context) (modelservice.Session, error) { return model, nil })
	}}, true); err != nil {
		t.Fatal(err)
	}
	return scope, graph, registerReviewEngine(t, graph, AgentPlugin{Scope: scope, Security: controller})
}

func TestSubagentRetiresDuringSelection(t *testing.T) {
	for _, mode := range []string{"route", "dispatch", "direct"} {
		t.Run(mode, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			model := new(jobSession)
			model.resolve = func(ctx context.Context) { close(entered); <-ctx.Done(); <-release }
			model.chat = func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
				t.Error("retired selection started a model request")
				return nil, context.Canceled
			}
			_, graph, current := registerJobEngine(t, model, security.NewController(t.TempDir()))
			e := current()
			run := RunContext{SubagentCompletion: func(context.Context, SubagentTicket, SubagentReport, *BillingRunState) { t.Error("late report") }}
			ctx := WithRunContext(t.Context(), run)
			result := make(chan error, 1)
			go func() {
				switch mode {
				case "route":
					result <- e.SubagentRouteError(run)
				case "dispatch":
					tickets, err := e.DispatchSubagents(ctx, dispatchTasks("task"))
					if len(tickets) != 0 {
						t.Error("admitted retired batch")
					}
					result <- err
				case "direct":
					_, err := e.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "task"})
					result <- err
				}
			}()
			receiveInjection(t, entered)
			disabled := make(chan error, 1)
			go func() { disabled <- graph.Disable(AgentPluginID) }()
			if err := receiveInjection(t, result); !errors.Is(err, context.Canceled) {
				t.Fatalf("selection: %v", err)
			}
			resume()
			if err := receiveInjection(t, disabled); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSubagentRetirementWaitsForWorker(t *testing.T) {
	for _, mode := range []string{"settlement", "adapter", "sandbox release"} {
		t.Run(mode, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			model := new(jobSession)
			model.chat = func(context.Context, core.ChatRequest) (*core.ChatResponse, error) { return textResponse("done"), nil }
			_, graph, current := registerJobEngine(t, model, security.NewController(t.TempDir()))
			e := current()
			run := RunContext{ActorPlatform: "fixture", ActorUserID: "actor", SessionID: "fixture"}
			var ledger *forwardLedger
			var releases atomic.Int32
			releaseCanceled := make(chan struct{})
			switch mode {
			case "settlement":
				ledger = trackForward(t, e, func(int32) { close(entered); <-release })
				run.Billing = ledger.state
			case "adapter":
				e.SubagentProvider = injectionProvider(func(ctx context.Context, _ core.ChatRequest) (*core.ChatResponse, error) {
					close(entered)
					<-ctx.Done()
					<-release
					return nil, ctx.Err()
				})
			case "sandbox release":
				e.SandboxBackend = sandboxReleaseFixture{release: func(ctx context.Context, id string) error {
					if id != run.SessionID {
						t.Errorf("unexpected release %q", id)
						return nil
					}
					releases.Add(1)
					close(entered)
					select {
					case <-ctx.Done():
						close(releaseCanceled)
					case <-release:
						t.Error("release missed retirement")
						return nil
					}
					<-release
					return ctx.Err()
				}}
				for id, delay := range map[string]time.Duration{run.SessionID: 0, "idle": time.Hour} {
					use := e.ReserveSandboxSession(id)
					e.TrackSandboxImport(id, sandbox.BindDestination(e.SandboxBackend), delay)
					use.Done()
				}
			}
			if mode != "sandbox release" {
				parent, interrupt := context.WithCancel(WithRunContext(t.Context(), run))
				defer interrupt()
				returned := make(chan error, 1)
				go func() { _, err := e.RunSubagent(parent, subagent.Coder, SubagentTask{Task: "task"}); returned <- err }()
				receiveInjection(t, entered)
				interrupt()
				if err := receiveInjection(t, returned); !errors.Is(err, context.Canceled) {
					t.Fatalf("interrupt: %v", err)
				}
			} else {
				receiveInjection(t, entered)
			}
			disabled := make(chan error, 1)
			go func() { disabled <- graph.Disable(AgentPluginID) }()
			receiveInjection(t, e.agentRun.Context().Done())
			if mode == "sandbox release" {
				receiveInjection(t, releaseCanceled)
			}
			select {
			case err := <-disabled:
				t.Fatalf("returned before worker finished: %v", err)
			case <-time.After(40 * time.Millisecond):
			}
			resume()
			if err := receiveInjection(t, disabled); err != nil {
				t.Fatal(err)
			}
			if ledger != nil && (ledger.commits.Load() != 1 || ledger.releases.Load() != 0 || ledger.state.Usage().TotalTokens != 15 || ledger.state.Receipt().IterationsBilled != 1) {
				t.Fatal("lost or duplicated settlement")
			}
			if mode == "sandbox release" {
				stale := e.ReserveSandboxSession("idle")
				defer stale.Done()
				if stale.Wait(t.Context()) || releases.Load() != 1 || len(e.sandboxSessions.sessions) != 0 {
					t.Fatal("retired generation retained a timer or a session")
				}
			}
		})
	}
}

func TestSubagentRetirementReleasesReservation(t *testing.T) {
	for _, stage := range []string{"reserving", "prepared"} {
		t.Run(stage, func(t *testing.T) {
			model := new(jobSession)
			model.chat = func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
				t.Error("a retired reservation reached the model")
				return nil, context.Canceled
			}
			_, graph, current := registerJobEngine(t, model, security.NewController(t.TempDir()))
			e := current()
			reserving, releasing := make(chan struct{}), make(chan struct{})
			accept, finish := make(chan struct{}), make(chan struct{})
			allow := sync.OnceFunc(func() { close(accept) })
			done := sync.OnceFunc(func() { close(finish) })
			defer allow()
			defer done()
			var releases atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const path = "/v1/billing/llm/reservations"
				var result billing.LLMReservationResult
				switch r.URL.Path {
				case path:
					close(reserving)
					<-accept
					result.Decision, result.ReservationID = billing.DecisionReserved, "fixture"
				case path + "/fixture/release":
					if releases.Add(1) == 1 {
						close(releasing)
					}
					<-finish
					result.Status = billing.StatusReleased
				default:
					t.Errorf("unexpected billing request %s", r.URL.Path)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": result})
			}))
			t.Cleanup(server.Close)
			e.BillingClient = billing.NewClient(server.URL, "fixture", 5*time.Second)
			e.BillingConfig = billing.Config{Enabled: true, Timeout: 5 * time.Second}
			state := &BillingRunState{Platform: "fixture", ExternalID: "sender", TaskID: "task", BillingActive: true}
			returned := make(chan error, 1)
			if stage == "reserving" {
				run := RunContext{ActorPlatform: "fixture", ActorUserID: "sender", SessionID: "fixture", Billing: state}
				go func() {
					_, err := e.RunSubagent(WithRunContext(t.Context(), run), subagent.Coder, SubagentTask{Task: "task"})
					returned <- err
				}()
				receiveInjection(t, reserving)
			} else {
				allow()
				call, err := e.Billing().Prepare(t.Context(), state, e.SubagentProvider, core.ChatRequest{}, "fixture")
				if err != nil {
					t.Fatal(err)
				}
				defer call.Cancel()
			}
			disabled := make(chan error, 1)
			go func() { disabled <- graph.Disable(AgentPluginID) }()
			if stage == "reserving" {
				if err := receiveInjection(t, returned); !errors.Is(err, context.Canceled) {
					t.Fatalf("during reservation: %v", err)
				}
				allow()
			}
			receiveInjection(t, releasing)
			select {
			case err := <-disabled:
				t.Fatalf("retired with a live hold: %v", err)
			case <-time.After(35 * time.Millisecond):
			}
			done()
			if err := receiveInjection(t, disabled); err != nil {
				t.Fatal(err)
			}
			if releases.Load() != 1 || state.Usage().TotalTokens != 0 || state.Receipt().IterationsBilled != 0 {
				t.Fatal("reservation was not released exactly once")
			}
		})
	}
}

func TestAgentBillingRetiresAdmissionGuard(t *testing.T) {
	for _, stage := range []string{"reserve", "dispatch"} {
		t.Run(stage, func(t *testing.T) {
			_, graph, current := registerJobEngine(t, new(jobSession), security.NewController(t.TempDir()))
			e := current()
			ledger := trackForward(t, e, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			entered, release := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			adapter := injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
				t.Error("canceled admission reached the model")
				return nil, context.Canceled
			})
			result := make(chan error, 1)
			go func() {
				call, err := e.Billing().PrepareWithAccess(ctx, ledger.state, adapter, core.ChatRequest{}, "fixture", func(context.Context) error {
					if stage == "reserve" || ledger.holds.Load() != 0 {
						close(entered)
						<-release
					}
					return nil
				})
				if err == nil {
					_, err, _ = call.Chat(nil)
				}
				result <- err
			}()
			receiveInjection(t, entered)
			cancel()
			if err := receiveInjection(t, result); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			wait, stop := context.WithTimeout(t.Context(), time.Second)
			defer stop()
			if !ledger.state.Wait(wait) || ledger.holds.Load() != ledger.releases.Load() || ledger.commits.Load() != 0 {
				t.Fatal("canceled guard still owns the ledger")
			}
			disabled := make(chan error, 1)
			go func() { disabled <- graph.Disable(AgentPluginID) }()
			receiveInjection(t, e.agentRun.Context().Done())
			select {
			case <-disabled:
				t.Fatal("retired before canceled guard exited")
			case <-time.After(40 * time.Millisecond):
			}
			resume()
			if err := receiveInjection(t, disabled); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAgentBillingRetiresFinalGuard(t *testing.T) {
	for _, mode := range []string{"free", "billed", "handoff"} {
		t.Run(mode, func(t *testing.T) {
			_, graph, current := registerJobEngine(t, new(jobSession), security.NewController(t.TempDir()))
			e := current()
			var state *BillingRunState
			var ledger *forwardLedger
			if mode != "free" {
				ledger = trackForward(t, e, nil)
				state = ledger.state
			}
			var called atomic.Bool
			adapter := injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
				called.Store(true)
				return textResponse("draft"), nil
			})
			entered, release := make(chan context.Context, 1), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			access := func(ctx context.Context) error {
				if called.Load() {
					entered <- ctx
					<-release
				}
				return nil
			}
			var interrupted func(context.Context) bool
			if mode == "handoff" {
				access = nil
				var checks atomic.Int32
				interrupted = func(ctx context.Context) bool {
					if called.Load() && checks.Add(1) == 2 {
						entered <- ctx
						<-release
					}
					return false
				}
			}
			call, err := e.Billing().PrepareWithAccess(t.Context(), state, adapter, core.ChatRequest{}, "fixture", access)
			if err != nil {
				t.Fatal(err)
			}
			defer call.Cancel()
			result := make(chan error, 1)
			go func() {
				out, err, _ := call.Chat(interrupted)
				if out != nil {
					t.Error("retired guard released a draft")
				}
				result <- err
			}()
			guard := receiveInjection(t, entered)
			disabled := make(chan error, 1)
			go func() { disabled <- graph.Disable(AgentPluginID) }()
			select {
			case <-guard.Done():
			case err := <-disabled:
				t.Fatalf("retired before the final guard exited: %v", err)
			case <-time.After(time.Second):
				t.Fatal("guard did not receive cancellation")
			}
			if err := receiveInjection(t, result); !errors.Is(err, pluginlife.ErrRetired) && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			wait, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if ledger != nil && (!state.Wait(wait) || ledger.commits.Load() != 1 || ledger.releases.Load() != 0 || state.Usage().TotalTokens != 15) {
				t.Fatal("receipt ownership outlived settlement")
			}
			select {
			case <-disabled:
				t.Fatal("final guard was not drained")
			case <-time.After(40 * time.Millisecond):
			}
			resume()
			if err := receiveInjection(t, disabled); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAgentBillingRetiresActiveAdapter(t *testing.T) {
	_, graph, current := registerJobEngine(t, new(jobSession), security.NewController(t.TempDir()))
	e := current()
	entered := make(chan struct{})
	adapter := injectionProvider(func(ctx context.Context, _ core.ChatRequest) (*core.ChatResponse, error) {
		close(entered)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	// A native caller may supply its own context without the dialogue wrapper.
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	call, err := e.Billing().Prepare(parent, nil, adapter, core.ChatRequest{}, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer call.Cancel()
	result := make(chan error, 1)
	go func() { _, err, _ := call.Chat(nil); result <- err }()
	receiveInjection(t, entered)
	disabled := make(chan error, 1)
	go func() { disabled <- graph.Disable(AgentPluginID) }()
	receiveInjection(t, e.agentRun.Context().Done())
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) && !errors.Is(err, pluginlife.ErrRetired) {
			t.Fatalf("late response: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("adapter did not receive cancellation from its owning run")
	}
	if err := receiveInjection(t, disabled); err != nil {
		t.Fatal(err)
	}
	if parent.Err() != nil {
		t.Fatal("retirement canceled caller context")
	}
}
