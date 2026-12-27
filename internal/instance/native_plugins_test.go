package instance

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

type testNativePluginStatus struct {
	ID        string `json:"id"`
	Source    string `json:"source"`
	Version   string `json:"version"`
	Installed bool   `json:"installed"`
	Enabled   bool   `json:"enabled"`
	Active    bool   `json:"active"`
	State     string `json:"state"`
	Error     string `json:"error"`
}

type testNativeResponse struct {
	Plugins []testNativePluginStatus `json:"plugins"`
}

func openSQLiteManager(t *testing.T, root string) *Manager {
	t.Helper()
	m, err := NewDatabase(root)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func nativeStatusHTTP(t *testing.T, m *Manager, instanceID, token, method, body string) (*httptest.ResponseRecorder, []testNativePluginStatus) {
	t.Helper()
	req := httptest.NewRequest(method, "/api/instances/"+instanceID+"/plugins/native", strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	m.ServeHTTP(rec, req)
	var parsed testNativeResponse
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
			t.Fatalf("decode native plugins: %v: %.300s", err, rec.Body.String())
		}
	}
	return rec, parsed.Plugins
}

func nativeEntry(t *testing.T, statuses []testNativePluginStatus, id string) testNativePluginStatus {
	t.Helper()
	for _, status := range statuses {
		if status.ID == id {
			return status
		}
	}
	t.Fatalf("native plugin %s missing: %+v", id, statuses)
	return testNativePluginStatus{}
}

func TestNativeBuiltinIntentSurvivesRestartViaGraph(t *testing.T) {
	t.Setenv("FROSTAGENT_DB_DRIVER", "sqlite")
	t.Setenv("FROSTAGENT_DB_DSN", "")
	root := t.TempDir()
	open := func() *Manager { return openSQLiteManager(t, root) }
	m := open()
	t.Cleanup(func() {
		if m != nil {
			m.Close()
		}
	})
	a := create(t, m, "native-graph-a").ID
	b := create(t, m, "native-graph-b").ID
	for _, id := range []string{a, b} {
		if err := m.Enable(id, true); err != nil {
			t.Fatal(err)
		}
	}
	graphA := m.instances[a].runtime.assembly.lifecycle
	graphB := m.instances[b].runtime.assembly.lifecycle
	if status, ok := graphA.Status("cache"); !ok || !status.Enabled || status.State != pluginlife.Active {
		t.Fatalf("initial cache status: %+v %t", status, ok)
	}
	if err := graphA.Disable("cache"); err != nil {
		t.Fatal(err)
	}
	if status, ok := graphA.Status("cache"); !ok || status.Enabled || status.State != pluginlife.Disabled {
		t.Fatalf("disabled cache status: %+v %t", status, ok)
	}
	if _, ok := graphA.ServiceStatus("cache"); ok {
		t.Fatal("disabled cache service still visible")
	}
	if status, ok := graphB.Status("cache"); !ok || !status.Enabled || status.State != pluginlife.Active {
		t.Fatalf("second instance cache affected: %+v %t", status, ok)
	}

	m.Close()
	m = open()
	graphA = m.instances[a].runtime.assembly.lifecycle
	graphB = m.instances[b].runtime.assembly.lifecycle
	if status, ok := graphA.Status("cache"); !ok || status.Enabled || status.State != pluginlife.Disabled {
		t.Fatalf("cache intent lost after reopen: %+v %t", status, ok)
	}
	if _, ok := graphA.ServiceStatus("cache"); ok {
		t.Fatal("disabled cache registered a service during startup")
	}
	for _, id := range []string{"storage", "files", "assets"} {
		if status, ok := graphA.Status(id); !ok || !status.Enabled || status.State != pluginlife.Active {
			t.Fatalf("unrelated builtin %s not active after disabled startup: %+v %t", id, status, ok)
		}
	}
	if status, ok := graphB.Status("cache"); !ok || !status.Enabled || status.State != pluginlife.Active {
		t.Fatalf("second instance cache lost after reopen: %+v %t", status, ok)
	}
	if err := graphA.Enable(t.Context(), "cache"); err != nil {
		t.Fatal(err)
	}
	if status, ok := graphA.Status("cache"); !ok || !status.Enabled || status.State != pluginlife.Active {
		t.Fatalf("re-enabled cache status: %+v %t", status, ok)
	}
	if status, ok := graphA.ServiceStatus("cache"); !ok || status.ProviderID != "cache" {
		t.Fatalf("re-enabled cache service: %+v %t", status, ok)
	}

	m.Close()
	m = open()
	graphA = m.instances[a].runtime.assembly.lifecycle
	if status, ok := graphA.Status("cache"); !ok || !status.Enabled || status.State != pluginlife.Active {
		t.Fatalf("re-enabled cache intent lost after reopen: %+v %t", status, ok)
	}
	if _, ok := graphA.ServiceStatus("cache"); !ok {
		t.Fatal("re-enabled cache service missing after reopen")
	}
}

