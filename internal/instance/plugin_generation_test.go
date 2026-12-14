//go:build plugins

package instance

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/plugins"
)

func TestPluginGenerationIsolationAndRollback(t *testing.T) {
	m := testManager(t)
	createRuntime := func(label string) *Runtime {
		t.Helper()
		id := create(t, m, label).ID
		if err := m.Enable(id, true); err != nil {
			t.Fatal(err)
		}
		for _, plugin := range []string{plugins.Bundled, plugins.Local} {
			a := pluginAdmin{t, m, id, plugin}
			if plugin == plugins.Local {
				a.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local")}, 200)
			} else {
				a.action("install")
			}
			a.grant(plugins.Echo)
			a.action("enable")
		}
		enableStickerPlugin(t, m, id)
		return m.instances[id].runtime
	}
	r, other := createRuntime("reload"), createRuntime("isolated")
	id := r.Engine.InstanceID
	run := stickerRun(id)
	run.SessionID = "allowed"
	registry, _ := r.Engine.PluginHost()
	otherRegistry, _ := other.Engine.PluginHost()
	otherRun := run
	otherRun.InstanceID = other.Engine.InstanceID
	otherCtx, otherView := otherRegistry.Snapshot(llm.WithRunContext(t.Context(), otherRun), nil)
	for _, plugin := range []string{plugins.Bundled, plugins.Local, plugins.Sticker} {
		name := "plugin__" + plugin + "__echo"
		if plugin == plugins.Sticker {
			name = "send_sticker"
		}
		a := pluginAdmin{t, m, id, plugin}
		before := a.do(nil, 200)
		ctx, view := registry.Snapshot(llm.WithRunContext(t.Context(), run), nil)
		old, oldSticker := r.plugins.live[plugin], r.plugins.sticker
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		if r.reloadPlugin(canceled, plugin) == nil || !view.Available(ctx, name) {
			t.Fatal("canceled preparation changed authority", plugin)
		}
		cache := filepath.Join(m.dir(id), "plugins", plugin)
		if err := os.Remove(cache); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cache, []byte("broken cache"), 0600); err != nil {
			t.Fatal(err)
		}
		if r.reloadPlugin(t.Context(), plugin) == nil || !view.Available(ctx, name) || r.plugins.live[plugin] != old || r.plugins.sticker != oldSticker {
			t.Fatal("candidate failure retired active generation", plugin)
		}
		if err := os.Remove(cache); err != nil {
			t.Fatal(err)
		}
		reload := func() {
			if err := r.reloadPlugin(t.Context(), plugin); err != nil {
				t.Error(err)
			}
		}
		if plugin == plugins.Sticker {
			reload()
			if oldSticker.valid() || oldSticker.life.Err() == nil || oldSticker == r.plugins.sticker || oldSticker.commit(func() error { t.Error("retired collection commit"); return nil }) == nil {
				t.Fatal("old sticker retained authority")
			}
			if _, err := oldSticker.vm.Call(t.Context(), "policy", "{}", nil); err == nil {
				t.Fatal("retired sticker VM still runs")
			}
			oldSticker.close()
			stickerDialogue(t, r, run, "", "", true)
		} else {
			a.checkDialogue("allowed", "stale", reload)
			if old == r.plugins.live[plugin] || r.plugins.sticker != oldSticker {
				t.Fatal("replacement affected the wrong generation")
			}
			old.Close()
			a.checkDialogue("allowed", "fixture-echo", nil)
			a.checkDialogue("denied", "", nil)
		}
		if view.Available(ctx, name) || !otherView.Available(otherCtx, name) {
			t.Fatal("old snapshot crossed generation or instance", name)
		}
		after := a.do(nil, 200)
		if !after.Active || after.Error != "" || after.Revision != before.Revision || !slices.Equal(after.Audit, before.Audit) {
			t.Fatal("reload changed durable approval", after)
		}
	}
	a := pluginAdmin{t, m, id, plugins.Local}
	a.do(map[string]any{"action": "upgrade", "artifact": localArtifact(t, "local-upgrade")}, 200)
	if r.reloadPlugin(t.Context(), a.id) == nil {
		t.Fatal("upgrade inherited approval")
	}
	if err := m.Enable(id, false); err != nil {
		t.Fatal(err)
	}
	if r.reloadPlugin(t.Context(), plugins.Bundled) == nil || r.reloadPlugin(t.Context(), plugins.Sticker) == nil {
		t.Fatal("stopped runtime resurrected")
	}
}

