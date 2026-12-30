package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

type admissionSession struct {
	turnModelSession
	resolve func(context.Context) error
	last    atomic.Pointer[core.ChatRequest]
}

func (s *admissionSession) Resolve(ctx context.Context, w modelservice.Workload, scope modelservice.Scope) (modelservice.Target, error) {
	if s.resolve != nil {
		if err := s.resolve(ctx); err != nil {
			return modelservice.Target{}, err
		}
	}
	return s.turnModelSession.Resolve(ctx, w, scope)
}

func (s *admissionSession) Chat(ctx context.Context, w modelservice.Workload, req core.ChatRequest, timeout time.Duration, emit func(context.Context, string) error) (*core.ChatResponse, error) {
	if target, ok := modelservice.ResolvedChatTarget(ctx); !ok || target.UpstreamModel != s.model {
		return nil, errors.New("missing verified target")
	}
	s.last.Store(&req)
	out, err := s.turnModelSession.Chat(ctx, w, req, timeout, emit)
	if err == nil {
		out.Usage = &core.Usage{PromptTokens: 2, CompletionTokens: 1, TotalTokens: 3}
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
			return modelservice.Provide(run, func(context.Context) (modelservice.Session, error) { return s, nil })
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

func TestModelAdmissionGuardPanicDoesNotRetireProvider(t *testing.T) {
	s := new(admissionSession)
	models, _ := admissionModels(t, s)
	snapshot := models.Snapshot(t.Context())
	ctx := models.WithSnapshot(t.Context(), snapshot)
	meter := (&Engine{}).Billing()
	for _, guard := range []func(context.Context) error{
		func(context.Context) error { panic("caller guard") }, nil,
	} {
		call, err := meter.Prepare(ctx, nil, models.Dialogue(time.Second), core.ChatRequest{Model: s.model}, "fixture")
		if err != nil {
			t.Fatal(err)
		}
		out, err, _ := call.ChatWithAdmission(nil, guard)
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
	for _, mode := range []string{"dialogue lock", "subagent lock", "resume failed resolve", "retire during balance", "wrapped replay"} {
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
					result.Decision, result.ReservationID = billing.DecisionReserved, "hold"
				case base + "/hold/commit":
					commits.Add(1)
				case base + "/hold/release":
					if releases.Add(1) == 1 && mode == "subagent lock" {
						close(releasing)
						<-finishRelease
					}
				case "/v1/balance":
					if mode == "retire during balance" {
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
			case "resume failed resolve":
				first := child("original task", "")
				if !first.Resumable || first.Status != SubagentStatusOK {
					t.Fatalf("initial task failed: %+v", first)
				}
				failNext.Store(true)
				failed := child("never forwarded", first.RunID)
				if failed.Status != SubagentStatusFailed || !failed.Resumable || s.calls.Load() != 1 {
					t.Fatalf("failed resume: %+v", failed)
				}
				next := child("new instruction", first.RunID)
				msgs := s.last.Load().Messages
				if next.Status != SubagentStatusOK || !transcriptContains(msgs, "new instruction") || !transcriptContains(msgs, "original task") || transcriptContains(msgs, "never forwarded") {
					t.Error("failed resolve changed the original checkpoint")
				}
				wantCalls, wantReleases = 2, 1
			case "subagent lock":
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
				if mode == "dialogue lock" {
					lock()
					wantReleases = 1
				} else {
					receiveInjection(t, started)
					if err := life.Disable("fixture-provider"); err != nil {
						t.Fatal(err)
					}
					resume()
					wantCalls = 1
				}
				out := receiveInjection(t, done)
				if !out.Silent || out.Content != "" || out.finalMessage != nil || out.Error == nil || out.Usage.TotalTokens != int(wantCalls)*3 {
					t.Errorf("invalidated reply: %+v", out)
				}
				for _, msg := range out.Transcript {
					if msg.Role == "assistant" || msg.ProviderState != nil {
						t.Error("retained an undeliverable answer")
					}
				}
				if mode == "dialogue lock" && out.SilenceReason != "security_block" || mode == "retire during balance" && !errors.Is(out.Error, pluginlife.ErrRetired) {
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

func TestInterruptedSkillDuringModelSelection(t *testing.T) {
	e, s, _, _ := skillConcurrencyFixture(t)
	started := make(chan struct{})
	var firstResolve atomic.Bool
	model := &admissionSession{resolve: func(ctx context.Context) error {
		if firstResolve.CompareAndSwap(false, true) {
			close(started)
			<-ctx.Done()
			return ctx.Err()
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
		run := RunContext{SessionID: s.ID(), Turn: turn, Epoch: turn.Epoch(), ActorPlatform: "fixture", ActorUserID: "fixture-actor"}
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
	if out := invoke(next, "next"); out.Error != nil || model.calls.Load() != 1 || next.SkillSession().skillSnapshot()["echo"].Arguments != "queued-argument" {
		t.Fatalf("lost pending skill: err=%v calls=%d skills=%+v", out.Error, model.calls.Load(), next.SkillSession().skillSnapshot())
	}
}
