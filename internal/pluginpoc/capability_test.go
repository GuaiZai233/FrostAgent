//go:build plugins

package pluginpoc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

type capabilityTestKey struct{}

type testNotesCapability struct {
	mu          sync.Mutex
	notes       []string
	scopes      []CapabilityScope
	inputs      []string
	foreignSeen bool
	blockPrefix string
	entered     chan struct{}
	release     chan struct{}
	maxNotes    int
}

func newTestNotesCapability() *testNotesCapability {
	return &testNotesCapability{maxNotes: 8}
}

func newBlockingNotesCapability() *testNotesCapability {
	handler := newTestNotesCapability()
	handler.blockPrefix = "block:"
	handler.entered = make(chan struct{}, 4)
	return handler
}

func (c *testNotesCapability) Call(ctx context.Context, request CapabilityRequest) (string, error) {
	scope, ok := CapabilityScopeFromContext(ctx)
	if !ok {
		return "", ErrDenied
	}
	c.mu.Lock()
	if ctx.Value(capabilityTestKey{}) != nil {
		c.foreignSeen = true
	}
	c.scopes = append(c.scopes, scope)
	c.inputs = append(c.inputs, request.Input)
	blockPrefix := c.blockPrefix
	entered := c.entered
	release := c.release
	c.mu.Unlock()
	if request.Capability != "fixture.notes" || request.Operation != "append" {
		return "", ErrDenied
	}
	var input struct {
		Note string `json:"note"`
	}
	decoder := json.NewDecoder(strings.NewReader(request.Input))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || input.Note == "" || len(input.Note) > 64 {
		return "", ErrInvalid
	}
	if blockPrefix != "" && strings.HasPrefix(input.Note, blockPrefix) {
		select {
		case entered <- struct{}{}:
		default:
		}
		if release == nil {
			<-ctx.Done()
			return "", ctx.Err()
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-release:
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.notes) >= c.maxNotes {
		return "", ErrQuota
	}
	c.notes = append(c.notes, input.Note)
	output, err := json.Marshal(map[string]any{
		"count":   len(c.notes),
		"request": scope.RequestID,
	})
	if err != nil {
		return "", ErrRuntime
	}
	return string(output), nil
}

func (c *testNotesCapability) lastScope() CapabilityScope {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.scopes) == 0 {
		return CapabilityScope{}
	}
	return c.scopes[len(c.scopes)-1]
}

func (c *testNotesCapability) scopeCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.scopes)
}

func (c *testNotesCapability) lastInput() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.inputs) == 0 {
		return ""
	}
	return c.inputs[len(c.inputs)-1]
}

func (c *testNotesCapability) noteList() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.notes))
	copy(out, c.notes)
	return out
}

func (c *testNotesCapability) sawForeignValue() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.foreignSeen
}

type capabilityAccessBox struct {
	mu     sync.Mutex
	access *CapabilityAccess
}

func (b *capabilityAccessBox) set(access *CapabilityAccess) {
	b.mu.Lock()
	b.access = access
	b.mu.Unlock()
}

func (b *capabilityAccessBox) get() *CapabilityAccess {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.access
}

func goCapabilityDefinition(id, artifactID, digest string, gate *CapabilityGate, granted []string, box *capabilityAccessBox) pluginlife.Definition {
	return pluginlife.Definition{
		ID: id, Version: "1", Source: pluginlife.Native,
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			identity := CapabilityIdentity{
				Instance: extensionInstance, PluginID: id,
				ArtifactID: artifactID, ArtifactDigest: digest, Generation: run.Generation,
			}
			access, err := gate.Stage(identity, granted)
			if err != nil {
				return err
			}
			access.setLive(func() bool {
				return run.Active() && run.Context().Err() == nil && identity.Generation == run.Generation
			})
			if err := run.Own(func() error {
				access.Revoke()
				return nil
			}); err != nil {
				access.Revoke()
				return err
			}
			box.set(access)
			return run.Stage(func(context.Context, *pluginlife.Run) error {
				if err := gate.prepareCommit(access); err != nil {
					return err
				}
				if err := gate.finishCommit(access); err != nil {
					gate.abortCommit(access)
					return err
				}
				return nil
			}, nil)
		},
	}
}

func parseCapabilityOutput(t *testing.T, raw any) map[string]any {
	t.Helper()
	switch value := raw.(type) {
	case map[string]any:
		return value
	case string:
		var out map[string]any
		if err := json.Unmarshal([]byte(value), &out); err != nil {
			t.Fatalf("capability output %q: %v", value, err)
		}
		return out
	default:
		t.Fatalf("unexpected capability output %#v", raw)
		return nil
	}
}

