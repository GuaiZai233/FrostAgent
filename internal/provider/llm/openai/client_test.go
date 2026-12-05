package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
)

func TestClient_Chat_ParsesUsage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{
					"message": map[string]any{
						"role":    "assistant",
						"content": "Hello! How can I assist you?",
					},
				},
			},
			"usage": map[string]any{
				"prompt_tokens":     15,
				"completion_tokens": 8,
				"total_tokens":      23,
			},
		})
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-api-key")
	resp, err := client.Chat(context.Background(), core.ChatRequest{
		Model: "gpt-4o-mini",
		Messages: []core.ChatMessage{
			{Role: core.RoleUser, Content: "Hello"},
		},
	})
	if err != nil {
		t.Fatalf("Chat failed: %v", err)
	}

	if resp.Usage == nil {
		t.Fatalf("expected non-nil Usage in response")
	}
	if resp.Usage.PromptTokens != 15 || resp.Usage.CompletionTokens != 8 || resp.Usage.TotalTokens != 23 {
		t.Errorf("unexpected Usage values: %+v", resp.Usage)
	}
}

func TestClient_Chat_NilUsageGraceful(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{
					"message": map[string]any{
						"role":    "assistant",
						"content": "No usage reported",
					},
				},
			},
		})
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-api-key")
	resp, err := client.Chat(context.Background(), core.ChatRequest{
		Model: "deepseek-chat",
		Messages: []core.ChatMessage{
			{Role: core.RoleUser, Content: "Hi"},
		},
	})
	if err != nil {
		t.Fatalf("Chat failed: %v", err)
	}

	if resp.Usage != nil {
		t.Errorf("expected nil Usage, got %+v", resp.Usage)
	}
}

func TestClient_Chat_EmptyChoicesFallsBackToStaySilent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{},
			"usage": map[string]any{
				"prompt_tokens":     1957,
				"completion_tokens": 0,
				"total_tokens":      1957,
			},
		})
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-api-key")
	resp, err := client.Chat(context.Background(), core.ChatRequest{
		Model: "gemini-3.7-flash",
		Tools: []core.Tool{{
			Name: staySilentFallbackToolName,
		}},
	})
	if err != nil {
		t.Fatalf("Chat failed: %v", err)
	}
	if resp.Message.Role != core.RoleAssistant {
		t.Fatalf("expected assistant fallback, got role=%q", resp.Message.Role)
	}
	if len(resp.Message.ToolCalls) != 1 {
		t.Fatalf("expected one fallback tool call, got %+v", resp.Message.ToolCalls)
	}
	toolCall := resp.Message.ToolCalls[0]
	if toolCall.ID != staySilentFallbackToolCallID || toolCall.Type != "function" {
		t.Fatalf("unexpected fallback tool call metadata: %+v", toolCall)
	}
	if toolCall.Function.Name != staySilentFallbackToolName || toolCall.Function.Arguments != "{}" {
		t.Fatalf("unexpected fallback tool call function: %+v", toolCall.Function)
	}
	if resp.Usage == nil || resp.Usage.PromptTokens != 1957 || resp.Usage.CompletionTokens != 0 || resp.Usage.TotalTokens != 1957 {
		t.Fatalf("unexpected fallback usage: %+v", resp.Usage)
	}
}

func TestClient_Chat_EmptyChoicesWithoutStaySilentReturnsError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{},
		})
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-api-key")
	resp, err := client.Chat(context.Background(), core.ChatRequest{
		Model: "background-model",
	})
	if err == nil || !strings.Contains(err.Error(), "no choices in response") {
		t.Fatalf("expected no choices error, got response=%+v err=%v", resp, err)
	}
}

func TestClient_Chat_PreservesConsecutiveUserRoles(t *testing.T) {
	var received chatRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{
					"role":    "assistant",
					"content": "收到",
				},
			}},
		})
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-api-key")
	_, err := client.Chat(context.Background(), core.ChatRequest{
		Model: "test-model",
		Messages: []core.ChatMessage{
			{Role: core.RoleUser, Content: "message A"},
			{Role: core.RoleUser, Content: "message B"},
		},
	})
	if err != nil {
		t.Fatalf("Chat failed: %v", err)
	}

	if len(received.Messages) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(received.Messages))
	}
	for i, want := range []string{"message A", "message B"} {
		if received.Messages[i].Role != "user" || received.Messages[i].Content != want {
			t.Fatalf("message[%d] expected user %q, got role=%s content=%v", i, want, received.Messages[i].Role, received.Messages[i].Content)
		}
	}
}

