//go:build plugins

package instance

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/backup"
	"github.com/GuaiZai233/FrostAgent/internal/managementauth"
	"github.com/GuaiZai233/FrostAgent/internal/pluginbackup"
	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	"github.com/GuaiZai233/FrostAgent/internal/plugins"
	"github.com/GuaiZai233/FrostAgent/internal/pluginstorage"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func controlledStorageSpec() *pluginstorage.DeclareRequest {
	return &pluginstorage.DeclareRequest{
		StorageVersion: 1,
		Tables: []pluginstorage.TableDeclaration{{
			Table: "stickers",
			Fields: map[string]any{
				"id":         "unsigned",
				"name":       map[string]any{"type": "string", "unique": true},
				"usageCount": map[string]any{"type": "unsigned", "default": 0},
				"tag":        map[string]any{"type": "string", "nullable": true},
			},
			Options: pluginstorage.DefineOptions{Primary: "id", AutoInc: true},
		}},
	}
}

func registerControlledFixture(t *testing.T, rt *Runtime, pluginID, fixture string) *pluginpoc.Extension {
	return registerControlledFixtureWithConfig(t, rt, pluginID, fixture, nil)
}

func registerControlledFixtureWithConfig(t *testing.T, rt *Runtime, pluginID, fixture string, configure func(*pluginpoc.ExtensionConfig)) *pluginpoc.Extension {
	t.Helper()
	script := adapterLoadFixture(t, fixture)
	spec := pluginpoc.ExtensionSpec{}
	tool := ""
	switch fixture {
	case "extension-storage":
		spec.RequiresServices = []string{"storage"}
		spec.Tools = []string{"fixture_storage"}
		spec.Storage = controlledStorageSpec()
		tool = "fixture_storage"
	case "extension-resources":
		spec.RequiresServices = []string{"files", "assets", "cache"}
		spec.Tools = []string{"fixture_resources"}
		tool = "fixture_resources"
	default:
		t.Fatalf("unsupported fixture %s", fixture)
	}
	_ = tool
	started := make(chan *pluginpoc.Extension, 1)
	cfg := pluginpoc.ExtensionConfig{
		Identity: pluginpoc.ExtensionIdentity{
			Instance: rt.Engine.InstanceID, PluginID: pluginID,
			ArtifactID: script.Fixture(), ArtifactDigest: script.Digest(),
		},
		Spec: spec, Script: script,
		OnStart: func(ext *pluginpoc.Extension) { started <- ext },
	}
	if configure != nil {
		configure(&cfg)
	}
	def, err := pluginpoc.NewExtensionDefinition(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.assembly.lifecycle.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	adapterWaitState(t, rt.assembly.lifecycle, pluginID, pluginlife.Active)
	select {
	case ext := <-started:
		return ext
	case <-time.After(5 * time.Second):
		t.Fatalf("controlled fixture %s did not start", pluginID)
		return nil
	}
}

func controlledCall(t *testing.T, ext *pluginpoc.Extension, tool string, request map[string]any) (string, error) {
	t.Helper()
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	return ext.CallTool(context.Background(), tool, string(raw))
}

func mustControlled(t *testing.T, ext *pluginpoc.Extension, tool string, request map[string]any) string {
	t.Helper()
	out, err := controlledCall(t, ext, tool, request)
	if err != nil {
		t.Fatalf("controlled call %v: %v", request, err)
	}
	return out
}

func enabledRuntime(t *testing.T, m *Manager, id string) *Runtime {
	t.Helper()
	if err := m.Enable(id, true); err != nil {
		t.Fatal(err)
	}
	rt := m.instances[id].runtime
	if rt == nil || rt.assembly == nil || rt.assembly.lifecycle == nil {
		t.Fatal("runtime unavailable")
	}
	return rt
}

// p7Admin is a small wrapper around the existing pluginAdmin test helper.
func p7Admin(t *testing.T, m *Manager, instance string, plugin string) pluginAdmin {
	return pluginAdmin{t: t, m: m, instance: instance, id: plugin}
}

func fixtureSeed(t *testing.T, rt *Runtime, storageOwner, resourceA, resourceB string) (refA, refB string) {
	t.Helper()
	storageExt := registerControlledFixture(t, rt, storageOwner, "extension-storage")
	mustControlled(t, storageExt, "fixture_storage", map[string]any{"op": "create", "table": "stickers", "values": map[string]any{"name": "cat", "usageCount": 1}})
	mustControlled(t, storageExt, "fixture_storage", map[string]any{"op": "kv_set", "key": "session", "value": map[string]any{"last": 7}})

	extA := registerControlledFixture(t, rt, resourceA, "extension-resources")
	extB := registerControlledFixture(t, rt, resourceB, "extension-resources")
	blob := base64.StdEncoding.EncodeToString([]byte("shared phase3c asset"))
	data := base64.StdEncoding.EncodeToString([]byte("phase3c private data"))
	for _, item := range []struct {
		id  string
		ext *pluginpoc.Extension
	}{{resourceA, extA}, {resourceB, extB}} {
		mustControlled(t, item.ext, "fixture_resources", map[string]any{"service": "files", "op": "write", "path": "data/docs/" + item.id + ".txt", "dataBase64": data})
		mustControlled(t, item.ext, "fixture_resources", map[string]any{"service": "files", "op": "write", "path": "cache/ignored.bin", "dataBase64": data})
		mustControlled(t, item.ext, "fixture_resources", map[string]any{"service": "files", "op": "write", "path": "temp/ignored.bin", "dataBase64": data})
	}
	out := mustControlled(t, extA, "fixture_resources", map[string]any{"service": "assets", "op": "put", "dataBase64": blob})
	if err := json.Unmarshal([]byte(out), &refA); err != nil {
		t.Fatal(err)
	}
	out = mustControlled(t, extB, "fixture_resources", map[string]any{"service": "assets", "op": "put", "dataBase64": blob})
	if err := json.Unmarshal([]byte(out), &refB); err != nil {
		t.Fatal(err)
	}
	return refA, refB
}

func verifySeed(t *testing.T, rt *Runtime, storageOwner, resourceA, resourceB, refA, refB string) {
	t.Helper()
	storageExt := registerControlledFixture(t, rt, storageOwner, "extension-storage")
	rows := mustControlled(t, storageExt, "fixture_storage", map[string]any{"op": "select", "table": "stickers"})
	if !strings.Contains(rows, "cat") {
		t.Fatalf("restored rows = %s", rows)
	}
	kv := mustControlled(t, storageExt, "fixture_storage", map[string]any{"op": "kv_get", "key": "session"})
	if !strings.Contains(kv, "last") {
		t.Fatalf("restored kv = %s", kv)
	}
	extA := registerControlledFixture(t, rt, resourceA, "extension-resources")
	out := mustControlled(t, extA, "fixture_resources", map[string]any{"service": "files", "op": "read", "path": "data/docs/" + resourceA + ".txt"})
	var encoded string
	if err := json.Unmarshal([]byte(out), &encoded); err != nil {
		t.Fatal(err)
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || string(decoded) != "phase3c private data" {
		t.Fatalf("restored file = %q %v", decoded, err)
	}
	if _, err := controlledCall(t, extA, "fixture_resources", map[string]any{"service": "files", "op": "read", "path": "cache/ignored.bin"}); err == nil {
		t.Fatal("cache entry was restored")
	}
	if _, err := controlledCall(t, extA, "fixture_resources", map[string]any{"service": "files", "op": "read", "path": "temp/ignored.bin"}); err == nil {
		t.Fatal("temp entry was restored")
	}
	if _, err := controlledCall(t, extA, "fixture_resources", map[string]any{"service": "assets", "op": "get", "ref": refA}); err != nil {
		t.Fatalf("restored asset A: %v", err)
	}
	extB := registerControlledFixture(t, rt, resourceB, "extension-resources")
	if _, err := controlledCall(t, extB, "fixture_resources", map[string]any{"service": "assets", "op": "get", "ref": refB}); err != nil {
		t.Fatalf("restored asset B: %v", err)
	}
	usage, err := rt.PluginQuota().Usage(t.Context())
	if err != nil || usage.AssetPhysicalBytes != int64(len("shared phase3c asset")) {
		t.Fatalf("restored usage = %+v %v", usage, err)
	}
}

func installAndCountLocal(t *testing.T, m *Manager, id string) {
	t.Helper()
	a := p7Admin(t, m, id, plugins.Local)
	artifact := localArtifact(t, "local-upgrade")
	s := a.do(map[string]any{"action": "install", "artifact": artifact}, 200)
	if s.Installed == false || s.Version != "1.1.0" {
		t.Fatalf("install local: %+v", s)
	}
	a.grant(plugins.Echo, plugins.Count)
	if s := a.action("enable"); !s.Active || !s.Enabled {
		t.Fatalf("enable local: %+v", s)
	}
}

func TestPluginFullBackupRestoreReauthorizationAndSelectivePurge(t *testing.T) {
	m := testManager(t)
	source := create(t, m, "phase3c-source").ID
	rt := enabledRuntime(t, m, source)
	refA, refB := fixtureSeed(t, rt, "ts-storage", "ts-a", "ts-b")
	installAndCountLocal(t, m, source)
	p7Admin(t, m, source, plugins.Local).checkDialogue("allowed", "fixture-echo #1", nil)

	archive, err := m.InstanceZIP(source)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := backup.DecodeInstanceZIP(archive)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Plugins == nil || len(decoded.Plugins.Plugins) < 4 || len(decoded.Plugins.AssetBlobs) != 1 || len(decoded.PluginAssets) != 1 {
		t.Fatalf("plugin archive structure = %+v assets=%d", decoded.Plugins, len(decoded.PluginAssets))
	}
	for name := range decoded.PluginFiles {
		if strings.Contains(name, "/cache/") || strings.Contains(name, "/temp/") {
			t.Fatalf("cache/temp exported: %s", name)
		}
	}
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	foundRecord := false
	for _, member := range reader.File {
		if member.Name == "plugins.json" {
			raw, err := readZipMember(member)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), `"grants"`) {
				t.Fatal("plugins.json leaks effective grants")
			}
			if !strings.Contains(string(raw), "localdemo") || !strings.Contains(string(raw), "artifact_digest") {
				t.Fatal("plugins.json missing trusted artifact digest")
			}
			foundRecord = true
		}
		if member.Name == "modules.json" {
			raw, err := readZipMember(member)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "frostagent.plugins") || strings.Contains(string(raw), `"grants"`) {
				t.Fatal("modules.json still carries managed plugin grants")
			}
		}
	}
	if !foundRecord {
		t.Fatal("plugins.json missing")
	}

	restored, err := m.RestoreInstanceZIP("phase3c-restored", archive)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Enabled {
		t.Fatal("restored instance unexpectedly enabled")
	}
	rt2 := enabledRuntime(t, m, restored.ID)
	verifySeed(t, rt2, "ts-storage", "ts-a", "ts-b", refA, refB)

	b := p7Admin(t, m, restored.ID, plugins.Local)
	status := b.do(nil, 200)
	if !status.Installed || status.Enabled || status.Active || len(status.Grants) != 0 ||
		!status.RequiresReauthorization || !status.EnabledIntent || status.Version != "1.1.0" || status.Count != 1 {
		t.Fatalf("restored local status = %+v", status)
	}
	if s := b.do(map[string]any{"action": "enable"}, 400); s.ID != "" {
		t.Fatal(s)
	}
	if lifecycleStatus, ok := rt2.assembly.lifecycle.Status(plugins.Local); !ok || lifecycleStatus.State != pluginlife.Disabled {
		t.Fatalf("restored unapproved provider lifecycle = %+v %t", lifecycleStatus, ok)
	}
	b.checkDialogue("allowed", "", nil)
	// Check restored module payload does not expose effective grants.
	modules, err := m.db.ModulePayloads(t.Context(), restored.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, module := range modules {
		if module.ModuleID == "frostagent.plugins" && module.RecordID == plugins.Local {
			var raw map[string]any
			if err := json.Unmarshal(module.Data, &raw); err != nil {
				t.Fatal(err)
			}
			if _, leaked := raw["grants"]; leaked {
				t.Fatalf("restored module payload has grants field: %s", module.Data)
			}
		}
	}
	b.grant(plugins.Echo, plugins.Count)
	if s := b.action("enable"); !s.Active || !s.Enabled {
		t.Fatalf("reauthorized local did not enable: %+v", s)
	}
	b.checkDialogue("allowed", "fixture-echo #2", nil)

	// Selective backup includes only the selected owner.
	selectedArchive, err := m.InstanceZIPSelected(source, []string{"ts-a"})
	if err != nil {
		t.Fatal(err)
	}
	selectedDecoded, err := backup.DecodeInstanceZIP(selectedArchive)
	if err != nil {
		t.Fatal(err)
	}
	if selectedDecoded.Plugins == nil || len(selectedDecoded.Plugins.Plugins) != 1 || selectedDecoded.Plugins.Plugins[0].ID != "ts-a" {
		t.Fatalf("selective backup = %+v", selectedDecoded.Plugins)
	}
	if _, err := m.InstanceZIPSelected(source, []string{"missing-owner"}); !errors.Is(err, pluginbackup.ErrMissingData) {
		t.Fatalf("unknown selection outcome = %v", err)
	}

	// Same-instance restore: overwrite ts-a, skip ts-b, revoke restored P7 grants.
	target := create(t, m, "phase3c-target").ID
	rtTarget := enabledRuntime(t, m, target)
	refTA, refTB := fixtureSeed(t, rtTarget, "ts-storage", "ts-a", "ts-b")
	_ = refTA
	_ = refTB
	targetData := filepath.Join(m.dir(target), "plugin-files", hex.EncodeToString([]byte("ts-a")), "data", "docs", "ts-a.txt")
	if err := os.WriteFile(targetData, []byte("target-modified"), 0600); err != nil {
		t.Fatal(err)
	}
	targetAdmin := p7Admin(t, m, target, plugins.Local)
	targetAdmin.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local-upgrade")}, 200)
	targetAdmin.grant(plugins.Echo, plugins.Count)
	if s := targetAdmin.action("enable"); !s.Active {
		t.Fatalf("target local enable = %+v", s)
	}
	result, err := m.RestoreInstancePlugins(target, archive, map[string]pluginbackup.RestorePolicy{
		"ts-a": pluginbackup.RestoreOverwrite, "ts-b": pluginbackup.RestoreSkip,
		"ts-storage":  pluginbackup.RestoreOverwrite,
		plugins.Local: pluginbackup.RestoreOverwrite,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Applied) != 3 || len(result.Skipped) != 1 || result.Skipped[0] != "ts-b" {
		t.Fatalf("same-instance result = %+v", result)
	}
	foundApplied := make(map[string]bool)
	for _, id := range result.Applied {
		foundApplied[id] = true
	}
	if !foundApplied["ts-a"] || !foundApplied[plugins.Local] {
		t.Fatalf("same-instance applied = %+v", result)
	}
	rtAfter := m.instances[target].runtime
	if rtAfter == nil || rtAfter.Scope.Context().Err() != nil {
		t.Fatal("runtime not restored after plugin restore")
	}
	extAAfter := registerControlledFixture(t, rtAfter, "ts-a", "extension-resources")
	out := mustControlled(t, extAAfter, "fixture_resources", map[string]any{"service": "files", "op": "read", "path": "data/docs/ts-a.txt"})
	var encoded string
	if err := json.Unmarshal([]byte(out), &encoded); err != nil {
		t.Fatal(err)
	}
	if data, _ := base64.StdEncoding.DecodeString(encoded); string(data) != "phase3c private data" {
		t.Fatalf("overwrite did not restore ts-a file: %q", data)
	}
	// ts-b skip keeps target's own asset reference while shared blob survives.
	extBAfter := registerControlledFixture(t, rtAfter, "ts-b", "extension-resources")
	if _, err := controlledCall(t, extBAfter, "fixture_resources", map[string]any{"service": "assets", "op": "get", "ref": refTB}); err != nil {
		t.Fatalf("skip lost target ts-b asset: %v", err)
	}
	sameAdmin := p7Admin(t, m, target, plugins.Local)
	if s := sameAdmin.do(nil, 200); !s.Installed || s.Enabled || s.Active || len(s.Grants) != 0 || !s.RequiresReauthorization {
		t.Fatalf("same-instance restored local = %+v", s)
	}
	if _, err := m.RestoreInstancePlugins(target, archive, map[string]pluginbackup.RestorePolicy{"ts-a": pluginbackup.RestoreMerge}); !errors.Is(err, pluginbackup.ErrMergeUnsupported) {
		t.Fatalf("merge outcome = %v", err)
	}
	// Downgrade check before mutation (owner with declarative storage data).
	if _, err := m.db.SQL.Exec(m.db.Bind(`UPDATE plugin_storage_owners SET storage_version=99 WHERE instance_id=? AND plugin_id=?`), target, "ts-storage"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.RestoreInstancePlugins(target, archive, map[string]pluginbackup.RestorePolicy{"ts-storage": pluginbackup.RestoreOverwrite}); !errors.Is(err, pluginbackup.ErrDowngrade) {
		t.Fatalf("downgrade outcome = %v", err)
	}
	if _, err := m.db.SQL.Exec(m.db.Bind(`UPDATE plugin_storage_owners SET storage_version=1 WHERE instance_id=? AND plugin_id=?`), target, "ts-storage"); err != nil {
		t.Fatal(err)
	}

	// Tampered asset member is rejected during decode before mutation.
	tampered := replaceZipMember(t, archive, func(name string) bool {
		return strings.HasPrefix(name, "plugins/assets/")
	}, func(data []byte) []byte {
		out := append([]byte(nil), data...)
		out[0] ^= 0xff
		return out
	})
	if _, err := backup.DecodeInstanceZIP(tampered); err == nil {
		t.Fatal("tampered plugin asset archive accepted")
	}
	malformed := replaceZipMember(t, archive, func(name string) bool { return name == "plugins.json" }, func(data []byte) []byte {
		var doc map[string]any
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		pluginsList, _ := doc["plugins"].([]any)
		for _, raw := range pluginsList {
			plugin, _ := raw.(map[string]any)
			if plugin["id"] != "ts-storage" {
				continue
			}
			storage, _ := plugin["storage"].(map[string]any)
			tables, _ := storage["tables"].([]any)
			table, _ := tables[0].(map[string]any)
			table["schema"] = `{"table":"stickers","primary":"id","fields":{"id":null}}`
		}
		out, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return out
	})
	if _, err := backup.DecodeInstanceZIP(malformed); err == nil {
		t.Fatal("malformed null primary archive accepted")
	}

	// Partial failure before commit leaves target unchanged and runtime rebuilt.
	blocker := filepath.Join(m.dir(target), "plugin-files", hex.EncodeToString([]byte("ts-b")))
	if err := os.RemoveAll(blocker); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blocker, []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.RestoreInstancePlugins(target, archive, map[string]pluginbackup.RestorePolicy{
		"ts-a": pluginbackup.RestoreOverwrite, "ts-b": pluginbackup.RestoreOverwrite,
		"ts-storage": pluginbackup.RestoreSkip, plugins.Local: pluginbackup.RestoreSkip,
	}); err == nil {
		t.Fatal("partial failure unexpectedly succeeded")
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	rtFail := m.instances[target].runtime
	extAFail := registerControlledFixture(t, rtFail, "ts-a", "extension-resources")
	out = mustControlled(t, extAFail, "fixture_resources", map[string]any{"service": "files", "op": "read", "path": "data/docs/ts-a.txt"})
	if err := json.Unmarshal([]byte(out), &encoded); err != nil {
		t.Fatal(err)
	}
	if data, _ := base64.StdEncoding.DecodeString(encoded); string(data) != "phase3c private data" {
		t.Fatalf("partial failure changed existing data: %q", data)
	}

	// Quota management and explicit purge.
	if err := m.SetPluginInstanceQuota(t.Context(), target, 4096); err != nil {
		t.Fatal(err)
	}
	if err := m.SetPluginQuota(t.Context(), target, "ts-a", 2048); err != nil {
		t.Fatal(err)
	}
	overview, err := m.PluginDataOverview(t.Context(), target)
	if err != nil || overview.Limits.InstanceBytes != 4096 || overview.Limits.PluginBytes["ts-a"] != 2048 {
		t.Fatalf("overview quotas = %+v %v", overview, err)
	}
	if err := m.PurgePluginData(target, "files"); err == nil {
		t.Fatal("native builtin data purge was allowed")
	}
	if err := m.PurgePluginData(target, "ts-a"); err != nil {
		t.Fatal(err)
	}
	overview, err = m.PluginDataOverview(t.Context(), target)
	if err != nil {
		t.Fatal(err)
	}
	for _, owner := range overview.Owners {
		if owner.PluginID == "ts-a" && (owner.StorageVersion != 0 || owner.Usage.TotalBytes != 0 || owner.LimitBytes != 0) {
			t.Fatalf("purge left owner data: %+v", owner)
		}
	}
	if _, err := os.Stat(filepath.Join(m.dir(target), "plugin-files", hex.EncodeToString([]byte("ts-a")))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("purged owner files remain: %v", err)
	}
	// ts-b still references the shared asset; its physical blob file must remain.
	blobHash := sha256Hex([]byte("shared phase3c asset"))
	if _, err := os.Stat(filepath.Join(m.dir(target), "plugin-assets", blobHash)); err != nil {
		t.Fatalf("shared blob removed while ts-b still references it: %v", err)
	}
	if err := m.PurgePluginData(target, "ts-b"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(m.dir(target), "plugin-assets", blobHash)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("last asset blob survives purge: %v", err)
	}
}

func readZipMember(member *zip.File) ([]byte, error) {
	reader, err := member.Open()
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	var buffer bytes.Buffer
	_, err = buffer.ReadFrom(reader)
	return buffer.Bytes(), err
}

func replaceZipMember(t *testing.T, archive []byte, match func(string) bool, edit func([]byte) []byte) []byte {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	writer := zip.NewWriter(&output)
	for _, member := range reader.File {
		data, err := readZipMember(member)
		if err != nil {
			t.Fatal(err)
		}
		if match(member.Name) {
			data = edit(data)
		}
		header := &zip.FileHeader{Name: member.Name, Method: zip.Deflate}
		target, err := writer.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := target.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestPluginManagementAPIQuotasResidualAndUninstallOptIn(t *testing.T) {
	m := testManager(t)
	id := create(t, m, "phase3c-api").ID
	rt := enabledRuntime(t, m, id)
	fixtureSeed(t, rt, "ts-storage", "ts-a", "ts-b")

	do := func(method, path string, body []byte, want int) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		rec := httptest.NewRecorder()
		m.ServeHTTP(rec, req.WithContext(managementauth.WithLocalAdmin(req.Context())))
		if rec.Code != want {
			t.Fatalf("%s %s = %d want %d: %s", method, path, rec.Code, want, rec.Body.String())
		}
		return rec
	}
	rec := do(http.MethodGet, "/api/instances/"+id+"/plugins/data", nil, 200)
	var overview PluginDataOverview
	if err := json.Unmarshal(rec.Body.Bytes(), &overview); err != nil || len(overview.Owners) < 2 {
		t.Fatalf("overview = %s %v", rec.Body.String(), err)
	}
	body, _ := json.Marshal(map[string]any{"instanceBytes": 2048})
	do(http.MethodPost, "/api/instances/"+id+"/plugins/quota", body, 200)
	body, _ = json.Marshal(map[string]any{"pluginId": "ts-a", "limitBytes": 1024})
	do(http.MethodPost, "/api/instances/"+id+"/plugins/quota", body, 200)
	rec = do(http.MethodGet, "/api/instances/"+id+"/plugins/data", nil, 200)
	if err := json.Unmarshal(rec.Body.Bytes(), &overview); err != nil || overview.Limits.InstanceBytes != 2048 || overview.Limits.PluginBytes["ts-a"] != 1024 {
		t.Fatalf("quota update = %s %v", rec.Body.String(), err)
	}
	body, _ = json.Marshal(map[string]any{"id": "ts-a", "confirm": false})
	do(http.MethodPost, "/api/instances/"+id+"/plugins/purge", body, 400)
	body, _ = json.Marshal(map[string]any{"id": "ts-a", "confirm": true})
	do(http.MethodPost, "/api/instances/"+id+"/plugins/purge", body, 200)

	// Selective backup download endpoint honors plugins query.
	archiveReq := httptest.NewRequest(http.MethodGet, "/api/instances/"+id+"/backup?plugins=ts-b", nil)
	archiveRec := httptest.NewRecorder()
	m.ServeHTTP(archiveRec, archiveReq.WithContext(managementauth.WithLocalAdmin(archiveReq.Context())))
	if archiveRec.Code != 200 {
		t.Fatalf("selective backup HTTP = %d %s", archiveRec.Code, archiveRec.Body.String())
	}
	selected, err := backup.DecodeInstanceZIP(archiveRec.Body.Bytes())
	if err != nil || selected.Plugins == nil || len(selected.Plugins.Plugins) != 1 || selected.Plugins.Plugins[0].ID != "ts-b" {
		t.Fatalf("selective backup HTTP content = %+v %v", selected.Plugins, err)
	}
	for _, query := range []string{"plugins=", "plugins=ts-b,ts-b", "plugins=missing-owner"} {
		badSelectReq := httptest.NewRequest(http.MethodGet, "/api/instances/"+id+"/backup?"+query, nil)
		badSelectRec := httptest.NewRecorder()
		m.ServeHTTP(badSelectRec, badSelectReq.WithContext(managementauth.WithLocalAdmin(badSelectReq.Context())))
		if badSelectRec.Code == 200 {
			t.Fatalf("invalid selection %q accepted", query)
		}
	}

	// Restore preview endpoint reports per-plugin data and downgrade state.
	previewReq := httptest.NewRequest(http.MethodPost, "/api/instances/"+id+"/plugins/restore?dry_run=true", bytes.NewReader(archiveRec.Body.Bytes()))
	previewRec := httptest.NewRecorder()
	m.ServeHTTP(previewRec, previewReq.WithContext(managementauth.WithLocalAdmin(previewReq.Context())))
	if previewRec.Code != 200 || !strings.Contains(previewRec.Body.String(), "ts-b") {
		t.Fatalf("preview HTTP = %d %s", previewRec.Code, previewRec.Body.String())
	}
	restoreReq := httptest.NewRequest(http.MethodPost, "/api/instances/"+id+"/plugins/restore?choice=ts-b%3Dskip", bytes.NewReader(archiveRec.Body.Bytes()))
	restoreRec := httptest.NewRecorder()
	m.ServeHTTP(restoreRec, restoreReq.WithContext(managementauth.WithLocalAdmin(restoreReq.Context())))
	if restoreRec.Code != 200 || !strings.Contains(restoreRec.Body.String(), `"ts-b"`) {
		t.Fatalf("plugin restore HTTP = %d %s", restoreRec.Code, restoreRec.Body.String())
	}
	badReq := httptest.NewRequest(http.MethodPost, "/api/instances/"+id+"/plugins/restore?choice=missing%3Dmerge", bytes.NewReader(archiveRec.Body.Bytes()))
	badRec := httptest.NewRecorder()
	m.ServeHTTP(badRec, badReq.WithContext(managementauth.WithLocalAdmin(badReq.Context())))
	if badRec.Code == 200 {
		t.Fatalf("absent plugin restore choice accepted: %s", badRec.Body.String())
	}

	// Uninstall keeps P7 data by default; explicit opt-in deletes data.
	a := p7Admin(t, m, id, plugins.Local)
	a.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local-upgrade")}, 200)
	a.grant(plugins.Echo, plugins.Count)
	a.action("enable")
	a.checkDialogue("allowed", "fixture-echo #1", nil)
	if s := a.action("disable"); s.Count != 1 || s.Enabled {
		t.Fatalf("disable lost data: %+v", s)
	}
	// Disabled-but-installed P7 records are still installed and cannot be
	// purged through residual management; runtime and data stay untouched.
	runtimeBeforePurge := m.instances[id].runtime
	installedPurge, _ := json.Marshal(map[string]any{"id": plugins.Local, "confirm": true})
	do(http.MethodPost, "/api/instances/"+id+"/plugins/purge", installedPurge, 400)
	if m.instances[id].runtime != runtimeBeforePurge {
		t.Fatal("rejected purge restarted runtime")
	}
	if s := a.do(nil, 200); !s.Installed || s.Enabled || s.Count != 1 || len(s.Grants) == 0 {
		t.Fatalf("rejected purge changed installed record: %+v", s)
	}
	rec = do(http.MethodGet, "/api/instances/"+id+"/plugins/data", nil, 200)
	if err := json.Unmarshal(rec.Body.Bytes(), &overview); err != nil {
		t.Fatal(err)
	}
	foundInstalledOwner := false
	for _, owner := range overview.Owners {
		if owner.PluginID == plugins.Local {
			foundInstalledOwner = owner.Installed
		}
	}
	if !foundInstalledOwner {
		t.Fatalf("overview omitted installed flag for disabled P7: %+v", overview.Owners)
	}
	if s := a.do(map[string]any{"action": "uninstall"}, 200); s.Count != 1 || s.Installed || s.Enabled {
		t.Fatalf("uninstall did not keep data: %+v", s)
	}
	// Reinstall same plugin ID reuses residual count.
	if s := a.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local-upgrade")}, 200); !s.Installed || s.Count != 1 {
		t.Fatalf("reinstall did not reuse data: %+v", s)
	}
	a.grant(plugins.Echo, plugins.Count)
	a.action("enable")
	if s := a.do(map[string]any{"action": "uninstall", "deleteData": true}, 200); s.Count != 0 || s.Installed || s.Enabled {
		t.Fatalf("uninstall with deleteData = %+v", s)
	}
	audit := strings.Join(a.do(nil, 200).Audit, "\n")
	if !strings.Contains(audit, "purge") {
		t.Fatalf("opt-in purge audit missing: %s", audit)
	}
}

func TestPluginExplicitSelectionKeepsOmittedOwnersAndAllSkipKeepsRuntime(t *testing.T) {
	m := testManager(t)
	source := create(t, m, "phase3c-select-source").ID
	rtSource := enabledRuntime(t, m, source)
	fixtureSeed(t, rtSource, "ts-storage", "ts-a", "ts-b")
	installAndCountLocal(t, m, source)
	p7Admin(t, m, source, plugins.Local).checkDialogue("allowed", "fixture-echo #1", nil)
	archive, err := m.InstanceZIP(source)
	if err != nil {
		t.Fatal(err)
	}

	target := create(t, m, "phase3c-select-target").ID
	rtTarget := enabledRuntime(t, m, target)
	_, refTB := fixtureSeed(t, rtTarget, "ts-storage", "ts-a", "ts-b")
	for _, name := range []string{"ts-a", "ts-b"} {
		path := filepath.Join(m.dir(target), "plugin-files", hex.EncodeToString([]byte(name)), "data", "docs", name+".txt")
		if err := os.WriteFile(path, []byte("target-"+name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	targetAdmin := p7Admin(t, m, target, plugins.Local)
	targetAdmin.do(map[string]any{"action": "install", "artifact": localArtifact(t, "local-upgrade")}, 200)
	targetAdmin.grant(plugins.Echo, plugins.Count)
	if s := targetAdmin.action("enable"); !s.Active {
		t.Fatalf("target local enable = %+v", s)
	}
	targetAdmin.checkDialogue("allowed", "fixture-echo #1", nil)

	// Explicit selection of only ts-a overwrites ts-a and skips every omitted
	// owner, including the granted installed P7 plugin and its residual data.
	result, err := m.RestoreInstancePlugins(target, archive, map[string]pluginbackup.RestorePolicy{
		"ts-a": pluginbackup.RestoreOverwrite,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Applied) != 1 || result.Applied[0] != "ts-a" || len(result.Skipped) != 3 {
		t.Fatalf("explicit selection result = %+v", result)
	}
	rtAfter := m.instances[target].runtime
	extA := registerControlledFixture(t, rtAfter, "ts-a", "extension-resources")
	extB := registerControlledFixture(t, rtAfter, "ts-b", "extension-resources")
	readFile := func(ext *pluginpoc.Extension, path string) string {
		out := mustControlled(t, ext, "fixture_resources", map[string]any{"service": "files", "op": "read", "path": path})
		var encoded string
		if err := json.Unmarshal([]byte(out), &encoded); err != nil {
			t.Fatal(err)
		}
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if got := readFile(extA, "data/docs/ts-a.txt"); got != "phase3c private data" {
		t.Fatalf("selected ts-a not restored: %q", got)
	}
	if got := readFile(extB, "data/docs/ts-b.txt"); got != "target-ts-b" {
		t.Fatalf("omitted ts-b changed: %q", got)
	}
	if _, err := controlledCall(t, extB, "fixture_resources", map[string]any{"service": "assets", "op": "get", "ref": refTB}); err != nil {
		t.Fatalf("omitted ts-b asset ref lost: %v", err)
	}
	status := p7Admin(t, m, target, plugins.Local).do(nil, 200)
	if !status.Installed || !status.Enabled || len(status.Grants) != 2 || status.Count != 1 {
		t.Fatalf("unselected granted P7 changed: %+v", status)
	}
	for i := 0; i < 100 && !status.Active; i++ {
		time.Sleep(10 * time.Millisecond)
		status = p7Admin(t, m, target, plugins.Local).do(nil, 200)
	}
	if !status.Active {
		t.Fatalf("unselected granted P7 did not remain active: %+v", status)
	}
	p7Admin(t, m, target, plugins.Local).checkDialogue("allowed", "fixture-echo #2", nil)

	// Explicit all-skip returns without stopping/rebuilding the runtime or
	// clearing live controlled fixture caches/generations.
	runtimeBefore := m.instances[target].runtime
	skipped, err := m.RestoreInstancePlugins(target, archive, map[string]pluginbackup.RestorePolicy{
		"ts-a": pluginbackup.RestoreSkip,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(skipped.Applied) != 0 || len(skipped.Skipped) != 4 {
		t.Fatalf("all-skip result = %+v", skipped)
	}
	if m.instances[target].runtime != runtimeBefore {
		t.Fatal("all-skip restarted runtime")
	}
	if !extA.Valid() || !extB.Valid() {
		t.Fatal("all-skip cleared live fixture generations")
	}
	if got := readFile(extB, "data/docs/ts-b.txt"); got != "target-ts-b" {
		t.Fatalf("all-skip changed ts-b: %q", got)
	}
	finalStatus := p7Admin(t, m, target, plugins.Local).do(nil, 200)
	if !finalStatus.Active || len(finalStatus.Grants) != 2 || finalStatus.Count != 2 {
		t.Fatalf("all-skip changed P7 state: %+v", finalStatus)
	}
}

func ownerRowName(t *testing.T, snapshot *pluginstorage.OwnerSnapshot) string {
	t.Helper()
	if snapshot == nil || len(snapshot.Tables) != 1 || len(snapshot.Tables[0].Rows) != 1 {
		t.Fatalf("unexpected merge snapshot tables: %+v", snapshot)
	}
	var name string
	if err := json.Unmarshal(snapshot.Tables[0].Rows[0]["name"], &name); err != nil {
		t.Fatal(err)
	}
	return name
}

func TestPluginManagerMergeCapabilityPreviewApplyAndRollback(t *testing.T) {
	m := testManager(t)
	source := create(t, m, "phase3c-merge-source").ID
	rtSource := enabledRuntime(t, m, source)
	srcMerge := registerControlledFixture(t, rtSource, "merge-owner", "extension-storage")
	srcOther := registerControlledFixture(t, rtSource, "other-owner", "extension-storage")
	mustControlled(t, srcMerge, "fixture_storage", map[string]any{"op": "create", "table": "stickers", "values": map[string]any{"name": "incoming-row", "usageCount": 1}})
	mustControlled(t, srcMerge, "fixture_storage", map[string]any{"op": "kv_set", "key": "incoming-only", "value": map[string]any{"v": 1}})
	mustControlled(t, srcOther, "fixture_storage", map[string]any{"op": "create", "table": "stickers", "values": map[string]any{"name": "other-row", "usageCount": 1}})
	archive, err := m.InstanceZIP(source)
	if err != nil {
		t.Fatal(err)
	}

	target := create(t, m, "phase3c-merge-target").ID
	rtTarget := enabledRuntime(t, m, target)
	mergeCalls := 0
	failMerge := false
	expectedCurrent := "current-row"
	mergeJSON := func(_ context.Context, currentRaw, incomingRaw []byte) ([]byte, error) {
		mergeCalls++
		var current, incoming pluginbackup.OwnerData
		if err := json.Unmarshal(currentRaw, &current); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(incomingRaw, &incoming); err != nil {
			return nil, err
		}
		if current.PluginID != "merge-owner" || incoming.PluginID != "merge-owner" {
			return nil, errors.New("unexpected merge identity")
		}
		if ownerRowName(t, current.Storage) != expectedCurrent || ownerRowName(t, incoming.Storage) != "incoming-row" {
			return nil, fmt.Errorf("unexpected merge inputs current=%s incoming=%s",
				ownerRowName(t, current.Storage), ownerRowName(t, incoming.Storage))
		}
		if failMerge {
			return nil, errors.New("synthetic manager merge failure")
		}
		snapshot := *incoming.Storage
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
		snapshot.KV = append(snapshot.KV, pluginstorage.KVPair{Key: "merged", Value: json.RawMessage(`{"from":"manager-merge"}`)})
		result := incoming
		result.Storage = &snapshot
		return json.Marshal(result)
	}
	targetMerge := registerControlledFixtureWithConfig(t, rtTarget, "merge-owner", "extension-storage", func(cfg *pluginpoc.ExtensionConfig) {
		cfg.MergeBackupVersion = 1
		cfg.MergeBackup = mergeJSON
	})
	_ = targetMerge
	targetOther := registerControlledFixture(t, rtTarget, "other-owner", "extension-storage")
	mustControlled(t, targetMerge, "fixture_storage", map[string]any{"op": "create", "table": "stickers", "values": map[string]any{"name": "current-row", "usageCount": 1}})
	mustControlled(t, targetMerge, "fixture_storage", map[string]any{"op": "kv_set", "key": "current-only", "value": map[string]any{"v": 2}})
	mustControlled(t, targetOther, "fixture_storage", map[string]any{"op": "create", "table": "stickers", "values": map[string]any{"name": "target-other-row", "usageCount": 1}})

	preview, err := m.PreviewPluginRestore(t.Context(), target, archive)
	if err != nil {
		t.Fatal(err)
	}
	previewByID := map[string]PluginRestorePreview{}
	for _, item := range preview {
		previewByID[item.ID] = item
	}
	if item := previewByID["merge-owner"]; !item.MergeSupported || item.MergeSupportedVersion != 1 {
		t.Fatalf("merge-owner preview = %+v", item)
	}
	if item := previewByID["other-owner"]; item.MergeSupported {
		t.Fatalf("unrelated owner advertised merge: %+v", item)
	}
	rtBeforeInvalid := m.instances[target].runtime
	if _, err := m.RestoreInstancePlugins(target, archive, map[string]pluginbackup.RestorePolicy{
		"other-owner": pluginbackup.RestoreMerge,
	}); !errors.Is(err, pluginbackup.ErrMergeUnsupported) {
		t.Fatalf("unrelated merge choice = %v", err)
	}
	if m.instances[target].runtime != rtBeforeInvalid {
		t.Fatal("unsupported merge choice restarted runtime")
	}

	result, err := m.RestoreInstancePlugins(target, archive, map[string]pluginbackup.RestorePolicy{
		"merge-owner": pluginbackup.RestoreMerge, "other-owner": pluginbackup.RestoreSkip,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Applied) != 1 || result.Applied[0] != "merge-owner" || len(result.Skipped) != 1 || result.Skipped[0] != "other-owner" || mergeCalls != 1 {
		t.Fatalf("manager merge apply = %+v calls=%d err=%v", result, mergeCalls, err)
	}
	rtAfter := m.instances[target].runtime
	mergedExt := registerControlledFixtureWithConfig(t, rtAfter, "merge-owner", "extension-storage", func(cfg *pluginpoc.ExtensionConfig) {
		cfg.MergeBackupVersion = 1
		cfg.MergeBackup = mergeJSON
	})
	if rows := mustControlled(t, mergedExt, "fixture_storage", map[string]any{"op": "select", "table": "stickers"}); !strings.Contains(rows, "incoming-row") {
		t.Fatalf("manager merged rows = %s", rows)
	}
	for _, key := range []string{"incoming-only", "current-only", "merged"} {
		if kv := mustControlled(t, mergedExt, "fixture_storage", map[string]any{"op": "kv_get", "key": key}); kv == "" {
			t.Fatalf("manager merged kv %s missing", key)
		}
	}
	otherAfter := registerControlledFixture(t, rtAfter, "other-owner", "extension-storage")
	if rows := mustControlled(t, otherAfter, "fixture_storage", map[string]any{"op": "select", "table": "stickers"}); !strings.Contains(rows, "target-other-row") {
		t.Fatalf("manager skipped other-owner rows = %s", rows)
	}

	// Declared supported version 1 rejects an incoming snapshot version 2.
	v2Archive := replaceZipMember(t, archive, func(name string) bool { return name == "plugins.json" }, func(data []byte) []byte {
		var doc map[string]any
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		pluginsList, _ := doc["plugins"].([]any)
		for _, raw := range pluginsList {
			plugin, _ := raw.(map[string]any)
			if plugin["id"] != "merge-owner" {
				continue
			}
			storage, _ := plugin["storage"].(map[string]any)
			storage["version"] = 2
		}
		out, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return out
	})
	v2Preview, err := m.PreviewPluginRestore(t.Context(), target, v2Archive)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range v2Preview {
		if item.ID == "merge-owner" && item.MergeSupported {
			t.Fatalf("unsupported version preview advertised merge: %+v", item)
		}
	}
	rtBeforeVersion := m.instances[target].runtime
	if _, err := m.RestoreInstancePlugins(target, v2Archive, map[string]pluginbackup.RestorePolicy{
		"merge-owner": pluginbackup.RestoreMerge, "other-owner": pluginbackup.RestoreSkip,
	}); !errors.Is(err, pluginbackup.ErrVersion) {
		t.Fatalf("unsupported declared version outcome = %v", err)
	}
	if m.instances[target].runtime != rtBeforeVersion {
		t.Fatal("unsupported declared version restarted runtime")
	}

	// Callback failure rolls back to unchanged target data.
	if out, err := controlledCall(t, mergedExt, "fixture_storage", map[string]any{"op": "update", "table": "stickers", "where": map[string]any{"name": "incoming-row"}, "values": map[string]any{"name": "before-error"}}); err != nil {
		t.Fatalf("prepare merge error row: %v %s", err, out)
	}
	expectedCurrent = "before-error"
	failMerge = true
	callsBeforeError := mergeCalls
	if _, err := m.RestoreInstancePlugins(target, archive, map[string]pluginbackup.RestorePolicy{
		"merge-owner": pluginbackup.RestoreMerge, "other-owner": pluginbackup.RestoreSkip,
	}); err == nil || !strings.Contains(err.Error(), "synthetic manager merge failure") {
		t.Fatalf("manager merge failure outcome = %v", err)
	}
	if mergeCalls != callsBeforeError+1 {
		t.Fatalf("merge callback calls after failure = %d", mergeCalls)
	}
	rtFinal := m.instances[target].runtime
	finalExt := registerControlledFixture(t, rtFinal, "merge-owner", "extension-storage")
	if rows := mustControlled(t, finalExt, "fixture_storage", map[string]any{"op": "select", "table": "stickers"}); !strings.Contains(rows, "before-error") {
		t.Fatalf("merge failure changed target rows = %s", rows)
	}
	finalOther := registerControlledFixture(t, rtFinal, "other-owner", "extension-storage")
	if rows := mustControlled(t, finalOther, "fixture_storage", map[string]any{"op": "select", "table": "stickers"}); !strings.Contains(rows, "target-other-row") {
		t.Fatalf("merge failure changed skipped owner = %s", rows)
	}
}

func TestLegacyPluginArchiveRestoreRevokesGrants(t *testing.T) {
	m := testManager(t)
	source := create(t, m, "phase3c-legacy-source").ID
	enabledRuntime(t, m, source)
	installAndCountLocal(t, m, source)
	p7Admin(t, m, source, plugins.Local).checkDialogue("allowed", "fixture-echo #1", nil)
	archive, err := m.InstanceZIP(source)
	if err != nil {
		t.Fatal(err)
	}
	legacyRecord := map[string]any{
		"revision": "legacy-r1", "artifact": localArtifact(t, "local-upgrade"),
		"approvedDigest": "legacy-digest", "enabled": true,
		"grants": []string{plugins.Echo, plugins.Count}, "sessions": []string{"allowed"},
		"allSessions": false, "count": 5, "audit": []string{"legacy grant"},
	}
	data, err := json.Marshal(legacyRecord)
	if err != nil {
		t.Fatal(err)
	}
	payload := storage.ModulePayload{ModuleID: "frostagent.plugins", RecordID: plugins.Local, FormatVersion: 1, Data: data}
	payload.SHA256 = storage.ModulePayloadDigest(data)
	modulesRaw, err := json.Marshal(backup.ModulePayloads{ProtocolVersion: storage.ModulePayloadProtocol, Records: []storage.ModulePayload{payload}})
	if err != nil {
		t.Fatal(err)
	}
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	var legacy bytes.Buffer
	writer := zip.NewWriter(&legacy)
	for _, member := range reader.File {
		if member.Name == "plugins.json" || strings.HasPrefix(member.Name, "plugins/") {
			continue
		}
		data, err := readZipMember(member)
		if err != nil {
			t.Fatal(err)
		}
		if member.Name == "modules.json" {
			data = modulesRaw
		}
		header := &zip.FileHeader{Name: member.Name, Method: zip.Deflate}
		target, err := writer.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := target.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := backup.DecodeInstanceZIP(legacy.Bytes()); err != nil {
		t.Fatalf("legacy archive decode: %v", err)
	}
	restored, err := m.RestoreInstanceZIP("phase3c-legacy-restored", legacy.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	enabledRuntime(t, m, restored.ID)
	admin := p7Admin(t, m, restored.ID, plugins.Local)
	status := admin.do(nil, 200)
	if !status.Installed || status.Enabled || status.Active || len(status.Grants) != 0 ||
		!status.RequiresReauthorization || !status.EnabledIntent || status.Count != 5 || status.Version != "1.1.0" {
		t.Fatalf("legacy restored status = %+v", status)
	}
	modules, err := m.db.ModulePayloads(t.Context(), restored.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, module := range modules {
		if module.ModuleID == "frostagent.plugins" && strings.Contains(string(module.Data), `"grants"`) {
			t.Fatalf("legacy restore leaked grants: %s", module.Data)
		}
	}
	admin.do(map[string]any{"action": "enable"}, 400)
	admin.checkDialogue("allowed", "", nil)
	admin.grant(plugins.Echo, plugins.Count)
	if s := admin.action("enable"); !s.Active {
		t.Fatalf("legacy reauthorization failed: %+v", s)
	}
}

func TestPluginBackupRoundTripPostgresInstance(t *testing.T) {
	base := os.Getenv("FROSTAGENT_TEST_POSTGRES_DSN")
	if base == "" {
		t.Skip("FROSTAGENT_TEST_POSTGRES_DSN is unset")
	}
	parsed, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("fa_3c_instance_%d", time.Now().UnixNano())
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE`); err != nil {
			t.Error(err)
		}
		admin.Close()
	}()
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	root := t.TempDir()
	db, err := storage.OpenWithConfig(context.Background(), root, storage.Config{Backend: storage.Postgres, DSN: parsed.String()})
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewDatabaseWithDB(root, db)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	defer m.Close()
	source := create(t, m, "phase3c-pg-source").ID
	rt := enabledRuntime(t, m, source)
	refA, refB := fixtureSeed(t, rt, "pg-storage", "pg-a", "pg-b")
	installAndCountLocal(t, m, source)
	p7Admin(t, m, source, plugins.Local).checkDialogue("allowed", "fixture-echo #1", nil)
	archive, err := m.InstanceZIP(source)
	if err != nil {
		t.Fatal(err)
	}
	selectedArchive, err := m.InstanceZIPSelected(source, []string{"pg-a"})
	if err != nil {
		t.Fatal(err)
	}
	selected, err := backup.DecodeInstanceZIP(selectedArchive)
	if err != nil || selected.Plugins == nil || len(selected.Plugins.Plugins) != 1 {
		t.Fatalf("pg selective = %+v %v", selected.Plugins, err)
	}
	restored, err := m.RestoreInstanceZIP("phase3c-pg-restored", archive)
	if err != nil {
		t.Fatal(err)
	}
	rt2 := enabledRuntime(t, m, restored.ID)
	verifySeed(t, rt2, "pg-storage", "pg-a", "pg-b", refA, refB)
	adminP7 := p7Admin(t, m, restored.ID, plugins.Local)
	status := adminP7.do(nil, 200)
	if !status.Installed || status.Enabled || len(status.Grants) != 0 || !status.RequiresReauthorization || status.Count != 1 {
		t.Fatalf("pg restored plugin = %+v", status)
	}
	// Same-instance choice on Postgres.
	result, err := m.RestoreInstancePlugins(restored.ID, selectedArchive, map[string]pluginbackup.RestorePolicy{"pg-a": pluginbackup.RestoreOverwrite})
	if err != nil || len(result.Applied) != 1 || result.Applied[0] != "pg-a" {
		t.Fatalf("pg same-instance restore = %+v %v", result, err)
	}
	if err := m.PurgePluginData(restored.ID, "pg-a"); err != nil {
		t.Fatal(err)
	}
	if err := m.PurgePluginData(restored.ID, "pg-b"); err != nil {
		t.Fatal(err)
	}
}
