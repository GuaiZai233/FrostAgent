//go:build plugins

package instance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/balancequery"
	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

const adapterFixtureSession = "fixture-session"

type adapterPrivateContextKey struct{}

func adapterLoadFixture(t *testing.T, id string) pluginpoc.ControlledScript {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "libs", "frostagent-core", "fixtures", id+".bundle"))
	if err != nil {
		t.Fatal(err)
	}
	script, err := pluginpoc.LoadControlledExtension(id, raw)
	if err != nil {
		t.Fatal(err)
	}
	return script
}

func adapterProviderSpec() pluginpoc.ExtensionSpec {
	return pluginpoc.ExtensionSpec{
		ProvidesServices: []pluginpoc.ExtensionServiceSpec{
			{Name: "balance", Operations: []string{"configured", "query"}},
			{Name: "textkit", Operations: []string{"transform", "sum"}},
		},
		Events: []pluginpoc.ExtensionEventSpec{{Name: "fixture/waterfall", Middleware: true}},
	}
}

func adapterConsumerSpec() pluginpoc.ExtensionSpec {
	return pluginpoc.ExtensionSpec{
		RequiresServices: []string{"balance", "textkit"},
		Events: []pluginpoc.ExtensionEventSpec{
			{Name: "fixture/waterfall", Middleware: true},
			{Name: "fixture/stored"},
		},
		Tools:        []string{"fixture_query", "fixture_transform", "fixture_note"},
		Capabilities: []string{"fixture.notes"},
	}
}

func adapterSessionPolicy(sessionID string) func(context.Context, string, string, string) bool {
	return func(_ context.Context, gotSession, platform, actor string) bool {
		return gotSession == sessionID && platform == "fixture" && actor == "fixture-actor"
	}
}

func adapterBaseRuntime(t *testing.T) (*Runtime, *pluginlife.Manager, *llm.Engine) {
	t.Helper()
	m := testManager(t)
	id := create(t, m, "extension-adapter").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	if rt == nil || rt.Engine == nil || rt.assembly == nil || rt.assembly.lifecycle == nil {
		t.Fatal("instance runtime not ready")
	}
	graph := rt.assembly.lifecycle
	t.Cleanup(func() { _ = graph.Close() })
	return rt, graph, rt.Engine
}

// adapterRuntime starts a runtime with the builtin balance provider disabled so
// the TypeScript provider fixture can own the balance and textkit services.
func adapterRuntime(t *testing.T) (*Runtime, *pluginlife.Manager, *llm.Engine) {
	t.Helper()
	rt, graph, engine := adapterBaseRuntime(t)
	if err := graph.Disable("balance"); err != nil {
		t.Fatal(err)
	}
	return rt, graph, engine
}

func adapterWaitState(t *testing.T, graph *pluginlife.Manager, id string, want pluginlife.State) pluginlife.Status {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, ok := graph.Status(id)
		if ok && status.State == want {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("plugin %s state = %+v (%v), want %s", id, status, status.Err, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPluginExtensionAdapterRejectsGenericModelService(t *testing.T) {
	rt, graph, engine := adapterBaseRuntime(t)
	if err := graph.Disable("model-router"); err != nil {
		t.Fatal(err)
	}
	script := adapterLoadFixture(t, "extension-provider")
	spec := adapterProviderSpec()
	spec.ProvidesServices = append(spec.ProvidesServices, pluginpoc.ExtensionServiceSpec{
		Name: "model", Operations: []string{"snapshot", "resolve", "chat", "stream", "embed"},
	})
	_, err := NewControlledExtensionDefinition(ExtensionAdapterConfig{
		Runtime: rt, Engine: engine, Hub: rt.assembly.eventHub,
		Identity: pluginpoc.ExtensionIdentity{
			Instance: engine.InstanceID, PluginID: "fixture-ts-provider",
			ArtifactID: script.Fixture(), ArtifactDigest: script.Digest(),
		},
		Spec: spec, Script: script, SessionAllowed: adapterSessionPolicy(adapterFixtureSession),
	})
	if !errors.Is(err, pluginpoc.ErrDenied) {
		t.Fatalf("generic provider claimed model: %v", err)
	}
	adapterWaitState(t, graph, "model-consumers", pluginlife.Waiting)
}

func adapterRegisterProvider(t *testing.T, rt *Runtime, graph *pluginlife.Manager, engine *llm.Engine) pluginpoc.ControlledScript {
	t.Helper()
	script := adapterLoadFixture(t, "extension-provider")
	def, err := NewControlledExtensionDefinition(ExtensionAdapterConfig{
		Runtime: rt,
		Engine:  engine,
		Hub:     rt.assembly.eventHub,
		Identity: pluginpoc.ExtensionIdentity{
			Instance: engine.InstanceID, PluginID: "fixture-ts-provider",
			ArtifactID: script.Fixture(), ArtifactDigest: script.Digest(),
		},
		Spec:           adapterProviderSpec(),
		Script:         script,
		SessionAllowed: adapterSessionPolicy(adapterFixtureSession),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, "fixture-ts-provider", pluginlife.Active)
	return script
}

type adapterExtensionBox struct {
	mu  sync.Mutex
	ext *pluginpoc.Extension
}

func (b *adapterExtensionBox) onStart(ext *pluginpoc.Extension) {
	b.mu.Lock()
	b.ext = ext
	b.mu.Unlock()
}

func (b *adapterExtensionBox) get() *pluginpoc.Extension {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ext
}

type adapterCapabilityHandler struct {
	mu      sync.Mutex
	notes   []string
	scopes  []pluginpoc.CapabilityScope
	foreign bool
}

func (h *adapterCapabilityHandler) Call(ctx context.Context, request pluginpoc.CapabilityRequest) (string, error) {
	scope, ok := pluginpoc.CapabilityScopeFromContext(ctx)
	if !ok || request.Capability != "fixture.notes" || request.Operation != "append" {
		return "", pluginpoc.ErrDenied
	}
	foreign := false
	if _, ok := llm.RunContextFromContext(ctx); ok {
		foreign = true
	}
	if runtimescope.FromContext(ctx) != nil {
		foreign = true
	}
	if ctx.Value(adapterPrivateContextKey{}) != nil {
		foreign = true
	}
	var input struct {
		Note string `json:"note"`
	}
	decoder := json.NewDecoder(strings.NewReader(request.Input))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || input.Note == "" {
		return "", pluginpoc.ErrInvalid
	}
	h.mu.Lock()
	if foreign {
		h.foreign = true
	}
	h.notes = append(h.notes, input.Note)
	h.scopes = append(h.scopes, scope)
	count := len(h.notes)
	h.mu.Unlock()
	payload, err := json.Marshal(map[string]any{"count": count, "request": scope.RequestID})
	if err != nil {
		return "", pluginpoc.ErrRuntime
	}
	return string(payload), nil
}

func (h *adapterCapabilityHandler) noteList() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.notes)
}

func (h *adapterCapabilityHandler) scopeCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.scopes)
}

func (h *adapterCapabilityHandler) lastScope() pluginpoc.CapabilityScope {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.scopes) == 0 {
		return pluginpoc.CapabilityScope{}
	}
	return h.scopes[len(h.scopes)-1]
}

func (h *adapterCapabilityHandler) sawForeignValue() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.foreign
}

type adapterConsumerOptions struct {
	pluginID     string
	granted      []string
	modelVisible func(context.Context, *pluginpoc.Extension, string) bool
	onStart      func(*pluginpoc.Extension)
	session      func(context.Context, string, string, string) bool
}