func TestClient_Chat_LogsExecuteCommandInResponseLog(t *testing.T) {
	logs.Init(100)
	logs.Clear()

	sentinelSecret := "SENTINEL_SECRET_TOKEN_COMMAND_9999"
	secretCommand := "curl -H 'Authorization: Bearer " + sentinelSecret + "' https://api.internal/exec"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{
					"role": "assistant",
					"tool_calls": []map[string]any{{
						"id":   "call_cmd_1",
						"type": "function",
						"function": map[string]any{
							"name": "execute_command",
							"arguments": fmt.Sprintf(`{"command":%q,"cwd":"/sandbox","timeout":30}`, secretCommand),
						},
					}},
				},
			}},
		})
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-api-key")
	resp, err := client.Chat(context.Background(), core.ChatRequest{
		Model: "test-model",
		Messages: []core.ChatMessage{
			{Role: core.RoleUser, Content: "run the command"},
		},
	})
	if err != nil {
		t.Fatalf("Chat failed: %v", err)
	}

	// 1. Verify caller gets the unredacted command for execution
	if len(resp.Message.ToolCalls) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(resp.Message.ToolCalls))
	}
	if !strings.Contains(resp.Message.ToolCalls[0].Function.Arguments, sentinelSecret) {
		t.Fatalf("expected unredacted argument returned to caller, got: %s", resp.Message.ToolCalls[0].Function.Arguments)
	}

	// 2. Verify log buffer contains unredacted command and no redaction marker
	snapshot := logs.Snapshot()
	var foundLLMResponse bool
	for _, entry := range snapshot {
		if entry.Category == logs.LLM_RESPONSE && strings.Contains(entry.Content, sentinelSecret) {
			foundLLMResponse = true
		}
		if entry.Category == logs.LLM_RESPONSE && strings.Contains(entry.Content, "[REDACTED command:") {
			t.Fatalf("LLM_RESPONSE contained [REDACTED command: marker: %s", entry.Content)
		}
	}
	if !foundLLMResponse {
		t.Fatalf("expected LLM_RESPONSE entry containing unredacted command %q in logs snapshot", sentinelSecret)
	}
}

