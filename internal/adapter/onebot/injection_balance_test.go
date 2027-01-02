package onebot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/model"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

func TestOneBotInjectionAttachmentBalance(t *testing.T) {
	for _, mode := range []string{"released", "sufficient", "canceled again", "locked", "still insufficient", "unavailable"} {
		t.Run(mode, func(t *testing.T) {
			held, checked, proceed, invoked := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(proceed) })
			var reserves, releases, commits, balances, vision, calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const base = "/v1/billing/llm/reservations"
				var result billing.LLMReservationResult
				switch r.URL.Path {
				case base:
					result.Decision, result.ReservationID = billing.DecisionReserved, "current"
					if reserves.Add(1) == 1 {
						close(held)
						<-proceed
						result.ReservationID = "old"
					}
				case base + "/old/release":
					releases.Add(1)
					result.Status = billing.StatusReleased
				case base + "/current/commit":
					commits.Add(1)
					result.Status = billing.StatusCommitted
				case "/v1/balance":
					balance := billing.BalanceResult{Exists: true, BalanceMinor: 100}
					if mode == "still insufficient" || mode != "sufficient" && releases.Load() == 0 {
						balance.BalanceMinor = 0
					}
					if balances.Add(1) == 1 {
						close(checked)
						if mode == "unavailable" {
							http.Error(w, "unavailable", http.StatusServiceUnavailable)
							return
						}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": balance})
					return
				default:
					t.Errorf("unexpected operation %s", r.URL.Path)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": result})
			}))
			t.Cleanup(server.Close)
			defer resume()
			engine := newTestEngine(runtimeInjectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
				if calls.Add(1) == 1 {
					close(invoked)
				}
				return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "follow-up answer"}, Usage: &core.Usage{PromptTokens: 2, CompletionTokens: 1, TotalTokens: 3}}, nil
			}))
			engine.Security = security.NewController(t.TempDir())
			engine.VisionProvider = runtimeInjectionProvider(func(context.Context, core.ChatRequest) (*core.ChatResponse, error) {
				vision.Add(1)
				if mode != "sufficient" && (releases.Load() == 0 || balances.Load() < 2) {
					t.Error("vision started before positive balance check")
				}
				return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "fixture image"}}, nil
			})
			enableBilling(server.URL)(engine)
			engine.BillingConfig.Timeout = 5 * time.Second
			conn := openMultimodalWS(t, engine)
			write := func(id int32, raw string) {
				t.Helper()
				if err := conn.WriteJSON(model.OneBotEvent{PostType: "message", MessageType: "private", UserID: 11, MessageID: id, Message: json.RawMessage(raw)}); err != nil {
					t.Fatal(err)
				}
			}
			wait := func(ch <-chan struct{}) {
				t.Helper()
				select {
				case <-ch:
				case <-time.After(1500 * time.Millisecond):
					t.Fatal("injection blocked on old hold")
				}
			}
			write(1, `"first"`)
			wait(held)
			write(2, `[{"type":"text","data":{"text":"photo"}},{"type":"image","data":{"base64":"`+testImageData+`"}}]`)
			wait(checked)
			switch mode {
			case "sufficient":
				wait(invoked)
			case "canceled again":
				write(3, `"third"`)
				wait(invoked)
			case "locked":
				principal, err := security.NewPrincipal("onebot", "11")
				if err != nil || engine.Security.Lock(principal, "locked before release") != nil {
					t.Fatal("failed to lock actor")
				}
			}
			resume()
			if mode != "locked" {
				var action model.OneBotAction
				if err := conn.ReadJSON(&action); err != nil {
					t.Fatal(err)
				}
				if err := conn.WriteJSON(map[string]any{"status": "ok", "retcode": 0, "echo": action.Echo}); err != nil {
					t.Fatal(err)
				}
				body, _ := json.Marshal(action.Params)
				want := "follow-up answer"
				if mode == "still insufficient" {
					want = "余额不足"
				}
				if mode == "unavailable" {
					want = "计费系统暂时不可用"
				}
				if action.Action != "send_private_msg" || !strings.Contains(string(body), want) {
					t.Fatalf("want %s, got %s", want, body)
				}
			}
			waitTurnEnd(t, engine.SessionManager.GetOrCreate("private:11"), 11)
			var wantCalls, wantVision int32
			switch mode {
			case "released", "sufficient":
				wantCalls, wantVision = 1, 1
			case "canceled again":
				wantCalls = 1
			}
			if calls.Load() != wantCalls || vision.Load() != wantVision || reserves.Load() != 1+wantCalls || releases.Load() != 1 || commits.Load() != wantCalls {
				t.Fatalf("models=%d vision=%d reserves=%d releases=%d commits=%d", calls.Load(), vision.Load(), reserves.Load(), releases.Load(), commits.Load())
			}
		})
	}
}
