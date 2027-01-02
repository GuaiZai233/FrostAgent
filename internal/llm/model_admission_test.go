package llm

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

type admissionSession struct {
	turnModelSession
	caps    []string
	capture func()
	resolve func(context.Context) error
	respond func(*core.ChatResponse)
	chatErr error
	last    atomic.Pointer[core.ChatRequest]
}

func (s *admissionSession) Resolve(ctx context.Context, w modelservice.Workload, scope modelservice.Scope) (modelservice.Target, error) {
	if s.resolve != nil {
		if err := s.resolve(ctx); err != nil {
			return modelservice.Target{}, err
		}
	}
	target, err := s.turnModelSession.Resolve(ctx, w, scope)
	if s.caps != nil {
		target.Capabilities = s.caps
	}
	return target, err
}

func (s *admissionSession) Chat(ctx context.Context, w modelservice.Workload, req core.ChatRequest, timeout time.Duration, emit func(context.Context, string) error) (*core.ChatResponse, error) {
	if target, ok := modelservice.ResolvedChatTarget(ctx); !ok || target.UpstreamModel != s.model {
		return nil, errors.New("missing verified target")
	}
	s.last.Store(&req)
	out, err := s.turnModelSession.Chat(ctx, w, req, timeout, emit)
	if err == nil {
		out.Usage = &core.Usage{PromptTokens: 2, CompletionTokens: 1, TotalTokens: 3}
		if s.respond != nil {
			s.respond(out)
		}
		if s.chatErr != nil {
			return nil, s.chatErr
		}
	}
	return out, err
}

func admissionModels(t *testing.T, s *admissionSession) (*modelservice.Client, *pluginlife.Manager) {
	t.Helper()
	s.model = "fixture-model"
	life := pluginlife.New(t.Context(), nil)
	t.Cleanup(func() { _ = life.Close() })
	client := new(modelservice.Client)
	provider := pluginlife.Definition{ID: "fixture-provider", Version: "test", Source: pluginlife.Native, ProvidesServices: []string{modelservice.Name},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			return modelservice.Provide(run, func(context.Context) (modelservice.Session, error) {
				if s.capture != nil {
					s.capture()
				}
				return s, nil
			})
		},
	}
	for _, def := range []pluginlife.Definition{provider, modelservice.LegacyConsumer("test", client)} {
		if err := life.Register(t.Context(), def, true); err != nil {
			t.Fatal(err)
		}
	}
	return client, life
}

func TestModelAdmissionBeforeReservation(t *testing.T) {
	for _, mode := range []string{"dialogue", "subagent"} {
		t.Run(mode, func(t *testing.T) {
			var resolutions atomic.Int32
			s := &admissionSession{resolve: func(context.Context) error {
				if resolutions.Add(1) == 2 {
					return modelservice.ErrTemporary
				}
				return nil
			}}
			models, _ := admissionModels(t, s)
			e, _ := newSubagentTestEngine(models.Subagent(), nil)
			e.Models, e.Provider = models, models.Dialogue(time.Second)
			run := RunContext{SessionID: "fixture-session", ActorUserID: "fixture-actor"}
			if mode == "dialogue" {
				out := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "hello"}}, run)
				if !out.LLMFailed || !errors.Is(out.Error, modelservice.ErrTemporary) || strings.Contains(out.Content, "计费") {
					t.Errorf("wrong model error: %+v", out)
				}
			} else {
				out, err := e.RunSubagent(WithRunContext(t.Context(), run), subagent.Coder, SubagentTask{Task: "hello"})
				if err != nil || out.Status != SubagentStatusFailed || !strings.Contains(out.Report, "子Agent模型调用失败") {
					t.Errorf("wrong subagent model error: %+v %v", out, err)
				}
			}
			if resolutions.Load() != 2 || s.calls.Load() != 0 {
				t.Fatalf("resolutions=%d calls=%d", resolutions.Load(), s.calls.Load())
			}
		})
	}
}