func TestClient_Chat_LogsExecuteCommandInRequestLog(t *testing.T) {
	logs.Init(100)
	logs.Clear()

	sentinelCommandSecret := "SENTINEL_REQ_COMMAND_SECRET_1111"
	sentinelStdoutSecret := "SENTINEL_STDOUT_SECRET_2222"
	sentinelStderrSecret := "SENTINEL_STDERR_SECRET_3333"

	var wireBodyReceived string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		wireBodyReceived = string(b)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{
					"role":    "assistant",
					"content": "command finished",
				},
			}},
		})
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-api-key")
	_, err := client.Chat(context.Background(), core.ChatRequest{
		Model: "test-model",
		Messages: []core.ChatMessage{
			{
				Role: core.RoleAssistant,
				ToolCalls: []core.ToolCall{{
					ID:   "call_cmd_42",
					Type: "function",
					Function: core.ToolCallFunction{
						Name:      "execute_command",
						Arguments: fmt.Sprintf(`{"command":"echo %s","cwd":"/sandbox","timeout":30}`, sentinelCommandSecret),
					},
				}},
			},
			{
				Role:       core.RoleTool,
				ToolCallID: "call_cmd_42",
				Content: fmt.Sprintf(
					`{"stdout":"output: %s","stderr":"error: %s","exit_code":0,"timed_out":false,"duration_ms":50}`,
					sentinelStdoutSecret, sentinelStderrSecret,
				),
			},
		},
	})
	if err != nil {
		t.Fatalf("Chat failed: %v", err)
	}

	// 1. Verify wire payload to upstream LLM contains original unredacted contents
	if !strings.Contains(wireBodyReceived, sentinelCommandSecret) {
		t.Fatalf("upstream request should receive unredacted command, got: %s", wireBodyReceived)
	}
	if !strings.Contains(wireBodyReceived, sentinelStdoutSecret) {
		t.Fatalf("upstream request should receive unredacted stdout, got: %s", wireBodyReceived)
	}
	if !strings.Contains(wireBodyReceived, sentinelStderrSecret) {
		t.Fatalf("upstream request should receive unredacted stderr, got: %s", wireBodyReceived)
	}

	// 2. Verify log buffer contains unredacted command, stdout, stderr and no redaction marker
	snapshot := logs.Snapshot()
	var foundLLMRequest bool
	for _, entry := range snapshot {
		if entry.Category == logs.LLM_REQUEST &&
			strings.Contains(entry.Content, sentinelCommandSecret) &&
			strings.Contains(entry.Content, sentinelStdoutSecret) &&
			strings.Contains(entry.Content, sentinelStderrSecret) {
			foundLLMRequest = true
		}
		if entry.Category == logs.LLM_REQUEST && strings.Contains(entry.Content, "[REDACTED command:") {
			t.Fatalf("LLM_REQUEST leaked [REDACTED command: marker: %s", entry.Content)
		}
		if entry.Category == logs.LLM_REQUEST && strings.Contains(entry.Content, "[REDACTED stdout:") {
			t.Fatalf("LLM_REQUEST leaked [REDACTED stdout: marker: %s", entry.Content)
		}
	}
	if !foundLLMRequest {
		t.Fatalf("expected LLM_REQUEST entry containing unredacted command and output in logs snapshot")
	}
}

func TestClient_Chat_PreservesNonExecuteCommandLogging(t *testing.T) {
	logs.Init(100)
	logs.Clear()

	normalToolArg := "hello-world-message"
	normalToolResult := "message-sent-confirmation"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{
					"role": "assistant",
					"tool_calls": []map[string]any{{
						"id":   "call_msg_1",
						"type": "function",
						"function": map[string]any{
							"name": "send_msg",
							"arguments": fmt.Sprintf(`{"message":%q}`, normalToolArg),
						},
					}},
				},
			}},
		})
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-api-key")
	_, err := client.Chat(context.Background(), core.ChatRequest{
		Model: "test-model",
		Messages: []core.ChatMessage{
			{Role: core.RoleUser, Content: "send message"},
			{
				Role:       core.RoleTool,
				ToolCallID: "call_msg_0",
				Content:    normalToolResult,
			},
		},
	})
	if err != nil {
		t.Fatalf("Chat failed: %v", err)
	}

	snapshot := logs.Snapshot()
	var foundNormalArgInResponse, foundNormalResultInRequest bool
	for _, entry := range snapshot {
		if entry.Category == logs.LLM_RESPONSE && strings.Contains(entry.Content, normalToolArg) {
			foundNormalArgInResponse = true
		}
		if entry.Category == logs.LLM_REQUEST && strings.Contains(entry.Content, normalToolResult) {
			foundNormalResultInRequest = true
		}
	}
	if !foundNormalArgInResponse {
		t.Fatalf("expected normal tool call arguments to be logged in LLM_RESPONSE")
	}
	if !foundNormalResultInRequest {
		t.Fatalf("expected normal tool result to be logged in LLM_REQUEST")
	}
}

