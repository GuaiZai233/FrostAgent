//go:build plugins

package pluginstorage_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginpoc"
	ps "github.com/GuaiZai233/FrostAgent/internal/pluginstorage"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func openSQLiteStorage(t *testing.T) *storage.DB {
	t.Helper()
	db, err := storage.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func tableDecl(table string, fields map[string]any, options ps.DefineOptions) ps.TableDeclaration {
	return ps.TableDeclaration{Table: table, Fields: fields, Options: options}
}

func declareReq(version int, tables []ps.TableDeclaration, migrations ...ps.Migration) ps.DeclareRequest {
	return ps.DeclareRequest{StorageVersion: version, Tables: tables, Migrations: migrations}
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func ownerVersion(t *testing.T, db *storage.DB, instance, plugin string) int {
	t.Helper()
	var version int
	if err := db.SQL.QueryRow(db.Bind(`SELECT storage_version FROM plugin_storage_owners WHERE instance_id=? AND plugin_id=?`), instance, plugin).Scan(&version); err != nil {
		t.Fatal(err)
	}
	return version
}

type controlledStorageHarness struct {
	t        *testing.T
	db       *storage.DB
	manager  *pluginlife.Manager
	instance string
	mu       sync.Mutex
	exts     map[string]chan *pluginpoc.Extension
	scripts  map[string]pluginpoc.ControlledScript
}

func loadControlledFixture(t *testing.T, fixture string) pluginpoc.ControlledScript {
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

func storageDeclarationV1() *ps.DeclareRequest {
	return &ps.DeclareRequest{
		StorageVersion: 1,
		Tables: []ps.TableDeclaration{
			tableDecl("stickers", map[string]any{
				"id":         "unsigned",
				"name":       map[string]any{"type": "string", "unique": true},
				"usageCount": map[string]any{"type": "unsigned", "default": 0},
				"tag":        map[string]any{"type": "string", "nullable": true},
			}, ps.DefineOptions{Primary: "id", AutoInc: true}),
		},
	}
}

func storageDeclarationFail() *ps.DeclareRequest {
	return &ps.DeclareRequest{
		StorageVersion: 2,
		Tables: []ps.TableDeclaration{
			tableDecl("stickers", map[string]any{
				"id":         "unsigned",
				"name":       map[string]any{"type": "string", "unique": true},
				"usageCount": "unsigned",
				"tag":        map[string]any{"type": "string", "nullable": true},
			}, ps.DefineOptions{Primary: "id", AutoInc: true}),
		},
		Migrations: []ps.Migration{{
			Version: 2,
			Steps:   []ps.MigrationStep{{Op: "dropField", Table: "stickers", Field: "doesNotExist"}},
		}},
	}
}

func (h *controlledStorageHarness) definitionFor(t *testing.T, pluginID, fixture string, onStart func(*pluginpoc.Extension)) pluginlife.Definition {
	t.Helper()
	script, ok := h.scripts[fixture]
	if !ok {
		t.Fatal("missing controlled fixture")
	}
	spec := pluginpoc.ExtensionSpec{
		RequiresServices: []string{ps.ServiceName},
		Tools:            []string{"fixture_storage"},
		Storage:          storageDeclarationV1(),
	}
	if fixture == "extension-storage-fail" {
		spec.Tools = []string{"fixture_storage_fail"}
		spec.Storage = storageDeclarationFail()
	}
	def, err := pluginpoc.NewExtensionDefinition(pluginpoc.ExtensionConfig{
		Identity: pluginpoc.ExtensionIdentity{
			Instance: h.instance, PluginID: pluginID,
			ArtifactID: script.Fixture(), ArtifactDigest: script.Digest(),
		},
		Spec:    spec,
		Script:  script,
		OnStart: onStart,
	})
	if err != nil {
		t.Fatal(err)
	}
	return def
}

func newControlledStorageHarness(t *testing.T, db *storage.DB, instance string) *controlledStorageHarness {
	t.Helper()
	manager := pluginlife.New(t.Context(), nil)
	def, err := ps.Definition(db, instance, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	h := &controlledStorageHarness{
		t: t, db: db, manager: manager, instance: instance,
		exts: make(map[string]chan *pluginpoc.Extension),
		scripts: map[string]pluginpoc.ControlledScript{
			"extension-storage":      loadControlledFixture(t, "extension-storage"),
			"extension-storage-fail": loadControlledFixture(t, "extension-storage-fail"),
		},
	}
	t.Cleanup(func() { _ = manager.Close() })
	return h
}

func (h *controlledStorageHarness) registerExtension(t *testing.T, pluginID string) *pluginpoc.Extension {
	t.Helper()
	events := make(chan *pluginpoc.Extension, 8)
	h.mu.Lock()
	h.exts[pluginID] = events
	h.mu.Unlock()
	def := h.definitionFor(t, pluginID, "extension-storage", func(ext *pluginpoc.Extension) {
		events <- ext
	})
	if err := h.manager.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	return h.waitExtension(t, pluginID, pluginlife.Active)
}

func (h *controlledStorageHarness) waitExtension(t *testing.T, id string, want pluginlife.State) *pluginpoc.Extension {
	t.Helper()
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
			t.Fatalf("extension %s state = %+v (%v), want %s", id, status, status.Err, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func callFixture(t *testing.T, ext *pluginpoc.Extension, request map[string]any) (string, error) {
	t.Helper()
	raw, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	return ext.CallTool(context.Background(), "fixture_storage", string(raw))
}

func mustFixture(t *testing.T, ext *pluginpoc.Extension, request map[string]any) string {
	t.Helper()
	out, err := callFixture(t, ext, request)
	if err != nil {
		t.Fatalf("fixture %s: %v", request["op"], err)
	}
	return out
}

func physicalCount(t *testing.T, db *storage.DB, instance, plugin, logical string) int {
	t.Helper()
	table := quoteIdent(storage.PluginStoragePhysicalTable(instance, plugin, logical))
	var count int
	if err := db.SQL.QueryRow(db.Bind(`SELECT COUNT(*) FROM ` + table)).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func pluginStorageSchemaObjectCount(t *testing.T, db *storage.DB) int {
	t.Helper()
	var count int
	if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name LIKE 'plugin_storage_%'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func ownerRowCount(t *testing.T, db *storage.DB, instance, plugin string) int {
	t.Helper()
	var exists int
	if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='plugin_storage_owners'`).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists == 0 {
		return 0
	}
	var count int
	if err := db.SQL.QueryRow(db.Bind(`SELECT COUNT(*) FROM plugin_storage_owners WHERE instance_id=? AND plugin_id=?`), instance, plugin).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func goDeclareDefinition(pluginID string, declaration ps.DeclareRequest, after func(context.Context, ps.Client) error) pluginlife.Definition {
	return pluginlife.Definition{
		ID: pluginID, Version: "1", Source: pluginlife.Local,
		RequiresServices: []string{ps.ServiceName},
		Activate: func(ctx context.Context, run *pluginlife.Run) error {
			client := ps.ForRun(run)
			if _, err := client.Declare(ctx, declaration); err != nil {
				return err
			}
			if after != nil {
				return after(ctx, client)
			}
			return nil
		},
	}
}

func (h *controlledStorageHarness) seedGoConsumer(t *testing.T, pluginID string, declaration ps.DeclareRequest, after func(context.Context, ps.Client) error) {
	t.Helper()
	def := goDeclareDefinition(pluginID, declaration, after)
	if err := h.manager.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	if err := h.manager.Remove(pluginID); err != nil {
		t.Fatal(err)
	}
}

func TestControlledTypeScriptActivationDeclarationFailures(t *testing.T) {
	ctx := t.Context()
	fieldsV2 := map[string]any{
		"id": "unsigned", "name": map[string]any{"type": "string", "unique": true},
		"usageCount": map[string]any{"type": "unsigned", "default": 0},
		"tag":        map[string]any{"type": "string", "nullable": true},
	}
	t.Run("downgrade", func(t *testing.T) {
		db := openSQLiteStorage(t)
		h := newControlledStorageHarness(t, db, "inst-ts-downgrade")
		id := "fixture-ts-downgrade"
		v2 := declareReq(2, []ps.TableDeclaration{tableDecl("stickers", fieldsV2, ps.DefineOptions{Primary: "id", AutoInc: true})})
		h.seedGoConsumer(t, id, v2, func(ctx context.Context, client ps.Client) error {
			_, err := client.Create(ctx, "stickers", map[string]any{"name": "kept", "usageCount": 2})
			return err
		})
		var schemaBefore string
		if err := db.SQL.QueryRow(db.Bind(`SELECT schema_json FROM plugin_storage_tables WHERE instance_id=? AND plugin_id=? AND logical_name='stickers'`), h.instance, id).Scan(&schemaBefore); err != nil {
			t.Fatal(err)
		}
		events := make(chan *pluginpoc.Extension, 1)
		def := h.definitionFor(t, id, "extension-storage", func(ext *pluginpoc.Extension) { events <- ext })
		if err := h.manager.Register(ctx, def, true); !errors.Is(err, ps.ErrDowngrade) {
			t.Fatalf("downgrade activation error = %v", err)
		}
		select {
		case <-events:
			t.Fatal("failed activation published tools")
		default:
		}
		if status, _ := h.manager.Status(id); status.State == pluginlife.Active {
			t.Fatalf("failed activation became active: %+v", status)
		}
		if version := ownerVersion(t, db, h.instance, id); version != 2 {
			t.Fatalf("downgrade changed version to %d", version)
		}
		if count := physicalCount(t, db, h.instance, id, "stickers"); count != 1 {
			t.Fatalf("downgrade changed data rows: %d", count)
		}
		var schemaAfter string
		if err := db.SQL.QueryRow(db.Bind(`SELECT schema_json FROM plugin_storage_tables WHERE instance_id=? AND plugin_id=? AND logical_name='stickers'`), h.instance, id).Scan(&schemaAfter); err != nil {
			t.Fatal(err)
		}
		if schemaAfter != schemaBefore {
			t.Fatalf("downgrade overwrote catalog: %s -> %s", schemaBefore, schemaAfter)
		}
	})

	t.Run("failed migration", func(t *testing.T) {
		db := openSQLiteStorage(t)
		h := newControlledStorageHarness(t, db, "inst-ts-fail")
		id := "fixture-ts-fail"
		v1 := declareReq(1, storageDeclarationV1().Tables)
		h.seedGoConsumer(t, id, v1, func(ctx context.Context, client ps.Client) error {
			_, err := client.Create(ctx, "stickers", map[string]any{"name": "keep", "usageCount": 1})
			return err
		})
		var schemaBefore string
		if err := db.SQL.QueryRow(db.Bind(`SELECT schema_json FROM plugin_storage_tables WHERE instance_id=? AND plugin_id=? AND logical_name='stickers'`), h.instance, id).Scan(&schemaBefore); err != nil {
			t.Fatal(err)
		}
		events := make(chan *pluginpoc.Extension, 1)
		def := h.definitionFor(t, id, "extension-storage-fail", func(ext *pluginpoc.Extension) { events <- ext })
		if err := h.manager.Register(ctx, def, true); err == nil {
			t.Fatal("failing activation migration succeeded")
		}
		select {
		case <-events:
			t.Fatal("migration failure published tools")
		default:
		}
		if status, _ := h.manager.Status(id); status.State == pluginlife.Active {
			t.Fatalf("migration failure became active: %+v", status)
		}
		if version := ownerVersion(t, db, h.instance, id); version != 1 {
			t.Fatalf("migration failure changed version to %d", version)
		}
		if count := physicalCount(t, db, h.instance, id, "stickers"); count != 1 {
			t.Fatalf("migration failure changed data rows: %d", count)
		}
		var schemaAfter string
		if err := db.SQL.QueryRow(db.Bind(`SELECT schema_json FROM plugin_storage_tables WHERE instance_id=? AND plugin_id=? AND logical_name='stickers'`), h.instance, id).Scan(&schemaAfter); err != nil {
			t.Fatal(err)
		}
		if schemaAfter != schemaBefore {
			t.Fatalf("migration failure overwrote catalog: %s -> %s", schemaBefore, schemaAfter)
		}
	})
}

func TestControlledTypeScriptStorageHeldAndCancelledActivation(t *testing.T) {
	t.Run("held generation fails closed without storage effects", func(t *testing.T) {
		ctx := t.Context()
		db := openSQLiteStorage(t)
		h := newControlledStorageHarness(t, db, "inst-ts-held")
		id := "fixture-held-storage"
		events := make(chan *pluginpoc.Extension, 1)
		base := h.definitionFor(t, id, "extension-storage", func(ext *pluginpoc.Extension) { events <- ext })
		held := base
		held.Activate = func(ctx context.Context, run *pluginlife.Run) error {
			if err := run.Hold(); err != nil {
				return err
			}
			return base.Activate(ctx, run)
		}
		if err := h.manager.Register(ctx, held, true); !errors.Is(err, pluginlife.ErrRetired) {
			t.Fatalf("held storage activation error = %v", err)
		}
		select {
		case <-events:
			t.Fatal("held storage activation published tools")
		default:
		}
		if status, _ := h.manager.Status(id); status.State == pluginlife.Active {
			t.Fatalf("held storage activation became active: %+v", status)
		}
		if count := pluginStorageSchemaObjectCount(t, db); count != 0 {
			t.Fatalf("held storage declaration created %d schema objects", count)
		}
		if count := ownerRowCount(t, db, h.instance, id); count != 0 {
			t.Fatalf("held storage declaration created %d owner rows", count)
		}
		// A later unheld activation (after host approval) declares normally.
		unheldID := "fixture-unheld-storage"
		started := make(chan *pluginpoc.Extension, 1)
		unheld := h.definitionFor(t, unheldID, "extension-storage", func(ext *pluginpoc.Extension) { started <- ext })
		if err := h.manager.Register(ctx, unheld, true); err != nil {
			t.Fatal(err)
		}
		var ext *pluginpoc.Extension
		select {
		case ext = <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("unheld storage extension did not start")
		}
		if version := ownerVersion(t, db, h.instance, unheldID); version != 1 {
			t.Fatalf("unheld declaration version = %d", version)
		}
		if out := mustFixture(t, ext, map[string]any{"op": "create", "table": "stickers", "values": map[string]any{"name": "approved"}}); out == "" {
			t.Fatal("unheld tool returned nothing")
		}
	})

	t.Run("cancelled activation", func(t *testing.T) {
		ctx := t.Context()
		db := openSQLiteStorage(t)
		h := newControlledStorageHarness(t, db, "inst-ts-cancel")
		id := "fixture-cancel-storage"
		events := make(chan *pluginpoc.Extension, 1)
		base := h.definitionFor(t, id, "extension-storage", func(ext *pluginpoc.Extension) { events <- ext })
		canceled := base
		canceled.Activate = func(ctx context.Context, run *pluginlife.Run) error {
			child, cancel := context.WithCancel(ctx)
			cancel()
			return base.Activate(child, run)
		}
		if err := h.manager.Register(ctx, canceled, true); err == nil {
			t.Fatal("cancelled activation succeeded")
		}
		select {
		case <-events:
			t.Fatal("cancelled activation published tools")
		default:
		}
		if status, _ := h.manager.Status(id); status.State == pluginlife.Active {
			t.Fatalf("cancelled activation became active: %+v", status)
		}
		if pluginStorageSchemaObjectCount(t, db) != 0 {
			t.Fatal("cancelled activation created storage schema objects")
		}
		if ownerRowCount(t, db, h.instance, id) != 0 {
			t.Fatal("cancelled activation committed storage declaration")
		}
	})
}

func TestGoPluginActivationStorageDeclaration(t *testing.T) {
	ctx := t.Context()
	db := openSQLiteStorage(t)
	h := newControlledStorageHarness(t, db, "inst-go")
	id := "go-declare"
	v1 := declareReq(1, []ps.TableDeclaration{tableDecl("entries", map[string]any{
		"id": "unsigned", "name": "string",
	}, ps.DefineOptions{Primary: "id", AutoInc: true})})
	if err := h.manager.Register(ctx, goDeclareDefinition(id, v1, func(ctx context.Context, client ps.Client) error {
		_, err := client.Create(ctx, "entries", map[string]any{"name": "first"})
		return err
	}), true); err != nil {
		t.Fatal(err)
	}
	if ownerVersion(t, db, h.instance, id) != 1 || physicalCount(t, db, h.instance, id, "entries") != 1 {
		t.Fatal("GO declaration activation did not apply storage")
	}
	if err := h.manager.Remove(id); err != nil {
		t.Fatal(err)
	}
	failing := declareReq(2, []ps.TableDeclaration{tableDecl("entries", map[string]any{
		"id": "unsigned", "name": "string",
	}, ps.DefineOptions{Primary: "id", AutoInc: true})},
		ps.Migration{Version: 2, Steps: []ps.MigrationStep{{Op: "dropField", Table: "entries", Field: "missing"}}},
	)
	if err := h.manager.Register(ctx, goDeclareDefinition(id, failing, nil), true); err == nil {
		t.Fatal("failing Go activation declaration succeeded")
	}
	if ownerVersion(t, db, h.instance, id) != 1 || physicalCount(t, db, h.instance, id, "entries") != 1 {
		t.Fatal("failing Go activation changed storage")
	}
	if status, _ := h.manager.Status(id); status.State == pluginlife.Active {
		t.Fatalf("failed Go activation became active: %+v", status)
	}
	if err := h.manager.Remove(id); err != nil {
		t.Fatal(err)
	}
	fixed := declareReq(2, []ps.TableDeclaration{tableDecl("entries", map[string]any{
		"id": "unsigned", "name": "string",
	}, ps.DefineOptions{Primary: "id", AutoInc: true})},
		ps.Migration{Version: 2, Steps: []ps.MigrationStep{{Op: "transform", Table: "entries", Field: "name", Action: "upper"}}},
	)
	if err := h.manager.Register(ctx, goDeclareDefinition(id, fixed, nil), true); err != nil {
		t.Fatal(err)
	}
	if ownerVersion(t, db, h.instance, id) != 2 {
		t.Fatal("retried Go activation did not advance version")
	}
	var name string
	table := quoteIdent(storage.PluginStoragePhysicalTable(h.instance, id, "entries"))
	if err := db.SQL.QueryRow(`SELECT name FROM ` + table).Scan(&name); err != nil || name != "FIRST" {
		t.Fatalf("retried Go activation data: %q %v", name, err)
	}
}

func TestControlledTypeScriptStorageEndToEnd(t *testing.T) {
	ctx := t.Context()
	db := openSQLiteStorage(t)
	h := newControlledStorageHarness(t, db, "inst-ts")
	ext := h.registerExtension(t, "fixture-ts-storage-a")
	if version := ownerVersion(t, db, "inst-ts", "fixture-ts-storage-a"); version != 1 {
		t.Fatalf("activation declaration version = %d", version)
	}

	var out string
	for _, name := range []string{"cat", "dog"} {
		out = mustFixture(t, ext, map[string]any{"op": "create", "table": "stickers", "values": map[string]any{"name": name, "usageCount": 2}})
	}
	var created map[string]any
	if err := json.Unmarshal([]byte(out), &created); err != nil || created["name"] != "dog" {
		t.Fatalf("create: %s %v", out, err)
	}
	out = mustFixture(t, ext, map[string]any{
		"op": "select", "table": "stickers",
		"query": map[string]any{"where": map[string]any{"name": "cat"}},
	})
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 1 || rows[0]["name"] != "cat" {
		t.Fatalf("select: %s %v", out, err)
	}
	out = mustFixture(t, ext, map[string]any{
		"op": "update", "table": "stickers", "where": map[string]any{"name": "cat"},
		"values": map[string]any{"usageCount": 5},
	})
	if out != "1" {
		t.Fatalf("update: %s", out)
	}
	out = mustFixture(t, ext, map[string]any{
		"op": "aggregate", "table": "stickers",
		"query": map[string]any{"aggregate": []map[string]any{{"op": "sum", "field": "usageCount"}}},
	})
	var agg map[string]any
	if err := json.Unmarshal([]byte(out), &agg); err != nil || fmt.Sprint(agg["sum_usageCount"]) != "7" {
		t.Fatalf("aggregate: %s %v", out, err)
	}
	out = mustFixture(t, ext, map[string]any{
		"op": "transaction",
		"operations": []map[string]any{
			{"op": "create", "table": "stickers", "values": map[string]any{"name": "tx", "usageCount": 1}},
			{"op": "update", "table": "stickers", "where": map[string]any{"name": "tx"}, "values": map[string]any{"tag": "done"}},
		},
	})
	if out == "" {
		t.Fatal("transaction returned nothing")
	}
	if _, err := callFixture(t, ext, map[string]any{
		"op": "transaction",
		"operations": []map[string]any{
			{"op": "create", "table": "stickers", "values": map[string]any{"name": "rolled-back", "usageCount": 1}},
			{"op": "update", "table": "stickers", "where": map[string]any{"name": "rolled-back"}, "values": map[string]any{"usageCount": "bad"}},
		},
	}); err == nil {
		t.Fatal("invalid transaction succeeded")
	}
	out = mustFixture(t, ext, map[string]any{"op": "select", "table": "stickers", "query": map[string]any{"where": map[string]any{"name": "rolled-back"}}})
	var rollbackRows []map[string]any
	_ = json.Unmarshal([]byte(out), &rollbackRows)
	if len(rollbackRows) != 0 {
		t.Fatalf("rolled back row persisted: %s", out)
	}
	mustFixture(t, ext, map[string]any{"op": "kv_set", "key": "settings", "value": map[string]any{"theme": "dark"}})
	out = mustFixture(t, ext, map[string]any{"op": "kv_get", "key": "settings"})
	var kv map[string]any
	if err := json.Unmarshal([]byte(out), &kv); err != nil || kv["theme"] != "dark" {
		t.Fatalf("kv get: %s %v", out, err)
	}

	// Isolation: another controlled extension with the same logical table gets
	// its own physical table and KV namespace.
	other := h.registerExtension(t, "fixture-ts-storage-b")
	out = mustFixture(t, other, map[string]any{"op": "select", "table": "stickers", "query": map[string]any{}})
	if out != "[]" {
		t.Fatalf("other extension saw foreign data: %s", out)
	}
	out = mustFixture(t, other, map[string]any{"op": "kv_get", "key": "settings"})
	if out != "null" {
		t.Fatalf("other extension saw foreign KV: %s", out)
	}

	// Revocation: disabling the storage provider retires the consumer; a new
	// generation resumes only after the provider returns, with data intact.
	if err := h.manager.Disable(ps.PluginID); err != nil {
		t.Fatal(err)
	}
	if _, err := callFixture(t, ext, map[string]any{"op": "select", "table": "stickers", "query": map[string]any{}}); err == nil {
		t.Fatal("revoked provider still answered")
	}
	h.waitExtension(t, "fixture-ts-storage-a", pluginlife.Waiting)
	if err := h.manager.Enable(ctx, ps.PluginID); err != nil {
		t.Fatal(err)
	}
	ext = h.waitExtension(t, "fixture-ts-storage-a", pluginlife.Active)
	out = mustFixture(t, ext, map[string]any{"op": "select", "table": "stickers", "query": map[string]any{}})
	if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 3 {
		t.Fatalf("data after provider re-enable: %s %v", out, err)
	}

	// Disable and re-enable the consumer itself: the old extension handle is
	// revoked and the new generation still sees persisted data and KV.
	if err := h.manager.Disable("fixture-ts-storage-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := callFixture(t, ext, map[string]any{"op": "select", "table": "stickers", "query": map[string]any{}}); err == nil {
		t.Fatal("disabled extension still answered")
	}
	if err := h.manager.Enable(ctx, "fixture-ts-storage-a"); err != nil {
		t.Fatal(err)
	}
	ext = h.waitExtension(t, "fixture-ts-storage-a", pluginlife.Active)
	out = mustFixture(t, ext, map[string]any{"op": "kv_get", "key": "settings"})
	if err := json.Unmarshal([]byte(out), &kv); err != nil || kv["theme"] != "dark" {
		t.Fatalf("kv after re-enable: %s %v", out, err)
	}
	if err := h.manager.Remove(ps.PluginID); !errors.Is(err, pluginlife.ErrConflict) {
		t.Fatalf("native storage plugin removal returned %v", err)
	}
}
