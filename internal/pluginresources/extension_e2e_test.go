//go:build plugins

package pluginresources_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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
