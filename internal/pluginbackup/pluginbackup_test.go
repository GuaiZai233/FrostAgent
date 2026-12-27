package pluginbackup_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/pluginbackup"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginquota"
	"github.com/GuaiZai233/FrostAgent/internal/pluginresources"
	"github.com/GuaiZai233/FrostAgent/internal/plugins/artifacts"
	"github.com/GuaiZai233/FrostAgent/internal/pluginstorage"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

type testClients struct {
	files   pluginresources.FilesClient
	assets  pluginresources.AssetsClient
	storage pluginstorage.Client
}

type harness struct {
	t        *testing.T
	db       *storage.DB
	dir      string
	instance string
	manager  *pluginlife.Manager
	quota    *pluginquota.Manager
	ready    chan *testClients
}

func newHarness(t *testing.T, db *storage.DB, dir, instance string) *harness {
	t.Helper()
	quota, err := pluginquota.NewManager(db, dir, instance)
	if err != nil {
		t.Fatal(err)
	}
	manager := pluginlife.New(t.Context(), nil)
	storageDef, err := pluginstorage.DefinitionWithQuota(db, instance, "test", quota)
	if err != nil {
		t.Fatal(err)
	}
	resourceDefs, err := pluginresources.Definitions(db, dir, instance, "test", quota)
	if err != nil {
		t.Fatal(err)
	}
	for _, def := range append([]pluginlife.Definition{storageDef}, resourceDefs...) {
		if err := manager.Register(t.Context(), def, true); err != nil {
			t.Fatal(err)
		}
	}
	h := &harness{t: t, db: db, dir: dir, instance: instance, manager: manager, quota: quota, ready: make(chan *testClients, 8)}
	t.Cleanup(func() { _ = manager.Close() })
	return h
}

func (h *harness) consumer(id string) *testClients {
	h.t.Helper()
	def := pluginlife.Definition{
		ID: id, Version: "1", Source: pluginlife.Local,
		RequiresServices: []string{"storage", "files", "assets"},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			h.ready <- &testClients{
				files: pluginresources.FilesForRun(run), assets: pluginresources.AssetsForRun(run),
				storage: pluginstorage.ForRun(run),
			}
			return nil
		},
	}
	if err := h.manager.Register(h.t.Context(), def, true); err != nil {
		h.t.Fatal(err)
	}
	select {
	case clients := <-h.ready:
		return clients
	case <-time.After(5 * time.Second):
		h.t.Fatalf("consumer %s did not activate", id)
		return nil
	}
}

func declaration() pluginstorage.DeclareRequest {
	return pluginstorage.DeclareRequest{
		StorageVersion: 1,
		Tables: []pluginstorage.TableDeclaration{{
			Table: "items",
			Fields: map[string]any{
				"id": "unsigned", "name": "string",
				"active":  map[string]any{"type": "boolean", "default": true},
				"payload": map[string]any{"type": "json", "nullable": true},
			},
			Options: pluginstorage.DefineOptions{Primary: "id", AutoInc: true},
		}},
	}
}

