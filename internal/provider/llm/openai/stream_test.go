package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

func TestChatStreamAggregatesDeltasAndUsage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req chatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if !req.Stream || req.StreamOptions == nil || !req.StreamOptions.IncludeUsage || r.Header.Get("Accept") != "text/event-stream" {
			t.Errorf("expected streaming with usage, got %+v, Accept=%q", req, r.Header.Get("Accept"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, transportChunk := range []string{
			": heartbeat\r\n\r\nid: fixture\r\nda",
			"ta: {\"choices\":[{\"index\":0,\"delta\":\r\n",
			`data: {"role":"assistant","content":"He","reasoning_content":"step ","tool_calls":[{"index":1,"id":"call-B","type":"function","function":{"name":"look","arguments":"{\"id\":"}}]}}],"usage":null}` + "\r\n\r\n",
			`data: {"choices":[{"index":0,"delta":{"content":"llo","reasoning_content":"one","tool_calls":[{"index":0,"id":"call-A","type":"function","function":{"name":"sea","arguments":"{\"q\":\"fr"}},{"index":1,"function":{"name":"up","arguments":"2}"}}]}}]}` + "\n\n",
			`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"rch","arguments":"ost\"}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n",
			`data: {"choices":[{"index":1,"delta":{"content":"ignored"},"finish_reason":"stop"}]}` + "\n\n",
			`data: {"choices":[],"usage":{"prompt_tokens":12,"completion_tokens":6,"total_tokens":18,"prompt_tokens_details":{"cached_tokens":0}}}` + "\n\ndata: [DO",
			"NE]\n\n",
		} {
			fmt.Fprint(w, transportChunk)
			w.(http.Flusher).Flush()
		}
	}))
	defer server.Close()

	client := NewClient(server.URL, "")
	client.Stream = true
	var observed []*core.Usage
	client.ObserveUsage = func(usage *core.Usage) { observed = append(observed, usage) }
	resp, err := client.Chat(context.Background(), core.ChatRequest{Model: "test-model"})
	if err != nil {
		t.Fatal(err)
	}
	msg := resp.Message
	if msg.Content != "Hello" || msg.Role != core.RoleAssistant || resp.OutputTruncated {
		t.Fatalf("unexpected assistant response: %+v", resp)
	}
	if msg.ProviderState == nil || string(msg.ProviderState.Content) != `"step one"` {
		t.Fatalf("unexpected reasoning state: %+v", msg.ProviderState)
	}
	wantTools := []core.ToolCall{
		{ID: "call-A", Type: "function", Function: core.ToolCallFunction{Name: "search", Arguments: `{"q":"frost"}`}},
		{ID: "call-B", Type: "function", Function: core.ToolCallFunction{Name: "lookup", Arguments: `{"id":2}`}},
	}
	if len(msg.ToolCalls) != len(wantTools) || msg.ToolCalls[0] != wantTools[0] || msg.ToolCalls[1] != wantTools[1] {
		t.Fatalf("tool calls = %+v, want %+v", msg.ToolCalls, wantTools)
	}
	usage := resp.Usage
	if usage == nil || usage.PromptTokens != 12 || usage.CompletionTokens != 6 || usage.TotalTokens != 18 || usage.CachedPromptTokens == nil || *usage.CachedPromptTokens != 0 {
		t.Fatalf("unexpected usage: %+v", usage)
	}
	if len(observed) != 1 || observed[0] != usage {
		t.Fatalf("expected one usage observation, got %+v", observed)
	}
}

func TestChatStreamAcceptsSSEFraming(t *testing.T) {
	for _, tc := range []struct{ name, prefix, eol string }{
		{"leading BOM", "\xef\xbb\xbf", "\n"},
		{"CR only", "", "\r"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, tc.prefix+strings.ReplaceAll("data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\n"+
					"data: {\"choices\":[{\"delta\":{\"content\":\" last\"},\"finish_reason\":\"stop\"}]}\n\n"+
					"data: [DONE]\n\n", "\n", tc.eol))
			}))
			defer server.Close()
			client := NewClient(server.URL, "")
			client.Stream = true
			resp, err := client.Chat(context.Background(), core.ChatRequest{Model: "test-model"})
			if err != nil || resp.Message.Content != "first last" {
				t.Fatalf("Chat returned response=%+v error=%v, want all content", resp, err)
			}
		})
	}
}

func TestChatRejectsFilteredToolsAndObservesUsage(t *testing.T) {
	const message = `{"role":"assistant","content":"filtered","tool_calls":[{"index":0,"id":"call","type":"function","function":{"name":"lookup","arguments":"{}"}}]}`
	const usage = `"usage":{"prompt_tokens":5,"completion_tokens":1}`
	const filtered = `data: {"choices":[{"delta":` + message + `,"finish_reason":"content_filter"}]}` + "\n\n"
	const done = `data: {"choices":[],` + usage + `}` + "\n\ndata: [DONE]\n\n"
	const earlier = `data: {"choices":[{"delta":{"content":"first"}}]}` + "\n\n"
	const later = `data: {"choices":[{"delta":{"content":"later"},"finish_reason":"stop"}]}` + "\n\n"
	for _, tc := range []struct {
		name, body, wantText string
		stream               bool
	}{
		{"ordinary", `{"choices":[{"message":` + message + `,"finish_reason":"content_filter"}],` + usage + `}`, "", false},
		{"filtered frame", filtered + done, "", true},
		{"cannot override filter", earlier + filtered + later + done, "first", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			client := NewClient(server.URL, "")
			client.Stream = tc.stream
			var emitted strings.Builder
			client.EmitText = func(text string) error { emitted.WriteString(text); return nil }
			var observed []*core.Usage
			client.ObserveUsage = func(u *core.Usage) { observed = append(observed, u) }
			out, err := client.Chat(t.Context(), core.ChatRequest{Model: "test-model", Tools: []core.Tool{{Name: "lookup"}, {Name: "stay_silent"}}})
			if err == nil || out != nil || emitted.String() != tc.wantText {
				t.Errorf("filtered response: out=%+v emitted=%q err=%v", out, emitted.String(), err)
			}
			if len(observed) != 1 || observed[0] == nil || observed[0].TotalTokens != 6 {
				t.Errorf("filtered usage: %+v", observed)
			}
		})
	}
}

func TestChatStreamFilterAnnotations(t *testing.T) {
	const annotation = `{"index":0,"finish_reason":null,"content_filter_results":{"hate":{"filtered":false,"severity":"safe"},"violence":{"filtered":false,"severity":"safe"}},"content_filter_offsets":{"check_offset":2,"start_offset":0,"end_offset":2}}`
	const start = `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"length"}]}` + "\n\n"
	const end = `data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":1}}` + "\n\ndata: [DONE]\n\n"
	frame := func(choices string) string { return `data: {"choices":[` + choices + `],"usage":null}` + "\n\n" }
	for _, tc := range []struct {
		name, tail string
		valid      bool
	}{
		{"passing annotations", frame(annotation) + frame(annotation), true},
		{"duplicate choice", frame(annotation + "," + annotation), false},
		{"one category filtered", frame(strings.Replace(annotation, `"filtered":false`, `"filtered":true`, 1)), false},
		{"missing verdict", frame(strings.Replace(annotation, `"filtered":false,`, "", 1)), false},
		{"not a boolean", frame(strings.Replace(annotation, `"filtered":false`, `"filtered":"false"`, 1)), false},
		{"missing offset", frame(strings.Replace(annotation, `"start_offset":0,`, "", 1)), false},
		{"another finish", frame(strings.Replace(annotation, "null", `"stop"`, 1)), false},
		{"late tool", frame(strings.Replace(annotation, `"index":0`, `"index":0,"delta":{"tool_calls":[{"index":0,"id":"late"}]}`, 1)), false},
		{"late text", frame(annotation) + frame(`{"index":0,"delta":{"content":"late"}}`), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var emitted strings.Builder
			out, err := decodeChatStream(strings.NewReader(start+tc.tail+end), func(text string) error {
				emitted.WriteString(text)
				return nil
			})
			if emitted.String() != "ok" || (err == nil) != tc.valid {
				t.Fatalf("emitted=%q err=%v", emitted.String(), err)
			}
			if tc.valid && (len(out.Choices) != 1 || out.Choices[0].FinishReason != "length" || out.Usage == nil || out.Usage.coreUsage(false).TotalTokens != 6) {
				t.Fatal("lost terminal state or usage")
			}
		})
	}
}

