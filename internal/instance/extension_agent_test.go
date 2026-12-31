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

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/pluginstorage"
	"github.com/GuaiZai233/FrostAgent/internal/scheduledtasks"
)

const forecastData = "rain-"

func agentFixture(t *testing.T, rt *Runtime, authorize func(context.Context, pluginpoc.CapabilityRequest) (string, error)) AgentExtensionAdapterConfig {
	t.Helper()
	script := adapterLoadFixture(t, "extension-agent")
	return AgentExtensionAdapterConfig{Runtime: rt, Script: script,
		Identity: pluginpoc.ExtensionIdentity{Instance: rt.Scope.InstanceID(), PluginID: "community-agent", ArtifactID: script.Fixture(), ArtifactDigest: script.Digest()},
		Spec: pluginpoc.ExtensionSpec{ProvidesServices: []pluginpoc.ExtensionServiceSpec{{Name: agentservice.Name, Operations: []string{"scheduled"}}},
			RequiresServices: []string{modelservice.Name, pluginstorage.ServiceName}, Capabilities: []string{"agent.query"}},
		GrantedCapabilities: []string{"agent.query"}, Gate: pluginpoc.NewCapabilityGate(pluginpoc.CapabilityHandlerFunc(authorize))}
}

// This instance never registers or constructs the native agent. Both sides of
// the model call run in separate VMs under the original scheduler deadline.
func TestPluginScheduledTypeScriptColdStart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	m := testManager(t)
	m.buildRuntime = managedRuntimeBuilder(func(b *runtimeBuild) error { initRuntimeModels(b); return nil })
	id := create(t, m, "guest-only").ID
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(m.Enable(id, true))
	rt := m.instances[id].runtime
	graph := rt.assembly.lifecycle
	if _, ok := graph.Status(llm.AgentPluginID); ok || rt.Engine != nil {
		t.Fatal("unexpected native agent")
	}
	must(graph.Disable(modelrouter.PluginID))
	var client agentservice.Client
	must(graph.Register(ctx, agentservice.LegacyConsumer("test", &client), true))
	var queries, requests atomic.Int32
	var deny, disable, edit atomic.Bool
	var service *scheduledtasks.Service
	var task scheduledtasks.Task
	connector, tool := scheduledConnector(t, func(call context.Context, _ string) string {
		queries.Add(1)
		if edit.Load() {
			revised := task
			revised.Name = "edited"
			if _, err := service.Update(call, task.ID, revised); err != nil {
				t.Error(err)
			}
		}
		return "rain"
	})
	cfg := agentFixture(t, rt, func(call context.Context, req pluginpoc.CapabilityRequest) (string, error) {
		if req.Input != fmt.Sprintf(`[%q]`, tool.Definition.Name) {
			t.Error("unexpected capability payload")
		}
		if deny.Load() {
			return "false", nil
		}
		if disable.Load() {
			return "true", connector.SetServerEnabled(call, "weather", false)
		}
		return "true", nil
	})
	must(m.RegisterControlledAgent(ctx, cfg))
	adapterWaitState(t, graph, cfg.Identity.PluginID, pluginlife.Waiting)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct{ Role, Content string }
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || len(body.Messages) < 2 || r.Header.Get("Authorization") != "Bearer "+modelFixtureTSKey {
			t.Error("bad request from community model")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if requests.Add(1) == 1 {
			select {
			case <-r.Context().Done():
				t.Error("model wait spent the VM budget")
				return
			case <-time.After(4 * time.Second):
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if last := body.Messages[len(body.Messages)-1]; last.Role == "tool" {
			if !strings.Contains(last.Content, "rain") {
				t.Error("no forecast in continuation")
			}
			fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"rain confirmed"}}],"usage":{"total_tokens":7}}`)
			return
		}
		fmt.Fprintf(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"q","type":"function","function":{"name":%q,"arguments":"{}"}}]}}],"usage":{"total_tokens":5}}`, tool.Definition.Name)
	}))
	t.Cleanup(server.Close)
	modelFixtureDefinition(t, m, rt, graph, server.URL, modelFixturePluginID)
	adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
	service = newScheduledTasks(m.db, id, client.RunScheduledAgent, connector, nil, rt.Scope)
	var err error
	task, err = service.Create(ctx, scheduledtasks.Task{Name: "cold", Kind: "agent", Cron: "0 9 * * *", Timezone: "UTC", Platform: "qq", MessageType: "group", TargetID: "1234", Content: "weather", Tools: []string{tool.ID}})
	must(err)
	if out, err := service.Preview(ctx, task.ID); err != nil || out.Output != "rain confirmed" || out.Usage != 12 || out.Model != modelFixtureTSModel || queries.Load() != 1 || requests.Load() != 2 {
		t.Fatalf("guest-only preview: %+v %v queries=%d requests=%d", out, err, queries.Load(), requests.Load())
	}
	for i, flag := range []*atomic.Bool{&deny, &edit, &disable} {
		flag.Store(true)
		out, err := service.Preview(ctx, task.ID)
		flag.Store(false)
		if err == nil || out.Output != "" || out.Silent || out.Usage != 5 || requests.Load() != int32(3+i) || queries.Load() != int32(min(1+i, 2)) || (flag == &edit && !errors.Is(err, scheduledtasks.ErrConflict)) {
			t.Fatalf("denied query %d: %+v %v queries=%d requests=%d", i, out, err, queries.Load(), requests.Load())
		}
	}
	if _, ok := graph.Status(llm.AgentPluginID); ok || rt.Engine != nil {
		t.Fatal("constructed native agent on failure")
	}
	if count, tokens := modelUsageTotals(t, rt); count != 5 || tokens != 27 {
		t.Fatalf("charged %d requests, %d tokens", count, tokens)
	}
}