func seedClients(t *testing.T, ctx context.Context, clients *testClients, tag string, sharedAsset []byte) string {
	t.Helper()
	if _, err := clients.storage.Declare(ctx, declaration()); err != nil {
		t.Fatal(err)
	}
	if _, err := clients.storage.Create(ctx, "items", map[string]any{"name": tag + "-row", "payload": map[string]any{"n": 7}}); err != nil {
		t.Fatal(err)
	}
	if err := clients.storage.KVSet(ctx, "k-"+tag, map[string]any{"tag": tag}); err != nil {
		t.Fatal(err)
	}
	if _, err := clients.files.Write(ctx, "data/docs/"+tag+".txt", []byte("private-"+tag)); err != nil {
		t.Fatal(err)
	}
	if err := clients.files.Mkdir(ctx, "data/empty/"+tag); err != nil {
		t.Fatal(err)
	}
	if _, err := clients.files.Write(ctx, "cache/"+tag+".bin", []byte("cache-not-backed-up")); err != nil {
		t.Fatal(err)
	}
	if _, err := clients.files.Write(ctx, "temp/"+tag+".bin", []byte("temp-not-backed-up")); err != nil {
		t.Fatal(err)
	}
	ref, err := clients.assets.Put(ctx, sharedAsset)
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

func exportInstance(t *testing.T, h *harness, selected []string) (*pluginbackup.Section, map[string][]byte, map[string][]byte) {
	t.Helper()
	unlock, err := pluginbackup.Lock(h.db, h.dir, h.instance)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	section, files, assets, err := pluginbackup.Export(t.Context(), h.db, h.instance, h.dir, selected)
	if err != nil {
		t.Fatal(err)
	}
	return section, files, assets
}

func TestPluginBackupRoundTripAndPurgeSQLite(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	dbPath := filepath.Join(root, "plugin.db")
	t.Setenv("FROSTAGENT_DB_DRIVER", "sqlite")
	t.Setenv("FROSTAGENT_DB_DSN", dbPath)
	db, err := storage.Open(ctx, filepath.Join(root, "open"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	dirA := filepath.Join(root, "inst-a")
	dirB := filepath.Join(root, "inst-b")
	for _, dir := range []string{dirA, dirB} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"inst-a", "inst-b"} {
		if _, err := db.SQL.Exec(db.Bind(`INSERT INTO instances(id, name, created_at) VALUES (?, ?, ?)`), id, id, "2026-01-01T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	a := newHarness(t, db, dirA, "inst-a")
	ca := a.consumer("owner-a")
	cb := a.consumer("owner-b")
	shared := []byte("shared asset bytes for two owners")
	refA := seedClients(t, ctx, ca, "a", shared)
	refB := seedClients(t, ctx, cb, "b", shared)
	if err := a.quota.SetPluginLimit(ctx, "owner-a", 0); err != nil {
		t.Fatal(err)
	}

	section, files, assets := exportInstance(t, a, nil)
	if len(section.Plugins) != 2 {
		t.Fatalf("exported plugins = %+v", section.Plugins)
	}
	hasEmptyDir := false
	for _, dir := range section.Plugins[0].Dirs {
		if dir == "data/empty/a" {
			hasEmptyDir = true
		}
	}
	if !hasEmptyDir {
		t.Fatalf("exported directories = %+v", section.Plugins[0].Dirs)
	}
	if len(section.AssetBlobs) != 1 {
		t.Fatalf("shared asset not deduplicated: %+v", section.AssetBlobs)
	}
	if len(assets) != 1 {
		t.Fatalf("asset bytes count = %d, want 1", len(assets))
	}
	for member := range files {
		if strings.Contains(member, "/cache/") || strings.Contains(member, "/temp/") {
			t.Fatalf("cache/temp exported: %s", member)
		}
	}
	if _, _, _, err := pluginbackup.Export(ctx, db, "inst-a", dirA, []string{}); !errors.Is(err, pluginbackup.ErrInvalid) {
		t.Fatalf("explicit empty selection = %v", err)
	}
	if _, _, _, err := pluginbackup.Export(ctx, db, "inst-a", dirA, []string{"owner-a", "owner-a"}); !errors.Is(err, pluginbackup.ErrInvalid) {
		t.Fatalf("duplicate selection = %v", err)
	}
	// Selective export contains only owner-a and still includes the shared blob once.
	selSection, selFiles, selAssets := exportInstance(t, a, []string{"owner-a"})
	if len(selSection.Plugins) != 1 || selSection.Plugins[0].ID != "owner-a" || len(selFiles) == 0 || len(selAssets) != 1 {
		t.Fatalf("selective export = %+v files=%d assets=%d", selSection, len(selFiles), len(selAssets))
	}

	// Restore into an empty target instance.
	b := newHarness(t, db, dirB, "inst-b")
	if err := pluginbackup.ApplyToEmpty(ctx, db, "inst-b", dirB, section, files, assets); err != nil {
		t.Fatal(err)
	}
	cb2 := b.consumer("owner-a")
	// Reuse owner-a and owner-b definitions in target to verify reads.
	cbB := b.consumer("owner-b")
	if _, err := cb2.storage.Declare(ctx, declaration()); err != nil {
		t.Fatal(err)
	}
	rows, err := cb2.storage.Select(ctx, "items", pluginstorage.SelectRequest{})
	if err != nil || len(rows) != 1 || rows[0]["name"] != "a-row" {
		t.Fatalf("restored storage rows = %#v %v", rows, err)
	}
	value, err := cb2.storage.KVGet(ctx, "k-a")
	if err != nil || fmt.Sprint(value) == "" {
		t.Fatalf("restored kv = %#v %v", value, err)
	}
	if got, err := cb2.files.Read(ctx, "data/docs/a.txt"); err != nil || string(got) != "private-a" {
		t.Fatalf("restored file = %q %v", got, err)
	}
	if _, err := cb2.files.Read(ctx, "cache/a.bin"); !errors.Is(err, pluginresources.ErrNotFound) {
		t.Fatalf("cache unexpectedly restored: %v", err)
	}
	emptyDir := filepath.Join(dirB, "plugin-files", hex.EncodeToString([]byte("owner-a")), "data", "empty", "a")
	if info, err := os.Stat(emptyDir); err != nil || !info.IsDir() {
		t.Fatalf("restored empty directory = %v %v", info, err)
	}
	if got, err := cb2.assets.Get(ctx, refA); err != nil || !bytes.Equal(got, shared) {
		t.Fatalf("restored asset = %q %v", got, err)
	}
	if got, err := cbB.assets.Get(ctx, refB); err != nil || !bytes.Equal(got, shared) {
		t.Fatalf("restored shared asset = %q %v", got, err)
	}
	usage, err := b.quota.Usage(ctx)
	if err != nil || usage.AssetPhysicalBytes != int64(len(shared)) {
		t.Fatalf("restored usage = %+v %v", usage, err)
	}

	// Same-instance skip keeps target data; overwrite restores snapshot.
	if _, err := cb2.storage.Update(ctx, "items", map[string]any{"name": "a-row"}, map[string]any{"name": "changed"}); err != nil {
		t.Fatal(err)
	}
	if _, err := cbB.storage.Update(ctx, "items", map[string]any{"name": "b-row"}, map[string]any{"name": "b-changed"}); err != nil {
		t.Fatal(err)
	}
	// Explicit selection of only owner-a defaults omitted owner-b to skip.
	applied, err := pluginbackup.RestoreInto(ctx, db, "inst-b", dirB, section, files, assets,
		map[string]pluginbackup.RestorePolicy{"owner-a": pluginbackup.RestoreOverwrite})
	if err != nil || len(applied) != 1 || applied[0] != "owner-a" {
		t.Fatalf("explicit overwrite restore = %v, %v", applied, err)
	}
	rows, _ = cb2.storage.Select(ctx, "items", pluginstorage.SelectRequest{})
	if len(rows) != 1 || rows[0]["name"] != "a-row" {
		t.Fatalf("overwrite did not restore snapshot: %#v", rows)
	}
	rowsB, err := cbB.storage.Select(ctx, "items", pluginstorage.SelectRequest{})
	if err != nil || len(rowsB) != 1 || rowsB[0]["name"] != "b-changed" {
		t.Fatalf("omitted owner-b was not skipped: %#v %v", rowsB, err)
	}
	if _, err := cb2.storage.Update(ctx, "items", map[string]any{"name": "a-row"}, map[string]any{"name": "changed"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pluginbackup.RestoreInto(ctx, db, "inst-b", dirB, section, files, assets,
		map[string]pluginbackup.RestorePolicy{"owner-a": pluginbackup.RestoreSkip, "owner-b": pluginbackup.RestoreSkip}); err != nil {
		t.Fatal(err)
	}
	rows, _ = cb2.storage.Select(ctx, "items", pluginstorage.SelectRequest{})
	if len(rows) != 1 || rows[0]["name"] != "changed" {
		t.Fatalf("skip changed data: %#v", rows)
	}
	if _, err := cb2.storage.Update(ctx, "items", map[string]any{"name": "changed"}, map[string]any{"name": "a-row"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pluginbackup.RestoreInto(ctx, db, "inst-b", dirB, section, files, assets,
		map[string]pluginbackup.RestorePolicy{"owner-a": pluginbackup.RestoreMerge}); !errors.Is(err, pluginbackup.ErrMergeUnsupported) {
		t.Fatalf("merge outcome = %v", err)
	}
	// Downgrade rejection before mutation.
	if _, err := db.SQL.Exec(db.Bind(`UPDATE plugin_storage_owners SET storage_version=99 WHERE instance_id=? AND plugin_id=?`), "inst-b", "owner-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := pluginbackup.RestoreInto(ctx, db, "inst-b", dirB, section, files, assets, nil); !errors.Is(err, pluginbackup.ErrDowngrade) {
		t.Fatalf("downgrade outcome = %v", err)
	}
	if _, err := db.SQL.Exec(db.Bind(`UPDATE plugin_storage_owners SET storage_version=1 WHERE instance_id=? AND plugin_id=?`), "inst-b", "owner-a"); err != nil {
		t.Fatal(err)
	}

	// Purge owner-a keeps owner-b data and shared blob; purging owner-b removes the last blob file.
	if err := pluginbackup.PurgeOwnerData(ctx, db, "inst-b", dirB, "owner-a"); err != nil {
		t.Fatal(err)
	}
	if rows, err := cb2.storage.Select(ctx, "items", pluginstorage.SelectRequest{}); err == nil && len(rows) != 0 {
		// The old capability should see an empty recreated table only if declared;
		// after purge the table is gone until declaration.
		t.Fatalf("purged tables still readable: %#v", rows)
	}
	if got, err := cbB.assets.Get(ctx, refB); err != nil || !bytes.Equal(got, shared) {
		t.Fatalf("purge removed shared blob still referenced by owner-b: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dirB, "plugin-files", hex.EncodeToString([]byte("owner-a")))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("purged files directory remains: %v", err)
	}
	hash := sha256.Sum256(shared)
	blobPath := filepath.Join(dirB, "plugin-assets", hex.EncodeToString(hash[:]))
	if _, err := os.Stat(blobPath); err != nil {
		t.Fatalf("shared blob file missing after partial purge: %v", err)
	}
	if err := pluginbackup.PurgeOwnerData(ctx, db, "inst-b", dirB, "owner-b"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(blobPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("last asset blob file was not removed: %v", err)
	}
	usage, err = b.quota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if usage.InstanceBytes != 0 || usage.AssetPhysicalBytes != 0 {
		t.Fatalf("usage after purge = %+v", usage)
	}

	// Tamper detection: changing an asset byte must fail validation.
	tampered := make(map[string][]byte, len(assets))
	for name, data := range assets {
		tampered[name] = append([]byte(nil), data...)
	}
	for name := range tampered {
		tampered[name][0] ^= 0xff
	}
	if err := pluginbackup.ValidateSection(section, files, tampered); err == nil {
		t.Fatal("tampered asset bytes accepted")
	}
}

func rowName(t *testing.T, snapshot *pluginstorage.OwnerSnapshot) string {
	t.Helper()
	if snapshot == nil || len(snapshot.Tables) != 1 || len(snapshot.Tables[0].Rows) != 1 {
		t.Fatalf("unexpected snapshot tables: %+v", snapshot)
	}
	var name string
	if err := json.Unmarshal(snapshot.Tables[0].Rows[0]["name"], &name); err != nil {
		t.Fatal(err)
	}
	return name
}

func TestPluginBackupMergeCapabilitySQLite(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	dbPath := filepath.Join(root, "plugin.db")
	t.Setenv("FROSTAGENT_DB_DRIVER", "sqlite")
	t.Setenv("FROSTAGENT_DB_DSN", dbPath)
	db, err := storage.Open(ctx, filepath.Join(root, "open"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	dirA, dirB := filepath.Join(root, "inst-a"), filepath.Join(root, "inst-b")
	for _, dir := range []string{dirA, dirB} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"inst-a", "inst-b"} {
		if _, err := db.SQL.Exec(db.Bind(`INSERT INTO instances(id, name, created_at) VALUES (?, ?, ?)`), id, id, "2026-01-01T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	a := newHarness(t, db, dirA, "inst-a")
	ca := a.consumer("owner-a")
	cb := a.consumer("owner-b")
	shared := []byte("shared merge asset")
	seedClients(t, ctx, ca, "a", shared)
	seedClients(t, ctx, cb, "b", shared)
	section, files, assets := exportInstance(t, a, nil)
	for i := range section.Plugins {
		if section.Plugins[i].ID == "owner-a" {
			section.Plugins[i].Version = "1.0.0"
		}
	}

	b := newHarness(t, db, dirB, "inst-b")
	tbA := b.consumer("owner-a")
	tbB := b.consumer("owner-b")
	if err := pluginbackup.ApplyToEmpty(ctx, db, "inst-b", dirB, section, files, assets); err != nil {
		t.Fatal(err)
	}
	if _, err := tbA.storage.Update(ctx, "items", map[string]any{"name": "a-row"}, map[string]any{"name": "target-row"}); err != nil {
		t.Fatal(err)
	}
	if err := tbA.storage.KVSet(ctx, "current-only", map[string]any{"from": "current"}); err != nil {
		t.Fatal(err)
	}
	if _, err := tbB.storage.Update(ctx, "items", map[string]any{"name": "b-row"}, map[string]any{"name": "target-b"}); err != nil {
		t.Fatal(err)
	}

	failMerge := false
	badResult := ""
	mergeCalls := 0
	expectedCurrent := "target-row"
	lookup := func(pluginID string) (pluginbackup.MergeCapability, bool) {
		if pluginID != "owner-a" {
			return pluginbackup.MergeCapability{}, false
		}
		return pluginbackup.MergeCapability{
			SupportedVersion: 1,
			Merge: func(_ context.Context, current, incoming pluginbackup.OwnerData) (pluginbackup.OwnerData, error) {
				mergeCalls++
				if rowName(t, current.Storage) != expectedCurrent || rowName(t, incoming.Storage) != "a-row" {
					return pluginbackup.OwnerData{}, fmt.Errorf("unexpected merge inputs current=%s incoming=%s",
						rowName(t, current.Storage), rowName(t, incoming.Storage))
				}
				if failMerge {
					return pluginbackup.OwnerData{}, errors.New("synthetic merge failure")
				}
				if badResult == "identity" {
					incoming.PluginID = "owner-b"
					return incoming, nil
				}
				if badResult == "version" {
					incoming.PluginVersion = "9.9.9"
					return incoming, nil
				}
				if badResult == "resources" {
					incoming.Files = append(incoming.Files, pluginbackup.File{Path: "data/missing.txt", Size: 1, SHA256: strings.Repeat("0", 64)})
					return incoming, nil
				}
				snapshot := *incoming.Storage
				snapshot.Tables = append([]pluginstorage.TableSnapshot(nil), incoming.Storage.Tables...)
				snapshot.KV = append([]pluginstorage.KVPair(nil), incoming.Storage.KV...)
				for _, pair := range current.Storage.KV {
					found := false
					for _, existing := range snapshot.KV {
						if existing.Key == pair.Key {
							found = true
							break
						}
					}
					if !found {
						snapshot.KV = append(snapshot.KV, pair)
					}
				}
				hasMerged := false
				for _, pair := range snapshot.KV {
					if pair.Key == "merged" {
						hasMerged = true
						break
					}
				}
				if !hasMerged {
					snapshot.KV = append(snapshot.KV, pluginstorage.KVPair{Key: "merged", Value: json.RawMessage(`{"from":"test-merge"}`)})
				}
				incoming.Storage = &snapshot
				return incoming, nil
			},
		}, true
	}
	options := pluginbackup.RestoreOptions{MergeLookup: lookup}

	// Unrelated owner has no capability and is rejected.
	if _, err := pluginbackup.RestoreIntoWithOptions(ctx, db, "inst-b", dirB, section, files, assets,
		map[string]pluginbackup.RestorePolicy{"owner-b": pluginbackup.RestoreMerge}, options); !errors.Is(err, pluginbackup.ErrMergeUnsupported) {
		t.Fatalf("unrelated merge capability = %v", err)
	}

	applied, err := pluginbackup.RestoreIntoWithOptions(ctx, db, "inst-b", dirB, section, files, assets,
		map[string]pluginbackup.RestorePolicy{"owner-a": pluginbackup.RestoreMerge, "owner-b": pluginbackup.RestoreSkip}, options)
	if err != nil || len(applied) != 1 || applied[0] != "owner-a" || mergeCalls != 1 {
		t.Fatalf("merge apply = %v, %v calls=%d", applied, err, mergeCalls)
	}
	rows, err := tbA.storage.Select(ctx, "items", pluginstorage.SelectRequest{})
	if err != nil || len(rows) != 1 || rows[0]["name"] != "a-row" {
		t.Fatalf("merged rows = %#v %v", rows, err)
	}
	if kv, err := tbA.storage.KVGet(ctx, "merged"); err != nil || !strings.Contains(fmt.Sprint(kv), "test-merge") {
		t.Fatalf("merged kv = %#v %v", kv, err)
	}
	if kv, err := tbA.storage.KVGet(ctx, "current-only"); err != nil || !strings.Contains(fmt.Sprint(kv), "current") {
		t.Fatalf("merged current kv = %#v %v", kv, err)
	}
	if rows, err := tbB.storage.Select(ctx, "items", pluginstorage.SelectRequest{}); err != nil || len(rows) != 1 || rows[0]["name"] != "target-b" {
		t.Fatalf("skipped owner-b changed: %#v %v", rows, err)
	}

	// Merge growth is checked against configured quotas before commit.
	expectedCurrent = "a-row"
	growthLookup := func(pluginID string) (pluginbackup.MergeCapability, bool) {
		capability, ok := lookup(pluginID)
		if !ok {
			return pluginbackup.MergeCapability{}, false
		}
		baseMerge := capability.Merge
		capability.Merge = func(ctx context.Context, current, incoming pluginbackup.OwnerData) (pluginbackup.OwnerData, error) {
			out, err := baseMerge(ctx, current, incoming)
			if err != nil || out.Storage == nil {
				return out, err
			}
			snapshot := *out.Storage
			snapshot.KV = append(append([]pluginstorage.KVPair(nil), out.Storage.KV...),
				pluginstorage.KVPair{Key: "quota-growth", Value: json.RawMessage(`{"growth":"` + strings.Repeat("G", 256) + `"}`)})
			out.Storage = &snapshot
			return out, nil
		}
		return capability, true
	}
	growthOptions := pluginbackup.RestoreOptions{MergeLookup: growthLookup}
	if err := b.quota.SetPluginLimit(ctx, "owner-a", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := pluginbackup.RestoreIntoWithOptions(ctx, db, "inst-b", dirB, section, files, assets,
		map[string]pluginbackup.RestorePolicy{"owner-a": pluginbackup.RestoreMerge, "owner-b": pluginbackup.RestoreSkip}, growthOptions); !errors.Is(err, pluginquota.ErrQuotaExceeded) {
		t.Fatalf("merge quota outcome = %v", err)
	}
	if rows, err := tbA.storage.Select(ctx, "items", pluginstorage.SelectRequest{}); err != nil || len(rows) != 1 || rows[0]["name"] != "a-row" {
		t.Fatalf("quota-rejected merge changed target: %#v %v", rows, err)
	}
	if err := b.quota.SetPluginLimit(ctx, "owner-a", 0); err != nil {
		t.Fatal(err)
	}

	// Merge callback error and invalid result rollback/leave target unchanged.
	if _, err := tbA.storage.Update(ctx, "items", map[string]any{"name": "a-row"}, map[string]any{"name": "before-error"}); err != nil {
		t.Fatal(err)
	}
	expectedCurrent = "before-error"
	failMerge = true
	if _, err := pluginbackup.RestoreIntoWithOptions(ctx, db, "inst-b", dirB, section, files, assets,
		map[string]pluginbackup.RestorePolicy{"owner-a": pluginbackup.RestoreMerge, "owner-b": pluginbackup.RestoreSkip}, options); err == nil {
		t.Fatal("merge callback failure accepted")
	}
	failMerge = false
	for _, mode := range []string{"identity", "version", "resources"} {
		badResult = mode
		if _, err := pluginbackup.RestoreIntoWithOptions(ctx, db, "inst-b", dirB, section, files, assets,
			map[string]pluginbackup.RestorePolicy{"owner-a": pluginbackup.RestoreMerge, "owner-b": pluginbackup.RestoreSkip}, options); err == nil {
			t.Fatalf("invalid merge result %s accepted", mode)
		}
	}
	badResult = ""
	rows, _ = tbA.storage.Select(ctx, "items", pluginstorage.SelectRequest{})
	if len(rows) != 1 || rows[0]["name"] != "before-error" {
		t.Fatalf("failed merge changed data: %#v", rows)
	}

	// Declared supported version rejects an incoming snapshot above it even
	// when current > incoming downgrade check would allow the upgrade.
	// Re-point callback input expectation for the current state and incoming.
	v2Section := *section
	v2Plugins := append([]pluginbackup.Plugin(nil), section.Plugins...)
	for i := range v2Plugins {
		if v2Plugins[i].ID != "owner-a" {
			continue
		}
		snapshot := *v2Plugins[i].Storage
		snapshot.Version = 2
		v2Plugins[i].Storage = &snapshot
	}
	v2Section.Plugins = v2Plugins
	lookupNoCall := func(pluginID string) (pluginbackup.MergeCapability, bool) {
		if pluginID != "owner-a" {
			return pluginbackup.MergeCapability{}, false
		}
		return pluginbackup.MergeCapability{SupportedVersion: 1, Merge: func(context.Context, pluginbackup.OwnerData, pluginbackup.OwnerData) (pluginbackup.OwnerData, error) {
			t.Fatal("merge callback called despite unsupported version")
			return pluginbackup.OwnerData{}, nil
		}}, true
	}
	if _, err := pluginbackup.RestoreIntoWithOptions(ctx, db, "inst-b", dirB, &v2Section, files, assets,
		map[string]pluginbackup.RestorePolicy{"owner-a": pluginbackup.RestoreMerge, "owner-b": pluginbackup.RestoreSkip},
		pluginbackup.RestoreOptions{MergeLookup: lookupNoCall}); !errors.Is(err, pluginbackup.ErrVersion) {
		t.Fatalf("declared unsupported version = %v", err)
	}
}

func TestResidualEnabledIntentSurvivesSanitizationWithoutArtifact(t *testing.T) {
	raw := []byte(`{"revision":"legacy-residual","artifact":"","approvedDigest":"","enabled":false,"enabledIntent":true,"grants":["demo.echo"],"sessions":["synthetic"],"allSessions":false,"count":3,"audit":["disable"]}`)
	rec, err := artifacts.ParseLegacyBackupRecord(artifacts.Local, raw)
	if err != nil || rec.Installed || !rec.EnabledIntent || rec.Count != 3 {
		t.Fatalf("residual legacy record = %+v %v", rec, err)
	}
	data, err := artifacts.SanitizedRecordData(rec)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if strings.Contains(text, `"grants"`) || strings.Contains(text, "synthetic") || !strings.Contains(text, `"enabledIntent":true`) {
		t.Fatalf("sanitized residual intent = %s", text)
	}
}

func TestMalformedNullPrimarySchemaRejected(t *testing.T) {
	section := &pluginbackup.Section{FormatVersion: pluginbackup.FormatVersion, Plugins: []pluginbackup.Plugin{{
		ID: "owner-a",
		Storage: &pluginstorage.OwnerSnapshot{Version: 1, Tables: []pluginstorage.TableSnapshot{{
			Logical: "items",
			Schema:  `{"table":"items","primary":"id","fields":{"id":null}}`,
		}}},
	}}}
	if err := pluginbackup.ValidateSection(section, nil, nil); err == nil {
		t.Fatal("null primary schema accepted")
	}
}

func TestPluginBackupConcurrentWritesSQLite(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	db, err := storage.Open(ctx, filepath.Join(root, "open"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	dirA, dirB := filepath.Join(root, "a"), filepath.Join(root, "b")
	for _, dir := range []string{dirA, dirB} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"race-a", "race-b"} {
		if _, err := db.SQL.Exec(db.Bind(`INSERT INTO instances(id, name, created_at) VALUES (?, ?, ?)`), id, id, "2026-01-01T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	a := newHarness(t, db, dirA, "race-a")
	writer := a.consumer("writer")
	if _, err := writer.storage.Declare(ctx, declaration()); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.storage.Create(ctx, "items", map[string]any{"name": "start"}); err != nil {
		t.Fatal(err)
	}
	section, files, assets := exportInstance(t, a, nil)
	b := newHarness(t, db, dirB, "race-b")
	if err := pluginbackup.ApplyToEmpty(ctx, db, "race-b", dirB, section, files, assets); err != nil {
		t.Fatal(err)
	}
	consumerB := b.consumer("writer")
	errs := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 30; i++ {
			if _, err := writer.storage.Update(ctx, "items", map[string]any{"name": "start"}, map[string]any{"name": fmt.Sprintf("n-%d", i%3)}); err != nil {
				errs <- err
				return
			}
			if _, err := writer.files.Write(ctx, "data/live.txt", []byte(fmt.Sprintf("v-%d", i))); err != nil {
				errs <- err
				return
			}
			if err := writer.storage.KVSet(ctx, "live", map[string]any{"i": i}); err != nil {
				errs <- err
				return
			}
		}
		errs <- nil
	}()
	for i := 0; i < 20; i++ {
		hello, err := pluginbackup.Lock(db, dirA, "race-a")
		if err != nil {
			t.Fatal(err)
		}
		section, files, assets, err := pluginbackup.Export(ctx, db, "race-a", dirA, nil)
		hello()
		if err != nil {
			t.Fatal(err)
		}
		lockB, err := pluginbackup.Lock(db, dirB, "race-b")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pluginbackup.RestoreInto(ctx, db, "race-b", dirB, section, files, assets, nil); err != nil {
			lockB()
			t.Fatal(err)
		}
		lockB()
	}
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
	<-done
	// Target data remains readable and asset state is consistent.
	if _, err := consumerB.storage.Declare(ctx, declaration()); err != nil {
		t.Fatal(err)
	}
	rows, err := consumerB.storage.Select(ctx, "items", pluginstorage.SelectRequest{})
	if err != nil || len(rows) != 1 {
		t.Fatalf("target rows after race = %#v %v", rows, err)
	}
	usage, err := b.quota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if usage.AssetPhysicalBytes < 0 {
		t.Fatalf("invalid usage after race: %+v", usage)
	}
}

func postgresConfig(t *testing.T, base string) (storage.Config, func()) {
	t.Helper()
	parsed, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("fa_3c_pluginbackup_%d", time.Now().UnixNano())
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	cleanup := func() {
		if _, err := admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE`); err != nil {
			t.Error(err)
		}
		admin.Close()
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	return storage.Config{Backend: storage.Postgres, DSN: parsed.String()}, cleanup
}

func TestPluginBackupRoundTripPostgres(t *testing.T) {
	base := os.Getenv("FROSTAGENT_TEST_POSTGRES_DSN")
	if base == "" {
		t.Skip("FROSTAGENT_TEST_POSTGRES_DSN is unset")
	}
	config, cleanup := postgresConfig(t, base)
	defer cleanup()
	ctx := t.Context()
	root := t.TempDir()
	db, err := storage.OpenWithConfig(ctx, root, config)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	dirA, dirB := filepath.Join(root, "a"), filepath.Join(root, "b")
	for _, dir := range []string{dirA, dirB} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"pg-a", "pg-b"} {
		if _, err := db.SQL.Exec(db.Bind(`INSERT INTO instances(id, name, created_at) VALUES (?, ?, ?)`), id, id, "2026-01-01T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	a := newHarness(t, db, dirA, "pg-a")
	ca := a.consumer("owner-pg-a")
	cb := a.consumer("owner-pg-b")
	shared := []byte("postgres shared blob")
	refA := seedClients(t, ctx, ca, "pg-a", shared)
	refB := seedClients(t, ctx, cb, "pg-b", shared)
	section, files, assets := exportInstance(t, a, nil)
	b := newHarness(t, db, dirB, "pg-b")
	if err := pluginbackup.ApplyToEmpty(ctx, db, "pg-b", dirB, section, files, assets); err != nil {
		t.Fatal(err)
	}
	ta := b.consumer("owner-pg-a")
	tb := b.consumer("owner-pg-b")
	if _, err := ta.storage.Declare(ctx, declaration()); err != nil {
		t.Fatal(err)
	}
	rows, err := ta.storage.Select(ctx, "items", pluginstorage.SelectRequest{})
	if err != nil || len(rows) != 1 || rows[0]["name"] != "pg-a-row" {
		t.Fatalf("pg restored rows = %#v %v", rows, err)
	}
	if got, err := ta.assets.Get(ctx, refA); err != nil || !bytes.Equal(got, shared) {
		t.Fatalf("pg restored asset = %q %v", got, err)
	}
	if got, err := tb.assets.Get(ctx, refB); err != nil || !bytes.Equal(got, shared) {
		t.Fatalf("pg restored shared asset = %q %v", got, err)
	}
	if err := pluginbackup.PurgeOwnerData(ctx, db, "pg-b", dirB, "owner-pg-a"); err != nil {
		t.Fatal(err)
	}
	if got, err := tb.assets.Get(ctx, refB); err != nil || !bytes.Equal(got, shared) {
		t.Fatalf("pg purge lost shared blob: %q %v", got, err)
	}
	if err := pluginbackup.PurgeOwnerData(ctx, db, "pg-b", dirB, "owner-pg-b"); err != nil {
		t.Fatal(err)
	}
	usage, err := b.quota.Usage(ctx)
	if err != nil || usage.InstanceBytes != 0 {
		t.Fatalf("pg usage after purge = %+v %v", usage, err)
	}
}
