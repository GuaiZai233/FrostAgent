//go:build plugins

package instance

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/scheduledtasks"
	"github.com/GuaiZai233/FrostAgent/internal/security"
)

// Keep one real scheduler across provider changes. The instance supplies only
// model services; the official Agent owns its engine for the active generation.
func TestPluginScheduledAgentService(t *testing.T) {
	m := testManager(t)
	m.buildRuntime = managedRuntimeBuilder(func(b *runtimeBuild) error {
		initRuntimeModels(b)
		return nil
	})
	id := create(t, m, "scheduled-agent").ID
	official := newOfficialModelMock(t)
	seedInstanceOfficialCatalog(t, m, id, official.server.URL)
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	graph := rt.assembly.lifecycle
	ctx := t.Context()
	var client agentservice.Client
	if err := graph.Register(ctx, agentservice.LegacyConsumer("test", &client), true); err != nil {
		t.Fatal(err)
	}
	service := newScheduledTasks(m.db, id, client.RunScheduledAgent, nil, nil, rt.Scope)
	task, err := service.Create(ctx, scheduledtasks.Task{
		Name: "synthetic task", Kind: "agent", Cron: "0 9 * * 1-5", Timezone: "Asia/Shanghai",
		Platform: "qq", MessageType: "group", TargetID: "1234", Content: "fixture instruction",
	})
	if err != nil {
		t.Fatal(err)
	}
	input := agentservice.DialogueInput{SessionID: "private:fixture", Actor: security.Principal{Platform: "fixture", UserID: "actor"}, Text: "fixture dialogue"}
	dialogue := func(want string, usage int) {
		t.Helper()
		var stream strings.Builder
		out := client.Dialogue(ctx, input, func(_ context.Context, text string) error {
			stream.WriteString(text)
			return nil
		})
		if out.Error != nil || out.Silent || out.Content != want || stream.String() != want || out.Usage.TotalTokens != usage || rt.Engine != nil {
			t.Fatalf("dialogue: %+v stream=%q host engine=%t", out, stream.String(), rt.Engine != nil)
		}
	}
	missing := func() {
		t.Helper()
		if out := client.Dialogue(ctx, input, nil); !errors.Is(out.Error, pluginlife.ErrRetired) || out.Content != "" {
			t.Fatalf("dialogue unavailable: %+v", out)
		}
		if res, err := service.Preview(ctx, task.ID); !errors.Is(err, pluginlife.ErrRetired) || res.Output != "" {
			t.Fatalf("agent unavailable: %+v, %v", res, err)
		}
	}
	preview := func(want, model string, usage int) {
		t.Helper()
		res, err := service.Preview(ctx, task.ID)
		if err != nil || res.Output != want || res.Model != model || res.Silent || res.Usage != usage || rt.Engine != nil {
			t.Fatalf("preview: %+v, %v, host engine=%t", res, err, rt.Engine != nil)
		}
	}
	missing()
	script := adapterLoadFixture(t, "extension-provider")
	spec := adapterProviderSpec()
	spec.ProvidesServices = append(spec.ProvidesServices, pluginpoc.ExtensionServiceSpec{Name: agentservice.Name, Operations: []string{"scheduled"}})
	_, err = NewControlledExtensionDefinition(ExtensionAdapterConfig{
		Runtime: rt, Scope: rt.Scope, Hub: rt.assembly.eventHub,
		Identity: pluginpoc.ExtensionIdentity{Instance: id, PluginID: "fixture-ts-provider", ArtifactID: script.Fixture(), ArtifactDigest: script.Digest()},
		Spec:     spec, Script: script, SessionAllowed: adapterSessionPolicy(adapterFixtureSession),
	})
	if !errors.Is(err, pluginpoc.ErrDenied) {
		t.Fatalf("generic provider claimed agent: %v", err)
	}
	plugin := llm.AgentPlugin{Scope: rt.Scope, Security: rt.security}
	if err := graph.Register(ctx, plugin.Definition("test"), true); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
	before, _ := graph.ServiceStatus(agentservice.Name)
	preview("official-reply", modelFixtureOfficialMD, 3)
	dialogue("official-reply", 3)
	if err := graph.Disable(modelrouter.PluginID); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, llm.AgentPluginID, pluginlife.Waiting)
	missing()
	ts := newTSModelMock(t)
	modelFixtureDefinition(t, m, rt, graph, ts.server.URL, modelFixturePluginID)
	adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
	after, ok := graph.ServiceStatus(agentservice.Name)
	if !ok || before.ProviderID != llm.AgentPluginID || after.Generation == before.Generation {
		t.Fatal("agent did not recover with a new generation")
	}
	preview("ts-reply", modelFixtureTSModel, 5)
	dialogue("ts-reply", 5)
	if err := graph.Disable(llm.AgentPluginID); err != nil {
		t.Fatal(err)
	}
	missing()
	if err := graph.Remove(llm.AgentPluginID); !errors.Is(err, pluginlife.ErrConflict) {
		t.Fatal("official agent was removable")
	}
	if err := graph.Disable(modelFixturePluginID); err != nil {
		t.Fatal(err)
	}
	// A different trusted Go implementation need not depend on a model.
	other := pluginlife.Definition{ID: "fixture-scheduler", Version: "test", Source: pluginlife.Native,
		ProvidesServices: []string{agentservice.Name}, Activate: func(_ context.Context, run *pluginlife.Run) error {
			return agentservice.Provide(run, id, rt.security, rt.Scope.Log(), func(_ context.Context, route modelservice.Scope) (string, agentservice.ScheduledHandler, error) {
				return "", func(_ context.Context, task agentservice.ScheduledTask) (agentservice.ScheduledResult, error) {
					if route.GroupID != "1234" || task.Timezone != "Asia/Shanghai" || !strings.Contains(task.LocalTime, "+08:00") {
						t.Error("lost task route or timezone")
					}
					return agentservice.ScheduledResult{Output: strings.ToUpper(task.Instruction)}, nil
				}, nil
			})
		}}
	if err := graph.Register(ctx, other, true); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
	preview("FIXTURE INSTRUCTION", "", 0)
	if err := graph.Enable(ctx, modelrouter.PluginID); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, llm.AgentPluginID, pluginlife.Disabled)
	if out := client.Dialogue(ctx, input, nil); !errors.Is(out.Error, pluginlife.ErrOperation) || out.Content != "" {
		t.Fatal("scheduled-only agent fell back to another implementation")
	}
	preview("FIXTURE INSTRUCTION", "", 0)
	if err := graph.Disable(other.ID); err != nil {
		t.Fatal(err)
	}
	if err := graph.Enable(ctx, llm.AgentPluginID); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, agentservice.ConsumerID, pluginlife.Active)
	preview("official-reply", modelFixtureOfficialMD, 3)
	dialogue("official-reply", 3)
	if requests, tokens := modelUsageTotals(t, rt); requests != 6 || tokens != 22 || official.calls.Load() != 4 || ts.calls.Load() != 2 {
		t.Fatalf("unexpected model calls: requests=%d tokens=%d official=%d TS=%d", requests, tokens, official.calls.Load(), ts.calls.Load())
	}
}
