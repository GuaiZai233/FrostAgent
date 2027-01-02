//go:build plugins

package instance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

func dialogueAgentFixture(t *testing.T, id string, authorize pluginpoc.CapabilityHandlerFunc) AgentExtensionAdapterConfig {
	t.Helper()
	script := adapterLoadFixture(t, "extension-dialogue-agent")
	if authorize == nil {
		authorize = func(_ context.Context, req pluginpoc.CapabilityRequest) (string, error) {
			if req.Capability != "agent.dialogue" || req.Operation != "authorize" {
				return "", pluginpoc.ErrDenied
			}
			return "true", nil
		}
	}
	return AgentExtensionAdapterConfig{
		Identity: pluginpoc.ExtensionIdentity{Instance: id, PluginID: "community-dialogue-agent", ArtifactID: script.Fixture(), ArtifactDigest: script.Digest()},
		Script:   script,
		Spec: pluginpoc.ExtensionSpec{
			ProvidesServices: []pluginpoc.ExtensionServiceSpec{{Name: agentservice.Name, Operations: []string{"dialogue"}}},
			RequiresServices: []string{modelservice.Name}, Capabilities: []string{"agent.dialogue"},
		},
		GrantedCapabilities: []string{"agent.dialogue"}, Gate: pluginpoc.NewCapabilityGate(authorize),
	}
}

func dialogueRuntime(t *testing.T, endpoint string) (*Manager, *Runtime, *agentservice.Client) {
	t.Helper()
	m := testManager(t)
	m.buildRuntime = managedRuntimeBuilder(func(b *runtimeBuild) error { initRuntimeModels(b); return nil })
	id := create(t, m, "dialogue").ID
	seedInstanceOfficialCatalog(t, m, id, endpoint)
	rt := enabledRuntime(t, m, id)
	graph := rt.assembly.lifecycle
	if _, ok := graph.Status(llm.AgentPluginID); ok || rt.Engine != nil {
		t.Fatal("unexpected native agent at startup")
	}
	var client agentservice.Client
	if err := graph.Register(t.Context(), agentservice.LegacyConsumer("test", &client), true); err != nil {
		t.Fatal(err)
	}
	return m, rt, &client
}

const (
	dialoguePrompt = "Please transform the payload."
	dialogueHidden = "Reply without tools."
)