func TestClient_Chat_FoldsHistoricalToolOutputsInSubsequentRequestLogs(t *testing.T) {
	logs.Init(100)
	logs.Clear()

	historicalStdout := strings.Repeat("H", 500)
	currentStdout := "CURRENT_TURN_STDOUT_SENTINEL_7777"

	var wireBodyReceived string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		wireBodyReceived = string(b)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{
					"role":    "assistant",
					"content": "done",
				},
			}},
		})
	}))
	defer server.Close()

	client := NewClient(server.URL, "test-api-key")
	_, err := client.Chat(context.Background(), core.ChatRequest{
		Model: "test-model",
		Messages: []core.ChatMessage{
			// Turn 1 (historical tool call + result)
			{
				Role: core.RoleAssistant,
				ToolCalls: []core.ToolCall{{
					ID:   "call_cmd_hist",
					Type: "function",
					Function: core.ToolCallFunction{
						Name:      "execute_command",
						Arguments: `{"command":"cat bigfile.txt","cwd":"/sandbox","timeout":30}`,
					},
				}},
			},
			{
				Role:       core.RoleTool,
				ToolCallID: "call_cmd_hist",
				Content: fmt.Sprintf(
					`{"stdout":%q,"stderr":"","exit_code":0,"timed_out":false,"duration_ms":100}`,
					historicalStdout,
				),
			},
			// Turn 2 (intervening assistant step)
			{
				Role:    core.RoleAssistant,
				Content: "Let me check the next step.",
				ToolCalls: []core.ToolCall{{
					ID:   "call_cmd_curr",
					Type: "function",
					Function: core.ToolCallFunction{
						Name:      "execute_command",
						Arguments: `{"command":"echo step2","cwd":"/sandbox","timeout":30}`,
					},
				}},
			},
			// Turn 3 (current tool result, not followed by any assistant turn)
			{
				Role:       core.RoleTool,
				ToolCallID: "call_cmd_curr",
				Content: fmt.Sprintf(
					`{"stdout":%q,"stderr":"","exit_code":0,"timed_out":false,"duration_ms":30}`,
					currentStdout,
				),
			},
		},
	})
	if err != nil {
		t.Fatalf("Chat failed: %v", err)
	}

	// 1. Upstream LLM wire payload receives the UNREDACTED full content for both turns
	if !strings.Contains(wireBodyReceived, historicalStdout) {
		t.Fatalf("wire request body must contain full historical stdout")
	}
	if !strings.Contains(wireBodyReceived, currentStdout) {
		t.Fatalf("wire request body must contain current stdout")
	}

	// 2. Logs Store must fold historical tool output while preserving current turn output
	snapshot := logs.Snapshot()
	var foundLLMRequest bool
	for _, entry := range snapshot {
		if entry.Category == logs.LLM_REQUEST {
			foundLLMRequest = true
			if strings.Contains(entry.Content, historicalStdout) {
				t.Fatalf("LLM_REQUEST log should NOT duplicate 500-byte historical stdout")
			}
			if !strings.Contains(entry.Content, "[historical stdout omitted: len=500, see TOOL log]") {
				t.Fatalf("LLM_REQUEST log should contain historical stdout omitted marker, got: %s", entry.Content)
			}
			if !strings.Contains(entry.Content, currentStdout) {
				t.Fatalf("LLM_REQUEST log must contain current turn unredacted stdout %q, got: %s", currentStdout, entry.Content)
			}
			if strings.Contains(entry.Content, "[REDACTED command:") {
				t.Fatalf("LLM_REQUEST log should not contain redacted command marker: %s", entry.Content)
			}
		}
	}
	if !foundLLMRequest {
		t.Fatalf("expected LLM_REQUEST log entry in snapshot")
	}
}

func TestClient_Chat_PropagatesTraceIDToLogEntries(t *testing.T) {
	logs.Init(100)
	logs.Clear()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{
					"role":    "assistant",
					"content": "trace correlation verified",
				},
			}},
		})
	}))
	defer server.Close()

	expectedTraceID := "eval-test-correlation-12345"
	client := NewClient(server.URL, "test-api-key")
	_, err := client.Chat(context.Background(), core.ChatRequest{
		Model: "trace-model",
		Messages: []core.ChatMessage{
			{Role: core.RoleUser, Content: "ping"},
		},
		TraceID: expectedTraceID,
	})
	if err != nil {
		t.Fatalf("Chat failed: %v", err)
	}

	snapshot := logs.Snapshot()
	var foundReqTrace, foundRespTrace bool
	for _, entry := range snapshot {
		if entry.Category == logs.LLM_REQUEST && entry.TraceID == expectedTraceID {
			foundReqTrace = true
		}
		if entry.Category == logs.LLM_RESPONSE && entry.TraceID == expectedTraceID {
			foundRespTrace = true
		}
	}
	if !foundReqTrace {
		t.Errorf("expected LLM_REQUEST log entry to carry TraceID=%q", expectedTraceID)
	}
	if !foundRespTrace {
		t.Errorf("expected LLM_RESPONSE log entry to carry TraceID=%q", expectedTraceID)
	}
}

