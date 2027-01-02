//go:build plugins

package instance

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/plugins"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
)

func TestPluginManagedWithoutEngine(t *testing.T) {
	type requestKey struct{}
	type turnKey struct{}
	var epoch uint64 = 7
	m := testManager(t)
	m.buildRuntime = managedRuntimeBuilder(func(b *runtimeBuild) error {
		b.managedPlugins = true
		scope := b.Scope
		b.assembly.foreground = func(ctx context.Context) (foregroundIdentity, bool) {
			// Legacy grants do not require an actor platform.
			turn, ok := ctx.Value(turnKey{}).(foregroundIdentity)
			return turn, ok && ctx.Value(requestKey{}) == scope && turn.epoch == epoch
		}
		return nil
	})
	id := create(t, m, "managed-tools").ID
	a := pluginAdmin{t, m, id, plugins.Local}
	a.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local-upgrade")}, http.StatusOK)
	a.grant(plugins.Echo, plugins.Count)
	if s := a.action("enable"); !s.Enabled || s.Active {
		t.Fatalf("passive runtime started the VM: %+v", s)
	}
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	if s := a.do(nil, http.StatusOK); rt.Engine != nil || !s.Active {
		t.Fatalf("expected an active approved VM without an agent: %+v", s)
	}
	const name = "plugin__localdemo__echo"
	request := func(instance, session, actor string) context.Context {
		ctx := context.WithValue(t.Context(), requestKey{}, rt.Scope)
		return context.WithValue(ctx, turnKey{}, foregroundIdentity{instance: instance, session: session, actor: actor, epoch: epoch, request: new(foregroundRequest)})
	}
	bind := func() (context.Context, *toolruntime.Invocation) {
		t.Helper()
		ctx, view := rt.assembly.tools.Snapshot(request(id, "allowed", "fixture-actor"), nil)
		inv, ok := view.Bind(adapterCall("test-call", name, `{"text":"from-guest"}`))
		if !ok {
			t.Fatal("approved tool missing from the foreground request")
		}
		return ctx, inv
	}
	check := func(want string) {
		t.Helper()
		ctx, inv := bind()
		if out, err := inv.Execute(ctx); err != nil || out.Content != want {
			t.Fatalf("managed tool: %+v, %v", out, err)
		}
	}
	for reason, denied := range map[string]context.Context{
		"anonymous":        t.Context(),
		"foreign instance": request("other", "allowed", "fixture-actor"),
		"outside grant":    request(id, "denied", "fixture-actor"),
		"missing actor":    request(id, "allowed", ""),
		"missing request": context.WithValue(request(id, "allowed", "fixture-actor"), turnKey{}, foregroundIdentity{
			instance: id, session: "allowed", actor: "fixture-actor", epoch: epoch,
		}),
	} {
		if _, view := rt.assembly.tools.Snapshot(denied, nil); view.Has(name) {
			t.Fatalf("%s received an approved tool", reason)
		}
	}
	ctx, before := bind()
	if _, _, _, ok := rt.assembly.resolveForeground(ctx); ok {
		t.Fatal("legacy identity without a platform granted ordinary extension access")
	}
	epoch++
	if _, err := before.Execute(ctx); !errors.Is(err, toolruntime.ErrUnavailable) {
		t.Fatalf("expired turn: %v", err)
	}
	ctx, before = bind()
	epoch++
	newTurn := foregroundIdentity{instance: id, session: "allowed", actor: "fixture-actor", epoch: epoch, request: new(foregroundRequest)}
	if out, err := before.Execute(context.WithValue(ctx, turnKey{}, newTurn)); !errors.Is(err, toolruntime.ErrUnavailable) || out.Content != "" {
		t.Errorf("previous invocation followed a new turn: %+v %v", out, err)
	}
	if status := a.do(nil, http.StatusOK); status.Count != 0 {
		t.Fatalf("previous turn committed a counter update: %+v", status)
	}
	check("from-guest #1")
	ctx, before = bind()
	if err := rt.Scope.Config.Update("DISABLED_TOOLS", `["plugin__localdemo__echo"]`, false); err != nil {
		t.Fatal(err)
	}
	if _, err := before.Execute(ctx); !errors.Is(err, toolruntime.ErrUnavailable) {
		t.Errorf("disabled legacy tool executed through a prior snapshot: %v", err)
	}
	checkDisabled := func() {
		t.Helper()
		if _, view := rt.assembly.tools.Snapshot(request(id, "allowed", "fixture-actor"), nil); view.Has(name) {
			t.Error("disabled legacy tool remained visible")
		}
		if s := a.do(nil, http.StatusOK); !s.Active || s.Count != 1 {
			t.Fatalf("tool switch stopped the VM or allowed a count commit: %+v", s)
		}
	}
	checkDisabled()
	if err := m.Restart(id); err != nil {
		t.Fatal(err)
	}
	rt = m.instances[id].runtime
	checkDisabled()
	if err := rt.Scope.Config.Update("DISABLED_TOOLS", `[]`, false); err != nil {
		t.Fatal(err)
	}
	ctx, before = bind()
	if s := a.do(map[string]any{"action": "reload", "confirm": true}, http.StatusOK); !s.Active {
		t.Fatal("reload lost the approved generation")
	}
	if _, err := before.Execute(ctx); !errors.Is(err, toolruntime.ErrUnavailable) {
		t.Fatalf("stale invocation after reload: %v", err)
	}
	check("from-guest #2")
	ctx, before = bind()
	if err := m.Restart(id); err != nil {
		t.Fatal(err)
	}
	rt = m.instances[id].runtime
	if rt.Engine != nil || !a.do(nil, http.StatusOK).Active {
		t.Fatal("restart lost the approved VM or constructed an agent")
	}
	if _, err := before.Execute(ctx); err == nil {
		t.Fatal("old request survived restart")
	}
	if _, view := rt.assembly.tools.Snapshot(ctx, nil); view.Has(name) {
		t.Fatal("previous runtime authorized the new generation")
	}
	check("from-guest #3")
	ctx, before = bind()
	a.action("disable")
	if _, err := before.Execute(ctx); !errors.Is(err, toolruntime.ErrUnavailable) {
		t.Fatalf("disabled invocation: %v", err)
	}
	a.action("enable")
	check("from-guest #4")
}

