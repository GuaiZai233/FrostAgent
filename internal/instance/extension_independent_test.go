//go:build plugins

package instance

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/agentservice"
	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/modelrouter"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice"
	"github.com/GuaiZai233/FrostAgent/internal/modelservice/modelts"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

func TestPluginExtensionAdapterRejectsReservedOwner(t *testing.T) {
	m := testManager(t)
	m.buildRuntime = managedRuntimeBuilder(nil)
	id := create(t, m, "storage-owner").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	a := rt.assembly
	script := adapterLoadFixture(t, "extension-storage")
	for _, owner := range []string{historyPluginID, llm.AgentPluginID, agentservice.ConsumerID, "localdemo"} {
		_, err := NewControlledExtensionDefinition(ExtensionAdapterConfig{
			Runtime: rt, Scope: rt.Scope, Hub: a.eventHub,
			Identity: pluginpoc.ExtensionIdentity{Instance: id, PluginID: owner, ArtifactID: script.Fixture(), ArtifactDigest: script.Digest()},
			Spec:     pluginpoc.ExtensionSpec{RequiresServices: []string{"storage"}, Tools: []string{"fixture_storage"}, Storage: controlledStorageSpec()},
			Script:   script, SessionAllowed: adapterSessionPolicy(adapterFixtureSession),
		})
		if !errors.Is(err, pluginpoc.ErrDenied) {
			t.Errorf("reserved ID %s not rejected at definition: %v", owner, err)
		}
		if _, ok := a.lifecycle.Status(owner); ok || a.tools.HasExtension("fixture_storage") {
			t.Errorf("published extension as %s", owner)
		}
		overview, err := m.PluginDataOverview(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		for _, data := range overview.Owners {
			if data.PluginID == owner && data.StorageVersion != 0 {
				t.Errorf("declared storage for %s: v%d", owner, data.StorageVersion)
			}
		}
	}
}

func TestControlledModelExtensionRejectsReservedOwner(t *testing.T) {
	m := testManager(t)
	m.buildRuntime = managedRuntimeBuilder(func(b *runtimeBuild) error {
		initRuntimeModels(b)
		return nil
	})
	id := create(t, m, "model-owner").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	graph := m.instances[id].runtime.assembly.lifecycle
	if err := graph.Disable(modelrouter.PluginID); err != nil {
		t.Fatal(err)
	}
	script := adapterLoadFixture(t, modelFixtureArtifact)
	identity := pluginpoc.ExtensionIdentity{Instance: id, PluginID: "balance-query", ArtifactID: script.Fixture(), ArtifactDigest: script.Digest()}
	server := newTSModelMock(t)
	handler, err := modelts.NewCapabilities(identity, modelts.Config{Endpoint: server.server.URL, APIKey: modelFixtureTSKey, Model: modelFixtureTSModel})
	if err != nil {
		t.Fatal(err)
	}
	err = m.RegisterControlledModel(t.Context(), ModelExtensionAdapterConfig{
		Capabilities: handler, Identity: identity, Spec: modelExtensionSpec(), Script: script, GrantedCapabilities: modelFixtureCapabilities,
	})
	if !errors.Is(err, pluginpoc.ErrDenied) {
		t.Errorf("reserved model owner: %v", err)
	}
	if _, ok := graph.Status(identity.PluginID); ok {
		t.Error("registered model definition under a native ID")
	}
	if _, ok := graph.ServiceStatus(modelservice.Name); ok {
		t.Fatal("published model service under a native ID")
	}
	modelFixtureDefinition(t, m, m.instances[id].runtime, graph, server.server.URL, modelFixturePluginID)
}

func TestControlledModelExtensionWithoutEngine(t *testing.T) {
	m := testManager(t)
	m.buildRuntime = managedRuntimeBuilder(func(b *runtimeBuild) error {
		initRuntimeModels(b)
		return nil
	})
	id := create(t, m, "model-only").ID
	official := newOfficialModelMock(t)
	seedInstanceOfficialCatalog(t, m, id, official.server.URL)
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	if rt.Engine != nil || rt.classifier == nil || m.security.Watchdog.ClassifierForInstance(id) != rt.classifier {
		t.Fatal("model-only runtime must install its classifier without an agent")
	}
	if status, ok := rt.assembly.lifecycle.ServiceStatus(modelservice.Name); !ok || status.Held || status.Generation == 0 {
		t.Fatalf("model provider not available without agent: %+v", status)
	}
	if rec := rpc(t, m, id, "ModelRouterService/GetState", "{}", false); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), modelFixtureOfficialMD) || strings.Contains(rec.Body.String(), modelFixtureOfficialKey) {
		t.Fatalf("unexpected model management response, status %d", rec.Code)
	}
	checkModelConsumerAcrossProviders(t, m, rt, official)
	// The successful stream without usage counts as a request, not extra tokens.
	if requests, tokens := modelUsageTotals(t, rt); requests != 5 || tokens != 15 {
		t.Fatalf("usage from both providers: %d requests, %d tokens", requests, tokens)
	}
}

