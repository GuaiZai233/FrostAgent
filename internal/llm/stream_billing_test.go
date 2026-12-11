package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/provider/llm/api"
)

func TestChatStreamSettlesReservation(t *testing.T) {
	for _, tc := range []struct {
		name, terminal, settlement string
	}{
		{"complete", "data: [DONE]\n\n", "commit"},
		{"interrupted after usage", "", "release"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reserves, settlements atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const reservePath = "/v1/billing/llm/reservations"
				w.Header().Set("Content-Type", "application/json")
				result := billing.LLMReservationResult{BalanceMinor: 9000}
				switch r.URL.Path {
				case reservePath:
					reserves.Add(1)
					result.ReservationID = "test-reservation"
					result.Decision = billing.DecisionReserved
				case "/v1/chat/completions":
					if reserves.Load() != 1 || settlements.Load() != 0 {
						t.Error("upstream request must happen after reserve and before settlement")
					}
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n")
					fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":6,\"total_tokens\":18}}\n\n", tc.terminal)
					return
				case reservePath + "/test-reservation/" + tc.settlement:
					settlements.Add(1)
					if tc.settlement == "commit" {
						var payload struct {
							ActualMinor int64 `json:"actual_minor"`
						}
						if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.ActualMinor != 24 {
							t.Errorf("settled %d minor units, error=%v, want 24", payload.ActualMinor, err)
						}
					}
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					http.NotFound(w, r)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"data": result})
			}))
			defer server.Close()

			promptPrice, completionPrice := int64(1_000_000), int64(2_000_000)
			provider := api.NewClient(server.URL, "", api.ChatCompletions, time.Second)
			provider.Stream = true
			engine := &Engine{BillingClient: billing.NewClient(server.URL, "synthetic-token", time.Second), BillingConfig: billing.Config{
				Enabled: true, Timeout: time.Second, MaxOutputTokens: 100, SafetyMultiplier: 1.2,
				CustomPromptPricePerMillion: &promptPrice, CustomCompletionPricePerMillion: &completionPrice,
			}}
			ctx := context.Background()
			state := &BillingRunState{Platform: "synthetic", ExternalID: "sender-test", TaskID: "task-test", BillingActive: true}
			req := core.ChatRequest{Model: "test-model", Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "test"}}}
			reservation, err := engine.reserveLLMCall(ctx, RunContext{Billing: state}, req.Model, req.Messages, req.Tools, "test stream")
			if err != nil || reservation.ID != "test-reservation" {
				t.Fatalf("reserve: %+v, %v", reservation, err)
			}
			response, modelErr, commitErr := engine.chatAndSettle(ctx, provider, req, reservation.ID, state)
			if commitErr != nil || settlements.Load() != 1 {
				t.Fatalf("expected one %s, got %d with commit error %v", tc.settlement, settlements.Load(), commitErr)
			}
			if tc.settlement == "commit" {
				if modelErr != nil || response.Usage.TotalTokens != 18 || state.Receipt().IterationsBilled != 1 {
					t.Fatalf("response=%+v, error=%v, receipt=%+v", response, modelErr, state.Receipt())
				}
			} else if modelErr == nil || response != nil || state.Receipt().IterationsBilled != 0 {
				t.Fatalf("interrupted response=%+v, error=%v, receipt=%+v", response, modelErr, state.Receipt())
			}
		})
	}
}