func adapterConsumerDefinition(t *testing.T, rt *Runtime, engine *llm.Engine, gate *pluginpoc.CapabilityGate, opts adapterConsumerOptions) pluginlife.Definition {
	t.Helper()
	if opts.session == nil {
		opts.session = adapterSessionPolicy(adapterFixtureSession)
	}
	script := adapterLoadFixture(t, "extension-consumer")
	def, err := NewControlledExtensionDefinition(ExtensionAdapterConfig{
		Runtime: rt,
		Engine:  engine,
		Hub:     rt.assembly.eventHub,
		Gate:    gate,
		Identity: pluginpoc.ExtensionIdentity{
			Instance: engine.InstanceID, PluginID: opts.pluginID,
			ArtifactID: script.Fixture(), ArtifactDigest: script.Digest(),
		},
		Spec:                adapterConsumerSpec(),
		Script:              script,
		GrantedCapabilities: opts.granted,
		SessionAllowed:      opts.session,
		ModelVisible:        opts.modelVisible,
		OnStart:             opts.onStart,
	})
	if err != nil {
		t.Fatal(err)
	}
	return def
}

func adapterDialogue(t *testing.T, engine *llm.Engine, run llm.RunContext, onCall func(round int, req core.ChatRequest) (*core.ChatResponse, error)) llm.AgentRunResult {
	t.Helper()
	if run.InstanceID == "" {
		run.InstanceID = engine.InstanceID
	}
	if run.SessionID == "" && !run.Mock {
		run.SessionID = adapterFixtureSession
	}
	if run.ActorPlatform == "" {
		run.ActorPlatform = "fixture"
	}
	if run.ActorUserID == "" {
		run.ActorUserID = "fixture-actor"
	}
	engine.Models = nil
	engine.Provider = &stepSecurityLLMProvider{onCall: onCall}
	return engine.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: "fixture"}}, run)
}

func adapterVisibleFixtureTools(req core.ChatRequest) []string {
	names := make([]string, 0, 3)
	for _, tool := range req.Tools {
		if strings.HasPrefix(tool.Name, "fixture_") {
			names = append(names, tool.Name)
		}
	}
	slices.Sort(names)
	return names
}

func adapterCall(id, name, args string) core.ToolCall {
	return core.ToolCall{ID: id, Type: "function", Function: core.ToolCallFunction{Name: name, Arguments: args}}
}

func adapterToolCallReply(calls ...core.ToolCall) *core.ChatResponse {
	return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: calls}}
}

func adapterTextReply(text string) *core.ChatResponse {
	return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: text}}
}

func adapterToolMessage(req core.ChatRequest, id string) (core.ChatMessage, bool) {
	for index := len(req.Messages) - 1; index >= 0; index-- {
		message := req.Messages[index]
		if message.Role == core.RoleTool && message.ToolCallID == id {
			return message, true
		}
	}
	return core.ChatMessage{}, false
}

func TestPluginExtensionAdapterRealBalanceQueryReplacement(t *testing.T) {
	rt, graph, engine := adapterBaseRuntime(t)
	initial, ok := graph.Status("balance-query")
	if !ok || initial.State != pluginlife.Active {
		t.Fatalf("initial balance-query: %+v %t", initial, ok)
	}
	if err := rt.Scope.Config.Update(llm.DisabledToolsKey, `["balance_query"]`, false); err != nil {
		t.Fatal(err)
	}
	if err := graph.Disable("balance"); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, "balance-query", pluginlife.Waiting)

	adapterRegisterProvider(t, rt, graph, engine)
	providerStatus := adapterWaitState(t, graph, "fixture-ts-provider", pluginlife.Active)
	queryStatus := adapterWaitState(t, graph, "balance-query", pluginlife.Active)
	if queryStatus.Generation == initial.Generation {
		t.Fatalf("balance-query generation reused: %+v", queryStatus)
	}
	service, ok := graph.ServiceStatus(balanceServiceName)
	if !ok || service.ProviderID != "fixture-ts-provider" || service.Generation != providerStatus.Generation ||
		!slices.Equal(service.Operations, []string{"configured", "query"}) {
		t.Fatalf("replacement balance service: %+v %t", service, ok)
	}
	tool := engine.ToolRegistry[balancequery.ToolName]
	if tool == nil {
		t.Fatal("real balance_query tool missing")
	}
	if got, err := tool.Execute("{}"); !errors.Is(err, toolruntime.ErrUnavailable) || got != "" {
		t.Fatal("replacing the balance service bypassed the tool switch")
	}
	if err := rt.Scope.Config.Update(llm.DisabledToolsKey, `[]`, false); err != nil {
		t.Fatal(err)
	}
	if got, err := tool.Execute("{}"); err != nil || got != `{"balance":777}` {
		t.Fatalf("real balance_query through TS provider = %q %v", got, err)
	}

	if err := graph.Disable("fixture-ts-provider"); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, "balance-query", pluginlife.Waiting)
	if err := graph.Enable(t.Context(), "balance"); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, "balance-query", pluginlife.Active)
	restored, ok := graph.ServiceStatus(balanceServiceName)
	if !ok || restored.ProviderID != "balance" {
		t.Fatalf("builtin balance did not recover: %+v %t", restored, ok)
	}
}

