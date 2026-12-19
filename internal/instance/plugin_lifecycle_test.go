//go:build plugins

package instance

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/plugins"
)

func TestPluginNativeConsumerTracksVerifiedTS(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "verified-service").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	graph := rt.assembly.lifecycle
	admin := pluginAdmin{t, m, id, plugins.Bundled}
	key := pluginlife.Key{Plugin: admin.id, Name: "resources"}
	native := pluginlife.Key{Plugin: "balance", Name: "configured"}
	var snapshot pluginlife.Service
	d := pluginlife.Definition{ID: "fixture-consumer", Version: "1", Source: pluginlife.Native, Requires: []pluginlife.Key{key, native}, Activate: func(_ context.Context, r *pluginlife.Run) error {
		snapshot = r.Service(key)
		if _, err := snapshot.Call(t.Context(), nil); err != nil {
			return err
		}
		if !r.Service(native).Available() {
			t.Error("native dependency unavailable")
		}
		return nil
	}}
	if err := graph.Register(t.Context(), d, true); err != nil {
		t.Fatal(err)
	}
	admin.action("install")
	admin.grant(plugins.Echo)
	if s, _ := graph.Status(admin.id); s.State != pluginlife.Disabled || s.Enabled {
		t.Fatal(s)
	}
	if s, _ := graph.Status(d.ID); s.State != pluginlife.Waiting || !s.Enabled {
		t.Fatal(s)
	}
	admin.action("enable")
	admin.checkDialogue("allowed", "fixture-echo", nil)
	if s, _ := graph.Status(d.ID); s.State != pluginlife.Active {
		t.Fatalf("consumer could not read newly enabled service: %+v", s)
	}
	old := snapshot
	before, _ := graph.Status(admin.id)
	if before.Generation != rt.plugins.live[admin.id].run.Generation || before.Source != pluginlife.Bundled {
		t.Fatal(before)
	}
	if value, err := old.Call(t.Context(), nil); err != nil || value.(*pluginpoc.Resources).Calls != 1 {
		t.Fatal(value, err)
	}
	if err := rt.reloadPlugin(t.Context(), admin.id); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Call(t.Context(), nil); !errors.Is(err, pluginlife.ErrRetired) {
		t.Fatal("old VM retained service", err)
	}
	if value, err := snapshot.Call(t.Context(), nil); err != nil || value.(*pluginpoc.Resources).Calls != 0 {
		t.Fatal(value, err)
	}
	if err := graph.Disable("balance"); err != nil {
		t.Fatal(err)
	}
	if snapshot.Available() || !admin.do(nil, 200).Active {
		t.Fatal("consumer retained authority or unrelated provider retired")
	}
	if err := graph.Enable(t.Context(), "balance"); err != nil || !snapshot.Available() {
		t.Fatal(err)
	}
	admin.action("disable")
	if snapshot.Available() {
		t.Fatal("TS revoke left resource service reachable")
	}
	if s, _ := graph.Status(d.ID); s.State != pluginlife.Waiting || !s.Enabled {
		t.Fatal(s)
	}
	admin.action("enable")
	if !snapshot.Available() {
		t.Fatal("consumer did not recover")
	}
	admin.action("uninstall")
	if _, ok := graph.Status(admin.id); ok || snapshot.Available() {
		t.Fatal("uninstalled plugin survived")
	}
}

func TestPluginFailedSaveNeverPublishesServices(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "approval-failure").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	graph := rt.assembly.lifecycle
	admin := pluginAdmin{t, m, id, plugins.Bundled}
	admin.action("install")
	admin.grant(plugins.Echo)
	key := pluginlife.Key{Plugin: admin.id, Name: "resources"}
	var starts atomic.Int32
	consumer := pluginlife.Definition{ID: "required", Version: "1", Source: pluginlife.Native, Requires: []pluginlife.Key{key}, Activate: func(context.Context, *pluginlife.Run) error { starts.Add(1); return nil }}
	if err := graph.Register(t.Context(), consumer, true); err != nil {
		t.Fatal(err)
	}
	// A later optional notification fences earlier ones on the same observer.
	barrier := pluginlife.Key{Plugin: "barrier", Name: "ready"}
	changes := make(chan pluginlife.Key, 8)
	observer := pluginlife.Definition{ID: "observer", Version: "1", Source: pluginlife.Native, Optional: []pluginlife.Key{key, barrier}, Activate: func(context.Context, *pluginlife.Run) error { return nil }, Changed: func(_ *pluginlife.Run, k pluginlife.Key, _ pluginlife.Service) { changes <- k }}
	if err := graph.Register(t.Context(), observer, true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.db.SQL.Exec(`CREATE TRIGGER reject_enable BEFORE UPDATE ON module_payloads BEGIN SELECT RAISE(ABORT, 'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	admin.do(map[string]any{"action": "enable"}, 500)
	if err := graph.Register(t.Context(), pluginlife.Definition{ID: barrier.Plugin, Version: "1", Source: pluginlife.Native, Activate: func(_ context.Context, r *pluginlife.Run) error {
		return r.Provide(barrier.Name, func(context.Context, any) (any, error) { return nil, nil })
	}}, true); err != nil {
		t.Fatal(err)
	}
	select {
	case k := <-changes:
		if k != barrier || starts.Load() != 0 {
			t.Fatalf("failed approval activated %d consumers, first change %v", starts.Load(), k)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("observer did not receive barrier")
	}
	if status, _ := graph.Status(consumer.ID); status.State != pluginlife.Waiting {
		t.Fatal(status)
	}
	if _, err := m.db.SQL.Exec(`DROP TRIGGER reject_enable`); err != nil {
		t.Fatal(err)
	}
	admin.action("enable")
	if starts.Load() != 1 {
		t.Fatal("missing durable activation", starts.Load())
	}
}
