//go:build plugins

package pluginpoc

import (
	"context"
	"encoding/base64"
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

	"github.com/GuaiZai233/FrostAgent/internal/events"
	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
)

const (
	extensionInstance       = "fixture-instance"
	extensionProviderDigest = "f91cf99e6b3cfecb6b4bbce2ce4db4b501bd764351a78e7009952103c2c85ecf"
	extensionConsumerDigest = "542cb0e53c4af7a1ed75209c7d6454fcbb9a1fc9e9207fa9f2b383d55e1c8410"
)

func extensionFixture(t *testing.T, id, _ string) ControlledScript {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "libs", "frostagent-core", "fixtures", id+".bundle"))
	if err != nil {
		t.Fatal(err)
	}
	script, err := LoadControlledExtension(id, raw)
	if err != nil {
		t.Fatal(err)
	}
	return script
}

func extensionProviderScript(t *testing.T) ControlledScript {
	return extensionFixture(t, "extension-provider", extensionProviderDigest)
}

func extensionConsumerScript(t *testing.T) ControlledScript {
	return extensionFixture(t, "extension-consumer", extensionConsumerDigest)
}

func extensionProviderSpec() ExtensionSpec {
	return ExtensionSpec{
		ProvidesServices: []ExtensionServiceSpec{
			{Name: "balance", Operations: []string{"configured", "query"}},
			{Name: "textkit", Operations: []string{"transform", "sum"}},
		},
		Events: []ExtensionEventSpec{{Name: "fixture/waterfall", Middleware: true}},
	}
}

func extensionConsumerSpec() ExtensionSpec {
	return ExtensionSpec{
		RequiresServices: []string{"balance", "textkit"},
		Events: []ExtensionEventSpec{
			{Name: "fixture/waterfall", Middleware: true},
			{Name: "fixture/stored"},
		},
		Tools:        []string{"fixture_query", "fixture_transform", "fixture_note"},
		Capabilities: []string{"fixture.notes"},
	}
}

type extensionHarness struct {
	manager *pluginlife.Manager
	hub     *events.Hub
	scope   *runtimescope.Scope
	gate    *CapabilityGate
}

func newExtensionHarness(t *testing.T, handler CapabilityHandler) extensionHarness {
	t.Helper()
	scope := runtimescope.New(nil, nil, logs.New("fixture", "fixture", 200))
	hub := events.New(scope)
	hub.Start()
	manager := pluginlife.New(scope.Lifetime(), nil)
	if err := hub.BindLifecycle(manager); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = manager.Close()
		hub.Close()
		scope.Cancel()
		scope.Wait()
	})
	var gate *CapabilityGate
	if handler != nil {
		gate = NewCapabilityGate(handler)
	}
	return extensionHarness{manager: manager, hub: hub, scope: scope, gate: gate}
}

