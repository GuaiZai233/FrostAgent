package modelrouter

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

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
			if got, _, err := manager.TestModel("fixture-model"); err != nil || got != "done" {
				t.Fatalf("connectivity test = %q, %v", got, err)
			}
			if _, err := manager.Publish(); err != nil {
				t.Fatal(err)
			}
			resp, err := manager.Provider(WorkloadDialogue, false, 0).Chat(context.Background(), core.ChatRequest{
				Messages: []core.ChatMessage{{Role: core.RoleUser, Content: prompt}},
			})
			if err != nil || resp.Message.Content != "done" || calls.Load() != 2 {
				t.Fatalf("routed response = %+v, error=%v, calls=%d", resp, err, calls.Load())
			}
		})
	}
}