func TestModelAdmissionForward(t *testing.T) {
	for _, mode := range []string{"chat", "stream", "invalid", "denied"} {
		t.Run(mode, func(t *testing.T) {
			s := new(admissionSession)
			models, _ := admissionModels(t, s)
			ctx := models.WithSnapshot(t.Context(), models.Snapshot(t.Context()))
			model := models.Dialogue(time.Second)
			var checks atomic.Int32
			var admission agentservice.ModelAdmission
			forward := injectionProvider(func(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
				if mode == "invalid" {
					req.MaxTokens++
				}
				if mode == "stream" {
					return model.Stream(ctx, req, func(context.Context, string) error { return nil })
				}
				return model.Chat(ctx, req)
			})
			access := func(context.Context) error {
				if checks.Add(1) == 2 && mode == "denied" {
					return security.ErrLocked
				}
				return nil
			}
			call, err := (&Engine{}).Billing().PrepareWithAccess(ctx, nil, forward, core.ChatRequest{Model: s.model}, "fixture", access)
			if err != nil {
				t.Fatal(err)
			}
			out, err, _ := call.ChatWithAdmission(nil, &admission)
			admitted := admission.Close()
			ok := mode == "chat" || mode == "stream"
			if ok && (err != nil || out == nil || !admitted || s.calls.Load() != 1) || !ok && (err == nil || out != nil || admitted || s.calls.Load() != 0) {
				t.Fatalf("forward: admitted=%t model calls=%d err=%v", admitted, s.calls.Load(), err)
			}
		})
	}
}

func TestModelAdmissionGuardPanicDoesNotRetireProvider(t *testing.T) {
	s := new(admissionSession)
	models, _ := admissionModels(t, s)
	snapshot := models.Snapshot(t.Context())
	ctx := models.WithSnapshot(t.Context(), snapshot)
	meter := (&Engine{}).Billing()
	for _, guard := range []func(context.Context) error{
		func(context.Context) error { panic("caller guard") }, nil,
	} {
		call, err := meter.PrepareWithAccess(ctx, nil, models.Dialogue(time.Second), core.ChatRequest{Model: s.model}, "fixture", guard)
		if err != nil {
			t.Fatal(err)
		}
		out, err, _ := call.Chat(nil)
		if guard != nil {
			if err == nil || out != nil || s.calls.Load() != 0 || !snapshot.Available() {
				t.Fatalf("guard failure reached the provider: err=%v calls=%d active=%v", err, s.calls.Load(), snapshot.Available())
			}
		} else if err != nil || out == nil || s.calls.Load() != 1 {
			t.Fatalf("subsequent request failed: err=%v calls=%d", err, s.calls.Load())
		}
	}
}