func TestCapabilityGoAndTypeScriptShareContract(t *testing.T) {
	handler := newTestNotesCapability()
	h := newExtensionHarness(t, handler)
	var goBox capabilityAccessBox
	goPlugin := goCapabilityDefinition("go-note", "go-native-artifact", "go-native-digest", h.gate, []string{"fixture.notes"}, &goBox)
	if err := h.manager.Register(t.Context(), goPlugin, true); err != nil {
		t.Fatal(err)
	}
	goStatus := waitExtensionState(t, h.manager, "go-note", pluginlife.Active)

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
	consumerStatus := waitExtensionState(t, h.manager, "fixture-ts-consumer", pluginlife.Active)
	ext := consumerBox.get()

	// Go plugins use CapabilityAccess.Call directly, with host request ids.
	goAccess := goBox.get()
	if goAccess == nil {
		t.Fatal("Go capability access missing")
	}
	callCtx := WithCapabilityRequestID(context.WithValue(t.Context(), capabilityTestKey{}, "caller-value"), "go-request-1")
	goResult, err := goAccess.Call(callCtx, "fixture.notes", "append", map[string]any{"note": "from-go"})
	if err != nil {
		t.Fatal(err)
	}
	record := parseCapabilityOutput(t, goResult)
	if record["count"] != float64(1) || record["request"] != "go-request-1" {
		t.Fatalf("Go capability result: %#v", record)
	}
	wantGoScope := CapabilityScope{
		Identity: CapabilityIdentity{
			Instance: extensionInstance, PluginID: "go-note",
			ArtifactID: "go-native-artifact", ArtifactDigest: "go-native-digest",
			Generation: goStatus.Generation,
		},
		RequestID: "go-request-1",
	}
	if scope := handler.lastScope(); scope != wantGoScope {
		t.Fatalf("Go capability scope = %+v, want %+v", scope, wantGoScope)
	}
	if handler.lastInput() != `{"note":"from-go"}` {
		t.Fatalf("Go capability input = %q", handler.lastInput())
	}
	goAutoResult, err := goAccess.Call(t.Context(), "fixture.notes", "append", map[string]any{"note": "from-go-auto"})
	if err != nil {
		t.Fatal(err)
	}
	autoRecord := parseCapabilityOutput(t, goAutoResult)
	autoRequest, _ := autoRecord["request"].(string)
	if autoRecord["count"] != float64(2) || !strings.HasPrefix(autoRequest, fmt.Sprintf("%s/go-note/%d/", extensionInstance, goStatus.Generation)) {
		t.Fatalf("auto request id: %#v", autoRecord)
	}

	// TypeScript reaches the identical handler through the adapter bridge.
	// Guest-supplied request/identity fields must not cross the boundary.
	tsCtx := context.WithValue(t.Context(), capabilityTestKey{}, "ts-caller-value")
	tsRaw, err := ext.CallTool(tsCtx, "fixture_note", `{"note":"from-ts","requestId":"spoofed","identity":"spoof"}`)
	if err != nil {
		t.Fatal(err)
	}
	tsRecord := parseCapabilityOutput(t, tsRaw)
	wantTSRequest := fmt.Sprintf("ext:fixture-ts-consumer:%d:1", consumerStatus.Generation)
	if tsRecord["count"] != float64(3) || tsRecord["request"] != wantTSRequest {
		t.Fatalf("TS capability result: %#v, want request %q", tsRecord, wantTSRequest)
	}
	wantTSScope := CapabilityScope{
		Identity: CapabilityIdentity{
			Instance: extensionInstance, PluginID: "fixture-ts-consumer",
			ArtifactID: "extension-consumer", ArtifactDigest: extensionConsumerDigest,
			Generation: consumerStatus.Generation,
		},
		RequestID: wantTSRequest,
	}
	if scope := handler.lastScope(); scope != wantTSScope {
		t.Fatalf("TS capability scope = %+v, want %+v", scope, wantTSScope)
	}
	if handler.lastInput() != `{"note":"from-ts"}` {
		t.Fatalf("TS capability input = %q", handler.lastInput())
	}
	if handler.sawForeignValue() {
		t.Fatal("host context values leaked into capability handler")
	}
	if got := handler.noteList(); len(got) != 3 || got[0] != "from-go" || got[1] != "from-go-auto" || got[2] != "from-ts" {
		t.Fatalf("notes recorded: %v", got)
	}

	// Declared but ungranted capability is rejected before the handler runs.
	var deniedBox extensionBox
	denied := extensionConsumerConfig(t, h, "fixture-ts-denied", &deniedBox, nil)
	if err := h.manager.Register(t.Context(), denied, true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, h.manager, "fixture-ts-denied", pluginlife.Active)
	beforeScopes := handler.scopeCount()
	if _, err := deniedBox.get().CallTool(t.Context(), "fixture_note", `{"note":"denied"}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("ungranted TS capability: %v", err)
	}
	if handler.scopeCount() != beforeScopes || len(handler.noteList()) != 3 {
		t.Fatal("denied capability reached handler")
	}

	// The TS prefix grammar and request binding are rejected if malformed.
	if _, err := goAccess.CallRaw(WithCapabilityRequestID(t.Context(), "bad id"), "fixture.notes", "append", `{"note":"x"}`); !errors.Is(err, ErrInvalid) {
		t.Fatalf("malformed host request id: %v", err)
	}
	if _, err := goAccess.CallRaw(t.Context(), "fixture.notes", "append", `{"note":`); !errors.Is(err, ErrInvalid) {
		t.Fatalf("malformed capability input: %v", err)
	}
	if _, err := goAccess.CallRaw(t.Context(), "fixture.notes", "append", strings.Repeat(" ", maxText+1)); !errors.Is(err, ErrQuota) {
		t.Fatalf("oversized capability input: %v", err)
	}
	if handler.scopeCount() != beforeScopes {
		t.Fatal("invalid request reached capability handler")
	}
}

func TestCapabilityGateAuthorizationAndErrors(t *testing.T) {
	var gate *CapabilityGate
	if _, err := gate.Issue(CapabilityIdentity{}, nil); !errors.Is(err, ErrDenied) {
		t.Fatalf("nil gate issue: %v", err)
	}
	if gate.Revoke(CapabilityIdentity{}) {
		t.Fatal("nil gate revoke")
	}
	if _, err := NewCapabilityGate(nil).Issue(CapabilityIdentity{
		Instance: "i", PluginID: "p", ArtifactID: "a", ArtifactDigest: "d", Generation: 1,
	}, []string{"fixture.notes"}); !errors.Is(err, ErrDenied) {
		t.Fatalf("gate without handler: %v", err)
	}
	var nilAccess *CapabilityAccess
	if _, err := nilAccess.CallRaw(t.Context(), "fixture.notes", "append", `{}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("nil access call: %v", err)
	}
	nilAccess.Revoke()

	var handlerCalls atomic.Int32
	handler := CapabilityHandlerFunc(func(ctx context.Context, request CapabilityRequest) (string, error) {
		if _, ok := CapabilityScopeFromContext(ctx); !ok {
			return "", ErrDenied
		}
		handlerCalls.Add(1)
		switch request.Operation {
		case "panic":
			panic("handler panic")
		case "badjson":
			return "{", nil
		case "big":
			return `"` + strings.Repeat("a", maxText) + `"`, nil
		case "bomberr":
			return "", errors.New("private detail")
		case "deny":
			return "", ErrDenied
		case "invalid":
			return "", ErrInvalid
		case "quota":
			return "", ErrQuota
		case "gate":
			return `{"ok":true}`, nil
		default:
			return `null`, nil
		}
	})
	gate = NewCapabilityGate(handler)
	identity := CapabilityIdentity{
		Instance: "instance", PluginID: "plugin",
		ArtifactID: "artifact", ArtifactDigest: "digest", Generation: 1,
	}
	if _, err := gate.Issue(CapabilityIdentity{Instance: "instance", PluginID: "plugin"}, nil); !errors.Is(err, ErrDenied) {
		t.Fatalf("incomplete identity: %v", err)
	}
	if _, err := gate.Issue(identity, []string{"fixture.notes", "fixture.notes"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("duplicate grant: %v", err)
	}
	if _, err := gate.Issue(identity, []string{"Bad Cap"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid grant name: %v", err)
	}
	access, err := gate.Issue(identity, []string{"fixture.notes"})
	if err != nil {
		t.Fatal(err)
	}
	if access.Identity() != identity {
		t.Fatalf("identity = %+v", access.Identity())
	}
	if _, err := gate.Issue(identity, []string{"fixture.notes"}); !errors.Is(err, ErrDenied) {
		t.Fatalf("duplicate live issue: %v", err)
	}

	if _, err := access.CallRaw(t.Context(), "fixture.other", "gate", `{}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("ungranted capability: %v", err)
	}
	if _, err := access.CallRaw(t.Context(), "fixture.notes", "Bad", `{}`); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid operation name: %v", err)
	}
	if _, err := access.CallRaw(t.Context(), "fixture.notes", "gate", `not-json`); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid input: %v", err)
	}
	if _, err := access.CallRaw(t.Context(), "fixture.notes", "gate", strings.Repeat("a", maxText+1)); !errors.Is(err, ErrQuota) {
		t.Fatalf("oversized input: %v", err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := access.CallRaw(canceled, "fixture.notes", "gate", `{}`); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled call: %v", err)
	}
	if handlerCalls.Load() != 0 {
		t.Fatalf("rejected calls reached handler: %d", handlerCalls.Load())
	}

	for _, test := range []struct {
		operation string
		want      error
	}{
		{"gate", nil},
		{"panic", ErrRuntime},
		{"badjson", ErrRuntime},
		{"big", ErrQuota},
		{"bomberr", ErrRuntime},
		{"deny", ErrDenied},
		{"invalid", ErrInvalid},
		{"quota", ErrQuota},
	} {
		output, err := access.CallRaw(WithCapabilityRequestID(t.Context(), "request-"+test.operation), "fixture.notes", test.operation, `{}`)
		if !errors.Is(err, test.want) {
			t.Fatalf("%s error = %v, want %v", test.operation, err, test.want)
		}
		if test.want == nil && output != `{"ok":true}` {
			t.Fatalf("%s output = %q", test.operation, output)
		}
		if _, err := access.Call(WithCapabilityRequestID(t.Context(), "request-"+test.operation), "fixture.notes", test.operation, map[string]any{}); !errors.Is(err, test.want) {
			t.Fatalf("Call %s error = %v, want %v", test.operation, err, test.want)
		}
	}

	// A newer generation replaces and revokes the previous handle; a stale
	// identity cannot revoke the newer grant.
	nextIdentity := identity
	nextIdentity.Generation = 2
	next, err := gate.Issue(nextIdentity, []string{"fixture.notes"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := access.CallRaw(t.Context(), "fixture.notes", "gate", `{}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("replaced handle: %v", err)
	}
	if gate.Revoke(identity) {
		t.Fatal("stale generation revoked newer grant")
	}
	if _, err := next.CallRaw(t.Context(), "fixture.notes", "gate", `{}`); err != nil {
		t.Fatalf("newer handle: %v", err)
	}
	if !gate.Revoke(nextIdentity) {
		t.Fatal("current Revoke returned false")
	}
	if gate.Revoke(nextIdentity) {
		t.Fatal("double Revoke returned true")
	}
	if _, err := next.CallRaw(t.Context(), "fixture.notes", "gate", `{}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("revoked current handle: %v", err)
	}
	// Access.Revoke is explicit and idempotent too.
	thirdIdentity := nextIdentity
	thirdIdentity.Generation = 3
	third, err := gate.Issue(thirdIdentity, []string{"fixture.notes"})
	if err != nil {
		t.Fatal(err)
	}
	third.Revoke()
	third.Revoke()
	if gate.Revoke(thirdIdentity) {
		t.Fatal("access Revoke did not clear gate entry")
	}
}

func TestCapabilityCancelTimeoutRevokeNoDeadlock(t *testing.T) {
	t.Run("typescript cancel", func(t *testing.T) {
		handler := newBlockingNotesCapability()
		h := newExtensionHarness(t, handler)
		var providerBox, consumerBox extensionBox
		if err := h.manager.Register(t.Context(), extensionProviderConfig(t, h, "fixture-ts-provider", &providerBox), true); err != nil {
			t.Fatal(err)
		}
		waitExtensionState(t, h.manager, "fixture-ts-provider", pluginlife.Active)
		if err := h.manager.Register(t.Context(), extensionConsumerConfig(t, h, "fixture-ts-consumer", &consumerBox, []string{"fixture.notes"}), true); err != nil {
			t.Fatal(err)
		}
		consumerStatus := waitExtensionState(t, h.manager, "fixture-ts-consumer", pluginlife.Active)
		ext := consumerBox.get()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		type callResult struct {
			output string
			err    error
		}
		results := make(chan callResult, 1)
		go func() {
			output, err := ext.CallTool(ctx, "fixture_note", `{"note":"block:cancel"}`)
			results <- callResult{output, err}
		}()
		select {
		case <-handler.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("blocking capability was not entered")
		}
		cancel()
		result := waitCapabilityResult(t, results, "canceled TS call")
		if !errors.Is(result.err, context.Canceled) || result.output != "" {
			t.Fatalf("canceled TS call = %q %v", result.output, result.err)
		}
		if len(handler.noteList()) != 0 {
			t.Fatalf("canceled note committed: %v", handler.noteList())
		}
		if status, _ := h.manager.Status("fixture-ts-consumer"); status.State != pluginlife.Active || status.Generation != consumerStatus.Generation {
			t.Fatalf("consumer disturbed by cancellation: %+v", status)
		}
		output, err := ext.CallTool(t.Context(), "fixture_note", `{"note":"after-cancel"}`)
		if err != nil {
			t.Fatalf("consumer after cancel: %v", err)
		}
		record := parseCapabilityOutput(t, output)
		if record["count"] != float64(1) {
			t.Fatalf("after-cancel record: %#v", record)
		}
	})

	t.Run("typescript timeout", func(t *testing.T) {
		handler := newBlockingNotesCapability()
		h := newExtensionHarness(t, handler)
		var providerBox, consumerBox extensionBox
		if err := h.manager.Register(t.Context(), extensionProviderConfig(t, h, "fixture-ts-provider", &providerBox), true); err != nil {
			t.Fatal(err)
		}
		waitExtensionState(t, h.manager, "fixture-ts-provider", pluginlife.Active)
		if err := h.manager.Register(t.Context(), extensionConsumerConfig(t, h, "fixture-ts-consumer", &consumerBox, []string{"fixture.notes"}), true); err != nil {
			t.Fatal(err)
		}
		waitExtensionState(t, h.manager, "fixture-ts-consumer", pluginlife.Active)
		ext := consumerBox.get()
		ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
		defer cancel()
		type callResult struct {
			output string
			err    error
		}
		results := make(chan callResult, 1)
		go func() {
			output, err := ext.CallTool(ctx, "fixture_note", `{"note":"block:timeout"}`)
			results <- callResult{output, err}
		}()
		select {
		case <-handler.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("blocking capability was not entered")
		}
		result := waitCapabilityResult(t, results, "timed out TS call")
		if !errors.Is(result.err, context.DeadlineExceeded) || result.output != "" {
			t.Fatalf("timed out TS call = %q %v", result.output, result.err)
		}
		if len(handler.noteList()) != 0 {
			t.Fatalf("timed out note committed: %v", handler.noteList())
		}
		if _, err := ext.CallTool(t.Context(), "fixture_note", `{"note":"after-timeout"}`); err != nil {
			t.Fatalf("consumer after timeout: %v", err)
		}
	})

	t.Run("typescript revoke in flight", func(t *testing.T) {
		handler := newBlockingNotesCapability()
		h := newExtensionHarness(t, handler)
		var providerBox, consumerBox extensionBox
		if err := h.manager.Register(t.Context(), extensionProviderConfig(t, h, "fixture-ts-provider", &providerBox), true); err != nil {
			t.Fatal(err)
		}
		waitExtensionState(t, h.manager, "fixture-ts-provider", pluginlife.Active)
		if err := h.manager.Register(t.Context(), extensionConsumerConfig(t, h, "fixture-ts-consumer", &consumerBox, []string{"fixture.notes"}), true); err != nil {
			t.Fatal(err)
		}
		consumerStatus := waitExtensionState(t, h.manager, "fixture-ts-consumer", pluginlife.Active)
		ext := consumerBox.get()
		results := make(chan struct {
			output string
			err    error
		}, 1)
		go func() {
			output, err := ext.CallTool(context.Background(), "fixture_note", `{"note":"block:revoke"}`)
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
		identity := CapabilityIdentity{
			Instance: ext.Identity().Instance, PluginID: ext.Identity().PluginID,
			ArtifactID: ext.Identity().ArtifactID, ArtifactDigest: ext.Identity().ArtifactDigest,
			Generation: ext.Identity().Generation,
		}
		if identity.Generation != consumerStatus.Generation {
			t.Fatalf("extension identity generation = %d, want %d", identity.Generation, consumerStatus.Generation)
		}
		revoked := make(chan bool, 1)
		go func() { revoked <- h.gate.Revoke(identity) }()
		select {
		case ok := <-revoked:
			if !ok {
				t.Fatal("Revoke returned false")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Revoke blocked")
		}
		select {
		case result := <-results:
			if !errors.Is(result.err, ErrDenied) || result.output != "" {
				t.Fatalf("revoked TS call = %q %v", result.output, result.err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("revoked TS call deadlocked")
		}
		if len(handler.noteList()) != 0 {
			t.Fatalf("revoked note committed: %v", handler.noteList())
		}
		if _, err := ext.CallTool(t.Context(), "fixture_note", `{"note":"after-revoke"}`); !errors.Is(err, ErrDenied) {
			t.Fatalf("TS capability after revoke: %v", err)
		}
		if status, _ := h.manager.Status("fixture-ts-provider"); status.State != pluginlife.Active {
			t.Fatalf("provider disturbed by revoke: %+v", status)
		}
	})

	t.Run("disable while call in flight", func(t *testing.T) {
		handler := newBlockingNotesCapability()
		h := newExtensionHarness(t, handler)
		var providerBox, consumerBox extensionBox
		if err := h.manager.Register(t.Context(), extensionProviderConfig(t, h, "fixture-ts-provider", &providerBox), true); err != nil {
			t.Fatal(err)
		}
		waitExtensionState(t, h.manager, "fixture-ts-provider", pluginlife.Active)
		if err := h.manager.Register(t.Context(), extensionConsumerConfig(t, h, "fixture-ts-consumer", &consumerBox, []string{"fixture.notes"}), true); err != nil {
			t.Fatal(err)
		}
		waitExtensionState(t, h.manager, "fixture-ts-consumer", pluginlife.Active)
		ext := consumerBox.get()
		results := make(chan error, 1)
		go func() {
			_, err := ext.CallTool(context.Background(), "fixture_note", `{"note":"block:disable"}`)
			results <- err
		}()
		select {
		case <-handler.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("blocking capability was not entered")
		}
		disabled := make(chan error, 1)
		go func() { disabled <- h.manager.Disable("fixture-ts-consumer") }()
		select {
		case err := <-disabled:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Disable deadlocked on in-flight VM call")
		}
		select {
		case err := <-results:
			if !errors.Is(err, context.Canceled) && !errors.Is(err, ErrDenied) {
				t.Fatalf("call during disable: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("in-flight call did not finish after disable")
		}
		if len(handler.noteList()) != 0 {
			t.Fatalf("disabled call committed: %v", handler.noteList())
		}
		if status, _ := h.manager.Status("fixture-ts-provider"); status.State != pluginlife.Active {
			t.Fatalf("provider disturbed by consumer disable: %+v", status)
		}
		if _, err := ext.CallTool(t.Context(), "fixture_note", `{"note":"after-disable"}`); err == nil {
			t.Fatal("disabled extension still answered")
		}
	})

	t.Run("go revoke in flight", func(t *testing.T) {
		handler := newBlockingNotesCapability()
		h := newExtensionHarness(t, handler)
		var box capabilityAccessBox
		plugin := goCapabilityDefinition("go-note", "go-native-artifact", "go-native-digest", h.gate, []string{"fixture.notes"}, &box)
		if err := h.manager.Register(t.Context(), plugin, true); err != nil {
			t.Fatal(err)
		}
		waitExtensionState(t, h.manager, "go-note", pluginlife.Active)
		access := box.get()
		results := make(chan error, 1)
		go func() {
			_, err := access.Call(context.Background(), "fixture.notes", "append", map[string]any{"note": "block:go-revoke"})
			results <- err
		}()
		select {
		case <-handler.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("blocking Go capability was not entered")
		}
		revoked := make(chan struct{}, 1)
		go func() {
			access.Revoke()
			revoked <- struct{}{}
		}()
		select {
		case <-revoked:
		case <-time.After(2 * time.Second):
			t.Fatal("Go Revoke blocked")
		}
		select {
		case err := <-results:
			if !errors.Is(err, ErrDenied) {
				t.Fatalf("revoked Go call: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("revoked Go call deadlocked")
		}
		if _, err := access.Call(t.Context(), "fixture.notes", "append", map[string]any{"note": "after"}); !errors.Is(err, ErrDenied) {
			t.Fatalf("revoked Go access: %v", err)
		}
	})
}

func waitCapabilityResult[T any](t *testing.T, results <-chan T, label string) T {
	t.Helper()
	select {
	case result := <-results:
		return result
	case <-time.After(3 * time.Second):
		t.Fatalf("%s deadlocked", label)
		var zero T
		return zero
	}
}

type stubbornCapability struct {
	entered chan struct{}
	release chan struct{}
}

func (c *stubbornCapability) Call(context.Context, CapabilityRequest) (string, error) {
	select {
	case c.entered <- struct{}{}:
	default:
	}
	<-c.release
	return `{"late":true}`, nil
}

func TestCapabilityGateStageCommitBindsGeneration(t *testing.T) {
	var calls atomic.Int32
	gate := NewCapabilityGate(CapabilityHandlerFunc(func(ctx context.Context, request CapabilityRequest) (string, error) {
		if _, ok := CapabilityScopeFromContext(ctx); !ok {
			return "", ErrDenied
		}
		calls.Add(1)
		return `{"ok":true}`, nil
	}))
	identity := CapabilityIdentity{
		Instance: "instance", PluginID: "plugin",
		ArtifactID: "artifact", ArtifactDigest: "digest", Generation: 1,
	}
	first, err := gate.Stage(identity, []string{"fixture.notes"})
	if err != nil {
		t.Fatal(err)
	}
	if first.usable() {
		t.Fatal("staged access usable before commit")
	}
	if _, err := first.CallRaw(t.Context(), "fixture.notes", "gate", `{}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("staged access call: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatal("staged access reached handler")
	}
	gate.Commit(first)
	if !first.usable() {
		t.Fatal("committed access unusable")
	}
	if _, err := first.CallRaw(t.Context(), "fixture.notes", "gate", `{}`); err != nil {
		t.Fatal(err)
	}

	// Staging and abandoning a replacement never disturbs the committed one.
	nextIdentity := identity
	nextIdentity.Generation = 2
	second, err := gate.Stage(nextIdentity, []string{"fixture.notes"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.CallRaw(t.Context(), "fixture.notes", "gate", `{}`); err != nil {
		t.Fatalf("staged replacement revoked active access: %v", err)
	}
	if _, err := second.CallRaw(t.Context(), "fixture.notes", "gate", `{}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("staged replacement call: %v", err)
	}
	second.Revoke()
	if _, err := first.CallRaw(t.Context(), "fixture.notes", "gate", `{}`); err != nil {
		t.Fatalf("abandoned replacement revoked active access: %v", err)
	}
	abandoned, err := gate.Stage(nextIdentity, []string{"fixture.notes"})
	if err != nil {
		t.Fatal(err)
	}
	abandoned.Revoke()
	gate.Commit(abandoned)
	if _, err := first.CallRaw(t.Context(), "fixture.notes", "gate", `{}`); err != nil {
		t.Fatalf("revoked staged commit revoked active access: %v", err)
	}

	// Committing the replacement revokes exactly the previous generation.
	replacement, err := gate.Stage(nextIdentity, []string{"fixture.notes"})
	if err != nil {
		t.Fatal(err)
	}
	gate.Commit(replacement)
	if first.usable() {
		t.Fatal("previous generation remained usable")
	}
	if _, err := first.CallRaw(t.Context(), "fixture.notes", "gate", `{}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("previous generation call: %v", err)
	}
	if _, err := replacement.CallRaw(t.Context(), "fixture.notes", "gate", `{}`); err != nil {
		t.Fatalf("replacement call: %v", err)
	}
	if _, err := gate.Stage(nextIdentity, []string{"fixture.notes"}); !errors.Is(err, ErrDenied) {
		t.Fatalf("duplicate active identity staged: %v", err)
	}
	if gate.Revoke(identity) {
		t.Fatal("stale identity revoked replacement")
	}
}

func TestCapabilityGateStaleGenerationCannotRevive(t *testing.T) {
	handler := newTestNotesCapability()
	gate := NewCapabilityGate(handler)
	identity := CapabilityIdentity{
		Instance: "instance", PluginID: "plugin",
		ArtifactID: "artifact", ArtifactDigest: "digest", Generation: 1,
	}
	early, err := gate.Stage(identity, []string{"fixture.notes"})
	if err != nil {
		t.Fatal(err)
	}
	newerIdentity := identity
	newerIdentity.Generation = 2
	newer, err := gate.Issue(newerIdentity, []string{"fixture.notes"})
	if err != nil {
		t.Fatal(err)
	}
	gate.Commit(early)
	if early.usable() || !newer.usable() {
		t.Fatalf("late old commit: old=%v newer=%v", early.usable(), newer.usable())
	}
	if _, err := early.CallRaw(t.Context(), "fixture.notes", "append", `{"note":"late"}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("late old call: %v", err)
	}

	// Revoking the newer generation must not let an older staged grant revive.
	if !gate.Revoke(newerIdentity) {
		t.Fatal("newer grant was not active")
	}
	gate.Commit(early)
	if early.usable() {
		t.Fatal("revoked newer generation allowed older grant to revive")
	}
	rejected, err := gate.Stage(identity, []string{"fixture.notes"})
	if err != nil {
		t.Fatal(err)
	}
	gate.Commit(rejected)
	if rejected.usable() {
		t.Fatal("stale staged generation became active after revocation")
	}
	thirdIdentity := identity
	thirdIdentity.Generation = 3
	third, err := gate.Issue(thirdIdentity, []string{"fixture.notes"})
	if err != nil {
		t.Fatal(err)
	}
	if !third.usable() {
		t.Fatal("newer generation could not commit after stale grants")
	}
	if _, err := early.CallRaw(t.Context(), "fixture.notes", "append", `{"note":"early"}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("early grant revived after newer generation: %v", err)
	}
	if notes := handler.noteList(); len(notes) != 0 {
		t.Fatalf("stale grant reached handler: %v", notes)
	}
}

func TestCapabilityGoAccessHonorsCandidateHoldAndRetire(t *testing.T) {
	handler := newTestNotesCapability()
	h := newExtensionHarness(t, handler)
	var box capabilityAccessBox
	def := goCapabilityDefinition("go-note", "go-native-artifact", "go-native-digest", h.gate, []string{"fixture.notes"}, &box)
	if err := h.manager.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	status := waitExtensionState(t, h.manager, "go-note", pluginlife.Active)
	active := box.get()
	if _, err := active.CallRaw(t.Context(), "fixture.notes", "append", `{"note":"active"}`); err != nil {
		t.Fatalf("active Go access: %v", err)
	}

	candidate, err := h.manager.Prepare(t.Context(), "go-note", status.Generation)
	if err != nil {
		t.Fatal(err)
	}
	staged := box.get()
	if staged == active {
		t.Fatal("candidate Go access missing")
	}
	if _, err := staged.CallRaw(t.Context(), "fixture.notes", "append", `{"note":"candidate"}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("candidate Go access usable: %v", err)
	}
	if err := candidate.Abort(); err != nil {
		t.Fatal(err)
	}
	if _, err := active.CallRaw(t.Context(), "fixture.notes", "append", `{"note":"after-abort"}`); err != nil {
		t.Fatalf("old Go access after abort: %v", err)
	}
	if notes := handler.noteList(); !slices.Equal(notes, []string{"active", "after-abort"}) {
		t.Fatalf("notes after abort: %v", notes)
	}

	heldHandler := newTestNotesCapability()
	heldHarness := newExtensionHarness(t, heldHandler)
	var heldBox capabilityAccessBox
	base := goCapabilityDefinition("go-held", "go-native-artifact", "go-native-digest", heldHarness.gate, []string{"fixture.notes"}, &heldBox)
	var held *pluginlife.Run
	heldDef := base
	heldDef.Activate = func(ctx context.Context, run *pluginlife.Run) error {
		held = run
		if err := base.Activate(ctx, run); err != nil {
			return err
		}
		return run.Hold()
	}
	if err := heldHarness.manager.Register(t.Context(), heldDef, true); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, heldHarness.manager, "go-held", pluginlife.Starting)
	if held == nil || held.Active() {
		t.Fatal("Go access run was not held")
	}
	if _, err := heldBox.get().CallRaw(t.Context(), "fixture.notes", "append", `{"note":"held"}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("held Go access usable: %v", err)
	}
	if len(heldHandler.noteList()) != 0 {
		t.Fatal("held Go access reached handler")
	}
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	waitExtensionState(t, heldHarness.manager, "go-held", pluginlife.Active)
	if _, err := heldBox.get().CallRaw(t.Context(), "fixture.notes", "append", `{"note":"released"}`); err != nil {
		t.Fatalf("released Go access: %v", err)
	}
	if err := heldHarness.manager.Disable("go-held"); err != nil {
		t.Fatal(err)
	}
	if _, err := heldBox.get().CallRaw(t.Context(), "fixture.notes", "append", `{"note":"retired"}`); !errors.Is(err, ErrDenied) {
		t.Fatalf("retired Go access usable: %v", err)
	}
	if notes := heldHandler.noteList(); !slices.Equal(notes, []string{"released"}) {
		t.Fatalf("held/retired notes: %v", notes)
	}
}

func TestCapabilityHandlerIgnoringCancellationCannotDeliverLateResult(t *testing.T) {
	for _, test := range []struct {
		name   string
		revoke bool
		want   error
	}{
		{name: "canceled", want: context.Canceled},
		{name: "revoked", revoke: true, want: ErrDenied},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := &stubbornCapability{entered: make(chan struct{}, 1), release: make(chan struct{})}
			gate := NewCapabilityGate(handler)
			identity := CapabilityIdentity{
				Instance: "instance", PluginID: "stubborn",
				ArtifactID: "artifact", ArtifactDigest: "digest", Generation: 1,
			}
			access, err := gate.Issue(identity, []string{"fixture.notes"})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			results := make(chan error, 1)
			go func() {
				output, err := access.Call(ctx, "fixture.notes", "append", map[string]any{"note": "late"})
				if err == nil {
					results <- fmt.Errorf("late result delivered: %q", output)
					return
				}
				results <- err
			}()
			select {
			case <-handler.entered:
			case <-time.After(3 * time.Second):
				t.Fatal("handler was not entered")
			}
			if test.revoke {
				done := make(chan struct{}, 1)
				go func() {
					access.Revoke()
					done <- struct{}{}
				}()
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					t.Fatal("Revoke waited for stubborn handler")
				}
			} else {
				cancel()
			}
			select {
			case err := <-results:
				if !errors.Is(err, test.want) {
					t.Fatalf("late result error = %v, want %v", err, test.want)
				}
			case <-time.After(150 * time.Millisecond):
				// Revocation/cancellation must not wait, and the handler is
				// deliberately still running; release it and check the late
				// result is rejected.
			}
			close(handler.release)
			select {
			case err := <-results:
				if !errors.Is(err, test.want) {
					t.Fatalf("released result error = %v, want %v", err, test.want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("handler release deadlocked")
			}
		})
	}
}

type releaseAwareHandler struct {
	released chan CapabilityIdentity
}

func (h *releaseAwareHandler) Call(context.Context, CapabilityRequest) (string, error) {
	return `{}`, nil
}

func (h *releaseAwareHandler) ReleaseCapability(identity CapabilityIdentity) {
	h.released <- identity
}

func TestCapabilityReleaserIgnoresDuplicateUnpublishedGrants(t *testing.T) {
	h := &releaseAwareHandler{released: make(chan CapabilityIdentity, 3)}
	gate := NewCapabilityGate(h)
	id := CapabilityIdentity{Instance: "test", PluginID: "plugin", ArtifactID: "fixture", ArtifactDigest: "digest", Generation: 1}
	stage := func() *CapabilityAccess {
		a, err := gate.Stage(id, []string{"fixture.notes"})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	live, aborted, stale := stage(), stage(), stage()
	gate.Commit(live)
	aborted.Revoke()
	gate.Commit(stale)
	if !live.usable() || stale.usable() || aborted.usable() {
		t.Fatal("duplicate staging changed active access")
	}
	select {
	case <-h.released:
		t.Fatal("uncommitted grant released resources of live grant")
	case <-time.After(50 * time.Millisecond):
	}
	live.Revoke()
	select {
	case got := <-h.released:
		if got != id {
			t.Fatal("released foreign identity")
		}
	case <-time.After(time.Second):
		t.Fatal("active grant did not release resources")
	}
}

func TestCapabilityReleaserRunsOncePerRevokedIdentity(t *testing.T) {
	handler := &releaseAwareHandler{released: make(chan CapabilityIdentity, 4)}
	gate := NewCapabilityGate(handler)
	first := CapabilityIdentity{
		Instance: "instance", PluginID: "plugin", ArtifactID: "artifact",
		ArtifactDigest: "digest", Generation: 1,
	}
	access, err := gate.Issue(first, []string{"fixture.notes"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := access.CallRaw(t.Context(), "fixture.notes", "append", "{}"); err != nil {
		t.Fatal(err)
	}
	access.Revoke()
	access.Revoke()
	select {
	case got := <-handler.released:
		if got != first {
			t.Fatalf("released identity = %+v, want %+v", got, first)
		}
	case <-time.After(time.Second):
		t.Fatal("capability release not called")
	}
	select {
	case extra := <-handler.released:
		t.Fatalf("duplicate capability release: %+v", extra)
	case <-time.After(50 * time.Millisecond):
	}

	second := first
	second.Generation = 2
	next, err := gate.Issue(second, []string{"fixture.notes"})
	if err != nil {
		t.Fatal(err)
	}
	if !gate.Revoke(second) {
		t.Fatal("revoke second identity failed")
	}
	select {
	case got := <-handler.released:
		if got != second {
			t.Fatalf("second released identity = %+v, want %+v", got, second)
		}
	case <-time.After(time.Second):
		t.Fatal("second capability release not called")
	}
	// A stale engine still cannot invoke the released generation.
	if _, err := next.CallRaw(t.Context(), "fixture.notes", "append", "{}"); !errors.Is(err, ErrDenied) {
		t.Fatalf("revoked call error = %v", err)
	}
}
