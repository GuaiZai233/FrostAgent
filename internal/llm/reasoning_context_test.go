package llm

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/provider/llm/api"
)

func TestEngineReportsUpstreamContextRejection(t *testing.T) {
	reasoning := strings.Repeat("思", 128000)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests > 1 {
			var req struct {
				Messages []struct {
					Reasoning string `json:"reasoning_content"`
				} `json:"messages"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) < 2 || req.Messages[len(req.Messages)-2].Reasoning != reasoning {
				t.Error("expected full reasoning in the tool continuation request")
			}
			http.Error(w, "context_length_exceeded", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{
				"role": "assistant", "content": nil,
				"reasoning_content": reasoning,
				"tool_calls": []any{map[string]any{
					"id": "synthetic-call", "type": "function",
					"function": map[string]any{"name": "lookup", "arguments": "{}"},
				}},
			}}},
		})
	}))
	defer server.Close()
	engine := &Engine{
		MaxIterations: 3, ModelName: "test-model",
		Provider:     api.NewClient(server.URL, "", api.ChatCompletions, 0),
		ToolRegistry: map[string]ToolExecutor{"lookup": &staticTool{name: "lookup", result: "synthetic-result"}},
	}
	result := engine.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "run lookup"}}, RunContext{})
	if !result.LLMFailed || result.Error == nil || !strings.Contains(result.Error.Error(), "context_length_exceeded") {
		t.Fatalf("expected upstream context rejection, got %v", result.Error)
	}
	if requests != 2 {
		t.Fatalf("provider calls = %d, want 2", requests)
	}
}
