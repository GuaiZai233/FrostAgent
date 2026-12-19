//go:build plugins

package instance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/managementauth"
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
		if plugin == plugins.Sticker {
			if _, err := activeStickerHost(t, r).observe(t.Context(), run.SessionID); err != nil {
				t.Fatal(err)
			}
		} else {
			a.checkDialogue("allowed", "fixture-echo", nil)
		}
		card := a.status(nil, 200)
		before := card.Status
		if stats := card.Resources; stats == nil || stats.Busy || stats.Calls == 0 || stats.Failures != 0 || stats.AllocatedBytes <= 0 {
			t.Fatalf("%s missing completed dispatch: %+v", plugin, stats)
		}
		neighbor := pluginAdmin{t, m, otherRun.InstanceID, plugin}
		if stats := neighbor.status(nil, 200).Resources; stats == nil || stats.Calls != 0 || stats.Busy {
			t.Fatalf("%s crossed instances: %+v", plugin, stats)
		}
		ctx, view := registry.Snapshot(llm.WithRunContext(t.Context(), run), nil)
		old, oldSticker := r.plugins.live[plugin], r.plugins.live[plugins.Sticker]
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
		cmd := map[string]any{"action": "reload", "confirm": true, "revision": before.Revision}
		a.do(cmd, 400)
		if !view.Available(ctx, name) || r.plugins.live[plugin] != old || r.plugins.live[plugins.Sticker] != oldSticker {
			t.Fatal("candidate failure retired active generation", plugin)
		}
		if !reflect.DeepEqual(a.status(nil, 200), card) {
			t.Fatal("failed reload changed resource snapshot", plugin)
		}
		if err := os.Remove(cache); err != nil {
			t.Fatal(err)
		}
		reload := func() {
			after := a.status(cmd, 200)
			if !reflect.DeepEqual(after.Status, before) {
				t.Error("reload changed plugin state", after)
			}
			if stats := after.Resources; stats == nil || stats.Busy || stats.Calls != 0 || stats.LastDurationMicros != 0 || stats.AllocatedBytes <= 0 {
				t.Errorf("%s did not start fresh: %+v", plugin, stats)
			}
		}
		if plugin == plugins.Sticker {
			h := activeStickerHost(t, r)
			reload()
			if h.valid() || h.life.Err() == nil || old == r.plugins.live[plugin] || h.commit(func() error { t.Error("retired collection commit"); return nil }) == nil {
				t.Fatal("old sticker retained authority")
			}
			if _, err := h.session.Call(t.Context(), "policy", "{}", nil); err == nil {
				t.Fatal("retired sticker session still runs")
			}
			old.Close()
			stickerDialogue(t, r, run, "", "", true)
		} else {
			a.checkDialogue("allowed", "stale", reload)
			if old == r.plugins.live[plugin] || r.plugins.live[plugins.Sticker] != oldSticker {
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

func (a pluginAdmin) post(ctx context.Context, body, token string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/instances/"+a.instance+"/plugins", strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	a.m.ServeHTTP(w, r)
	return w
}

func reloadCommand(s plugins.Status) string {
	return fmt.Sprintf(`{"action":"reload","id":%q,"revision":%q,"confirm":true}`, s.ID, s.Revision)
}

func TestPluginReloadManagement(t *testing.T) {
	m := testManagerWithGlobal(t, map[string]string{"CONTROL_TOKEN": "fixture-token"})
	id := create(t, m, "manual").ID
	a := pluginAdmin{t, m, id, plugins.Local}
	a.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local-upgrade")}, 200)
	a.grant(plugins.Echo, plugins.Count)
	s := a.action("enable")
	body := reloadCommand(s)
	admin := managementauth.WithLocalAdmin(t.Context())
	check := func(ctx context.Context, raw, token string, status int) {
		t.Helper()
		w := a.post(ctx, raw, token)
		if w.Code != status || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), m.root) {
			t.Fatalf("status %d want %d: %.200s", w.Code, status, w.Body.String())
		}
		if status != 200 {
			if strings.Contains(w.Body.String(), `"resources"`) {
				t.Fatal("error response exposed resources")
			}
			return
		}
		var result struct {
			Plugins []struct {
				ID        string         `json:"id"`
				Resources map[string]any `json:"resources"`
			} `json:"plugins"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		for _, item := range result.Plugins {
			if item.ID != a.id {
				continue
			}
			fields := []string{"calls", "failures", "timeouts", "cancellations", "quotaExceeded", "lastDurationMicros", "liveBytes", "allocatedBytes", "memoryLimitBytes", "memoryLimitHits"}
			if len(item.Resources) != len(fields)+1 || item.Resources["busy"] != false {
				t.Fatal("unexpected resource fields", item.Resources)
			}
			for _, field := range fields {
				if n, ok := item.Resources[field].(float64); !ok || n < 0 {
					t.Fatal("invalid resource value", field)
				}
			}
			return
		}
		t.Fatal("missing reloaded plugin")
	}
	check(admin, body, "", 400) // Enabled in SQL, instance stopped.
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	p := &m.instances[id].runtime.plugins
	old := p.live[a.id]
	check(t.Context(), body, "", 401)
	check(t.Context(), body, "invalid", 401)
	check(admin, strings.Replace(body, s.Revision, "outdated", 1), "", 409)
	for _, extra := range []string{`"artifact":""`, `"version":null`, `"grants":[]`, `"sessions":null`, `"allSessions":false`, `"generation":1`, `"resources":{}`, `"confirm":true`} {
		check(admin, strings.TrimSuffix(body, "}")+","+extra+"}", "", 400)
	}
	for _, invalid := range []string{
		strings.Replace(body, "true", "false", 1), strings.Replace(body, `,"confirm":true`, "", 1),
		strings.Replace(body, s.Revision, "", 1), strings.Replace(body, a.id, "unknown", 1), body + "{}",
	} {
		check(admin, invalid, "", 400)
	}
	check(admin, reloadCommand(plugins.Status{ID: plugins.Sticker, Revision: "new"}), "", 400)
	if p.live[a.id] != old || !reflect.DeepEqual(a.do(nil, 200).Audit, s.Audit) {
		t.Fatal("rejected request disturbed live generation")
	}
	a.checkDialogue("allowed", "fixture-echo #1", nil)
	before := a.do(nil, 200)
	// A counter commit advanced the SQL CAS since the card was read.
	check(t.Context(), body, "fixture-token", 200)
	if p.live[a.id] == old || !reflect.DeepEqual(before, a.do(nil, 200)) {
		t.Fatal("wrong generation or durable state changed")
	}
	a.checkDialogue("allowed", "fixture-echo #2", nil)
	disabled := a.action("disable")
	check(admin, body, "", 409)
	check(admin, reloadCommand(disabled), "", 400)
	if err := m.PrepareDeletion(id); err != nil {
		t.Fatal(err)
	}
	check(admin, body, "", 400)
}

func activeStickerHost(t *testing.T, r *Runtime) *stickerHost {
	t.Helper()
	live := r.plugins.live[plugins.Sticker]
	if live == nil {
		t.Fatal("sticker generation is missing")
	}
	h, ok := live.pluginRuntime.(*stickerHost)
	if !ok {
		t.Fatal("sticker generation is missing its host adapter")
	}
	return h
}

func TestPluginStickerResourcesBeforeVMAdmission(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "sticker-admission").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	a := enableStickerPlugin(t, m, id)
	h := activeStickerHost(t, m.instances[id].runtime)
	event := llm.PolicyEvent{Event: "prepare", Activity: "10", Mode: "bot_turns"}
	if _, err := h.policy(t.Context(), event); err != nil {
		t.Fatal(err)
	}
	before := a.status(nil, 200).Resources
	if before == nil || before.Calls != 1 || before.Failures != 0 {
		t.Fatalf("initial policy snapshot: %+v", before)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()
	for _, ctx := range []context.Context{canceled, expired} {
		// Either the ready VM gate or ctx.Done may win the queue select.
		for range 64 {
			if _, err := h.policy(ctx, event); err != ctx.Err() {
				t.Fatalf("got %v, want %v", err, ctx.Err())
			}
		}
		if after := a.status(nil, 200).Resources; after == nil || *after != *before {
			t.Errorf("%v changed sticker snapshot: %+v -> %+v", ctx.Err(), before, after)
		}
	}
}

func TestPluginResourcesDuringReload(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "resources").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	a := pluginAdmin{t, m, id, plugins.Local}
	a.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local-upgrade")}, 200)
	a.grant(plugins.Echo, plugins.Count)
	a.action("enable")
	a.checkDialogue("allowed", "fixture-echo #1", nil)
	before := a.status(nil, 200)
	if r := before.Resources; r == nil || r.Calls != 1 || r.Failures != 0 || r.LastDurationMicros <= 0 || r.Busy {
		t.Fatalf("initial dispatch: %+v", r)
	}

	// Hold a real synchronous bridge before the count commit. A management
	// read that waits on the VM gate would miss the entire busy interval.
	rt := m.instances[id].runtime
	old := rt.plugins.live[a.id]
	reg, _ := rt.Engine.PluginHost()
	entered := make(chan struct{})
	const name = "plugin__localdemo__echo"
	policy := func(ctx context.Context, tool string) bool {
		if _, inBridge := ctx.Deadline(); tool == name && inBridge {
			close(entered)
			<-ctx.Done()
		}
		return tool == name
	}
	run := llm.RunContext{InstanceID: id, ActorUserID: "synthetic-actor", SessionID: "allowed"}
	ctx, cancel := context.WithCancel(llm.WithRunContext(context.Background(), run))
	defer cancel()
	ctx, view := reg.Snapshot(ctx, policy)
	call, ok := view.Bind(core.ToolCall{ID: "fixture", Function: core.ToolCallFunction{Name: name, Arguments: `{"text":"private-input"}`}})
	if !ok {
		t.Fatal("missing tool")
	}
	done := make(chan error, 1)
	go func() { _, err := call.Execute(ctx); done <- err }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatal("missed bridge", err)
	case <-time.After(3 * time.Second):
		t.Fatal("bridge timeout")
	}
	busy := a.status(nil, 200)
	want := *before.Resources
	want.Busy = true
	if busy.Resources == nil || *busy.Resources != want || !reflect.DeepEqual(busy.Status, before.Status) {
		t.Fatalf("busy snapshot: %+v, want %+v", busy.Resources, want)
	}
	after := a.status(map[string]any{"action": "reload", "confirm": true, "revision": before.Revision}, 200)
	if err := <-done; err == nil || old.Resources().Calls != 2 || old.Resources().Cancellations != 1 {
		t.Fatalf("retired request: %v %+v", err, old.Resources())
	}
	if after.Resources == nil || after.Resources.Calls != 0 || after.Resources.Busy || !reflect.DeepEqual(after.Status, before.Status) || !reflect.DeepEqual(a.status(nil, 200), after) {
		t.Fatalf("old completion escaped its generation: %+v", after)
	}
	if err := m.Enable(id, false); err != nil {
		t.Fatal(err)
	}
	if a.status(nil, 200).Resources != nil {
		t.Fatal("stopped instance exposed resources")
	}
}

func TestPluginReloadResponseAfterPublication(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "status").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	a := pluginAdmin{t, m, id, plugins.Local}
	a.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local-upgrade")}, 200)
	a.grant(plugins.Echo, plugins.Count)
	before := a.action("enable")
	p := &m.instances[id].runtime.plugins
	for _, failRead := range []bool{false, true} {
		old := p.live[a.id]
		tx, err := m.db.SQL.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		finished := make(chan *httptest.ResponseRecorder, 1)
		go func() { finished <- a.post(managementauth.WithLocalAdmin(t.Context()), reloadCommand(before), "") }()
		waitForGeneration(t, func() bool {
			p.mu.Lock()
			defer p.mu.Unlock()
			return p.preparing[a.id] != nil
		})
		func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			generation := pluginGeneration.Load()
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			waitForGeneration(t, func() bool { return pluginGeneration.Load() > generation })
			// The candidate has read the approval, but cannot yet publish.
			if failRead {
				if _, err := m.db.SQL.Exec(`ALTER TABLE module_payloads RENAME TO unavailable_payloads`); err != nil {
					t.Fatal(err)
				}
			} else {
				a.checkDialogue("allowed", "fixture-echo #1", nil)
			}
		}()
		w := <-finished
		if p.live[a.id] == old {
			t.Fatal("expected publication")
		}
		if failRead {
			if w.Code != 500 || !strings.Contains(w.Body.String(), `"state":"reloaded"`) || strings.Contains(w.Body.String(), "module_payloads") {
				t.Fatal("misreported a committed swap", w.Code, w.Body)
			}
			if _, err := m.db.SQL.Exec(`ALTER TABLE unavailable_payloads RENAME TO module_payloads`); err != nil {
				t.Fatal(err)
			}
		} else if w.Code != 200 || !strings.Contains(w.Body.String(), `"count":1`) {
			t.Fatal("stale response", w.Code, w.Body)
		}
	}
	a.checkDialogue("allowed", "fixture-echo #2", nil)
}

func TestPluginReloadPreparationRace(t *testing.T) {
	for _, action := range []string{"disable", "grant", "uninstall", "stop", "restart", "close", "cancel", "backup", "rotate"} {
		t.Run(action, func(t *testing.T) {
			m := testManager(t)
			var rotated atomic.Bool
			m.mcpGetenv = func(k string) string {
				if k == "CONTROL_TOKEN" && !rotated.Load() {
					return "fixture-token"
				}
				return m.global.Get(k)
			}
			id := create(t, m, "pending").ID
			if err := m.Enable(id, true); err != nil {
				t.Fatal(err)
			}
			i := m.instances[id]
			p := &i.runtime.plugins
			a := pluginAdmin{t, m, id, plugins.Bundled}
			if action == "grant" || action == "stop" {
				a = enableStickerPlugin(t, m, id)
			} else {
				a.action("install")
				a.grant(plugins.Echo)
				a.action("enable")
			}
			before := a.do(nil, 200)
			old := p.live[a.id]
			body := reloadCommand(before)
			tx, err := m.db.SQL.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			finished := make(chan int, 1)
			go func() { finished <- a.post(ctx, body, "fixture-token").Code }()
			waitForGeneration(t, func() bool {
				if !p.mu.TryLock() {
					return false
				}
				defer p.mu.Unlock()
				return p.preparing[a.id] != nil
			})
			if !i.op.TryLock() {
				t.Fatal("preparation held the instance lock")
			}
			i.op.Unlock()
			if code := a.post(ctx, body, "fixture-token").Code; code != 409 {
				t.Fatal("duplicate admitted", code)
			}
			want := 409
			operation := make(chan error, 1)
			switch action {
			case "cancel":
				cancel()
			case "backup":
				i.op.RLock()
				defer i.op.RUnlock()
			case "rotate":
				rotated.Store(true)
				want = 401
			default:
				go func() {
					switch action {
					case "stop":
						operation <- m.Enable(id, false)
					case "restart":
						operation <- m.Restart(id)
					case "close":
						m.Close()
						operation <- nil
					default:
						cmd := map[string]any{"id": a.id, "action": action, "revision": before.Revision}
						if action == "grant" {
							cmd["confirm"], cmd["grants"], cmd["sessions"] = true, []string{}, []string{}
						}
						raw, _ := json.Marshal(cmd)
						w := a.post(managementauth.WithLocalAdmin(t.Context()), string(raw), "")
						if w.Code != 200 {
							operation <- fmt.Errorf("%s failed: %s", action, w.Body)
							return
						}
						operation <- nil
					}
				}()
				waitForGeneration(t, func() bool {
					if m.shutdown.Err() != nil || !i.op.TryRLock() {
						return true
					}
					i.op.RUnlock()
					return false
				})
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			select {
			case code := <-finished:
				if code != want {
					t.Fatalf("reload status %d want %d", code, want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("reload did not drain")
			}
			switch action {
			case "cancel", "backup", "rotate":
				if p.live[a.id] != old {
					t.Fatal("unexpected replacement")
				}
			default:
				if err := <-operation; err != nil {
					t.Fatal(err)
				}
				if p.live[a.id] != nil {
					t.Fatal("retired generation survived")
				}
			}
		})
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
				if err := <-finished; err == nil || len(p.live) != 0 {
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
