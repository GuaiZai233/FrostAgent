package pluginbackup_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/pluginbackup"
	"github.com/GuaiZai233/FrostAgent/internal/pluginquota"
	"github.com/GuaiZai233/FrostAgent/internal/pluginresources"
	"github.com/GuaiZai233/FrostAgent/internal/pluginstorage"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func quotaPluginUsage(t *testing.T, snapshot pluginquota.Snapshot, id string) pluginquota.PluginUsage {
	t.Helper()
	for _, plugin := range snapshot.Plugins {
		if plugin.PluginID == id {
			return plugin
		}
	}
	return pluginquota.PluginUsage{PluginID: id}
}

func quotaSnapshotJSON(t *testing.T, snapshot pluginquota.Snapshot) string {
	t.Helper()
	usage := snapshot
	usage.InstanceLimitBytes = 0
	usage.Plugins = append([]pluginquota.PluginUsage(nil), snapshot.Plugins...)
	for i := range usage.Plugins {
		usage.Plugins[i].LimitBytes = 0
	}
	raw, err := json.Marshal(usage)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func openRestoreQuotaSQLite(t *testing.T, root string) *storage.DB {
	t.Helper()
	t.Setenv("FROSTAGENT_DB_DRIVER", "sqlite")
	t.Setenv("FROSTAGENT_DB_DSN", filepath.Join(root, "plugin.db"))
	db, err := storage.Open(t.Context(), filepath.Join(root, "open"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, dir := range []string{"inst-a", "inst-b", "inst-c"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := db.SQL.Exec(db.Bind(`INSERT INTO instances(id, name, created_at) VALUES (?, ?, ?)`), dir, dir, "2026-01-01T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestPluginRestoreEnforcesConfiguredQuotasSQLite(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	db := openRestoreQuotaSQLite(t, root)
	dirA, dirB, dirC := filepath.Join(root, "inst-a"), filepath.Join(root, "inst-b"), filepath.Join(root, "inst-c")

	a := newHarness(t, db, dirA, "inst-a")
	ca := a.consumer("owner-a")
	cb := a.consumer("owner-b")
	shared := []byte("shared quota asset bytes")
	seedClients(t, ctx, ca, "source", shared)
	seedClients(t, ctx, cb, "source", shared)
	bigAsset := []byte(strings.Repeat("asset-growth-", 128))
	if _, err := ca.assets.Put(ctx, bigAsset); err != nil {
		t.Fatal(err)
	}
	if _, err := ca.files.Write(ctx, "data/docs/large.txt", bytes.Repeat([]byte("F"), 4096)); err != nil {
		t.Fatal(err)
	}
	if err := ca.storage.KVSet(ctx, "big-kv", map[string]any{"payload": strings.Repeat("K", 2048)}); err != nil {
		t.Fatal(err)
	}
	if _, err := ca.storage.Update(ctx, "items", map[string]any{"name": "source-row"}, map[string]any{
		"payload": map[string]any{"growth": strings.Repeat("S", 1024)},
	}); err != nil {
		t.Fatal(err)
	}
	section, files, assets := exportInstance(t, a, nil)

	b := newHarness(t, db, dirB, "inst-b")
	tbA := b.consumer("owner-a")
	tbB := b.consumer("owner-b")
	targetRefA := seedClients(t, ctx, tbA, "old", shared)
	targetRefB := seedClients(t, ctx, tbB, "old", shared)
	before, err := b.quota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	beforeJSON := quotaSnapshotJSON(t, before)
	beforeA := quotaPluginUsage(t, before, "owner-a")
	if beforeA.TotalBytes == 0 || beforeA.LimitBytes != 0 {
		t.Fatalf("unexpected target before usage: %+v", beforeA)
	}

	choices := map[string]pluginbackup.RestorePolicy{
		"owner-a": pluginbackup.RestoreOverwrite,
		"owner-b": pluginbackup.RestoreSkip,
	}
	verifyOld := func() {
		t.Helper()
		rows, err := tbA.storage.Select(ctx, "items", pluginstorage.SelectRequest{})
		if err != nil || len(rows) != 1 || rows[0]["name"] != "old-row" {
			t.Fatalf("target rows changed after rejection: %#v %v", rows, err)
		}
		if value, err := tbA.storage.KVGet(ctx, "k-old"); err != nil || value == nil {
			t.Fatalf("target old KV lost: %v %v", value, err)
		}
		if value, err := tbA.storage.KVGet(ctx, "big-kv"); err != nil || value != nil {
			t.Fatalf("incoming KV leaked after rejection: %v %v", value, err)
		}
		if got, err := tbA.files.Read(ctx, "data/docs/old.txt"); err != nil || string(got) != "private-old" {
			t.Fatalf("target old file changed: %q %v", got, err)
		}
		if _, err := tbA.files.Read(ctx, "data/docs/large.txt"); !errors.Is(err, pluginresources.ErrNotFound) {
			t.Fatalf("incoming file leaked after rejection: %v", err)
		}
		if got, err := tbA.assets.Get(ctx, targetRefA); err != nil || !bytes.Equal(got, shared) {
			t.Fatalf("target old asset ref changed: %q %v", got, err)
		}
		if got, err := tbB.assets.Get(ctx, targetRefB); err != nil || !bytes.Equal(got, shared) {
			t.Fatalf("unselected owner-b shared asset changed: %q %v", got, err)
		}
		if rows, err := tbB.storage.Select(ctx, "items", pluginstorage.SelectRequest{}); err != nil || len(rows) != 1 || rows[0]["name"] != "old-row" {
			t.Fatalf("unselected owner-b rows changed: %#v %v", rows, err)
		}
		bigHash := sha256.Sum256(bigAsset)
		if _, err := os.Stat(filepath.Join(dirB, "plugin-assets", hex.EncodeToString(bigHash[:]))); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("incoming blob remained after rejected restore: %v", err)
		}
		after, err := b.quota.Usage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got := quotaSnapshotJSON(t, after); got != beforeJSON {
			t.Fatalf("usage changed after rejected restore:\nbefore=%s\nafter=%s", beforeJSON, got)
		}
		entries, err := os.ReadDir(dirB)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".plugin-") {
				t.Fatalf("staging directory leaked after rejection: %s", entry.Name())
			}
		}
	}

	// Plugin cap: growth across files + SQL/KV/asset is rejected atomically.
	if err := b.quota.SetPluginLimit(ctx, "owner-a", beforeA.TotalBytes+32); err != nil {
		t.Fatal(err)
	}
	if _, err := pluginbackup.RestoreIntoWithOptions(ctx, db, "inst-b", dirB, section, files, assets, choices, pluginbackup.RestoreOptions{}); !errors.Is(err, pluginquota.ErrQuotaExceeded) {
		t.Fatalf("plugin quota restore = %v", err)
	}
	verifyOld()
	if err := b.quota.SetPluginLimit(ctx, "owner-a", 0); err != nil {
		t.Fatal(err)
	}

	// Instance cap: same growth rejected even without an owner cap.
	if err := b.quota.SetInstanceLimit(ctx, before.InstanceBytes+32); err != nil {
		t.Fatal(err)
	}
	if _, err := pluginbackup.RestoreIntoWithOptions(ctx, db, "inst-b", dirB, section, files, assets, choices, pluginbackup.RestoreOptions{}); !errors.Is(err, pluginquota.ErrQuotaExceeded) {
		t.Fatalf("instance quota restore = %v", err)
	}
	verifyOld()
	if err := b.quota.SetInstanceLimit(ctx, 0); err != nil {
		t.Fatal(err)
	}

	// Equal and shrinking restores remain allowed while already over a cap.
	if err := b.quota.SetPluginLimit(ctx, "owner-a", 1); err != nil {
		t.Fatal(err)
	}
	equalSection, equalFiles, equalAssets := exportInstance(t, b, nil)
	if applied, err := pluginbackup.RestoreIntoWithOptions(ctx, db, "inst-b", dirB, equalSection, equalFiles, equalAssets, choices, pluginbackup.RestoreOptions{}); err != nil || len(applied) != 1 || applied[0] != "owner-a" {
		t.Fatalf("equal-size restore over cap = %v, %v", applied, err)
	}
	if rows, err := tbA.storage.Select(ctx, "items", pluginstorage.SelectRequest{}); err != nil || len(rows) != 1 || rows[0]["name"] != "old-row" {
		t.Fatalf("equal restore rows = %#v %v", rows, err)
	}

	c := newHarness(t, db, dirC, "inst-c")
	cc := c.consumer("owner-a")
	if _, err := cc.storage.Declare(ctx, declaration()); err != nil {
		t.Fatal(err)
	}
	if err := cc.storage.KVSet(ctx, "tiny", map[string]any{"v": true}); err != nil {
		t.Fatal(err)
	}
	smallSection, smallFiles, smallAssets := exportInstance(t, c, []string{"owner-a"})
	if applied, err := pluginbackup.RestoreIntoWithOptions(ctx, db, "inst-b", dirB, smallSection, smallFiles, smallAssets,
		map[string]pluginbackup.RestorePolicy{"owner-a": pluginbackup.RestoreOverwrite}, pluginbackup.RestoreOptions{}); err != nil || len(applied) != 1 || applied[0] != "owner-a" {
		t.Fatalf("shrinking restore over cap = %v, %v", applied, err)
	}
	if rows, err := tbA.storage.Select(ctx, "items", pluginstorage.SelectRequest{}); err != nil || len(rows) != 0 {
		t.Fatalf("shrunken rows = %#v %v", rows, err)
	}
	if value, err := tbA.storage.KVGet(ctx, "tiny"); err != nil || value == nil {
		t.Fatalf("shrunken KV = %v %v", value, err)
	}
	if _, err := tbA.storage.KVGet(ctx, "k-old"); err != nil {
		t.Fatal(err)
	}
	if _, err := tbA.files.Read(ctx, "data/docs/old.txt"); !errors.Is(err, pluginresources.ErrNotFound) {
		t.Fatalf("old file survived shrink: %v", err)
	}
	if got, err := tbB.assets.Get(ctx, targetRefB); err != nil || !bytes.Equal(got, shared) {
		t.Fatalf("shrinking owner-a damaged owner-b shared asset: %q %v", got, err)
	}
	if err := b.quota.SetPluginLimit(ctx, "owner-a", 0); err != nil {
		t.Fatal(err)
	}
}

func TestPluginKVOnlyWithoutDeclareRoundTrip(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	db := openRestoreQuotaSQLite(t, root)
	dirA, dirB := filepath.Join(root, "inst-a"), filepath.Join(root, "inst-b")
	a := newHarness(t, db, dirA, "inst-a")
	ca := a.consumer("kv-only")
	nested := map[string]any{"outer": map[string]any{"inner": []any{float64(1), "two", map[string]any{"ok": true}}}}
	if err := ca.storage.KVSet(ctx, "nested", nested); err != nil {
		t.Fatal(err)
	}
	section, files, assets := exportInstance(t, a, nil)
	if len(section.Plugins) != 1 || section.Plugins[0].ID != "kv-only" ||
		section.Plugins[0].Storage == nil || section.Plugins[0].Storage.Version != 0 ||
		len(section.Plugins[0].Storage.KV) != 1 {
		t.Fatalf("KV-only export = %+v", section.Plugins)
	}
	// Simulate plugins.json indentation flattening raw JSON into whitespace.
	pretty, err := json.MarshalIndent(section, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	var decoded pluginbackup.Section
	if err := json.Unmarshal(pretty, &decoded); err != nil {
		t.Fatal(err)
	}
	if err := pluginbackup.ValidateSection(&decoded, files, assets); err != nil {
		t.Fatal(err)
	}
	b := newHarness(t, db, dirB, "inst-b")
	result, err := pluginbackup.RestoreIntoWithOptions(ctx, db, "inst-b", dirB, &decoded, files, assets,
		map[string]pluginbackup.RestorePolicy{"kv-only": pluginbackup.RestoreOverwrite}, pluginbackup.RestoreOptions{})
	if err != nil || len(result) != 1 {
		t.Fatalf("KV-only restore = %v, %v", result, err)
	}
	expected, _ := json.Marshal(nested)
	var stored string
	if err := db.SQL.QueryRow(db.Bind(`SELECT value_json FROM plugin_storage_kv WHERE instance_id=? AND plugin_id=? AND key=?`), "inst-b", "kv-only", "nested").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != string(expected) {
		t.Fatalf("restored KV inflated: %q (%d bytes) want %q (%d bytes)", stored, len(stored), expected, len(expected))
	}
	cb := b.consumer("kv-only")
	value, err := cb.storage.KVGet(ctx, "nested")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(value)
	if string(got) != string(expected) {
		t.Fatalf("restored KV read = %s, want %s", got, expected)
	}
	usage, err := b.quota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if plugin := quotaPluginUsage(t, usage, "kv-only"); plugin.KVBytes != int64(len(expected)) {
		t.Fatalf("restored KV usage = %d, want %d (%+v)", plugin.KVBytes, len(expected), fmt.Sprint(usage))
	}
}