func TestModelAdmissionAfterReservation(t *testing.T) {
	for _, mode := range []string{"dialogue lock", "subagent lock", "resume failed resolve", "retire during balance", "wrapped replay",
		"direct lock", "direct resume", "lock during balance", "cancel during balance", "wrapped lock", "wrapped resume failed resolve",
		"wrapped resume retired", "wrapped resume changed limit", "wrapped resume canceled"} {
		t.Run(mode, func(t *testing.T) {
			var reserved, commits, releases atomic.Int32
			releasing, finishRelease := make(chan struct{}), make(chan struct{})
			unblockRelease := sync.OnceFunc(func() { close(finishRelease) })
			started, proceed := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(proceed) })
			pause := sync.OnceFunc(func() { close(started); <-proceed })
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const base = "/v1/billing/llm/reservations"
				var result billing.LLMReservationResult
				switch r.URL.Path {
				case base:
					reserved.Add(1)
					if mode == "direct lock" {
						pause()
					}
					result.Decision, result.ReservationID = billing.DecisionReserved, "hold"
				case base + "/hold/commit":
					commits.Add(1)
				case base + "/hold/release":
					if releases.Add(1) == 1 && (mode == "subagent lock" || mode == "direct lock") {
						close(releasing)
						<-finishRelease
					}
				case "/v1/balance":
					if strings.HasSuffix(mode, " during balance") {
						pause()
					}
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": result})
			}))
			defer server.Close()
			defer unblockRelease()
			defer resume()
			var failNext atomic.Bool
			s := &admissionSession{resolve: func(context.Context) error {
				if reserved.Load() > 0 && strings.HasSuffix(mode, " lock") {
					pause()
				}
				if reserved.Load() == 2 && failNext.CompareAndSwap(true, false) {
					return modelservice.ErrTemporary
				}
				return nil
			}}
			models, life := admissionModels(t, s)
			e, _ := newSubagentTestEngine(models.Provider(modelservice.WorkloadSubagent, 5*time.Second), nil)
			e.Models, e.Provider = models, models.Dialogue(5*time.Second)
			if strings.HasPrefix(mode, "direct ") {
				e.SubagentProvider = injectionProvider(func(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
					s.calls.Add(1)
					s.last.Store(&req)
					out := textResponse(s.model)
					out.Usage = &core.Usage{PromptTokens: 2, CompletionTokens: 1, TotalTokens: 3}
					return out, nil
				})
			}
			if mode == "wrapped lock" {
				model := e.Provider
				e.Provider = injectionProvider(model.Chat)
			}
			e.Security = security.NewController(t.TempDir())
			e.BillingClient = billing.NewClient(server.URL, "fixture", 5*time.Second)
			e.BillingConfig = billing.Config{Enabled: true, Timeout: 5 * time.Second}
			state := &BillingRunState{Platform: "fixture", ExternalID: "fixture-actor", TaskID: "chain", BillingActive: true}
			run := RunContext{SessionID: "fixture-session", ActorPlatform: state.Platform, ActorUserID: state.ExternalID, Billing: state}
			ctx := WithRunContext(t.Context(), run)
			child := func(task, id string) SubagentReport {
				report, err := e.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: task, ResumeRunID: id})
				if err != nil {
					t.Error(err)
				}
				return report
			}
			lock := func() {
				receiveInjection(t, started)
				if err := e.Security.Access.Lock(runActor(run), "locked during resolve"); err != nil {
					t.Fatal(err)
				}
				resume()
			}
			var wantCalls, wantReleases int32
			switch mode {
			case "resume failed resolve", "wrapped resume failed resolve", "wrapped resume retired", "wrapped resume changed limit", "wrapped resume canceled":
				if strings.HasPrefix(mode, "wrapped ") {
					provider := e.SubagentProvider
					e.SubagentProvider = injectionProvider(func(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
						if reserved.Load() == 2 {
							switch mode {
							case "wrapped resume retired":
								if err := life.Disable("fixture-provider"); err != nil {
									t.Error(err)
								}
								if err := life.Enable(ctx, "fixture-provider"); err != nil {
									t.Error(err)
								}
							case "wrapped resume canceled":
								pause()
							case "wrapped resume changed limit":
								req.MaxTokens++
							}
						}
						return provider.Chat(ctx, req)
					})
				}
				first := child("original task", "")
				if !first.Resumable || first.Status != SubagentStatusOK {
					t.Fatalf("initial task failed: %+v", first)
				}
				failNext.Store(strings.HasSuffix(mode, "failed resolve"))
				if mode == "wrapped resume canceled" {
					parent, cancel := context.WithCancel(ctx)
					defer cancel()
					done := make(chan error, 1)
					go func() {
						_, err := e.RunSubagent(parent, subagent.Coder, SubagentTask{Task: "never forwarded", ResumeRunID: first.RunID})
						done <- err
					}()
					receiveInjection(t, started)
					cancel()
					if err := receiveInjection(t, done); !errors.Is(err, context.Canceled) {
						t.Fatal(err)
					}
					resume()
					wait, stop := context.WithTimeout(t.Context(), 2*time.Second)
					defer stop()
					if !state.Wait(wait) || releases.Load() != 1 || s.calls.Load() != 1 {
						t.Fatal("canceled forward did not release its hold")
					}
				} else {
					failed := child("never forwarded", first.RunID)
					if failed.Status != SubagentStatusFailed || !failed.Resumable || s.calls.Load() != 1 {
						t.Fatalf("failed resume: %+v", failed)
					}
				}
				next := child("new instruction", first.RunID)
				msgs := s.last.Load().Messages
				if next.Status != SubagentStatusOK || !transcriptContains(msgs, "new instruction") || !transcriptContains(msgs, "original task") || transcriptContains(msgs, "never forwarded") {
					t.Error("failed resolve changed the original checkpoint")
				}
				wantCalls, wantReleases = 2, 1
			case "direct resume":
				first := child("original task", "")
				second := child("intermediate instruction", first.RunID)
				third := child("new instruction", first.RunID)
				if !first.Resumable || !second.Resumable || third.Status != SubagentStatusOK || s.last.Load() == nil {
					t.Fatalf("resume failed: %+v %+v %+v", first, second, third)
				}
				for _, text := range []string{"original task", "intermediate instruction", "new instruction"} {
					if !transcriptContains(s.last.Load().Messages, text) {
						t.Errorf("lost %q from successful resume", text)
					}
				}
				wantCalls = 3
			case "subagent lock", "direct lock":
				done := make(chan SubagentReport, 1)
				go func() { done <- child("task", "") }()
				lock()
				receiveInjection(t, releasing)
				if out := receiveInjection(t, done); out.Status != SubagentStatusFailed || out.TotalTokens != 0 || out.Report == s.model {
					t.Errorf("subagent did not respect lock: %+v", out)
				}
				unblockRelease()
				wantReleases = 1
			case "wrapped replay":
				model := models.Dialogue(time.Second)
				e.Provider = injectionProvider(func(ctx context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
					changed := req
					changed.BoundedOutput, changed.MaxTokens = true, 8192
					if _, err := model.Chat(ctx, changed); !errors.Is(err, pluginlife.ErrRetired) {
						t.Errorf("changed the reserved output limit: %v", err)
					}
					resp, err := model.Stream(ctx, req, func(context.Context, string) error { return nil })
					if _, replayErr := model.Chat(ctx, req); replayErr == nil {
						t.Error("replayed stream reservation")
					}
					return resp, err
				})
				out := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "hello"}}, run)
				if out.Error != nil || out.Content != s.model {
					t.Fatalf("first call lost: %+v", out)
				}
				wantCalls = 1
			default:
				session := e.SessionManager.GetOrCreate(run.SessionID)
				turn := session.ReserveSequenceTurn(run.ActorUserID, true, false)
				turn.Wait()
				defer turn.Done()
				run.Turn, run.Epoch = turn, turn.Epoch()
				messages, _, _ := session.PrepareTurnMessages(turn, "hello", "hello", state)
				done := make(chan AgentRunResult, 1)
				go func() { done <- e.RunMessagesWithContext(messages, run) }()
				if mode == "dialogue lock" || mode == "wrapped lock" {
					lock()
					wantReleases = 1
				} else {
					receiveInjection(t, started)
					switch mode {
					case "cancel during balance":
						next := session.ReserveSequenceTurn(run.ActorUserID, true, false)
						defer next.Done()
					case "lock during balance":
						if err := e.Security.Access.Lock(runActor(run), "locked during refresh"); err != nil {
							t.Fatal(err)
						}
					default:
						if err := life.Disable("fixture-provider"); err != nil {
							t.Fatal(err)
						}
					}
					resume()
					wantCalls = 1
				}
				out := receiveInjection(t, done)
				if !out.Silent || out.Content != "" || out.finalMessage != nil || out.Error == nil || mode != "cancel during balance" && out.Usage.TotalTokens != int(wantCalls)*3 {
					t.Errorf("invalidated reply: %+v", out)
				}
				for _, msg := range out.Transcript {
					if msg.Role == "assistant" || msg.ProviderState != nil {
						t.Error("retained an undeliverable answer")
					}
				}
				if mode == "cancel during balance" && !errors.Is(out.Error, context.Canceled) ||
					mode == "retire during balance" && !errors.Is(out.Error, pluginlife.ErrRetired) ||
					strings.Contains(mode, "lock") && out.SilenceReason != "security_block" {
					t.Errorf("wrong rejection: %s %v", out.SilenceReason, out.Error)
				}
			}
			wait, stop := context.WithTimeout(t.Context(), 3*time.Second)
			defer stop()
			if !state.Wait(wait) || reserved.Load() != wantCalls+wantReleases || commits.Load() != wantCalls || s.calls.Load() != wantCalls || releases.Load() != wantReleases || state.Usage().TotalTokens != int(wantCalls)*3 {
				t.Fatalf("reserved=%d models=%d commits=%d releases=%d usage=%+v", reserved.Load(), s.calls.Load(), commits.Load(), releases.Load(), state.Usage())
			}
		})
	}
}

