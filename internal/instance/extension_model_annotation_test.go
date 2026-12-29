//go:build plugins

package instance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
)

func TestModelExtensionStreamAnnotations(t *testing.T) {
	// Azure asynchronous filtering: the last annotation can follow stop.
	const text = `data: {"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":null}]}` + "\n\n"
	const stop = `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":null}` + "\n\n"
	const annotation = `data: {"choices":[{"index":0,"finish_reason":null,"content_filter_results":{"hate":{"filtered":false,"severity":"safe"},"violence":{"filtered":false,"severity":"safe"}},"content_filter_offsets":{"check_offset":2,"start_offset":0,"end_offset":2}}],"usage":null}` + "\n\n"
	const usage = `data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":1}}` + "\n\n"
	const done = "data: [DONE]\n\n"
	for _, provider := range []string{"official", "typescript"} {
		t.Run(provider, func(t *testing.T) {
			m := testManager(t)
			var body atomic.Value
			body.Store(text + stop + annotation + usage + done)
			serve := func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Stream bool `json:"stream"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !req.Stream {
					t.Error("expected stream request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, body.Load().(string))
			}
			var rt *Runtime
			if provider == "official" {
				server := httptest.NewServer(http.HandlerFunc(serve))
				t.Cleanup(server.Close)
				info := create(t, m, "annotated-stream")
				seedInstanceOfficialCatalog(t, m, info.ID, server.URL, "stream")
				if err := m.Enable(info.ID, true); err != nil {
					t.Fatal(err)
				}
				rt = m.instances[info.ID].runtime
				t.Cleanup(func() { _ = rt.assembly.lifecycle.Close() })
			} else {
				rt = modelHTTPRuntime(t, m, serve)
			}
			var requests, tokens int64
			checkUsage := func() {
				t.Helper()
				if n, total := modelUsageTotals(t, rt); n != requests || total != tokens {
					t.Errorf("usage %d/%d, want %d/%d", n, total, requests, tokens)
				}
			}
			if provider == "official" {
				result := rt.Engine.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: "probe"}}, llm.RunContext{
					InstanceID: rt.Engine.InstanceID, SessionID: adapterFixtureSession, ActorPlatform: "fixture", ActorUserID: "fixture-actor",
				})
				if result.Error != nil || result.LLMFailed || result.Content != "ok" {
					t.Errorf("aggregated turn: content=%q failed=%v err=%v", result.Content, result.LLMFailed, result.Error)
				}
				requests, tokens = 1, 6
				checkUsage()
			}
			probe := registerModelProbe(t, rt)
			reply, err := probe.Load().ServiceByName("modelprobe").CallOperation(t.Context(), "stream", nil)
			raw, marshalErr := json.Marshal(reply)
			if err != nil || marshalErr != nil || !strings.Contains(string(raw), `"parts":["ok"]`) || !strings.Contains(string(raw), `"TotalTokens":6`) || strings.Contains(string(raw), "content_filter") {
				t.Errorf("TS consumer: reply=%s err=%v", raw, err)
			}
			requests++
			tokens += 6
			checkUsage()

			p := rt.Engine.Models.Provider(modelservice.WorkloadDialogue, 5*time.Second)
			for _, tc := range []struct {
				name, tail string
				valid      bool
				wantTokens int64
			}{
				{"no usage", annotation + done, true, 0},
				{"usage", annotation + usage + done, true, 6},
				{"filtered", strings.Replace(annotation, `"filtered":false`, `"filtered":true`, 1) + usage + done, false, 0},
				{"late text", strings.Replace(annotation, `"index":0`, `"index":0,"delta":{"content":"late"}`, 1) + done, false, 0},
				{"reopen", annotation + stop + done, false, 0},
				{"missing DONE", annotation + usage, false, 0},
			} {
				body.Store(text + stop + tc.tail)
				var emitted strings.Builder
				out, err := p.Stream(t.Context(), core.ChatRequest{}, func(_ context.Context, delta string) error {
					emitted.WriteString(delta)
					return nil
				})
				if emitted.String() != "ok" {
					t.Errorf("%s: emitted=%q", tc.name, emitted.String())
				}
				if tc.valid {
					requests++
					tokens += tc.wantTokens
					if err != nil || out == nil || out.Message.Content != "ok" {
						t.Errorf("%s: out=%+v err=%v", tc.name, out, err)
					}
				} else if err == nil || out != nil {
					t.Errorf("%s: accepted invalid stream", tc.name)
				}
				checkUsage()
			}
		})
	}
}