func TestPluginExtensionAdapterToolDialogueVisibilityAndDisable(t *testing.T) {
	rt, graph, engine := adapterRuntime(t)
	adapterRegisterProvider(t, rt, graph, engine)
	handler := &adapterCapabilityHandler{}
	gate := pluginpoc.NewCapabilityGate(handler)
	var box adapterExtensionBox
	var hideTransform atomic.Bool
	consumer := adapterConsumerDefinition(t, rt, engine, gate, adapterConsumerOptions{
		pluginID: "fixture-ts-consumer",
		granted:  []string{"fixture.notes"},
		onStart:  box.onStart,
		modelVisible: func(_ context.Context, _ *pluginpoc.Extension, tool string) bool {
			return tool != "fixture_transform" || !hideTransform.Load()
		},
	})
	if err := graph.Register(t.Context(), consumer, true); err != nil {
		t.Fatal(err)
	}
	status := adapterWaitState(t, graph, "fixture-ts-consumer", pluginlife.Active)
	ext := box.get()
	if ext == nil || !ext.Valid() {
		t.Fatal("consumer extension not active")
	}
	for _, name := range []string{"fixture_query", "fixture_transform", "fixture_note"} {
		if !engine.HasManagedTool(name) || !engine.ToolEnabled(name) {
			t.Fatalf("managed extension tool %s missing or disabled", name)
		}
	}

	allTools := []string{"fixture_note", "fixture_query", "fixture_transform"}
	var firstRoundTools []string
	result := adapterDialogue(t, engine, llm.RunContext{SessionID: adapterFixtureSession}, func(round int, req core.ChatRequest) (*core.ChatResponse, error) {
		switch round {
		case 1:
			firstRoundTools = adapterVisibleFixtureTools(req)
			return adapterToolCallReply(
				adapterCall("query", "fixture_query", `{}`),
				adapterCall("transform", "fixture_transform", `{"text":"hi"}`),
				adapterCall("note", "fixture_note", `{"note":"dialogue-1"}`),
			), nil
		case 2:
			for _, want := range []struct{ id, text string }{
				{"query", `{"balance":777}`},
				{"transform", `[hi]`},
				{"note", `"count":1`},
			} {
				message, ok := adapterToolMessage(req, want.id)
				if !ok || !strings.Contains(fmt.Sprint(message.Content), want.text) {
					return nil, fmt.Errorf("tool result %s = %+v", want.id, message)
				}
			}
			return adapterTextReply("fixture-done"), nil
		default:
			return nil, fmt.Errorf("unexpected round %d", round)
		}
	})
	if result.Error != nil || result.Content != "fixture-done" {
		t.Fatalf("authorized dialogue: %+v", result)
	}
	if !slices.Equal(firstRoundTools, allTools) {
		t.Fatalf("authorized catalog = %v, want %v", firstRoundTools, allTools)
	}
	if notes := handler.noteList(); !slices.Equal(notes, []string{"dialogue-1"}) {
		t.Fatalf("recorded notes: %v", notes)
	}
	scope := handler.lastScope()
	wantScope := pluginpoc.CapabilityIdentity{
		Instance: engine.InstanceID, PluginID: "fixture-ts-consumer",
		ArtifactID: "extension-consumer", ArtifactDigest: ext.Identity().ArtifactDigest,
		Generation: status.Generation,
	}
	if scope.Identity != wantScope || !strings.HasPrefix(scope.RequestID, fmt.Sprintf("ext:fixture-ts-consumer:%d:", status.Generation)) {
		t.Fatalf("capability scope = %+v, want identity %+v", scope, wantScope)
	}
	if handler.sawForeignValue() {
		t.Fatal("host private values crossed into capability handler")
	}

	// Optional ModelVisible controls catalog discovery independently of the
	// instance enable switch; execution remains fully authorized.
	hideTransform.Store(true)
	if !engine.ToolEnabled("fixture_transform") || !engine.HasManagedTool("fixture_transform") || !ext.Valid() {
		t.Fatal("hiding transform changed enablement or live generation")
	}
	var hiddenRoundTools []string
	result = adapterDialogue(t, engine, llm.RunContext{SessionID: adapterFixtureSession}, func(round int, req core.ChatRequest) (*core.ChatResponse, error) {
		hiddenRoundTools = adapterVisibleFixtureTools(req)
		return adapterTextReply("hidden-done"), nil
	})
	if result.Error != nil || result.Content != "hidden-done" {
		t.Fatalf("visibility dialogue: %+v", result)
	}
	if !slices.Equal(hiddenRoundTools, []string{"fixture_note", "fixture_query"}) {
		t.Fatalf("hidden catalog = %v", hiddenRoundTools)
	}
	hideTransform.Store(false)

	// An explicit ModelVisible=true keeps catalog visibility independent of the
	// instance tool switch, but execution still revalidates and rejects an
	// already queued stale invocation before the guest or capability side effect.
	if err := rt.Scope.Config.Update(llm.DisabledToolsKey, `[]`, false); err != nil {
		t.Fatal(err)
	}
	result = adapterDialogue(t, engine, llm.RunContext{SessionID: adapterFixtureSession}, func(round int, req core.ChatRequest) (*core.ChatResponse, error) {
		switch round {
		case 1:
			if names := adapterVisibleFixtureTools(req); !slices.Equal(names, allTools) {
				return nil, fmt.Errorf("pre-disable catalog = %v", names)
			}
			if err := rt.Scope.Config.Update(llm.DisabledToolsKey, `["fixture_note"]`, false); err != nil {
				return nil, err
			}
			return adapterToolCallReply(adapterCall("disabled", "fixture_note", `{"note":"stale-disabled"}`)), nil
		case 2:
			if names := adapterVisibleFixtureTools(req); !slices.Equal(names, allTools) {
				return nil, fmt.Errorf("explicitly visible tool catalog = %v", names)
			}
			if engine.ToolEnabled("fixture_note") {
				return nil, fmt.Errorf("fixture_note remained enabled")
			}
			message, ok := adapterToolMessage(req, "disabled")
			if !ok || strings.Contains(fmt.Sprint(message.Content), `"count"`) {
				return nil, fmt.Errorf("stale disabled call result: %+v", message)
			}
			return adapterTextReply("disabled-done"), nil
		default:
			return nil, fmt.Errorf("unexpected round %d", round)
		}
	})
	if result.Error != nil || result.Content != "disabled-done" {
		t.Fatalf("disabled dialogue: %+v", result)
	}
	if notes := handler.noteList(); len(notes) != 1 {
		t.Fatalf("disabled stale call reached handler: %v", notes)
	}

	if err := rt.Scope.Config.Update(llm.DisabledToolsKey, `[]`, false); err != nil {
		t.Fatal(err)
	}
	result = adapterDialogue(t, engine, llm.RunContext{SessionID: adapterFixtureSession}, func(round int, req core.ChatRequest) (*core.ChatResponse, error) {
		switch round {
		case 1:
			if names := adapterVisibleFixtureTools(req); !slices.Equal(names, allTools) {
				return nil, fmt.Errorf("re-enabled catalog = %v", names)
			}
			return adapterToolCallReply(adapterCall("recovered", "fixture_note", `{"note":"recovered"}`)), nil
		case 2:
			message, ok := adapterToolMessage(req, "recovered")
			if !ok || !strings.Contains(fmt.Sprint(message.Content), `"count":2`) {
				return nil, fmt.Errorf("re-enabled result: %+v", message)
			}
			return adapterTextReply("recovered-done"), nil
		default:
			return nil, fmt.Errorf("unexpected round %d", round)
		}
	})
	if result.Error != nil || result.Content != "recovered-done" {
		t.Fatalf("re-enabled dialogue: %+v", result)
	}
	if notes := handler.noteList(); !slices.Equal(notes, []string{"dialogue-1", "recovered"}) {
		t.Fatalf("notes after re-enable: %v", notes)
	}
}

func TestPluginExtensionAdapterDefaultModelVisibilityHonorsDisable(t *testing.T) {
	rt, graph, engine := adapterRuntime(t)
	adapterRegisterProvider(t, rt, graph, engine)
	handler := &adapterCapabilityHandler{}
	gate := pluginpoc.NewCapabilityGate(handler)
	consumer := adapterConsumerDefinition(t, rt, engine, gate, adapterConsumerOptions{
		pluginID: "fixture-ts-consumer",
		granted:  []string{"fixture.notes"},
	})
	if err := graph.Register(t.Context(), consumer, true); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, "fixture-ts-consumer", pluginlife.Active)
	allTools := []string{"fixture_note", "fixture_query", "fixture_transform"}
	var result llm.AgentRunResult
	var disabledCatalog []string
	result = adapterDialogue(t, engine, llm.RunContext{SessionID: adapterFixtureSession}, func(round int, req core.ChatRequest) (*core.ChatResponse, error) {
		switch round {
		case 1:
			if names := adapterVisibleFixtureTools(req); !slices.Equal(names, allTools) {
				return nil, fmt.Errorf("default catalog = %v", names)
			}
			if err := rt.Scope.Config.Update(llm.DisabledToolsKey, `["fixture_note"]`, false); err != nil {
				return nil, err
			}
			return adapterToolCallReply(adapterCall("disabled", "fixture_note", `{"note":"default-hidden"}`)), nil
		case 2:
			disabledCatalog = adapterVisibleFixtureTools(req)
			message, ok := adapterToolMessage(req, "disabled")
			if !ok || strings.Contains(fmt.Sprint(message.Content), `"count"`) {
				return nil, fmt.Errorf("disabled tool result: %+v", message)
			}
			return adapterTextReply("default-disabled-done"), nil
		default:
			return nil, fmt.Errorf("unexpected round %d", round)
		}
	})
	if !slices.Equal(disabledCatalog, []string{"fixture_query", "fixture_transform"}) {
		t.Fatalf("default disabled catalog = %v", disabledCatalog)
	}
	if result.Error != nil || result.Content != "default-disabled-done" {
		t.Fatalf("default disabled dialogue: %+v", result)
	}
	if handler.scopeCount() != 0 {
		t.Fatal("default hidden disabled call reached handler")
	}
	if err := rt.Scope.Config.Update(llm.DisabledToolsKey, `[]`, false); err != nil {
		t.Fatal(err)
	}
	var recoveredCatalog []string
	result = adapterDialogue(t, engine, llm.RunContext{SessionID: adapterFixtureSession}, func(round int, req core.ChatRequest) (*core.ChatResponse, error) {
		switch round {
		case 1:
			recoveredCatalog = adapterVisibleFixtureTools(req)
			return adapterToolCallReply(adapterCall("recovered", "fixture_note", `{"note":"default-recovered"}`)), nil
		case 2:
			message, ok := adapterToolMessage(req, "recovered")
			if !ok || !strings.Contains(fmt.Sprint(message.Content), `"count":1`) {
				return nil, fmt.Errorf("recovered result: %+v", message)
			}
			return adapterTextReply("default-recovered-done"), nil
		default:
			return nil, fmt.Errorf("unexpected round %d", round)
		}
	})
	if !slices.Equal(recoveredCatalog, allTools) {
		t.Fatalf("recovered catalog = %v", recoveredCatalog)
	}
	if result.Error != nil || result.Content != "default-recovered-done" || handler.scopeCount() != 1 {
		t.Fatalf("default recovered dialogue: %+v scopes=%d", result, handler.scopeCount())
	}
}