func TestChatRejectsInvalidToolFinishes(t *testing.T) {
	const tool = `{"role":"assistant","content":"probe","tool_calls":[{"index":0,"id":"call","type":"function","function":{"name":"lookup","arguments":"{}"}}]}`
	const usage = `"usage":{"prompt_tokens":5,"completion_tokens":1}`
	const done = `data: {"choices":[],` + usage + `}` + "\n\ndata: [DONE]\n\n"
	const stop = `{"index":0,"delta":{"content":"late-text"},"finish_reason":"stop"}`
	const length = `{"index":0,"delta":` + tool + `,"finish_reason":"length"}`
	frame := func(choices string) string { return `data: {"choices":[` + choices + `]}` + "\n\n" }
	for _, tc := range []struct {
		name, body, wantText string
		stream               bool
	}{
		{"ordinary error", `{"choices":[{"message":` + tool + `,"finish_reason":"error"}],` + usage + `}`, "", false},
		{"override length", frame(length) + frame(stop) + done, "probe", true},
		{"append tool", frame(`{"delta":{},"finish_reason":"stop"}`) + frame(`{"delta":`+tool+`,"finish_reason":"stop"}`) + done, "", true},
		{"late delta", frame(length) + frame(`{"delta":{"content":"late"}}`) + done, "probe", true},
		{"duplicate choice", frame(length+","+stop) + done, "", true},
		{"same frame error", frame(stop+`,{"index":0,"finish_reason":"error"}`) + done, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			client := NewClient(server.URL, "")
			client.Stream = tc.stream
			var emitted strings.Builder
			client.EmitText = func(text string) error { emitted.WriteString(text); return nil }
			client.ObserveUsage = func(*core.Usage) { t.Error("failed response observed usage") }
			out, err := client.Chat(t.Context(), core.ChatRequest{Model: "test-model", Tools: []core.Tool{{Name: "lookup"}, {Name: "stay_silent"}}})
			if err == nil || out != nil || emitted.String() != tc.wantText {
				t.Errorf("out=%+v emitted=%q err=%v", out, emitted.String(), err)
			}
		})
	}
}

