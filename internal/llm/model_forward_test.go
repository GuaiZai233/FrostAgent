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

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/security"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

type forwardLedger struct {
	holds, commits, releases atomic.Int32
	state                    *BillingRunState
}

func trackForward(t *testing.T, e *Engine, onCommit func(int32)) *forwardLedger {
	t.Helper()
	ledger := &forwardLedger{state: &BillingRunState{Platform: "fixture", ExternalID: "actor", TaskID: "fixture", BillingActive: true}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const base = "/v1/billing/llm/reservations"
		var result billing.LLMReservationResult
		switch r.URL.Path {
		case base:
			var req billing.LLMReserveRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			ledger.holds.Add(1)
			result.Decision, result.ReservationID = billing.DecisionReserved, req.CallID
		case base + "/call_fixture_0/commit", base + "/call_fixture_1/commit":
			n := ledger.commits.Add(1)
			if onCommit != nil {
				onCommit(n)
			}
			result.Status = billing.StatusCommitted
		case base + "/call_fixture_0/release":
			ledger.releases.Add(1)
			result.Status = billing.StatusReleased
		case "/v1/balance":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.BalanceResult{Exists: true}})
			return
		default:
			t.Errorf("unexpected billing operation %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": result})
	}))
	t.Cleanup(server.Close)
	e.BillingClient = billing.NewClient(server.URL, "fixture", 2*time.Second)
	e.BillingConfig = billing.Config{Enabled: true, Timeout: 2 * time.Second}
	return ledger
}

func TestModelAdmissionRejectedUsage(t *testing.T) {
	for _, mode := range []string{"free dialogue", "billed dialogue", "free subagent", "billed subagent"} {
		t.Run(mode, func(t *testing.T) {
			s := new(admissionSession)
			models, _ := admissionModels(t, s)
			e, _ := newSubagentTestEngine(models.Subagent(), nil)
			e.Models, e.Provider, e.Security = models, models.Dialogue(time.Second), security.NewController(t.TempDir())
			run := RunContext{ActorPlatform: "fixture", ActorUserID: "actor", SessionID: "session"}
			lock := func() {
				if err := e.Security.Access.Lock(runActor(run), "revoked"); err != nil {
					t.Error(err)
				}
			}
			var ledger *forwardLedger
			if strings.HasPrefix(mode, "billed") {
				ledger = trackForward(t, e, func(n int32) {
					if n == 2 {
						lock()
					}
				})
				run.Billing = ledger.state
			}
			s.respond = func(out *core.ChatResponse) {
				if s.calls.Load() == 2 {
					out.Message.Content = "private draft"
					if ledger == nil {
						lock()
					}
				}
			}
			if strings.HasSuffix(mode, "subagent") {
				for i := 0; i < 2; i++ {
					report, err := e.RunSubagent(WithRunContext(t.Context(), run), subagent.Coder, SubagentTask{Task: "task"})
					if err != nil || report.Iterations != 1 || report.TotalTokens != 3 || strings.Contains(report.Report, "private draft") || i == 1 && (report.Status != SubagentStatusFailed || report.Resumable) {
						t.Fatalf("run %d: err=%v iterations=%d tokens=%d status=%v resumable=%v", i, err, report.Iterations, report.TotalTokens, report.Status, report.Resumable)
					}
				}
			} else {
				messages := []ChatMessage{{Role: "user", Content: "hello"}}
				if first := e.RunMessagesWithContext(messages, run); first.Error != nil || first.Usage.TotalTokens != 3 {
					t.Fatal("first call", first.Error)
				}
				out := e.RunMessagesWithContext(messages, run)
				want := 3
				if ledger != nil {
					want = 6
				}
				if out.Usage.TotalTokens != want || out.Usage.PromptTokens != want*2/3 || out.Usage.CompletionTokens != want/3 || out.finalMessage != nil || strings.Contains(out.Content, "private draft") {
					t.Fatalf("rejected dialogue: err=%v usage=%v", out.Error, out.Usage)
				}
			}
			if s.calls.Load() != 2 || ledger != nil && (ledger.commits.Load() != 2 || ledger.state.Usage().TotalTokens != 6) {
				t.Fatal("incorrect actual model usage")
			}
		})
	}
}

