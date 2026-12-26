package pluginquota_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginquota"
	"github.com/GuaiZai233/FrostAgent/internal/pluginresources"
	"github.com/GuaiZai233/FrostAgent/internal/pluginstorage"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

type testClients struct {
	files   pluginresources.FilesClient
	assets  pluginresources.AssetsClient
	cache   pluginresources.CacheClient
	storage pluginstorage.Client
}

type testHarness struct {
	t        *testing.T
	db       *storage.DB
	dir      string
	instance string
	manager  *pluginlife.Manager
	quota    *pluginquota.Manager
	ownedDB  bool

	mu      sync.Mutex
	clients map[string]*testClients
	pending map[string]chan *testClients
}

func newHarness(t *testing.T, dir, instance string) *testHarness {
	t.Helper()
	db, err := storage.Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return newHarnessWithDB(t, db, dir, instance, true)
}

func newHarnessWithDB(t *testing.T, db *storage.DB, dir, instance string, ownedDB bool) *testHarness {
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
	h := &testHarness{
		t: t, db: db, dir: dir, instance: instance, manager: manager, quota: quota, ownedDB: ownedDB,
		clients: make(map[string]*testClients), pending: make(map[string]chan *testClients),
	}
	t.Cleanup(func() { h.close() })
	return h
}

func (h *testHarness) close() {
	h.mu.Lock()
	manager := h.manager
	h.manager = nil
	h.mu.Unlock()
	if manager != nil {
		_ = manager.Close()
	}
	if h.ownedDB {
		_ = h.db.Close()
		h.ownedDB = false
	}
}

func (h *testHarness) addConsumer(id string) *testClients {
	h.t.Helper()
	ready := make(chan *testClients, 1)
	def := pluginlife.Definition{
		ID: id, Version: "1", Source: pluginlife.Local,
		RequiresServices: []string{"storage", "files", "assets", "cache"},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			c := &testClients{
				files:   pluginresources.FilesForRun(run),
				assets:  pluginresources.AssetsForRun(run),
				cache:   pluginresources.CacheForRun(run),
				storage: pluginstorage.ForRun(run),
			}
			h.mu.Lock()
			h.clients[id] = c
			h.mu.Unlock()
			select {
			case ready <- c:
			default:
			}
			return nil
		},
	}
	if err := h.manager.Register(h.t.Context(), def, true); err != nil {
		h.t.Fatal(err)
	}
	select {
	case c := <-ready:
		return c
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
				"id":   "unsigned",
				"name": "string",
			},
			Options: pluginstorage.DefineOptions{Primary: "id", AutoInc: true},
		}},
	}
}

func payload(tag string, size int) []byte {
	out := make([]byte, size)
	seed := []byte(tag)
	for i := range out {
		out[i] = seed[i%len(seed)] ^ byte(i%251)
	}
	return out
}

func pluginUsage(snapshot pluginquota.Snapshot, id string) pluginquota.PluginUsage {
	for _, plugin := range snapshot.Plugins {
		if plugin.PluginID == id {
			return plugin
		}
	}
	return pluginquota.PluginUsage{PluginID: id}
}

func TestFilesNamespacePersistenceAndConfinement(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	h := newHarness(t, dir, "inst-files")
	a := h.addConsumer("owner-a")
	b := h.addConsumer("owner-b")

	data := []byte("hello private files")
	if _, err := a.files.Write(ctx, "data/docs/a.txt", data); err != nil {
		t.Fatal(err)
	}
	if got, err := a.files.Read(ctx, "data/docs/a.txt"); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read: %q %v", got, err)
	}
	if _, err := a.files.Write(ctx, "cache/blob.bin", []byte("cache")); err != nil {
		t.Fatal(err)
	}
	if _, err := a.files.Write(ctx, "default.txt", []byte("default root")); err != nil {
		t.Fatal(err)
	}
	if got, err := a.files.Read(ctx, "data/default.txt"); err != nil || string(got) != "default root" {
		t.Fatalf("default data root: %q %v", got, err)
	}
	if _, err := a.files.Write(ctx, "temp/scratch.bin", []byte("temp")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.files.Read(ctx, "data/docs/a.txt"); !errors.Is(err, pluginresources.ErrNotFound) {
		t.Fatalf("foreign namespace read error = %v", err)
	}
	items, err := b.files.List(ctx, "data")
	if err != nil || len(items) != 0 {
		t.Fatalf("foreign namespace listing = %#v %v", items, err)
	}
	entries, err := a.files.List(ctx, "data/docs")
	if err != nil || len(entries) != 1 || entries[0].Name != "a.txt" || entries[0].Path != "data/docs/a.txt" || entries[0].Dir || entries[0].Size != int64(len(data)) {
		t.Fatalf("list entries = %#v %v", entries, err)
	}
	if err := a.files.Move(ctx, "data/docs/a.txt", "data/docs/b.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.files.Read(ctx, "data/docs/a.txt"); !errors.Is(err, pluginresources.ErrNotFound) {
		t.Fatalf("moved source still readable: %v", err)
	}
	removed, err := a.files.Remove(ctx, "data/docs/b.txt")
	if err != nil || !removed {
		t.Fatalf("remove = %v %v", removed, err)
	}
	for _, bad := range []string{"../escape", "/absolute", "data/../../escape", "a\\b", "data//empty", "data/./same"} {
		if _, err := a.files.Write(ctx, bad, data); !errors.Is(err, pluginresources.ErrInvalidPath) {
			t.Fatalf("path %q accepted: %v", bad, err)
		}
	}
	if _, err := a.files.Read(ctx, "DATA/dir/a"); err == nil {
		t.Fatal("unexpected case-insensitive path acceptance")
	}

	// Symlink confinement: a link inside the private root cannot target a path
	// outside that root through os.Root.
	outside := t.TempDir()
	pluginDir := filepath.Join(dir, "plugin-files", fmt.Sprintf("%x", []byte("owner-a")))
	if err := os.MkdirAll(filepath.Join(pluginDir, "data"), 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(pluginDir, "data", "escape")
	if err := os.Symlink(outside, link); err == nil {
		if _, err := a.files.Write(ctx, "data/escape/out.txt", data); err == nil {
			t.Fatal("symlink escape write succeeded")
		}
	} else {
		t.Logf("symlink creation unavailable: %v", err)
	}

	// Recreate the data root and verify restart persistence, while temp/ is
	// cleared on provider activation.
	if _, err := a.files.Write(ctx, "data/keep.txt", data); err != nil {
		t.Fatal(err)
	}
	h.close()
	h2 := newHarness(t, dir, "inst-files")
	a2 := h2.addConsumer("owner-a")
	if got, err := a2.files.Read(ctx, "data/keep.txt"); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("persisted read: %q %v", got, err)
	}
	if _, err := a2.files.Read(ctx, "temp/scratch.bin"); !errors.Is(err, pluginresources.ErrNotFound) {
		t.Fatalf("temp root survived restart: %v", err)
	}
	if _, err := a2.files.Read(ctx, "cache/blob.bin"); err != nil {
		t.Fatalf("cache root persistence: %v", err)
	}
}

