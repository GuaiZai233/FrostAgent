package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/memory"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

type dispatchedReport struct {
	ticket SubagentTicket
	report SubagentReport
	ledger *BillingRunState
}

func dispatchFixture(t *testing.T, provider core.LLMProvider) (*Engine, *SessionContext, RunContext, chan dispatchedReport) {
	t.Helper()
	scope := runtimescope.New(nil, nil, nil)
	managerScope := runtimescope.New(nil, nil, nil)
	manager := NewSessionManager(managerScope)
	session := manager.GetOrCreate("group:dispatch-fixture")
	engine := &Engine{Scope: scope, SessionManager: manager, SubagentProvider: provider, ModelName: "dispatch-fixture"}
	t.Cleanup(func() {
		scope.Cancel()
		managerScope.Cancel()
		scope.Wait()
		managerScope.Wait()
	})
	reports := make(chan dispatchedReport, subagentDispatchMaxPending)
	run := RunContext{
		SessionID: session.ID(), Epoch: session.Epoch(), Owner: "group:dispatch-fixture", OwnerType: memory.OwnerGroup,
		ActorPlatform: "onebot", ActorUserID: "fixture-sender", RouteScope: modelservice.Scope{Platform: "onebot", GroupID: "dispatch-fixture"},
		SubagentCompletion: func(_ context.Context, ticket SubagentTicket, report SubagentReport, ledger *BillingRunState) {
			reports <- dispatchedReport{ticket, report, ledger}
		},
	}
	return engine, session, run, reports
}

func dispatchTasks(texts ...string) []SubagentDispatchTask {
	tasks := make([]SubagentDispatchTask, len(texts))
	for i, text := range texts {
		tasks[i] = SubagentDispatchTask{Agent: subagent.Coder.Name, SubagentTask: SubagentTask{Task: text}}
	}
	return tasks
}

func dispatchAndReceiveTickets(t *testing.T, engine *Engine, ctx context.Context, tasks []SubagentDispatchTask) []SubagentTicket {
	t.Helper()
	type result struct {
		tickets []SubagentTicket
		err     error
	}
	ret := make(chan result, 1)
	go func() {
		tickets, err := engine.DispatchSubagents(ctx, tasks)
		ret <- result{tickets, err}
	}()
	got := receiveInjection(t, ret)
	if got.err != nil || len(got.tickets) != len(tasks) {
		t.Fatalf("dispatch returned %+v, want %d tickets", got, len(tasks))
	}
	return got.tickets
}

func waitDispatched(t *testing.T, engine *Engine) {
	t.Helper()
	done := make(chan struct{})
	go func() { engine.Scope.Wait(); close(done) }()
	receiveInjection(t, done)
}

