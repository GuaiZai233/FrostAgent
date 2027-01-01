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
)

func TestModelAdmissionWaits(t *testing.T) {
	for _, mode := range []string{"provider timeout", "injection", "direct interrupted", "public interrupted", "locked during commit"} {
		t.Run(mode, func(t *testing.T) {
			var holds, commits, releases atomic.Int32
			var admission agentservice.ModelAdmission
			var interrupted, paused atomic.Bool
			started, proceed := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(proceed) })
			pause := func() {
				if holds.Load() == 1 && paused.CompareAndSwap(false, true) {
					close(started)
					select {
					case <-proceed:
					case <-time.After(2 * time.Second):
						t.Error("caller waited for a canceled selection")
					}
				}
			}
			state := &BillingRunState{Platform: "fixture", ExternalID: "actor", TaskID: "fixture", BillingActive: true}
			control := security.NewController(t.TempDir())
			actor := security.Principal{Platform: state.Platform, UserID: state.ExternalID}
			gate := agentservice.NewGate(control, nil, actor, "instance", "session", false)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const base = "/v1/billing/llm/reservations"
				var result billing.LLMReservationResult
				switch r.URL.Path {
				case base:
					var req billing.LLMReserveRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
					}
					holds.Add(1)
					result.Decision, result.ReservationID = billing.DecisionReserved, req.CallID
				case base + "/call_fixture_0/release":
					releases.Add(1)
					result.Status = billing.StatusReleased
				case base + "/call_fixture_0/commit", base + "/call_fixture_1/commit":
					commits.Add(1)
					if mode == "locked during commit" {
						if err := control.Access.Lock(actor, "revoked"); err != nil {
							t.Error(err)
						}
					}
					result.Status = billing.StatusCommitted
				case "/v1/balance":
					_ = json.NewEncoder(w).Encode(map[string]any{"data": billing.BalanceResult{Exists: true, BalanceMinor: 50}})
					return
				default:
					t.Errorf("unexpected billing operation %s", r.URL.Path)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": result})
			}))
			defer server.Close()
			defer resume()
			s := &admissionSession{resolve: func(context.Context) error {
				if mode == "provider timeout" || mode == "injection" {
					pause() // Simulate a native resolver that ignores cancellation.
				}
				return nil
			}}
			models, life := admissionModels(t, s)
			client := billing.NewClient(server.URL, "fixture", 2*time.Second)
			config := billing.Config{Enabled: true, Timeout: 2 * time.Second}
			var wantCalls int32
			var wantAdmission bool
			wantReleases := int32(1)
			if mode == "injection" {
				e := &Engine{SessionManager: NewInactiveSessionManager(nil), MaxIterations: 1, Models: models,
					Provider: models.Dialogue(10 * time.Second), BillingClient: client, BillingConfig: config}
				session := e.SessionManager.GetOrCreate("private:fixture")
				done := make(chan AgentRunResult, 1)
				first := session.ReserveSequenceTurn("sender", true, false)
				go func() { done <- injectionRun(e, session, first, "old", state) }()
				receiveInjection(t, started)
				next := session.ReserveSequenceTurn("sender", true, false)
				if old := receiveInjection(t, done); !old.Silent || !errors.Is(old.Error, context.Canceled) {
					t.Fatalf("old turn: %+v", old)
				}
				go func() { done <- injectionRun(e, session, next, "new", nil) }()
				if out := receiveInjection(t, done); out.Error != nil || out.Content != s.model || out.Usage.TotalTokens != 3 {
					t.Fatalf("successor: %+v", out)
				}
				wantCalls = 1
			} else {
				meter := agentservice.NewBilling(client, config, nil)
				var provider core.LLMProvider = models.Dialogue(2 * time.Second)
				if mode == "provider timeout" {
					provider = models.Dialogue(200 * time.Millisecond)
				} else if mode == "direct interrupted" {
					provider = injectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
						s.calls.Add(1)
						return textResponse("unexpected"), nil
					})
				}
				access := func(ctx context.Context) error {
					if strings.HasSuffix(mode, "interrupted") {
						pause()
					}
					return gate.CheckAccess(ctx)
				}
				request := core.ChatRequest{Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "fixture"}}}
				call, err := meter.PrepareWithAccess(t.Context(), state, provider, request, "fixture", access)
				if err != nil {
					t.Fatal(err)
				}
				defer call.Cancel()
				var guard func(context.Context) bool
				wantErr := error(security.ErrLocked)
				switch mode {
				case "provider timeout":
					wantErr = context.DeadlineExceeded
				case "locked during commit":
					wantCalls, wantAdmission, wantReleases = 1, true, 0
				default:
					guard = func(context.Context) bool { return interrupted.Load() }
					wantErr = context.Canceled
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					out, err, commitErr := call.ChatWithAdmission(guard, &admission)
					if out != nil || !errors.Is(err, wantErr) || commitErr != nil {
						t.Errorf("out=%v err=%v commit=%v", out, err, commitErr)
					}
				}()
				if mode != "locked during commit" {
					receiveInjection(t, started)
					if guard != nil {
						interrupted.Store(true)
						resume()
					}
				}
				receiveInjection(t, done)
			}
			wait, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if !state.Wait(wait) {
				t.Fatal("reservation still held by canceled selection")
			}
			resume()
			if err := life.Close(); err != nil {
				t.Fatal(err)
			}
			admitted := admission.Close()
			if holds.Load() != wantCalls+wantReleases || releases.Load() != wantReleases || commits.Load() != wantCalls ||
				s.calls.Load() != wantCalls || state.Usage().TotalTokens != int(wantCalls)*3 || admitted != wantAdmission {
				t.Fatalf("holds=%d releases=%d commits=%d calls=%d tokens=%d admitted=%t", holds.Load(), releases.Load(), commits.Load(), s.calls.Load(), state.Usage().TotalTokens, admitted)
			}
		})
	}
}
