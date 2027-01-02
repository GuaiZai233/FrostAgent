//go:build plugins

package instance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/scheduledtasks"
)

func TestPluginScheduledModelData(t *testing.T) {
	const number = "9007199254740993"
	var requests, queries atomic.Int32
	_, client, _ := taskAgent(t, func() *taskModel {
		return &taskModel{chat: func(_ context.Context, req core.ChatRequest) *core.ChatResponse {
			requests.Add(1)
			if len(req.Tools) != 2 || req.Tools[1].Name != "forecast" {
				t.Error("missing forecast tool")
			} else if raw, err := json.Marshal(req.Tools[1].Parameters); err != nil || string(raw) != `{"properties":{"x":{"const":`+number+`}},"type":"object"}` {
				t.Errorf("schema changed: %s", raw)
			}
			if len(req.Messages) == 2 {
				resp := taskQuery("q")
				resp.Message.Content = []core.ContentPart{{Type: "text", Text: "checking"}}
				resp.Message.ProviderState = &core.ProviderState{Content: json.RawMessage(`"private"`)}
				return resp
			}
			if len(req.Messages) != 4 || req.Messages[2].ProviderState == nil || req.Messages[3].Content != "rain" {
				t.Error("lost segmented continuation")
			}
			reply := taskAnswer("")
			reply.Message.Content = []core.ContentPart{{Type: "text", Text: "rain"}, {Type: "text"}, {Type: "text", Text: "umbrella"}}
			return reply
		}}
	})
	tool := core.Tool{Name: "forecast", Parameters: map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"const": json.Number(number)}}}}
	input := agentservice.ScheduledInput{TaskID: "forecast", Instruction: "weather", Scope: modelservice.Scope{Platform: "test", GroupID: "north"}, Tools: []agentservice.ScheduledTool{{Definition: tool, Call: func(context.Context, string) (string, error) { queries.Add(1); return "rain", nil }}}}
	out, err := client.RunScheduledAgent(t.Context(), input)
	if err != nil || out.Output != "rain\numbrella" || out.Usage != 12 || requests.Load() != 2 || queries.Load() != 1 {
		t.Fatalf("segmented reply: %+v err=%v calls=%d queries=%d", out, err, requests.Load(), queries.Load())
	}
}

// The model supplied a signed call with no native ID. The ID used for the MCP
// round trip must stay internal on both the call and the function response.
func TestPluginScheduledGeminiContinuation(t *testing.T) {
	m := testManager(t)
	m.buildRuntime = managedRuntimeBuilder(func(b *runtimeBuild) error { initRuntimeModels(b); return nil })
	id := create(t, m, "signed-forecast").ID
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var calls, queries atomic.Int32
	connector, tool := scheduledConnector(t, func(context.Context, string) string {
		queries.Add(1)
		return "rain"
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Contents []struct {
				Parts []struct {
					ThoughtSignature string
					FunctionCall     struct {
						Name string
						ID   json.RawMessage
					}
					FunctionResponse struct {
						Name     string
						ID       json.RawMessage
						Response struct{ Output string }
					}
				}
			}
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			http.Error(w, "invalid request", 400)
			return
		}
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n%2 == 1 {
			if len(body.Contents) != 1 {
				t.Error("replayed another task")
			}
			fmt.Fprintf(w, `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":%q,"args":{}},"thoughtSignature":"signed-%d"}]},"finishReason":"STOP"}],"usageMetadata":{"totalTokenCount":5}}`, tool.Definition.Name, n)
			return
		}
		if len(body.Contents) != 3 || len(body.Contents[1].Parts) != 1 || len(body.Contents[2].Parts) != 1 {
			http.Error(w, "missing continuation", 400)
			return
		}
		part, result := body.Contents[1].Parts[0], body.Contents[2].Parts[0].FunctionResponse
		if part.ThoughtSignature != fmt.Sprintf("signed-%d", n-1) || part.FunctionCall.Name != tool.Definition.Name || part.FunctionCall.ID != nil || result.ID != nil || result.Name != tool.Definition.Name || result.Response.Output != "rain" {
			t.Errorf("request %d: signed=%t addedCallID=%t addedResultID=%t", n, part.ThoughtSignature != "", part.FunctionCall.ID != nil, result.ID != nil)
			http.Error(w, "invalid signed continuation", 400)
			return
		}
		fmt.Fprint(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"done"}]},"finishReason":"STOP"}],"usageMetadata":{"totalTokenCount":7}}`)
	}))
	t.Cleanup(server.Close)
	seedInstanceOfficialCatalog(t, m, id, server.URL)
	shared := modelrouter.NewSQL(m.db, "")
	catalog := shared.Draft()
	catalog.Endpoints[0].APIFormat = "gemini_generate_content"
	catalog.Endpoints[0].BaseURL = server.URL
	must(shared.SaveDraft(catalog))
	_, err := shared.Publish()
	must(err)
	rt := enabledRuntime(t, m, id)
	graph := rt.assembly.lifecycle
	var client agentservice.Client
	must(graph.Register(ctx, agentservice.LegacyConsumer("test", &client), true))
	service := newScheduledTasks(m.db, id, client.RunScheduledAgent, connector, nil, rt.Scope)
	task, err := service.Create(ctx, scheduledtasks.Task{Name: "weather", Kind: "agent", Cron: "0 9 * * *", Timezone: "UTC", Platform: "qq", MessageType: "group", TargetID: "1234", Content: "weather", Tools: []string{tool.ID}})
	must(err)
	preview := func(round int32) {
		t.Helper()
		adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
		out, err := service.Preview(ctx, task.ID)
		if err != nil || out.Output != "done" || out.Usage != 12 || calls.Load() != round*2 || queries.Load() != round {
			t.Errorf("round %d: %+v err=%v requests=%d queries=%d", round, out, err, calls.Load(), queries.Load())
		}
	}
	official := llm.AgentPlugin{Scope: rt.Scope, Security: rt.security}.Definition("test")
	must(graph.Register(ctx, official, true))
	preview(1)
	must(graph.Disable(official.ID))
	guest := agentFixture(t, rt, func(context.Context, pluginpoc.CapabilityRequest) (string, error) { return "true", nil })
	must(m.RegisterControlledAgent(ctx, guest))
	preview(2)
	must(graph.Disable(guest.Identity.PluginID))
	must(graph.Enable(ctx, official.ID))
	preview(3)
}