func TestFilesMoveAliasAndFailedRenamePreserveData(t *testing.T) {
	ctx := t.Context()
	t.Run("alias move preserves original", func(t *testing.T) {
		h := newHarness(t, t.TempDir(), "inst-move-alias")
		a := h.addConsumer("move-owner")
		original := []byte("original contents")
		if _, err := a.files.Write(ctx, "data/a.txt", original); err != nil {
			t.Fatal(err)
		}
		if err := a.files.Move(ctx, "a.txt", "data/a.txt"); err != nil {
			t.Fatalf("alias move: %v", err)
		}
		got, err := a.files.Read(ctx, "data/a.txt")
		if err != nil || !bytes.Equal(got, original) {
			t.Fatalf("alias move lost contents: got %q err=%v", got, err)
		}
		if _, err := a.files.Write(ctx, "data/b.txt", original); err != nil {
			t.Fatal(err)
		}
		if err := a.files.Move(ctx, "data/b.txt", "b.txt"); err != nil {
			t.Fatalf("reverse alias move: %v", err)
		}
		got, err = a.files.Read(ctx, "data/b.txt")
		if err != nil || !bytes.Equal(got, original) {
			t.Fatalf("reverse alias move lost contents: got %q err=%v", got, err)
		}
	})

	t.Run("replacement and failed rename preserve data", func(t *testing.T) {
		h := newHarness(t, t.TempDir(), "inst-move-data")
		a := h.addConsumer("move-owner")
		if _, err := a.files.Write(ctx, "data/source.txt", []byte("new")); err != nil {
			t.Fatal(err)
		}
		if _, err := a.files.Write(ctx, "data/target.txt", []byte("old")); err != nil {
			t.Fatal(err)
		}
		if err := a.files.Move(ctx, "data/source.txt", "data/target.txt"); err != nil {
			t.Fatalf("file replacement move: %v", err)
		}
		if got, err := a.files.Read(ctx, "data/target.txt"); err != nil || string(got) != "new" {
			t.Fatalf("file replacement target = %q err=%v", got, err)
		}
		if _, err := a.files.Read(ctx, "data/source.txt"); !errors.Is(err, pluginresources.ErrNotFound) {
			t.Fatalf("file replacement source still readable: %v", err)
		}
		if _, err := a.files.Write(ctx, "data/dir/child.txt", []byte("child")); err != nil {
			t.Fatal(err)
		}
		if _, err := a.files.Write(ctx, "data/keep.txt", []byte("keep")); err != nil {
			t.Fatal(err)
		}
		if err := a.files.Move(ctx, "data/dir", "data/keep.txt"); err == nil {
			t.Fatal("directory over existing file unexpectedly succeeded")
		}
		if got, err := a.files.Read(ctx, "data/keep.txt"); err != nil || string(got) != "keep" {
			t.Fatalf("failed rename lost target: %q err=%v", got, err)
		}
		if got, err := a.files.Read(ctx, "data/dir/child.txt"); err != nil || string(got) != "child" {
			t.Fatalf("failed rename lost source: %q err=%v", got, err)
		}
	})
}

