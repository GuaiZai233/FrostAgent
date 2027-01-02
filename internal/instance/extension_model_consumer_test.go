//go:build plugins

package instance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
)

const modelConsumerID = "fixture-model-consumer"

func registerModelProbe(t *testing.T, rt *Runtime) *atomic.Pointer[pluginlife.Run] {
	t.Helper()
	graph := rt.assembly.lifecycle
	script := adapterLoadFixture(t, "extension-model-consumer")
	def, err := NewControlledExtensionDefinition(ExtensionAdapterConfig{
		Runtime: rt, Scope: rt.Scope, Hub: rt.assembly.eventHub,
		Identity: pluginpoc.ExtensionIdentity{Instance: rt.Scope.InstanceID(), PluginID: modelConsumerID, ArtifactID: script.Fixture(), ArtifactDigest: script.Digest()},
		Spec: pluginpoc.ExtensionSpec{
			RequiresServices: []string{modelservice.Name},
			ProvidesServices: []pluginpoc.ExtensionServiceSpec{{Name: "modelprobe", Operations: []string{"chat", "stream", "embed"}}},
		},
		Script: script, SessionAllowed: adapterSessionPolicy(adapterFixtureSession),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, modelConsumerID, pluginlife.Active)
	var probe atomic.Pointer[pluginlife.Run]
	err = graph.Register(t.Context(), pluginlife.Definition{
		ID: "test-model-probe", Version: "1.0.0", Source: pluginlife.Native, RequiresServices: []string{"modelprobe"},
		Activate: func(_ context.Context, run *pluginlife.Run) error { probe.Store(run); return nil },
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, "test-model-probe", pluginlife.Active)
	return &probe
}

func TestModelExtensionOfficialFinish(t *testing.T) {
	const stop = `data: {"choices":[{"delta":{"content":"late-text"},"finish_reason":"stop"}]}` + "\n\n"
	for _, tc := range []struct {
		name, op, toolFinish string
		before, after        string
		wantRequests         int64
	}{
		{"filtered chat", "chat", "content_filter", "", "", 2},
		{"filtered stream", "stream", "content_filter", "", "", 2},
		{"error chat", "chat", "error", "", "", 0},
		{"override length", "stream", "length", "", stop, 0},
		{"append tool after stop", "stream", "stop", stop, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := testManager(t)
			info := create(t, m, "official-finish")
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := requests.Add(1)
				var req struct {
					Stream bool `json:"stream"`
				}
				if json.NewDecoder(r.Body).Decode(&req) != nil || n > 2 || req.Stream != (tc.op == "stream") || r.Header.Get("Authorization") != "Bearer "+modelFixtureOfficialKey {
					t.Error("unexpected official request")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				tool := "get_frostagent_info"
				if n > 1 {
					tool = "ts_echo"
				}
				message := fmt.Sprintf(`{"role":"assistant","content":"probe","tool_calls":[{"index":0,"id":"call","type":"function","function":{"name":%q,"arguments":"{}"}}]}`, tool)
				const usage = `"usage":{"prompt_tokens":5,"completion_tokens":1}`
				if !req.Stream {
					fmt.Fprintf(w, `{"choices":[{"message":%s,"finish_reason":%q}],%s}`, message, tc.toolFinish, usage)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, tc.before)
				fmt.Fprintf(w, `data: {"choices":[{"delta":%s,"finish_reason":%q}]}`+"\n\n", message, tc.toolFinish)
				fmt.Fprint(w, tc.after, `data: {"choices":[],`+usage+`}`+"\n\ndata: [DONE]\n\n")
			}))
			t.Cleanup(server.Close)
			var extra []string
			if tc.op == "stream" {
				extra = []string{"stream"}
			}
			seedInstanceOfficialCatalog(t, m, info.ID, server.URL, extra...)
			if err := m.Enable(info.ID, true); err != nil {
				t.Fatal(err)
			}
			rt := m.instances[info.ID].runtime
			t.Cleanup(func() { _ = rt.assembly.lifecycle.Close() })
			result := rt.Engine.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: "probe"}}, llm.RunContext{
				InstanceID: info.ID, SessionID: adapterFixtureSession, ActorPlatform: "fixture", ActorUserID: "fixture-actor",
			})
			rows, err := rt.Engine.ToolHistory.Export(t.Context())
			if err != nil || len(rows) != 0 || requests.Load() != 1 || result.Error == nil || !result.LLMFailed {
				t.Fatalf("invalid agent turn: tools=%d requests=%d failed=%t history error=%v", len(rows), requests.Load(), result.LLMFailed, err)
			}
			probe := registerModelProbe(t, rt)
			out, err := probe.Load().ServiceByName("modelprobe").CallOperation(t.Context(), tc.op, nil)
			if out != nil || err == nil || requests.Load() != 2 {
				t.Fatalf("TS received invalid %s: out=%v err=%v requests=%d", tc.op, out, err, requests.Load())
			}
			count, total := modelUsageTotals(t, rt)
			if count != tc.wantRequests || total != tc.wantRequests*6 {
				t.Fatalf("usage: requests=%d tokens=%d", count, total)
			}
		})
	}
}