func TestPluginExtensionAdapterSessionAuthorizationFailsClosed(t *testing.T) {
	rt, graph, engine := adapterRuntime(t)
	adapterRegisterProvider(t, rt, graph, engine)
	handler := &adapterCapabilityHandler{}
	gate := pluginpoc.NewCapabilityGate(handler)
	var box adapterExtensionBox
	consumer := adapterConsumerDefinition(t, rt, engine, gate, adapterConsumerOptions{
		pluginID: "fixture-ts-consumer",
		granted:  []string{"fixture.notes"},
		onStart:  box.onStart,
		session:  adapterSessionPolicy(adapterFixtureSession),
	})
	if err := graph.Register(t.Context(), consumer, true); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, "fixture-ts-consumer", pluginlife.Active)
	ext := box.get()
	if ext == nil {
		t.Fatal("consumer extension missing")
	}
	authorizedRun := llm.RunContext{InstanceID: engine.InstanceID, SessionID: adapterFixtureSession, ActorPlatform: "fixture", ActorUserID: "fixture-actor"}

	// A saved *Extension handle cannot bypass exact toolruntime handles, even
	// with a fully authorized foreground RunContext attached.
	if _, err := ext.CallTool(context.Background(), "fixture_note", `{"note":"saved-pointer"}`); !errors.Is(err, pluginpoc.ErrDenied) {
		t.Fatalf("saved extension direct CallTool: %v", err)
	}
	savedCtx := context.WithValue(llm.WithRunContext(t.Context(), authorizedRun), adapterPrivateContextKey{}, "private")
	if _, err := ext.CallTool(savedCtx, "fixture_note", `{"note":"saved-pointer-ctx"}`); !errors.Is(err, pluginpoc.ErrDenied) {
		t.Fatalf("saved extension CallTool with run context: %v", err)
	}
	if handler.scopeCount() != 0 {
		t.Fatal("saved extension bypassed tool authorization")
	}

	result := adapterDialogue(t, engine, llm.RunContext{SessionID: adapterFixtureSession}, func(round int, req core.ChatRequest) (*core.ChatResponse, error) {
		switch round {
		case 1:
			if names := adapterVisibleFixtureTools(req); !slices.Equal(names, []string{"fixture_note", "fixture_query", "fixture_transform"}) {
				return nil, fmt.Errorf("authorized catalog = %v", names)
			}
			return adapterToolCallReply(adapterCall("authorized", "fixture_note", `{"note":"authorized"}`)), nil
		case 2:
			message, ok := adapterToolMessage(req, "authorized")
			if !ok || !strings.Contains(fmt.Sprint(message.Content), `"count":1`) {
				return nil, fmt.Errorf("authorized result: %+v", message)
			}
			return adapterTextReply("authorized-done"), nil
		default:
			return nil, fmt.Errorf("unexpected round %d", round)
		}
	})
	if result.Error != nil || result.Content != "authorized-done" || handler.scopeCount() != 1 {
		t.Fatalf("authorized session dialogue: %+v scopes=%d", result, handler.scopeCount())
	}

	for _, test := range []struct {
		name string
		run  llm.RunContext
	}{
		{name: "unauthorized session", run: llm.RunContext{SessionID: "other-session", ActorPlatform: "fixture", ActorUserID: "fixture-actor"}},
		{name: "unauthorized actor", run: llm.RunContext{SessionID: adapterFixtureSession, ActorPlatform: "fixture", ActorUserID: "other-actor"}},
		{name: "unauthorized platform", run: llm.RunContext{SessionID: adapterFixtureSession, ActorPlatform: "other-platform", ActorUserID: "fixture-actor"}},
		{name: "missing session", run: llm.RunContext{ActorPlatform: "fixture", ActorUserID: "fixture-actor"}},
		{name: "missing actor", run: llm.RunContext{SessionID: adapterFixtureSession, ActorPlatform: "fixture"}},
		{name: "missing platform", run: llm.RunContext{SessionID: adapterFixtureSession, ActorUserID: "fixture-actor"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := handler.scopeCount()
			var exposed []string
			testRun := test.run
			testRun.InstanceID = engine.InstanceID
			// Invoke the engine directly so missing session/actor fields are not
			// filled by the test dialogue helper.
			engine.Models = nil
			engine.Provider = &stepSecurityLLMProvider{onCall: func(round int, req core.ChatRequest) (*core.ChatResponse, error) {
				switch round {
				case 1:
					exposed = adapterVisibleFixtureTools(req)
					return adapterToolCallReply(adapterCall("denied", "fixture_note", `{"note":"denied-session"}`)), nil
				default:
					return adapterTextReply("denied-done"), nil
				}
			}}
			result := engine.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: "fixture"}}, testRun)
			if len(exposed) != 0 {
				t.Fatalf("unauthorized run exposed extension tools: %v (result=%+v)", exposed, result)
			}
			if handler.scopeCount() != before {
				t.Fatal("unauthorized run reached capability handler")
			}
		})
	}

	// Explicit host session authorization is mandatory; omitting it must fail
	// closed at definition construction.
	script := adapterLoadFixture(t, "extension-consumer")
	_, err := NewControlledExtensionDefinition(ExtensionAdapterConfig{
		Runtime: rt,
		Engine:  engine,
		Hub:     rt.assembly.eventHub,
		Gate:    gate,
		Identity: pluginpoc.ExtensionIdentity{
			Instance: engine.InstanceID, PluginID: "fixture-ts-no-policy",
			ArtifactID: script.Fixture(), ArtifactDigest: script.Digest(),
		},
		Spec:   adapterConsumerSpec(),
		Script: script,
	})
	if !errors.Is(err, pluginpoc.ErrInvalid) {
		t.Fatalf("missing session policy accepted: %v", err)
	}
}

