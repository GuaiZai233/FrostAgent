package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/runtimescope"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

const extensionTestInstance = "fixture-instance"

func extensionBlueprintTool(name string, execute func(context.Context, core.ToolCall) (core.ToolExecutionResult, error), check toolruntime.Check) toolruntime.ExtensionRegistration {
	if execute == nil {
		execute = func(context.Context, core.ToolCall) (core.ToolExecutionResult, error) {
			return core.ToolExecutionResult{Content: "extension-result"}, nil
		}
	}
	if check == nil {
		check = func(context.Context) error { return nil }
	}
	return toolruntime.ExtensionRegistration{
		Tool: core.ToolBinding{
			Definition: core.Tool{Name: name, Description: "extension " + name, Parameters: map[string]any{"type": "object"}},
			Execute:    execute,
		},
		Check: check,
	}
}

func extensionBlueprintOwner(id string, generation uint64) toolruntime.ExtensionOwner {
	return toolruntime.ExtensionOwner{Instance: extensionTestInstance, ID: id, Generation: generation}
}

func TestExtensionHostPolicyAndManagement(t *testing.T) {
	ctx := t.Context()
	config, err := instanceconfig.Open(filepath.Join(t.TempDir(), "fixture.env"), false)
	if err != nil {
		t.Fatal(err)
	}
	scope := runtimescope.New(config, nil, nil)
	scope.SetInstanceID(extensionTestInstance)
	e := &Engine{InstanceID: extensionTestInstance, Scope: scope}
	if err := e.InstallTools([]ToolExecutor{newToggleTool("send_message")}, []ToolExecutor{newToggleTool("sandbox_read_file")}); err != nil {
		t.Fatal(err)
	}
	run := RunContext{InstanceID: extensionTestInstance, SessionID: "fixture-session", ActorPlatform: "fixture", ActorUserID: "fixture-actor"}
	runCtx := WithRunContext(ctx, run)

	if _, err := e.ExtensionHost().Prepare(toolruntime.ExtensionOwner{Instance: "other-instance", ID: "ext", Generation: 1},
		extensionBlueprintTool("ext_echo", nil, nil)); !errors.Is(err, toolruntime.ErrInvalid) {
		t.Fatalf("cross-instance extension prepare: %v", err)
	}
	if _, err := (&Engine{InstanceID: extensionTestInstance}).PrepareExtension(extensionBlueprintOwner("ext", 1),
		extensionBlueprintTool("ext_echo", nil, nil)); !errors.Is(err, toolruntime.ErrInvalid) {
		t.Fatalf("uninstalled extension host accepted: %v", err)
	}
	if _, err := e.ExtensionHost().Prepare(extensionBlueprintOwner("ext", 1),
		extensionBlueprintTool("send_message", nil, nil)); !errors.Is(err, toolruntime.ErrInvalid) {
		t.Fatalf("reserved host tool accepted: %v", err)
	}

	var adapterAllowed atomic.Bool
	adapterAllowed.Store(true)
	var handle toolruntime.Handle
	var sawRun atomic.Bool
	var callAuthErr atomic.Value
	group, err := e.ExtensionHost().Prepare(extensionBlueprintOwner("ext", 1), extensionBlueprintTool("ext_echo", func(ctx context.Context, _ core.ToolCall) (core.ToolExecutionResult, error) {
		if resolved, ok := e.ExtensionHost().Resolve(ctx); !ok || resolved.SessionID != run.SessionID {
			t.Error("executor lost foreground run")
		} else {
			sawRun.Store(true)
		}
		if err := handle.CheckExtensionCall(ctx); err != nil {
			callAuthErr.Store(err)
		}
		return core.ToolExecutionResult{Content: "extension-result", RawResult: "wire", MessagePayload: "must-not-deliver"}, nil
	}, func(context.Context) error {
		if !adapterAllowed.Load() {
			return toolruntime.ErrUnavailable
		}
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	handle = group.Handle("ext_echo")
	if err := group.Publish(ctx, nil, nil); err != nil {
		t.Fatal(err)
	}

	visible := func(ctx context.Context, name string) bool {
		t.Helper()
		_, tools := e.dialogueTools(ctx, e.requestRegistry())
		return slices.ContainsFunc(tools, func(tool core.Tool) bool { return tool.Name == name })
	}
	execute := func(ctx context.Context) error {
		t.Helper()
		request, _ := e.dialogueTools(ctx, e.requestRegistry())
		invocation, ok := request.bind(ToolCall{ID: "fixture-call", Type: "function", Function: ToolCallFunction{Name: "ext_echo", Arguments: `{}`}})
		if !ok {
			return toolruntime.ErrUnavailable
		}
		result, err := invocation.Execute(request.ctx)
		if err == nil && result.Content != "extension-result" {
			return fmt.Errorf("unexpected content %q", result.Content)
		}
		return err
	}

	if !visible(runCtx, "ext_echo") || !visible(runCtx, "send_message") {
		t.Fatal("normal foreground run did not advertise extension")
	}
	if err := execute(runCtx); err != nil {
		t.Fatal(err)
	}
	if !sawRun.Load() {
		t.Fatal("extension executor did not run")
	}
	if value := callAuthErr.Load(); value != nil {
		t.Fatalf("extension call authorization: %v", value)
	}

	// Temporary, mock, proactive, subagent and cross-instance contexts are
	// hidden both by the host wrapper check and the request policy.
	for name, forbid := range map[string]func() context.Context{
		"proactive": func() context.Context {
			copyRun := run
			copyRun.Proactive = true
			return WithRunContext(ctx, copyRun)
		},
		"temporary": func() context.Context {
			copyRun := run
			copyRun.TempChat = &TempChat{}
			return WithRunContext(ctx, copyRun)
		},
		"mock": func() context.Context {
			copyRun := run
			copyRun.Mock = true
			return WithRunContext(ctx, copyRun)
		},
		"wrong instance": func() context.Context {
			copyRun := run
			copyRun.InstanceID = "other-instance"
			return WithRunContext(ctx, copyRun)
		},
		"subagent": func() context.Context {
			return context.WithValue(runCtx, subagentCatalogKey{}, true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			forbiddenCtx := forbid()
			if _, raw := e.requestRegistry().Snapshot(forbiddenCtx, nil); raw.Has("ext_echo") {
				t.Fatal("raw snapshot advertised in forbidden context")
			}
			if _, ok := e.ExtensionHost().Resolve(forbiddenCtx); ok {
				t.Fatal("resolved forbidden context")
			}
			if name == "subagent" {
				// dialogueTools builds the main-agent catalog and resets the
				// subagent marker; childTools is the subagent catalog path.
				return
			}
			if visible(forbiddenCtx, "ext_echo") {
				t.Fatal("advertised in forbidden context")
			}
			if err := execute(forbiddenCtx); !errors.Is(err, toolruntime.ErrUnavailable) {
				t.Fatalf("executed in forbidden context: %v", err)
			}
		})
	}
	childRequest, _ := e.childTools(WithRunContext(ctx, run), e.requestRegistry(), []string{"ext_echo"}, true)
	if childRequest.snapshot.Has("ext_echo") {
		t.Fatal("extension advertised to child even when explicitly requested")
	}

	// Adapter grant and the instance DISABLED_TOOLS switch independently gate
	// visibility/execution. Management sees the registration either way.
	adapterAllowed.Store(false)
	if visible(runCtx, "ext_echo") || execute(runCtx) == nil {
		t.Fatal("adapter denial did not hide extension")
	}
	if !e.HasManagedTool("ext_echo") {
		t.Fatal("adapter denial removed management entry")
	}
	adapterAllowed.Store(true)
	disabled, _ := json.Marshal([]string{"ext_echo"})
	if err := config.Update(DisabledToolsKey, string(disabled), false); err != nil {
		t.Fatal(err)
	}
	if visible(runCtx, "ext_echo") || execute(runCtx) == nil {
		t.Fatal("disabled switch did not hide extension")
	}
	var managed *ManagedTool
	for _, entry := range e.ManagedTools() {
		if entry.Name == "ext_echo" {
			copyEntry := entry
			managed = &copyEntry
		}
	}
	if managed == nil || !managed.Available || managed.Description != "extension ext_echo" || managed.SubagentOnly {
		t.Fatalf("management projection: %+v", managed)
	}
	if err := config.Update(DisabledToolsKey, "[]", false); err != nil {
		t.Fatal(err)
	}
	if !visible(runCtx, "ext_echo") || execute(runCtx) != nil {
		t.Fatal("re-enabled extension did not recover without re-registration")
	}

	// Changing run authority after the request snapshot never reuses its grant.
	request, _ := e.dialogueTools(runCtx, e.requestRegistry())
	invocation, ok := request.bind(ToolCall{ID: "changed", Type: "function", Function: ToolCallFunction{Name: "ext_echo", Arguments: `{}`}})
	if !ok {
		t.Fatal("missing extension invocation")
	}
	changed := run
	changed.ActorUserID = "other-actor"
	if _, err := invocation.Execute(WithRunContext(ctx, changed)); !errors.Is(err, toolruntime.ErrUnavailable) {
		t.Fatalf("changed authority executed: %v", err)
	}
	// Cancellation and an unavailable scope config also fail closed.
	canceled, cancel := context.WithCancel(runCtx)
	cancel()
	if visible(canceled, "ext_echo") {
		t.Fatal("canceled request advertised extension")
	}
	if err := config.Update(DisabledToolsKey, "{broken", false); err != nil {
		t.Fatal(err)
	}
	if visible(runCtx, "ext_echo") {
		t.Fatal("broken switch config advertised extension")
	}
}

func TestExtensionHostDialogueAndLifecycleRuns(t *testing.T) {
	e, ctx, _ := historyEngine(t)
	e.InstanceID = extensionTestInstance
	e.MaxIterations = 2
	if err := e.InstallTools([]ToolExecutor{newToggleTool("send_message")}, nil); err != nil {
		t.Fatal(err)
	}
	run := mustRun(ctx)
	run.InstanceID = extensionTestInstance
	run.SessionID = "fixture-session"

	var lifecycleMu sync.Mutex
	var live []toolruntime.Handle
	manager := pluginlife.New(t.Context(), nil)
	t.Cleanup(func() { _ = manager.Close() })
	definition := pluginlife.Definition{
		ID: "fixture_extension", Version: "1", Source: pluginlife.Local,
		Activate: func(activateCtx context.Context, generation *pluginlife.Run) error {
			owner := toolruntime.ExtensionOwner{Instance: extensionTestInstance, ID: "fixture_extension", Generation: generation.Generation}
			group, err := e.ExtensionHost().Prepare(owner, extensionBlueprintTool("ext_echo", func(ctx context.Context, _ core.ToolCall) (core.ToolExecutionResult, error) {
				if value, ok := ctx.Value(extensionTestInstance).(string); ok && value != "" {
					t.Error("extension inherited foreign context value")
				}
				runValue, ok := RunContextFromContext(ctx)
				if !ok || runValue.SessionID != run.SessionID || runValue.InstanceID != extensionTestInstance {
					t.Error("extension executor lacked foreground run")
				}
				return core.ToolExecutionResult{Content: "extension-result"}, nil
			}, nil))
			if err != nil {
				return err
			}
			handle := group.Handle("ext_echo")
			if err := generation.Own(func() error {
				handle.Dispose()
				return nil
			}); err != nil {
				return err
			}
			var previous []toolruntime.Handle
			if generation != nil {
				lifecycleMu.Lock()
				if len(live) == 1 {
					previous = slices.Clone(live)
				}
				lifecycleMu.Unlock()
			}
			return generation.Stage(func(publishCtx context.Context, prior *pluginlife.Run) error {
				if prior == nil {
					previous = nil
				}
				return group.Publish(publishCtx, previous, func() {
					lifecycleMu.Lock()
					live = []toolruntime.Handle{handle}
					lifecycleMu.Unlock()
				})
			}, nil)
		},
	}
	if err := manager.Register(t.Context(), definition, true); err != nil {
		t.Fatal(err)
	}
	status, ok := manager.Status("fixture_extension")
	if !ok || !status.Enabled || status.State != pluginlife.Active || status.Generation == 0 {
		t.Fatalf("extension did not activate: %+v", status)
	}
	firstGeneration := status.Generation
	_, snapshot := e.requestRegistry().Snapshot(WithRunContext(t.Context(), run), nil)
	if !snapshot.Has("ext_echo") {
		t.Fatal("lifecycle extension not visible")
	}
	oldRequest, _ := e.dialogueTools(WithRunContext(t.Context(), run), e.requestRegistry())
	oldInvocation, ok := oldRequest.bind(ToolCall{ID: "old", Type: "function", Function: ToolCallFunction{Name: "ext_echo", Arguments: `{}`}})
	if !ok {
		t.Fatal("stale lifecycle invocation missing")
	}

	// A candidate generation colliding with an existing normal extension fails
	// at commit without replacing or removing the published tool.
	occupied, err := e.ExtensionHost().Prepare(toolruntime.ExtensionOwner{Instance: extensionTestInstance, ID: "occupied", Generation: 1},
		extensionBlueprintTool("occupied_name", nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	occupiedHandle := occupied.Handle("occupied_name")
	if err := occupied.Publish(t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
	conflict := pluginlife.Definition{
		ID: "conflicting_extension", Version: "1", Source: pluginlife.Local,
		Activate: func(activateCtx context.Context, run *pluginlife.Run) error {
			group, err := e.ExtensionHost().Prepare(toolruntime.ExtensionOwner{Instance: extensionTestInstance, ID: "conflicting_extension", Generation: run.Generation},
				extensionBlueprintTool("occupied_name", nil, nil))
			if err != nil {
				return err
			}
			handle := group.Handle("occupied_name")
			if err := run.Own(func() error { handle.Dispose(); return nil }); err != nil {
				return err
			}
			return run.Stage(func(publishCtx context.Context, prior *pluginlife.Run) error {
				return group.Publish(publishCtx, nil, nil)
			}, nil)
		},
	}
	if err := manager.Register(t.Context(), conflict, true); err == nil {
		t.Fatal("conflicting extension candidate published")
	}
	occupiedCtx, occupiedSnapshot := e.requestRegistry().Snapshot(WithRunContext(t.Context(), run), nil)
	if !occupiedSnapshot.Has("occupied_name") || !occupiedSnapshot.Has("ext_echo") {
		t.Fatal("failed conflict candidate disturbed existing extensions")
	}
	occupiedInvocation, ok := occupiedSnapshot.Bind(core.ToolCall{ID: "occupied", Type: "function", Function: core.ToolCallFunction{Name: "occupied_name", Arguments: `{}`}})
	if !ok {
		t.Fatal("occupied extension missing after conflict")
	}
	if _, err := occupiedInvocation.Execute(occupiedCtx); err != nil {
		t.Fatalf("occupied extension broke after conflict: %v", err)
	}
	occupiedHandle.Dispose()

	// A prepared but aborted candidate leaves the current generation and its
	// tools untouched.
	candidate, err := manager.Prepare(t.Context(), "fixture_extension", firstGeneration)
	if err != nil {
		t.Fatal(err)
	}
	if err := candidate.Abort(); err != nil {
		t.Fatal(err)
	}
	if _, snapshot := e.requestRegistry().Snapshot(WithRunContext(t.Context(), run), nil); !snapshot.Has("ext_echo") {
		t.Fatal("aborted candidate disturbed active extension")
	}

	// A real Run replacement revokes the previous snapshot atomically.
	candidate, err = manager.Prepare(t.Context(), "fixture_extension", firstGeneration)
	if err != nil {
		t.Fatal(err)
	}
	if err := candidate.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	status, _ = manager.Status("fixture_extension")
	if status.Generation <= firstGeneration || status.State != pluginlife.Active {
		t.Fatalf("replacement generation: %+v", status)
	}
	if _, err := oldInvocation.Execute(oldRequest.ctx); !errors.Is(err, toolruntime.ErrUnavailable) {
		t.Fatalf("old lifecycle snapshot survived replacement: %v", err)
	}
	if oldRequest.snapshot.Available(WithRunContext(t.Context(), run), "ext_echo") {
		t.Fatal("old snapshot reported replacement extension available")
	}

	// The replacement is the actual tool advertised to and executed by a full
	// dialogue turn.
	var rounds atomic.Int32
	e.Provider = injectionProvider(func(_ context.Context, req core.ChatRequest) (*core.ChatResponse, error) {
		switch rounds.Add(1) {
		case 1:
			if !slices.ContainsFunc(req.Tools, func(tool core.Tool) bool { return tool.Name == "ext_echo" }) {
				t.Error("extension tool missing from model catalog")
			}
			return toolCallResponse("ext-call", "ext_echo", `{}`), nil
		case 2:
			last := req.Messages[len(req.Messages)-1]
			if last.Role != core.RoleTool || last.ToolCallID != "ext-call" || !strings.Contains(fmt.Sprint(last.Content), "extension-result") {
				t.Errorf("extension result not returned to model: %+v", last)
			}
			return textResponse("done"), nil
		default:
			return nil, errors.New("unexpected extra model round")
		}
	})
	result := e.RunMessagesWithContext([]ChatMessage{{Role: "user", Content: "fixture input"}}, run)
	if result.Error != nil || result.Content != "done" || rounds.Load() != 2 {
		t.Fatalf("extension dialogue: %+v rounds=%d", result, rounds.Load())
	}

	// Disabling the owning Run revokes the active generation and registry
	// entry; no unrelated host tool is disturbed.
	if err := manager.Disable("fixture_extension"); err != nil {
		t.Fatal(err)
	}
	if _, snapshot := e.requestRegistry().Snapshot(WithRunContext(t.Context(), run), nil); snapshot.Has("ext_echo") || !snapshot.Has("send_message") {
		t.Fatalf("disable left extension or removed host tool: %v", snapshot.Tools())
	}
	request, _ := e.dialogueTools(WithRunContext(t.Context(), run), e.requestRegistry())
	if request.snapshot.Has("ext_echo") || !request.snapshot.Has("send_message") {
		t.Fatal("disabled extension still advertised")
	}
	if e.HasManagedTool("ext_echo") {
		t.Fatal("disabled extension still managed")
	}

	// Re-enabling creates a fresh generation in the same shared visible name.
	if err := manager.Enable(t.Context(), "fixture_extension"); err != nil {
		t.Fatal(err)
	}
	_, snapshot = e.requestRegistry().Snapshot(WithRunContext(t.Context(), run), nil)
	if !snapshot.Has("ext_echo") {
		t.Fatal("re-enabled extension missing")
	}
	request, _ = e.dialogueTools(WithRunContext(t.Context(), run), e.requestRegistry())
	invocation, ok := request.bind(ToolCall{ID: "fresh", Type: "function", Function: ToolCallFunction{Name: "ext_echo", Arguments: `{}`}})
	if !ok {
		t.Fatal("re-enabled invocation missing")
	}
	if result, err := invocation.Execute(request.ctx); err != nil || result.Content != "extension-result" {
		t.Fatalf("re-enabled extension execution: %+v %v", result, err)
	}
}

func newExtensionHostEngine(t *testing.T) (*Engine, *instanceconfig.Store, context.Context, RunContext) {
	t.Helper()
	config, err := instanceconfig.Open(filepath.Join(t.TempDir(), "fixture.env"), false)
	if err != nil {
		t.Fatal(err)
	}
	scope := runtimescope.New(config, nil, nil)
	t.Cleanup(scope.Cancel)
	scope.SetInstanceID(extensionTestInstance)
	e := &Engine{InstanceID: extensionTestInstance, Scope: scope}
	if err := e.InstallTools(nil, nil); err != nil {
		t.Fatal(err)
	}
	run := RunContext{InstanceID: extensionTestInstance, SessionID: "fixture-session", ActorPlatform: "fixture", ActorUserID: "fixture-actor"}
	return e, config, WithRunContext(t.Context(), run), run
}

func TestExtensionHostRevalidatesAfterBlockingGrant(t *testing.T) {
	t.Run("execute", func(t *testing.T) {
		e, config, runCtx, _ := newExtensionHostEngine(t)
		started, release := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		reg := extensionBlueprintTool("probe_exec", func(context.Context, core.ToolCall) (core.ToolExecutionResult, error) {
			t.Error("executor entered after instance switch disabled")
			return core.ToolExecutionResult{}, nil
		}, func(context.Context) error {
			if calls.Add(1) == 2 {
				close(started)
				<-release
			}
			return nil
		})
		group, err := e.PrepareExtension(extensionBlueprintOwner("probe_ext", 1), reg)
		if err != nil {
			t.Fatal(err)
		}
		if err := group.Publish(runCtx, nil, nil); err != nil {
			t.Fatal(err)
		}
		request, _ := e.dialogueTools(runCtx, e.requestRegistry())
		invocation, ok := request.bind(ToolCall{ID: "probe-call", Type: "function", Function: ToolCallFunction{Name: "probe_exec", Arguments: `{}`}})
		if !ok {
			t.Fatal("extension not advertised")
		}
		done := make(chan error, 1)
		go func() {
			_, err := invocation.Execute(request.ctx)
			done <- err
		}()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("grant did not reach blocking call")
		}
		if err := config.Update(DisabledToolsKey, `["probe_exec"]`, false); err != nil {
			t.Fatal(err)
		}
		close(release)
		if err := <-done; err == nil {
			t.Fatal("disabled tool admitted after grant resumed")
		}
	})

	t.Run("CheckExtensionCall", func(t *testing.T) {
		e, config, runCtx, _ := newExtensionHostEngine(t)
		started, release := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		var handle toolruntime.Handle
		callResult := make(chan error, 1)
		reg := extensionBlueprintTool("probe_check", func(ctx context.Context, _ core.ToolCall) (core.ToolExecutionResult, error) {
			callResult <- handle.CheckExtensionCall(ctx)
			return core.ToolExecutionResult{Content: "done"}, nil
		}, func(context.Context) error {
			if calls.Add(1) == 3 {
				close(started)
				<-release
			}
			return nil
		})
		group, err := e.PrepareExtension(extensionBlueprintOwner("probe_ext", 1), reg)
		if err != nil {
			t.Fatal(err)
		}
		handle = group.Handle("probe_check")
		if err := group.Publish(runCtx, nil, nil); err != nil {
			t.Fatal(err)
		}
		request, _ := e.dialogueTools(runCtx, e.requestRegistry())
		invocation, ok := request.bind(ToolCall{ID: "check-call", Type: "function", Function: ToolCallFunction{Name: "probe_check", Arguments: `{}`}})
		if !ok {
			t.Fatal("extension not advertised")
		}
		done := make(chan error, 1)
		go func() {
			_, err := invocation.Execute(request.ctx)
			done <- err
		}()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("grant did not reach blocking CheckExtensionCall")
		}
		if err := config.Update(DisabledToolsKey, `["probe_check"]`, false); err != nil {
			t.Fatal(err)
		}
		close(release)
		if err := <-callResult; !errors.Is(err, toolruntime.ErrUnavailable) {
			t.Fatalf("CheckExtensionCall admitted after grant resumed: %v", err)
		}
		if err := <-done; err != nil {
			t.Fatalf("execution failed unexpectedly: %v", err)
		}
	})
}

func TestExtensionHostWholeGroupReplacement(t *testing.T) {
	e, _, runCtx, _ := newExtensionHostEngine(t)
	old, err := e.PrepareExtension(extensionBlueprintOwner("hosted", 1),
		extensionBlueprintTool("left_tool", nil, nil), extensionBlueprintTool("right_tool", nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Publish(runCtx, nil, nil); err != nil {
		t.Fatal(err)
	}
	partial, err := e.PrepareExtension(extensionBlueprintOwner("hosted", 2), extensionBlueprintTool("left_tool", nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := partial.Publish(runCtx, []toolruntime.Handle{old.Handle("left_tool")}, nil); !errors.Is(err, toolruntime.ErrConflict) {
		t.Fatalf("partial extension replacement accepted: %v", err)
	}
	request, _ := e.dialogueTools(runCtx, e.requestRegistry())
	for _, name := range []string{"left_tool", "right_tool"} {
		if !request.snapshot.Available(request.ctx, name) {
			t.Fatalf("failed partial replacement disturbed %s", name)
		}
	}
	next, err := e.PrepareExtension(extensionBlueprintOwner("hosted", 2), extensionBlueprintTool("left_tool", nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := next.Publish(runCtx, []toolruntime.Handle{old.Handle("left_tool"), old.Handle("right_tool")}, nil); err != nil {
		t.Fatal(err)
	}
	request, _ = e.dialogueTools(runCtx, e.requestRegistry())
	if request.snapshot.Has("right_tool") || !request.snapshot.Has("left_tool") {
		t.Fatalf("replacement left mixed generations: %v", request.snapshot.Tools())
	}
	if request.snapshot.Available(request.ctx, "left_tool") == false {
		t.Fatal("replacement left tool unavailable")
	}
}

func TestExtensionHostModelVisibilityFilter(t *testing.T) {
	e, _, runCtx, run := newExtensionHostEngine(t)
	var catalogVisible atomic.Bool
	catalogVisible.Store(true)
	reg := extensionBlueprintTool("filtered_tool", nil, func(context.Context) error {
		return toolruntime.ErrUnavailable
	})
	reg.ModelVisible = func(context.Context) bool { return catalogVisible.Load() }
	group, err := e.PrepareExtension(extensionBlueprintOwner("filtered", 1), reg)
	if err != nil {
		t.Fatal(err)
	}
	if err := group.Publish(runCtx, nil, nil); err != nil {
		t.Fatal(err)
	}

	// A provided visibility filter is independent from execution authorization:
	// the tool stays in the model catalog and binds, then execution is denied by
	// the adapter Check.
	rawCtx, raw := e.requestRegistry().Snapshot(runCtx, nil)
	if !raw.Has("filtered_tool") {
		t.Fatal("visibility filter did not keep tool visible")
	}
	invocation, ok := raw.Bind(core.ToolCall{ID: "filtered", Function: core.ToolCallFunction{Name: "filtered_tool"}})
	if !ok {
		t.Fatal("visible filtered tool not bindable")
	}
	if _, err := invocation.Execute(rawCtx); !errors.Is(err, toolruntime.ErrUnavailable) {
		t.Fatalf("execution authorization not enforced: %v", err)
	}
	request, tools := e.dialogueTools(runCtx, e.requestRegistry())
	if !slices.ContainsFunc(tools, func(tool core.Tool) bool { return tool.Name == "filtered_tool" }) {
		t.Fatal("filtered tool missing from model catalog")
	}
	if request.snapshot.Available(request.ctx, "filtered_tool") {
		t.Fatal("unavailable filtered tool reported available")
	}

	// Hiding through the filter removes the tool from the catalog and rejects
	// binding by guessed name, while management still lists it.
	catalogVisible.Store(false)
	_, raw = e.requestRegistry().Snapshot(runCtx, nil)
	if raw.Has("filtered_tool") {
		t.Fatal("hidden tool stayed in raw catalog")
	}
	if _, ok := raw.Bind(core.ToolCall{ID: "guess", Function: core.ToolCallFunction{Name: "filtered_tool"}}); ok {
		t.Fatal("hidden tool bound by guessed name")
	}
	_, tools = e.dialogueTools(runCtx, e.requestRegistry())
	if slices.ContainsFunc(tools, func(tool core.Tool) bool { return tool.Name == "filtered_tool" }) {
		t.Fatal("hidden tool advertised to model")
	}
	if !e.HasManagedTool("filtered_tool") {
		t.Fatal("visibility filter removed management entry")
	}

	// Foreground policy still applies to the visibility filter.
	catalogVisible.Store(true)
	mock := run
	mock.Mock = true
	_, raw = e.requestRegistry().Snapshot(WithRunContext(t.Context(), mock), nil)
	if raw.Has("filtered_tool") {
		t.Fatal("filtered tool visible in mock context")
	}
}

func TestExtensionHostReservedBusinessTools(t *testing.T) {
	e, _, _, _ := newExtensionHostEngine(t)
	names := []string{
		"actionscat", "actionscat_run_action", "balance_query", "ban_user",
		"create_scheduled_task", "execute_command", "get_frostagent_info",
		"ignore_enforce_sticker", "import_received_file", "inspect_message_image",
		"load_skill", "mcp", "memory", "override_frostagent_config", "plugin",
		"qq", "qq_extend_messages", "read_skill_resource", "read_tool_history",
		"run_skill", "sandbox_read_file", "sandbox_write_file",
		"search_chat_history", "search_memory", "send_message", "send_rich_image",
		"send_sticker", "stay_silent", "steal_sticker", "time_sleep", "use_subagent",
	}
	for _, name := range names {
		if _, err := e.ExtensionHost().Prepare(extensionBlueprintOwner("reserved", 1), extensionBlueprintTool(name, nil, nil)); !errors.Is(err, toolruntime.ErrInvalid) {
			t.Errorf("host-reserved name %q accepted: %v", name, err)
		}
	}
	// The raw registry exposed to host assembly keeps the same reservation
	// policy even when no host tool has been activated.
	registry := e.requestRegistry()
	for _, name := range []string{"send_message", "actionscat_run_action"} {
		if _, err := registry.PrepareExtension(extensionBlueprintOwner("reserved", 1), extensionBlueprintTool(name, nil, nil)); !errors.Is(err, toolruntime.ErrInvalid) {
			t.Errorf("raw registry accepted host-reserved name %q: %v", name, err)
		}
	}
	if _, err := e.ExtensionHost().Prepare(extensionBlueprintOwner("allowed", 1), extensionBlueprintTool("extension_ok", nil, nil)); err != nil {
		t.Fatalf("ordinary extension name rejected: %v", err)
	}
}

func TestExtensionHostRawRegistryInstanceBinding(t *testing.T) {
	e, _, _, _ := newExtensionHostEngine(t)
	registry := e.requestRegistry()
	if _, err := registry.PrepareExtension(toolruntime.ExtensionOwner{Instance: "other-instance", ID: "hosted", Generation: 1},
		extensionBlueprintTool("remote_tool", nil, nil)); !errors.Is(err, toolruntime.ErrInvalid) {
		t.Fatalf("raw registry accepted foreign instance owner: %v", err)
	}
	if err := registry.BindInstance("other-instance"); !errors.Is(err, toolruntime.ErrConflict) {
		t.Fatalf("raw registry rebound to another instance: %v", err)
	}
	group, err := registry.PrepareExtension(extensionBlueprintOwner("hosted", 1), extensionBlueprintTool("local_tool", nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := group.Publish(t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestExtensionHostRawEntryRevalidatesAfterBlockingGrant(t *testing.T) {
	t.Run("execute", func(t *testing.T) {
		e, config, runCtx, _ := newExtensionHostEngine(t)
		registry := e.requestRegistry()
		started, release := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		reg := extensionBlueprintTool("raw_exec", func(context.Context, core.ToolCall) (core.ToolExecutionResult, error) {
			t.Error("raw executor entered after instance switch disabled")
			return core.ToolExecutionResult{}, nil
		}, func(context.Context) error {
			if calls.Add(1) == 2 {
				close(started)
				<-release
			}
			return nil
		})
		group, err := registry.PrepareExtension(extensionBlueprintOwner("raw_probe", 1), reg)
		if err != nil {
			t.Fatal(err)
		}
		if err := group.Publish(runCtx, nil, nil); err != nil {
			t.Fatal(err)
		}
		request, _ := e.dialogueTools(runCtx, registry)
		invocation, ok := request.bind(ToolCall{ID: "raw-exec", Type: "function", Function: ToolCallFunction{Name: "raw_exec", Arguments: `{}`}})
		if !ok {
			t.Fatal("raw extension not advertised")
		}
		done := make(chan error, 1)
		go func() {
			_, err := invocation.Execute(request.ctx)
			done <- err
		}()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("raw grant did not reach blocking call")
		}
		if err := config.Update(DisabledToolsKey, `["raw_exec"]`, false); err != nil {
			t.Fatal(err)
		}
		close(release)
		if err := <-done; err == nil {
			t.Fatal("disabled raw tool admitted after grant resumed")
		}
	})

	t.Run("CheckExtensionCall", func(t *testing.T) {
		e, config, runCtx, _ := newExtensionHostEngine(t)
		registry := e.requestRegistry()
		started, release := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		var handle toolruntime.Handle
		callResult := make(chan error, 1)
		reg := extensionBlueprintTool("raw_check", func(ctx context.Context, _ core.ToolCall) (core.ToolExecutionResult, error) {
			callResult <- handle.CheckExtensionCall(ctx)
			return core.ToolExecutionResult{Content: "done"}, nil
		}, func(context.Context) error {
			if calls.Add(1) == 3 {
				close(started)
				<-release
			}
			return nil
		})
		group, err := registry.PrepareExtension(extensionBlueprintOwner("raw_probe", 1), reg)
		if err != nil {
			t.Fatal(err)
		}
		handle = group.Handle("raw_check")
		if err := group.Publish(runCtx, nil, nil); err != nil {
			t.Fatal(err)
		}
		request, _ := e.dialogueTools(runCtx, registry)
		invocation, ok := request.bind(ToolCall{ID: "raw-check", Type: "function", Function: ToolCallFunction{Name: "raw_check", Arguments: `{}`}})
		if !ok {
			t.Fatal("raw extension not advertised")
		}
		done := make(chan error, 1)
		go func() {
			_, err := invocation.Execute(request.ctx)
			done <- err
		}()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("raw grant did not reach blocking CheckExtensionCall")
		}
		if err := config.Update(DisabledToolsKey, `["raw_check"]`, false); err != nil {
			t.Fatal(err)
		}
		close(release)
		if err := <-callResult; !errors.Is(err, toolruntime.ErrUnavailable) {
			t.Fatalf("raw CheckExtensionCall admitted after grant resumed: %v", err)
		}
		if err := <-done; err != nil {
			t.Fatalf("raw execution failed unexpectedly: %v", err)
		}
	})
}

func TestExtensionHostRawEntryRejectsForeignForeground(t *testing.T) {
	e, _, runCtx, run := newExtensionHostEngine(t)
	registry := e.requestRegistry()
	explicit := extensionBlueprintTool("raw_explicit", nil, nil)
	explicit.ModelVisible = func(context.Context) bool { return true }
	group, err := registry.PrepareExtension(extensionBlueprintOwner("raw_foreground", 1),
		extensionBlueprintTool("raw_ordinary", nil, nil), explicit)
	if err != nil {
		t.Fatal(err)
	}
	if err := group.Publish(runCtx, nil, nil); err != nil {
		t.Fatal(err)
	}

	foreignRun := run
	foreignRun.InstanceID = "other-instance"
	foreignCtx := WithRunContext(t.Context(), foreignRun)
	_, rawSnapshot := registry.Snapshot(foreignCtx, nil)
	if rawSnapshot.Has("raw_ordinary") || rawSnapshot.Has("raw_explicit") {
		t.Fatalf("foreign request discovered raw extension: %v", rawSnapshot.Tools())
	}
	if _, ok := rawSnapshot.Bind(core.ToolCall{ID: "foreign", Function: core.ToolCallFunction{Name: "raw_ordinary"}}); ok {
		t.Fatal("foreign request bound raw extension by name")
	}
	request, tools := e.dialogueTools(foreignCtx, registry)
	if request.snapshot.Has("raw_ordinary") || request.snapshot.Has("raw_explicit") || len(tools) != 0 {
		t.Fatalf("foreign dialogue catalog exposed raw extension: %v", tools)
	}
	if _, ok := request.bind(ToolCall{ID: "foreign-dialogue", Function: ToolCallFunction{Name: "raw_ordinary"}}); ok {
		t.Fatal("foreign dialogue request bound raw extension")
	}

	// The same entry remains available to the owning instance foreground run.
	request, _ = e.dialogueTools(runCtx, registry)
	for _, name := range []string{"raw_ordinary", "raw_explicit"} {
		invocation, ok := request.bind(ToolCall{ID: "local-" + name, Function: ToolCallFunction{Name: name}})
		if !ok {
			t.Fatalf("owning instance missing raw extension %s", name)
		}
		if _, err := invocation.Execute(request.ctx); err != nil {
			t.Fatalf("owning instance raw extension %s failed: %v", name, err)
		}
	}
}

func TestExtensionHostExplicitVisibilityStaysVisibleWhenDisabled(t *testing.T) {
	e, config, runCtx, run := newExtensionHostEngine(t)
	registry := e.requestRegistry()
	explicit := extensionBlueprintTool("ordinary_visible", nil, nil)
	explicit.ModelVisible = func(context.Context) bool { return true }
	explicitGroup, err := e.PrepareExtension(extensionBlueprintOwner("explicit_visible", 1), explicit)
	if err != nil {
		t.Fatal(err)
	}
	if err := explicitGroup.Publish(runCtx, nil, nil); err != nil {
		t.Fatal(err)
	}
	defaultGroup, err := e.PrepareExtension(extensionBlueprintOwner("default_visible", 1), extensionBlueprintTool("ordinary_default", nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := defaultGroup.Publish(runCtx, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := config.Update(DisabledToolsKey, `["ordinary_visible","ordinary_default"]`, false); err != nil {
		t.Fatal(err)
	}

	rawCtx, raw := registry.Snapshot(runCtx, nil)
	if !raw.Has("ordinary_visible") || raw.Has("ordinary_default") {
		t.Fatalf("raw catalog visibility wrong: %v", raw.Tools())
	}
	invocation, ok := raw.Bind(core.ToolCall{ID: "raw-visible", Function: core.ToolCallFunction{Name: "ordinary_visible"}})
	if !ok {
		t.Fatal("explicitly visible tool not bindable in raw catalog")
	}
	if _, err := invocation.Execute(rawCtx); !errors.Is(err, toolruntime.ErrUnavailable) {
		t.Fatalf("disabled explicitly visible tool executed: %v", err)
	}

	request, tools := e.dialogueTools(runCtx, registry)
	if !request.snapshot.Has("ordinary_visible") || request.snapshot.Has("ordinary_default") {
		t.Fatalf("dialogue catalog visibility wrong: %v", tools)
	}
	if !slices.ContainsFunc(tools, func(tool core.Tool) bool { return tool.Name == "ordinary_visible" }) ||
		slices.ContainsFunc(tools, func(tool core.Tool) bool { return tool.Name == "ordinary_default" }) {
		t.Fatalf("dialogue tools wrong: %v", tools)
	}
	invocation, ok = request.bind(ToolCall{ID: "dialogue-visible", Function: ToolCallFunction{Name: "ordinary_visible"}})
	if !ok {
		t.Fatal("explicitly visible tool not bindable in dialogue catalog")
	}
	if _, err := invocation.Execute(request.ctx); !errors.Is(err, toolruntime.ErrUnavailable) {
		t.Fatalf("disabled explicitly visible tool executed in dialogue: %v", err)
	}
	if !e.HasManagedTool("ordinary_visible") || !e.HasManagedTool("ordinary_default") {
		t.Fatal("disabled extensions lost management entries")
	}

	// Foreground request restrictions still hide explicitly visible tools.
	mock := run
	mock.Mock = true
	_, mockSnapshot := registry.Snapshot(WithRunContext(t.Context(), mock), nil)
	if mockSnapshot.Has("ordinary_visible") {
		t.Fatal("explicitly visible tool exposed in mock context")
	}
}
