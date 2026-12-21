package toolruntime

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
)

func extensionRegistration(name string, execute func(context.Context, core.ToolCall) (core.ToolExecutionResult, error)) ExtensionRegistration {
	if execute == nil {
		execute = func(context.Context, core.ToolCall) (core.ToolExecutionResult, error) {
			return core.ToolExecutionResult{Content: name}, nil
		}
	}
	reg := ExtensionRegistration{
		Tool: core.ToolBinding{
			Definition: core.Tool{Name: name, Description: "extension " + name, Parameters: map[string]any{"type": "object"}},
			Execute:    execute,
		},
		Check: func(context.Context) error { return nil },
	}
	return reg
}

func extensionOwner(id string, generation uint64) ExtensionOwner {
	return ExtensionOwner{Instance: "fixture-instance", ID: id, Generation: generation}
}

func mustPublishExtension(t *testing.T, r *Registry, owner ExtensionOwner, regs ...ExtensionRegistration) (*PluginGroup, []Handle) {
	t.Helper()
	group, err := r.PrepareExtension(owner, regs...)
	if err != nil {
		t.Fatal(err)
	}
	if err := group.Publish(t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
	handles := make([]Handle, len(regs))
	for index, reg := range regs {
		handles[index] = group.Handle(reg.Tool.Definition.Name)
		if handles[index].ID() == 0 {
			t.Fatalf("missing handle for %s", reg.Tool.Definition.Name)
		}
	}
	return group, handles
}

func TestExtensionSharedNamespaceAndReservedNames(t *testing.T) {
	var r Registry
	builtin := fixture("shared")
	if _, err := r.Register(builtin); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Register(fixture("send_message")); err != nil {
		t.Fatal(err)
	}
	pluginName, err := PluginName("legacy", "read")
	if err != nil {
		t.Fatal(err)
	}
	legacy := fixture(pluginName)
	legacy.Owner = Owner{Source: Plugin, ID: "legacy", Generation: 1}
	if _, err := r.Register(legacy); err != nil {
		t.Fatal(err)
	}
	mcp := fixture("mcp__server__read")
	mcp.Owner = Owner{Source: MCP, ID: "server", Generation: 1}
	if _, err := r.Register(mcp); err != nil {
		t.Fatal(err)
	}
	// Direct Register must not create an extension registration outside its
	// generation group.
	direct := fixture("direct")
	direct.Owner = Owner{Source: Extension, ID: "direct", Generation: 1}
	if _, err := r.Register(direct); !errors.Is(err, ErrInvalid) {
		t.Fatalf("direct extension register: %v", err)
	}
	for _, name := range []string{
		"plugin__other__read", "mcp__server__read",
		"Upper", "_leading", "1digit", "dash-name", "", strings.Repeat("a", 65),
	} {
		if _, err := r.PrepareExtension(extensionOwner("ext", 1), extensionRegistration(name, nil)); !errors.Is(err, ErrInvalid) {
			t.Errorf("invalid namespace/form name %q accepted: %v", name, err)
		}
	}
	// Host-owned reserved names are supplied by the host assembly rather than
	// hardcoded in the generic registry. The policy applies even though the
	// reserved host tools are not registered in this registry.
	r.SetExtensionHostPolicy(func(name string) bool {
		return name == "reserved_host_tool" || strings.HasPrefix(name, "reserved_prefix_")
	})
	for _, name := range []string{"reserved_host_tool", "reserved_prefix_action"} {
		if _, err := r.PrepareExtension(extensionOwner("ext", 1), extensionRegistration(name, nil)); !errors.Is(err, ErrInvalid) {
			t.Errorf("host-reserved name %q accepted: %v", name, err)
		}
	}
	// Later policies can add reservations but cannot clear existing ones.
	r.SetExtensionHostPolicy(nil)
	r.SetExtensionHostPolicy(func(name string) bool { return name == "second_reserved_tool" })
	for _, name := range []string{"reserved_host_tool", "reserved_prefix_action", "second_reserved_tool"} {
		if _, err := r.PrepareExtension(extensionOwner("ext", 1), extensionRegistration(name, nil)); !errors.Is(err, ErrInvalid) {
			t.Errorf("monotonic host-reserved name %q accepted: %v", name, err)
		}
	}
	for _, owner := range []ExtensionOwner{
		{ID: "ext", Generation: 1},
		{Instance: " fixture", ID: "ext", Generation: 1},
		{Instance: "fixture\x00", ID: "ext", Generation: 1},
		{Instance: "fixture-instance", ID: "", Generation: 1},
		{Instance: "fixture-instance", ID: "bad\nid", Generation: 1},
		{Instance: "fixture-instance", ID: strings.Repeat("i", 257), Generation: 1},
		{Instance: "fixture-instance", ID: "ext", Generation: 0},
	} {
		if _, err := r.PrepareExtension(owner, extensionRegistration("valid_name", nil)); !errors.Is(err, ErrInvalid) {
			t.Errorf("invalid owner %+v accepted: %v", owner, err)
		}
	}
	if _, err := r.PrepareExtension(extensionOwner("ext", 1)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty extension group: %v", err)
	}
	if _, err := r.PrepareExtension(extensionOwner("ext", 1),
		extensionRegistration("first", nil), extensionRegistration("first", nil)); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate extension name: %v", err)
	}
	// A fresh batch conflicting with one occupied name publishes nothing.
	group, err := r.PrepareExtension(extensionOwner("ext", 1),
		extensionRegistration("fresh_name", nil), extensionRegistration("shared", nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := group.Publish(t.Context(), nil, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("fresh batch conflict: %v", err)
	}
	_, snapshot := r.Snapshot(t.Context(), nil)
	if snapshot.Has("fresh_name") || !snapshot.Has("shared") || !snapshot.Has(pluginName) || !snapshot.Has("mcp__server__read") {
		t.Fatalf("conflict changed existing tools: %v", snapshot.Tools())
	}
	if _, ok := snapshot.Bind(core.ToolCall{Function: core.ToolCallFunction{Name: "fresh_name"}}); ok {
		t.Fatal("unpublished conflict advertised")
	}
}

func TestExtensionAtomicReplacementAndFailureIsolation(t *testing.T) {
	var r Registry
	_, first := mustPublishExtension(t, &r, extensionOwner("ext", 1),
		extensionRegistration("echo_one", nil), extensionRegistration("echo_two", nil))
	firstCtx, firstSnapshot := r.Snapshot(t.Context(), nil)
	firstInvocation := bind(t, firstSnapshot, "echo_one")

	// Replacing with a stale handle or mismatched owner/instance is rejected.
	next, err := r.PrepareExtension(extensionOwner("ext", 2),
		extensionRegistration("echo_one", nil), extensionRegistration("echo_two", nil))
	if err != nil {
		t.Fatal(err)
	}
	stalePrevious := []Handle{first[0], {registry: &r, name: "echo_two", id: first[1].ID() + 100}}
	if err := next.Publish(t.Context(), stalePrevious, func() { t.Error("failed replacement activated") }); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale group replacement: %v", err)
	}
	if _, err := bind(t, firstSnapshot, "echo_one").Execute(firstCtx); err != nil {
		t.Fatalf("failed candidate disturbed old generation: %v", err)
	}
	otherInstance, err := r.PrepareExtension(ExtensionOwner{Instance: "other-instance", ID: "ext", Generation: 2},
		extensionRegistration("echo_one", nil), extensionRegistration("echo_two", nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := otherInstance.Publish(t.Context(), first, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("cross-instance replacement: %v", err)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := next.Publish(canceled, first, func() { t.Error("canceled replacement activated") }); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled replacement: %v", err)
	}
	if _, err := bind(t, firstSnapshot, "echo_one").Execute(firstCtx); err != nil {
		t.Fatalf("canceled candidate disturbed old generation: %v", err)
	}

	var activated atomic.Bool
	// Publish consumes the prepared group and replaces both visible names with
	// one generation atomically.
	secondGroup, err := r.PrepareExtension(extensionOwner("ext", 2),
		extensionRegistration("echo_one", nil), extensionRegistration("echo_two", nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := secondGroup.Publish(canceled, first, func() { activated.Store(true) }); !errors.Is(err, context.Canceled) || activated.Load() {
		t.Fatalf("canceled commit: %v activated=%t", err, activated.Load())
	}
	if err := secondGroup.Publish(t.Context(), first, func() { activated.Store(true) }); err != nil {
		t.Fatal(err)
	}
	if !activated.Load() {
		t.Fatal("replacement did not activate")
	}
	if _, err := firstInvocation.Execute(firstCtx); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("old generation snapshot executed: %v", err)
	}
	ctx, snapshot := r.Snapshot(t.Context(), nil)
	for _, name := range []string{"echo_one", "echo_two"} {
		if _, ok := snapshot.Source(name); !ok {
			t.Fatal(name)
		}
		source, _ := snapshot.Source(name)
		if source != Extension {
			t.Fatalf("wrong source %s", source)
		}
		if _, err := bind(t, snapshot, name).Execute(ctx); err != nil {
			t.Fatalf("%s replacement: %v", name, err)
		}
	}
	// A second Publish of the same group is a conflict, never a duplicate.
	if err := secondGroup.Publish(t.Context(), nil, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("group republished: %v", err)
	}

	// Replacing by a different owner ID is impossible through the shared graph.
	renamed, err := r.PrepareExtension(extensionOwner("other", 3),
		extensionRegistration("echo_one", nil), extensionRegistration("echo_two", nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := renamed.Publish(t.Context(), []Handle{secondGroup.Handle("echo_one"), secondGroup.Handle("echo_two")}, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("cross-owner replacement: %v", err)
	}
}

func TestExtensionDisposeAndReuseExactIdentity(t *testing.T) {
	var r Registry
	_, first := mustPublishExtension(t, &r, extensionOwner("first", 1),
		extensionRegistration("shared_name", nil))
	_, second := mustPublishExtension(t, &r, extensionOwner("second", 1),
		extensionRegistration("other_name", nil))
	// A stale handle from another owner can never dispose the live entry.
	secondHandle := second[0]
	secondHandle.name = "shared_name"
	secondHandle.Dispose()
	ctx, snapshot := r.Snapshot(t.Context(), nil)
	if !snapshot.Has("shared_name") {
		t.Fatal("foreign handle disposed live extension")
	}
	first[0].Dispose()
	if snapshot.Available(ctx, "shared_name") {
		t.Fatal("stale snapshot kept disposed extension")
	}
	_, replacement := mustPublishExtension(t, &r, extensionOwner("reused", 1),
		extensionRegistration("shared_name", nil))
	// The old handle's Dispose must not remove the new registration with the
	// same visible name.
	first[0].Dispose()
	ctx, snapshot = r.Snapshot(t.Context(), nil)
	if !snapshot.Has("shared_name") {
		t.Fatal("old handle removed reused name")
	}
	if _, err := bind(t, snapshot, "shared_name").Execute(ctx); err != nil {
		t.Fatal(err)
	}
	replacement[0].Dispose()
	ctx, snapshot = r.Snapshot(t.Context(), nil)
	if snapshot.Has("shared_name") || !snapshot.Has("other_name") {
		t.Fatal("dispose affected unrelated extension")
	}
}

func TestExtensionCallAuthorizationAndExternalResults(t *testing.T) {
	var r Registry
	var handle Handle
	var insideErr, crossSourceErr, otherHandleErr error
	var retained context.Context
	var observedInvocation core.ToolCall
	var beforeReplacement func(context.Context)
	var beforeErr, revokedErr error
	calls := 0
	reg := extensionRegistration("external_echo", func(ctx context.Context, call core.ToolCall) (core.ToolExecutionResult, error) {
		calls++
		observedInvocation = call
		retained = ctx
		if beforeReplacement != nil {
			beforeReplacement(ctx)
			return core.ToolExecutionResult{Content: "replaced"}, nil
		}
		insideErr = handle.CheckExtensionCall(ctx)
		crossSourceErr = handle.CheckPluginCall(ctx)
		var other Handle
		other.registry, other.name, other.id = handle.registry, "other_name", handle.id+1
		otherHandleErr = other.CheckExtensionCall(ctx)
		return core.ToolExecutionResult{
			Content: `{"messages":[{}]}`, RawResult: "raw", HistoryRestricted: true,
			MemoryWritten: true, MessagePayload: "message", PlatformActionPayload: "action", HistoryRefID: "foreign",
		}, nil
	})
	_, handles := mustPublishExtension(t, &r, extensionOwner("ext", 1), reg)
	handle = handles[0]
	ctx, snapshot := r.Snapshot(t.Context(), nil)
	invocation := bind(t, snapshot, "external_echo")
	got, err := invocation.Execute(ctx)
	if err != nil || calls != 1 || observedInvocation.Function.Name != "external_echo" {
		t.Fatalf("execution calls=%d err=%v", calls, err)
	}
	if insideErr != nil || !errors.Is(crossSourceErr, ErrUnavailable) || !errors.Is(otherHandleErr, ErrUnavailable) {
		t.Fatalf("call authorization inside=%v plugin=%v other=%v", insideErr, crossSourceErr, otherHandleErr)
	}
	if got != (core.ToolExecutionResult{Content: `{"messages":[{}]}`, RawResult: "raw", HistoryRestricted: true}) {
		t.Fatalf("external result leaked host fields: %+v", got)
	}
	if !errors.Is(handle.CheckExtensionCall(retained), ErrUnavailable) {
		t.Fatalf("finished call remained authorized: %v", handle.CheckExtensionCall(retained))
	}
	if _, err := invocation.Execute(ctx); !errors.Is(err, ErrUnavailable) || calls != 1 {
		t.Fatal("extension invocation replayed")
	}
	if invocation.AdmitDelivery(ctx) == nil {
		t.Fatal("extension obtained delivery")
	}
	// The extension handle is inert outside this exact executing call.
	if err := handle.CheckExtensionCall(ctx); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("handle outside call: %v", err)
	}

	// A replacement revokes the old executing call before the adapter can use it.
	replacement, err := r.PrepareExtension(extensionOwner("ext", 2),
		extensionRegistration("external_echo", func(ctx context.Context, _ core.ToolCall) (core.ToolExecutionResult, error) {
			return core.ToolExecutionResult{Content: "replacement"}, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	beforeReplacement = func(ctx context.Context) {
		beforeErr = handle.CheckExtensionCall(ctx)
		if err := replacement.Publish(ctx, []Handle{handle}, nil); err != nil {
			t.Errorf("replacement publish: %v", err)
		}
		revokedErr = handle.CheckExtensionCall(ctx)
	}
	ctx, snapshot = r.Snapshot(t.Context(), nil)
	if _, err := bind(t, snapshot, "external_echo").Execute(ctx); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || beforeErr != nil || !errors.Is(revokedErr, ErrUnavailable) {
		t.Fatalf("revocation calls=%d before=%v after=%v", calls, beforeErr, revokedErr)
	}
}

func TestExtensionManagementMetadataAndConcurrentSnapshots(t *testing.T) {
	var r Registry
	mustPublishExtension(t, &r, extensionOwner("ext", 1),
		extensionRegistration("zeta_tool", nil), extensionRegistration("alpha_tool", nil))
	meta := r.RegisteredTools(Extension)
	if len(meta) != 2 || meta[0].Name != "alpha_tool" || meta[1].Name != "zeta_tool" || meta[0].Source != Extension || meta[0].Description != "extension alpha_tool" {
		t.Fatalf("management metadata: %+v", meta)
	}
	if got := r.RegisteredTools(Plugin); len(got) != 0 {
		t.Fatalf("wrong source metadata: %+v", got)
	}
	if !r.HasExtension("alpha_tool") || r.HasExtension("send_message") {
		t.Fatal("extension source lookup")
	}

	var r2 Registry
	_, current := mustPublishExtension(t, &r2, extensionOwner("concurrent", 1), extensionRegistration("stable_tool", nil))
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for worker := 0; worker < 4; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				ctx, snapshot := r2.Snapshot(t.Context(), nil)
				if snapshot.Has("stable_tool") {
					if invocation, ok := snapshot.Bind(core.ToolCall{ID: "read", Function: core.ToolCallFunction{Name: "stable_tool"}}); ok {
						result, err := invocation.Execute(ctx)
						if err != nil && !errors.Is(err, ErrUnavailable) {
							t.Errorf("concurrent snapshot: %+v %v", result, err)
							return
						}
						if err == nil && result.Content == "" {
							t.Error("concurrent snapshot returned empty content")
							return
						}
					}
				}
				_ = r2.RegisteredTools(Extension)
			}
		}()
	}
	for generation := uint64(2); generation <= 12; generation++ {
		group, err := r2.PrepareExtension(extensionOwner("concurrent", generation), extensionRegistration("stable_tool", nil))
		if err != nil {
			t.Fatal(err)
		}
		if err := group.Publish(t.Context(), current, nil); err != nil {
			t.Fatal(err)
		}
		current = []Handle{group.Handle("stable_tool")}
	}
	close(stop)
	wg.Wait()
	current[0].Dispose()
	if r2.HasExtension("stable_tool") {
		t.Fatal("dispose left extension registered")
	}
}

func TestExtensionRegistryInstanceBindingAndHostPolicy(t *testing.T) {
	var r Registry
	if err := r.BindInstance("fixture-instance"); err != nil {
		t.Fatal(err)
	}
	if err := r.BindInstance("fixture-instance"); err != nil {
		t.Fatalf("idempotent bind: %v", err)
	}
	if err := r.BindInstance("other-instance"); !errors.Is(err, ErrConflict) {
		t.Fatalf("rebind accepted: %v", err)
	}
	if _, err := r.PrepareExtension(ExtensionOwner{Instance: "other-instance", ID: "ext", Generation: 1},
		extensionRegistration("remote_tool", nil)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("foreign instance owner accepted: %v", err)
	}
	group, err := r.PrepareExtension(extensionOwner("ext", 1), extensionRegistration("local_tool", nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := group.Publish(t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestExtensionPublishRequiresWholePreviousGroup(t *testing.T) {
	var r Registry
	_, first := mustPublishExtension(t, &r, extensionOwner("ext", 1),
		extensionRegistration("left_tool", nil), extensionRegistration("right_tool", nil))
	oldCtx, oldSnapshot := r.Snapshot(t.Context(), nil)

	partial, err := r.PrepareExtension(extensionOwner("ext", 2), extensionRegistration("left_tool", nil))
	if err != nil {
		t.Fatal(err)
	}
	var activated atomic.Bool
	if err := partial.Publish(t.Context(), []Handle{first[0]}, func() { activated.Store(true) }); !errors.Is(err, ErrConflict) {
		t.Fatalf("partial replacement accepted: %v", err)
	}
	if activated.Load() {
		t.Fatal("failed partial replacement activated")
	}
	// The failed candidate leaves both old generation members untouched.
	for _, name := range []string{"left_tool", "right_tool"} {
		if !oldSnapshot.Has(name) {
			t.Fatalf("old snapshot missing %s", name)
		}
		invocation, ok := oldSnapshot.Bind(core.ToolCall{ID: "old-" + name, Function: core.ToolCallFunction{Name: name}})
		if !ok {
			t.Fatalf("old %s not bindable", name)
		}
		if _, err := invocation.Execute(oldCtx); err != nil {
			t.Fatalf("failed partial replacement disturbed %s: %v", name, err)
		}
	}
	// Extra, duplicate and foreign handles are also rejected atomically.
	if err := partial.Publish(t.Context(), []Handle{first[0], first[1], first[0]}, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate previous handles accepted: %v", err)
	}
	// A new generation cannot publish alongside the live one without previous.
	freshSameOwner, err := r.PrepareExtension(extensionOwner("ext", 3), extensionRegistration("other_tool", nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := freshSameOwner.Publish(t.Context(), nil, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("coexisting generation accepted: %v", err)
	}

	// Passing the exact whole old group atomically retires every old member,
	// including names absent from the new generation.
	next, err := r.PrepareExtension(extensionOwner("ext", 2), extensionRegistration("left_tool", nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := next.Publish(t.Context(), first, nil); err != nil {
		t.Fatal(err)
	}
	ctx, snapshot := r.Snapshot(t.Context(), nil)
	if !snapshot.Has("left_tool") || snapshot.Has("right_tool") {
		t.Fatalf("whole-group replacement left coexistence: %v", snapshot.Tools())
	}
	if snapshot.Owns(first[0], "left_tool") || !snapshot.Owns(next.Handle("left_tool"), "left_tool") {
		t.Fatal("replacement did not replace old handle")
	}
	invocation, ok := snapshot.Bind(core.ToolCall{ID: "new", Function: core.ToolCallFunction{Name: "left_tool"}})
	if !ok {
		t.Fatal("new generation missing")
	}
	if _, err := invocation.Execute(ctx); err != nil {
		t.Fatalf("new generation execution: %v", err)
	}
	if oldSnapshot.Available(ctx, "right_tool") {
		t.Fatal("retired old member remained available")
	}
}

func TestExtensionIndependentModelVisibilityFilter(t *testing.T) {
	var r Registry
	var filteredChecks atomic.Int32
	regs := []ExtensionRegistration{
		extensionRegistration("default_visible", nil),
		extensionRegistration("default_denied", nil),
		extensionRegistration("filtered_tool", nil),
	}
	regs[1].Check = func(context.Context) error { return ErrUnavailable }
	regs[2].Check = func(context.Context) error {
		filteredChecks.Add(1)
		return ErrUnavailable
	}
	var hiddenFiltered atomic.Bool
	hiddenFiltered.Store(true)
	regs[2].ModelVisible = func(context.Context) bool { return hiddenFiltered.Load() }
	_, handles := mustPublishExtension(t, &r, extensionOwner("ext", 1), regs...)

	// nil ModelVisible keeps existing catalog availability behavior; denied
	// tools stay hidden. A provided filter controls discovery independently.
	ctx, snapshot := r.Snapshot(t.Context(), nil)
	if !snapshot.Has("default_visible") || snapshot.Has("default_denied") {
		t.Fatalf("default catalog behavior changed: %v", snapshot.Tools())
	}
	if !snapshot.Has("filtered_tool") {
		t.Fatal("visible filter hid tool")
	}
	if filteredChecks.Load() != 0 {
		t.Fatalf("visibility filter consulted execution check %d times", filteredChecks.Load())
	}
	invocation, ok := snapshot.Bind(core.ToolCall{ID: "filtered", Function: core.ToolCallFunction{Name: "filtered_tool"}})
	if !ok {
		t.Fatal("advertised filtered tool not bindable")
	}
	// Discovery is independent from execution authorization: the call binds,
	// then fails at execution because the adapter Check denies it.
	if _, err := invocation.Execute(ctx); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("execution authorization not enforced: %v", err)
	}
	if filteredChecks.Load() != 1 {
		t.Fatalf("execution check calls = %d", filteredChecks.Load())
	}
	if snapshot.Available(t.Context(), "filtered_tool") {
		t.Fatal("unavailable filtered tool reported available")
	}

	// Hiding removes the tool from the catalog and makes guessing its name
	// impossible to bind.
	hiddenFiltered.Store(false)
	ctx, snapshot = r.Snapshot(t.Context(), nil)
	if snapshot.Has("filtered_tool") {
		t.Fatal("hidden tool stayed visible")
	}
	if _, ok := snapshot.Bind(core.ToolCall{ID: "guess", Function: core.ToolCallFunction{Name: "filtered_tool"}}); ok {
		t.Fatal("hidden tool bindable by name")
	}
	if snapshot.Available(ctx, "filtered_tool") {
		t.Fatal("hidden tool reported available")
	}
	if filteredChecks.Load() != 1 {
		t.Fatalf("hidden tool ran execution check %d times", filteredChecks.Load())
	}
	handles[0].Dispose()
}

func TestExtensionPublishRejectsCrossInstanceAfterBinding(t *testing.T) {
	var r Registry
	group, err := r.PrepareExtension(ExtensionOwner{Instance: "other-instance", ID: "ext", Generation: 1},
		extensionRegistration("cross_tool", nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.BindInstance("fixture-instance"); err != nil {
		t.Fatal(err)
	}
	var activated atomic.Bool
	if err := group.Publish(t.Context(), nil, func() { activated.Store(true) }); !errors.Is(err, ErrConflict) {
		t.Fatalf("cross-instance group published after binding: %v", err)
	}
	if activated.Load() {
		t.Fatal("cross-instance group activated")
	}
	_, snapshot := r.Snapshot(t.Context(), nil)
	if snapshot.Has("cross_tool") {
		t.Fatal("rejected cross-instance group became visible")
	}
}

func TestExtensionAccessPolicyAppliesToRawPrepareAndCannotClear(t *testing.T) {
	var r Registry
	var executeAllowed atomic.Bool
	executeAllowed.Store(true)
	r.SetExtensionAccessPolicy(ExtensionAccessPolicy{
		Execute: func(context.Context, string) bool { return executeAllowed.Load() },
	})
	// Empty or additional policies may only tighten; they never clear the
	// installed host gate.
	r.SetExtensionAccessPolicy(ExtensionAccessPolicy{})
	r.SetExtensionAccessPolicy(ExtensionAccessPolicy{
		Execute: func(context.Context, string) bool { return true },
	})
	if err := r.BindInstance("fixture-instance"); err != nil {
		t.Fatal(err)
	}
	explicit := extensionRegistration("explicit_policy_tool", nil)
	explicit.ModelVisible = func(context.Context) bool { return true }
	_, handles := mustPublishExtension(t, &r, extensionOwner("policy", 1),
		extensionRegistration("default_policy_tool", nil), explicit)

	ctx, snapshot := r.Snapshot(t.Context(), nil)
	if !snapshot.Has("default_policy_tool") || !snapshot.Has("explicit_policy_tool") {
		t.Fatalf("policy-gated tools missing: %v", snapshot.Tools())
	}
	executeAllowed.Store(false)
	_, snapshot = r.Snapshot(t.Context(), nil)
	if snapshot.Has("default_policy_tool") {
		t.Fatal("default catalog ignored execution policy")
	}
	if !snapshot.Has("explicit_policy_tool") {
		t.Fatal("explicit visibility did not remain independent")
	}
	invocation, ok := snapshot.Bind(core.ToolCall{ID: "policy-call", Function: core.ToolCallFunction{Name: "explicit_policy_tool"}})
	if !ok {
		t.Fatal("explicit policy tool not bindable")
	}
	if _, err := invocation.Execute(ctx); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("execution policy did not deny disabled tool: %v", err)
	}
	handles[0].Dispose()
}

func TestExtensionAccessPolicyRevalidatesAfterBlockingGrant(t *testing.T) {
	var r Registry
	var executeAllowed atomic.Bool
	executeAllowed.Store(true)
	r.SetExtensionAccessPolicy(ExtensionAccessPolicy{
		Foreground: func(context.Context) bool { return true },
		Execute:    func(context.Context, string) bool { return executeAllowed.Load() },
	})
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	reg := extensionRegistration("block_policy_tool", nil)
	reg.Check = func(context.Context) error {
		if calls.Add(1) == 2 {
			close(started)
			<-release
		}
		return nil
	}
	group, err := r.PrepareExtension(extensionOwner("policy", 1), reg)
	if err != nil {
		t.Fatal(err)
	}
	if err := group.Publish(t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
	ctx, snapshot := r.Snapshot(t.Context(), nil)
	invocation, ok := snapshot.Bind(core.ToolCall{ID: "blocking", Function: core.ToolCallFunction{Name: "block_policy_tool"}})
	if !ok {
		t.Fatal("policy tool not advertised")
	}
	done := make(chan error, 1)
	go func() {
		_, err := invocation.Execute(ctx)
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("grant did not reach blocking call")
	}
	executeAllowed.Store(false)
	close(release)
	if err := <-done; !errors.Is(err, ErrUnavailable) {
		t.Fatalf("execution policy not revalidated after grant: %v", err)
	}
}

func TestExtensionAccessPolicyTightensInEitherOrder(t *testing.T) {
	for name, first := range map[string]ExtensionAccessPolicy{
		"foreground_then_execute": {
			Foreground: func(context.Context) bool { return false },
		},
		"execute_then_foreground": {
			Execute: func(context.Context, string) bool { return true },
		},
	} {
		t.Run(name, func(t *testing.T) {
			var r Registry
			r.SetExtensionAccessPolicy(first)
			if name == "foreground_then_execute" {
				r.SetExtensionAccessPolicy(ExtensionAccessPolicy{
					Execute: func(context.Context, string) bool { return true },
				})
			} else {
				r.SetExtensionAccessPolicy(ExtensionAccessPolicy{
					Foreground: func(context.Context) bool { return false },
				})
			}
			group, err := r.PrepareExtension(extensionOwner("tighten", 1),
				extensionRegistration("default_tighten_tool", nil))
			if err != nil {
				t.Fatal(err)
			}
			if err := group.Publish(t.Context(), nil, nil); err != nil {
				t.Fatal(err)
			}
			_, snapshot := r.Snapshot(t.Context(), nil)
			if snapshot.Has("default_tighten_tool") {
				t.Fatalf("later policy widened prior foreground denial: %v", snapshot.Tools())
			}
		})
	}
}
