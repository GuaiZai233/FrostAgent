//go:build !plugins

package instance

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/backup"
	"github.com/GuaiZai233/FrostAgent/internal/pluginbackup"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginquota"
	"github.com/GuaiZai233/FrostAgent/internal/plugins/artifacts"
	"github.com/GuaiZai233/FrostAgent/internal/pluginstorage"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func kvOnlyStorageClient(t *testing.T, db *storage.DB, dir, instanceID, pluginID string) (pluginstorage.Client, func()) {
	t.Helper()
	quota, err := pluginquota.NewManager(db, dir, instanceID)
	if err != nil {
		t.Fatal(err)
	}
	manager := pluginlife.New(t.Context(), nil)
	storageDef, err := pluginstorage.DefinitionWithQuota(db, instanceID, "test", quota)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Register(t.Context(), storageDef, true); err != nil {
		t.Fatal(err)
	}
	ready := make(chan pluginstorage.Client, 1)
	def := pluginlife.Definition{
		ID: pluginID, Version: "1", Source: pluginlife.Local,
		RequiresServices: []string{pluginstorage.ServiceName},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			ready <- pluginstorage.ForRun(run)
			return nil
		},
	}
	if err := manager.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	select {
	case client := <-ready:
		return client, func() { _ = manager.Close() }
	case <-time.After(5 * time.Second):
		t.Fatal("KV-only consumer did not activate")
		return pluginstorage.Client{}, func() {}
	}
}