func TestNativeBuiltinAuthenticatedManagementPathSurvivesRestart(t *testing.T) {
	t.Setenv("FROSTAGENT_DB_DRIVER", "sqlite")
	t.Setenv("FROSTAGENT_DB_DSN", "")
	root := t.TempDir()
	open := func() *Manager { return openSQLiteManager(t, root) }
	m := open()
	t.Cleanup(func() {
		if m != nil {
			m.Close()
		}
	})
	const token = "synthetic-native-control-token"
	if err := m.GlobalConfig().Update("CONTROL_TOKEN", token, false); err != nil {
		t.Fatal(err)
	}
	a := create(t, m, "native-api-a").ID
	b := create(t, m, "native-api-b").ID
	for _, id := range []string{a, b} {
		if err := m.Enable(id, true); err != nil {
			t.Fatal(err)
		}
	}
	if rec, _ := nativeStatusHTTP(t, m, a, "", http.MethodGet, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated native list = %d", rec.Code)
	}
	rec, statuses := nativeStatusHTTP(t, m, a, token, http.MethodGet, "")
	ids := m.instances[a].runtime.assembly.nativeIDs
	if rec.Code != http.StatusOK || len(statuses) != len(ids) {
		t.Fatalf("native list = %d %+v, registered %v", rec.Code, statuses, ids)
	}
	for index, status := range statuses {
		if status.ID != ids[index] || !status.Installed {
			t.Fatalf("unexpected native entry %d: %+v, want %s", index, status, ids[index])
		}
	}
	if cache := nativeEntry(t, statuses, "cache"); !cache.Enabled || !cache.Active || cache.State != string(pluginlife.Active) || cache.Source != "native" || !cache.Installed {
		t.Fatalf("initial native cache status: %+v", cache)
	}
	rec, statuses = nativeStatusHTTP(t, m, a, token, http.MethodPost, `{"id":"cache","action":"disable"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("native disable = %d %s", rec.Code, rec.Body.String())
	}
	if cache := nativeEntry(t, statuses, "cache"); cache.Enabled || cache.Active || cache.State != string(pluginlife.Disabled) {
		t.Fatalf("disabled native cache status: %+v", cache)
	}
	graphA := m.instances[a].runtime.assembly.lifecycle
	if _, ok := graphA.ServiceStatus("cache"); ok {
		t.Fatal("native cache service still visible after API disable")
	}
	graphB := m.instances[b].runtime.assembly.lifecycle
	if status, ok := graphB.Status("cache"); !ok || !status.Enabled || status.State != pluginlife.Active {
		t.Fatalf("second instance cache affected by API disable: %+v %t", status, ok)
	}

	if err := m.Restart(a); err != nil {
		t.Fatal(err)
	}
	rec, statuses = nativeStatusHTTP(t, m, a, token, http.MethodGet, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("native list after restart = %d %s", rec.Code, rec.Body.String())
	}
	if cache := nativeEntry(t, statuses, "cache"); cache.Enabled || cache.Active || cache.State != string(pluginlife.Disabled) {
		t.Fatalf("cache intent lost on instance restart: %+v", cache)
	}
	graphA = m.instances[a].runtime.assembly.lifecycle
	if _, ok := graphA.ServiceStatus("cache"); ok {
		t.Fatal("cache service registered during restarted disabled startup")
	}

	m.Close()
	m = open()
	rec, statuses = nativeStatusHTTP(t, m, a, token, http.MethodGet, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("native list after reopen = %d %s", rec.Code, rec.Body.String())
	}
	if cache := nativeEntry(t, statuses, "cache"); cache.Enabled || cache.Active || cache.State != string(pluginlife.Disabled) {
		t.Fatalf("cache intent lost after process reopen: %+v", cache)
	}
	graphB = m.instances[b].runtime.assembly.lifecycle
	if status, ok := graphB.Status("cache"); !ok || !status.Enabled || status.State != pluginlife.Active {
		t.Fatalf("second instance cache lost after reopen: %+v %t", status, ok)
	}
	rec, statuses = nativeStatusHTTP(t, m, a, token, http.MethodPost, `{"id":"cache","action":"enable"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("native enable = %d %s", rec.Code, rec.Body.String())
	}
	if cache := nativeEntry(t, statuses, "cache"); !cache.Enabled || !cache.Active || cache.State != string(pluginlife.Active) {
		t.Fatalf("re-enabled native cache status: %+v", cache)
	}

	m.Close()
	m = open()
	rec, statuses = nativeStatusHTTP(t, m, a, token, http.MethodGet, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("native list after second reopen = %d %s", rec.Code, rec.Body.String())
	}
	if cache := nativeEntry(t, statuses, "cache"); !cache.Enabled || !cache.Active || cache.State != string(pluginlife.Active) {
		t.Fatalf("enabled native cache intent lost after reopen: %+v", cache)
	}
}

func TestNativeBuiltinIntentFailedSaveKeepsLiveAndDurableState(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "native-save-failure").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	if err := m.GlobalConfig().Update("CONTROL_TOKEN", "synthetic-native-failure-token", false); err != nil {
		t.Fatal(err)
	}
	graph := m.instances[id].runtime.assembly.lifecycle
	for _, statement := range []string{
		`CREATE TRIGGER reject_native_insert BEFORE INSERT ON module_payloads WHEN NEW.module_id='frostagent.plugins.native' BEGIN SELECT RAISE(ABORT,'fixture'); END`,
		`CREATE TRIGGER reject_native_update BEFORE UPDATE ON module_payloads WHEN NEW.module_id='frostagent.plugins.native' BEGIN SELECT RAISE(ABORT,'fixture'); END`,
	} {
		if _, err := m.db.SQL.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := graph.Disable("cache"); err == nil {
		t.Fatal("disable reported success on failed intent save")
	}
	if status, ok := graph.Status("cache"); !ok || !status.Enabled || status.State != pluginlife.Active {
		t.Fatalf("failed save changed live cache state: %+v %t", status, ok)
	}
	if _, ok := graph.ServiceStatus("cache"); !ok {
		t.Fatal("failed save removed live cache service")
	}
	rec, _ := nativeStatusHTTP(t, m, id, "synthetic-native-failure-token", http.MethodPost, `{"id":"cache","action":"disable"}`)
	if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), `"enabled":false`) {
		t.Fatalf("failed HTTP save reported success: %d %s", rec.Code, rec.Body.String())
	}
	_, statuses := nativeStatusHTTP(t, m, id, "synthetic-native-failure-token", http.MethodGet, "")
	if cache := nativeEntry(t, statuses, "cache"); !cache.Enabled || !cache.Active {
		t.Fatalf("failed save exposed wrong intent: %+v", cache)
	}
	for _, name := range []string{"reject_native_insert", "reject_native_update"} {
		if _, err := m.db.SQL.Exec("DROP TRIGGER " + name); err != nil {
			t.Fatal(err)
		}
	}
	if err := graph.Disable("cache"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.db.SQL.Exec(`CREATE TRIGGER reject_native_update BEFORE UPDATE ON module_payloads WHEN NEW.module_id='frostagent.plugins.native' BEGIN SELECT RAISE(ABORT,'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	if err := graph.Enable(t.Context(), "cache"); err == nil {
		t.Fatal("enable reported success on failed intent save")
	}
	if status, ok := graph.Status("cache"); !ok || status.Enabled || status.State != pluginlife.Disabled {
		t.Fatalf("failed enable save changed live cache state: %+v %t", status, ok)
	}
	if _, err := m.db.SQL.Exec(`DROP TRIGGER reject_native_update`); err != nil {
		t.Fatal(err)
	}
}

func TestNativeBuiltinTransientLifecycleDoesNotPersistDisable(t *testing.T) {
	t.Setenv("FROSTAGENT_DB_DRIVER", "sqlite")
	t.Setenv("FROSTAGENT_DB_DSN", "")
	root := t.TempDir()
	open := func() *Manager { return openSQLiteManager(t, root) }
	m := open()
	t.Cleanup(func() {
		if m != nil {
			m.Close()
		}
	})
	id := create(t, m, "native-transient").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	nativeIntentRows := func() int {
		rows, err := m.db.ModulePayloads(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, row := range rows {
			if row.ModuleID == "frostagent.plugins.native" {
				count++
			}
		}
		return count
	}
	if count := nativeIntentRows(); count != 0 {
		t.Fatalf("unexpected initial native intent rows: %d", count)
	}
	if err := m.Restart(id); err != nil {
		t.Fatal(err)
	}
	if count := nativeIntentRows(); count != 0 {
		t.Fatalf("restart persisted transient disable: %d", count)
	}
	if err := m.Enable(id, false); err != nil {
		t.Fatal(err)
	}
	if count := nativeIntentRows(); count != 0 {
		t.Fatalf("instance stop persisted transient disable: %d", count)
	}
	m.Close()
	m = open()
	graph := m.instances[id].runtime.assembly.lifecycle
	if status, ok := graph.Status("cache"); !ok || !status.Enabled {
		t.Fatalf("transient stop lost enabled intent: %+v %t", status, ok)
	}
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	graph = m.instances[id].runtime.assembly.lifecycle
	if status, ok := graph.Status("cache"); !ok || !status.Enabled || status.State != pluginlife.Active {
		t.Fatalf("cache not active after re-enabling instance: %+v %t", status, ok)
	}
	if err := graph.Disable("balance"); err != nil {
		t.Fatal(err)
	}
	if status, ok := graph.Status("balance-query"); !ok || !status.Enabled || status.State != pluginlife.Waiting {
		t.Fatalf("balance-query did not wait after balance disable: %+v %t", status, ok)
	}
	m.Close()
	m = open()
	graph = m.instances[id].runtime.assembly.lifecycle
	if status, ok := graph.Status("balance"); !ok || status.Enabled || status.State != pluginlife.Disabled {
		t.Fatalf("balance disable not preserved: %+v %t", status, ok)
	}
	if status, ok := graph.Status("balance-query"); !ok || !status.Enabled || status.State != pluginlife.Waiting {
		t.Fatalf("balance-query waiting intent not preserved: %+v %t", status, ok)
	}
	if _, ok := graph.ServiceStatus("balance"); ok {
		t.Fatal("disabled balance registered a service during startup")
	}
	if err := graph.Enable(t.Context(), "balance"); err != nil {
		t.Fatal(err)
	}
	if status, ok := graph.Status("balance-query"); !ok || status.State != pluginlife.Active {
		t.Fatalf("balance-query did not recover after replacement: %+v %t", status, ok)
	}
}

func TestNativeBuiltinStaleGraphCannotChangePersistedIntent(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "native-stale-graph").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	old := m.instances[id].runtime.assembly.lifecycle
	if err := m.Restart(id); err != nil {
		t.Fatal(err)
	}
	if err := old.Disable("cache"); err == nil {
		t.Fatal("closed graph accepted disable")
	}
	current := m.instances[id].runtime.assembly.lifecycle
	if status, ok := current.Status("cache"); !ok || !status.Enabled || status.State != pluginlife.Active {
		t.Fatalf("stale graph changed live enabled cache: %+v %t", status, ok)
	}
	if err := current.Disable("cache"); err != nil {
		t.Fatal(err)
	}
	if err := m.Restart(id); err != nil {
		t.Fatal(err)
	}
	closed := m.instances[id].runtime.assembly.lifecycle
	old = current
	if err := old.Enable(t.Context(), "cache"); err == nil {
		t.Fatal("closed graph accepted enable")
	}
	current = closed
	if status, ok := current.Status("cache"); !ok || status.Enabled || status.State != pluginlife.Disabled {
		t.Fatalf("stale graph changed disabled cache: %+v %t", status, ok)
	}
}

func insertDamagedUnrelatedModulePayload(t *testing.T, m *Manager, instanceID string) (storage.ModulePayload, string) {
	t.Helper()
	payload := storage.ModulePayload{
		ModuleID: "synthetic.unrelated", RecordID: "damaged", FormatVersion: 1,
		Data: []byte("original"),
	}
	payload.SHA256 = storage.ModulePayloadDigest(payload.Data)
	if err := m.db.SaveModulePayload(t.Context(), instanceID, payload, nil); err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString([]byte("tampered"))
	if _, err := m.db.SQL.Exec(m.db.Bind(
		`UPDATE module_payloads SET payload_base64=? WHERE instance_id=? AND module_id=? AND record_id=?`,
	), encoded, instanceID, payload.ModuleID, payload.RecordID); err != nil {
		t.Fatal(err)
	}
	return payload, encoded
}

func nativeInstanceGraph(t *testing.T, m *Manager, id string) *pluginlife.Manager {
	t.Helper()
	managed := m.instances[id]
	if managed == nil || managed.runtime == nil || managed.runtime.assembly == nil {
		startupErr := ""
		for _, info := range m.registry.Instances {
			if info.ID == id {
				startupErr = info.Error
			}
		}
		t.Fatalf("instance %s runtime missing after startup: %s", id, startupErr)
	}
	return managed.runtime.assembly.lifecycle
}

func TestNativeBuiltinIntentIgnoresUnrelatedDamagedPayload(t *testing.T) {
	t.Setenv("FROSTAGENT_DB_DRIVER", "sqlite")
	t.Setenv("FROSTAGENT_DB_DSN", "")
	root := t.TempDir()
	m := openSQLiteManager(t, root)
	closed := false
	t.Cleanup(func() {
		if !closed {
			m.Close()
		}
	})
	id := create(t, m, "native-damaged-source").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	graph := m.instances[id].runtime.assembly.lifecycle
	if err := graph.Disable("cache"); err != nil {
		t.Fatal(err)
	}
	damaged, encoded := insertDamagedUnrelatedModulePayload(t, m, id)
	m.Close()
	closed = true
	m = openSQLiteManager(t, root)
	closed = false
	graph = nativeInstanceGraph(t, m, id)
	if status, ok := graph.Status("cache"); !ok || status.Enabled || status.State != pluginlife.Disabled {
		t.Fatalf("disabled intent lost after reopen with unrelated damage: %+v %t", status, ok)
	}
	if err := graph.Enable(t.Context(), "cache"); err != nil {
		t.Fatalf("enable with unrelated damaged payload: %v", err)
	}
	m.Close()
	closed = true
	m = openSQLiteManager(t, root)
	closed = false
	graph = nativeInstanceGraph(t, m, id)
	if status, ok := graph.Status("cache"); !ok || !status.Enabled || status.State != pluginlife.Active {
		t.Fatalf("enabled intent lost after reopen with unrelated damage: %+v %t", status, ok)
	}
	var gotEncoded, gotSHA string
	if err := m.db.SQL.QueryRow(m.db.Bind(
		`SELECT payload_base64,sha256 FROM module_payloads WHERE instance_id=? AND module_id=? AND record_id=?`,
	), id, damaged.ModuleID, damaged.RecordID).Scan(&gotEncoded, &gotSHA); err != nil {
		t.Fatal(err)
	}
	if gotEncoded != encoded || gotSHA != damaged.SHA256 {
		t.Fatalf("unrelated damaged row changed: %q %q", gotEncoded, gotSHA)
	}
	if _, err := m.db.ModulePayloads(t.Context(), id); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("full read accepted unrelated damaged payload: %v", err)
	}
}

func TestNativeBuiltinIntentSaveIgnoresUnrelatedDamagedPayload(t *testing.T) {
	t.Setenv("FROSTAGENT_DB_DRIVER", "sqlite")
	t.Setenv("FROSTAGENT_DB_DSN", "")
	m := openSQLiteManager(t, t.TempDir())
	defer m.Close()
	id := create(t, m, "native-damaged-save").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	graph := m.instances[id].runtime.assembly.lifecycle
	insertDamagedUnrelatedModulePayload(t, m, id)
	if err := graph.Disable("cache"); err != nil {
		t.Fatalf("disable with unrelated damaged payload: %v", err)
	}
	if status, ok := graph.Status("cache"); !ok || status.Enabled || status.State != pluginlife.Disabled {
		t.Fatalf("disable state with unrelated damage: %+v %t", status, ok)
	}
	if err := graph.Enable(t.Context(), "cache"); err != nil {
		t.Fatalf("enable with unrelated damaged payload: %v", err)
	}
	if status, ok := graph.Status("cache"); !ok || !status.Enabled || status.State != pluginlife.Active {
		t.Fatalf("enable state with unrelated damage: %+v %t", status, ok)
	}
}

func TestNativeBuiltinIntentSelectedCorruptionFailsStartup(t *testing.T) {
	t.Setenv("FROSTAGENT_DB_DRIVER", "sqlite")
	t.Setenv("FROSTAGENT_DB_DSN", "")
	root := t.TempDir()
	m := openSQLiteManager(t, root)
	id := create(t, m, "native-corrupt-target").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	graph := m.instances[id].runtime.assembly.lifecycle
	if err := graph.Disable("cache"); err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString([]byte("tampered"))
	if _, err := m.db.SQL.Exec(m.db.Bind(
		`UPDATE module_payloads SET payload_base64=? WHERE instance_id=? AND module_id=? AND record_id=?`,
	), encoded, id, nativeIntentModuleID, "cache"); err != nil {
		t.Fatal(err)
	}
	m.Close()
	reopened, err := NewDatabase(root)
	if err == nil {
		defer reopened.Close()
		managed := reopened.instances[id]
		if managed != nil && managed.runtime != nil {
			t.Fatal("corrupt native intent was ignored at startup")
		}
		startupErr := ""
		for _, info := range reopened.registry.Instances {
			if info.ID == id {
				startupErr = info.Error
			}
		}
		if !strings.Contains(startupErr, "load native plugin intents") || !strings.Contains(startupErr, "checksum mismatch") {
			t.Fatalf("startup corruption error = %q", startupErr)
		}
		return
	}
	if !strings.Contains(err.Error(), "load native plugin intents") || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("startup corruption error = %v", err)
	}
}

func TestNativeBuiltinIntentBackupRoundTripAndOldDefault(t *testing.T) {
	m := testManager(t)
	source := create(t, m, "native-backup-source").ID
	if err := m.Enable(source, true); err != nil {
		t.Fatal(err)
	}
	graph := m.instances[source].runtime.assembly.lifecycle
	if err := graph.Disable("cache"); err != nil {
		t.Fatal(err)
	}
	archive, err := m.InstanceZIP(source)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := m.RestoreInstanceZIP("native-backup-restored", archive)
	if err != nil {
		t.Fatal(err)
	}
	restoredGraph := m.instances[restored.ID].runtime.assembly.lifecycle
	if status, ok := restoredGraph.Status("cache"); !ok || status.Enabled || status.State != pluginlife.Disabled {
		t.Fatalf("restored cache intent: %+v %t", status, ok)
	}
	if _, ok := restoredGraph.ServiceStatus("cache"); ok {
		t.Fatal("restored disabled cache registered a service")
	}
	if err := m.Enable(restored.ID, true); err != nil {
		t.Fatal(err)
	}
	restoredGraph = m.instances[restored.ID].runtime.assembly.lifecycle
	if status, ok := restoredGraph.Status("cache"); !ok || status.Enabled || status.State != pluginlife.Disabled {
		t.Fatalf("restored cache became enabled after instance start: %+v %t", status, ok)
	}

	oldSource := create(t, m, "native-old-source").ID
	oldArchive, err := m.InstanceZIP(oldSource)
	if err != nil {
		t.Fatal(err)
	}
	oldRows, err := m.db.ModulePayloads(t.Context(), oldSource)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range oldRows {
		if row.ModuleID == "frostagent.plugins.native" {
			t.Fatal("old source unexpectedly contains native intent record")
		}
	}
	oldRestored, err := m.RestoreInstanceZIP("native-old-restored", oldArchive)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Enable(oldRestored.ID, true); err != nil {
		t.Fatal(err)
	}
	oldGraph := m.instances[oldRestored.ID].runtime.assembly.lifecycle
	if status, ok := oldGraph.Status("cache"); !ok || !status.Enabled || status.State != pluginlife.Active {
		t.Fatalf("old backup without native intent did not default enabled: %+v %t", status, ok)
	}
	if status, ok := oldGraph.ServiceStatus("cache"); !ok || status.ProviderID != "cache" {
		t.Fatalf("old backup cache service: %+v %t", status, ok)
	}
}

func TestNativeBuiltinDisableRetiresPendingEnable(t *testing.T) {
	m := testManager(t)
	entered := make(chan struct{})
	block := make(chan struct{})
	const plugin = "pending-enable"
	m.additionalPlugins = func() []pluginlife.Definition {
		return []pluginlife.Definition{{ID: plugin, Source: pluginlife.Native, Version: "1", Activate: func(_ context.Context, r *pluginlife.Run) error {
			select {
			case <-block:
				close(entered)
				<-r.Context().Done()
			default:
			}
			return nil
		}}}
	}
	id := create(t, m, "native-interleaving").ID
	graph := nativeInstanceGraph(t, m, id)
	if err := graph.Disable(plugin); err != nil {
		t.Fatal(err)
	}
	close(block)
	result := make(chan error, 1)
	go func() { result <- graph.Enable(t.Context(), plugin) }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("activation did not start")
	}
	if err := graph.Disable(plugin); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, pluginlife.ErrRetired) {
		t.Fatalf("superseded activation: %v", err)
	}
	if err := m.Restart(id); err != nil {
		t.Fatal(err)
	}
	if s, ok := nativeInstanceGraph(t, m, id).Status(plugin); !ok || s.Enabled || s.State != pluginlife.Disabled {
		t.Fatalf("lost superseding disable: %+v", s)
	}
}

func TestNativeBuiltinConcurrentToggleIntentConsistent(t *testing.T) {
	t.Setenv("FROSTAGENT_DB_DRIVER", "sqlite")
	t.Setenv("FROSTAGENT_DB_DSN", "")
	root := t.TempDir()
	open := func() *Manager { return openSQLiteManager(t, root) }
	m := open()
	t.Cleanup(func() {
		if m != nil {
			m.Close()
		}
	})
	id := create(t, m, "native-concurrent").ID
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	graph := m.instances[id].runtime.assembly.lifecycle
	errs := make(chan error, 64)
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 4; i++ {
				var err error
				if (worker+i)%2 == 0 {
					err = graph.Disable("cache")
				} else {
					err = graph.Enable(t.Context(), "cache")
					// Intent commits before activation. A later concurrent Disable
					// may retire this candidate before it can publish.
					if errors.Is(err, pluginlife.ErrRetired) {
						continue
					}
				}
				if err != nil {
					errs <- err
				}
			}
		}(worker)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent toggle failed: %v", err)
	}
	before, ok := graph.Status("cache")
	if !ok {
		t.Fatal("cache disappeared")
	}
	if before.Enabled {
		if before.State != pluginlife.Active {
			t.Fatalf("enabled cache not active: %+v", before)
		}
		if status, ok := graph.ServiceStatus("cache"); !ok || status.ProviderID != "cache" {
			t.Fatalf("enabled cache service missing: %+v %t", status, ok)
		}
	} else {
		if before.State != pluginlife.Disabled {
			t.Fatalf("disabled cache state: %+v", before)
		}
		if _, ok := graph.ServiceStatus("cache"); ok {
			t.Fatal("disabled cache service visible")
		}
	}
	m.Close()
	m = open()
	after, ok := m.instances[id].runtime.assembly.lifecycle.Status("cache")
	if !ok || after.Enabled != before.Enabled {
		t.Fatalf("concurrent final intent not persisted: before=%+v after=%+v", before, after)
	}
}

func TestPostgresNativeBuiltinIntentSurvivesRestart(t *testing.T) {
	dsn := os.Getenv("FROSTAGENT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("FROSTAGENT_TEST_POSTGRES_DSN is unset")
	}
	root := t.TempDir()
	open := func() *Manager {
		db, err := storage.OpenWithConfig(context.Background(), root, storage.Config{Backend: storage.Postgres, DSN: dsn})
		if err != nil {
			t.Fatal(err)
		}
		m, err := NewDatabaseWithDB(root, db)
		if err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		return m
	}
	m := open()
	t.Cleanup(func() {
		if m != nil {
			m.Close()
		}
	})
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	a := create(t, m, "native-pg-a-"+suffix).ID
	b := create(t, m, "native-pg-b-"+suffix).ID
	for _, id := range []string{a, b} {
		if err := m.Enable(id, true); err != nil {
			t.Fatal(err)
		}
	}
	graphA := m.instances[a].runtime.assembly.lifecycle
	if err := graphA.Disable("cache"); err != nil {
		t.Fatal(err)
	}
	if err := graphA.Disable(historyPluginID); err != nil {
		t.Fatal(err)
	}
	m.Close()
	m = open()
	graphA = m.instances[a].runtime.assembly.lifecycle
	requireHistoryCatalog(t, m.instances[a].runtime.Engine, false)
	requireHistoryCatalog(t, m.instances[b].runtime.Engine, true)
	if status, ok := graphA.Status("cache"); !ok || status.Enabled || status.State != pluginlife.Disabled {
		t.Fatalf("postgres cache disable lost after reopen: %+v %t", status, ok)
	}
	if _, ok := graphA.ServiceStatus("cache"); ok {
		t.Fatal("postgres disabled cache service visible after reopen")
	}
	if status, ok := m.instances[b].runtime.assembly.lifecycle.Status("cache"); !ok || !status.Enabled || status.State != pluginlife.Active {
		t.Fatalf("postgres second instance affected: %+v %t", status, ok)
	}
	if err := graphA.Enable(t.Context(), "cache"); err != nil {
		t.Fatal(err)
	}
	if err := graphA.Enable(t.Context(), historyPluginID); err != nil {
		t.Fatal(err)
	}
	m.Close()
	m = open()
	graphA = m.instances[a].runtime.assembly.lifecycle
	requireHistoryCatalog(t, m.instances[a].runtime.Engine, true)
	if status, ok := graphA.Status("cache"); !ok || !status.Enabled || status.State != pluginlife.Active {
		t.Fatalf("postgres cache enable lost after reopen: %+v %t", status, ok)
	}
}