func TestChatStreamRejectsFailures(t *testing.T) {
	const partial = "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n"
	const finished = "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"
	const done = "data: [DONE]\n\n"
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"non-2xx", http.StatusBadGateway, `{"error":{"message":"upstream unavailable"}}`, "upstream unavailable"},
		{"error envelope", http.StatusOK, partial + "data: {\"error\":{\"message\":\"stream lost\"}}\n\n" + done, "stream lost"},
		{"named error", http.StatusOK, partial + "event: error\ndata: {\"message\":\"request failed\"}\n\n", "request failed"},
		{"provider error code", http.StatusOK, partial + "data: {\"code\":\"InternalError\",\"message\":\"request failed\"}\n\n", "request failed"},
		{"error finish", http.StatusOK, partial + "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"error\"}]}\n\n" + done, "finished with an error"},
		{"malformed json", http.StatusOK, partial + "data: {\n\n" + done, "decode Chat Completions stream event"},
		{"missing DONE", http.StatusOK, partial + finished, "before [DONE]"},
		{"undispatched DONE at EOF", http.StatusOK, partial + finished + strings.TrimSuffix(done, "\n"), "before [DONE]"},
		{"missing finish reason", http.StatusOK, partial + done, "without a finish reason"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			client := NewClient(server.URL, "")
			client.Stream = true
			client.ObserveUsage = func(*core.Usage) { t.Error("failed stream observed usage") }
			resp, err := client.Chat(context.Background(), core.ChatRequest{Model: "test-model", Tools: []core.Tool{{Name: "stay_silent"}}})
			if resp != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Chat returned response=%+v error=%v, want error containing %q", resp, err, tc.want)
			}
			if tc.status != http.StatusOK {
				var upstream *HTTPError
				if !errors.As(err, &upstream) || upstream.StatusCode != tc.status || upstream.Body != tc.body {
					t.Fatalf("lost upstream HTTP error details: %#v", err)
				}
			}
		})
	}
}