func TestPluginExtensionAdapterUngrantedCapabilityDenied(t *testing.T) {
	rt, graph, engine := adapterRuntime(t)
	adapterRegisterProvider(t, rt, graph, engine)
	handler := &adapterCapabilityHandler{}
	gate := pluginpoc.NewCapabilityGate(handler)
	consumer := adapterConsumerDefinition(t, rt, engine, gate, adapterConsumerOptions{
		pluginID: "fixture-ts-consumer",
	})
	if err := graph.Register(t.Context(), consumer, true); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, "fixture-ts-consumer", pluginlife.Active)
	result := adapterDialogue(t, engine, llm.RunContext{SessionID: adapterFixtureSession}, func(round int, req core.ChatRequest) (*core.ChatResponse, error) {
		switch round {
		case 1:
			if names := adapterVisibleFixtureTools(req); !slices.Equal(names, []string{"fixture_note", "fixture_query", "fixture_transform"}) {
				return nil, fmt.Errorf("ungranted consumer catalog = %v", names)
			}
			return adapterToolCallReply(
				adapterCall("query", "fixture_query", `{}`),
				adapterCall("note", "fixture_note", `{"note":"ungranted"}`),
			), nil
		case 2:
			queryMessage, ok := adapterToolMessage(req, "query")
			if !ok || !strings.Contains(fmt.Sprint(queryMessage.Content), `{"balance":777}`) {
				return nil, fmt.Errorf("non-capability tool result: %+v", queryMessage)
			}
			noteMessage, ok := adapterToolMessage(req, "note")
			if !ok || strings.Contains(fmt.Sprint(noteMessage.Content), `"count"`) {
				return nil, fmt.Errorf("ungranted capability tool result: %+v", noteMessage)
			}
			return adapterTextReply("ungranted-done"), nil
		default:
			return nil, fmt.Errorf("unexpected round %d", round)
		}
	})
	if result.Error != nil || result.Content != "ungranted-done" {
		t.Fatalf("ungranted capability dialogue: %+v", result)
	}
	if handler.scopeCount() != 0 || len(handler.noteList()) != 0 {
		t.Fatal("ungranted capability reached handler")
	}

	script := adapterLoadFixture(t, "extension-consumer")
	_, err := NewControlledExtensionDefinition(ExtensionAdapterConfig{
		Runtime: rt,
		Engine:  engine,
		Hub:     rt.assembly.eventHub,
		Gate:    gate,
		Identity: pluginpoc.ExtensionIdentity{
			Instance: engine.InstanceID, PluginID: "fixture-ts-bad-grant",
			ArtifactID: script.Fixture(), ArtifactDigest: script.Digest(),
		},
		Spec:                adapterConsumerSpec(),
		Script:              script,
		GrantedCapabilities: []string{"fixture.unknown"},
		SessionAllowed:      adapterSessionPolicy(adapterFixtureSession),
	})
	if !errors.Is(err, pluginpoc.ErrDenied) {
		t.Fatalf("undeclared capability grant accepted: %v", err)
	}
}

