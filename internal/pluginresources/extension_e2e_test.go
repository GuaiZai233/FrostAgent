//go:build plugins

package pluginresources_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/pluginquota"
	"github.com/GuaiZai233/FrostAgent/internal/pluginresources"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

type resourceTSHarness struct {
	t        *testing.T
	db       *storage.DB
	dir      string
	instance string
	manager  *pluginlife.Manager
	quota    *pluginquota.Manager
	mu       sync.Mutex
	exts     map[string]chan *pluginpoc.Extension
	scripts  map[string]pluginpoc.ControlledScript
}

func loadFixture(t *testing.T, fixture string) pluginpoc.ControlledScript {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "libs", "frostagent-core", "fixtures", fixture+".bundle"))
	if err != nil {
		t.Fatal(err)
	}
	script, err := pluginpoc.LoadControlledExtension(fixture, raw)
	if err != nil {
		t.Fatal(err)
	}
	return script
}

func newResourceTSHarness(t *testing.T) *resourceTSHarness {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db, err := storage.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	instance := "inst-ts-resources"
	quota, err := pluginquota.NewManager(db, dir, instance)
	if err != nil {
		t.Fatal(err)
	}
	manager := pluginlife.New(t.Context(), nil)
	defs, err := pluginresources.Definitions(db, dir, instance, "test", quota)
	if err != nil {
		t.Fatal(err)
	}
	for _, def := range defs {
		if err := manager.Register(t.Context(), def, true); err != nil {
			t.Fatal(err)
		}
	}
	h := &resourceTSHarness{
		t: t, db: db, dir: dir, instance: instance, manager: manager, quota: quota,
		exts: make(map[string]chan *pluginpoc.Extension),
		scripts: map[string]pluginpoc.ControlledScript{
			"extension-resources": loadFixture(t, "extension-resources"),
		},
	}
	t.Cleanup(func() { _ = manager.Close() })
	return h
}

func (h *resourceTSHarness) register(id string) *pluginpoc.Extension {
	h.t.Helper()
	events := make(chan *pluginpoc.Extension, 8)
	h.mu.Lock()
	h.exts[id] = events
	h.mu.Unlock()
	script := h.scripts["extension-resources"]
	def, err := pluginpoc.NewExtensionDefinition(pluginpoc.ExtensionConfig{
		Identity: pluginpoc.ExtensionIdentity{
			Instance: h.instance, PluginID: id,
			ArtifactID: script.Fixture(), ArtifactDigest: script.Digest(),
		},
		Spec: pluginpoc.ExtensionSpec{
			RequiresServices: []string{"files", "assets", "cache"},
			Tools:            []string{"fixture_resources"},
		},
		Script:  script,
		OnStart: func(ext *pluginpoc.Extension) { events <- ext },
	})
	if err != nil {
		h.t.Fatal(err)
	}
	if err := h.manager.Register(h.t.Context(), def, true); err != nil {
		h.t.Fatal(err)
	}
	return h.wait(id, pluginlife.Active)
}