func TestControlledModelExtensionConsumerAcrossProviders(t *testing.T) {
	m := testManager(t)
	info := create(t, m, "model-consumer")
	official := newOfficialModelMock(t)
	seedInstanceOfficialCatalog(t, m, info.ID, official.server.URL)
	if err := m.Enable(info.ID, true); err != nil {
		t.Fatal(err)
	}
	checkModelConsumerAcrossProviders(t, m, m.instances[info.ID].runtime, official)
}

func checkModelConsumerAcrossProviders(t *testing.T, m *Manager, rt *Runtime, official *officialModelMock) {
	t.Helper()
	graph := rt.assembly.lifecycle
	t.Cleanup(func() { _ = graph.Close() })
	probe := registerModelProbe(t, rt)
	invoke := func(operation string, expected ...string) {
		t.Helper()
		adapterWaitState(t, graph, "test-model-probe", pluginlife.Active)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		out, err := probe.Load().ServiceByName("modelprobe").CallOperation(ctx, operation, nil)
		if err != nil {
			t.Fatalf("%s: %v", operation, err)
		}
		body, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		for _, value := range expected {
			if !strings.Contains(string(body), value) {
				t.Fatalf("%s: missing %s in %s", operation, value, body)
			}
		}
		for _, private := range []string{modelFixtureOfficialKey, modelFixtureTSKey, "http://", "provider_state", "api_key"} {
			if strings.Contains(string(body), private) {
				t.Fatal("consumer received provider-private metadata")
			}
		}
	}
	invoke("chat", "official-reply", modelFixtureOfficialMD, `"TotalTokens":3`)
	old := probe.Load().ServiceByName("modelprobe")
	if err := graph.Disable(modelrouter.PluginID); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, modelConsumerID, pluginlife.Waiting)
	ts := newTSModelMock(t)
	modelFixtureDefinition(t, m, rt, graph, ts.server.URL, modelFixturePluginID)
	invoke("chat", "ts-reply", modelFixtureTSModel, `"TotalTokens":5`)
	invoke("stream", `"parts":["stream-default"]`, `"Content":"stream-default"`)
	invoke("embed", `"Vectors":[[1,0],[0,1]]`, `"TotalTokens":4`)
	if out, err := old.CallOperation(t.Context(), "chat", nil); out != nil || !errors.Is(err, pluginlife.ErrRetired) {
		t.Fatalf("old consumer escaped retirement: %v", err)
	}
	if err := graph.Disable(modelFixturePluginID); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, modelConsumerID, pluginlife.Waiting)
	if err := graph.Enable(t.Context(), modelrouter.PluginID); err != nil {
		t.Fatal(err)
	}
	invoke("chat", "official-reply", modelFixtureOfficialMD)
	if official.calls.Load() != 2 || ts.calls.Load() != 3 {
		t.Fatalf("unexpected requests: official=%d TS=%d", official.calls.Load(), ts.calls.Load())
	}
}