func TestDispatchSubagentsCompletesOutOfOrderAfterOriginInterrupt(t *testing.T) {
	type privateContextKey struct{}
	started := make(chan string, 2)
	releaseA, releaseB := make(chan struct{}), make(chan struct{})
	provider := injectionProvider(func(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
		text := strings.TrimSpace(strings.TrimPrefix(injectionText(req), "任务："))
		started <- text
		run, _ := RunContextFromContext(ctx)
		if run.SessionID != "group:dispatch-fixture" || run.ActorUserID != "fixture-sender" || run.OwnerType != memory.OwnerGroup || run.RouteScope.GroupID != "dispatch-fixture" || run.Epoch == 0 {
			t.Errorf("lost trusted child identity: session=%q actor=%q owner=%q route=%+v epoch=%d", run.SessionID, run.ActorUserID, run.OwnerType, run.RouteScope, run.Epoch)
		}
		if run.Turn != nil || run.Context != nil || run.SkillState != nil || run.SendHook != nil || run.PlatformActionHook != nil || run.RefreshPrompt != nil || run.CanReplyToMessage != nil || run.SubagentCompletion != nil || run.ObservationScope != "" || ctx.Value(privateContextKey{}) != nil {
			t.Error("original turn authority or request-local values leaked into the child")
		}
		gate := releaseA
		if text == "B" {
			gate = releaseB
		}
		select {
		case <-gate:
			return textResponse(text + " result"), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	engine, session, run, reports := dispatchFixture(t, provider)
	first := session.ReserveSequenceTurn("sender", false, false)
	run.Turn = first
	parent, cancel := context.WithCancel(context.WithValue(context.Background(), privateContextKey{}, "parent-only"))
	defer cancel()
	run.Context = parent
	run.SendHook = func(string) error { t.Error("original send hook called"); return nil }
	run.PlatformActionHook = func(context.Context, string) (core.PlatformActionResult, error) {
		t.Error("original action hook called")
		return core.PlatformActionResult{}, nil
	}
	run.RefreshPrompt = func(context.Context) (PromptRefresh, error) { return PromptRefresh{}, nil }
	run.CanReplyToMessage = func(string) bool { return true }
	run.ObservationScope = "origin-only"
	tickets := dispatchAndReceiveTickets(t, engine, WithRunContext(parent, run), dispatchTasks("A", "B"))
	if tickets[0].TaskID == "" || tickets[0].TaskID == tickets[1].TaskID {
		t.Fatalf("bad tickets: %+v", tickets)
	}
	a, b := receiveInjection(t, started), receiveInjection(t, started)
	if a == b || (a != "A" && a != "B") || (b != "A" && b != "B") {
		t.Fatalf("unexpected provider inputs: %q, %q", a, b)
	}
	next := session.ReserveSequenceTurn("sender", true, false)
	if !first.Interrupted() {
		t.Fatal("original turn was not interrupted")
	}
	cancel()
	first.Done()
	next.Wait()
	next.Done()
	close(releaseB)
	gotB := receiveInjection(t, reports)
	close(releaseA)
	gotA := receiveInjection(t, reports)
	for i, got := range []dispatchedReport{gotA, gotB} {
		wantTicket := tickets[i]
		wantTicket.TaskLabel = string(rune('A' + i))
		if got.ticket != wantTicket || got.report.Agent != tickets[i].Agent || got.report.Status != SubagentStatusOK || got.report.RunID == "" || got.report.RunID == got.ticket.TaskID || got.report.Report != string(rune('A'+i))+" result" {
			t.Fatalf("wrong completion: %+v", got)
		}
	}
}

func TestDispatchSubagentsRejectsMissingCompletionAndInvalidBatches(t *testing.T) {
	var called atomic.Bool
	engine, _, run, _ := dispatchFixture(t, injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
		called.Store(true)
		return textResponse("not expected"), nil
	}))
	noHook := run
	noHook.SubagentCompletion = nil
	if tickets, err := engine.DispatchSubagents(WithRunContext(context.Background(), noHook), dispatchTasks("A")); !errors.Is(err, ErrSubagentCompletionUnavailable) || len(tickets) > 0 {
		t.Fatalf("missing completion accepted work: %+v, %v", tickets, err)
	}
	ctx := WithRunContext(context.Background(), run)
	if tickets, err := engine.DispatchSubagents(ctx, dispatchTasks("valid", "   ")); err == nil || len(tickets) > 0 {
		t.Fatalf("invalid batch was partially accepted: %+v, %v", tickets, err)
	}
	waitDispatched(t, engine)
	if called.Load() {
		t.Fatal("rejected dispatch called provider")
	}
}

func TestDispatchSubagentsBoundsWorkersAndOutstandingDeliveryAcrossBatches(t *testing.T) {
	started := make(chan struct{}, subagentDispatchMaxPending)
	startDelivery := make(chan struct{}, subagentDispatchMaxPending)
	runGate, deliveryGate := make(chan struct{}), make(chan struct{})
	var running, peak atomic.Int32
	engine, _, run, _ := dispatchFixture(t, injectionProvider(func(ctx context.Context, _ core.ChatRequest) (*core.ChatResponse, error) {
		curr := running.Add(1)
		defer running.Add(-1)
		for prev := peak.Load(); prev < curr && !peak.CompareAndSwap(prev, curr); prev = peak.Load() {
		}
		started <- struct{}{}
		select {
		case <-runGate:
			return textResponse("done"), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}))
	run.SubagentCompletion = func(ctx context.Context, _ SubagentTicket, _ SubagentReport, _ *BillingRunState) {
		startDelivery <- struct{}{}
		select {
		case <-deliveryGate:
		case <-ctx.Done():
		}
	}
	ctx := WithRunContext(context.Background(), run)
	for remaining := subagentDispatchMaxPending; remaining > 0; remaining -= subagentDispatchMaxBatch {
		tasks := make([]string, min(remaining, subagentDispatchMaxBatch))
		for i := range tasks {
			tasks[i] = fmt.Sprintf("job %d/%d", remaining, i)
		}
		dispatchAndReceiveTickets(t, engine, ctx, dispatchTasks(tasks...))
	}
	for range subagentDispatchWorkers {
		receiveInjection(t, started)
	}
	assertFull := func() {
		t.Helper()
		if got, err := engine.DispatchSubagents(ctx, dispatchTasks("excess")); !errors.Is(err, ErrSubagentQueueFull) || len(got) != 0 {
			t.Fatalf("queue overflow not rejected: %+v, %v", got, err)
		}
	}
	assertFull()
	close(runGate)
	// All tasks must reach delivery while earlier deliveries are blocked. A
	// callback holding a worker slot would stop the test at the worker cap.
	for range subagentDispatchMaxPending {
		receiveInjection(t, startDelivery)
	}
	if got := peak.Load(); got != subagentDispatchWorkers {
		t.Fatalf("peak workers = %d, want %d", got, subagentDispatchWorkers)
	}
	assertFull()
	close(deliveryGate)
	waitDispatched(t, engine)
	dispatchAndReceiveTickets(t, engine, ctx, dispatchTasks("after drain"))
	receiveInjection(t, startDelivery)
}

// delayedEngineCancel models the interval between parent shutdown and the
// queued job's cancellation callback. Hide the standard library's parent key
// so WithCancel subscribes through AfterFunc rather than bypassing the delay.
type delayedEngineCancel struct {
	context.Context
	subscribed chan struct{}
	release    chan struct{}
}

func (d delayedEngineCancel) Value(any) any { return nil }
func (d delayedEngineCancel) AfterFunc(f func()) func() bool {
	close(d.subscribed)
	return context.AfterFunc(d.Context, func() { <-d.release; f() })
}

func TestSubagentJobObservesShutdownBeforePropagation(t *testing.T) {
	for _, queued := range []bool{true, false} {
		t.Run(fmt.Sprintf("queued=%t", queued), func(t *testing.T) {
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			delayed := delayedEngineCancel{parent, make(chan struct{}), make(chan struct{})}
			defer close(delayed.release)
			var calls atomic.Int32
			e, _, run, reports := dispatchFixture(t, injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
				calls.Add(1)
				cancel()
				return textResponse("done"), nil
			}))
			workers := make(chan struct{}, 1)
			workers <- struct{}{}
			done := make(chan struct{})
			go func() {
				defer close(done)
				e.runSubagentJob(delayed, workers, detachedSubagentContext(run, "fixture"), subagentJob{def: subagent.Coder, task: SubagentTask{Task: "fixture"}}, run.SubagentCompletion)
			}()
			receiveInjection(t, delayed.subscribed)
			if queued {
				cancel()
			}
			<-workers
			receiveInjection(t, done)
			want := int32(1)
			if queued {
				want = 0
			}
			if calls.Load() != want || len(reports) != 0 {
				t.Fatalf("provider calls=%d, reports=%d", calls.Load(), len(reports))
			}
		})
	}
}