func TestPluginManagedWithoutStickerBackend(t *testing.T) {
	m := testManager(t)
	m.buildRuntime = managedRuntimeBuilder(func(b *runtimeBuild) error {
		b.managedPlugins = true
		return nil
	})
	id := create(t, m, "managed-no-sticker").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	bundled := pluginAdmin{t, m, id, plugins.Bundled}
	bundled.action("install")
	bundled.grant(plugins.Echo)
	if !bundled.action("enable").Active {
		t.Fatal("registration required a foreground caller")
	}
	a := pluginAdmin{t, m, id, plugins.Sticker}
	s := a.do(map[string]any{"action": "install", "version": "1.0.0"}, http.StatusOK)
	a.do(map[string]any{"action": "grant", "grants": s.Permissions, "sessions": []string{}, "allSessions": true, "confirm": true}, http.StatusOK)
	a.do(map[string]any{"action": "enable", "confirm": true}, http.StatusOK)
	check := func() {
		t.Helper()
		rt := m.instances[id].runtime
		if _, view := rt.assembly.tools.Snapshot(t.Context(), nil); rt.Engine != nil || !bundled.do(nil, http.StatusOK).Active || len(view.Tools()) != 0 {
			t.Fatal("missing sticker backend affected unrelated VM or exposed tools without a resolver")
		}
		s := a.do(nil, http.StatusOK)
		if s.Active || !s.Enabled || s.Error == "" || s.StickerMode != plugins.PluginMode {
			t.Fatalf("missing backend must not activate or roll back sticker: %+v", s)
		}
	}
	check()
	if err := m.Restart(id); err != nil {
		t.Fatal(err)
	}
	check()
	if s := a.do(map[string]any{"action": "rollback", "confirm": true}, http.StatusOK); s.Active || s.StickerMode != plugins.GoMode {
		t.Fatalf("explicit rollback did not persist: %+v", s)
	}
}