func TestPluginExtensionAdapterToolConflictLifecycleAndAuthorization(t *testing.T) {
	rt, graph, engine := adapterRuntime(t)
	adapterRegisterProvider(t, rt, graph, engine)
	handler := &adapterCapabilityHandler{}
	gate := pluginpoc.NewCapabilityGate(handler)
	var box adapterExtensionBox
	consumer := adapterConsumerDefinition(t, rt, engine, gate, adapterConsumerOptions{
		pluginID: "fixture-ts-consumer",
		granted:  []string{"fixture.notes"},
		onStart:  box.onStart,
	})

	// A real Go extension tool occupies fixture_query first. The TS candidate
	// must fail at publication without disturbing the existing tool or service.
	var goHandle toolruntime.Handle
	prepareGoTool := func(id string, generation uint64, content string) (*toolruntime.PluginGroup, toolruntime.Handle, error) {
		group, err := engine.ExtensionHost().Prepare(
			toolruntime.ExtensionOwner{Instance: engine.InstanceID, ID: id, Generation: generation},
			toolruntime.ExtensionRegistration{
				Tool: core.ToolBinding{
					Definition: core.Tool{
						Name:        "fixture_query",
						Description: "real Go fixture tool",
						Parameters:  map[string]any{"type": "object"},
					},
					Execute: func(ctx context.Context, _ core.ToolCall) (core.ToolExecutionResult, error) {
						if err := goHandle.CheckExtensionCall(ctx); err != nil {
							return core.ToolExecutionResult{}, err
						}
						return core.ToolExecutionResult{Content: content}, nil
					},
				},
				Check: func(context.Context) error { return nil },
			},
		)
		if err != nil {
			return nil, toolruntime.Handle{}, err
		}
		handle := group.Handle("fixture_query")
		return group, handle, nil
	}
	goGroup, handle, err := prepareGoTool("fixture-go-extension", 1, "go-extension-result")
	if err != nil {
		t.Fatal(err)
	}
	goHandle = handle
	if err := goGroup.Publish(t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}

	if err := graph.Register(t.Context(), consumer, true); !errors.Is(err, toolruntime.ErrConflict) {
		t.Fatalf("TS candidate conflict error = %v", err)
	}
	if status, _ := graph.Status("fixture-ts-provider"); status.State != pluginlife.Active {
		t.Fatalf("provider disturbed by TS conflict: %+v", status)
	}
	result := adapterDialogue(t, engine, llm.RunContext{SessionID: adapterFixtureSession}, func(round int, req core.ChatRequest) (*core.ChatResponse, error) {
		switch round {
		case 1:
			if names := adapterVisibleFixtureTools(req); !slices.Equal(names, []string{"fixture_query"}) {
				return nil, fmt.Errorf("Go tool catalog = %v", names)
			}
			return adapterToolCallReply(adapterCall("go", "fixture_query", `{}`)), nil
		case 2:
			message, ok := adapterToolMessage(req, "go")
			if !ok || !strings.Contains(fmt.Sprint(message.Content), "go-extension-result") {
				return nil, fmt.Errorf("Go tool result: %+v", message)
			}
			return adapterTextReply("go-done"), nil
		default:
			return nil, fmt.Errorf("unexpected round %d", round)
		}
	})
	if result.Error != nil || result.Content != "go-done" {
		t.Fatalf("existing Go tool dialogue: %+v", result)
	}

	goHandle.Dispose()
	if err := graph.Enable(t.Context(), "fixture-ts-consumer"); err != nil {
		t.Fatal(err)
	}
	status := adapterWaitState(t, graph, "fixture-ts-consumer", pluginlife.Active)
	oldExt := box.get()
	if oldExt == nil || !oldExt.Valid() {
		t.Fatal("retried TS consumer not active")
	}

	// A competing Go tool publication while TS owns the name is rejected and
	// leaves the TS generation and its capability grant healthy.
	competing, handle, err := prepareGoTool("fixture-go-extension", 2, "competing")
	if err != nil {
		t.Fatal(err)
	}
	if err := competing.Publish(t.Context(), nil, nil); !errors.Is(err, toolruntime.ErrConflict) {
		t.Fatalf("Go conflict publication: %v", err)
	}
	handle.Dispose()
	before := handler.scopeCount()
	result = adapterDialogue(t, engine, llm.RunContext{SessionID: adapterFixtureSession}, func(round int, req core.ChatRequest) (*core.ChatResponse, error) {
		switch round {
		case 1:
			if names := adapterVisibleFixtureTools(req); !slices.Equal(names, []string{"fixture_note", "fixture_query", "fixture_transform"}) {
				return nil, fmt.Errorf("TS catalog after Go conflict = %v", names)
			}
			return adapterToolCallReply(adapterCall("ts", "fixture_note", `{"note":"after-go-conflict"}`)), nil
		case 2:
			message, ok := adapterToolMessage(req, "ts")
			if !ok || !strings.Contains(fmt.Sprint(message.Content), `"count":1`) {
				return nil, fmt.Errorf("TS result after Go conflict: %+v", message)
			}
			return adapterTextReply("ts-done"), nil
		default:
			return nil, fmt.Errorf("unexpected round %d", round)
		}
	})
	if result.Error != nil || result.Content != "ts-done" || handler.scopeCount() != before+1 {
		t.Fatalf("TS after Go conflict: %+v scopes=%d", result, handler.scopeCount())
	}
	if _, ok := engine.ToolRegistry[balancequery.ToolName]; !ok {
		t.Fatal("balance_query missing after Go conflict")
	}
	if got, err := engine.ToolRegistry[balancequery.ToolName].Execute("{}"); err != nil || got != `{"balance":777}` {
		t.Fatalf("balance_query after Go conflict = %q %v", got, err)
	}

	// A second TS extension with the same fixture fails its tool publication
	// and must not revoke the healthy consumer's tools or capability grant.
	conflicting := adapterConsumerDefinition(t, rt, engine, gate, adapterConsumerOptions{
		pluginID: "fixture-ts-consumer-b",
		granted:  []string{"fixture.notes"},
	})
	if err := graph.Register(t.Context(), conflicting, true); !errors.Is(err, toolruntime.ErrConflict) {
		t.Fatalf("second TS consumer conflict: %v", err)
	}
	if current, _ := graph.Status("fixture-ts-consumer"); current.State != pluginlife.Active || current.Generation != status.Generation {
		t.Fatalf("active consumer disturbed by conflicting candidate: %+v", current)
	}
	if !oldExt.Valid() {
		t.Fatal("conflicting candidate invalidated active extension")
	}
	before = handler.scopeCount()
	result = adapterDialogue(t, engine, llm.RunContext{SessionID: adapterFixtureSession}, func(round int, req core.ChatRequest) (*core.ChatResponse, error) {
		switch round {
		case 1:
			return adapterToolCallReply(adapterCall("after-conflict", "fixture_note", `{"note":"after-candidate-conflict"}`)), nil
		case 2:
			message, ok := adapterToolMessage(req, "after-conflict")
			if !ok || !strings.Contains(fmt.Sprint(message.Content), `"count":2`) {
				return nil, fmt.Errorf("result after candidate conflict: %+v", message)
			}
			return adapterTextReply("conflict-done"), nil
		default:
			return nil, fmt.Errorf("unexpected round %d", round)
		}
	})
	if result.Error != nil || result.Content != "conflict-done" || handler.scopeCount() != before+1 {
		t.Fatalf("active consumer after failed candidate: %+v scopes=%d", result, handler.scopeCount())
	}
	if scope := handler.lastScope(); scope.Identity.Generation != status.Generation {
		t.Fatalf("failed candidate changed capability scope: %+v", scope)
	}

	// Prepared candidate without commit leaves the old generation executable;
	// committing it replaces tools and capability generation atomically.
	candidate, err := graph.Prepare(t.Context(), "fixture-ts-consumer", status.Generation)
	if err != nil {
		t.Fatal(err)
	}
	candidateExt := box.get()
	if candidateExt == nil || candidateExt == oldExt || candidateExt.Valid() {
		t.Fatal("candidate extension missing or reported valid")
	}
	before = handler.scopeCount()
	result = adapterDialogue(t, engine, llm.RunContext{SessionID: adapterFixtureSession}, func(round int, req core.ChatRequest) (*core.ChatResponse, error) {
		switch round {
		case 1:
			return adapterToolCallReply(adapterCall("old-candidate", "fixture_note", `{"note":"old-during-candidate"}`)), nil
		case 2:
			message, ok := adapterToolMessage(req, "old-candidate")
			if !ok || !strings.Contains(fmt.Sprint(message.Content), `"count":3`) {
				return nil, fmt.Errorf("old result during candidate: %+v", message)
			}
			return adapterTextReply("old-candidate-done"), nil
		default:
			return nil, fmt.Errorf("unexpected round %d", round)
		}
	})
	if result.Error != nil || result.Content != "old-candidate-done" || handler.scopeCount() != before+1 {
		t.Fatalf("old generation during candidate: %+v scopes=%d", result, handler.scopeCount())
	}
	if err := candidate.Abort(); err != nil {
		t.Fatal(err)
	}
	if !oldExt.Valid() {
		t.Fatal("aborted candidate invalidated active extension")
	}
	if current, _ := graph.Status("fixture-ts-consumer"); current.State != pluginlife.Active || current.Generation != status.Generation {
		t.Fatalf("active generation disturbed by abort: %+v", current)
	}

	candidate, err = graph.Prepare(t.Context(), "fixture-ts-consumer", status.Generation)
	if err != nil {
		t.Fatal(err)
	}
	if err := candidate.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	replacementStatus := adapterWaitState(t, graph, "fixture-ts-consumer", pluginlife.Active)
	if replacementStatus.Generation <= status.Generation {
		t.Fatalf("replacement generation: %+v", replacementStatus)
	}
	replacementExt := box.get()
	if oldExt.Valid() || replacementExt == nil || replacementExt == oldExt || !replacementExt.Valid() {
		t.Fatal("replacement did not rotate live generation")
	}
	before = handler.scopeCount()
	result = adapterDialogue(t, engine, llm.RunContext{SessionID: adapterFixtureSession}, func(round int, req core.ChatRequest) (*core.ChatResponse, error) {
		switch round {
		case 1:
			if names := adapterVisibleFixtureTools(req); !slices.Equal(names, []string{"fixture_note", "fixture_query", "fixture_transform"}) {
				return nil, fmt.Errorf("replacement catalog = %v", names)
			}
			return adapterToolCallReply(adapterCall("replacement", "fixture_note", `{"note":"replacement"}`)), nil
		case 2:
			message, ok := adapterToolMessage(req, "replacement")
			if !ok || !strings.Contains(fmt.Sprint(message.Content), `"count":4`) {
				return nil, fmt.Errorf("replacement result: %+v", message)
			}
			return adapterTextReply("replacement-done"), nil
		default:
			return nil, fmt.Errorf("unexpected round %d", round)
		}
	})
	if result.Error != nil || result.Content != "replacement-done" || handler.scopeCount() != before+1 {
		t.Fatalf("replacement dialogue: %+v scopes=%d", result, handler.scopeCount())
	}
	if scope := handler.lastScope(); scope.Identity.Generation != replacementStatus.Generation {
		t.Fatalf("replacement capability scope generation = %d, want %d", scope.Identity.Generation, replacementStatus.Generation)
	}

	// Disabling the owning Run removes its tools but leaves the provider and
	// the real balance_query consumer service healthy. Re-enable creates a
	// fresh generation with a new capability grant.
	if err := graph.Disable("fixture-ts-consumer"); err != nil {
		t.Fatal(err)
	}
	if replacementExt.Valid() {
		t.Fatal("disabled generation remained valid")
	}
	result = adapterDialogue(t, engine, llm.RunContext{SessionID: adapterFixtureSession}, func(_ int, req core.ChatRequest) (*core.ChatResponse, error) {
		if names := adapterVisibleFixtureTools(req); len(names) != 0 {
			return nil, fmt.Errorf("disabled extension remained advertised: %v", names)
		}
		return adapterTextReply("disabled-extension-done"), nil
	})
	if result.Error != nil || result.Content != "disabled-extension-done" {
		t.Fatalf("disabled extension dialogue: %+v", result)
	}
	if got, err := engine.ToolRegistry[balancequery.ToolName].Execute("{}"); err != nil || got != `{"balance":777}` {
		t.Fatalf("provider service disturbed by consumer disable = %q %v", got, err)
	}
	if err := graph.Enable(t.Context(), "fixture-ts-consumer"); err != nil {
		t.Fatal(err)
	}
	reenabled := adapterWaitState(t, graph, "fixture-ts-consumer", pluginlife.Active)
	if reenabled.Generation <= replacementStatus.Generation {
		t.Fatalf("re-enabled generation reused: %+v", reenabled)
	}
	before = handler.scopeCount()
	result = adapterDialogue(t, engine, llm.RunContext{SessionID: adapterFixtureSession}, func(round int, req core.ChatRequest) (*core.ChatResponse, error) {
		switch round {
		case 1:
			return adapterToolCallReply(adapterCall("reenabled", "fixture_note", `{"note":"reenabled"}`)), nil
		case 2:
			message, ok := adapterToolMessage(req, "reenabled")
			if !ok || !strings.Contains(fmt.Sprint(message.Content), `"count":5`) {
				return nil, fmt.Errorf("re-enabled result: %+v", message)
			}
			return adapterTextReply("reenabled-done"), nil
		default:
			return nil, fmt.Errorf("unexpected round %d", round)
		}
	})
	if result.Error != nil || result.Content != "reenabled-done" || handler.scopeCount() != before+1 {
		t.Fatalf("re-enabled dialogue: %+v scopes=%d", result, handler.scopeCount())
	}
	if scope := handler.lastScope(); scope.Identity.Generation != reenabled.Generation {
		t.Fatalf("re-enabled scope generation = %d, want %d", scope.Identity.Generation, reenabled.Generation)
	}

	// Disabling the provider cascades the consumer to Waiting and revokes its
	// extension generation. Restoring the provider recovers both services.
	if err := graph.Disable("fixture-ts-provider"); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, "fixture-ts-consumer", pluginlife.Waiting)
	if box.get() != nil && box.get().Valid() {
		t.Fatal("consumer survived provider disable")
	}
	if err := graph.Enable(t.Context(), "fixture-ts-provider"); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, "fixture-ts-provider", pluginlife.Active)
	recovered := adapterWaitState(t, graph, "fixture-ts-consumer", pluginlife.Active)
	if recovered.Generation <= reenabled.Generation {
		t.Fatalf("consumer recovery reused generation: %+v", recovered)
	}
	adapterWaitState(t, graph, "balance-query", pluginlife.Active)
	if got, err := engine.ToolRegistry[balancequery.ToolName].Execute("{}"); err != nil || got != `{"balance":777}` {
		t.Fatalf("balance_query after provider recovery = %q %v", got, err)
	}
}