func (h *resourceTSHarness) wait(id string, want pluginlife.State) *pluginpoc.Extension {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, ok := h.manager.Status(id)
		if ok && status.State == want {
			if want != pluginlife.Active {
				return nil
			}
			h.mu.Lock()
			events := h.exts[id]
			h.mu.Unlock()
			select {
			case ext := <-events:
				return ext
			default:
			}
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("extension %s state = %+v (%v), want %s", id, status, status.Err, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func callTS(t *testing.T, ext *pluginpoc.Extension, request map[string]any) (string, error) {
	t.Helper()
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	return ext.CallTool(context.Background(), "fixture_resources", string(raw))
}

func mustTS(t *testing.T, ext *pluginpoc.Extension, request map[string]any) string {
	t.Helper()
	out, err := callTS(t, ext, request)
	if err != nil {
		t.Fatalf("fixture %v: %v", request, err)
	}
	return out
}

type goResourceClient struct {
	files  pluginresources.FilesClient
	assets pluginresources.AssetsClient
}

func waitActive(t *testing.T, h *resourceTSHarness, id string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, ok := h.manager.Status(id)
		if ok && status.State == pluginlife.Active {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("plugin %s state = %+v (%v), want %s", id, status, status.Err, pluginlife.Active)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (h *resourceTSHarness) registerGo(id string) *goResourceClient {
	h.t.Helper()
	ready := make(chan *goResourceClient, 1)
	def := pluginlife.Definition{
		ID: id, Version: "1", Source: pluginlife.Local,
		RequiresServices: []string{"files", "assets", "cache"},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			select {
			case ready <- &goResourceClient{
				files:  pluginresources.FilesForRun(run),
				assets: pluginresources.AssetsForRun(run),
			}:
			default:
			}
			return nil
		},
	}
	if err := h.manager.Register(h.t.Context(), def, true); err != nil {
		h.t.Fatal(err)
	}
	select {
	case client := <-ready:
		waitActive(h.t, h, id)
		return client
	case <-time.After(5 * time.Second):
		h.t.Fatalf("go resource consumer %s did not activate", id)
		return nil
	}
}

func (h *resourceTSHarness) remove(id string) {
	h.t.Helper()
	if err := h.manager.Remove(id); err != nil {
		h.t.Fatalf("remove %s: %v", id, err)
	}
}

func binaryPattern(size, seed int) []byte {
	const patternBlockBytes = 768
	var block [patternBlockBytes]byte
	for i := range block {
		block[i] = byte((uint32(i)*37 ^
			uint32(i)>>7 ^
			uint32(i)>>17 ^
			uint32(seed)*53) & 0xff)
	}
	out := make([]byte, size)
	for offset := 0; offset < size; offset += patternBlockBytes {
		copy(out[offset:], block[:])
	}
	return out
}

func pluginUsageFor(snapshot pluginquota.Snapshot, id string) pluginquota.PluginUsage {
	for _, usage := range snapshot.Plugins {
		if usage.PluginID == id {
			return usage
		}
	}
	return pluginquota.PluginUsage{PluginID: id}
}

func TestControlledTypeScriptBinaryResourcesRoundTrip(t *testing.T) {
	ctx := t.Context()
	h := newResourceTSHarness(t)
	a := h.register("ts-bin-a")
	other := h.register("ts-bin-b")

	type resourceItem struct {
		path string
		ref  string
		size int
		seed int
		data []byte
	}
	var legacy []resourceItem
	legacySizes := []int{1 << 10, 3 << 10, 8 << 10}
	for _, n := range legacySizes {
		seed := 101 + n
		data := binaryPattern(n, seed)
		encoded := base64.StdEncoding.EncodeToString(data)
		path := fmt.Sprintf("data/legacy-%d.bin", n)
		if out := mustTS(t, a, map[string]any{
			"service": "files", "op": "write", "path": path, "dataBase64": encoded,
		}); out != strconv.Itoa(n) {
			t.Fatalf("legacy files write %d = %s", n, out)
		}
		out := mustTS(t, a, map[string]any{
			"service": "files", "op": "read", "path": path,
		})
		var got string
		if err := json.Unmarshal([]byte(out), &got); err != nil || got != encoded {
			t.Fatalf("legacy files read %d mismatch: %s %v", n, out, err)
		}
		out = mustTS(t, a, map[string]any{
			"service": "assets", "op": "put", "dataBase64": encoded,
		})
		var ref string
		if err := json.Unmarshal([]byte(out), &ref); err != nil || ref == "" {
			t.Fatalf("legacy assets put %d = %s %v", n, out, err)
		}
		out = mustTS(t, a, map[string]any{
			"service": "assets", "op": "get", "ref": ref,
		})
		if err := json.Unmarshal([]byte(out), &got); err != nil || got != encoded {
			t.Fatalf("legacy assets get %d mismatch: %s %v", n, out, err)
		}
		if _, err := callTS(t, other, map[string]any{"service": "files", "op": "read", "path": path}); err == nil {
			t.Fatalf("other plugin read private legacy file %d", n)
		}
		if _, err := callTS(t, other, map[string]any{"service": "assets", "op": "get", "ref": ref}); err == nil {
			t.Fatalf("other plugin read foreign legacy asset %d", n)
		}
		legacy = append(legacy, resourceItem{path: path, ref: ref, size: n, seed: seed, data: data})
	}

	allSizes := []int{1 << 10, 3 << 10, 8 << 10, 2 << 20, 2<<20 + 1}
	var generated []resourceItem
	for _, n := range allSizes {
		seed := 1009 + n
		path := fmt.Sprintf("data/generated-%d.bin", n)
		if out := mustTS(t, a, map[string]any{
			"service": "files", "op": "writeGenerated", "path": path, "size": n, "seed": seed,
		}); out != strconv.Itoa(n) {
			t.Fatalf("generated files write %d = %s", n, out)
		}
		if out := mustTS(t, a, map[string]any{
			"service": "files", "op": "verifyGenerated", "path": path, "size": n, "seed": seed,
		}); out != "true" {
			t.Fatalf("generated files verify %d = %s", n, out)
		}
		out := mustTS(t, a, map[string]any{
			"service": "assets", "op": "putGenerated", "size": n, "seed": seed,
		})
		var ref string
		if err := json.Unmarshal([]byte(out), &ref); err != nil || ref == "" {
			t.Fatalf("generated assets put %d = %s %v", n, out, err)
		}
		if out := mustTS(t, a, map[string]any{
			"service": "assets", "op": "verifyGenerated", "ref": ref, "size": n, "seed": seed,
		}); out != "true" {
			t.Fatalf("generated assets verify %d = %s", n, out)
		}
		generated = append(generated, resourceItem{
			path: path, ref: ref, size: n, seed: seed, data: binaryPattern(n, seed),
		})
	}

	// Go public clients read the exact bytes stored through the TypeScript VM.
	h.remove("ts-bin-a")
	goClient := h.registerGo("ts-bin-a")
	for _, item := range append(legacy, generated...) {
		got, err := goClient.files.Read(ctx, item.path)
		if err != nil || !bytes.Equal(got, item.data) {
			t.Fatalf("go client file read %s: err=%v", item.path, err)
		}
		got, err = goClient.assets.Get(ctx, item.ref)
		if err != nil || !bytes.Equal(got, item.data) {
			t.Fatalf("go client asset read %s: err=%v", item.path, err)
		}
	}

	// Go public clients write bytes; the TypeScript VM must verify them exactly.
	var goItems []resourceItem
	for _, n := range allSizes {
		seed := 2027 + n
		data := binaryPattern(n, seed)
		path := fmt.Sprintf("data/go-%d.bin", n)
		if _, err := goClient.files.Write(ctx, path, data); err != nil {
			t.Fatalf("go client file write %d: %v", n, err)
		}
		ref, err := goClient.assets.Put(ctx, data)
		if err != nil || ref == "" {
			t.Fatalf("go client asset put %d: %v", n, err)
		}
		goItems = append(goItems, resourceItem{path: path, ref: ref, size: n, seed: seed, data: data})
	}
	h.remove("ts-bin-a")
	a = h.register("ts-bin-a")
	for _, item := range goItems {
		if out := mustTS(t, a, map[string]any{
			"service": "files", "op": "verifyGenerated", "path": item.path, "size": item.size, "seed": item.seed,
		}); out != "true" {
			t.Fatalf("ts verify go file %s = %s", item.path, out)
		}
		if out := mustTS(t, a, map[string]any{
			"service": "assets", "op": "verifyGenerated", "ref": item.ref, "size": item.size, "seed": item.seed,
		}); out != "true" {
			t.Fatalf("ts verify go asset %s = %s", item.path, out)
		}
	}

	// References remain isolated per owner after replacements.
	for _, item := range append(generated, goItems...) {
		if _, err := callTS(t, other, map[string]any{"service": "files", "op": "read", "path": item.path}); err == nil {
			t.Fatalf("other plugin read private file %s", item.path)
		}
		if _, err := callTS(t, other, map[string]any{"service": "assets", "op": "get", "ref": item.ref}); err == nil {
			t.Fatalf("other plugin read foreign asset %s", item.path)
		}
	}

	// Quota denies growth through the byte path without creating partial data.
	beforeLimit, err := h.quota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	usage := pluginUsageFor(beforeLimit, "ts-bin-a")
	if usage.TotalBytes <= 0 {
		t.Fatalf("missing ts-bin-a usage: %+v", beforeLimit)
	}
	if err := h.quota.SetPluginLimit(ctx, "ts-bin-a", usage.TotalBytes+5); err != nil {
		t.Fatal(err)
	}
	beforeQuota, err := h.quota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	quotaPath := "data/quota-new.bin"
	if _, err := callTS(t, a, map[string]any{
		"service": "files", "op": "writeGenerated", "path": quotaPath, "size": 32, "seed": 5,
	}); err == nil {
		t.Fatal("byte files write bypassed quota")
	}
	if _, err := callTS(t, a, map[string]any{"service": "files", "op": "read", "path": quotaPath}); err == nil {
		t.Fatal("quota-failed byte write created a file")
	}
	if _, err := callTS(t, a, map[string]any{
		"service": "assets", "op": "putGenerated", "size": 32, "seed": 5,
	}); err == nil {
		t.Fatal("byte assets put bypassed quota")
	}
	afterQuota, err := h.quota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	beforeUsage := pluginUsageFor(beforeQuota, "ts-bin-a")
	afterUsage := pluginUsageFor(afterQuota, "ts-bin-a")
	if beforeQuota.InstanceBytes != afterQuota.InstanceBytes ||
		beforeQuota.AssetPhysicalBytes != afterQuota.AssetPhysicalBytes ||
		beforeUsage.TotalBytes != afterUsage.TotalBytes ||
		beforeUsage.FileBytes != afterUsage.FileBytes ||
		beforeUsage.AssetBytes != afterUsage.AssetBytes {
		t.Fatalf("quota failure changed usage: before=%+v after=%+v", beforeQuota, afterQuota)
	}
}

func TestControlledTypeScriptResourcesIntegration(t *testing.T) {
	ctx := t.Context()
	h := newResourceTSHarness(t)
	a := h.register("ts-res-a")
	b := h.register("ts-res-b")

	// Files: private namespace, byte round trip, list/move/remove.
	data := base64.StdEncoding.EncodeToString([]byte("hello controlled files"))
	out := mustTS(t, a, map[string]any{"service": "files", "op": "write", "path": "data/ts/a.txt", "dataBase64": data})
	if out != "22" {
		t.Fatalf("write result = %s", out)
	}
	out = mustTS(t, a, map[string]any{"service": "files", "op": "read", "path": "data/ts/a.txt"})
	var encoded string
	if err := json.Unmarshal([]byte(out), &encoded); err != nil || encoded != data {
		t.Fatalf("read result = %s %v", out, err)
	}
	if _, err := callTS(t, b, map[string]any{"service": "files", "op": "read", "path": "data/ts/a.txt"}); err == nil {
		t.Fatal("other controlled plugin read private file")
	}
	out = mustTS(t, a, map[string]any{"service": "files", "op": "list", "path": "data/ts"})
	var entries []map[string]any
	if err := json.Unmarshal([]byte(out), &entries); err != nil || len(entries) != 1 || entries[0]["name"] != "a.txt" {
		t.Fatalf("list = %s %v", out, err)
	}
	mustTS(t, a, map[string]any{"service": "files", "op": "move", "from": "data/ts/a.txt", "to": "cache/b.txt"})
	if _, err := callTS(t, a, map[string]any{"service": "files", "op": "read", "path": "data/ts/a.txt"}); err == nil {
		t.Fatal("moved file still readable at source")
	}

	// Assets: shared physical dedup, independent references, foreign denial.
	blob := base64.StdEncoding.EncodeToString([]byte("shared controlled asset bytes"))
	out = mustTS(t, a, map[string]any{"service": "assets", "op": "put", "dataBase64": blob})
	var refA string
	if err := json.Unmarshal([]byte(out), &refA); err != nil || refA == "" {
		t.Fatalf("asset put a = %s %v", out, err)
	}
	out = mustTS(t, b, map[string]any{"service": "assets", "op": "put", "dataBase64": blob})
	var refB string
	if err := json.Unmarshal([]byte(out), &refB); err != nil || refB == "" || refB == refA {
		t.Fatalf("asset put b = %s %v", out, err)
	}
	out = mustTS(t, b, map[string]any{"service": "assets", "op": "get", "ref": refB})
	if err := json.Unmarshal([]byte(out), &encoded); err != nil || encoded != blob {
		t.Fatalf("asset get = %s %v", out, err)
	}
	if _, err := callTS(t, b, map[string]any{"service": "assets", "op": "get", "ref": refA}); err == nil {
		t.Fatal("foreign asset reference readable")
	}
	snapshot, err := h.quota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.AssetPhysicalBytes != int64(len("shared controlled asset bytes")) {
		t.Fatalf("ts asset accounting = %+v", snapshot)
	}

	// Cache: caller isolation, TTL expiry, clear.
	mustTS(t, a, map[string]any{"service": "cache", "op": "set", "key": "k", "value": map[string]any{"n": 7}})
	out = mustTS(t, a, map[string]any{"service": "cache", "op": "get", "key": "k"})
	var cached map[string]any
	if err := json.Unmarshal([]byte(out), &cached); err != nil || cached["n"] != float64(7) {
		t.Fatalf("cache get = %s %v", out, err)
	}
	out = mustTS(t, b, map[string]any{"service": "cache", "op": "get", "key": "k"})
	if out != "null" {
		t.Fatalf("foreign cache get = %s", out)
	}
	mustTS(t, a, map[string]any{"service": "cache", "op": "set", "key": "short", "value": "x", "ttlMilliseconds": 30})
	time.Sleep(90 * time.Millisecond)
	out = mustTS(t, a, map[string]any{"service": "cache", "op": "get", "key": "short"})
	if out != "null" {
		t.Fatalf("expired ttl = %s", out)
	}

	// Trusted quota: guest operations cannot raise limits; trusted host cap
	// rejects further growth from TypeScript.
	before, err := h.quota.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var pluginA pluginquota.PluginUsage
	for _, plugin := range before.Plugins {
		if plugin.PluginID == "ts-res-a" {
			pluginA = plugin
		}
	}
	if err := h.quota.SetPluginLimit(ctx, "ts-res-a", pluginA.TotalBytes+5); err != nil {
		t.Fatal(err)
	}
	if _, err := callTS(t, a, map[string]any{"service": "files", "op": "write", "path": "data/over.bin", "dataBase64": base64.StdEncoding.EncodeToString([]byte("too many bytes"))}); !errors.Is(err, pluginquota.ErrQuotaExceeded) && err == nil {
		t.Fatal("controlled TS write bypassed quota")
	}
	limits, err := h.quota.Limits(ctx)
	if err != nil || limits.PluginBytes["ts-res-a"] != pluginA.TotalBytes+5 {
		t.Fatalf("guest altered limits: %+v %v", limits, err)
	}

	// Provider revocation: disabling files retires the consumer; re-enable
	// resumes with the persisted private data.
	if err := h.manager.Disable("files"); err != nil {
		t.Fatal(err)
	}
	if _, err := callTS(t, a, map[string]any{"service": "files", "op": "read", "path": "cache/b.txt"}); err == nil {
		t.Fatal("revoked files provider still answered")
	}
	h.wait("ts-res-a", pluginlife.Waiting)
	if err := h.manager.Enable(ctx, "files"); err != nil {
		t.Fatal(err)
	}
	a = h.wait("ts-res-a", pluginlife.Active)
	out = mustTS(t, a, map[string]any{"service": "files", "op": "read", "path": "cache/b.txt"})
	if err := json.Unmarshal([]byte(out), &encoded); err != nil || encoded != data {
		t.Fatalf("data after provider re-enable = %s %v", out, err)
	}
	// Disable/re-enable assets and cache independently.
	for _, service := range []string{"assets", "cache"} {
		if err := h.manager.Disable(service); err != nil {
			t.Fatalf("disable %s: %v", service, err)
		}
		h.wait("ts-res-a", pluginlife.Waiting)
		if err := h.manager.Enable(ctx, service); err != nil {
			t.Fatalf("enable %s: %v", service, err)
		}
		a = h.wait("ts-res-a", pluginlife.Active)
	}
	out = mustTS(t, a, map[string]any{"service": "assets", "op": "get", "ref": refA})
	if err := json.Unmarshal([]byte(out), &encoded); err != nil || encoded != blob {
		t.Fatalf("asset after provider re-enable = %s %v", out, err)
	}
	for _, service := range []string{"files", "assets", "cache"} {
		if err := h.manager.Remove(service); !errors.Is(err, pluginlife.ErrConflict) {
			t.Fatalf("native %s removal = %v", service, err)
		}
	}
}