func TestModelAdmissionSnapshotErrors(t *testing.T) {
	life := pluginlife.New(t.Context(), nil)
	defer life.Close()
	client := new(modelservice.Client)
	def := pluginlife.Definition{ID: "faulty-provider", Version: "test", Source: pluginlife.Native, ProvidesServices: []string{modelservice.Name},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			return modelservice.Provide(run, func(context.Context) (modelservice.Session, error) { return nil, modelservice.ErrStorage })
		},
	}
	for _, d := range []pluginlife.Definition{def, modelservice.LegacyConsumer("test", client)} {
		if err := life.Register(t.Context(), d, true); err != nil {
			t.Fatal(err)
		}
	}
	snap := client.Snapshot(t.Context())
	if !errors.Is(snap.LoadError(), modelservice.ErrStorage) {
		t.Fatal(snap.LoadError())
	}
	for _, ctx := range []context.Context{t.Context(), client.WithSnapshot(t.Context(), snap)} {
		call, err := (&Engine{}).Billing().Prepare(ctx, nil, client.Dialogue(time.Second), core.ChatRequest{}, "test")
		call.Cancel()
		if !errors.Is(err, modelservice.ErrStorage) {
			t.Errorf("lost snapshot error: %v", err)
		}
	}
}

func TestModelAdmissionDirectDenialWithSnapshot(t *testing.T) {
	models, _ := admissionModels(t, new(admissionSession))
	ctx := models.WithSnapshot(t.Context(), models.Snapshot(t.Context()))
	var calls, checks atomic.Int32
	direct := injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
		calls.Add(1)
		return textResponse("unexpected"), nil
	})
	call, err := (&Engine{}).Billing().PrepareWithAccess(ctx, nil, direct, core.ChatRequest{}, "direct", func(context.Context) error { checks.Add(1); return security.ErrLocked })
	if err != nil {
		t.Fatal(err)
	}
	defer call.Cancel()
	out, err, _ := call.Chat(nil)
	if out != nil || !errors.Is(err, security.ErrLocked) || calls.Load() != 0 || checks.Load() != 1 {
		t.Fatalf("direct denial: %v calls=%d checks=%d", err, calls.Load(), checks.Load())
	}
}

