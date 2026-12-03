package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/billing"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/provider/llm/api"
	"github.com/GuaiZai233/FrostAgent/subagent"
)

func TestDialogueGeminiEmptyTruncationIsBilledWithoutRetry(t *testing.T) {
	var modelCalls, commits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1beta/models/test-model:generateContent":
			modelCalls.Add(1)
			io.WriteString(w, `{"candidates":[{"finishReason":"MAX_TOKENS","content":{"parts":[{"thought":true,"text":"private-reasoning"}]}}],"usageMetadata":{"promptTokenCount":10,"thoughtsTokenCount":16,"totalTokenCount":26}}`)
		case "/v1/billing/llm/reservations":
			io.WriteString(w, `{"data":{"reservation_id":"fixture-hold","decision":"reserved","status":"reserved","balance_minor":5000}}`)
		case "/v1/billing/llm/reservations/fixture-hold/commit":
			commits.Add(1)
			var request struct {
				Actual int64 `json:"actual_minor"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Actual != 42 {
				t.Errorf("commit amount = %d, want 42 (10 input + 16 thoughts at double rate), decode error = %v", request.Actual, err)
			}
			io.WriteString(w, `{"data":{"reservation_id":"fixture-hold","status":"committed","balance_minor":4958}}`)
		case "/v1/balance":
			io.WriteString(w, `{"data":{"balance_minor":4958}}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	promptPrice, completionPrice := int64(1_000_000), int64(2_000_000)
	engine := &Engine{
		MaxIterations: 4,
		ModelName:     "test-model",
		Provider:      api.NewClient(server.URL, "", api.Gemini, 0),
		BillingClient: billing.NewClient(server.URL, "fixture-token", 2*time.Second),
		BillingConfig: billing.Config{
			Enabled: true, Timeout: 2 * time.Second, MaxOutputTokens: 16, SafetyMultiplier: 1.2,
			CustomPromptPricePerMillion: &promptPrice, CustomCompletionPricePerMillion: &completionPrice,
		},
	}
	state := &BillingRunState{Platform: "fixture", ExternalID: "fixture-user", TaskID: "fixture-turn", BillingActive: true}
	result := engine.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "hello"}}, RunContext{Billing: state})
	if result.Error == nil || !result.LLMFailed || result.Silent || result.FinalMessage != nil ||
		!strings.Contains(result.Content, "输出长度上限") || strings.Contains(result.Content, "private-reasoning") {
		t.Errorf("expected a visible truncation advisory without a final model message, got %+v", result)
	}
	if got := result.Usage; got.PromptTokens != 10 || got.CompletionTokens != 16 || got.TotalTokens != 26 {
		t.Errorf("usage = %+v, want 10 prompt + 16 completion = 26", got)
	}
	if modelCalls.Load() != 1 || commits.Load() != 1 {
		t.Errorf("model calls = %d, commits = %d; want one of each", modelCalls.Load(), commits.Load())
	}
}