func TestAssetsDedupReferencesAndIsolation(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	h := newHarness(t, dir, "inst-assets")
	a := h.addConsumer("owner-a")
	b := h.addConsumer("owner-b")
	blob := payload("shared", 2048)

	refA, err := a.assets.Put(ctx, blob)
	if err != nil {
		t.Fatal(err)
	}
	refB, err := b.assets.Put(ctx, blob)
	if err != nil {
		t.Fatal(err)
	}
	if refA == refB || len(refA) < 16 {
		t.Fatalf("reference IDs are not independent opaque values: %q %q", refA, refB)
	}
	if got, err := b.assets.Get(ctx, refB); err != nil || !bytes.Equal(got, blob) {
		t.Fatalf("asset get: %v", err)
	}
	if _, err := b.assets.Get(ctx, refA); !errors.Is(err, pluginresources.ErrNotFound) {
		t.Fatalf("foreign reference accessible: %v", err)
	}
	sum := sha256.Sum256(blob)
	if _, err := b.assets.Get(ctx, hex.EncodeToString(sum[:])); !errors.Is(err, pluginresources.ErrNotFound) {
		t.Fatalf("content hash granted access: %v", err)
	}
	if removed, err := b.assets.Remove(ctx, refA); err != nil || removed {
		t.Fatalf("foreign reference removal = %v %v", removed, err)
	}
	snapshot, err := h.quota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if pluginUsage(snapshot, "owner-a").AssetBytes != int64(len(blob)) ||
		pluginUsage(snapshot, "owner-b").AssetBytes != int64(len(blob)) ||
		snapshot.AssetPhysicalBytes != int64(len(blob)) {
		t.Fatalf("asset accounting: %+v", snapshot)
	}

	if removed, err := a.assets.Remove(ctx, refA); err != nil || !removed {
		t.Fatalf("release a: %v %v", removed, err)
	}
	if got, err := b.assets.Get(ctx, refB); err != nil || !bytes.Equal(got, blob) {
		t.Fatalf("shared blob lost after first release: %v", err)
	}
	if removed, err := b.assets.Remove(ctx, refB); err != nil || !removed {
		t.Fatalf("release b: %v %v", removed, err)
	}
	if _, err := b.assets.Get(ctx, refB); !errors.Is(err, pluginresources.ErrNotFound) {
		t.Fatalf("released reference still readable: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "plugin-assets"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("blob file survived last release: %d", len(entries))
	}

	// Same owner can hold multiple logical references to one physical blob.
	ref1, err := a.assets.Put(ctx, blob)
	if err != nil {
		t.Fatal(err)
	}
	ref2, err := a.assets.Put(ctx, blob)
	if err != nil {
		t.Fatal(err)
	}
	if ref1 == ref2 {
		t.Fatal("duplicate put reused reference ID")
	}
	snapshot, err = h.quota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if pluginUsage(snapshot, "owner-a").AssetBytes != 2*int64(len(blob)) || snapshot.AssetPhysicalBytes != int64(len(blob)) {
		t.Fatalf("logical vs physical accounting: %+v", snapshot)
	}

	// Physical dedup is per instance, never across instances.
	dir2 := t.TempDir()
	h2 := newHarnessWithDB(t, h.db, dir2, "inst-assets-other", false)
	c := h2.addConsumer("owner-a")
	refC, err := c.assets.Put(ctx, blob)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.assets.Get(ctx, refC); err != nil {
		t.Fatal(err)
	}
	if _, err := a.assets.Get(ctx, ref1); err != nil {
		t.Fatalf("instance isolation broke other instance: %v", err)
	}
	snapshot2, err := h2.quota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot2.AssetPhysicalBytes != int64(len(blob)) {
		t.Fatalf("other instance physical accounting: %+v", snapshot2)
	}
	if entries, err := os.ReadDir(filepath.Join(dir2, "plugin-assets")); err != nil || len(entries) != 1 {
		t.Fatalf("per-instance blob files: %d %v", len(entries), err)
	}
}

func TestAssetsCleanupUnreferencedLeftovers(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	h := newHarness(t, dir, "inst-assets-cleanup")
	a := h.addConsumer("owner-a")
	blob := payload("cleanup", 512)
	ref, err := a.assets.Put(ctx, blob)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(blob)
	hashHex := hex.EncodeToString(hash[:])
	orphan := filepath.Join(dir, "plugin-assets", strings.Repeat("0", 64))
	if err := os.WriteFile(orphan, []byte("orphan"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.SQL.ExecContext(ctx, h.db.Bind(`UPDATE plugin_asset_blobs SET ref_count = 99 WHERE instance_id = ? AND content_hash = ?`), h.instance, hashHex); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.SQL.ExecContext(ctx, h.db.Bind(`INSERT INTO plugin_asset_blobs (instance_id, content_hash, size, ref_count) VALUES (?, ?, 3, 0)`), h.instance, strings.Repeat("1", 64)); err != nil {
		t.Fatal(err)
	}
	h.close()
	h2 := newHarness(t, dir, "inst-assets-cleanup")
	a2 := h2.addConsumer("owner-a")
	if got, err := a2.assets.Get(ctx, ref); err != nil || !bytes.Equal(got, blob) {
		t.Fatalf("referenced blob lost during cleanup: %v", err)
	}
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan blob file survived cleanup: %v", err)
	}
	var refCount, zeroRows int
	if err := h2.db.SQL.QueryRow(h2.db.Bind(`SELECT ref_count FROM plugin_asset_blobs WHERE instance_id = ? AND content_hash = ?`), h2.instance, hashHex).Scan(&refCount); err != nil || refCount != 1 {
		t.Fatalf("reconciled ref_count = %d %v", refCount, err)
	}
	if err := h2.db.SQL.QueryRow(h2.db.Bind(`SELECT COUNT(*) FROM plugin_asset_blobs WHERE instance_id = ? AND ref_count = 0`), h2.instance).Scan(&zeroRows); err != nil || zeroRows != 0 {
		t.Fatalf("unreferenced blob rows survived cleanup: %d %v", zeroRows, err)
	}
}

func TestAssetsConcurrentReferenceRace(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, t.TempDir(), "inst-assets-race")
	a := h.addConsumer("owner-a")
	b := h.addConsumer("owner-b")
	blob := payload("race", 4096)

	type createdRef struct {
		owner string
		ref   string
	}
	const workers = 12
	refs := make(chan createdRef, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			owner := "owner-a"
			client := a
			if i%2 == 1 {
				owner = "owner-b"
				client = b
			}
			ref, err := client.assets.Put(ctx, blob)
			if err != nil {
				t.Errorf("put %d: %v", i, err)
				return
			}
			refs <- createdRef{owner: owner, ref: ref}
		}(i)
	}
	wg.Wait()
	close(refs)
	list := make([]createdRef, 0, workers)
	for item := range refs {
		list = append(list, item)
	}
	if len(list) != workers {
		t.Fatalf("successful puts = %d, want %d", len(list), workers)
	}
	var refCount int64
	if err := h.db.SQL.QueryRow(h.db.Bind(`SELECT ref_count FROM plugin_asset_blobs WHERE instance_id=? AND content_hash IS NOT NULL`), h.instance).Scan(&refCount); err != nil {
		t.Fatal(err)
	}
	if refCount != workers {
		t.Fatalf("ref_count = %d, want %d", refCount, workers)
	}
	snapshot, err := h.quota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.AssetPhysicalBytes != int64(len(blob)) {
		t.Fatalf("physical bytes = %d", snapshot.AssetPhysicalBytes)
	}
	for i, item := range list {
		client := a
		if item.owner == "owner-b" {
			client = b
		}
		if removed, err := client.assets.Remove(ctx, item.ref); err != nil || !removed {
			t.Fatalf("remove %d: %v %v", i, removed, err)
		}
	}
	snapshot, err = h.quota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.AssetPhysicalBytes != 0 || pluginUsage(snapshot, "owner-a").AssetBytes != 0 || pluginUsage(snapshot, "owner-b").AssetBytes != 0 {
		t.Fatalf("asset usage after releases: %+v", snapshot)
	}
	entries, err := os.ReadDir(filepath.Join(h.dir, "plugin-assets"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("blob file survived concurrent releases: %d", len(entries))
	}
}

func TestCacheTTLIsolationAndKvIndependence(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	h := newHarness(t, dir, "inst-cache")
	a := h.addConsumer("owner-a")
	b := h.addConsumer("owner-b")

	if err := a.cache.Set(ctx, "state", map[string]any{"theme": "dark"}, 0); err != nil {
		t.Fatal(err)
	}
	value, err := a.cache.Get(ctx, "state")
	if err != nil {
		t.Fatal(err)
	}
	obj, ok := value.(map[string]any)
	if !ok || obj["theme"] != "dark" {
		t.Fatalf("cache value = %#v", value)
	}
	if foreign, err := b.cache.Get(ctx, "state"); err != nil || foreign != nil {
		t.Fatalf("foreign cache value = %#v %v", foreign, err)
	}
	if err := a.cache.Set(ctx, "short", "value", 30); err != nil {
		t.Fatal(err)
	}
	if got, err := a.cache.Get(ctx, "short"); err != nil || got != "value" {
		t.Fatalf("fresh ttl value = %#v %v", got, err)
	}
	time.Sleep(90 * time.Millisecond)
	if got, err := a.cache.Get(ctx, "short"); err != nil || got != nil {
		t.Fatalf("expired ttl value = %#v %v", got, err)
	}
	if err := a.storage.KVSet(ctx, "state", "kv-value"); err != nil {
		t.Fatal(err)
	}
	if err := a.cache.Set(ctx, "other", "cached", 0); err != nil {
		t.Fatal(err)
	}
	if count, err := a.cache.Clear(ctx); err != nil || count != 2 {
		t.Fatalf("clear count = %d %v", count, err)
	}
	if kv, err := a.storage.KVGet(ctx, "state"); err != nil || kv != "kv-value" {
		t.Fatalf("cache clear disturbed KV: %#v %v", kv, err)
	}
	if err := b.cache.Set(ctx, "state", "b-only", 0); err != nil {
		t.Fatal(err)
	}
	if err := a.cache.Set(ctx, "deleted", 1, 0); err != nil {
		t.Fatal(err)
	}
	if removed, err := a.cache.Delete(ctx, "deleted"); err != nil || !removed {
		t.Fatalf("delete = %v %v", removed, err)
	}
	if removed, err := a.cache.Delete(ctx, "deleted"); err != nil || removed {
		t.Fatalf("second delete = %v %v", removed, err)
	}
	h.close()
	h2 := newHarness(t, dir, "inst-cache")
	a2 := h2.addConsumer("owner-a")
	if got, err := a2.cache.Get(ctx, "state"); err != nil || got != nil {
		t.Fatalf("cache persisted across restart: %#v %v", got, err)
	}
	if kv, err := a2.storage.KVGet(ctx, "state"); err != nil || kv != "kv-value" {
		t.Fatalf("KV lost across restart: %#v %v", kv, err)
	}
}

func TestQuotaGrowthSameSizeShrinkAndAtomicity(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	h := newHarness(t, dir, "inst-quota")
	a := h.addConsumer("owner-a")

	// Unlimited by default.
	baseline, err := h.quota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if baseline.InstanceLimitBytes != 0 || pluginUsage(baseline, "owner-a").LimitBytes != 0 {
		t.Fatalf("default limits are not unlimited: %+v", baseline)
	}
	if _, err := a.storage.Declare(ctx, declaration()); err != nil {
		t.Fatal(err)
	}
	baseline, err = h.quota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	start := pluginUsage(baseline, "owner-a").TotalBytes
	if err := h.quota.SetPluginLimit(ctx, "owner-a", start+100); err != nil {
		t.Fatal(err)
	}
	if err := a.files.Mkdir(ctx, "data/docs"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.files.Write(ctx, "data/docs/limit.bin", bytes.Repeat([]byte("a"), 100)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.files.Write(ctx, "data/docs/over.bin", []byte("x")); !errors.Is(err, pluginquota.ErrQuotaExceeded) {
		t.Fatalf("growth beyond plugin quota = %v", err)
	}
	if _, err := a.files.Read(ctx, "data/docs/over.bin"); !errors.Is(err, pluginresources.ErrNotFound) {
		t.Fatalf("rejected write left a file: %v", err)
	}
	// Read and list stay allowed at quota.
	if got, err := a.files.Read(ctx, "data/docs/limit.bin"); err != nil || len(got) != 100 {
		t.Fatalf("read at quota: %d %v", len(got), err)
	}
	if _, err := a.files.List(ctx, "data/docs"); err != nil {
		t.Fatal(err)
	}
	// Same-size rewrite and shrinking are allowed.
	if _, err := a.files.Write(ctx, "data/docs/limit.bin", bytes.Repeat([]byte("b"), 100)); err != nil {
		t.Fatalf("same-size write: %v", err)
	}
	if _, err := a.files.Write(ctx, "data/docs/limit.bin", bytes.Repeat([]byte("c"), 80)); err != nil {
		t.Fatalf("shrink write: %v", err)
	}
	if _, err := a.files.Write(ctx, "data/docs/limit.bin", bytes.Repeat([]byte("d"), 90)); err != nil {
		t.Fatalf("growth under quota: %v", err)
	}
	// Lower the cap below current usage: still allow same-size/shrink/delete,
	// reject further growth.
	if err := h.quota.SetPluginLimit(ctx, "owner-a", start+50); err != nil {
		t.Fatal(err)
	}
	if _, err := a.files.Write(ctx, "data/docs/limit.bin", bytes.Repeat([]byte("e"), 90)); err != nil {
		t.Fatalf("same-size at over quota: %v", err)
	}
	if _, err := a.files.Write(ctx, "data/docs/limit.bin", bytes.Repeat([]byte("f"), 70)); err != nil {
		t.Fatalf("shrink at over quota: %v", err)
	}
	if _, err := a.files.Write(ctx, "data/docs/limit.bin", bytes.Repeat([]byte("g"), 71)); !errors.Is(err, pluginquota.ErrQuotaExceeded) {
		t.Fatalf("growth over quota = %v", err)
	}
	if removed, err := a.files.Remove(ctx, "data/docs/limit.bin"); err != nil || !removed {
		t.Fatalf("delete at over quota = %v %v", removed, err)
	}

	// Storage DB rows roll back atomically when a write would grow past the cap.
	if err := h.quota.SetPluginLimit(ctx, "owner-a", 50); err != nil {
		t.Fatal(err)
	}
	// Current usage is baseline DB/KV (zero rows) after deleting the file.
	if _, err := a.storage.Create(ctx, "items", map[string]any{"name": strings.Repeat("x", 60)}); !errors.Is(err, pluginquota.ErrQuotaExceeded) {
		t.Fatalf("storage growth over quota = %v", err)
	}
	rows, err := a.storage.Select(ctx, "items", pluginstorage.SelectRequest{})
	if err != nil || len(rows) != 0 {
		t.Fatalf("rejected create left rows: %#v %v", rows, err)
	}
	row, err := a.storage.Create(ctx, "items", map[string]any{"name": strings.Repeat("y", 30)})
	if err != nil {
		t.Fatal(err)
	}
	id := row["id"]
	if _, err := a.storage.Update(ctx, "items", map[string]any{"id": id}, map[string]any{"name": strings.Repeat("z", 60)}); !errors.Is(err, pluginquota.ErrQuotaExceeded) {
		t.Fatalf("storage update over quota = %v", err)
	}
	rows, err = a.storage.Select(ctx, "items", pluginstorage.SelectRequest{})
	if err != nil || len(rows) != 1 || rows[0]["name"] != strings.Repeat("y", 30) {
		t.Fatalf("rejected update changed row: %#v %v", rows, err)
	}
	if _, err := a.storage.Update(ctx, "items", map[string]any{"id": id}, map[string]any{"name": strings.Repeat("w", 30)}); err != nil {
		t.Fatalf("storage same-size update: %v", err)
	}
	if _, err := a.storage.Update(ctx, "items", map[string]any{"id": id}, map[string]any{"name": "short"}); err != nil {
		t.Fatalf("storage shrink update: %v", err)
	}
	// Batch rollback: the whole transaction is rejected if any growth exceeds.
	if _, err := a.storage.Batch(ctx, []pluginstorage.Operation{
		{Op: "create", Table: "items", Values: map[string]any{"name": "ok"}},
		{Op: "create", Table: "items", Values: map[string]any{"name": strings.Repeat("q", 80)}},
	}); !errors.Is(err, pluginquota.ErrQuotaExceeded) {
		t.Fatalf("batch over quota = %v", err)
	}
	rows, err = a.storage.Select(ctx, "items", pluginstorage.SelectRequest{})
	if err != nil || len(rows) != 1 {
		t.Fatalf("rejected batch left rows: %#v %v", rows, err)
	}
	// KV growth uses the same account and rolls back.
	beforeKV, err := h.quota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.quota.SetPluginLimit(ctx, "owner-a", pluginUsage(beforeKV, "owner-a").TotalBytes+10); err != nil {
		t.Fatal(err)
	}
	if err := a.storage.KVSet(ctx, "oversized", strings.Repeat("k", 40)); !errors.Is(err, pluginquota.ErrQuotaExceeded) {
		t.Fatalf("KV growth over quota = %v", err)
	}
	if value, err := a.storage.KVGet(ctx, "oversized"); err != nil || value != nil {
		t.Fatalf("rejected KV write persisted: %#v %v", value, err)
	}
	// Assets also reject growth before creating any metadata/file.
	if _, err := a.assets.Put(ctx, payload("too-big", 40)); !errors.Is(err, pluginquota.ErrQuotaExceeded) {
		t.Fatalf("asset growth over quota = %v", err)
	}
}

func TestQuotaSharedAcrossServicesConcurrentlyAndRestart(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	h := newHarness(t, dir, "inst-shared")
	a := h.addConsumer("owner-a")
	b := h.addConsumer("owner-b")
	if _, err := a.storage.Declare(ctx, declaration()); err != nil {
		t.Fatal(err)
	}
	baseline, err := h.quota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	limit := baseline.InstanceBytes + 300
	if err := h.quota.SetInstanceLimit(ctx, limit); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	successes := 0
	rejects := 0
	for i := 0; i < 4; i++ {
		wg.Add(3)
		go func(i int) {
			defer wg.Done()
			_, err := a.files.Write(ctx, fmt.Sprintf("data/f%d.bin", i), payload(fmt.Sprintf("f%d", i), 128))
			recordQuotaResult(t, err, &mu, &successes, &rejects)
		}(i)
		go func(i int) {
			defer wg.Done()
			_, err := b.assets.Put(ctx, payload(fmt.Sprintf("a%d", i), 128))
			recordQuotaResult(t, err, &mu, &successes, &rejects)
		}(i)
		go func(i int) {
			defer wg.Done()
			err := a.storage.KVSet(ctx, fmt.Sprintf("kv%d", i), strings.Repeat(string(rune('a'+i)), 128))
			recordQuotaResult(t, err, &mu, &successes, &rejects) // KVSet returns error
		}(i)
	}
	wg.Wait()
	if successes == 0 || rejects == 0 {
		t.Fatalf("competition did not exercise both outcomes: successes=%d rejects=%d", successes, rejects)
	}
	snapshot, err := h.quota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.InstanceBytes > limit {
		t.Fatalf("concurrent writes overran instance limit: %d > %d", snapshot.InstanceBytes, limit)
	}
	if snapshot.InstanceBytes == 0 {
		t.Fatalf("no usage recorded: %+v", snapshot)
	}
	nonAsset := pluginUsage(snapshot, "owner-a").TotalBytes + pluginUsage(snapshot, "owner-b").TotalBytes -
		pluginUsage(snapshot, "owner-a").AssetBytes - pluginUsage(snapshot, "owner-b").AssetBytes
	if nonAsset+snapshot.AssetPhysicalBytes != snapshot.InstanceBytes {
		// The instance total counts physical assets once; verify components add up.
		t.Fatalf("component accounting mismatch: %+v", snapshot)
	}

	// Trusted limits persist and restart-safe usage is recomputed from durable
	// storage, files and asset metadata.
	h.close()
	h2 := newHarness(t, dir, "inst-shared")
	limits, err := h2.quota.Limits(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if limits.InstanceBytes != limit {
		t.Fatalf("instance limit after restart = %d, want %d", limits.InstanceBytes, limit)
	}
	reopened, err := h2.quota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if reopened.InstanceBytes != snapshot.InstanceBytes || reopened.AssetPhysicalBytes != snapshot.AssetPhysicalBytes {
		t.Fatalf("usage changed across restart: before=%+v after=%+v", snapshot, reopened)
	}
	a2 := h2.addConsumer("owner-a")
	if _, err := a2.files.Write(ctx, "data/after-restart.bin", payload("after", 200)); !errors.Is(err, pluginquota.ErrQuotaExceeded) {
		t.Fatalf("restarted quota did not reject growth: %v", err)
	}
	// Trusted host can raise the limit; guest has no such operation.
	if err := h2.quota.SetInstanceLimit(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := a2.files.Write(ctx, "data/after-restart.bin", payload("after", 200)); err != nil {
		t.Fatalf("raised quota rejected growth: %v", err)
	}
}

func recordQuotaResult(t *testing.T, err error, mu *sync.Mutex, successes, rejects *int) {
	t.Helper()
	mu.Lock()
	defer mu.Unlock()
	if err == nil {
		*successes = *successes + 1
		return
	}
	if errors.Is(err, pluginquota.ErrQuotaExceeded) {
		*rejects = *rejects + 1
		return
	}
	t.Errorf("unexpected concurrent error: %v", err)
}

func testQuoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func ownerVersionFromDB(t *testing.T, h *testHarness, plugin string) int {
	t.Helper()
	var version int
	if err := h.db.SQL.QueryRow(h.db.Bind(`SELECT storage_version FROM plugin_storage_owners WHERE instance_id = ? AND plugin_id = ?`), h.instance, plugin).Scan(&version); err != nil {
		t.Fatal(err)
	}
	return version
}

func columnExists(t *testing.T, h *testHarness, plugin, logical, column string) bool {
	t.Helper()
	physical := storage.PluginStoragePhysicalTable(h.instance, plugin, logical)
	if h.db.Backend == storage.Postgres {
		var count int
		if err := h.db.SQL.QueryRow(h.db.Bind(`SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = ? AND column_name = ?`), physical, column).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count > 0
	}
	rows, err := h.db.SQL.QueryContext(context.Background(), `PRAGMA table_info(`+testQuoteIdent(physical)+`)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, pk int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &pk); err != nil {
			t.Fatal(err)
		}
		if name == column {
			return true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return false
}

func runSchemaQuotaEnforcement(t *testing.T, db *storage.DB, dir, instance string) {
	t.Helper()
	ctx := t.Context()
	h := newHarnessWithDB(t, db, dir, instance, false)
	a := h.addConsumer("schema-owner")
	options := pluginstorage.DefineOptions{Primary: "id", AutoInc: true}
	initialFields := map[string]any{"id": "unsigned", "name": "string"}
	if _, err := a.storage.Define(ctx, "items", initialFields, options); err != nil {
		t.Fatal(err)
	}
	longName := strings.Repeat("a", 40)
	if _, err := a.storage.Create(ctx, "items", map[string]any{"name": longName}); err != nil {
		t.Fatal(err)
	}
	baseline, err := h.quota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	baselineTotal := pluginUsage(baseline, "schema-owner").TotalBytes
	if baselineTotal == 0 {
		t.Fatal("baseline row usage was not accounted")
	}
	if err := h.quota.SetPluginLimit(ctx, "schema-owner", baselineTotal+20); err != nil {
		t.Fatal(err)
	}

	// Safe add without data growth is allowed; usage after the shape change must
	// still work on PostgreSQL without a stale cached SELECT * plan.
	withNote := map[string]any{"id": "unsigned", "name": "string", "note": map[string]any{"type": "string", "nullable": true}}
	if _, err := a.storage.Define(ctx, "items", withNote, options); err != nil {
		t.Fatalf("same-size safe add: %v", err)
	}
	if !columnExists(t, h, "schema-owner", "items", "note") {
		t.Fatal("nullable column was not added")
	}
	afterShape, err := h.quota.Usage(ctx)
	if err != nil {
		t.Fatalf("usage after shape change: %v", err)
	}
	if pluginUsage(afterShape, "schema-owner").TotalBytes != baselineTotal {
		t.Fatalf("nullable add changed usage: %+v", afterShape)
	}

	// Safe add with a large default on populated rows grows DB bytes and must
	// roll back both DDL and catalog when it exceeds the cap.
	withLargeDefault := map[string]any{
		"id":   "unsigned",
		"name": "string",
		"note": map[string]any{"type": "string", "nullable": true},
		"blob": map[string]any{"type": "string", "default": strings.Repeat("x", 100)},
	}
	if _, err := a.storage.Define(ctx, "items", withLargeDefault, options); !errors.Is(err, pluginquota.ErrQuotaExceeded) {
		t.Fatalf("large default define error = %v", err)
	}
	if version := ownerVersionFromDB(t, h, "schema-owner"); version != 1 {
		t.Fatalf("failed define changed version to %d", version)
	}
	if columnExists(t, h, "schema-owner", "items", "blob") {
		t.Fatal("failed define left blob column behind")
	}
	if rows, err := a.storage.Select(ctx, "items", pluginstorage.SelectRequest{}); err != nil || len(rows) != 1 || rows[0]["name"] != longName {
		t.Fatalf("failed define changed data: %#v %v", rows, err)
	}

	// Multi-version declare: v2 shrinks data while over cap (allowed), then v3
	// grows via transform and safe DDL on populated rows (rejected). v2 must stay
	// committed while v3's DDL/data/catalog/version roll back.
	if err := h.quota.SetPluginLimit(ctx, "schema-owner", 10); err != nil {
		t.Fatal(err)
	}
	finalFields := map[string]any{
		"id":   "unsigned",
		"name": "string",
		"note": map[string]any{"type": "string", "nullable": true},
		"pad":  map[string]any{"type": "string", "default": strings.Repeat("p", 100)},
	}
	req := pluginstorage.DeclareRequest{
		StorageVersion: 3,
		Tables:         []pluginstorage.TableDeclaration{{Table: "items", Fields: finalFields, Options: options}},
		Migrations: []pluginstorage.Migration{
			{Version: 2, Steps: []pluginstorage.MigrationStep{{Op: "transform", Table: "items", Field: "name", Action: "set", Value: "short"}}},
			{Version: 3, Steps: []pluginstorage.MigrationStep{{Op: "transform", Table: "items", Field: "name", Action: "set", Value: strings.Repeat("z", 80)}}},
		},
	}
	if _, err := a.storage.Declare(ctx, req); !errors.Is(err, pluginquota.ErrQuotaExceeded) {
		t.Fatalf("growth declare error = %v", err)
	}
	if version := ownerVersionFromDB(t, h, "schema-owner"); version != 2 {
		t.Fatalf("declare failure did not retain committed v2: version=%d", version)
	}
	if columnExists(t, h, "schema-owner", "items", "pad") {
		t.Fatal("failed final migration left DDL behind")
	}
	rows, err := a.storage.Select(ctx, "items", pluginstorage.SelectRequest{})
	if err != nil || len(rows) != 1 || rows[0]["name"] != "short" {
		t.Fatalf("v2 data not retained after v3 rollback: %#v %v", rows, err)
	}
	afterFailure, err := h.quota.Usage(ctx)
	if err != nil {
		t.Fatalf("usage after failed migration: %v", err)
	}
	if pluginUsage(afterFailure, "schema-owner").DatabaseBytes != 13 || pluginUsage(afterFailure, "schema-owner").TotalBytes != 13 {
		t.Fatalf("usage after v2 shrink/v3 rollback = %+v", afterFailure)
	}
}

func TestSchemaQuotaEnforcementSQLiteAndPostgres(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		ctx := t.Context()
		dir := t.TempDir()
		db, err := storage.Open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		runSchemaQuotaEnforcement(t, db, dir, "inst-schema-sqlite")
	})
	t.Run("postgres", func(t *testing.T) {
		base := os.Getenv("FROSTAGENT_TEST_POSTGRES_DSN")
		if base == "" {
			t.Skip("FROSTAGENT_TEST_POSTGRES_DSN is unset")
		}
		config, cleanup := postgresConfig(t, base)
		defer cleanup()
		ctx := t.Context()
		dir := t.TempDir()
		db, err := storage.OpenWithConfig(ctx, dir, config)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		runSchemaQuotaEnforcement(t, db, dir, "inst-schema-pg")
	})
}

func runUnlimitedNoScan(t *testing.T, db *storage.DB, dir, instance string) {
	t.Helper()
	ctx := t.Context()
	h := newHarnessWithDB(t, db, dir, instance, false)
	a := h.addConsumer("noscan-owner")
	options := pluginstorage.DefineOptions{Primary: "id", AutoInc: true}
	if _, err := a.storage.Define(ctx, "items", map[string]any{"id": "unsigned", "name": "string"}, options); err != nil {
		t.Fatal(err)
	}
	if _, err := a.storage.Create(ctx, "items", map[string]any{"name": "row"}); err != nil {
		t.Fatal(err)
	}
	if err := h.quota.SetPluginLimit(ctx, "noscan-owner", 12345); err != nil {
		t.Fatal(err)
	}
	physical := storage.PluginStoragePhysicalTable(h.instance, "noscan-owner", "items")
	if _, err := h.db.SQL.ExecContext(ctx, `DROP TABLE `+testQuoteIdent(physical)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.quota.Usage(ctx); err == nil {
		t.Fatal("usage should fail when a cataloged physical table is missing")
	}
	limits, err := h.quota.Limits(ctx)
	if err != nil {
		t.Fatalf("Limits scanned data: %v", err)
	}
	if limits.PluginBytes["noscan-owner"] != 12345 {
		t.Fatalf("limits mismatch: %+v", limits)
	}
	// Unlimited default bypasses the expensive scan path in all services, so
	// writes succeed even though on-demand usage would fail.
	if err := h.quota.SetPluginLimit(ctx, "noscan-owner", 0); err != nil {
		t.Fatal(err)
	}
	if err := a.storage.KVSet(ctx, "k", "v"); err != nil {
		t.Fatalf("unlimited storage write scanned data: %v", err)
	}
	if _, err := a.files.Write(ctx, "data/x.bin", []byte("abc")); err != nil {
		t.Fatalf("unlimited files write scanned data: %v", err)
	}
	if _, err := a.assets.Put(ctx, []byte("asset")); err != nil {
		t.Fatalf("unlimited assets write scanned data: %v", err)
	}
}

func TestUnlimitedWritesAndLimitsAvoidDataScans(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		ctx := t.Context()
		dir := t.TempDir()
		db, err := storage.Open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		runUnlimitedNoScan(t, db, dir, "inst-noscan-sqlite")
	})
	t.Run("postgres", func(t *testing.T) {
		base := os.Getenv("FROSTAGENT_TEST_POSTGRES_DSN")
		if base == "" {
			t.Skip("FROSTAGENT_TEST_POSTGRES_DSN is unset")
		}
		config, cleanup := postgresConfig(t, base)
		defer cleanup()
		ctx := t.Context()
		dir := t.TempDir()
		db, err := storage.OpenWithConfig(ctx, dir, config)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		runUnlimitedNoScan(t, db, dir, "inst-noscan-pg")
	})
}

func TestResourceMetadataDeletionWithoutStorageCatalog(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, t.TempDir(), "inst-res-delete")
	a := h.addConsumer("owner-a")
	blob := payload("delete", 256)
	if _, err := a.assets.Put(ctx, blob); err != nil {
		t.Fatal(err)
	}
	if err := h.quota.SetInstanceLimit(ctx, 1024); err != nil {
		t.Fatal(err)
	}
	// Complete backup recognizes verified plugin resource metadata.
	if err := h.db.RequireNativeSchema(ctx, "create complete instance backup"); err != nil {
		t.Fatalf("complete backup rejected plugin resource metadata: %v", err)
	}
	if _, err := h.db.SQL.ExecContext(ctx, h.db.Bind(`INSERT INTO instances(id, name, created_at) VALUES (?, ?, ?)`), h.instance, "res-delete", "2026-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if err := h.db.PrepareDeletion(ctx, h.instance, 1); err != nil {
		t.Fatal(err)
	}
	if err := h.db.ConfirmDeletion(ctx, h.instance); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{storage.PluginAssetBlobsTable, storage.PluginAssetRefsTable, storage.PluginResourceQuotasTable} {
		var count int
		if err := h.db.SQL.QueryRowContext(ctx, h.db.Bind(`SELECT COUNT(*) FROM `+table+` WHERE instance_id = ?`), h.instance).Scan(&count); err != nil || count != 0 {
			t.Fatalf("resource metadata table %s survived deletion: %d %v", table, count, err)
		}
	}
}

func TestPostgresResourceQuotaAndDeletion(t *testing.T) {
	base := os.Getenv("FROSTAGENT_TEST_POSTGRES_DSN")
	if base == "" {
		t.Skip("FROSTAGENT_TEST_POSTGRES_DSN is unset")
	}
	config, cleanup := postgresConfig(t, base)
	defer cleanup()
	ctx := t.Context()
	dir := t.TempDir()
	db, err := storage.OpenWithConfig(ctx, dir, config)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := newHarnessWithDB(t, db, dir, "inst-pg-res", false)
	a := h.addConsumer("owner-a")
	b := h.addConsumer("owner-b")
	if _, err := a.storage.Declare(ctx, declaration()); err != nil {
		t.Fatal(err)
	}
	if _, err := a.files.Write(ctx, "data/pg.txt", []byte("postgres files")); err != nil {
		t.Fatal(err)
	}
	blob := payload("pg", 1024)
	refA, err := a.assets.Put(ctx, blob)
	if err != nil {
		t.Fatal(err)
	}
	refB, err := b.assets.Put(ctx, blob)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.assets.Get(ctx, refA); !errors.Is(err, pluginresources.ErrNotFound) {
		t.Fatalf("cross-owner asset get: %v", err)
	}
	if got, err := b.assets.Get(ctx, refB); err != nil || !bytes.Equal(got, blob) {
		t.Fatalf("pg asset get: %v", err)
	}
	if err := a.storage.KVSet(ctx, "k", strings.Repeat("v", 20)); err != nil {
		t.Fatal(err)
	}
	snapshot, err := h.quota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.AssetPhysicalBytes != int64(len(blob)) || pluginUsage(snapshot, "owner-a").AssetBytes != int64(len(blob)) ||
		pluginUsage(snapshot, "owner-a").FileBytes != int64(len("postgres files")) {
		t.Fatalf("pg usage = %+v", snapshot)
	}
	// Complete backup recognizes verified plugin resource data.
	if err := db.RequireNativeSchema(ctx, "create complete instance backup"); err != nil {
		t.Fatalf("complete backup rejected plugin resource data: %v", err)
	}
	if err := h.quota.SetPluginLimit(ctx, "owner-a", pluginUsage(snapshot, "owner-a").TotalBytes); err != nil {
		t.Fatal(err)
	}
	if _, err := a.files.Write(ctx, "data/pg-more.txt", []byte("x")); !errors.Is(err, pluginquota.ErrQuotaExceeded) {
		t.Fatalf("pg quota growth = %v", err)
	}
	if _, err := a.storage.Create(ctx, "items", map[string]any{"name": strings.Repeat("x", 64)}); !errors.Is(err, pluginquota.ErrQuotaExceeded) {
		t.Fatalf("pg storage growth over quota = %v", err)
	}
	if rows, err := a.storage.Select(ctx, "items", pluginstorage.SelectRequest{}); err != nil || len(rows) != 0 {
		t.Fatalf("pg rejected storage write persisted: %#v %v", rows, err)
	}
	if _, err := db.SQL.ExecContext(ctx, db.Bind(`INSERT INTO instances(id, name, created_at) VALUES (?, ?, ?) ON CONFLICT (id) DO NOTHING`), "inst-pg-res", "pg-res-delete", "2026-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if err := db.PrepareDeletion(ctx, "inst-pg-res", 1); err != nil {
		t.Fatal(err)
	}
	if err := db.ConfirmDeletion(ctx, "inst-pg-res"); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{storage.PluginStorageTablesTable, storage.PluginStorageOwnersTable, storage.PluginStorageKVTable,
		storage.PluginAssetBlobsTable, storage.PluginAssetRefsTable, storage.PluginResourceQuotasTable} {
		var count int
		if err := db.SQL.QueryRowContext(ctx, db.Bind(`SELECT COUNT(*) FROM `+table+` WHERE instance_id = ?`), "inst-pg-res").Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("pg metadata table %s survived deletion: %d", table, count)
		}
	}
}

func postgresConfig(t *testing.T, base string) (storage.Config, func()) {
	t.Helper()
	parsed, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	hash := fnv.New64a()
	_, _ = hash.Write([]byte(t.Name()))
	schema := fmt.Sprintf("fa_plugin_quota_%d_%d", time.Now().UnixNano(), hash.Sum64())
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	return storage.Config{Backend: storage.Postgres, DSN: parsed.String()}, func() {
		if _, err := admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE`); err != nil {
			t.Errorf("drop schema: %v", err)
		}
		_ = admin.Close()
	}
}