func TestModelAdmissionDuringSelection(t *testing.T) {
	for _, mode := range []string{"dialogue lock", "subagent lock", "dialogue cancel", "dialogue cancel at inspector", "dialogue cancel at loop", "dialogue cancel at capture", "subagent timeout", "subagent initial timeout"} {
		t.Run(mode, func(t *testing.T) {
			started, proceed := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(proceed) })
			var resolves, holds atomic.Int32
			// The dialogue inspector and loop each resolve once before billing.
			pauseAt := int32(2)
			switch mode {
			case "dialogue cancel at inspector", "subagent initial timeout":
				pauseAt = 1
			case "dialogue lock", "dialogue cancel":
				pauseAt = 3
			}
			s := &admissionSession{resolve: func(context.Context) error {
				if resolves.Add(1) == pauseAt {
					close(started)
					<-proceed
				}
				return nil
			}}
			if mode == "dialogue cancel at capture" {
				s.capture = sync.OnceFunc(func() { close(started); <-proceed })
				pauseAt = -1
			}
			models, life := admissionModels(t, s)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/balance" {
					_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.BalanceResult{Exists: true}})
					return
				}
				holds.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.LLMReservationResult{Decision: billing.DecisionWelcome}})
			}))
			defer server.Close()
			defer resume()
			e, _ := newSubagentTestEngine(models.Subagent(), nil)
			e.Models, e.Provider = models, models.Dialogue(5*time.Second)
			e.Security = security.NewController(t.TempDir())
			e.BillingClient = billing.NewClient(server.URL, "fixture", time.Second)
			e.BillingConfig = billing.Config{Enabled: true, Timeout: time.Second}
			state := &BillingRunState{Platform: "fixture", ExternalID: "fixture-actor", TaskID: "chain", BillingActive: true}
			run := RunContext{SessionID: "fixture-session", ActorPlatform: state.Platform, ActorUserID: state.ExternalID, Billing: state}
			session := e.SessionManager.GetOrCreate(run.SessionID)
			done := make(chan struct{})
			if strings.HasPrefix(mode, "dialogue") {
				// Only count the dialogue selection, without tool discovery routes.
				e.ToolRegistry, e.SubagentProvider = nil, nil
				turn := session.ReserveSequenceTurn("sender", true, false)
				turn.Wait()
				run.Turn, run.Epoch = turn, turn.Epoch()
				messages, _, _ := session.PrepareTurnMessages(turn, "input", "input", state)
				go func() {
					defer close(done)
					defer turn.Done()
					out := e.RunMessagesWithContext(messages, run)
					if !out.Silent || out.Content != "" || mode == "dialogue lock" && out.SilenceReason != "security_block" || strings.HasPrefix(mode, "dialogue cancel") && !errors.Is(out.Error, context.Canceled) {
						t.Errorf("dialogue: %s %v", out.SilenceReason, out.Error)
					}
				}()
			} else {
				if strings.HasSuffix(mode, "timeout") {
					e.SubagentRunTimeout = 200 * time.Millisecond
				}
				go func() {
					defer close(done)
					out, err := e.RunSubagent(WithRunContext(t.Context(), run), subagent.Coder, SubagentTask{Task: "task"})
					want := SubagentStatusFailed
					if mode == "subagent timeout" {
						want = SubagentStatusPartial
					}
					if err != nil || out.Status != want || mode == "subagent initial timeout" && !strings.Contains(out.Report, "超时") {
						t.Errorf("subagent: %s %v", out.Status, err)
					}
				}()
			}
			receiveInjection(t, started)
			if holds.Load() != 0 {
				t.Fatal("already billed before binding")
			}
			if strings.HasSuffix(mode, "lock") {
				if err := e.Security.Access.Lock(runActor(run), "during selection"); err != nil {
					t.Fatal(err)
				}
				resume()
			} else if strings.HasPrefix(mode, "dialogue cancel") {
				next := session.ReserveSequenceTurn("sender", true, false)
				defer next.Done()
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Error("canceled caller waited for an uncooperative resolver")
				resume()
				receiveInjection(t, done)
			}
			resume()
			if err := life.Close(); err != nil {
				t.Fatal(err)
			}
			if holds.Load() != 0 || s.calls.Load() != 0 || state.Receipt().WelcomeGranted || state.Usage().TotalTokens != 0 {
				t.Fatalf("invalidated selection: holds=%d calls=%d receipt=%+v", holds.Load(), s.calls.Load(), state.Receipt())
			}
		})
	}
}