func TestDefaultBuildPluginBackupFailsClosedOnUntrustedRecord(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "phase3c-default-untrusted").ID
	rawRecord, err := json.Marshal(map[string]any{
		"revision": "legacy-untrusted", "artifact": `{"metadata":{"name":"localdemo"}}`,
		"approvedDigest": "", "enabled": false, "grants": []string{artifacts.Echo},
		"sessions": []string{}, "allSessions": false, "count": 1, "audit": []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	payload := storage.ModulePayload{ModuleID: pluginbackup.MiddlewareID, RecordID: artifacts.Local,
		FormatVersion: 1, Data: rawRecord, SHA256: storage.ModulePayloadDigest(rawRecord)}
	if err := m.db.RestoreModulePayloads(t.Context(), id, []storage.ModulePayload{payload}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.InstanceZIP(id); err == nil {
		t.Fatal("default build backup stripped/failed open on untrusted P7 record")
	}
}

func TestDefaultBuildPluginBackupSanitizesLegacyRecord(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "phase3c-default-source").ID
	artifact, err := os.ReadFile("../plugins/artifacts/local-upgrade.json")
	if err != nil {
		t.Fatal(err)
	}
	rawArtifact := string(artifact)
	rawRecord, err := json.Marshal(map[string]any{
		"revision": "legacy-default-r1", "artifact": rawArtifact,
		"approvedDigest": storage.ModulePayloadDigest(artifact),
		"enabled":        true, "grants": []string{artifacts.Echo, artifacts.Count},
		"sessions": []string{"synthetic-default-session"}, "allSessions": false,
		"count": 4, "audit": []string{"install 1.1.0", "enable"},
	})
	if err != nil {
		t.Fatal(err)
	}
	opaque := []byte(`{"opaque":"keep-unrelated-module"}`)
	payloads := []storage.ModulePayload{
		{ModuleID: pluginbackup.MiddlewareID, RecordID: artifacts.Local, FormatVersion: 1, Data: rawRecord, SHA256: storage.ModulePayloadDigest(rawRecord)},
		{ModuleID: "future.other", RecordID: "opaque/one", FormatVersion: 1, Data: opaque, SHA256: storage.ModulePayloadDigest(opaque)},
	}
	if err := m.db.RestoreModulePayloads(t.Context(), id, payloads); err != nil {
		t.Fatal(err)
	}
	for _, owner := range []string{artifacts.Local, "owner-b"} {
		dir := filepath.Join(m.dir(id), "plugin-files", hex.EncodeToString([]byte(owner)), "data")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, owner+".txt"), []byte("file-"+owner), 0600); err != nil {
			t.Fatal(err)
		}
	}

	archive, err := m.InstanceZIP(id)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := backup.DecodeInstanceZIP(archive)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Plugins == nil || len(decoded.Plugins.Plugins) != 2 {
		t.Fatalf("default build plugin section = %+v", decoded.Plugins)
	}
	var record *pluginbackup.Record
	for _, plugin := range decoded.Plugins.Plugins {
		if plugin.ID == artifacts.Local {
			record = plugin.Record
		}
	}
	if record == nil || !record.Installed || record.Version != "1.1.0" || record.Count != 4 || !record.EnabledIntent || record.Artifact == "" {
		t.Fatalf("default build sanitized record = %+v", record)
	}
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range reader.File {
		if member.Name != "plugins.json" && member.Name != "modules.json" {
			continue
		}
		file, err := member.Open()
		if err != nil {
			t.Fatal(err)
		}
		var buffer bytes.Buffer
		_, _ = buffer.ReadFrom(file)
		_ = file.Close()
		text := buffer.String()
		if member.Name == "plugins.json" && (strings.Contains(text, `"grants"`) || strings.Contains(text, "synthetic-default-session")) {
			t.Fatal("default build plugins.json leaks raw grants")
		}
		if member.Name == "modules.json" {
			var payloads backup.ModulePayloads
			if err := json.Unmarshal(buffer.Bytes(), &payloads); err != nil {
				t.Fatal(err)
			}
			foundOpaque := false
			for _, payload := range payloads.Records {
				if payload.ModuleID == pluginbackup.MiddlewareID {
					t.Fatalf("default build modules.json leaked managed P7 payload: %s", payload.Data)
				}
				if payload.ModuleID == "future.other" && payload.RecordID == "opaque/one" && bytes.Equal(payload.Data, opaque) {
					foundOpaque = true
				}
			}
			if !foundOpaque {
				t.Fatalf("default build modules.json lost opaque module: %s", text)
			}
		}
	}

	restored, err := m.RestoreInstanceZIP("phase3c-default-restored", archive)
	if err != nil {
		t.Fatal(err)
	}
	restoredPayloads, err := m.db.ModulePayloads(t.Context(), restored.ID)
	if err != nil {
		t.Fatal(err)
	}
	foundPlugin, foundOpaque := false, false
	for _, payload := range restoredPayloads {
		if payload.ModuleID == pluginbackup.MiddlewareID && payload.RecordID == artifacts.Local {
			foundPlugin = true
			text := string(payload.Data)
			if strings.Contains(text, `"grants"`) || strings.Contains(text, "synthetic-default-session") ||
				!strings.Contains(text, `"requiresReauthorization":true`) || !strings.Contains(text, `"count":4`) {
				t.Fatalf("restored default build P7 payload = %s", text)
			}
		}
		if payload.ModuleID == "future.other" && payload.RecordID == "opaque/one" && bytes.Equal(payload.Data, opaque) {
			foundOpaque = true
		}
	}
	if !foundPlugin || !foundOpaque {
		t.Fatalf("restored payloads plugin=%t opaque=%t", foundPlugin, foundOpaque)
	}
	if data, err := os.ReadFile(filepath.Join(m.dir(restored.ID), "plugin-files", hex.EncodeToString([]byte(artifacts.Local)), "data", "localdemo.txt")); err != nil || string(data) != "file-localdemo" {
		t.Fatalf("restored default build plugin file = %q %v", data, err)
	}

	// Selective backup must exclude unselected installed P7 records entirely
	// while still removing their raw payload from modules.json.
	selected, err := m.InstanceZIPSelected(id, []string{"owner-b"})
	if err != nil {
		t.Fatal(err)
	}
	selectedDecoded, err := backup.DecodeInstanceZIP(selected)
	if err != nil {
		t.Fatal(err)
	}
	if selectedDecoded.Plugins == nil || len(selectedDecoded.Plugins.Plugins) != 1 || selectedDecoded.Plugins.Plugins[0].ID != "owner-b" {
		t.Fatalf("default build selective plugins = %+v", selectedDecoded.Plugins)
	}
	selectedReader, err := zip.NewReader(bytes.NewReader(selected), int64(len(selected)))
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range selectedReader.File {
		if member.Name != "modules.json" {
			continue
		}
		file, err := member.Open()
		if err != nil {
			t.Fatal(err)
		}
		var buffer bytes.Buffer
		_, _ = buffer.ReadFrom(file)
		_ = file.Close()
		if strings.Contains(buffer.String(), pluginbackup.MiddlewareID) || !strings.Contains(buffer.String(), "future.other") {
			t.Fatalf("default build selective modules.json = %s", buffer.String())
		}
	}
	if _, err := m.InstanceZIPSelected(id, []string{}); !errors.Is(err, pluginbackup.ErrInvalid) {
		t.Fatalf("default build explicit empty selection = %v", err)
	}
}