func waitExtensionState(t *testing.T, manager *pluginlife.Manager, id string, want pluginlife.State) pluginlife.Status {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for {
		status, ok := manager.Status(id)
		if ok && status.State == want {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("plugin %s state = %+v (%v), want %s", id, status, status.Err, want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

type extensionBox struct {
	mu  sync.Mutex
	ext *Extension
}

func (b *extensionBox) set(ext *Extension) {
	b.mu.Lock()
	b.ext = ext
	b.mu.Unlock()
}

func (b *extensionBox) get() *Extension {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.ext
}

func (b *extensionBox) onStart(ext *Extension) { b.set(ext) }

type extensionCapture struct {
	mu   sync.Mutex
	list []*Extension
}

func (c *extensionCapture) onStart(ext *Extension) {
	if ext == nil {
		return
	}
	c.mu.Lock()
	c.list = append(c.list, ext)
	c.mu.Unlock()
}

func (c *extensionCapture) last() *Extension {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.list) == 0 {
		return nil
	}
	return c.list[len(c.list)-1]
}

func (c *extensionCapture) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.list)
}

type serviceBox struct {
	mu      sync.Mutex
	service pluginlife.Service
}

func (b *serviceBox) set(service pluginlife.Service) {
	b.mu.Lock()
	b.service = service
	b.mu.Unlock()
}

func (b *serviceBox) get() pluginlife.Service {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.service
}

func extensionProviderConfig(t *testing.T, h extensionHarness, pluginID string, box *extensionBox) pluginlife.Definition {
	t.Helper()
	def, err := NewExtensionDefinition(ExtensionConfig{
		Identity: ExtensionIdentity{
			Instance: extensionInstance, PluginID: pluginID,
			ArtifactID: "extension-provider", ArtifactDigest: extensionProviderDigest,
		},
		Spec:   extensionProviderSpec(),
		Script: extensionProviderScript(t),
		Hub:    h.hub,
		OnStart: func(ext *Extension) {
			if box != nil {
				box.set(ext)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return def
}

func extensionConsumerConfig(t *testing.T, h extensionHarness, pluginID string, box *extensionBox, granted []string) pluginlife.Definition {
	t.Helper()
	def, err := NewExtensionDefinition(ExtensionConfig{
		Identity: ExtensionIdentity{
			Instance: extensionInstance, PluginID: pluginID,
			ArtifactID: "extension-consumer", ArtifactDigest: extensionConsumerDigest,
		},
		Spec:                extensionConsumerSpec(),
		Script:              extensionConsumerScript(t),
		Hub:                 h.hub,
		Gate:                h.gate,
		GrantedCapabilities: granted,
		OnStart: func(ext *Extension) {
			if box != nil {
				box.set(ext)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return def
}

func TestExtensionGoToTypeScriptService(t *testing.T) {
	h := newExtensionHarness(t, nil)
	provider := extensionProviderConfig(t, h, "fixture-ts-provider", nil)
	if err := h.manager.Register(t.Context(), provider, true); err != nil {
		t.Fatal(err)
	}
	providerStatus := waitExtensionState(t, h.manager, "fixture-ts-provider", pluginlife.Active)
	status, ok := h.manager.ServiceStatus("textkit")
	if !ok || status.ProviderID != "fixture-ts-provider" || status.Generation != providerStatus.Generation ||
		!slices.Equal(status.Operations, []string{"sum", "transform"}) {
		t.Fatalf("provider service status: %+v %t", status, ok)
	}
	var box serviceBox
	consumer := pluginlife.Definition{
		ID: "go-textkit-consumer", Version: "1", Source: pluginlife.Native,
		RequiresServices: []string{"textkit"},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			service := run.ServiceByName("textkit")
			if !service.Available() {
				return errors.New("textkit unavailable")
			}
			box.set(service)
			return nil
		},
	}
	if err := h.manager.Register(t.Context(), consumer, true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "go-textkit-consumer", pluginlife.Active)
	handle := box.get()
	value, err := handle.CallOperation(t.Context(), "transform", map[string]any{"text": "hi"})
	if err != nil || value != "[hi]" {
		t.Fatalf("Go -> TS transform: %#v %v", value, err)
	}
	value, err = handle.CallOperation(t.Context(), "sum", map[string]any{"left": 2, "right": 3})
	if err != nil || value != float64(5) {
		t.Fatalf("Go -> TS sum: %#v %v", value, err)
	}
}

func TestExtensionTypeScriptToGoService(t *testing.T) {
	h := newExtensionHarness(t, newTestNotesCapability())
	provider := pluginlife.Definition{
		ID: "go-service-provider", Version: "1", Source: pluginlife.Native,
		ProvidesServices: []string{"balance", "textkit"},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			balance := map[string]pluginlife.Handler{
				"configured": func(context.Context, any) (any, error) { return true, nil },
				"query":      func(context.Context, any) (any, error) { return `{"balance":42}`, nil },
			}
			textkit := map[string]pluginlife.Handler{
				"transform": func(_ context.Context, input any) (any, error) {
					record := extensionRecord(input)
					text, ok := record["text"].(string)
					if !ok {
						return nil, ErrInvalid
					}
					return fmt.Sprintf("go[%s]", text), nil
				},
				"sum": func(_ context.Context, input any) (any, error) {
					record := extensionRecord(input)
					left, leftOK := record["left"].(float64)
					right, rightOK := record["right"].(float64)
					if !leftOK || !rightOK {
						return nil, ErrInvalid
					}
					return left + right, nil
				},
			}
			if err := run.ProvideService("balance", balance); err != nil {
				return err
			}
			return run.ProvideService("textkit", textkit)
		},
	}
	if err := h.manager.Register(t.Context(), provider, true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "go-service-provider", pluginlife.Active)
	var box extensionBox
	consumer := extensionConsumerConfig(t, h, "fixture-ts-consumer", &box, []string{"fixture.notes"})
	if err := h.manager.Register(t.Context(), consumer, true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "fixture-ts-consumer", pluginlife.Active)
	ext := box.get()
	if ext == nil {
		t.Fatal("consumer did not start")
	}
	tools := ext.Tools()
	if len(tools) != 3 || tools[0].Name != "fixture_query" || tools[1].Name != "fixture_transform" ||
		tools[2].Name != "fixture_note" || tools[1].Parameters["type"] != "object" {
		t.Fatalf("declared tools: %+v", tools)
	}
	value, err := ext.CallTool(t.Context(), "fixture_transform", `{"text":"abc"}`)
	if err != nil || value != "go[abc]" {
		t.Fatalf("TS -> Go transform: %q %v", value, err)
	}
	value, err = ext.CallTool(t.Context(), "fixture_query", `{}`)
	if err != nil || value != `{"balance":42}` {
		t.Fatalf("TS -> Go query: %q %v", value, err)
	}
	if _, err := ext.CallTool(t.Context(), "missing_tool", `{}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("undeclared tool: %v", err)
	}
	// A failing tool call is a value/error for this generation; other plugins
	// and subsequent calls remain healthy.
	if _, err := ext.CallTool(t.Context(), "fixture_transform", `{"text":42}`); err == nil {
		t.Fatal("invalid tool input succeeded")
	}
	if value, err := ext.CallTool(t.Context(), "fixture_query", `{}`); err != nil || value != `{"balance":42}` {
		t.Fatalf("consumer degraded after a failed call: %q %v", value, err)
	}
	if status, _ := h.manager.Status("go-service-provider"); status.State != pluginlife.Active {
		t.Fatalf("provider disturbed by consumer call: %+v", status)
	}
}

func TestExtensionTypeScriptToTypeScriptCustomServices(t *testing.T) {
	h := newExtensionHarness(t, newTestNotesCapability())
	var providerBox extensionBox
	provider := extensionProviderConfig(t, h, "fixture-ts-provider", &providerBox)
	if err := h.manager.Register(t.Context(), provider, true); err != nil {
		t.Fatal(err)
	}
	providerStatus := waitExtensionState(t, h.manager, "fixture-ts-provider", pluginlife.Active)
	var consumerBox extensionBox
	consumer := extensionConsumerConfig(t, h, "fixture-ts-consumer", &consumerBox, []string{"fixture.notes"})
	if err := h.manager.Register(t.Context(), consumer, true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "fixture-ts-consumer", pluginlife.Active)
	ext := consumerBox.get()
	if ext == nil {
		t.Fatal("consumer did not start")
	}
	value, err := ext.CallTool(t.Context(), "fixture_transform", `{"text":"ts"}`)
	if err != nil || value != "[ts]" {
		t.Fatalf("TS -> TS transform: %q %v", value, err)
	}
	value, err = ext.CallTool(t.Context(), "fixture_query", `{}`)
	if err != nil || value != `{"balance":777}` {
		t.Fatalf("TS -> TS query: %q %v", value, err)
	}
	var goBox serviceBox
	goConsumer := pluginlife.Definition{
		ID: "go-textkit-consumer", Version: "1", Source: pluginlife.Native,
		RequiresServices: []string{"textkit"},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			service := run.ServiceByName("textkit")
			if !service.Available() {
				return errors.New("textkit unavailable")
			}
			goBox.set(service)
			return nil
		},
	}
	if err := h.manager.Register(t.Context(), goConsumer, true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "go-textkit-consumer", pluginlife.Active)
	if value, err := goBox.get().CallOperation(t.Context(), "sum", map[string]any{"left": 3, "right": 4}); err != nil || value != float64(7) {
		t.Fatalf("Go -> TS sum: %#v %v", value, err)
	}
	status, ok := h.manager.ServiceStatus("textkit")
	if !ok || status.ProviderID != "fixture-ts-provider" || status.Generation != providerStatus.Generation {
		t.Fatalf("textkit status: %+v %t", status, ok)
	}
	if _, err := ext.CallTool(t.Context(), "fixture_transform", `{"bad":true}`); err == nil {
		t.Fatal("invalid transform input succeeded")
	}
	if value, err := ext.CallTool(t.Context(), "fixture_query", `{}`); err != nil || value != `{"balance":777}` {
		t.Fatalf("TS provider disturbed after failed operation: %q %v", value, err)
	}
	if providerBox.get() == nil {
		t.Fatal("provider extension missing")
	}
}

func TestExtensionGoToGoNativeAndBalanceReplacement(t *testing.T) {
	h := newExtensionHarness(t, newTestNotesCapability())

	// Native Go -> Go path stays direct and does not parse or execute JS.
	var goBox serviceBox
	nativeProvider := pluginlife.Definition{
		ID: "native-ops", Version: "1", Source: pluginlife.Native,
		ProvidesServices: []string{"native-ops"},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			return run.ProvideService("native-ops", map[string]pluginlife.Handler{
				"echo": func(_ context.Context, input any) (any, error) { return input, nil },
			})
		},
	}
	if err := h.manager.Register(t.Context(), nativeProvider, true); err != nil {
		t.Fatal(err)
	}
	nativeConsumer := pluginlife.Definition{
		ID: "native-consumer", Version: "1", Source: pluginlife.Native,
		RequiresServices: []string{"native-ops"},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			service := run.ServiceByName("native-ops")
			if !service.Available() {
				return errors.New("native-ops unavailable")
			}
			goBox.set(service)
			return nil
		},
	}
	if err := h.manager.Register(t.Context(), nativeConsumer, true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "native-consumer", pluginlife.Active)
	if value, err := goBox.get().CallOperation(t.Context(), "echo", "native"); err != nil || value != "native" {
		t.Fatalf("Go -> Go call: %#v %v", value, err)
	}

	// Replaceable public balance provider: Go builtin -> TypeScript fixture.
	builtinBalance := pluginlife.Definition{
		ID: "builtin-balance", Version: "1", Source: pluginlife.Native,
		ProvidesServices: []string{"balance"},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			return run.ProvideService("balance", map[string]pluginlife.Handler{
				"configured": func(context.Context, any) (any, error) { return true, nil },
				"query":      func(context.Context, any) (any, error) { return `{"balance":42}`, nil },
			})
		},
	}
	if err := h.manager.Register(t.Context(), builtinBalance, true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "builtin-balance", pluginlife.Active)
	builtinStatus, ok := h.manager.ServiceStatus("balance")
	if !ok || builtinStatus.ProviderID != "builtin-balance" {
		t.Fatalf("builtin balance status: %+v %t", builtinStatus, ok)
	}
	var queryBox serviceBox
	balanceQuery := pluginlife.Definition{
		ID: "balance-query", Version: "1", Source: pluginlife.Native,
		RequiresServices: []string{"balance"},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			service := run.ServiceByName("balance")
			if !service.Available() {
				return errors.New("balance unavailable")
			}
			queryBox.set(service)
			return nil
		},
	}
	if err := h.manager.Register(t.Context(), balanceQuery, true); err != nil {
		t.Fatal(err)
	}
	queryStatus := waitExtensionState(t, h.manager, "balance-query", pluginlife.Active)
	oldHandle := queryBox.get()
	if value, err := oldHandle.CallOperation(t.Context(), "query", nil); err != nil || value != `{"balance":42}` {
		t.Fatalf("builtin balance query: %#v %v", value, err)
	}

	var failedCandidate extensionBox
	tsProvider := extensionProviderConfig(t, h, "fixture-ts-provider", &failedCandidate)
	err := h.manager.Register(t.Context(), tsProvider, true)
	var conflict *pluginlife.ServiceConflict
	if !errors.Is(err, pluginlife.ErrConflict) || !errors.As(err, &conflict) ||
		conflict.Service != "balance" || conflict.ProviderID != "builtin-balance" ||
		conflict.CandidateID != "fixture-ts-provider" {
		t.Fatalf("conflicting TS provider: %v %+v", err, conflict)
	}
	if status, _ := h.manager.Status("builtin-balance"); status.State != pluginlife.Active {
		t.Fatalf("builtin balance disturbed by failed candidate: %+v", status)
	}
	if status, _ := h.manager.Status("balance-query"); status.State != pluginlife.Active ||
		status.Generation != queryStatus.Generation {
		t.Fatalf("balance-query disturbed by failed candidate: %+v", status)
	}
	if status, ok := h.manager.ServiceStatus("balance"); !ok || status.ProviderID != "builtin-balance" ||
		status.Generation != builtinStatus.Generation {
		t.Fatalf("failed candidate replaced healthy service: %+v %t", status, ok)
	}
	if _, err := oldHandle.CallOperation(t.Context(), "query", nil); err != nil {
		t.Fatalf("healthy old handle broken: %v", err)
	}
	if candidate := failedCandidate.get(); candidate != nil {
		if candidate.session.vm != nil {
			t.Fatal("failed candidate VM was not disposed")
		}
		if _, err := candidate.CallTool(t.Context(), "fixture_query", `{}`); !errors.Is(err, ErrDenied) {
			t.Fatalf("failed candidate retained authority: %v", err)
		}
	} else {
		t.Fatal("conflict candidate never reached activation start")
	}

	if err := h.manager.Disable("builtin-balance"); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "balance-query", pluginlife.Waiting)
	if oldHandle.Available() {
		t.Fatal("old balance handle survived provider disable")
	}
	if _, err := oldHandle.CallOperation(t.Context(), "query", nil); !errors.Is(err, pluginlife.ErrRetired) {
		t.Fatalf("old handle after disable: %v", err)
	}
	if err := h.manager.Enable(t.Context(), "fixture-ts-provider"); err != nil {
		t.Fatal(err)
	}
	providerStatus := waitExtensionState(t, h.manager, "fixture-ts-provider", pluginlife.Active)
	replacementStatus, ok := h.manager.ServiceStatus("balance")
	if !ok || replacementStatus.ProviderID != "fixture-ts-provider" ||
		replacementStatus.Generation != providerStatus.Generation {
		t.Fatalf("replacement balance status: %+v %t", replacementStatus, ok)
	}
	recovered := waitExtensionState(t, h.manager, "balance-query", pluginlife.Active)
	if recovered.Generation == queryStatus.Generation {
		t.Fatalf("balance-query generation reused: %+v", recovered)
	}
	newHandle := queryBox.get()
	if value, err := newHandle.CallOperation(t.Context(), "query", nil); err != nil || value != `{"balance":777}` {
		t.Fatalf("Go consumer of TS balance: %#v %v", value, err)
	}
	if configured, err := newHandle.CallOperation(t.Context(), "configured", nil); err != nil || configured != true {
		t.Fatalf("Go consumer of TS balance configured: %#v %v", configured, err)
	}
	if _, err := oldHandle.CallOperation(t.Context(), "query", nil); !errors.Is(err, pluginlife.ErrRetired) {
		t.Fatalf("old handle reached replacement provider: %v", err)
	}

	var consumerBox extensionBox
	tsConsumer := extensionConsumerConfig(t, h, "fixture-ts-consumer", &consumerBox, []string{"fixture.notes"})
	if err := h.manager.Register(t.Context(), tsConsumer, true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "fixture-ts-consumer", pluginlife.Active)
	if value, err := consumerBox.get().CallTool(t.Context(), "fixture_query", `{}`); err != nil || value != `{"balance":777}` {
		t.Fatalf("TS consumer of replacement balance: %q %v", value, err)
	}
	if value, err := consumerBox.get().CallTool(t.Context(), "fixture_transform", `{"text":"x"}`); err != nil || value != "[x]" {
		t.Fatalf("TS consumer of replacement textkit: %q %v", value, err)
	}

	// Removing the replacement suspends consumers; the original provider can
	// recover them without changing either consumer.
	if err := h.manager.Disable("fixture-ts-provider"); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "balance-query", pluginlife.Waiting)
	waitExtensionState(t, h.manager, "fixture-ts-consumer", pluginlife.Waiting)
	if ext := consumerBox.get(); ext != nil {
		if _, err := ext.CallTool(t.Context(), "fixture_query", `{}`); err == nil {
			t.Fatal("disabled extension still answered")
		}
	}
	if err := h.manager.Enable(t.Context(), "builtin-balance"); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "balance-query", pluginlife.Active)
	if value, err := queryBox.get().CallOperation(t.Context(), "query", nil); err != nil || value != `{"balance":42}` {
		t.Fatalf("recovered builtin consumer: %#v %v", value, err)
	}
}

func extensionRecord(value any) map[string]any {
	if record, ok := value.(map[string]any); ok {
		return record
	}
	return map[string]any{}
}

func extensionStrings(value any) []string {
	switch entries := value.(type) {
	case []string:
		return slices.Clone(entries)
	case []any:
		out := make([]string, 0, len(entries))
		for _, entry := range entries {
			if text, ok := entry.(string); ok {
				out = append(out, text)
			}
		}
		return out
	default:
		return nil
	}
}

func extensionText(value any) string {
	text, _ := value.(string)
	return text
}

func extensionMiddlewareEvent(value any) (string, []string, bool) {
	record := extensionRecord(value)
	text := extensionText(record["text"])
	trace := extensionStrings(record["trace"])
	halt, _ := record["halt"].(bool)
	return text, trace, halt
}

func TestExtensionMixedWaterfallAndObservers(t *testing.T) {
	h := newExtensionHarness(t, newTestNotesCapability())
	var tailCalls atomic.Int32
	var goObserverCalls atomic.Int32

	goHead := pluginlife.Definition{
		ID: "go-head", Version: "1", Source: pluginlife.Native,
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			_, err := h.hub.SubscribeRun(run, "fixture/waterfall", func(ctx context.Context, call *events.Call) (any, error) {
				if len(call.Args) != 1 {
					return nil, ErrInvalid
				}
				text, trace, halt := extensionMiddlewareEvent(call.Args[0])
				nextEvent := map[string]any{
					"text":  text + "|go-head",
					"trace": append(trace, "go-head-pre"),
				}
				if halt {
					nextEvent["halt"] = true
				}
				value, err := call.Next(ctx, nextEvent)
				if err != nil {
					return nil, err
				}
				resultText, resultTrace, _ := extensionMiddlewareEvent(value)
				return map[string]any{
					"text":  resultText + "|go-head-post",
					"trace": append(resultTrace, "go-head-post"),
				}, nil
			}, false)
			return err
		},
	}
	if err := h.manager.Register(t.Context(), goHead, true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "go-head", pluginlife.Active)

	var providerBox extensionBox
	provider := extensionProviderConfig(t, h, "fixture-ts-provider", &providerBox)
	if err := h.manager.Register(t.Context(), provider, true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "fixture-ts-provider", pluginlife.Active)

	var consumerBox extensionBox
	consumer := extensionConsumerConfig(t, h, "fixture-ts-consumer", &consumerBox, []string{"fixture.notes"})
	if err := h.manager.Register(t.Context(), consumer, true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "fixture-ts-consumer", pluginlife.Active)

	goTail := pluginlife.Definition{
		ID: "go-tail", Version: "1", Source: pluginlife.Native,
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			if _, err := h.hub.SubscribeRun(run, "fixture/waterfall", func(ctx context.Context, call *events.Call) (any, error) {
				if len(call.Args) != 1 {
					return nil, ErrInvalid
				}
				text, trace, halt := extensionMiddlewareEvent(call.Args[0])
				nextEvent := map[string]any{
					"text":  text + "|tail",
					"trace": append(trace, "tail-pre"),
				}
				if halt {
					nextEvent["halt"] = true
				}
				value, err := call.Next(ctx, nextEvent)
				if err != nil {
					return nil, err
				}
				resultText, resultTrace, _ := extensionMiddlewareEvent(value)
				tailCalls.Add(1)
				return map[string]any{
					"text":  resultText + "|tail-post",
					"trace": append(resultTrace, "tail-post"),
				}, nil
			}, false); err != nil {
				return err
			}
			_, err := h.hub.SubscribeRun(run, "fixture/stored", func(_ context.Context, call *events.Call) (any, error) {
				if len(call.Args) != 1 {
					return nil, ErrInvalid
				}
				text, _, _ := extensionMiddlewareEvent(call.Args[0])
				goObserverCalls.Add(1)
				return map[string]any{"observed": text, "by": "go-tail"}, nil
			}, false)
			return err
		},
	}
	if err := h.manager.Register(t.Context(), goTail, true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "go-tail", pluginlife.Active)

	value, err := h.hub.Waterfall(t.Context(), "fixture/waterfall", map[string]any{
		"text": "start", "trace": []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	text, trace, _ := extensionMiddlewareEvent(value)
	const wantText = "start|go-head|provider|consumer|tail|tail-post|consumer-post|provider-post|go-head-post"
	wantTrace := []string{
		"go-head-pre", "provider-pre", "consumer-pre", "tail-pre",
		"tail-post", "consumer-post", "provider-post", "go-head-post",
	}
	if text != wantText || !slices.Equal(trace, wantTrace) {
		t.Fatalf("mixed waterfall = %q %v, want %q %v", text, trace, wantText, wantTrace)
	}
	if tailCalls.Load() != 1 {
		t.Fatalf("tail calls = %d", tailCalls.Load())
	}

	value, err = h.hub.Waterfall(t.Context(), "fixture/waterfall", map[string]any{
		"text": "stop", "trace": []string{}, "halt": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	text, trace, _ = extensionMiddlewareEvent(value)
	const haltText = "stop|go-head|provider|halted|provider-post|go-head-post"
	haltTrace := []string{
		"go-head-pre", "provider-pre", "consumer-pre", "consumer-halt",
		"provider-post", "go-head-post",
	}
	if text != haltText || !slices.Equal(trace, haltTrace) {
		t.Fatalf("halted waterfall = %q %v, want %q %v", text, trace, haltText, haltTrace)
	}
	if tailCalls.Load() != 1 {
		t.Fatalf("halted middleware reached tail: %d", tailCalls.Load())
	}

	observerValue, err := h.hub.Parallel(t.Context(), "fixture/stored", map[string]any{
		"text": "stored", "trace": []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(observerValue) != 2 || goObserverCalls.Load() != 1 {
		t.Fatalf("observers: %#v calls=%d", observerValue, goObserverCalls.Load())
	}
	foundTS, foundGo := false, false
	for _, result := range observerValue {
		record := extensionRecord(result)
		if record["by"] == "consumer-ts" && record["observed"] == "stored" {
			foundTS = true
		}
		if record["by"] == "go-tail" && record["observed"] == "stored" {
			foundGo = true
		}
	}
	if !foundTS || !foundGo {
		t.Fatalf("missing observer results: %#v", observerValue)
	}

	// Disabling a plugin removes its middleware from new dispatches.
	if err := h.manager.Disable("go-tail"); err != nil {
		t.Fatal(err)
	}
	value, err = h.hub.Waterfall(t.Context(), "fixture/waterfall", map[string]any{
		"text": "after", "trace": []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	text, trace, _ = extensionMiddlewareEvent(value)
	const afterText = "after|go-head|provider|consumer|consumer-post|provider-post|go-head-post"
	afterTrace := []string{
		"go-head-pre", "provider-pre", "consumer-pre", "consumer-post",
		"provider-post", "go-head-post",
	}
	if text != afterText || !slices.Equal(trace, afterTrace) {
		t.Fatalf("after disable = %q %v, want %q %v", text, trace, afterText, afterTrace)
	}
}

func extensionCountingProvider(serviceCalls *atomic.Int64) pluginlife.Definition {
	return pluginlife.Definition{
		ID: "go-service-provider", Version: "1", Source: pluginlife.Native,
		ProvidesServices: []string{"balance", "textkit"},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			balance := map[string]pluginlife.Handler{
				"configured": func(context.Context, any) (any, error) { return true, nil },
				"query": func(context.Context, any) (any, error) {
					serviceCalls.Add(1)
					return `{"balance":42}`, nil
				},
			}
			textkit := map[string]pluginlife.Handler{
				"transform": func(_ context.Context, input any) (any, error) {
					text, ok := extensionRecord(input)["text"].(string)
					if !ok {
						return nil, ErrInvalid
					}
					return fmt.Sprintf("go[%s]", text), nil
				},
				"sum": func(_ context.Context, input any) (any, error) {
					record := extensionRecord(input)
					left, leftOK := record["left"].(float64)
					right, rightOK := record["right"].(float64)
					if !leftOK || !rightOK {
						return nil, ErrInvalid
					}
					return left + right, nil
				},
			}
			if err := run.ProvideService("balance", balance); err != nil {
				return err
			}
			return run.ProvideService("textkit", textkit)
		},
	}
}

func extensionAuthorizedConsumerConfig(t *testing.T, h extensionHarness, pluginID string, box *extensionBox, granted []string, authorize func(context.Context, string) error) pluginlife.Definition {
	t.Helper()
	def, err := NewExtensionDefinition(ExtensionConfig{
		Identity: ExtensionIdentity{
			Instance: extensionInstance, PluginID: pluginID,
			ArtifactID: "extension-consumer", ArtifactDigest: extensionConsumerDigest,
		},
		Spec:                extensionConsumerSpec(),
		Script:              extensionConsumerScript(t),
		Hub:                 h.hub,
		Gate:                h.gate,
		GrantedCapabilities: granted,
		AuthorizeCall:       authorize,
		OnStart: func(ext *Extension) {
			if box != nil {
				box.set(ext)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return def
}

func TestExtensionAuthorizeCallGuardsVMAndBridge(t *testing.T) {
	t.Run("bridge side effect denied", func(t *testing.T) {
		h := newExtensionHarness(t, newTestNotesCapability())
		var serviceCalls atomic.Int64
		if err := h.manager.Register(t.Context(), extensionCountingProvider(&serviceCalls), true); err != nil {
			t.Fatal(err)
		}
		waitExtensionState(t, h.manager, "go-service-provider", pluginlife.Active)
		var guardCalls atomic.Int64
		var sawOperation atomic.Bool
		var box extensionBox
		consumer := extensionAuthorizedConsumerConfig(t, h, "fixture-ts-consumer", &box, []string{"fixture.notes"},
			func(_ context.Context, operation string) error {
				if operation == "tool:fixture_query" {
					sawOperation.Store(true)
				}
				if guardCalls.Add(1) > 2 {
					return ErrDenied
				}
				return nil
			})
		if err := h.manager.Register(t.Context(), consumer, true); err != nil {
			t.Fatal(err)
		}
		waitExtensionState(t, h.manager, "fixture-ts-consumer", pluginlife.Active)
		ext := box.get()
		if ext == nil {
			t.Fatal("consumer missing")
		}
		// The first two guard checks admit the call; the bridge check before the
		// service side effect denies it after guest code has started.
		if _, err := ext.CallTool(t.Context(), "fixture_query", `{}`); !errors.Is(err, ErrDenied) {
			t.Fatalf("bridge guard call: %v", err)
		}
		if !sawOperation.Load() || serviceCalls.Load() != 0 {
			t.Fatalf("operation=%t serviceCalls=%d", sawOperation.Load(), serviceCalls.Load())
		}
	})

	t.Run("queued call denied after gate", func(t *testing.T) {
		handler := newBlockingNotesCapability()
		handler.release = make(chan struct{})
		h := newExtensionHarness(t, handler)
		var serviceCalls atomic.Int64
		if err := h.manager.Register(t.Context(), extensionCountingProvider(&serviceCalls), true); err != nil {
			t.Fatal(err)
		}
		waitExtensionState(t, h.manager, "go-service-provider", pluginlife.Active)
		var denied atomic.Bool
		secondStarted := make(chan struct{})
		var once sync.Once
		var box extensionBox
		// Count all operations, not just query, to detect the queued second call's
		// pre-dispatch guard.
		var allCalls atomic.Int64
		consumer := extensionAuthorizedConsumerConfig(t, h, "fixture-ts-consumer", &box, []string{"fixture.notes"},
			func(_ context.Context, _ string) error {
				if denied.Load() {
					return ErrDenied
				}
				if allCalls.Add(1) == 4 {
					once.Do(func() { close(secondStarted) })
				}
				return nil
			})
		if err := h.manager.Register(t.Context(), consumer, true); err != nil {
			t.Fatal(err)
		}
		waitExtensionState(t, h.manager, "fixture-ts-consumer", pluginlife.Active)
		ext := box.get()
		if ext == nil {
			t.Fatal("consumer missing")
		}
		type callResult struct {
			output string
			err    error
		}
		first := make(chan callResult, 1)
		go func() {
			output, err := ext.CallTool(context.Background(), "fixture_note", `{"note":"block:queued"}`)
			first <- callResult{output, err}
		}()
		select {
		case <-handler.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("first call did not enter capability")
		}
		second := make(chan callResult, 1)
		go func() {
			output, err := ext.CallTool(context.Background(), "fixture_query", `{}`)
			second <- callResult{output, err}
		}()
		select {
		case <-secondStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("queued second call did not reach pre-dispatch guard")
		}
		denied.Store(true)
		close(handler.release)
		select {
		case result := <-second:
			if result.output != "" || !errors.Is(result.err, ErrDenied) {
				t.Fatalf("queued call after authorization loss = %q %v", result.output, result.err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("queued call deadlocked")
		}
		select {
		case result := <-first:
			if result.output != "" || !errors.Is(result.err, ErrDenied) {
				t.Fatalf("first call after completion authorization loss = %q %v", result.output, result.err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("first call deadlocked")
		}
		if serviceCalls.Load() != 0 {
			t.Fatalf("revoked queued call reached service: %d", serviceCalls.Load())
		}
	})
}

func TestExtensionResourceByteBridgeGuardAndBudget(t *testing.T) {
	script := extensionFixture(t, "extension-resources", "")
	registerProvider := func(h *extensionHarness, readValue string) (*atomic.Int64, *atomic.Int64) {
		t.Helper()
		var writes, size atomic.Int64
		provider := pluginlife.Definition{
			ID: "resource-provider", Version: "1", Source: pluginlife.Native,
			ProvidesServices: []string{"files", "assets", "cache"},
			Activate: func(_ context.Context, run *pluginlife.Run) error {
				files := map[string]pluginlife.Handler{
					"write": func(_ context.Context, input any) (any, error) {
						writes.Add(1)
						record := extensionRecord(input)
						encoded, ok := record["dataBase64"].(string)
						if !ok {
							return nil, ErrInvalid
						}
						raw, err := base64.StdEncoding.DecodeString(encoded)
						if err != nil {
							return nil, ErrInvalid
						}
						size.Store(int64(len(raw)))
						return int64(len(raw)), nil
					},
					"read": func(context.Context, any) (any, error) { return readValue, nil },
				}
				assets := map[string]pluginlife.Handler{
					"put": func(context.Context, any) (any, error) { return "ref", nil },
					"get": func(context.Context, any) (any, error) {
						return base64.StdEncoding.EncodeToString([]byte{4, 5, 6}), nil
					},
				}
				cache := map[string]pluginlife.Handler{
					"clear": func(context.Context, any) (any, error) { return int64(0), nil },
				}
				if err := run.ProvideService("files", files); err != nil {
					return err
				}
				if err := run.ProvideService("assets", assets); err != nil {
					return err
				}
				return run.ProvideService("cache", cache)
			},
		}
		if err := h.manager.Register(t.Context(), provider, true); err != nil {
			t.Fatal(err)
		}
		waitExtensionState(t, h.manager, "resource-provider", pluginlife.Active)
		return &writes, &size
	}
	registerExtension := func(t *testing.T, h *extensionHarness, id string, authorize func(context.Context, string) error) *extensionBox {
		t.Helper()
		var box extensionBox
		def, err := NewExtensionDefinition(ExtensionConfig{
			Identity: ExtensionIdentity{
				Instance: extensionInstance, PluginID: id,
				ArtifactID: script.Fixture(), ArtifactDigest: script.Digest(),
			},
			Spec: ExtensionSpec{
				RequiresServices: []string{"files", "assets", "cache"},
				Tools:            []string{"fixture_resources"},
			},
			Script:        script,
			AuthorizeCall: authorize,
			OnStart:       box.onStart,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.manager.Register(t.Context(), def, true); err != nil {
			t.Fatal(err)
		}
		waitExtensionState(t, h.manager, id, pluginlife.Active)
		return &box
	}

	t.Run("guard denies byte bridge before side effect", func(t *testing.T) {
		h := newExtensionHarness(t, nil)
		writes, size := registerProvider(&h, base64.StdEncoding.EncodeToString([]byte{1, 2, 3}))
		guardCalls := 0
		box := registerExtension(t, &h, "fixture-res-guard", func(context.Context, string) error {
			guardCalls++
			if guardCalls > 2 {
				return ErrDenied
			}
			return nil
		})
		encoded := base64.StdEncoding.EncodeToString([]byte("abc"))
		args := fmt.Sprintf(`{"service":"files","op":"write","path":"data/x.bin","dataBase64":%q}`, encoded)
		if out, err := box.get().CallTool(t.Context(), "fixture_resources", args); !errors.Is(err, ErrDenied) || out != "" {
			t.Fatalf("guarded byte write = %q %v", out, err)
		}
		if writes.Load() != 0 || size.Load() != 0 {
			t.Fatalf("guarded byte write reached service: writes=%d size=%d", writes.Load(), size.Load())
		}
	})

	t.Run("over-budget byte transfer rejected before conversion", func(t *testing.T) {
		h := newExtensionHarness(t, nil)
		// A single over-budget upload/download exercises the pre-conversion
		// bounds without a multi-million-iteration JavaScript allocation loop.
		overEncoded := strings.Repeat("!", base64.StdEncoding.EncodedLen(jsBudget)+1)
		writes, size := registerProvider(&h, overEncoded)
		box := registerExtension(t, &h, "fixture-res-budget", nil)
		ext := box.get()
		if ext == nil {
			t.Fatal("resource extension missing")
		}
		bridge := &extensionBridge{ext: ext}
		putPayload := `{"service":"files","operation":"write","input":"{\"path\":\"data/over.bin\"}"}`
		if out, binary, handled, err := bridge.serveBytes(
			t.Context(), request{1, "1", extensionPutBytesMethod, putPayload},
			make([]byte, jsBudget+1), true,
		); !handled || binary || out != nil || !errors.Is(err, ErrQuota) {
			t.Fatalf("over-budget byte upload = %q binary=%t handled=%t err=%v", out, binary, handled, err)
		}
		if writes.Load() != 0 || size.Load() != 0 {
			t.Fatalf("over-budget byte upload reached service: writes=%d size=%d", writes.Load(), size.Load())
		}
		getPayload := `{"service":"files","operation":"read","input":"{\"path\":\"data/big.bin\"}"}`
		if out, binary, handled, err := bridge.serveBytes(
			t.Context(), request{1, "2", extensionGetBytesMethod, getPayload}, nil, false,
		); !handled || !binary || out != nil || !errors.Is(err, ErrQuota) {
			t.Fatalf("over-budget byte download = %q binary=%t handled=%t err=%v", out, binary, handled, err)
		}
	})
}

func TestExtensionByteBridgeRuntimeChargeOverBudget(t *testing.T) {
	v, err := newVM(t.Context(), `(async (wire, send) => {
		const request = JSON.parse(wire);
		send(JSON.stringify({
			protocolVersion: 1,
			requestId: request.requestId,
			method: "service.getBytes",
			payload: "{}",
		}));
		return JSON.stringify({
			protocolVersion: 1,
			requestId: request.requestId,
			ok: true,
			data: "done",
		});
	})`)
	if err != nil {
		t.Fatal(err)
	}
	out, err := v.callBoundedWithBytes(t.Context(), request{1, "1", "tool", ""},
		func(context.Context, request) (string, error) { return "", nil },
		func(context.Context, request, []byte, bool) ([]byte, bool, bool, error) {
			return make([]byte, jsBudget+1), true, true, nil
		}, sessionLimits.wire, sessionLimits.result)
	if !errors.Is(err, ErrQuota) || out != "" {
		t.Fatalf("over-budget byte response = %q %v", out, err)
	}
}

func TestExtensionCandidatePrepareAbortCommitAuthorization(t *testing.T) {
	handler := newTestNotesCapability()
	h := newExtensionHarness(t, handler)
	if err := h.manager.Register(t.Context(), extensionProviderConfig(t, h, "fixture-ts-provider", nil), true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "fixture-ts-provider", pluginlife.Active)
	var box extensionBox
	if err := h.manager.Register(t.Context(), extensionConsumerConfig(t, h, "fixture-ts-consumer", &box, []string{"fixture.notes"}), true); err != nil {
		t.Fatal(err)
	}
	oldStatus := waitExtensionState(t, h.manager, "fixture-ts-consumer", pluginlife.Active)
	oldExt := box.get()
	if oldExt == nil || !oldExt.Valid() {
		t.Fatal("initial consumer generation not valid")
	}
	if _, err := oldExt.CallTool(t.Context(), "fixture_note", `{"note":"old-before"}`); err != nil {
		t.Fatalf("old generation before candidate: %v", err)
	}
	if len(handler.noteList()) != 1 {
		t.Fatalf("notes before candidate: %v", handler.noteList())
	}

	candidate, err := h.manager.Prepare(t.Context(), "fixture-ts-consumer", oldStatus.Generation)
	if err != nil {
		t.Fatal(err)
	}
	candidateExt := box.get()
	if candidateExt == nil || candidateExt == oldExt {
		t.Fatal("candidate extension missing")
	}
	if candidateExt.Valid() {
		t.Fatal("prepared candidate reported valid")
	}
	if candidateExt.access == nil || candidateExt.access.usable() {
		t.Fatal("candidate capability grant was not staged-only")
	}
	if _, err := candidateExt.CallTool(t.Context(), "fixture_note", `{"note":"candidate-denied"}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("candidate CallTool: %v", err)
	}
	if _, err := candidateExt.CallTool(t.Context(), "fixture_query", `{}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("candidate host service call: %v", err)
	}
	if len(handler.noteList()) != 1 || handler.scopeCount() != 1 {
		t.Fatal("candidate reached capability handler")
	}
	if status, _ := h.manager.Status("fixture-ts-consumer"); status.State != pluginlife.Active || status.Generation != oldStatus.Generation {
		t.Fatalf("status changed during prepare: %+v", status)
	}
	if !oldExt.Valid() {
		t.Fatal("candidate prepare invalidated active generation")
	}
	if _, err := oldExt.CallTool(t.Context(), "fixture_note", `{"note":"old-during-candidate"}`); err != nil {
		t.Fatalf("old generation during candidate: %v", err)
	}
	if len(handler.noteList()) != 2 {
		t.Fatalf("notes during candidate: %v", handler.noteList())
	}

	if err := candidate.Abort(); err != nil {
		t.Fatal(err)
	}
	if candidateExt.Valid() || !candidateExt.access.revokedState() {
		t.Fatal("aborted candidate retained grant")
	}
	if _, err := candidateExt.CallTool(t.Context(), "fixture_note", `{"note":"aborted"}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("aborted candidate CallTool: %v", err)
	}
	if !oldExt.Valid() {
		t.Fatal("candidate abort invalidated active generation")
	}
	if _, err := oldExt.CallTool(t.Context(), "fixture_note", `{"note":"old-after-abort"}`); err != nil {
		t.Fatalf("old generation after abort: %v", err)
	}
	if len(handler.noteList()) != 3 {
		t.Fatalf("notes after abort: %v", handler.noteList())
	}

	candidate, err = h.manager.Prepare(t.Context(), "fixture-ts-consumer", oldStatus.Generation)
	if err != nil {
		t.Fatal(err)
	}
	replacementExt := box.get()
	if replacementExt == nil || replacementExt == oldExt {
		t.Fatal("replacement extension missing")
	}
	if _, err := oldExt.CallTool(t.Context(), "fixture_note", `{"note":"old-before-commit"}`); err != nil {
		t.Fatalf("old generation before commit: %v", err)
	}
	if len(handler.noteList()) != 4 {
		t.Fatalf("notes before commit: %v", handler.noteList())
	}
	if err := candidate.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	replacementStatus := waitExtensionState(t, h.manager, "fixture-ts-consumer", pluginlife.Active)
	if replacementStatus.Generation <= oldStatus.Generation {
		t.Fatalf("replacement generation: %+v", replacementStatus)
	}
	if oldExt.Valid() || !oldExt.access.revokedState() {
		t.Fatal("replacement did not revoke old generation")
	}
	if _, err := oldExt.CallTool(t.Context(), "fixture_note", `{"note":"old-after-commit"}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("old generation after commit: %v", err)
	}
	if len(handler.noteList()) != 4 || handler.scopeCount() != 4 {
		t.Fatal("revoked old generation reached capability handler")
	}
	if !replacementExt.Valid() {
		t.Fatal("replacement generation invalid")
	}
	output, err := replacementExt.CallTool(t.Context(), "fixture_note", `{"note":"replacement"}`)
	if err != nil {
		t.Fatal(err)
	}
	record := parseCapabilityOutput(t, output)
	wantRequest := fmt.Sprintf("ext:fixture-ts-consumer:%d:1", replacementStatus.Generation)
	if record["count"] != float64(5) || record["request"] != wantRequest {
		t.Fatalf("replacement capability result: %#v, want request %q", record, wantRequest)
	}
	if scope := handler.lastScope(); scope.Identity.Generation != replacementStatus.Generation ||
		scope.Identity.PluginID != "fixture-ts-consumer" {
		t.Fatalf("replacement scope: %+v", scope)
	}
}

func TestExtensionCandidateCommitFailurePreservesActiveGrant(t *testing.T) {
	handler := newTestNotesCapability()
	h := newExtensionHarness(t, handler)
	if err := h.manager.Register(t.Context(), extensionProviderConfig(t, h, "fixture-ts-provider", nil), true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "fixture-ts-provider", pluginlife.Active)
	var capture extensionCapture
	var failCommit atomic.Bool
	def, err := NewExtensionDefinition(ExtensionConfig{
		Identity: ExtensionIdentity{
			Instance: extensionInstance, PluginID: "fixture-ts-consumer",
			ArtifactID: "extension-consumer", ArtifactDigest: extensionConsumerDigest,
		},
		Spec:                extensionConsumerSpec(),
		Script:              extensionConsumerScript(t),
		Hub:                 h.hub,
		Gate:                h.gate,
		GrantedCapabilities: []string{"fixture.notes"},
		PrepareHost: func(context.Context, *pluginlife.Run, *Extension) (func(context.Context, *pluginlife.Run) error, error) {
			return func(context.Context, *pluginlife.Run) error {
				if failCommit.Load() {
					return pluginlife.ErrConflict
				}
				return nil
			}, nil
		},
		OnStart: capture.onStart,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.manager.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	oldStatus := waitExtensionState(t, h.manager, "fixture-ts-consumer", pluginlife.Active)
	oldExt := capture.last()
	if oldExt == nil {
		t.Fatal("initial extension missing")
	}
	if _, err := oldExt.CallTool(t.Context(), "fixture_note", `{"note":"old-before-failure"}`); err != nil {
		t.Fatal(err)
	}
	if len(handler.noteList()) != 1 {
		t.Fatalf("notes: %v", handler.noteList())
	}

	failCommit.Store(true)
	candidate, err := h.manager.Prepare(t.Context(), "fixture-ts-consumer", oldStatus.Generation)
	if err != nil {
		t.Fatal(err)
	}
	candidateExt := capture.last()
	if candidateExt == nil || candidateExt == oldExt {
		t.Fatal("candidate extension missing")
	}
	if err := candidate.Commit(t.Context()); !errors.Is(err, pluginlife.ErrConflict) {
		t.Fatalf("failing candidate commit: %v", err)
	}
	if !oldExt.Valid() {
		t.Fatal("failed candidate invalidated active grant")
	}
	if candidateExt.Valid() || !candidateExt.access.revokedState() {
		t.Fatal("failed candidate retained staged grant")
	}
	if _, err := oldExt.CallTool(t.Context(), "fixture_note", `{"note":"old-after-failure"}`); err != nil {
		t.Fatalf("active generation after failed candidate: %v", err)
	}
	if _, err := candidateExt.CallTool(t.Context(), "fixture_note", `{"note":"failed-candidate"}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("failed candidate CallTool: %v", err)
	}
	if len(handler.noteList()) != 2 || handler.scopeCount() != 2 {
		t.Fatalf("failed candidate reached capability handler: %v", handler.noteList())
	}
	if status, _ := h.manager.Status("fixture-ts-consumer"); status.State != pluginlife.Active || status.Generation != oldStatus.Generation {
		t.Fatalf("status after failed candidate: %+v", status)
	}

	failCommit.Store(false)
	candidate, err = h.manager.Prepare(t.Context(), "fixture-ts-consumer", oldStatus.Generation)
	if err != nil {
		t.Fatal(err)
	}
	if err := candidate.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if oldExt.Valid() {
		t.Fatal("successful replacement left old generation valid")
	}
	if _, err := capture.last().CallTool(t.Context(), "fixture_note", `{"note":"after-recovery"}`); err != nil {
		t.Fatalf("replacement after failure: %v", err)
	}
}

func TestExtensionReplacementCancelsInFlightCapability(t *testing.T) {
	handler := newBlockingNotesCapability()
	h := newExtensionHarness(t, handler)
	if err := h.manager.Register(t.Context(), extensionProviderConfig(t, h, "fixture-ts-provider", nil), true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "fixture-ts-provider", pluginlife.Active)
	var box extensionBox
	if err := h.manager.Register(t.Context(), extensionConsumerConfig(t, h, "fixture-ts-consumer", &box, []string{"fixture.notes"}), true); err != nil {
		t.Fatal(err)
	}
	oldStatus := waitExtensionState(t, h.manager, "fixture-ts-consumer", pluginlife.Active)
	oldExt := box.get()
	results := make(chan struct {
		output string
		err    error
	}, 1)
	go func() {
		output, err := oldExt.CallTool(context.Background(), "fixture_note", `{"note":"block:replace"}`)
		results <- struct {
			output string
			err    error
		}{output, err}
	}()
	select {
	case <-handler.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("blocking capability was not entered")
	}

	// A candidate preparing and aborting while the old call is blocked must not
	// revoke or cancel that call.
	candidate, err := h.manager.Prepare(t.Context(), "fixture-ts-consumer", oldStatus.Generation)
	if err != nil {
		t.Fatal(err)
	}
	if err := candidate.Abort(); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-results:
		t.Fatalf("aborted candidate disturbed in-flight old call: %q %v", result.output, result.err)
	case <-time.After(100 * time.Millisecond):
	}
	if !oldExt.Valid() {
		t.Fatal("aborted candidate invalidated old generation")
	}

	candidate, err = h.manager.Prepare(t.Context(), "fixture-ts-consumer", oldStatus.Generation)
	if err != nil {
		t.Fatal(err)
	}
	committed := make(chan error, 1)
	go func() { committed <- candidate.Commit(t.Context()) }()
	select {
	case err := <-committed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("replacement commit deadlocked on in-flight old call")
	}
	select {
	case result := <-results:
		if result.output != "" || (!errors.Is(result.err, ErrDenied) && !errors.Is(result.err, context.Canceled)) {
			t.Fatalf("in-flight old call after replacement = %q %v", result.output, result.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight old call survived replacement")
	}
	if len(handler.noteList()) != 0 {
		t.Fatalf("revoked in-flight call committed: %v", handler.noteList())
	}
	replacement := box.get()
	if replacement == nil || replacement == oldExt || !replacement.Valid() {
		t.Fatal("replacement generation missing or invalid")
	}
	if _, err := oldExt.CallTool(t.Context(), "fixture_note", `{"note":"old-after-replace"}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("old generation after replacement: %v", err)
	}
	if output, err := replacement.CallTool(t.Context(), "fixture_note", `{"note":"new-after-replace"}`); err != nil {
		t.Fatalf("replacement after in-flight replacement: %q %v", output, err)
	}
}

func TestExtensionHeldGenerationDeniedUntilRelease(t *testing.T) {
	handler := newTestNotesCapability()
	h := newExtensionHarness(t, handler)
	if err := h.manager.Register(t.Context(), extensionProviderConfig(t, h, "fixture-ts-provider", nil), true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "fixture-ts-provider", pluginlife.Active)
	var box extensionBox
	base, err := NewExtensionDefinition(ExtensionConfig{
		Identity: ExtensionIdentity{
			Instance: extensionInstance, PluginID: "fixture-held-consumer",
			ArtifactID: "extension-consumer", ArtifactDigest: extensionConsumerDigest,
		},
		Spec:                extensionConsumerSpec(),
		Script:              extensionConsumerScript(t),
		Hub:                 h.hub,
		Gate:                h.gate,
		GrantedCapabilities: []string{"fixture.notes"},
		OnStart:             box.onStart,
	})
	if err != nil {
		t.Fatal(err)
	}
	var runMu sync.Mutex
	var heldRun *pluginlife.Run
	def := base
	def.Activate = func(ctx context.Context, run *pluginlife.Run) error {
		if err := base.Activate(ctx, run); err != nil {
			return err
		}
		runMu.Lock()
		heldRun = run
		runMu.Unlock()
		return run.Hold()
	}
	if err := h.manager.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "fixture-held-consumer", pluginlife.Starting)
	ext := box.get()
	if ext == nil {
		t.Fatal("held extension missing")
	}
	runMu.Lock()
	run := heldRun
	runMu.Unlock()
	if run == nil || run.Active() || ext.Valid() {
		t.Fatal("held generation reported active")
	}
	beforeCalls := ext.Resources().Calls
	if _, err := ext.CallTool(t.Context(), "fixture_note", `{"note":"held-note"}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("held capability tool: %v", err)
	}
	if _, err := ext.CallTool(t.Context(), "fixture_query", `{}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("held service tool: %v", err)
	}
	if ext.Resources().Calls != beforeCalls || ext.Resources().Busy {
		t.Fatal("held CallTool entered VM")
	}
	if len(handler.noteList()) != 0 || handler.scopeCount() != 0 {
		t.Fatal("held generation reached capability handler")
	}
	if err := run.Release(); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "fixture-held-consumer", pluginlife.Active)
	if !ext.Valid() {
		t.Fatal("released generation still invalid")
	}
	output, err := ext.CallTool(t.Context(), "fixture_note", `{"note":"released-note"}`)
	if err != nil {
		t.Fatalf("released capability tool: %v", err)
	}
	if record := parseCapabilityOutput(t, output); record["count"] != float64(1) {
		t.Fatalf("released capability result: %#v", record)
	}
	if value, err := ext.CallTool(t.Context(), "fixture_query", `{}`); err != nil || value != `{"balance":777}` {
		t.Fatalf("released service tool: %q %v", value, err)
	}
	if ext.Resources().Calls <= beforeCalls {
		t.Fatal("released CallTool did not enter VM")
	}
}

type extensionReentryPrivateKey struct{}

func TestExtensionActivationRejectsDefinitionIDAlias(t *testing.T) {
	h := newExtensionHarness(t, newTestNotesCapability())
	if err := h.manager.Register(t.Context(), extensionProviderConfig(t, h, "provider", nil), true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "provider", pluginlife.Active)
	var box extensionBox
	def := extensionConsumerConfig(t, h, "original", &box, []string{"fixture.notes"})
	def.ID = "other"
	if err := h.manager.Register(t.Context(), def, true); err == nil {
		if ext := box.get(); ext != nil {
			t.Fatalf("aliased definition %q activated with identity %q", def.ID, ext.Identity().PluginID)
		}
		t.Fatal("aliased definition ID was accepted")
	}
	if status, _ := h.manager.Status("other"); status.State == pluginlife.Active {
		t.Fatalf("aliased definition became active: %+v", status)
	}
}

func TestExtensionAuthorizeCallCancellationAtBridgeAndComplete(t *testing.T) {
	for _, test := range []struct {
		name  string
		point int
		notes int
	}{
		{name: "bridge side effect", point: 3, notes: 0},
		{name: "completion", point: 4, notes: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := newTestNotesCapability()
			h := newExtensionHarness(t, handler)
			if err := h.manager.Register(t.Context(), extensionProviderConfig(t, h, "provider", nil), true); err != nil {
				t.Fatal(err)
			}
			waitExtensionState(t, h.manager, "provider", pluginlife.Active)
			var box extensionBox
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			guards := 0
			def, err := NewExtensionDefinition(ExtensionConfig{
				Identity: ExtensionIdentity{
					Instance: extensionInstance, PluginID: "consumer",
					ArtifactID: "extension-consumer", ArtifactDigest: extensionConsumerDigest,
				},
				Spec:                extensionConsumerSpec(),
				Script:              extensionConsumerScript(t),
				Hub:                 h.hub,
				Gate:                h.gate,
				GrantedCapabilities: []string{"fixture.notes"},
				OnStart:             box.onStart,
				AuthorizeCall: func(_ context.Context, _ string) error {
					guards++
					if guards == test.point {
						cancel()
					}
					return nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := h.manager.Register(t.Context(), def, true); err != nil {
				t.Fatal(err)
			}
			waitExtensionState(t, h.manager, "consumer", pluginlife.Active)
			output, err := box.get().CallTool(ctx, "fixture_note", `{"note":"cancelled"}`)
			if !errors.Is(err, context.Canceled) || output != "" {
				t.Fatalf("cancel at guard %d = %q %v", test.point, output, err)
			}
			if notes := handler.noteList(); len(notes) != test.notes {
				t.Fatalf("cancel at guard %d notes = %v, want %d", test.point, notes, test.notes)
			}
		})
	}
}

func TestExtensionCommitGrantFailureDoesNotPublishHost(t *testing.T) {
	handler := newTestNotesCapability()
	h := newExtensionHarness(t, handler)
	if err := h.manager.Register(t.Context(), extensionProviderConfig(t, h, "provider", nil), true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "provider", pluginlife.Active)
	var hostCalls atomic.Int32
	var box extensionBox
	def, err := NewExtensionDefinition(ExtensionConfig{
		Identity: ExtensionIdentity{
			Instance: extensionInstance, PluginID: "fixture-ts-consumer",
			ArtifactID: "extension-consumer", ArtifactDigest: extensionConsumerDigest,
		},
		Spec:                extensionConsumerSpec(),
		Script:              extensionConsumerScript(t),
		Hub:                 h.hub,
		Gate:                h.gate,
		GrantedCapabilities: []string{"fixture.notes"},
		OnStart:             box.onStart,
		PrepareHost: func(context.Context, *pluginlife.Run, *Extension) (func(context.Context, *pluginlife.Run) error, error) {
			return func(context.Context, *pluginlife.Run) error {
				hostCalls.Add(1)
				return nil
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.manager.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	status := waitExtensionState(t, h.manager, "fixture-ts-consumer", pluginlife.Active)
	oldExt := box.get()
	if hostCalls.Load() != 1 {
		t.Fatalf("initial host publications = %d", hostCalls.Load())
	}

	candidate, err := h.manager.Prepare(t.Context(), "fixture-ts-consumer", status.Generation)
	if err != nil {
		t.Fatal(err)
	}
	candidateExt := box.get()
	if candidateExt == nil || candidateExt == oldExt {
		t.Fatal("candidate missing")
	}
	candidateExt.access.Revoke()
	if err := candidate.Commit(t.Context()); err == nil {
		t.Fatal("revoked candidate grant committed")
	}
	if hostCalls.Load() != 1 {
		t.Fatalf("host publication ran for revoked grant: %d", hostCalls.Load())
	}
	if !oldExt.Valid() {
		t.Fatal("failed grant publication invalidated old generation")
	}
	if _, err := oldExt.CallTool(t.Context(), "fixture_note", `{"note":"old-after-grant-failure"}`); err != nil {
		t.Fatalf("old generation after grant failure: %v", err)
	}
	if current, _ := h.manager.Status("fixture-ts-consumer"); current.State != pluginlife.Active || current.Generation != status.Generation {
		t.Fatalf("status after grant failure: %+v", current)
	}
}

func TestExtensionCommitRevocationDuringHostPublication(t *testing.T) {
	handler := newTestNotesCapability()
	h := newExtensionHarness(t, handler)
	if err := h.manager.Register(t.Context(), extensionProviderConfig(t, h, "provider", nil), true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "provider", pluginlife.Active)
	var hostCalls atomic.Int32
	var box extensionBox
	var revokedDuringHost *Extension
	def, err := NewExtensionDefinition(ExtensionConfig{
		Identity: ExtensionIdentity{
			Instance: extensionInstance, PluginID: "fixture-ts-consumer",
			ArtifactID: "extension-consumer", ArtifactDigest: extensionConsumerDigest,
		},
		Spec:                extensionConsumerSpec(),
		Script:              extensionConsumerScript(t),
		Hub:                 h.hub,
		Gate:                h.gate,
		GrantedCapabilities: []string{"fixture.notes"},
		OnStart:             box.onStart,
		PrepareHost: func(context.Context, *pluginlife.Run, *Extension) (func(context.Context, *pluginlife.Run) error, error) {
			return func(context.Context, *pluginlife.Run) error {
				if hostCalls.Add(1) == 2 {
					revokedDuringHost = box.get()
					if revokedDuringHost != nil {
						revokedDuringHost.access.Revoke()
					}
				}
				return nil
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.manager.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	status := waitExtensionState(t, h.manager, "fixture-ts-consumer", pluginlife.Active)
	oldExt := box.get()
	candidate, err := h.manager.Prepare(t.Context(), "fixture-ts-consumer", status.Generation)
	if err != nil {
		t.Fatal(err)
	}
	if err := candidate.Commit(t.Context()); err != nil {
		t.Fatalf("revocation during short host publication broke commit: %v", err)
	}
	if hostCalls.Load() != 2 || revokedDuringHost == nil || revokedDuringHost == oldExt {
		t.Fatalf("host publication = %d candidate = %p", hostCalls.Load(), revokedDuringHost)
	}
	if !revokedDuringHost.access.revokedState() || revokedDuringHost.Valid() {
		t.Fatal("revocation raced during host publication was lost")
	}
	if oldExt.Valid() {
		t.Fatal("old generation survived committed replacement")
	}
	replacement := waitExtensionState(t, h.manager, "fixture-ts-consumer", pluginlife.Active)
	if replacement.Generation <= status.Generation {
		t.Fatalf("replacement generation: %+v", replacement)
	}
}

func TestExtensionHostCommitPanicReleasesReservation(t *testing.T) {
	handler := newTestNotesCapability()
	h := newExtensionHarness(t, handler)
	if err := h.manager.Register(t.Context(), extensionProviderConfig(t, h, "provider", nil), true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "provider", pluginlife.Active)
	var failCommit atomic.Bool
	var box extensionBox
	def, err := NewExtensionDefinition(ExtensionConfig{
		Identity: ExtensionIdentity{
			Instance: extensionInstance, PluginID: "fixture-ts-consumer",
			ArtifactID: "extension-consumer", ArtifactDigest: extensionConsumerDigest,
		},
		Spec:                extensionConsumerSpec(),
		Script:              extensionConsumerScript(t),
		Hub:                 h.hub,
		Gate:                h.gate,
		GrantedCapabilities: []string{"fixture.notes"},
		OnStart:             box.onStart,
		PrepareHost: func(context.Context, *pluginlife.Run, *Extension) (func(context.Context, *pluginlife.Run) error, error) {
			return func(context.Context, *pluginlife.Run) error {
				if failCommit.Load() {
					panic("test host publication panic")
				}
				return nil
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.manager.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	status := waitExtensionState(t, h.manager, "fixture-ts-consumer", pluginlife.Active)
	oldExt := box.get()
	if _, err := oldExt.CallTool(t.Context(), "fixture_note", `{"note":"old-before-panic"}`); err != nil {
		t.Fatal(err)
	}

	failCommit.Store(true)
	candidate, err := h.manager.Prepare(t.Context(), "fixture-ts-consumer", status.Generation)
	if err != nil {
		t.Fatal(err)
	}
	candidateExt := box.get()
	if candidateExt == nil || candidateExt == oldExt {
		t.Fatal("candidate extension missing")
	}
	if err := candidate.Commit(t.Context()); err == nil {
		t.Fatal("panicking host publication committed")
	}
	if !oldExt.Valid() {
		t.Fatal("failed candidate invalidated old generation")
	}
	if candidateExt.Valid() || !candidateExt.access.revokedState() {
		t.Fatal("failed candidate retained staged grant")
	}
	if _, err := oldExt.CallTool(t.Context(), "fixture_note", `{"note":"old-after-panic"}`); err != nil {
		t.Fatalf("old generation after failed candidate: %v", err)
	}
	if _, err := candidateExt.CallTool(t.Context(), "fixture_note", `{"note":"failed-candidate"}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("failed candidate CallTool: %v", err)
	}
	if len(handler.noteList()) != 2 || handler.scopeCount() != 2 {
		t.Fatalf("failed candidate reached capability handler: notes=%v scopes=%d", handler.noteList(), handler.scopeCount())
	}
	if current, _ := h.manager.Status("fixture-ts-consumer"); current.State != pluginlife.Active || current.Generation != status.Generation {
		t.Fatalf("status after failed candidate: %+v", current)
	}

	failCommit.Store(false)
	next, err := h.manager.Prepare(t.Context(), "fixture-ts-consumer", status.Generation)
	if err != nil {
		t.Fatalf("prepare after failed commit: %v", err)
	}
	if err := next.Commit(t.Context()); err != nil {
		t.Fatalf("commit after failed commit: %v", err)
	}
	if oldExt.Valid() {
		t.Fatal("successful replacement left old generation valid")
	}
	if _, err := box.get().CallTool(t.Context(), "fixture_note", `{"note":"after-recovery"}`); err != nil {
		t.Fatalf("replacement after failed candidate: %v", err)
	}
}

func TestExtensionReentryRejectedAcrossDetachedBoundaries(t *testing.T) {
	for _, test := range []struct {
		name         string
		worker       bool
		explicitNext bool
	}{
		{name: "same goroutine"},
		{name: "worker goroutine", worker: true},
		{name: "explicit background next worker", worker: true, explicitNext: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newExtensionHarness(t, nil)
			if err := h.manager.Register(t.Context(), extensionProviderConfig(t, h, "provider", nil), true); err != nil {
				t.Fatal(err)
			}
			waitExtensionState(t, h.manager, "provider", pluginlife.Active)
			if test.explicitNext {
				if _, err := h.hub.Subscribe("middle", "fixture/waterfall", func(_ context.Context, call *events.Call) (any, error) {
					return call.Next(context.Background())
				}, false); err != nil {
					t.Fatal(err)
				}
			}
			var elapsed time.Duration
			var nested error
			var privateSeen atomic.Bool
			tail := pluginlife.Definition{
				ID: "go-tail", Version: "1", Source: pluginlife.Native,
				RequiresServices: []string{"balance"},
				Activate: func(_ context.Context, run *pluginlife.Run) error {
					_, err := h.hub.SubscribeRun(run, "fixture/waterfall", func(ctx context.Context, call *events.Call) (any, error) {
						if ctx.Value(extensionReentryPrivateKey{}) != nil {
							privateSeen.Store(true)
						}
						start := time.Now()
						if test.worker {
							done := make(chan error, 1)
							go func() {
								_, err := run.ServiceByName("balance").CallOperation(ctx, "query", nil)
								done <- err
							}()
							nested = <-done
						} else {
							_, nested = run.ServiceByName("balance").CallOperation(ctx, "query", nil)
						}
						elapsed = time.Since(start)
						return call.Args[0], nested
					}, false)
					return err
				},
			}
			if err := h.manager.Register(t.Context(), tail, true); err != nil {
				t.Fatal(err)
			}
			waitExtensionState(t, h.manager, "go-tail", pluginlife.Active)
			origin := context.WithValue(t.Context(), extensionReentryPrivateKey{}, "private")
			_, _ = h.hub.Waterfall(origin, "fixture/waterfall", map[string]any{"text": "x", "trace": []string{}})
			if nested == nil || elapsed >= time.Second {
				t.Fatalf("reentrant provider call nested=%v elapsed=%v", nested, elapsed)
			}
			if privateSeen.Load() {
				t.Fatal("private caller value crossed the event boundary")
			}
		})
	}
}

func TestExtensionConcurrentQueueAndRevokedGrantWake(t *testing.T) {
	t.Run("concurrent call queues normally", func(t *testing.T) {
		handler := newBlockingNotesCapability()
		handler.release = make(chan struct{})
		h := newExtensionHarness(t, handler)
		if err := h.manager.Register(t.Context(), extensionProviderConfig(t, h, "provider", nil), true); err != nil {
			t.Fatal(err)
		}
		waitExtensionState(t, h.manager, "provider", pluginlife.Active)
		var box extensionBox
		if err := h.manager.Register(t.Context(), extensionConsumerConfig(t, h, "consumer", &box, []string{"fixture.notes"}), true); err != nil {
			t.Fatal(err)
		}
		waitExtensionState(t, h.manager, "consumer", pluginlife.Active)
		ext := box.get()
		type callResult struct {
			output string
			err    error
		}
		first := make(chan callResult, 1)
		go func() {
			output, err := ext.CallTool(context.Background(), "fixture_note", `{"note":"block:queue"}`)
			first <- callResult{output, err}
		}()
		select {
		case <-handler.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("first call did not enter handler")
		}
		second := make(chan callResult, 1)
		go func() {
			output, err := ext.CallTool(t.Context(), "fixture_note", `{"note":"queued"}`)
			second <- callResult{output, err}
		}()
		select {
		case result := <-second:
			t.Fatalf("queued concurrent call returned early: %q %v", result.output, result.err)
		case <-time.After(100 * time.Millisecond):
		}
		close(handler.release)
		for name, results := range map[string]chan callResult{"first": first, "second": second} {
			select {
			case result := <-results:
				if result.err != nil {
					t.Fatalf("%s queued call: %v", name, result.err)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("%s queued call deadlocked", name)
			}
		}
		if notes := handler.noteList(); !slices.Equal(notes, []string{"block:queue", "queued"}) {
			t.Fatalf("concurrent queue notes: %v", notes)
		}
	})

	t.Run("revoked grant wakes queued call", func(t *testing.T) {
		handler := newTestNotesCapability()
		h := newExtensionHarness(t, handler)
		if err := h.manager.Register(t.Context(), extensionProviderConfig(t, h, "provider", nil), true); err != nil {
			t.Fatal(err)
		}
		waitExtensionState(t, h.manager, "provider", pluginlife.Active)
		var box extensionBox
		if err := h.manager.Register(t.Context(), extensionConsumerConfig(t, h, "consumer", &box, []string{"fixture.notes"}), true); err != nil {
			t.Fatal(err)
		}
		waitExtensionState(t, h.manager, "consumer", pluginlife.Active)
		ext := box.get()
		entered := make(chan struct{})
		release := make(chan struct{})
		if _, err := h.hub.Subscribe("go-tail", "fixture/waterfall", func(ctx context.Context, call *events.Call) (any, error) {
			close(entered)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
				return call.Args[0], nil
			}
		}, false); err != nil {
			t.Fatal(err)
		}
		waterDone := make(chan error, 1)
		go func() {
			_, err := h.hub.Waterfall(context.Background(), "fixture/waterfall", map[string]any{"text": "x", "trace": []string{}})
			waterDone <- err
		}()
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("blocked Go tail was not entered")
		}
		done := make(chan error, 1)
		go func() {
			_, err := ext.CallTool(t.Context(), "fixture_note", `{"note":"queued"}`)
			done <- err
		}()
		select {
		case err := <-done:
			t.Fatalf("queued call returned before revocation: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
		if !h.gate.Revoke(ext.access.Identity()) {
			t.Fatal("consumer grant was not active")
		}
		select {
		case err := <-done:
			if !errors.Is(err, ErrDenied) {
				t.Fatalf("queued call after revocation: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("revoked grant left queued call blocked")
		}
		close(release)
		select {
		case <-waterDone:
		case <-time.After(3 * time.Second):
			t.Fatal("waterfall did not finish after release")
		}
		if len(handler.noteList()) != 0 {
			t.Fatalf("revoked queued call reached handler: %v", handler.noteList())
		}
	})
}

func TestExtensionLifecycleAndDeclarationFailures(t *testing.T) {
	providerBytes, err := os.ReadFile(filepath.Join("..", "..", "libs", "frostagent-core", "fixtures", "extension-provider.bundle"))
	if err != nil {
		t.Fatal(err)
	}
	consumerBytes, err := os.ReadFile(filepath.Join("..", "..", "libs", "frostagent-core", "fixtures", "extension-consumer.bundle"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LoadControlledExtension("extension-consumer", []byte("arbitrary script")); !errors.Is(err, ErrDenied) {
		t.Fatalf("arbitrary script accepted: %v", err)
	}
	if _, err := LoadControlledExtension("unknown-fixture", consumerBytes); !errors.Is(err, ErrDenied) {
		t.Fatalf("unknown fixture id accepted: %v", err)
	}
	if _, err := LoadControlledExtension("extension-consumer", providerBytes); !errors.Is(err, ErrDenied) {
		t.Fatalf("fixture bytes accepted under another id: %v", err)
	}
	if _, err := LoadControlledExtension("extension-consumer", append(slices.Clone(consumerBytes), ' ')); !errors.Is(err, ErrDenied) {
		t.Fatalf("modified fixture bytes accepted: %v", err)
	}
	if script, err := LoadControlledExtension("extension-consumer", consumerBytes); err != nil || script.Fixture() != "extension-consumer" ||
		script.Digest() != extensionConsumerDigest {
		t.Fatalf("pinned fixture rejected: %+v %v", script, err)
	}
	h := newExtensionHarness(t, newTestNotesCapability())
	badConfig := ExtensionConfig{
		Identity: ExtensionIdentity{
			Instance: extensionInstance, PluginID: "bad-digest",
			ArtifactID: "extension-consumer", ArtifactDigest: extensionProviderDigest,
		},
		Spec:   extensionConsumerSpec(),
		Script: extensionConsumerScript(t),
		Hub:    h.hub, Gate: h.gate,
	}
	if _, err := NewExtensionDefinition(badConfig); !errors.Is(err, ErrDenied) {
		t.Fatalf("mismatched artifact digest accepted: %v", err)
	}
	badGrant := badConfig
	badGrant.Identity = ExtensionIdentity{
		Instance: extensionInstance, PluginID: "bad-grant",
		ArtifactID: "extension-consumer", ArtifactDigest: extensionConsumerDigest,
	}
	badGrant.GrantedCapabilities = []string{"fixture.unknown"}
	if _, err := NewExtensionDefinition(badGrant); !errors.Is(err, ErrDenied) {
		t.Fatalf("undeclared capability grant accepted: %v", err)
	}
	badSpecConfig := ExtensionConfig{
		Identity: ExtensionIdentity{
			Instance: extensionInstance, PluginID: "bad-spec",
			ArtifactID: "extension-consumer", ArtifactDigest: extensionConsumerDigest,
		},
		Spec: ExtensionSpec{
			RequiresServices: []string{"balance"},
			Capabilities:     []string{"fixture.notes"},
		},
		Script: extensionConsumerScript(t), Hub: h.hub, Gate: h.gate,
	}
	// A healthy provider activates first; the declaration mismatch candidate
	// becomes runnable, fails validation, and must not disturb it.
	var goodBox extensionBox
	good := extensionProviderConfig(t, h, "fixture-good", &goodBox)
	if err := h.manager.Register(t.Context(), good, true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "fixture-good", pluginlife.Active)
	if goodBox.get() == nil {
		t.Fatal("healthy plugin missing")
	}
	badSpec, err := NewExtensionDefinition(badSpecConfig)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.manager.Register(t.Context(), badSpec, true); !errors.Is(err, ErrDenied) {
		t.Fatalf("declaration mismatch accepted: %v", err)
	}
	if _, ok := h.manager.Status("bad-spec"); !ok {
		t.Fatal("bad-spec slot missing")
	}
	if status, _ := h.manager.Status("fixture-good"); status.State != pluginlife.Active {
		t.Fatalf("healthy plugin affected by failed declaration: %+v", status)
	}

	// Manual close retires VM resources and API calls fail closed.
	if err := goodBox.get().Close(); err != nil {
		t.Fatal(err)
	}
	if resources := goodBox.get().Resources(); resources == nil {
		t.Fatal("missing resources")
	}
	if err := h.manager.Disable("fixture-good"); err != nil {
		t.Fatal(err)
	}
	if _, err := json.Marshal(goodBox.get().Tools()); err != nil {
		t.Fatal("tools metadata became unreadable")
	}
}
