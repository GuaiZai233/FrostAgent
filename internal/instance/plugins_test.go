//go:build plugins

package instance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/llm"
	"github.com/GuaiZai233/FrostAgent/internal/managementauth"
	"github.com/GuaiZai233/FrostAgent/internal/plugins"
)

type pluginAdmin struct {
	t            *testing.T
	m            *Manager
	instance, id string
}

func (a pluginAdmin) do(body map[string]any, want int) plugins.Status {
	a.t.Helper()
	return a.status(body, want).Status
}

func (a pluginAdmin) status(body map[string]any, want int) pluginStatus {
	a.t.Helper()
	method := http.MethodGet
	var raw []byte
	if body != nil {
		method = http.MethodPost
		body["id"] = a.id
		if _, ok := body["revision"]; !ok {
			body["revision"] = a.do(nil, 200).Revision
		}
		raw, _ = json.Marshal(body)
	}
	r := httptest.NewRequest(method, "/api/instances/"+a.instance+"/plugins", bytes.NewReader(raw))
	w := httptest.NewRecorder()
	a.m.ServeHTTP(w, r.WithContext(managementauth.WithLocalAdmin(r.Context())))
	if w.Code != want {
		a.t.Fatalf("%s: %v status %d want %d: %.300s", a.id, body["action"], w.Code, want, w.Body.String())
	}
	if want != 200 {
		return pluginStatus{}
	}
	var res struct {
		Plugins []pluginStatus `json:"plugins"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || len(res.Plugins) != 3 || strings.Contains(w.Body.String(), "main.js") || strings.Contains(w.Body.String(), `"resources":null`) {
		a.t.Fatal("bad response", err)
	}
	for _, status := range res.Plugins {
		if status.ID == a.id {
			if status.Sessions == nil || status.Grants == nil || status.Permissions == nil || status.Audit == nil {
				a.t.Fatal("nil array")
			}
			live := status.Active && status.Enabled && status.Installed && !status.RequiresRebind && status.Error == "" && status.StickerMode != plugins.GoMode
			if (status.Resources != nil) != live {
				a.t.Fatalf("unexpected resource availability: %+v", status)
			}
			return status
		}
	}
	a.t.Fatal("missing status")
	return pluginStatus{}
}
func (a pluginAdmin) action(name string) plugins.Status {
	a.t.Helper()
	return a.do(map[string]any{"action": name}, 200)
}
func (a pluginAdmin) grant(names ...string) plugins.Status {
	a.t.Helper()
	return a.do(map[string]any{"action": "grant", "confirm": true, "grants": names, "sessions": []string{"allowed"}, "allSessions": false}, 200)
}
func (a pluginAdmin) checkDialogue(session, want string, between func()) {
	a.t.Helper()
	e := a.m.instances[a.instance].runtime.Engine
	e.ModelRouter = nil
	name := "plugin__" + a.id + "__echo"
	calls := 0
	e.Provider = &stepSecurityLLMProvider{onCall: func(n int, req core.ChatRequest) (*core.ChatResponse, error) {
		calls++
		if n == 1 {
			visible := slices.ContainsFunc(req.Tools, func(tool core.Tool) bool { return tool.Name == name })
			if visible != (want != "") {
				return nil, fmt.Errorf("unexpected %s visibility %t", name, visible)
			}
			if visible {
				if between != nil {
					between()
				}
				call := core.ToolCall{ID: "example-call", Type: "function", Function: core.ToolCallFunction{Name: name, Arguments: `{"text":"fixture-echo"}`}}
				return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{call}}}, nil
			}
		} else {
			last := req.Messages[len(req.Messages)-1]
			if n != 2 || last.Role != core.RoleTool || last.ToolCallID != "example-call" || (between == nil && !strings.Contains(fmt.Sprint(last.Content), want)) || (between != nil && strings.Contains(fmt.Sprint(last.Content), "fixture-echo")) {
				return nil, fmt.Errorf("unexpected tool result: %+v", last)
			}
		}
		return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "done"}}, nil
	}}
	result := e.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: "fixture"}}, llm.RunContext{ActorPlatform: "fixture", ActorUserID: "synthetic-actor", InstanceID: a.instance, SessionID: session})
	if result.Error != nil || result.Content != "done" || (want != "" && calls != 2) || (want == "" && calls != 1) {
		a.t.Fatalf("dialogue %+v rounds=%d", result, calls)
	}
}

func localArtifact(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile("../plugins/artifacts/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestPluginInstanceDialogue(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "examples").ID
	other := create(t, m, "isolated").ID
	for _, instance := range []string{id, other} {
		if err := m.Enable(instance, true); err != nil {
			t.Fatal(err)
		}
	}
	for _, plugin := range []string{plugins.Bundled, plugins.Local} {
		a := pluginAdmin{t, m, id, plugin}
		install := map[string]any{"action": "install"}
		if plugin == plugins.Local {
			install["artifact"] = localArtifact(t, "local")
		}
		s := a.do(install, 200)
		if s.Enabled || !s.Installed || s.Active || len(s.Grants) != 0 {
			t.Fatal(s)
		}
		a.do(map[string]any{"action": "enable"}, 400)
		a.checkDialogue("allowed", "", nil)
		a.grant(plugins.Echo)
		a.do(map[string]any{"action": "enable", "revision": s.Revision}, 409)
		if s := a.action("enable"); !s.Active || !s.Enabled {
			t.Fatal(s)
		}
		a.checkDialogue("allowed", "fixture-echo", nil)
		a.checkDialogue("denied", "", nil)
		pluginAdmin{t, m, other, plugin}.checkDialogue("allowed", "", nil)
		a.checkDialogue("allowed", "stale", func() { a.action("disable"); a.action("enable") })
		a.checkDialogue("allowed", "stale", func() { a.action("uninstall") })
		a.checkDialogue("allowed", "", nil)
	}
}

func TestRuntimeHostOnlyCanRevokeLegacyPlugins(t *testing.T) {
	seed := testManager(t)
	id := create(t, seed, "host-only-legacy").ID
	admin := pluginAdmin{t, seed, id, plugins.Local}
	admin.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local")}, http.StatusOK)
	admin.grant(plugins.Echo)
	admin.action("enable")
	if err := seed.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	if !admin.do(nil, http.StatusOK).Active {
		t.Fatal("legacy plugin did not activate on the full distribution")
	}
	seed.Close()

	admin.m = openHostOnly(t, seed.root)
	if s := admin.do(nil, http.StatusOK); !s.Enabled || s.Active {
		t.Fatalf("expected persisted intent without a live VM: %+v", s)
	}
	admin.do(map[string]any{"action": "reload", "confirm": true}, http.StatusBadRequest)
	if s := admin.action("disable"); s.Enabled || s.Active {
		t.Fatalf("disable without an engine: %+v", s)
	}
	if s := admin.action("uninstall"); s.Installed {
		t.Fatalf("uninstall without an engine: %+v", s)
	}
}

func TestPluginInstanceRestoreAndUpgrade(t *testing.T) {
	root := t.TempDir()
	m, err := NewDatabase(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	id := create(t, m, "source").ID
	a := pluginAdmin{t, m, id, plugins.Local}
	file, upgrade := localArtifact(t, "local"), localArtifact(t, "local-upgrade")
	a.do(map[string]any{"action": "install", "artifact": file + " "}, 400)
	a.do(map[string]any{"action": "install", "artifact": localArtifact(t, "bundled")}, 400)
	a.do(map[string]any{"action": "install", "artifact": file}, 200)
	a.grant(plugins.Echo)
	if s := a.action("enable"); !s.Enabled || s.Active {
		t.Fatal(s)
	}
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	a.checkDialogue("allowed", "fixture-echo", nil)
	if s := a.do(map[string]any{"action": "upgrade", "artifact": upgrade}, 200); s.Active || s.Enabled || len(s.Grants) > 0 || s.Version != "1.1.0" {
		t.Fatal(s)
	}
	a.grant(plugins.Echo)
	a.do(map[string]any{"action": "enable"}, 400)
	a.grant(plugins.Echo, plugins.Count)
	a.action("enable")
	a.checkDialogue("allowed", "fixture-echo #1", nil)
	cache := filepath.Join(m.dir(id), "plugins", plugins.Local)
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	m.Close()
	m, err = NewDatabase(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	a.m = m
	if s := a.do(nil, 200); !s.Active || s.Count != 1 {
		t.Fatal(s)
	}
	if _, err := os.Stat(cache); err != nil {
		t.Fatal(err)
	}
	a.checkDialogue("allowed", "fixture-echo #2", nil)
	archive, err := m.InstanceZIP(id)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := m.RestoreInstanceZIP("restored", archive)
	if err != nil {
		t.Fatal(err)
	}
	b := pluginAdmin{t, m, restored.ID, plugins.Local}
	if s := b.do(nil, 200); s.RequiresRebind || s.Active || s.Enabled || !s.Installed || len(s.Grants) != 0 || !s.RequiresReauthorization || s.Count != 2 {
		t.Fatal(s)
	}
	b.do(map[string]any{"action": "enable"}, 400)
	b.grant(plugins.Echo, plugins.Count)
	b.action("enable")
	if err := m.Enable(restored.ID, true); err != nil {
		t.Fatal(err)
	}
	b.checkDialogue("allowed", "fixture-echo #3", nil)
	if s := b.action("uninstall"); s.Count != 3 || s.Enabled || s.Installed || len(s.Audit) == 0 {
		t.Fatal(s)
	}
	b.do(map[string]any{"action": "purge"}, 400)
	if s := b.do(map[string]any{"action": "purge", "confirm": true}, 200); s.Count != 0 || len(s.Audit) == 0 {
		t.Fatal(s)
	}
	if err := m.PrepareDeletion(restored.ID); err != nil {
		t.Fatal(err)
	}
	b.do(map[string]any{"action": "install", "artifact": file}, 400)
	if err := m.ConfirmDeletion(restored.ID); err != nil {
		t.Fatal(err)
	}
	if records, err := m.db.ModulePayloads(t.Context(), restored.ID); err != nil || len(records) != 0 {
		t.Fatal(len(records), err)
	}
	if s := a.do(nil, 200); s.Count != 2 || !s.Active {
		t.Fatal(s)
	}
}

func TestPluginActivationRollbackAndReadLock(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "rollback").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	a := pluginAdmin{t, m, id, plugins.Bundled}
	func() {
		item := m.instances[id]
		item.op.RLock()
		defer item.op.RUnlock()
		a.do(nil, 200)
		a.do(map[string]any{"action": "install", "revision": "new"}, 409)
	}()
	a.action("install")
	a.grant(plugins.Echo)
	// Fail the SQL commit after registration but before the admission gate.
	if _, err := m.db.SQL.Exec(`CREATE TRIGGER reject_plugin_update BEFORE UPDATE ON module_payloads BEGIN SELECT RAISE(ABORT, 'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	a.do(map[string]any{"action": "enable"}, 500)
	if s := a.do(nil, 200); s.Enabled || s.Active {
		t.Fatal("failed transition exposed a callable registration")
	}
	a.checkDialogue("allowed", "", nil)
	if _, err := m.db.SQL.Exec(`DROP TRIGGER reject_plugin_update`); err != nil {
		t.Fatal(err)
	}
	a.action("enable")
	a.checkDialogue("allowed", "fixture-echo", nil)
	a.do(map[string]any{"action": "grant", "grants": []string{}, "sessions": []string{}, "allSessions": false, "confirm": true}, 200)
	a.checkDialogue("allowed", "", nil)
	a.do(map[string]any{"action": "enable"}, 400)
}

func TestPluginSQLRetirementBarrier(t *testing.T) {
	for _, tc := range []struct{ postCommit, reload bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
		postCommit, reload := tc.postCommit, tc.reload
		t.Run(fmt.Sprintf("committed=%v/reload=%v", postCommit, reload), func(t *testing.T) {
			m := testManager(t)
			id := create(t, m, "drain").ID
			if err := m.Enable(id, true); err != nil {
				t.Fatal(err)
			}
			a := pluginAdmin{t, m, id, plugins.Local}
			a.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local-upgrade")}, 200)
			a.grant(plugins.Echo, plugins.Count)
			before := a.action("enable")
			item := m.instances[id]
			rt := item.runtime
			set := &rt.plugins
			reg, _ := rt.Engine.PluginHost()
			// Hold the same administrative locks and capture the same first
			// SQL read as servePlugins. Calls do not take either lock.
			item.op.Lock()
			defer item.op.Unlock()
			if !reload {
				set.mu.Lock()
				defer set.mu.Unlock()
			}
			entries, err := plugins.Read(t.Context(), m.db, id)
			if err != nil {
				t.Fatal(err)
			}
			entered := make(chan struct{})
			bridgeSeen, paused := false, false
			const name = "plugin__localdemo__echo"
			policy := func(ctx context.Context, tool string) bool {
				if tool != name {
					return false
				}
				// The VM supplies its own deadline only during the native
				// callback. The next check is the final output admission.
				_, inBridge := ctx.Deadline()
				if inBridge {
					bridgeSeen = true
				}
				if !paused && bridgeSeen && inBridge != postCommit {
					paused = true
					close(entered)
					select {
					case <-ctx.Done():
					case <-time.After(2 * time.Second):
						t.Error("retirement did not cancel the active call")
					}
				}
				return true
			}
			run := llm.RunContext{InstanceID: id, ActorUserID: "synthetic-actor", SessionID: "allowed"}
			ctx, snap := reg.Snapshot(llm.WithRunContext(context.Background(), run), policy)
			call := core.ToolCall{ID: "count", Function: core.ToolCallFunction{Name: name, Arguments: `{"text":"test"}`}}
			inv, ok := snap.Bind(call)
			if !ok {
				t.Fatal("missing tool")
			}
			old, ok := snap.Bind(call)
			if !ok {
				t.Fatal("missing old tool")
			}
			finished := make(chan error, 1)
			go func() { _, err := inv.Execute(ctx); finished <- err }()
			select {
			case <-entered:
			case err := <-finished:
				t.Fatal("missed barrier", err)
			case <-time.After(3 * time.Second):
				t.Fatal("timeout")
			}
			if reload {
				err = rt.reloadPlugin(t.Context(), plugins.Local)
			} else {
				cmd := plugins.Command{Action: "grant", ID: plugins.Local, Revision: before.Revision, Confirm: true, Access: plugins.Access{Grants: []string{}, Sessions: []string{}}}
				err = set.change(t.Context(), rt, entries, cmd)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := <-finished; err == nil {
				t.Fatal("retired request delivered output")
			}
			fresh, err := plugins.Read(t.Context(), m.db, id)
			if err != nil {
				t.Fatal(err)
			}
			after := fresh[1].Status()
			want := uint64(0)
			if postCommit {
				want = 1
			}
			changes := 1
			if reload {
				changes = 0
				if after.Revision != before.Revision || !slices.Equal(after.Grants, before.Grants) {
					t.Fatal("reload changed approval", after)
				}
				a.checkDialogue("allowed", fmt.Sprintf("fixture-echo #%d", want+1), nil)
			} else if len(after.Grants) != 0 {
				t.Fatal("grant survived revocation", after)
			}
			if after.Enabled != reload || after.Count != want || len(after.Audit) != len(before.Audit)+changes+int(want) || strings.Count(strings.Join(after.Audit[len(before.Audit):], "\n"), " demo.count") != int(want) {
				t.Fatal("lost or repeated committed data", after)
			}
			if snap.Available(ctx, name) {
				t.Fatal("retired registration still visible")
			}
			if _, err := old.Execute(ctx); err == nil {
				t.Fatal("old call survived revocation")
			}
		})
	}
}

func TestPluginBrokenInstanceDoesNotFollowCacheLink(t *testing.T) {
	root := t.TempDir()
	m, err := NewDatabase(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	id := create(t, m, "broken").ID
	other := create(t, m, "other").ID
	a := pluginAdmin{t, m, id, plugins.Bundled}
	a.action("install")
	a.grant(plugins.Echo)
	a.action("enable")
	dir, target := m.dir(id), m.dir(other)
	m.Close()
	if err := os.Rename(dir, dir+"-saved"); err != nil {
		t.Fatal(err)
	}
	// A sibling target is inside the manager's root, so merely constraining
	// absolute paths to that root does not establish instance ownership.
	if runtime.GOOS == "windows" {
		// Junctions exercise the reparse-point check without requiring the
		// symlink privilege. Both names are generated by the test manager.
		cmd := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", filepath.Base(dir), filepath.Base(target))
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("junction: %v %s", err, out)
		}
	} else if err := os.Symlink(filepath.Base(target), dir); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(dir)
	leaf := filepath.Join(target, "plugins", plugins.Bundled)
	if err := os.MkdirAll(leaf, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(leaf, "untouched")
	if err := os.WriteFile(marker, []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	m, err = NewDatabase(root)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	a.m = m
	if m.instances[id].runtime != nil {
		t.Fatal("linked instance should have no runtime")
	}
	if s := a.action("uninstall"); s.Error == "" || s.Installed || s.Enabled || len(s.Grants) != 0 {
		t.Fatal(s)
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != "other" {
		t.Fatal("sibling cache changed", err)
	}
	a.id = plugins.Local
	a.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local")}, 400)
	if _, err := os.Stat(filepath.Join(target, "plugins", plugins.Local)); !os.IsNotExist(err) {
		t.Fatal("created sibling cache", err)
	}
}

func TestPluginMockCannotIncrement(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "mock").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	a := pluginAdmin{t, m, id, plugins.Local}
	a.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local-upgrade")}, 200)
	a.do(map[string]any{"action": "grant", "grants": []string{plugins.Echo, plugins.Count}, "sessions": []string{}, "allSessions": true, "confirm": true}, 200)
	before := a.action("enable")
	e := m.instances[id].runtime.Engine
	e.ModelRouter = nil
	var exposed bool
	e.Provider = &stepSecurityLLMProvider{onCall: func(n int, req core.ChatRequest) (*core.ChatResponse, error) {
		if n == 1 {
			const name = "plugin__localdemo__echo"
			exposed = slices.ContainsFunc(req.Tools, func(tool core.Tool) bool { return tool.Name == name })
			// Even a provider returning the known tool name cannot invoke it.
			call := core.ToolCall{ID: "mock-call", Type: "function", Function: core.ToolCallFunction{Name: name, Arguments: `{"text":"fixture"}`}}
			return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, ToolCalls: []core.ToolCall{call}}}, nil
		}
		return &core.ChatResponse{Message: core.ChatMessage{Role: core.RoleAssistant, Content: "done"}}, nil
	}}
	result := e.RunMessagesWithContext([]llm.ChatMessage{{Role: "user", Content: "fixture"}}, llm.RunContext{ActorPlatform: "fixture", ActorUserID: "synthetic-actor", InstanceID: id, SessionID: "allowed", Mock: true})
	after := a.do(nil, 200)
	if result.Error != nil || result.Content != "done" || exposed || after.Count != 0 || !slices.Equal(before.Audit, after.Audit) {
		t.Fatal(result, exposed, after.Count)
	}
	a.checkDialogue("allowed", "fixture-echo #1", nil)
}

func TestPluginManagementAuthorization(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "management").ID
	if err := m.GlobalConfig().Update("CONTROL_TOKEN", "synthetic-test-token", false); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		token, body string
		status      int
	}{{"", "", 401}, {"wrong", `{}`, 401}, {"synthetic-test-token", "", 200}, {"synthetic-test-token", `{"action":"install","id":"builtin","revision":"new","unknown":true}`, 400}, {"synthetic-test-token", `{"action":"install","id":"builtin","id":"builtin","revision":"new"}`, 400}} {
		method := "GET"
		if tc.body != "" {
			method = "POST"
		}
		r := httptest.NewRequest(method, "/api/instances/"+id+"/plugins", strings.NewReader(tc.body))
		r.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		m.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatal(tc, w.Code, w.Body.String())
		}
	}
}