func dialogueEndpoint(t *testing.T, calls *atomic.Int32, reply string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct {
			Model    string
			Messages []struct {
				Role, Content string
				ID            string          `json:"tool_call_id"`
				Calls         []core.ToolCall `json:"tool_calls"`
			}
			Tools []struct{ Function core.Tool }
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil || json.Unmarshal(raw, &req) != nil || len(req.Messages) < 2 || !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			t.Error("invalid dialogue request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, private := range []string{adapterFixtureSession, `"fixture"`, "fixture-actor", "other-actor"} {
			if strings.Contains(string(raw), private) {
				t.Error("dialogue identity reached the upstream model")
			}
		}
		key := modelFixtureOfficialKey
		if req.Model == modelFixtureTSModel {
			key = modelFixtureTSKey
		} else if req.Model != modelFixtureOfficialMD {
			t.Error("unexpected dialogue model")
		}
		if r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("model credentials crossed providers")
		}
		w.Header().Set("Content-Type", "application/json")
		last := req.Messages[len(req.Messages)-1]
		if last.Role == "user" && last.Content == dialogueHidden {
			for _, tool := range req.Tools {
				if strings.HasPrefix(tool.Function.Name, "fixture_") {
					t.Error("another actor inherited the tool grant")
				}
			}
			fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"unreviewed draft"}}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`)
			return
		}
		if last.Role == "user" && last.Content == dialoguePrompt {
			for _, tool := range req.Tools {
				if tool.Function.Name == "fixture_transform" && tool.Function.Parameters["type"] == "object" {
					fmt.Fprint(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"intermediate draft","tool_calls":[{"id":"transform-call","type":"function","function":{"name":"fixture_transform","arguments":"{\"text\":\"payload\"}"}}]}}],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`)
					return
				}
			}
			t.Error("missing authorized transform tool")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		previous := req.Messages[len(req.Messages)-2]
		if last.Role != "tool" || last.Content != "[payload]" || last.ID != "transform-call" || previous.Role != "assistant" ||
			len(previous.Calls) != 1 || previous.Calls[0].ID != last.ID || previous.Calls[0].Function.Name != "fixture_transform" {
			t.Errorf("unexpected dialogue continuation: role=%q call=%q", last.Role, last.ID)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":%q}}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`, reply+req.Model)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// Only the model service changes. The dialogue provider never has access to a
// native agent, and the ordinary extension has its own session/actor policy.
func TestPluginDialogueTypeScriptColdStart(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var calls, permits atomic.Int32
	reply := strings.Repeat("答", 800)
	endpoint := dialogueEndpoint(t, &calls, reply)
	m, rt, client := dialogueRuntime(t, endpoint)
	graph, id := rt.assembly.lifecycle, rt.Scope.InstanceID()
	adapterRegisterProvider(t, rt, graph)
	consumer := adapterConsumerDefinition(t, rt, rt.Scope, pluginpoc.NewCapabilityGate(&adapterCapabilityHandler{}), adapterConsumerOptions{
		pluginID: "fixture-ts-consumer", granted: []string{"fixture.notes"},
	})
	must(graph.Register(ctx, consumer, true))
	adapterWaitState(t, graph, consumer.ID, pluginlife.Active)

	var deny, other atomic.Bool
	cfg := dialogueAgentFixture(t, id, func(call context.Context, req pluginpoc.CapabilityRequest) (string, error) {
		scope, ok := pluginpoc.CapabilityScopeFromContext(call)
		actor := "fixture-actor"
		if other.Load() {
			actor = "other-actor"
		}
		var input map[string]string
		if !ok || scope.Identity.Instance != id || scope.Identity.PluginID != "community-dialogue-agent" || scope.Identity.Generation == 0 || scope.RequestID == "" ||
			req.Capability != "agent.dialogue" || req.Operation != "authorize" || json.Unmarshal([]byte(req.Input), &input) != nil || len(input) != 3 ||
			input["sessionId"] != adapterFixtureSession || input["platform"] != "fixture" || input["actorId"] != actor {
			t.Error("wrong dialogue grant or noncanonical identity")
			return "", pluginpoc.ErrDenied
		}
		permits.Add(1)
		if deny.Load() {
			return "false", nil
		}
		return "true", nil
	})
	for _, grant := range [][]string{nil, {"agent.query"}} {
		invalid := cfg
		invalid.Runtime, invalid.GrantedCapabilities = rt, grant
		if _, err := NewControlledAgentDefinition(invalid); !errors.Is(err, pluginpoc.ErrDenied) {
			t.Fatalf("accepted dialogue with grants %v: %v", grant, err)
		}
	}
	must(m.RegisterControlledAgent(ctx, cfg))
	in := agentservice.DialogueInput{SessionID: adapterFixtureSession, Actor: security.Principal{Platform: " FiXtUrE ", UserID: " fixture-actor "}, Text: dialoguePrompt}
	turn := func(want string, tokens int) {
		t.Helper()
		adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
		var stream strings.Builder
		chunks := 0
		out := client.Dialogue(ctx, in, func(_ context.Context, text string) error {
			if text == "" || !utf8.ValidString(text) {
				t.Error("invalid reply fragment")
			}
			chunks++
			stream.WriteString(text)
			return nil
		})
		if out.Error != nil || out.Silent || out.OutputBlocked || out.Content != want || stream.String() != want || len(want) > 2048 && chunks < 2 || out.Usage.TotalTokens != tokens {
			t.Fatalf("dialogue: err=%v content=%d bytes chunks=%d stream=%d bytes usage=%+v", out.Error, len(out.Content), chunks, stream.Len(), out.Usage)
		}
	}
	missing := func(provider string) {
		t.Helper()
		must(graph.Disable(provider))
		adapterWaitState(t, graph, cfg.Identity.PluginID, pluginlife.Waiting)
		if out := client.Dialogue(ctx, in, nil); !errors.Is(out.Error, pluginlife.ErrRetired) || out.Content != "" {
			t.Fatalf("dialogue without model: %+v", out)
		}
	}
	turn(reply+modelFixtureOfficialMD, 12)
	missing(modelrouter.PluginID)
	modelFixtureDefinition(t, m, rt, graph, endpoint, modelFixturePluginID)
	turn(reply+modelFixtureTSModel, 12)
	missing(modelFixturePluginID)
	must(graph.Enable(ctx, modelrouter.PluginID))
	turn(reply+modelFixtureOfficialMD, 12)

	deny.Store(true)
	out := client.Dialogue(ctx, in, func(context.Context, string) error { t.Error("denied reply emitted"); return nil })
	if out.Error == nil || out.Content != "" || out.Usage.TotalTokens != 0 || calls.Load() != 6 || permits.Load() != 4 {
		t.Fatalf("denied dialogue: %+v requests=%d authorizations=%d", out, calls.Load(), permits.Load())
	}
	deny.Store(false)
	other.Store(true)
	in.Actor.UserID, in.Text = "other-actor", dialogueHidden
	rt.security.SetInstanceClassifier(id, taskOutputClassifier{})
	rt.security.SetMode(security.ControlModeAggressive)
	turn(security.SanitizedMessageForCategory(security.RiskCategoryPromptInjection), 7)
	if count, tokens := modelUsageTotals(t, rt); count != 7 || tokens != 43 || calls.Load() != 7 || permits.Load() != 5 {
		t.Fatalf("requests=%d tokens=%d upstream=%d authorizations=%d", count, tokens, calls.Load(), permits.Load())
	}
	if _, ok := graph.Status(llm.AgentPluginID); ok || rt.Engine != nil {
		t.Fatal("constructed native agent during dialogue")
	}
}

func TestPluginDialogueTypeScriptAgentReplacement(t *testing.T) {
	ctx := t.Context()
	official := newOfficialModelMock(t)
	m, rt, client := dialogueRuntime(t, official.server.URL)
	graph := rt.assembly.lifecycle
	in := agentservice.DialogueInput{SessionID: adapterFixtureSession, Actor: security.Principal{Platform: "fixture", UserID: "fixture-actor"}, Text: "Say hello."}
	turn := func(provider string) {
		t.Helper()
		adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
		if status, ok := graph.ServiceStatus(agentservice.Name); !ok || status.ProviderID != provider {
			t.Fatalf("agent service: %+v, want %s", status, provider)
		}
		out := client.Dialogue(ctx, in, nil)
		if out.Error != nil || out.Silent || out.Content != "official-reply" || out.Usage.TotalTokens != 3 || rt.Engine != nil {
			t.Fatalf("%s dialogue: %+v", provider, out)
		}
	}
	plugin := llm.AgentPlugin{Scope: rt.Scope, Security: rt.security}
	if err := graph.Register(ctx, plugin.Definition("test"), true); err != nil {
		t.Fatal(err)
	}
	turn(llm.AgentPluginID)
	if err := graph.Disable(llm.AgentPluginID); err != nil {
		t.Fatal(err)
	}
	cfg := dialogueAgentFixture(t, rt.Scope.InstanceID(), nil)
	if err := m.RegisterControlledAgent(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	turn(cfg.Identity.PluginID)
	if err := graph.Disable(cfg.Identity.PluginID); err != nil {
		t.Fatal(err)
	}
	if err := graph.Enable(ctx, llm.AgentPluginID); err != nil {
		t.Fatal(err)
	}
	turn(llm.AgentPluginID)
	if count, tokens := modelUsageTotals(t, rt); count != 3 || tokens != 9 || official.calls.Load() != 3 {
		t.Fatalf("requests=%d tokens=%d upstream=%d", count, tokens, official.calls.Load())
	}
}