func forecastEndpoint(t *testing.T, toolName string, calls, guestCalls *atomic.Int32) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string
			Messages []struct {
				Role    string
				Content any
				ID      string                `json:"tool_call_id"`
				Calls   []struct{ ID string } `json:"tool_calls"`
			}
			Tools []struct{ Function struct{ Name string } }
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Messages) < 2 || len(req.Tools) == 0 || !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			t.Error("invalid request")
			http.Error(w, "bad request", 400)
			return
		}
		key := modelFixtureOfficialKey
		if req.Model == modelFixtureTSModel {
			key = modelFixtureTSKey
		} else if req.Model != modelFixtureOfficialMD {
			t.Error("unexpected model")
		}
		if r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("model credentials crossed providers")
			http.Error(w, "denied", 403)
			return
		}
		calls.Add(1)
		if strings.Contains(fmt.Sprint(req.Messages[0].Content), "Community forecast") {
			guestCalls.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		last := req.Messages[len(req.Messages)-1]
		if last.Role == "user" && strings.Contains(fmt.Sprint(last.Content), "check forecast") {
			if req.Tools[len(req.Tools)-1].Function.Name != toolName {
				t.Error("missing authorized tool")
			}
			fmt.Fprintf(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,"tool_calls":[{"id":"forecast-call","type":"function","function":{"name":%q,"arguments":"{\"day\":\"today\"}"}}]}}],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`, toolName)
			return
		}
		previous := req.Messages[len(req.Messages)-2]
		if last.Role != "tool" || last.ID != "forecast-call" || !strings.Contains(fmt.Sprint(last.Content), forecastData+strings.Repeat("x", 5000)) || previous.Role != "assistant" || len(previous.Calls) != 1 || previous.Calls[0].ID != last.ID {
			t.Errorf("incomplete query continuation, role=%s bytes=%d", last.Role, len(fmt.Sprint(last.Content)))
			http.Error(w, "unconfirmed forecast", 400)
			return
		}
		fmt.Fprintf(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"umbrella via %s"}}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`, req.Model)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestPluginScheduledTypeScriptAgent(t *testing.T) {
	m := testManager(t)
	m.buildRuntime = managedRuntimeBuilder(func(b *runtimeBuild) error { initRuntimeModels(b); return nil })
	ctx := t.Context()
	id := create(t, m, "replace-agent").ID
	var hits, calls, permits, guestCalls atomic.Int32
	connector, tool := scheduledConnector(t, func(_ context.Context, args string) string {
		if !strings.Contains(args, "today") {
			t.Error("query lost the model's arguments")
		}
		hits.Add(1)
		return forecastData + strings.Repeat("x", 5000)
	})
	endpoint := forecastEndpoint(t, tool.Definition.Name, &calls, &guestCalls)
	seedInstanceOfficialCatalog(t, m, id, endpoint)
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	graph := rt.assembly.lifecycle
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var agent agentservice.Client
	must(graph.Register(ctx, agentservice.LegacyConsumer("test", &agent), true))
	service := newScheduledTasks(m.db, id, agent.RunScheduledAgent, connector, nil, rt.Scope)
	task, err := service.Create(ctx, scheduledtasks.Task{Name: "weather", Kind: "agent", Cron: "0 9 * * *", Timezone: "UTC", Platform: "qq", MessageType: "group", TargetID: "1234", Content: "check forecast", Tools: []string{tool.ID}})
	must(err)
	preview := func(model string, turns int32) {
		t.Helper()
		out, err := service.Preview(ctx, task.ID)
		if err != nil || out.Output != "umbrella via "+model || out.Model != model || out.Silent || out.Usage != 12 || hits.Load() != turns || calls.Load() != 2*turns || rt.Engine != nil {
			t.Fatalf("turn %d: %+v err=%v queries=%d calls=%d", turns, out, err, hits.Load(), calls.Load())
		}
	}
	var constructions atomic.Int32
	official := llm.AgentPlugin{Scope: rt.Scope, Security: rt.security}.Definition("test")
	activate := official.Activate
	official.Activate = func(ctx context.Context, run *pluginlife.Run) error { constructions.Add(1); return activate(ctx, run) }
	must(graph.Register(ctx, official, true))
	preview(modelFixtureOfficialMD, 1)
	must(graph.Disable(llm.AgentPluginID))
	cfg := agentFixture(t, rt, func(ctx context.Context, req pluginpoc.CapabilityRequest) (string, error) {
		scope, ok := pluginpoc.CapabilityScopeFromContext(ctx)
		if !ok || scope.Identity.Instance != id || scope.Identity.PluginID != "community-agent" || req.Capability != "agent.query" || req.Operation != "authorize" || !strings.Contains(req.Input, tool.Definition.Name) {
			return "", pluginpoc.ErrDenied
		}
		permits.Add(1)
		return "true", nil
	})
	nogrant := cfg
	nogrant.GrantedCapabilities = nil
	if _, err := NewControlledAgentDefinition(nogrant); !errors.Is(err, pluginpoc.ErrDenied) {
		t.Fatalf("missing grant accepted: %v", err)
	}
	must(m.RegisterControlledAgent(ctx, cfg))
	adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
	preview(modelFixtureOfficialMD, 2)
	must(graph.Disable(modelrouter.PluginID))
	adapterWaitState(t, graph, cfg.Identity.PluginID, pluginlife.Waiting)
	if out, err := service.Preview(ctx, task.ID); !errors.Is(err, pluginlife.ErrRetired) || out.Output != "" {
		t.Fatalf("unavailable: %+v %v", out, err)
	}
	modelFixtureDefinition(t, m, rt, graph, endpoint, modelFixturePluginID)
	adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
	preview(modelFixtureTSModel, 3)
	if constructions.Load() != 1 || guestCalls.Load() != 4 || permits.Load() != 2 {
		t.Fatalf("official activations=%d TS requests=%d permits=%d", constructions.Load(), guestCalls.Load(), permits.Load())
	}
	must(graph.Disable(cfg.Identity.PluginID))
	must(graph.Disable(modelFixturePluginID))
	must(graph.Enable(ctx, modelrouter.PluginID))
	must(graph.Enable(ctx, llm.AgentPluginID))
	adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
	preview(modelFixtureOfficialMD, 4)
	if requests, tokens := modelUsageTotals(t, rt); requests != 8 || tokens != 48 || constructions.Load() != 2 || guestCalls.Load() != 4 {
		t.Fatalf("requests=%d tokens=%d activations=%d guest=%d", requests, tokens, constructions.Load(), guestCalls.Load())
	}
}