func TestInterruptedSkillDuringModelSelection(t *testing.T) {
	for _, mode := range []string{"authorized", "lock at inspector", "lock at loop", "lock during skill read", "interrupt during skill read"} {
		t.Run(mode, func(t *testing.T) { testSkillSelection(t, mode) })
	}
}

func testSkillSelection(t *testing.T, mode string) {
	db := openSkillDB(t)
	e, s, _, _ := skillFixtureWithDB(t, db)
	e.Security = security.NewController(t.TempDir())
	actor := RunContext{SessionID: s.ID(), ActorPlatform: "fixture", ActorUserID: "fixture-actor"}
	started := make(chan struct{})
	var resolutions atomic.Int32
	model := &admissionSession{resolve: func(ctx context.Context) error {
		switch n := resolutions.Add(1); {
		case n == 1:
			close(started)
			<-ctx.Done()
			return ctx.Err()
		case n == 2 && mode == "lock at inspector", n == 3 && mode == "lock at loop":
			return e.Security.Access.Lock(runActor(actor), "locked during selection")
		}
		return nil
	}}
	e.Models, _ = admissionModels(t, model)
	e.Provider = e.Models.Dialogue(3 * time.Second)
	first := s.ReserveSequenceTurn("sender", true, false)
	invoke := func(turn *SessionTurn, input string) AgentRunResult {
		turn.Wait()
		defer turn.Done()
		messages, _, _ := s.PrepareTurnMessages(turn, input, "wrapped", nil)
		run := actor
		run.Turn, run.Epoch = turn, turn.Epoch()
		run.MemorySource.Content = input
		return e.RunMessagesWithContext(messages, run)
	}
	done := make(chan AgentRunResult, 1)
	go func() { done <- invoke(first, "/echo queued-argument") }()
	receiveInjection(t, started)
	next := s.ReserveSequenceTurn("sender", true, false)
	if out := receiveInjection(t, done); !out.Silent || !errors.Is(out.Error, context.Canceled) || model.calls.Load() != 0 {
		t.Fatalf("interrupted turn: %+v", out)
	}
	if mode != "authorized" {
		if strings.HasSuffix(mode, "during skill read") {
			pool := db.SQL.(*sql.DB)
			pool.SetMaxOpenConns(1)
			conn, err := pool.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			before := pool.Stats().WaitCount
			go func() { done <- invoke(next, "next") }()
			deadline := time.Now().Add(2 * time.Second)
			for pool.Stats().WaitCount == before {
				if time.Now().After(deadline) {
					t.Fatal("skill snapshot did not wait for a connection")
				}
				time.Sleep(time.Millisecond)
			}
			if mode == "interrupt during skill read" {
				last := s.ReserveSequenceTurn("sender", true, false)
				if out := receiveInjection(t, done); !errors.Is(out.Error, context.Canceled) || model.calls.Load() != 0 {
					t.Fatalf("interrupted read: %v", out.Error)
				}
				_ = conn.Close()
				if out := invoke(last, "after-interrupt"); out.Error != nil || last.SkillSession().skillSnapshot()["echo"].Arguments != "queued-argument" || model.calls.Load() != 1 {
					t.Fatal("lost interrupted activation")
				}
				return
			}
			if err := e.Security.Access.Lock(runActor(actor), "locked while loading skill"); err != nil {
				t.Fatal(err)
			}
			_ = conn.Close()
		} else {
			done <- invoke(next, "next")
		}
		out := receiveInjection(t, done)
		if !errors.Is(out.Error, security.ErrLocked) || !out.Silent || model.calls.Load() != 0 || len(next.SkillSession().skillSnapshot()) != 0 {
			t.Errorf("blocked successor: err=%v calls=%d skills=%v", out.Error, model.calls.Load(), next.SkillSession().skillSnapshot())
		}
		if err := e.Security.Access.Unlock(runActor(actor)); err != nil {
			t.Fatal(err)
		}
		last := invoke(s.ReserveSequenceTurn("sender", true, false), "after-unlock")
		if last.Error != nil || model.calls.Load() != 1 {
			t.Fatalf("after unlock: err=%v calls=%d", last.Error, model.calls.Load())
		}
		for _, msg := range model.last.Load().Messages {
			if text, ok := msg.Content.(string); ok && msg.Role == core.RoleSystem && strings.Contains(text, "INSTRUCTIONS-echo queued-argument") {
				t.Fatal("a rejected skill reached the next prompt")
			}
		}
		return
	}
	if out := invoke(next, "next"); out.Error != nil || model.calls.Load() != 1 || next.SkillSession().skillSnapshot()["echo"].Arguments != "queued-argument" {
		t.Fatalf("lost pending skill: err=%v calls=%d skills=%+v", out.Error, model.calls.Load(), next.SkillSession().skillSnapshot())
	}
}