// Hold the only SQL connection to pause the real entry after cache setup.
// Then hold the manager lock until preparation has consumed the old SQL view.
// No sleeps or instrumentation in compilation or publication are needed.
func TestPluginGenerationPreparationRace(t *testing.T) {
	for _, action := range []string{"count", "uninstall", "stop"} {
		t.Run(action, func(t *testing.T) {
			m := testManager(t)
			id := create(t, m, "pending").ID
			if err := m.Enable(id, true); err != nil {
				t.Fatal(err)
			}
			r := m.instances[id].runtime
			p := &r.plugins
			a := pluginAdmin{t, m, id, plugins.Local}
			a.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local-upgrade")}, 200)
			a.grant(plugins.Echo, plugins.Count)
			before := a.action("enable")
			if action == "stop" {
				a = enableStickerPlugin(t, m, id)
			}
			tx, err := m.db.SQL.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			finished := make(chan error, 1)
			go func() { finished <- r.reloadPlugin(t.Context(), a.id) }()
			waitForGeneration(t, func() bool {
				p.mu.Lock()
				defer p.mu.Unlock()
				return p.preparing[a.id] != nil
			})
			if err := r.reloadPlugin(t.Context(), a.id); err != plugins.ErrConflict {
				t.Fatal("concurrent duplicate candidate admitted", err)
			}
			if action == "stop" {
				p.stop()
				if err := <-finished; err == nil || p.sticker != nil {
					t.Fatal("pending reload survived stop", err)
				}
				return
			}
			func() {
				p.mu.Lock()
				defer p.mu.Unlock()
				generation := pluginGeneration.Load()
				if err := tx.Rollback(); err != nil {
					t.Fatal(err)
				}
				waitForGeneration(t, func() bool { return pluginGeneration.Load() > generation })
				if action == "count" {
					a.checkDialogue("allowed", "fixture-echo #1", nil)
					return
				}
				entries, err := plugins.Read(t.Context(), m.db, id)
				if err != nil {
					t.Fatal(err)
				}
				if err := p.change(t.Context(), r, entries, plugins.Command{ID: a.id, Action: action, Revision: before.Revision}); err != nil {
					t.Fatal(err)
				}
			}()
			err = <-finished
			if action == "count" {
				if err != nil {
					t.Fatal(err)
				}
				a.checkDialogue("allowed", "fixture-echo #2", nil)
				after := a.do(nil, 200)
				if after.Count != 2 || len(after.Audit) != len(before.Audit)+2 {
					t.Fatal("stale cursor lost count or audit", after)
				}
			} else {
				if err == nil || a.do(nil, 200).Installed {
					t.Fatal("reload reversed uninstall")
				}
				if _, err := os.Stat(filepath.Join(m.dir(id), "plugins", a.id)); !os.IsNotExist(err) {
					t.Fatal("late cache recreation", err)
				}
			}
		})
	}
}

func TestPluginGenerationStickerDelivery(t *testing.T) {
	for _, committed := range []bool{false, true} {
		t.Run(fmt.Sprintf("committed=%t", committed), func(t *testing.T) {
			m, e, run, key := stickerHistoryFixture(t)
			enableStickerPlugin(t, m, run.InstanceID)
			r := m.instances[run.InstanceID].runtime
			attempts, writes := 0, 0
			run.CheckedSendHook = func(_ string, check func() error) error {
				attempts++
				if !committed {
					if err := r.reloadPlugin(t.Context(), plugins.Sticker); err != nil {
						t.Error(err)
					}
				}
				if err := check(); err != nil {
					return err
				}
				writes++
				// A real write has crossed the adapter gate, but ACK is pending.
				return r.reloadPlugin(t.Context(), plugins.Sticker)
			}
			out := stickerDialogue(t, r, run, "send_sticker", `{"id":"`+key+`"}`, true)
			records, err := e.ToolHistory.Export(t.Context())
			if err != nil || attempts != 1 || (writes == 1) != committed || len(records) != 1 || records[0].State != "complete" || records[0].Restricted == committed || strings.Contains(out, "消息已发送") != committed || strings.Contains(records[0].ModelResultRaw, "消息已发送") != committed {
				t.Fatalf("attempts=%d writes=%d result=%q history=%+v err=%v", attempts, writes, out, records, err)
			}
		})
	}
}

func TestPluginGenerationConcurrentCatalog(t *testing.T) {
	m, e, run, _ := stickerHistoryFixture(t)
	a := enableStickerPlugin(t, m, run.InstanceID)
	r := m.instances[run.InstanceID].runtime
	started, finished := make(chan struct{}), make(chan error, 1)
	go func() {
		close(started)
		for range 5 {
			if err := r.reloadPlugin(t.Context(), plugins.Sticker); err != nil {
				finished <- err
				return
			}
		}
		finished <- nil
	}()
	requests := 0
	e.Provider = &stepSecurityLLMProvider{onCall: func(_ int, req core.ChatRequest) (*core.ChatResponse, error) {
		requests++
		var send, steal, guidance int
		for _, tool := range req.Tools {
			switch tool.Name {
			case "send_sticker":
				send++
			case "steal_sticker":
				steal++
			case "send_message":
				if strings.Contains(tool.Description, "send_sticker") {
					guidance++
				}
			}
		}
		if send != 1 || steal != 1 || guidance != 1 || !strings.Contains(fmt.Sprint(req.Messages), "表情包发送积极性") {
			t.Errorf("incomplete generation: send=%d steal=%d guidance=%d", send, steal, guidance)
		}
		return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "done"}}, nil
	}}
	<-started
	for {
		result := e.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: "fixture"}}, run)
		if result.Error != nil || result.Content != "done" {
			t.Fatal(result)
		}
		for _, tool := range e.ManagedTools() {
			if (tool.Name == "send_sticker" || tool.Name == "steal_sticker") && !tool.Available {
				t.Fatalf("%s unavailable between generations", tool.Name)
			}
		}
		select {
		case err := <-finished:
			if err != nil || requests == 0 {
				t.Fatal(requests, err)
			}
			a.action("disable")
			if r.reloadPlugin(t.Context(), plugins.Sticker) == nil {
				t.Fatal("reload bypassed disable")
			}
			return
		default:
		}
	}
}
