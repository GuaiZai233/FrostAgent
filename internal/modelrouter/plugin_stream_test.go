package modelrouter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/GuaiZai233/FrostAgent/internal/tokenusage"
)

func seedStreamingModel(t *testing.T, server *httptest.Server) *storage.DB {
	t.Helper()
	db := catalogTestDB(t, storage.SQLite)
	catalog := seedCatalog(t, db, server.URL)
	cfg := catalog.Draft()
	cfg.Models[0].Capabilities = []string{" STREAM ", "vision", "tools"}
	if err := catalog.SaveDraft(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.Publish(); err != nil {
		t.Fatal(err)
	}
	routes := NewSQL(db, "instance-a")
	cfg = routes.Draft()
	for _, workload := range []Workload{WorkloadDialogue, WorkloadEmbedding} {
		cfg.GlobalBindings[workload] = Binding{Mode: BindingModel, ModelID: "model-a"}
	}
	if err := routes.SaveDraft(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := routes.Publish(); err != nil {
		t.Fatal(err)
	}
	return db
}

func streamingModel(t *testing.T, server *httptest.Server, timeout time.Duration) (*pluginlife.Manager, *modelservice.Provider, *tokenusage.Store) {
	t.Helper()
	db := seedStreamingModel(t, server)
	usage, err := tokenusage.New(db, "instance-a", "")
	if err != nil {
		t.Fatal(err)
	}
	graph, client := registerModel(t, db, usage)
	ctx := t.Context()
	target, err := client.Snapshot(ctx).Resolve(ctx, modelservice.WorkloadDialogue, modelservice.Scope{})
	if err != nil || !target.Streaming || !target.HasCapability("TOOLS") {
		t.Fatalf("capabilities: %+v %v", target, err)
	}
	return graph, client.Provider(modelservice.WorkloadDialogue, timeout), usage
}

func TestModelServiceStreamBeforeCompletion(t *testing.T) {
	first := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model    string `json:"model"`
			Stream   bool   `json:"stream"`
			Tools    []any  `json:"tools"`
			Messages []struct {
				Content    json.RawMessage `json:"content"`
				ToolCallID string          `json:"tool_call_id"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !body.Stream || body.Model != "upstream-a" || len(body.Messages) != 3 || len(body.Tools) != 1 || body.Messages[2].ToolCallID != "previous" || string(body.Messages[2].Content) != `"result"` {
			t.Error("missing model, tools or tool result")
			return
		}
		var parts []core.ContentPart
		if json.Unmarshal(body.Messages[0].Content, &parts) != nil || len(parts) != 2 || parts[1].ImageURL == nil || parts[1].ImageURL.URL != "data:image/png;base64,eA==" {
			t.Error("multimodal input not delivered")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"一","reasoning_content":"private","tool_calls":[{"index":0,"type":"function","id":"next","function":{"name":"look","arguments":"{"}}]}}]}`+"\n\n")
		w.(http.Flusher).Flush()
		// The response cannot finish unless the caller observes a real delta.
		select {
		case <-first:
		case <-r.Context().Done():
			return
		case <-time.After(3 * time.Second):
			t.Error("first delta buffered until EOF")
			return
		}
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"二","tool_calls":[{"index":0,"function":{"name":"up","arguments":"}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n"+`data: {"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3,"prompt_tokens_details":{"cached_tokens":0}}}`+"\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	_, provider, usage := streamingModel(t, server, 0)
	req := core.ChatRequest{
		Messages: []core.ChatMessage{
			{Role: core.RoleUser, Content: []core.ContentPart{{Type: "text", Text: "input"}, {Type: "image_url", ImageURL: &core.ImageURL{URL: "data:image/png;base64,eA=="}}}},
			{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{{ID: "previous", Type: "function", Function: core.ToolCallFunction{Name: "lookup", Arguments: "{}"}}}},
			{Role: core.RoleTool, ToolCallID: "previous", Content: "result"},
		}, Tools: []core.Tool{{Name: "lookup", Parameters: map[string]any{"type": "object"}}},
	}
	var parts []string
	response, err := provider.Stream(t.Context(), req, func(call context.Context, text string) error {
		if deadline, ok := call.Deadline(); !ok || time.Until(deadline) > 120*time.Second {
			t.Error("default request timeout missing from sink")
		}
		parts = append(parts, text)
		if len(parts) == 1 {
			close(first)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(parts, []string{"一", "二"}) || response.Message.Content != "一二" || len(response.Message.ToolCalls) != 1 || response.Message.ToolCalls[0].Function != (core.ToolCallFunction{Name: "lookup", Arguments: "{}"}) {
		t.Fatal("streamed hidden state or lost content or tool fragments")
	}
	if response.Usage == nil || response.Usage.TotalTokens != 3 || response.Usage.CachedPromptTokens == nil || *response.Usage.CachedPromptTokens != 0 {
		t.Fatal("missing terminal usage")
	}
	stats, err := usage.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var count int64
	for _, row := range stats.Modules {
		count += row.Requests
	}
	if count != 1 {
		t.Fatalf("stream accounted %d requests", count)
	}
}

func TestModelServiceStreamCancellation(t *testing.T) {
	for _, reason := range []string{"caller", "sink", "disable", "consumer", "timeout"} {
		t.Run(reason, func(t *testing.T) {
			closed := make(chan struct{})
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) != 1 {
					t.Error("replayed stream")
					return
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"one\"}}]}\n\n")
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					close(closed)
				case <-time.After(4 * time.Second):
					t.Error("upstream request not canceled")
				}
			}))
			defer server.Close()
			timeout := 5 * time.Second
			if reason == "timeout" {
				timeout = 400 * time.Millisecond
			}
			graph, provider, _ := streamingModel(t, server, timeout)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			seen := make(chan struct{})
			done := make(chan error, 1)
			sink := errors.New("stop sink")
			go func() {
				out, err := provider.Stream(ctx, core.ChatRequest{}, func(call context.Context, _ string) error {
					close(seen)
					if reason == "sink" {
						return sink
					}
					select {
					case <-call.Done():
						if reason == "timeout" && call.Err() != context.DeadlineExceeded {
							t.Errorf("sink timeout: %v", call.Err())
						}
						return call.Err()
					case <-time.After(2 * time.Second):
						t.Error("blocked sink never received cancellation")
						return nil
					}
				})
				if out != nil {
					t.Error("returned incomplete stream")
				}
				done <- err
			}()
			select {
			case <-seen:
			case <-time.After(3 * time.Second):
				t.Fatal("no delta")
			}
			want := sink
			switch reason {
			case "timeout":
				want = context.DeadlineExceeded
			case "caller":
				cancel()
				want = context.Canceled
			case "consumer":
				if err := graph.Disable("reader"); err != nil {
					t.Fatal(err)
				}
				want = pluginlife.ErrRetired
			case "disable":
				if err := graph.Disable(PluginID); err != nil {
					t.Fatal(err)
				}
				if status, _ := graph.Status("reader"); status.State != pluginlife.Waiting {
					t.Fatal("required consumer not suspended")
				}
				want = pluginlife.ErrRetired
			}
			select {
			case err := <-done:
				if !errors.Is(err, want) {
					t.Errorf("stream: %v, want %v", err, want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("stream did not drain")
			}
			select {
			case <-closed:
				if reason == "timeout" && ctx.Err() != nil {
					t.Fatal("request timeout canceled the parent")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("server did not observe cancellation")
			}
		})
	}
}