func TestSubagentRejectsMalformedSignedToolBatchAndReplaysValidCalls(t *testing.T) {
	for _, tc := range []struct {
		format                api.Format
		malformed, valid, end string
		callKey, resultKey    string
		validReplay           []string
	}{
		{
			format:    api.Gemini,
			malformed: `{"candidates":[{"content":{"parts":[{"text":"discarded-text"},{"functionCall":{"name":"lookup","id":"duplicate-call","args":{"v":"discarded-args"}},"thoughtSignature":"discarded-signature"},{"functionCall":{"name":"lookup","id":"duplicate-call","args":{}}}]}}]}`,
			valid:     `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","id":"valid-call","args":{}},"thoughtSignature":"valid-signature"},{"functionCall":{"name":"lookup","args":{}},"thoughtSignature":"valid-no-id-signature"}]}}]}`,
			end:       `{"candidates":[{"content":{"parts":[{"text":"done"}]}}]}`,
			callKey:   `"functionCall":`, resultKey: `"functionResponse":`,
			validReplay: []string{
				`{"functionCall":{"args":{},"id":"valid-call","name":"lookup"},"thoughtSignature":"valid-signature"}`,
				`{"functionCall":{"args":{},"name":"lookup"},"thoughtSignature":"valid-no-id-signature"}`,
				`{"functionResponse":{"id":"valid-call","name":"lookup","response":{"output":"fixture-result"}}}`,
				`{"functionResponse":{"name":"lookup","response":{"output":"fixture-result"}}}`,
			},
		},
		{
			format:    api.Anthropic,
			malformed: `{"content":[{"type":"thinking","thinking":"hidden","signature":"discarded-signature"},{"type":"text","text":"discarded-text"},{"type":"tool_use","id":"duplicate-call","name":"lookup","input":{"v":"discarded-args"}},{"type":"tool_use","id":"duplicate-call","name":"lookup","input":{}}]}`,
			valid:     `{"content":[{"type":"thinking","thinking":"hidden","signature":"valid-signature"},{"type":"tool_use","id":"valid-call","name":"lookup","input":{}},{"type":"tool_use","id":"other-call","name":"lookup","input":{}}]}`,
			end:       `{"content":[{"type":"text","text":"done"}]}`,
			callKey:   `"type":"tool_use"`, resultKey: `"type":"tool_result"`,
			validReplay: []string{
				`{"signature":"valid-signature","thinking":"hidden","type":"thinking"}`,
				`{"id":"valid-call","input":{},"name":"lookup","type":"tool_use"}`,
				`{"id":"other-call","input":{},"name":"lookup","type":"tool_use"}`,
				`{"content":[{"text":"fixture-result","type":"text"}],"tool_use_id":"valid-call","type":"tool_result"}`,
				`{"content":[{"text":"fixture-result","type":"text"}],"tool_use_id":"other-call","type":"tool_result"}`,
			},
		},
	} {
		t.Run(string(tc.format), func(t *testing.T) {
			tool := newToggleTool("lookup")
			tool.run = func(context.Context) (string, error) { return "fixture-result", nil }
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				call := requests.Add(1)
				if call == 1 {
					io.WriteString(w, tc.malformed)
					return
				}
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				body := string(raw)
				if strings.Contains(body, "discarded-") || strings.Contains(body, "duplicate-call") {
					t.Errorf("request %d replayed malformed assistant data: %s", call, body)
				}
				switch call {
				case 2:
					if tool.runs.Load() != 0 || !strings.Contains(body, subagentMalformedCallsSkipped) ||
						strings.Contains(body, tc.callKey) || strings.Contains(body, tc.resultKey) {
						t.Errorf("malformed batch was dispatched or replayed: runs=%d request=%s", tool.runs.Load(), body)
					}
					io.WriteString(w, tc.valid)
				case 3:
					if strings.Count(body, tc.callKey) != 2 || strings.Count(body, tc.resultKey) != 2 {
						t.Errorf("want two native calls and two results: %s", body)
					}
					for _, want := range tc.validReplay {
						if !strings.Contains(body, want) {
							t.Errorf("valid continuation is missing %s: %s", want, body)
						}
					}
					io.WriteString(w, tc.end)
				default:
					t.Errorf("unexpected model request %d", call)
					http.Error(w, "unexpected model request", http.StatusInternalServerError)
				}
			}))
			defer server.Close()
			engine := &Engine{
				ModelName: "test-model", SubagentMaxIterations: 4,
				SubagentProvider: api.NewClient(server.URL, "", tc.format, 0),
				SubagentTools:    map[string]ToolExecutor{tool.Name(): tool},
			}
			def := subagent.Definition{Name: "test-agent", Tools: []string{tool.Name()}}
			report, err := engine.RunSubagent(context.Background(), def, SubagentTask{Task: "hello"})
			if err != nil || report.Status != SubagentStatusOK || report.Report != "done" ||
				requests.Load() != 3 || tool.runs.Load() != 2 || len(report.Steps) != 4 {
				t.Fatalf("report=%+v err=%v requests=%d tool-runs=%d", report, err, requests.Load(), tool.runs.Load())
			}
			for i, step := range report.Steps {
				if step.OK != (i >= 2) || (i < 2 && !strings.Contains(step.Error, "tool call ID")) {
					t.Errorf("tool step %d = %+v", i, step)
				}
			}
		})
	}
}

func TestSubagentMissingCallIDRetriesOnlyWithinBudget(t *testing.T) {
	tool := newToggleTool("lookup")
	provider := &scriptedSubagentProvider{reply: func(_ context.Context, i int, req core.ChatRequest) (*core.ChatResponse, error) {
		if i == 1 {
			if req.ToolChoice != "none" {
				t.Errorf("final turn still allows tool calls: %q", req.ToolChoice)
			}
			for _, msg := range req.Messages {
				if msg.Role == core.RoleAssistant || msg.Role == core.RoleTool {
					t.Errorf("malformed batch reached the next request: %+v", msg)
				}
			}
		}
		return toolCallResponse("", tool.Name(), `{}`), nil
	}}
	engine := &Engine{
		SubagentProvider: provider, SubagentMaxIterations: 2,
		SubagentTools: map[string]ToolExecutor{tool.Name(): tool},
	}
	def := subagent.Definition{Name: "test-agent", Tools: []string{tool.Name()}}
	report, err := engine.RunSubagent(context.Background(), def, SubagentTask{Task: "hello"})
	if err != nil || report.Status != SubagentStatusPartial || report.Iterations != 2 || report.TotalTokens != 30 ||
		provider.calls() != 2 || tool.runs.Load() != 0 {
		t.Fatalf("report=%+v err=%v requests=%d tool-runs=%d", report, err, provider.calls(), tool.runs.Load())
	}
}

func TestSubagentTaskMessagePreservesFilePathWhitespace(t *testing.T) {
	got := subagentTaskMessage(SubagentTask{Task: "look", Files: []string{" \t", "/sandbox/file ", " leading"}}, false)
	const want = "任务：\nlook\n\n相关文件：\n- /sandbox/file \n-  leading"
	if got != want {
		t.Errorf("task message = %q, want %q", got, want)
	}
}
