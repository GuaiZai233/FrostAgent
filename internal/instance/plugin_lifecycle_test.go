//go:build plugins

package instance

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/managementauth"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/plugins"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/GuaiZai233/FrostAgent/internal/toolruntime"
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

func occupyPluginEcho(t *testing.T, rt *Runtime, id string) toolruntime.Handle {
	t.Helper()
	registry, _ := rt.Engine.PluginHost()
	name, err := toolruntime.PluginName(id, "echo")
	if err != nil {
		t.Fatal(err)
	}
	occupied, err := registry.Register(toolruntime.Registration{
		Owner: toolruntime.Owner{Source: toolruntime.Plugin, ID: id, Generation: 1},
		Tool: core.ToolBinding{
			Definition: core.Tool{Name: name, Parameters: map[string]any{"type": "object"}},
			Execute: func(context.Context, core.ToolCall) (core.ToolExecutionResult, error) {
				return core.ToolExecutionResult{}, nil
			},
		},
		Check: func(context.Context) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return occupied
}

type pauseOnPluginSave struct {
	storage.SQLConnection
	pause func()
}

func (s pauseOnPluginSave) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	s.pause()
	return s.SQLConnection.BeginTx(ctx, opts)
}

func TestPluginEnableDuringStoragePause(t *testing.T) {
	for _, phase := range []string{"already-paused", "before-reserve", "during-save"} {
		t.Run(phase, func(t *testing.T) {
			m := testManager(t)
			id := create(t, m, "pause-at-enable").ID
			if err := m.Enable(id, true); err != nil {
				t.Fatal(err)
			}
			rt := m.instances[id].runtime
			p := &rt.plugins
			a := pluginAdmin{t, m, id, plugins.Bundled}
			a.action("install")
			before := a.grant(plugins.Echo)
			pause := func() { rt.Engine.PauseOnStorageError(errors.New("fixture")) }
			var after plugins.Status
			switch phase {
			case "already-paused":
				pause()
				after = a.action("enable")
			case "before-reserve":
				// Model cancellation just after the host's scope check. The HTTP
				// request and scope still pass, but the graph cannot reserve a run.
				parent, cancel := context.WithCancel(t.Context())
				cancel()
				p.lifecycle = pluginlife.New(parent, nil)
				defer p.lifecycle.Close()
				p.db = &storage.DB{Backend: m.db.Backend, SQL: pauseOnPluginSave{m.db.SQL, func() {
					if _, ok := p.lifecycle.Status(a.id); ok || p.live[a.id] != nil {
						t.Fatal("empty preflight slot survived until save")
					}
				}}}
				if _, err := m.db.SQL.Exec(`CREATE TRIGGER reject_enable BEFORE UPDATE ON module_payloads BEGIN SELECT RAISE(ABORT, 'fixture'); END`); err != nil {
					t.Fatal(err)
				}
				a.do(map[string]any{"action": "enable"}, 500)
				if failed := a.do(nil, 200); failed.Enabled || failed.Revision != before.Revision || failed.Error == "" {
					t.Fatal("failed save changed approval or hid the error", failed)
				}
				if _, err := m.db.SQL.Exec(`DROP TRIGGER reject_enable`); err != nil {
					t.Fatal(err)
				}
				after = a.action("enable")
			case "during-save":
				// Only intercept the plugin approval transaction; the management
				// request remains live when PauseOnStorageError cancels the scope.
				p.db = &storage.DB{Backend: m.db.Backend, SQL: pauseOnPluginSave{m.db.SQL, func() {
					if state, _ := p.lifecycle.Status(a.id); state.State != pluginlife.Starting || p.live[a.id] == nil {
						t.Fatal("missing preflight at save", state)
					}
					pause()
				}}}
				after = a.action("enable")
			}
			if !after.Enabled || after.Active || after.Error != "" || after.Revision == before.Revision {
				t.Fatal("expected a saved but inactive approval", after)
			}
			if state, ok := p.lifecycle.Status(a.id); ok || p.live[a.id] != nil {
				t.Fatal("paused preflight was retained", state)
			}
			// The canceled run must have released the name on the old registry,
			// not just disappeared from the status response.
			occupied := occupyPluginEcho(t, rt, a.id)
			occupied.Dispose()
			if err := m.Restart(id); err != nil {
				t.Fatal(err)
			}
			if restored := a.do(nil, 200); !restored.Active || restored.Revision != after.Revision {
				t.Fatal("restart did not use the exact durable approval", restored)
			}
			a.checkDialogue("allowed", "fixture-echo", nil)
		})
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

func TestPluginFaultReleasesNamesBeforeConsumerDrain(t *testing.T) {
	for _, plugin := range []string{plugins.Sticker, plugins.Bundled} {
		t.Run(plugin, func(t *testing.T) {
			m := testManager(t)
			id := create(t, m, "fault-drain").ID
			if err := m.Enable(id, true); err != nil {
				t.Fatal(err)
			}
			rt := m.instances[id].runtime
			graph := rt.assembly.lifecycle
			admin := pluginAdmin{t, m, id, plugin}
			if plugin == plugins.Sticker {
				admin = enableStickerPlugin(t, m, id)
			} else {
				admin.action("install")
				admin.grant(plugins.Echo)
				admin.action("enable")
			}
			before := admin.do(nil, 200)
			blocked, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			d := pluginlife.Definition{ID: "slow-consumer", Version: "1", Source: pluginlife.Native, Requires: []pluginlife.Key{{Plugin: plugin, Name: "resources"}}, Activate: func(_ context.Context, r *pluginlife.Run) error {
				select {
				case <-release:
					return nil
				default:
				}
				return r.Own(func() error { close(blocked); <-release; close(finished); return nil })
			}}
			if err := graph.Register(t.Context(), d, true); err != nil {
				t.Fatal(err)
			}
			p := &rt.plugins
			p.mu.Lock()
			old := p.live[plugin]
			if h, ok := old.pluginRuntime.(*stickerHost); ok {
				h.deactivate()
			}
			old.run.Fail(pluginpoc.ErrRuntime)
			p.mu.Unlock()
			select {
			case <-blocked:
			case <-time.After(3 * time.Second):
				t.Fatal("consumer did not begin draining")
			}
			request := func(action, revision string) {
				body := fmt.Sprintf(`{"id":%q,"action":%q,"revision":%q,"confirm":true}`, plugin, action, revision)
				result := make(chan int, 1)
				go func() { result <- admin.post(managementauth.WithLocalAdmin(t.Context()), body, "").Code }()
				select {
				case code := <-result:
					if code != 200 {
						t.Fatalf("%s during cleanup returned %d", action, code)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("management waited on blocked callback")
				}
			}
			if plugin == plugins.Sticker {
				request("rollback", before.Revision)
			} else {
				request("disable", before.Revision)
				request("enable", admin.do(nil, 200).Revision)
			}
			unblock()
			<-finished
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			if plugin == plugins.Sticker {
				if after := admin.do(nil, 200); after.StickerMode != plugins.GoMode || after.Enabled {
					t.Fatal(after)
				}
				stickerDialogue(t, rt, stickerRun(id), "", "", true)
			} else {
				admin.checkDialogue("allowed", "fixture-echo", nil)
			}
		})
	}
}

func TestPluginRejectedStartupDoesNotBlockInstancePublication(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "startup-cleanup").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	item := m.instances[id]
	rt := item.runtime
	p := &rt.plugins
	entered, unblock, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer close(unblock)
	go func() {
		// StartBackground can be called under the outer instance operation lock.
		item.op.Lock()
		p.mu.Lock()
		p.failedStarts = append(p.failedStarts, func() error {
			close(entered)
			<-unblock
			return nil
		})
		p.unlockStarts(rt, nil)
		item.op.Unlock()
		close(returned)
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("startup cleanup was lost")
	}
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("startup cleanup held the instance operation lock")
	}
}

func TestPluginRejectedInitialPublicationCleansAfterUnlock(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "initial-publication").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	item := m.instances[id]
	rt := item.runtime
	p := &rt.plugins
	a := pluginAdmin{t, m, id, plugins.Bundled}
	a.action("install")
	before := a.grant(plugins.Echo)
	occupied := occupyPluginEcho(t, rt, a.id)
	entries, err := plugins.Read(t.Context(), m.db, id)
	if err != nil {
		t.Fatal(err)
	}
	checkRollback := func(wantConflict bool) {
		t.Helper()
		item.op.Lock()
		p.mu.Lock()
		err := p.change(t.Context(), rt, entries, plugins.Command{ID: a.id, Action: "enable", Revision: before.Revision})
		if err == nil || errors.Is(err, toolruntime.ErrConflict) != wantConflict || len(p.failedStarts) != 1 {
			p.unlockStarts(rt, item.op.Unlock)
			t.Fatal("expected one rejected candidate", err)
		}
		closeCandidate := p.failedStarts[0]
		disposed := false
		p.failedStarts[0] = func() error {
			if !item.op.TryLock() {
				t.Error("instance lock held during stop")
			} else {
				item.op.Unlock()
			}
			if !p.mu.TryLock() {
				t.Error("set lock held during stop")
			} else {
				p.mu.Unlock()
			}
			disposed = true
			return closeCandidate()
		}
		p.unlockStarts(rt, item.op.Unlock)
		if after := a.do(nil, 200); !disposed || after.Active || after.Enabled || after.Revision != before.Revision {
			t.Fatal(after, disposed)
		}
	}
	checkRollback(true)
	occupied.Dispose()
	if _, err := m.db.SQL.Exec(`CREATE TRIGGER reject_enable BEFORE UPDATE ON module_payloads BEGIN SELECT RAISE(ABORT, 'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	checkRollback(false)
	if _, err := m.db.SQL.Exec(`DROP TRIGGER reject_enable`); err != nil {
		t.Fatal(err)
	}
	a.action("enable")
	a.checkDialogue("allowed", "fixture-echo", nil)
}