func TestModelAdmissionForwardLifetime(t *testing.T) {
	for _, mode := range []string{"late error", "late success", "resolving", "authorizing", "entered", "stream", "panic", "canceled", "response with error"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s := new(admissionSession)
			models, _ := admissionModels(t, s)
			inner := models.Dialogue(5 * time.Second)
			ctx = models.WithSnapshot(ctx, models.Snapshot(ctx))
			e := &Engine{Security: security.NewController(t.TempDir())}
			actor := security.Principal{Platform: "fixture", UserID: "actor"}
			gate := agentservice.NewGate(e.Security, nil, actor, "fixture", "session", false)
			ledger := trackForward(t, e, func(int32) {
				if mode == "response with error" {
					if err := e.Security.Access.Lock(actor, "fixture"); err != nil {
						t.Error(err)
					}
				}
			})
			started, release, returned := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			pause := func() { close(started); <-release }
			var checks atomic.Int32
			access := func(c context.Context) error {
				if mode == "authorizing" && checks.Add(1) == 3 {
					pause()
				}
				return gate.CheckAccess(c)
			}
			if mode == "resolving" {
				s.resolve = func(context.Context) error { pause(); return nil }
			}
			entered := mode == "entered" || mode == "stream" || mode == "panic" || mode == "canceled"
			s.respond = func(out *core.ChatResponse) {
				if entered {
					pause()
				}
				out.Message.Content = "private draft"
				out.Message.ToolCalls = injectionCalls("probe").Message.ToolCalls
			}
			var late func() error
			forward := injectionProvider(func(c context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
				switch mode {
				case "late error", "late success":
					late = func() error { _, err := inner.Chat(c, req); return err }
					if mode == "late success" {
						return &core.ChatResponse{Message: core.ChatMessage{Content: "local"}, Usage: &core.Usage{TotalTokens: 2}}, nil
					}
				case "response with error":
					out, err := inner.Chat(c, req)
					if err != nil {
						return nil, err
					}
					return out, context.DeadlineExceeded
				default:
					go func() {
						var err error
						if mode == "stream" {
							_, err = inner.Stream(c, req, func(context.Context, string) error { return nil })
						} else {
							_, err = inner.Chat(c, req)
						}
						returned <- err
					}()
					select {
					case <-started:
					case <-time.After(2 * time.Second):
						t.Error("forward did not start")
					}
					if mode == "panic" {
						panic("local processing")
					}
				}
				return nil, context.DeadlineExceeded
			})
			call, err := e.Billing().PrepareWithAccess(ctx, ledger.state, forward, core.ChatRequest{Model: s.model}, "fixture", access)
			if err != nil {
				t.Fatal(err)
			}
			var admission agentservice.ModelAdmission
			done := make(chan struct{})
			go func() {
				defer close(done)
				out, err, commitErr := call.ChatWithAdmission(nil, &admission)
				if mode == "late success" {
					if err != nil || out == nil || commitErr != nil {
						t.Errorf("local result lost: %v %v", err, commitErr)
					}
					return
				}
				if out != nil || err == nil || commitErr != nil || mode == "response with error" && !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("response=%t err=%v settlement=%v", out != nil, err, commitErr)
				}
			}()
			if entered {
				receiveInjection(t, started)
				if mode == "canceled" {
					cancel()
					receiveInjection(t, done)
				}
				wait, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
				if ledger.state.Wait(wait) {
					t.Error("hold closed before the model completed")
				}
				stop()
				resume()
			}
			receiveInjection(t, done)
			call.Cancel()
			wait, stop := context.WithTimeout(t.Context(), time.Second)
			defer stop()
			if !ledger.state.Wait(wait) {
				t.Fatal("settlement stalled")
			}
			resume()
			if late != nil {
				if err := late(); err == nil {
					t.Error("forward accepted after settlement")
				}
			} else if mode != "response with error" {
				if err := receiveInjection(t, returned); !entered && err == nil {
					t.Error("late admission")
				}
			}
			wantCalls, wantCommits, tokens := int32(0), int32(0), 0
			if entered || mode == "response with error" {
				wantCalls, wantCommits, tokens = 1, 1, 3
			} else if mode == "late success" {
				wantCommits, tokens = 1, 2
			}
			if ledger.holds.Load() != 1 || ledger.commits.Load() != wantCommits || ledger.releases.Load() != 1-wantCommits || s.calls.Load() != wantCalls || ledger.state.Usage().TotalTokens != tokens || admission.Close() != (wantCommits == 1) {
				t.Fatalf("holds=%d commits=%d releases=%d calls=%d tokens=%d", ledger.holds.Load(), ledger.commits.Load(), ledger.releases.Load(), s.calls.Load(), ledger.state.Usage().TotalTokens)
			}
		})
	}
}
