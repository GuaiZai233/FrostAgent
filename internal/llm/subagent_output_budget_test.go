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
	"github.com/GuaiZai233/FrostAgent/internal/provider/llm/api"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

func TestResponsesSubagentCommitsUsageAtOutputLimit(t *testing.T) {
	var modelCalls, commits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/responses":
			modelCalls.Add(1)
			var req struct {
				Max int `json:"max_output_tokens"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Max != 16 {
				t.Errorf("unexpected output limit: %+v, %v", req, err)
			}
			fmt.Fprint(w, `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":10,"output_tokens":16,"total_tokens":26},"output":[{"type":"function_call","name":"execute_command","arguments":"{"}]}`)
		case "/v1/billing/llm/reservations":
			fmt.Fprint(w, `{"data":{"decision":"reserved","reservation_id":"fixture","status":"reserved"}}`)
		case "/v1/billing/llm/reservations/fixture/commit":
			commits.Add(1)
			var req struct {
				Actual int `json:"actual_minor"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Actual != 42 {
				t.Errorf("unexpected actual charge: %+v, %v", req, err)
			}
			fmt.Fprint(w, `{"data":{"reservation_id":"fixture","status":"committed"}}`)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	e, _ := newSubagentTestEngine(api.NewClient(srv.URL, "", api.Responses, 0), &recordingSandbox{})
	in, out := int64(1_000_000), int64(2_000_000)
	e.BillingClient = billing.NewClient(srv.URL, "fixture-token", 2*time.Second)
	e.BillingConfig = billing.Config{Enabled: true, Timeout: 2 * time.Second, MaxOutputTokens: 16, SafetyMultiplier: 1.2, CustomPromptPricePerMillion: &in, CustomCompletionPricePerMillion: &out}
	ctx := WithRunContext(context.Background(), RunContext{SessionID: "session", ActorUserID: "actor", Billing: &BillingRunState{Platform: "fixture", ExternalID: "actor", TaskID: "turn", BillingActive: true}})
	r, err := e.RunSubagent(ctx, subagent.Coder, SubagentTask{Task: "task"})
	if err != nil || r.Status != SubagentStatusPartial || r.TotalTokens != 26 || len(r.Steps) != 0 || modelCalls.Load() != 1 || commits.Load() != 1 {
		t.Fatalf("report=%+v err=%v requests=%d commits=%d", r, err, modelCalls.Load(), commits.Load())
	}
}