func TestPluginExtensionAdapterWithoutEngine(t *testing.T) {
	m := testManager(t)
	m.buildRuntime = managedRuntimeBuilder(nil)
	id := create(t, m, "extensions-only").ID
	passive := m.instances[id].runtime
	script := adapterLoadFixture(t, "extension-provider")
	def, err := NewControlledExtensionDefinition(ExtensionAdapterConfig{
		Runtime: passive, Scope: passive.Scope, Hub: passive.assembly.eventHub,
		Identity: pluginpoc.ExtensionIdentity{Instance: id, PluginID: "passive-provider", ArtifactID: script.Fixture(), ArtifactDigest: script.Digest()},
		Spec:     adapterProviderSpec(), Script: script, SessionAllowed: adapterSessionPolicy(adapterFixtureSession),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := passive.assembly.lifecycle.Register(t.Context(), def, true); !errors.Is(err, pluginpoc.ErrDenied) {
		t.Fatalf("passive management runtime admitted a guest: %v", err)
	}
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	if rt.Engine != nil {
		t.Fatal("unexpected official agent")
	}
	a := rt.assembly
	adapterRegisterProvider(t, rt, a.lifecycle)
	handler := &adapterCapabilityHandler{}
	var box adapterExtensionBox
	consumer := adapterConsumerDefinition(t, rt, rt.Scope, pluginpoc.NewCapabilityGate(handler), adapterConsumerOptions{
		pluginID: "fixture-ts-consumer", granted: []string{"fixture.notes"}, onStart: box.onStart,
		modelVisible: func(context.Context, *pluginpoc.Extension, string) bool { return true },
	})
	if err := a.lifecycle.Register(t.Context(), consumer, true); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, a.lifecycle, consumer.ID, pluginlife.Active)
	if !a.tools.HasExtension("fixture_note") {
		t.Fatal("consumer tools were not published")
	}
	if _, snapshot := a.tools.Snapshot(t.Context(), nil); len(snapshot.Tools()) != 0 {
		t.Fatal("catalog policy bypassed missing foreground authorization")
	}
	if _, err := box.get().CallTool(t.Context(), "fixture_note", `{"note":"denied"}`); err == nil || handler.scopeCount() != 0 {
		t.Fatal("guest tool executed without a trusted request")
	}
	out, err := a.eventHub.Waterfall(t.Context(), "fixture/waterfall", map[string]any{"text": "input", "trace": []string{}})
	value, _ := out.(map[string]any)
	if err != nil || value["text"] != "input|provider|consumer|consumer-post|provider-post" {
		t.Fatalf("event dispatch: %v, %v", out, err)
	}
	if err := a.lifecycle.Disable("fixture-ts-provider"); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, a.lifecycle, consumer.ID, pluginlife.Waiting)
	if a.tools.HasExtension("fixture_note") || box.get().Valid() {
		t.Fatal("retired consumer kept its tools or grant")
	}
}

func TestPluginBalanceReplacementWithoutEngine(t *testing.T) {
	type requestKey struct{}
	m := testManager(t)
	m.buildRuntime = managedRuntimeBuilder(func(b *runtimeBuild) error {
		initRuntimeNativeTools(b)
		scope := b.Scope
		b.assembly.foreground = func(ctx context.Context) (foregroundIdentity, bool) {
			request, ok := ctx.Value(requestKey{}).(*foregroundRequest)
			return foregroundIdentity{instance: scope.InstanceID(), session: adapterFixtureSession, platform: "fixture", actor: "fixture-actor", request: request}, ok
		}
		return nil
	})
	id := create(t, m, "native-balance").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	if rt.Engine != nil {
		t.Fatal("unexpected official agent")
	}
	graph := rt.assembly.lifecycle
	if err := graph.Disable("balance"); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, "balance-query", pluginlife.Waiting)
	adapterRegisterProvider(t, rt, graph)
	adapterWaitState(t, graph, "balance-query", pluginlife.Active)
	ctx := llm.WithRunContext(rt.Scope.Context(), llm.RunContext{
		InstanceID: id, SessionID: adapterFixtureSession, ActorPlatform: "fixture", ActorUserID: "fixture-actor",
	})
	if _, s := rt.assembly.tools.Snapshot(context.WithValue(ctx, requestKey{}, new(foregroundRequest)), nil); len(s.Tools()) != 0 {
		t.Fatal("foreground access alone granted native tools")
	}
	grant := &foregroundRequest{native: func(name string) bool { return name == balancequery.ToolName }}
	req, s := rt.assembly.tools.Snapshot(context.WithValue(ctx, requestKey{}, grant), nil)
	if len(s.Tools()) != 1 || !s.Has(balancequery.ToolName) {
		t.Fatal("a balance grant must not include archive access")
	}
	bind := func() *toolruntime.Invocation {
		t.Helper()
		call, ok := s.Bind(adapterCall("fixture", balancequery.ToolName, "{}"))
		if !ok {
			t.Fatal("balance_query unavailable")
		}
		return call
	}
	if out, err := bind().Execute(req); err != nil || out.Content != `{"balance":777}` {
		t.Fatalf("TS balance provider: %+v, %v", out, err)
	}
	stale := bind()
	if err := graph.Disable("fixture-ts-provider"); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, "balance-query", pluginlife.Waiting)
	if err := graph.Enable(t.Context(), "balance"); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, "balance-query", pluginlife.Active)
	if out, err := stale.Execute(req); !errors.Is(err, toolruntime.ErrUnavailable) || out.Content != "" {
		t.Fatalf("stale invocation crossed provider generations: %+v %v", out, err)
	}
}