func TestDispatchSubagentsRevokesRunningAndQueuedWork(t *testing.T) {
	for _, reason := range []string{"shutdown", "reset", "connection", "delete"} {
		t.Run(reason, func(t *testing.T) {
			started := make(chan struct{}, subagentDispatchMaxPending)
			stopped := make(chan struct{}, subagentDispatchMaxPending)
			engine, session, run, reports := dispatchFixture(t, injectionProvider(func(ctx context.Context, _ core.ChatRequest) (*core.ChatResponse, error) {
				started <- struct{}{}
				<-ctx.Done()
				stopped <- struct{}{}
				return nil, ctx.Err()
			}))
			connection, closeConnection := context.WithCancel(context.Background())
			defer closeConnection()
			run.SubagentScope = connection
			ctx := WithRunContext(context.Background(), run)
			dispatchAndReceiveTickets(t, engine, ctx, dispatchTasks("A", "B", "C", "waiting"))
			for range subagentDispatchWorkers {
				receiveInjection(t, started)
			}
			switch reason {
			case "shutdown":
				engine.Scope.Cancel()
			case "reset":
				if err := session.ResetSession(nil); err != nil {
					t.Fatal(err)
				}
			case "connection":
				closeConnection()
			case "delete":
				engine.SessionManager.Delete(session.ID())
				if recreated := engine.SessionManager.GetOrCreate(session.ID()); recreated == session {
					t.Fatal("session was not replaced")
				}
			}
			for range subagentDispatchWorkers {
				receiveInjection(t, stopped)
			}
			waitDispatched(t, engine)
			if len(reports) > 0 || len(started) > 0 {
				t.Fatal("revoked queue started a new task or emitted a completion")
			}
			if reason != "delete" {
				if tickets, err := engine.DispatchSubagents(ctx, dispatchTasks("stale")); !errors.Is(err, context.Canceled) || len(tickets) > 0 {
					t.Fatalf("stale context admitted jobs: %+v, %v", tickets, err)
				}
			}
		})
	}
}