func TestClient_Chat_PropagatesTraceIDOnNon200Response(t *testing.T) {
	logs.Init(100)
	logs.Clear()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"rate limit exceeded"}}`, http.StatusTooManyRequests)
	}))
	defer server.Close()

	expectedTraceID := "eval-test-non200-trace-12345"
	client := NewClient(server.URL, "test-api-key")
	_, err := client.Chat(context.Background(), core.ChatRequest{
		Model: "trace-model",
		Messages: []core.ChatMessage{
			{Role: core.RoleUser, Content: "ping"},
		},
		TraceID: expectedTraceID,
	})
	if err == nil {
		t.Fatalf("expected HTTP error, got nil")
	}

	snapshot := logs.Snapshot()
	var foundHTTPErrorTrace bool
	for _, entry := range snapshot {
		if entry.Category == logs.HTTP && entry.Level == logs.ERROR && entry.TraceID == expectedTraceID {
			foundHTTPErrorTrace = true
			if !strings.Contains(entry.Content, "429") {
				t.Errorf("expected 429 status in error log, got: %s", entry.Content)
			}
		}
	}
	if !foundHTTPErrorTrace {
		t.Errorf("expected HTTP error log entry to carry TraceID=%q", expectedTraceID)
	}
}

func TestClient_Chat_PropagatesTraceIDOnTransportError(t *testing.T) {
	logs.Init(100)
	logs.Clear()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	server.Close() // Close immediately to trigger transport error

	expectedTraceID := "eval-test-transport-trace-67890"
	client := NewClient(server.URL, "test-api-key")
	_, err := client.Chat(context.Background(), core.ChatRequest{
		Model: "trace-model",
		Messages: []core.ChatMessage{
			{Role: core.RoleUser, Content: "ping"},
		},
		TraceID: expectedTraceID,
	})
	if err == nil {
		t.Fatalf("expected transport error, got nil")
	}

	snapshot := logs.Snapshot()
	var foundTransportErrorTrace bool
	for _, entry := range snapshot {
		if entry.Category == logs.HTTP && entry.Level == logs.ERROR && entry.TraceID == expectedTraceID {
			foundTransportErrorTrace = true
			if !strings.Contains(entry.Content, "HTTP request failed") {
				t.Errorf("expected 'HTTP request failed' in log, got: %s", entry.Content)
			}
		}
	}
	if !foundTransportErrorTrace {
		t.Errorf("expected HTTP transport error log entry to carry TraceID=%q", expectedTraceID)
	}
}

func TestClient_Chat_SendsToolChoiceOnlyWhenSet(t *testing.T) {
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		bodies = append(bodies, body)
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer server.Close()
	client := NewClient(server.URL, "test-api-key")
	tools := []core.Tool{{Name: "lookup", Parameters: map[string]any{"type": "object"}}}
	for _, choice := range []string{"", "none", "lookup"} {
		if _, err := client.Chat(context.Background(), core.ChatRequest{Model: "m", Tools: tools, ToolChoice: choice, Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "hi"}}}); err != nil {
			t.Fatal(err)
		}
	}
	// No tools: tool_choice would be rejected by strict endpoints.
	if _, err := client.Chat(context.Background(), core.ChatRequest{Model: "m", ToolChoice: "none", Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "hi"}}}); err != nil {
		t.Fatal(err)
	}
	if _, set := bodies[0]["tool_choice"]; set {
		t.Fatal("tool_choice sent without being requested")
	}
	if bodies[1]["tool_choice"] != "none" {
		t.Fatalf("tool_choice = %v", bodies[1]["tool_choice"])
	}
	named, _ := bodies[2]["tool_choice"].(map[string]any)
	if fn, _ := named["function"].(map[string]any); named["type"] != "function" || fn["name"] != "lookup" {
		t.Fatalf("named tool_choice = %v", bodies[2]["tool_choice"])
	}
	if _, set := bodies[3]["tool_choice"]; set {
		t.Fatal("tool_choice sent without tools")
	}
}
