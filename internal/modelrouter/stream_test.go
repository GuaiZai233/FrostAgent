package modelrouter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/provider/llm/api"
)

func TestStreamCapabilityRoutesChatCompletions(t *testing.T) {
	const prompt = "Introduce yourself in one sentence."
	const ordinary = `{"model":"test-model","messages":[{"role":"user","content":"` + prompt + `"}]}`
	for _, tc := range []struct {
		name         string
		format       api.Format
		capabilities []string
		stream       bool
	}{
		{"untagged", api.ChatCompletions, []string{"text"}, false},
		{"tagged", api.ChatCompletions, []string{"text", " STREAM "}, true},
		{"tagged legacy", api.Legacy, []string{"stream"}, true},
		{"tagged custom", api.Custom, []string{"stream"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				wire, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read request: %v", err)
					return
				}
				want, accept := ordinary, ""
				if tc.stream {
					want = ordinary[:len(ordinary)-1] + `,"stream":true,"stream_options":{"include_usage":true}}`
					accept = "text/event-stream"
				}
				if string(wire) != want || r.Header.Get("Accept") != accept {
					t.Errorf("body=%s Accept=%q, want %s and %q", wire, r.Header.Get("Accept"), want, accept)
				}
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
					return
				}
				fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`)
			}))
			defer server.Close()

			manager := New(filepath.Join(t.TempDir(), "router.json"))
			cfg := manager.Draft()
			endpoint := Endpoint{ID: "fixture-endpoint", DisplayName: "Fixture endpoint", BaseURL: server.URL, APIFormat: string(tc.format), Enabled: true}
			if tc.format == api.Custom {
				endpoint.BaseURL += "/chat"
			}
			cfg.Endpoints = []Endpoint{endpoint}
			cfg.Models = []Model{{ID: "fixture-model", DisplayName: "Fixture model", EndpointID: endpoint.ID, UpstreamModel: "test-model", Capabilities: tc.capabilities, Enabled: true}}
			cfg.GlobalBindings[WorkloadDialogue] = Binding{Mode: BindingModel, ModelID: "fixture-model"}
			if err := manager.SaveDraft(cfg); err != nil {
				t.Fatal(err)
			}
			if got, _, err := manager.testModel(context.Background(), "fixture-model", "", ""); err != nil || got != "done" {
				t.Fatalf("connectivity test = %q, %v", got, err)
			}
			if _, err := manager.Publish(); err != nil {
				t.Fatal(err)
			}
			resp, err := modelClient(t, manager).Provider(WorkloadDialogue, 0).Chat(context.Background(), core.ChatRequest{
				Messages: []core.ChatMessage{{Role: core.RoleUser, Content: prompt}},
			})
			if err != nil || resp.Message.Content != "done" || calls.Load() != 2 {
				t.Fatalf("routed response = %+v, error=%v, calls=%d", resp, err, calls.Load())
			}
		})
	}
}

// A stream capability does not turn the Responses protocol into Chat SSE.
func TestRoutedResponsesAggregatesAndPropagatesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model  string `json:"model"`
			Stream *bool  `json:"stream"`
			Tools  []struct {
				Name string `json:"name"`
			} `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model != "routed" || body.Stream != nil || r.Header.Get("Accept") == "text/event-stream" || len(body.Tools) != 1 || body.Tools[0].Name != "read" {
			t.Errorf("unexpected Responses request: %+v, %v", body, err)
		}
		switch calls.Add(1) {
		case 1:
			fmt.Fprint(w, `{"status":"completed","output":[{"type":"function_call","name":"read","call_id":"fixture","arguments":"{}"}],"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}`)
		case 2:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		case 3:
			cancel()
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
				t.Error("provider did not cancel HTTP request")
			}
		default:
			t.Error("unexpected retry")
		}
	}))
	defer server.Close()
	manager := New(filepath.Join(t.TempDir(), "router.json"))
	cfg := manager.Draft()
	cfg.Endpoints = []Endpoint{{ID: "ep", DisplayName: "fixture", BaseURL: server.URL, APIFormat: string(api.Responses), Enabled: true}}
	cfg.Models = []Model{{ID: "fixture", DisplayName: "fixture", EndpointID: "ep", UpstreamModel: "routed", Capabilities: []string{"stream"}, Enabled: true}}
	cfg.GlobalBindings[WorkloadDialogue] = Binding{Mode: BindingModel, ModelID: "fixture"}
	if err := manager.SaveDraft(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Publish(); err != nil {
		t.Fatal(err)
	}
	provider := modelClient(t, manager).Provider(WorkloadDialogue, 10*time.Second)
	req := core.ChatRequest{Model: "not-a-route", Messages: []core.ChatMessage{{Role: core.RoleUser, Content: "fixture"}}, Tools: []core.Tool{{Name: "read", Parameters: map[string]any{"type": "object"}}}}
	resp, err := provider.Chat(ctx, req)
	if err != nil || resp == nil || resp.Usage == nil || resp.Usage.TotalTokens != 7 || len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].ID != "fixture" || resp.Message.ToolCalls[0].Function.Name != "read" {
		t.Fatalf("routed Responses call: %+v, %v", resp, err)
	}
	if _, err := provider.Chat(ctx, req); err == nil || calls.Load() != 2 {
		t.Fatalf("failure: %v; calls=%d", err, calls.Load())
	}
	if _, err := provider.Chat(ctx, req); !errors.Is(err, context.Canceled) || calls.Load() != 3 {
		t.Fatalf("cancellation: %v; calls=%d", err, calls.Load())
	}
}