func TestDefaultBuildKVOnlyInstanceZIPRoundTrip(t *testing.T) {
	ctx := t.Context()
	m := testManager(t)
	id := create(t, m, "phase3c-kv-zip-source").ID
	client, closeClient := kvOnlyStorageClient(t, m.db, m.dir(id), id, "kv-only")
	nested := map[string]any{
		"outer": map[string]any{
			"inner": []any{float64(1), "two", map[string]any{"enabled": true}},
		},
	}
	if err := client.KVSet(ctx, "nested", nested); err != nil {
		t.Fatal(err)
	}
	closeClient()
	expected, err := json.Marshal(nested)
	if err != nil {
		t.Fatal(err)
	}
	sourceQuota, err := pluginquota.NewManager(m.db, m.dir(id), id)
	if err != nil {
		t.Fatal(err)
	}
	sourceUsage, err := sourceQuota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var sourceUsageValue int64
	for _, plugin := range sourceUsage.Plugins {
		if plugin.PluginID == "kv-only" {
			sourceUsageValue = plugin.KVBytes
		}
	}
	if sourceUsageValue != int64(len(expected)) {
		t.Fatalf("source KV usage = %d, want %d", sourceUsageValue, len(expected))
	}

	archive, err := m.InstanceZIP(id)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := m.RestoreInstanceZIP("phase3c-kv-zip-restored", archive)
	if err != nil {
		t.Fatal(err)
	}
	var restoredValue string
	if err := m.db.SQL.QueryRow(m.db.Bind(`SELECT value_json FROM plugin_storage_kv WHERE instance_id=? AND plugin_id=? AND key=?`), restored.ID, "kv-only", "nested").Scan(&restoredValue); err != nil {
		t.Fatal(err)
	}
	if restoredValue != string(expected) {
		t.Fatalf("ZIP restored KV inflated: %q (%d bytes) want %q (%d bytes)", restoredValue, len(restoredValue), expected, len(expected))
	}
	restoredQuota, err := pluginquota.NewManager(m.db, m.dir(restored.ID), restored.ID)
	if err != nil {
		t.Fatal(err)
	}
	restoredUsage, err := restoredQuota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var restoredUsageValue int64
	for _, plugin := range restoredUsage.Plugins {
		if plugin.PluginID == "kv-only" {
			restoredUsageValue = plugin.KVBytes
		}
	}
	if restoredUsageValue != int64(len(expected)) {
		t.Fatalf("ZIP restored KV usage = %d, want %d", restoredUsageValue, len(expected))
	}
	restoredClient, closeRestored := kvOnlyStorageClient(t, m.db, m.dir(restored.ID), restored.ID, "kv-only")
	defer closeRestored()
	value, err := restoredClient.KVGet(ctx, "nested")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(value)
	if string(got) != string(expected) {
		t.Fatalf("ZIP restored KV read = %s, want %s", got, expected)
	}
}

func TestDefaultBuildResidualPurgeClearsP7CountAndPreservesAudit(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "phase3c-default-purge").ID
	rawRecord, err := json.Marshal(map[string]any{
		"revision": "legacy-purge-r1", "artifact": "", "approvedDigest": "",
		"enabled": true, "grants": []string{artifacts.Echo}, "sessions": []string{"synthetic-purge-session"},
		"allSessions": false, "count": 3, "audit": []string{"install legacy", "old audit"},
	})
	if err != nil {
		t.Fatal(err)
	}
	payload := storage.ModulePayload{ModuleID: pluginbackup.MiddlewareID, RecordID: artifacts.Local,
		FormatVersion: 1, Data: rawRecord, SHA256: storage.ModulePayloadDigest(rawRecord)}
	if err := m.db.RestoreModulePayloads(t.Context(), id, []storage.ModulePayload{payload}); err != nil {
		t.Fatal(err)
	}
	if err := m.PurgePluginData(id, artifacts.Local); err != nil {
		t.Fatalf("default build residual purge failed: %v", err)
	}
	payloads, err := m.db.ModulePayloads(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, payload := range payloads {
		if payload.ModuleID != pluginbackup.MiddlewareID || payload.RecordID != artifacts.Local {
			continue
		}
		found = true
		text := string(payload.Data)
		if strings.Contains(text, `"grants"`) || strings.Contains(text, "synthetic-purge-session") {
			t.Fatalf("purged P7 payload retained grants: %s", text)
		}
		var parsed struct {
			Count uint64   `json:"count"`
			Audit []string `json:"audit"`
		}
		if err := json.Unmarshal(payload.Data, &parsed); err != nil {
			t.Fatal(err)
		}
		if parsed.Count != 0 {
			t.Fatalf("purged P7 count = %d, want 0 (%s)", parsed.Count, text)
		}
		joined := strings.Join(parsed.Audit, "\n")
		if !strings.Contains(joined, "install legacy") || !strings.Contains(joined, "old audit") || !strings.Contains(joined, "purge") {
			t.Fatalf("purged P7 audit = %#v", parsed.Audit)
		}
	}
	if !found {
		t.Fatal("default build purge removed residual P7 record instead of clearing count")
	}
}