func TestPluginExtensionAdapterRejectsCrossInstanceAssembly(t *testing.T) {
	t.Run("foreign runtime engine", func(t *testing.T) {
		rtA, graphA, engineA := adapterRuntime(t)
		adapterRegisterProvider(t, rtA, graphA, engineA)
		_, _, engineB := adapterRuntime(t)
		if engineA.InstanceID == engineB.InstanceID {
			t.Fatal("test needs distinct runtimes")
		}
		handler := &adapterCapabilityHandler{}
		gate := pluginpoc.NewCapabilityGate(handler)
		def := adapterConsumerDefinition(t, rtA, engineB, gate, adapterConsumerOptions{
			pluginID: "foreign-consumer",
			granted:  []string{"fixture.notes"},
		})
		if err := graphA.Register(t.Context(), def, true); !errors.Is(err, pluginpoc.ErrDenied) {
			t.Fatalf("foreign engine registration = %v, want denied", err)
		}
		if engineB.HasManagedTool("fixture_query") || engineB.HasManagedTool("fixture_note") {
			t.Fatal("definition using foreign engine published tools")
		}
		if handler.scopeCount() != 0 || len(handler.noteList()) != 0 {
			t.Fatal("rejected definition reached capability handler")
		}
	})

	t.Run("foreign runtime hub", func(t *testing.T) {
		rtA, graphA, engineA := adapterRuntime(t)
		adapterRegisterProvider(t, rtA, graphA, engineA)
		rtB, _, _ := adapterRuntime(t)
		handler := &adapterCapabilityHandler{}
		gate := pluginpoc.NewCapabilityGate(handler)
		script := adapterLoadFixture(t, "extension-consumer")
		def, err := NewControlledExtensionDefinition(ExtensionAdapterConfig{
			Runtime: rtA,
			Engine:  engineA,
			Hub:     rtB.assembly.eventHub,
			Gate:    gate,
			Identity: pluginpoc.ExtensionIdentity{
				Instance: engineA.InstanceID, PluginID: "foreign-hub",
				ArtifactID: script.Fixture(), ArtifactDigest: script.Digest(),
			},
			Spec:                adapterConsumerSpec(),
			Script:              script,
			GrantedCapabilities: []string{"fixture.notes"},
			SessionAllowed:      adapterSessionPolicy(adapterFixtureSession),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := graphA.Register(t.Context(), def, true); !errors.Is(err, pluginpoc.ErrDenied) {
			t.Fatalf("foreign hub registration = %v, want denied", err)
		}
		if engineA.HasManagedTool("fixture_query") || engineA.HasManagedTool("fixture_note") {
			t.Fatal("definition using foreign hub published tools")
		}
		if handler.scopeCount() != 0 {
			t.Fatal("rejected definition reached capability handler")
		}
	})

	t.Run("wrong lifecycle graph", func(t *testing.T) {
		rtA, _, engineA := adapterRuntime(t)
		rtB, graphB, engineB := adapterRuntime(t)
		adapterRegisterProvider(t, rtB, graphB, engineB)
		handler := &adapterCapabilityHandler{}
		gate := pluginpoc.NewCapabilityGate(handler)
		def := adapterConsumerDefinition(t, rtA, engineA, gate, adapterConsumerOptions{
			pluginID: "wrong-graph",
			granted:  []string{"fixture.notes"},
		})
		if err := graphB.Register(t.Context(), def, true); !errors.Is(err, pluginpoc.ErrDenied) {
			t.Fatalf("wrong graph registration = %v, want denied", err)
		}
		if engineB.HasManagedTool("fixture_query") || engineB.HasManagedTool("fixture_note") {
			t.Fatal("definition from another lifecycle published tools")
		}
		if handler.scopeCount() != 0 {
			t.Fatal("rejected definition reached capability handler")
		}
	})

	t.Run("same-name instance restart", func(t *testing.T) {
		m := testManager(t)
		id := create(t, m, "extension-adapter-restart").ID
		if err := m.Enable(id, true); err != nil {
			t.Fatal(err)
		}
		oldRuntime := m.instances[id].runtime
		if oldRuntime == nil || oldRuntime.Engine == nil {
			t.Fatal("old runtime missing")
		}
		if err := m.Restart(id); err != nil {
			t.Fatal(err)
		}
		fresh := m.instances[id].runtime
		if fresh == nil || fresh.Engine == nil || fresh == oldRuntime ||
			fresh.Engine == oldRuntime.Engine || fresh.assembly.lifecycle == oldRuntime.assembly.lifecycle {
			t.Fatal("restart did not create a fresh runtime")
		}
		if fresh.Engine.InstanceID == "" || fresh.Engine.InstanceID != oldRuntime.Engine.InstanceID {
			t.Fatalf("restart instance IDs old=%q fresh=%q", oldRuntime.Engine.InstanceID, fresh.Engine.InstanceID)
		}
		graph := fresh.assembly.lifecycle
		t.Cleanup(func() { _ = graph.Close() })
		if err := graph.Disable("balance"); err != nil {
			t.Fatal(err)
		}
		adapterRegisterProvider(t, fresh, graph, fresh.Engine)

		// A definition captured from the previous generation with the same
		// instance ID must not activate in the replacement runtime graph.
		handler := &adapterCapabilityHandler{}
		gate := pluginpoc.NewCapabilityGate(handler)
		stale := adapterConsumerDefinition(t, oldRuntime, oldRuntime.Engine, gate, adapterConsumerOptions{
			pluginID: "stale-runtime",
			granted:  []string{"fixture.notes"},
		})
		if err := graph.Register(t.Context(), stale, true); !errors.Is(err, pluginpoc.ErrDenied) {
			t.Fatalf("stale runtime registration = %v, want denied", err)
		}
		if fresh.Engine.HasManagedTool("fixture_query") || fresh.Engine.HasManagedTool("fixture_note") {
			t.Fatal("stale runtime definition published tools")
		}
		if handler.scopeCount() != 0 {
			t.Fatal("stale runtime definition reached capability handler")
		}

		// Conversely, a fresh runtime claiming the previous generation's engine
		// must also be rejected even though the instance ID string matches.
		claimed := adapterConsumerDefinition(t, fresh, oldRuntime.Engine, gate, adapterConsumerOptions{
			pluginID: "claimed-old-engine",
			granted:  []string{"fixture.notes"},
		})
		if err := graph.Register(t.Context(), claimed, true); !errors.Is(err, pluginpoc.ErrDenied) {
			t.Fatalf("claimed old engine registration = %v, want denied", err)
		}
		if fresh.Engine.HasManagedTool("fixture_query") || fresh.Engine.HasManagedTool("fixture_note") {
			t.Fatal("claimed old engine definition published tools")
		}
		if handler.scopeCount() != 0 {
			t.Fatal("claimed old engine definition reached capability handler")
		}
	})

	t.Run("missing identity", func(t *testing.T) {
		rt, _, engine := adapterRuntime(t)
		script := adapterLoadFixture(t, "extension-consumer")
		handler := &adapterCapabilityHandler{}
		gate := pluginpoc.NewCapabilityGate(handler)
		base := ExtensionAdapterConfig{
			Runtime: rt,
			Engine:  engine,
			Hub:     rt.assembly.eventHub,
			Gate:    gate,
			Identity: pluginpoc.ExtensionIdentity{
				Instance: engine.InstanceID, PluginID: "missing-identity",
				ArtifactID: script.Fixture(), ArtifactDigest: script.Digest(),
			},
			Spec:                adapterConsumerSpec(),
			Script:              script,
			GrantedCapabilities: []string{"fixture.notes"},
			SessionAllowed:      adapterSessionPolicy(adapterFixtureSession),
		}
		for _, test := range []struct {
			name   string
			mutate func(*ExtensionAdapterConfig)
		}{
			{"missing runtime", func(cfg *ExtensionAdapterConfig) { cfg.Runtime = nil }},
			{"missing engine", func(cfg *ExtensionAdapterConfig) { cfg.Engine = nil }},
			{"missing hub", func(cfg *ExtensionAdapterConfig) { cfg.Hub = nil }},
			{"missing instance identity", func(cfg *ExtensionAdapterConfig) { cfg.Identity.Instance = "" }},
			{"foreign instance identity", func(cfg *ExtensionAdapterConfig) { cfg.Identity.Instance = "other-instance" }},
		} {
			cfg := base
			test.mutate(&cfg)
			if _, err := NewControlledExtensionDefinition(cfg); !errors.Is(err, pluginpoc.ErrInvalid) {
				t.Fatalf("%s: error = %v, want invalid", test.name, err)
			}
		}
	})
}

func TestPluginExtensionAdapterHeldGenerationHiddenAndDenied(t *testing.T) {
	rt, graph, engine := adapterRuntime(t)
	adapterRegisterProvider(t, rt, graph, engine)
	handler := &adapterCapabilityHandler{}
	gate := pluginpoc.NewCapabilityGate(handler)
	var box adapterExtensionBox
	base := adapterConsumerDefinition(t, rt, engine, gate, adapterConsumerOptions{
		pluginID: "fixture-ts-consumer",
		granted:  []string{"fixture.notes"},
		onStart:  box.onStart,
	})
	var heldRun atomic.Pointer[pluginlife.Run]
	def := base
	def.Activate = func(ctx context.Context, run *pluginlife.Run) error {
		if err := base.Activate(ctx, run); err != nil {
			return err
		}
		heldRun.Store(run)
		return run.Hold()
	}
	if err := graph.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, "fixture-ts-consumer", pluginlife.Starting)
	ext := box.get()
	run := heldRun.Load()
	if ext == nil || run == nil || run.Active() || ext.Valid() {
		t.Fatal("held generation reported active")
	}
	if _, err := ext.CallTool(context.Background(), "fixture_note", `{"note":"held-pointer"}`); !errors.Is(err, pluginpoc.ErrDenied) {
		t.Fatalf("held saved extension CallTool: %v", err)
	}
	if handler.scopeCount() != 0 {
		t.Fatal("held extension reached capability handler")
	}

	var heldTools []string
	result := adapterDialogue(t, engine, llm.RunContext{SessionID: adapterFixtureSession}, func(round int, req core.ChatRequest) (*core.ChatResponse, error) {
		switch round {
		case 1:
			heldTools = adapterVisibleFixtureTools(req)
			// Even an explicit model call to the unadvertised name is denied.
			return adapterToolCallReply(adapterCall("held", "fixture_query", `{}`)), nil
		default:
			return adapterTextReply("held-done"), nil
		}
	})
	if len(heldTools) != 0 {
		t.Fatalf("held extension advertised: %v", heldTools)
	}
	if result.Error != nil || result.Content != "held-done" {
		t.Fatalf("held dialogue: %+v", result)
	}
	if handler.scopeCount() != 0 {
		t.Fatal("held tool call reached capability handler")
	}

	if err := run.Release(); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, graph, "fixture-ts-consumer", pluginlife.Active)
	if !ext.Valid() {
		t.Fatal("released generation still invalid")
	}
	result = adapterDialogue(t, engine, llm.RunContext{SessionID: adapterFixtureSession}, func(round int, req core.ChatRequest) (*core.ChatResponse, error) {
		switch round {
		case 1:
			if names := adapterVisibleFixtureTools(req); !slices.Equal(names, []string{"fixture_note", "fixture_query", "fixture_transform"}) {
				return nil, fmt.Errorf("released catalog = %v", names)
			}
			return adapterToolCallReply(
				adapterCall("released-query", "fixture_query", `{}`),
				adapterCall("released-note", "fixture_note", `{"note":"released"}`),
			), nil
		case 2:
			queryMessage, ok := adapterToolMessage(req, "released-query")
			if !ok || !strings.Contains(fmt.Sprint(queryMessage.Content), `{"balance":777}`) {
				return nil, fmt.Errorf("released query result: %+v", queryMessage)
			}
			noteMessage, ok := adapterToolMessage(req, "released-note")
			if !ok || !strings.Contains(fmt.Sprint(noteMessage.Content), `"count":1`) {
				return nil, fmt.Errorf("released note result: %+v", noteMessage)
			}
			return adapterTextReply("released-done"), nil
		default:
			return nil, fmt.Errorf("unexpected round %d", round)
		}
	})
	if result.Error != nil || result.Content != "released-done" || handler.scopeCount() != 1 {
		t.Fatalf("released dialogue: %+v scopes=%d", result, handler.scopeCount())
	}
}