func TestDispatchSubagentsSuppressesCompletionAfterAccessRevoked(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	engine, _, run, reports := dispatchFixture(t, injectionProvider(func(ctx context.Context, _ core.ChatRequest) (*core.ChatResponse, error) {
		close(started)
		select {
		case <-release:
			return textResponse("do not deliver"), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}))
	engine.Security = security.NewController(t.TempDir())
	ctx := WithRunContext(context.Background(), run)
	dispatchAndReceiveTickets(t, engine, ctx, dispatchTasks("in flight"))
	receiveInjection(t, started)
	principal, err := runPrincipal(run)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Security.Lock(principal, "test"); err != nil {
		t.Fatal(err)
	}
	close(release)
	waitDispatched(t, engine)
	if len(reports) != 0 {
		t.Fatal("revoked run delivered a completion")
	}
}

func TestDispatchSubagentsDeliversTimedOutReport(t *testing.T) {
	engine, _, run, reports := dispatchFixture(t, injectionProvider(func(ctx context.Context, _ core.ChatRequest) (*core.ChatResponse, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}))
	engine.SubagentRunTimeout = 30 * time.Millisecond
	dispatchAndReceiveTickets(t, engine, WithRunContext(context.Background(), run), dispatchTasks("timeout"))
	got := receiveInjection(t, reports)
	if got.report.Status != SubagentStatusPartial || !strings.Contains(got.report.Report, "超时") {
		t.Fatalf("unexpected timeout report: %+v", got)
	}
}

func TestDispatchSubagentsSeparatesBillingAndPreservesResumeRunID(t *testing.T) {
	reservations := make(chan billing.LLMReserveRequest, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/v1/billing/llm/reservations":
			var request billing.LLMReserveRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("invalid reservation: %v", err)
			}
			reservations <- request
			_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{
				ReservationID: request.TaskID, Decision: billing.DecisionReserved, Status: billing.StatusReserved, BalanceMinor: 5000,
			}})
		case strings.HasSuffix(r.URL.Path, "/commit"):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{
				Status: billing.StatusCommitted, BalanceMinor: 4900,
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	provider := &scriptedSubagentProvider{reply: func(context.Context, int, core.ChatRequest) (*core.ChatResponse, error) {
		return textResponse("reviewed report"), nil
	}}
	engine, _, run, reports := dispatchFixture(t, provider)
	engine.BillingClient = billing.NewClient(server.URL, "fixture-token", 2*time.Second)
	engine.BillingConfig = billing.Config{Enabled: true, Timeout: 2 * time.Second, MaxOutputTokens: 256, SafetyMultiplier: 1.2}
	parent := &BillingRunState{Platform: "qq", ExternalID: "fixture-actor", TaskID: "parent", BillingActive: true, IterationsBilled: 7}
	parent.NextCall()
	run.Billing = parent
	ctx := WithRunContext(context.Background(), run)
	first := dispatchAndReceiveTickets(t, engine, ctx, dispatchTasks("start"))[0]
	firstReport := receiveInjection(t, reports)
	if !firstReport.report.Resumable || firstReport.report.RunID == "" || firstReport.report.RunID == first.TaskID {
		t.Fatalf("fresh run ID was not reported independently: %+v", firstReport)
	}
	tasks := dispatchTasks("continue")
	tasks[0].ResumeRunID = firstReport.report.RunID
	second := dispatchAndReceiveTickets(t, engine, ctx, tasks)[0]
	secondReport := receiveInjection(t, reports)
	if !secondReport.report.Resumable || secondReport.report.RunID != firstReport.report.RunID || second.TaskID == first.TaskID {
		t.Fatalf("unexpected resume identity: first=%+v second=%+v", firstReport, secondReport)
	}
	for _, got := range []dispatchedReport{firstReport, secondReport} {
		ledger := got.ledger
		reserved := receiveInjection(t, reservations)
		if ledger == nil || ledger == parent || ledger.TaskID != got.ticket.TaskID || reserved.TaskID != ledger.TaskID || reserved.CallID != "call_"+got.ticket.TaskID+"_0" || reserved.ExternalID != parent.ExternalID {
			t.Fatalf("incorrect child reservation or ledger: %+v, %+v", got, reserved)
		}
		if !ledger.Wait(ctx) || ledger.Usage().TotalTokens != 15 || ledger.Receipt().IterationsBilled != 1 {
			t.Fatalf("bad child settlement %v, %v", ledger.Usage(), ledger.Receipt())
		}
	}
	if firstReport.ledger == secondReport.ledger || parent.NextCall() != 1 || parent.Usage().TotalTokens != 0 || parent.Receipt().IterationsBilled != 7 {
		t.Fatal("children mutated or shared billing state")
	}
	if got := fmt.Sprint(provider.requestAt(1).Messages); !strings.Contains(got, "reviewed report") {
		t.Fatalf("resume missed the saved transcript: %s", got)
	}
}

func TestDispatchTempChatAndMockStayEphemeral(t *testing.T) {
	for _, temp := range []bool{false, true} {
		t.Run(fmt.Sprintf("temp=%t", temp), func(t *testing.T) {
			engine, _, run, reports := dispatchFixture(t, injectionProvider(func(ctx context.Context, _ core.ChatRequest) (*core.ChatResponse, error) {
				child, _ := RunContextFromContext(ctx)
				if temp && (child.TempChat == nil || !child.TempChat.NoMemory) || !temp && !child.Mock {
					t.Error("ephemeral mode was lost during dispatch")
				}
				return textResponse("ephemeral"), nil
			}))
			if temp {
				run.TempChat = &TempChat{NoMemory: true}
			} else {
				run.Mock = true
			}
			ctx := WithRunContext(context.Background(), run)
			dispatchAndReceiveTickets(t, engine, ctx, dispatchTasks("ephemeral"))
			got := receiveInjection(t, reports)
			if got.report.Status != SubagentStatusOK || got.report.Resumable {
				t.Fatalf("ephemeral job was not isolated: %+v", got)
			}
		})
	}
}
