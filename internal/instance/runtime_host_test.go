package instance

import (
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/core"
	"github.com/GuaiZai233/FrostAgent/internal/instanceconfig"
	"github.com/GuaiZai233/FrostAgent/internal/pluginbackup"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

// Use the production manager and SQL startup path, with no compatibility
// constructor. No agent, adapter or plugin is mocked into existence.
func openHostOnly(t *testing.T, root string) *Manager {
	t.Helper()
	db, err := storage.Open(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	global, err := instanceconfig.OpenDatabase(db, "", true)
	if err != nil {
		t.Fatal(err)
	}
	m, err := newManager(root, global, db, managedRuntimeBuilder(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}

func TestRuntimeHostOnlyManagementAndRecovery(t *testing.T) {
	const token = "host-only-control-token"
	seed := testManagerWithGlobal(t, map[string]string{"CONTROL_TOKEN": token})
	id := create(t, seed, "host-only-source").ID
	if err := seed.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	if err := nativeInstanceGraph(t, seed, id).Disable("balance"); err != nil {
		t.Fatal(err)
	}
	seed.Close()

	m := openHostOnly(t, seed.root)
	check := func(id string) {
		t.Helper()
		i := m.instances[id]
		if i == nil || i.runtime == nil || i.runtime.Engine != nil || i.runtime.Onebot != nil || i.runtime.stickers != nil || i.mcp != nil || i.runtime.PluginQuota() == nil {
			t.Fatal("host did not start independently of legacy features")
		}
		if _, err := m.Engine(id); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("missing engine: %v", err)
		}
		if diagnostic := m.instanceDiagnostic(id, "instance"); diagnostic.Status != "ok" {
			t.Fatalf("instance failed: %+v", diagnostic)
		}
		if diagnostic := m.instanceDiagnostic(id, "model-router"); diagnostic.Status != "unavailable" {
			t.Fatalf("absent model router: %+v", diagnostic)
		}
		if response := rpc(t, m, id, "LogService/ListLogs", "{}", false); response.Code != http.StatusOK {
			t.Fatalf("logs: %d %s", response.Code, response.Body)
		}
		response := httptest.NewRecorder()
		m.ServeHTTP(response, localSettingsRequest(http.MethodGet, "/instances/"+id+"/api/persistence", nil))
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"logs"`) {
			t.Fatalf("persistence: %d %s", response.Code, response.Body)
		}
		response = httptest.NewRecorder()
		m.ServeHTTP(response, localSettingsRequest(http.MethodGet, "/instances/"+id+"/ws/onebot", nil))
		if response.Code != http.StatusNotFound {
			t.Fatalf("unexpected adapter route: %d", response.Code)
		}
	}
	check(id)
	if response := rpc(t, m, id, "SettingsService/UpdateEnvVar", `{"key":"BOT_NAME","value":"host-only"}`, false); response.Code != http.StatusOK {
		t.Fatalf("settings: %d %s", response.Code, response.Body)
	}
	if rec, _ := nativeStatusHTTP(t, m, id, "", http.MethodGet, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated management: %d", rec.Code)
	}
	rec, registered := nativeStatusHTTP(t, m, id, token, http.MethodGet, "")
	if rec.Code != http.StatusOK || len(registered) == 0 {
		t.Fatalf("registry: %d %s", rec.Code, rec.Body)
	}
	for _, plugin := range registered {
		if plugin.ID == "balance" || plugin.ID == "balance-query" || !plugin.Active {
			t.Fatalf("unexpected registered plugin: %+v", plugin)
		}
		rec, _ := nativeStatusHTTP(t, m, id, token, http.MethodPost, `{"id":"`+plugin.ID+`","action":"disable"}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("disable %s: %s", plugin.ID, rec.Body)
		}
	}
	if err := m.Restart(id); err != nil {
		t.Fatal(err)
	}
	check(id)
	overview, err := m.PluginDataOverview(t.Context(), id)
	if err != nil || !slices.Contains(overview.NativeIDs, "balance") {
		t.Fatalf("lost protected owner: %+v %v", overview.NativeIDs, err)
	}
	if err := m.PurgePluginData(id, "balance"); !errors.Is(err, pluginbackup.ErrInvalid) {
		t.Fatalf("unregistered builtin lost protection: %v", err)
	}
	if err := m.PrepareDeletion(id); err != nil {
		t.Fatal(err)
	}
	archive, err := m.InstanceZIP(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.ConfirmDeletion(id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.dir(id)); !os.IsNotExist(err) {
		t.Fatalf("deleted instance directory: %v", err)
	}
	restored, err := m.RestoreInstanceZIP("host-only-restored", archive)
	if err != nil || restored.Enabled || restored.Error != "" {
		t.Fatalf("restore: %+v %v", restored, err)
	}
	if err := m.Enable(restored.ID, true); err != nil {
		t.Fatal(err)
	}
	check(restored.ID)
	if got := m.instances[restored.ID].config.Get("BOT_NAME"); got != "host-only" {
		t.Fatalf("restored settings: %q", got)
	}
	graph := nativeInstanceGraph(t, m, restored.ID)
	for _, plugin := range registered {
		if status, ok := graph.Status(plugin.ID); !ok || status.Enabled || status.State != pluginlife.Disabled {
			t.Fatalf("restored intent for %s: %+v", plugin.ID, status)
		}
		if err := graph.Enable(t.Context(), plugin.ID); err != nil {
			t.Fatal(err)
		}
	}
	m.Close()

	full := openSQLiteManager(t, seed.root)
	t.Cleanup(full.Close)
	graph = nativeInstanceGraph(t, full, restored.ID)
	if status, ok := graph.Status("balance"); !ok || status.Enabled || status.State != pluginlife.Disabled {
		t.Fatalf("business intent lost on return to full distribution: %+v", status)
	}
	for _, plugin := range registered {
		if status, ok := graph.Status(plugin.ID); !ok || status.State != pluginlife.Active {
			t.Fatalf("re-enabled resource %s: %+v", plugin.ID, status)
		}
	}
}

func TestRuntimeHostOnlyBackupKeepsLocalCheckpoint(t *testing.T) {
	seed := testManager(t)
	id := create(t, seed, "checkpoint-source").ID
	// Disabled runtimes never start the SQL flush worker. This revision is
	// durable in the mirror only, and must not disappear when the agent is absent.
	const key = "private:synthetic"
	sessions := seed.instances[id].runtime.Engine.SessionManager
	sessions.GetOrCreate(key).AddMessage(core.ChatMessage{Role: core.RoleUser, Content: "pending checkpoint"})
	seed.Close()
	m := openHostOnly(t, seed.root)
	archive, err := m.InstanceZIP(id)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := m.RestoreInstanceZIP("checkpoint-restored", archive)
	if err != nil {
		t.Fatal(err)
	}
	m.Close()
	full := openSQLiteManager(t, seed.root)
	t.Cleanup(full.Close)
	history := full.instances[restored.ID].runtime.Engine.SessionManager.GetOrCreate(key).Snapshot()
	if len(history) != 1 || history[0].Content != "pending checkpoint" {
		t.Fatalf("lost local-only checkpoint: %+v", history)
	}
}