func TestPluginExtensionAdapterIndependentToolRequest(t *testing.T) {
	// Only the trusted caller can attach this request, never the guest JSON.
	type requestKey struct{ scope *runtimeAssembly }
	m := testManager(t)
	m.buildRuntime = managedRuntimeBuilder(func(b *runtimeBuild) error {
		scope := b.Scope
		b.assembly.foreground = func(ctx context.Context) (foregroundIdentity, bool) {
			request, ok := ctx.Value(requestKey{b.assembly}).(*foregroundRequest)
			return foregroundIdentity{instance: scope.InstanceID(), session: adapterFixtureSession, platform: "fixture", actor: "fixture-actor", request: request}, ok
		}
		return nil
	})
	id := create(t, m, "controlled-tools").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	a := rt.assembly
	if rt.Engine != nil {
		t.Fatal("unexpected official agent")
	}
	adapterRegisterProvider(t, rt, a.lifecycle)
	consumer := adapterConsumerDefinition(t, rt, rt.Scope, pluginpoc.NewCapabilityGate(&adapterCapabilityHandler{}), adapterConsumerOptions{
		pluginID: "fixture-consumer", granted: []string{"fixture.notes"},
	})
	if err := a.lifecycle.Register(t.Context(), consumer, true); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, a.lifecycle, consumer.ID, pluginlife.Active)
	script := adapterLoadFixture(t, "extension-storage")
	def, err := NewControlledExtensionDefinition(ExtensionAdapterConfig{
		Runtime: rt, Scope: rt.Scope, Hub: a.eventHub,
		Identity: pluginpoc.ExtensionIdentity{Instance: id, PluginID: "storage-consumer", ArtifactID: script.Fixture(), ArtifactDigest: script.Digest()},
		Spec:     pluginpoc.ExtensionSpec{RequiresServices: []string{"storage"}, Tools: []string{"fixture_storage"}, Storage: controlledStorageSpec()},
		Script:   script, SessionAllowed: adapterSessionPolicy(adapterFixtureSession),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.lifecycle.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, a.lifecycle, def.ID, pluginlife.Active)
	if _, anonymous := a.tools.Snapshot(t.Context(), nil); len(anonymous.Tools()) != 0 {
		t.Fatal("anonymous request was authorized")
	}
	ctx, snapshot := a.tools.Snapshot(context.WithValue(t.Context(), requestKey{a}, new(foregroundRequest)), nil)
	bind := func(name, input string) *toolruntime.Invocation {
		t.Helper()
		invocation, ok := snapshot.Bind(adapterCall("call", name, input))
		if !ok {
			t.Fatalf("missing %s", name)
		}
		return invocation
	}
	transform := func() *toolruntime.Invocation { return bind("fixture_transform", `{"text":"data"}`) }
	replaced := context.WithValue(ctx, requestKey{a}, new(foregroundRequest))
	if out, err := transform().Execute(replaced); !errors.Is(err, toolruntime.ErrUnavailable) || out.Content != "" {
		t.Fatalf("extension inherited prior invocation: %+v %v", out, err)
	}
	if out, err := transform().Execute(ctx); err != nil || out.Content != "[data]" {
		t.Fatalf("TS tool to TS service: %+v %v", out, err)
	}
	if _, err := bind("fixture_storage", `{"op":"kv_set","key":"item","value":"stored"}`).Execute(ctx); err != nil {
		t.Fatal(err)
	}
	if out, err := bind("fixture_storage", `{"op":"kv_get","key":"item"}`).Execute(ctx); err != nil || !strings.Contains(out.Content, `"stored"`) {
		t.Fatalf("TS tool to storage: %+v %v", out, err)
	}
	if err := rt.Scope.Config.Update("DISABLED_TOOLS", `["fixture_transform"]`, false); err != nil {
		t.Fatal(err)
	}
	if _, err := transform().Execute(ctx); !errors.Is(err, toolruntime.ErrUnavailable) {
		t.Fatalf("disabled tool remained callable through its snapshot: %v", err)
	}
	pending := bind("fixture_query", `{}`)
	if err := a.lifecycle.Disable("fixture-ts-provider"); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, a.lifecycle, consumer.ID, pluginlife.Waiting)
	if err := a.lifecycle.Enable(t.Context(), "fixture-ts-provider"); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, a.lifecycle, consumer.ID, pluginlife.Active)
	if _, err := pending.Execute(ctx); !errors.Is(err, toolruntime.ErrUnavailable) {
		t.Fatalf("prior invocation followed its replacement: %v", err)
	}
}
