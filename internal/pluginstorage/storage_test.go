package pluginstorage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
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

type storageHarness struct {
	db       *storage.DB
	manager  *pluginlife.Manager
	provider pluginlife.Definition
	mu       sync.Mutex
	clients  map[string]Client
	pending  map[string]chan Client
}

func newStorageHarness(t *testing.T, db *storage.DB, instance string) *storageHarness {
	t.Helper()
	manager := pluginlife.New(t.Context(), nil)
	def, err := Definition(db, instance, "test")
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	h := &storageHarness{db: db, manager: manager, provider: def, clients: make(map[string]Client), pending: make(map[string]chan Client)}
	t.Cleanup(func() { _ = manager.Close() })
	return h
}

func (h *storageHarness) addConsumer(t *testing.T, id string) Client {
	t.Helper()
	h.mu.Lock()
	if client, ok := h.clients[id]; ok {
		h.mu.Unlock()
		return client
	}
	ready := make(chan Client, 8)
	h.pending[id] = ready
	h.mu.Unlock()
	def := pluginlife.Definition{
		ID: id, Version: "1", Source: pluginlife.Local, RequiresServices: []string{ServiceName},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			client := ForRun(run)
			h.mu.Lock()
			h.clients[id] = client
			h.mu.Unlock()
			select {
			case ready <- client:
			default:
			}
			return nil
		},
	}
	if err := h.manager.Register(t.Context(), def, true); err != nil {
		t.Fatal(err)
	}
	return h.waitConsumer(t, id)
}

func (h *storageHarness) waitConsumer(t *testing.T, id string) Client {
	t.Helper()
	h.mu.Lock()
	ready := h.pending[id]
	h.mu.Unlock()
	if ready == nil {
		h.mu.Lock()
		client := h.clients[id]
		h.mu.Unlock()
		return client
	}
	select {
	case client := <-ready:
		return client
	case <-time.After(3 * time.Second):
		t.Fatalf("consumer %s did not activate", id)
		return Client{}
	}
}

func TestDefineCRUDAndQueriesSQLite(t *testing.T) {
	ctx := t.Context()
	db := openSQLiteStorage(t)
	h := newStorageHarness(t, db, "inst-a")
	client := h.addConsumer(t, "consumer-a")

	fields := map[string]any{
		"id":         "unsigned",
		"name":       "string",
		"usageCount": "unsigned",
		"nickname":   map[string]any{"type": "string", "nullable": true},
		"active":     map[string]any{"type": "boolean", "default": true},
		"payload":    map[string]any{"type": "json", "nullable": true},
	}
	if _, err := client.Define(ctx, "stickers", fields, DefineOptions{
		Primary: "id", AutoInc: true,
		Indexes: []Index{{Fields: []string{"name"}, Unique: true}, {Fields: []string{"usageCount"}}},
	}); err != nil {
		t.Fatal(err)
	}
	row, err := client.Create(ctx, "stickers", map[string]any{"name": "first", "usageCount": int64(2), "payload": map[string]any{"k": "v"}})
	if err != nil {
		t.Fatal(err)
	}
	if row["id"].(int64) != 1 || row["active"] != true || row["nickname"] != nil {
		t.Fatalf("unexpected created row: %#v", row)
	}
	if _, err := client.Create(ctx, "stickers", map[string]any{"name": "second", "usageCount": 5}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Create(ctx, "stickers", map[string]any{"name": "first"}); err == nil {
		t.Fatal("unique index did not reject duplicate")
	}
	rows, err := client.Select(ctx, "stickers", SelectRequest{
		Where: map[string]any{"active": true},
		Order: "usageCount desc",
		Limit: 1, Offset: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0]["name"] != "first" {
		t.Fatalf("ordered page: %#v", rows)
	}
	rows, err = client.Select(ctx, "stickers", SelectRequest{
		Fields: []string{"name"},
		Where: []any{
			map[string]any{"field": "usageCount", "op": "gte", "value": 2},
			map[string]any{"field": "name", "op": "like", "value": "%s%"},
		},
	})
	if err != nil || len(rows) != 2 {
		t.Fatalf("where query: %#v %v", rows, err)
	}
	if _, ok := rows[0]["id"]; ok {
		t.Fatalf("projection leaked unselected field: %#v", rows[0])
	}
	updated, err := client.Update(ctx, "stickers", map[string]any{"name": "first"}, map[string]any{"usageCount": 9, "nickname": "one"})
	if err != nil || updated != 1 {
		t.Fatalf("update: %d %v", updated, err)
	}
	agg, err := client.Aggregate(ctx, "stickers", AggregateRequest{
		Aggregate: []AggregateItem{{Op: "sum", Field: "usageCount"}, {Op: "count"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	aggMap := agg.(map[string]any)
	if fmt.Sprint(aggMap["sum_usageCount"]) != "14" || fmt.Sprint(aggMap["count"]) != "2" {
		t.Fatalf("aggregate: %#v", aggMap)
	}
	grouped, err := client.Aggregate(ctx, "stickers", AggregateRequest{
		Aggregate: []AggregateItem{{Op: "count"}},
		GroupBy:   []string{"active"},
	})
	if err != nil || len(grouped.([]map[string]any)) != 1 {
		t.Fatalf("grouped aggregate: %#v %v", grouped, err)
	}
	removed, err := client.Remove(ctx, "stickers", map[string]any{"name": "second"})
	if err != nil || removed != 1 {
		t.Fatalf("remove: %d %v", removed, err)
	}
}

func TestBatchTransactionAndKVIsolation(t *testing.T) {
	ctx := t.Context()
	db := openSQLiteStorage(t)
	h := newStorageHarness(t, db, "inst-a")
	alice := h.addConsumer(t, "alice")
	bob := h.addConsumer(t, "bob")
	for _, c := range []Client{alice, bob} {
		if _, err := c.Define(ctx, "notes", map[string]any{
			"id": "unsigned", "body": "string", "n": map[string]any{"type": "integer", "default": 0},
		}, DefineOptions{Primary: "id", AutoInc: true}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := alice.Create(ctx, "notes", map[string]any{"body": "alice-only"}); err != nil {
		t.Fatal(err)
	}
	if rows, err := bob.Select(ctx, "notes", SelectRequest{}); err != nil || len(rows) != 0 {
		t.Fatalf("bob saw alice data: %#v %v", rows, err)
	}
	// A transaction rolls back all declarative operations on failure.
	results, err := alice.Transaction(ctx, []Operation{
		{Op: "create", Table: "notes", Values: map[string]any{"body": "tx1"}},
		{Op: "create", Table: "notes", Values: map[string]any{"body": "tx2"}},
		{Op: "update", Table: "notes", Where: map[string]any{"body": "tx1"}, Values: map[string]any{"n": 7}},
	})
	if err != nil || len(results) != 3 {
		t.Fatalf("transaction: %#v %v", results, err)
	}
	if _, err := alice.Transaction(ctx, []Operation{
		{Op: "create", Table: "notes", Values: map[string]any{"body": "rollback"}},
		{Op: "create", Table: "notes", Values: map[string]any{"body": 5}},
	}); err == nil {
		t.Fatal("invalid transaction unexpectedly succeeded")
	}
	rows, err := alice.Select(ctx, "notes", SelectRequest{Where: []any{map[string]any{"field": "n", "op": "eq", "value": 7}}})
	if err != nil || len(rows) != 1 {
		t.Fatalf("transaction result missing: %#v %v", rows, err)
	}
	if rows, _ := alice.Select(ctx, "notes", SelectRequest{Where: map[string]any{"body": "rollback"}}); len(rows) != 0 {
		t.Fatalf("rolled back row persisted: %#v", rows)
	}
	results, err = alice.Batch(ctx, []Operation{
		{Op: "create", Table: "notes", Values: map[string]any{"body": "batch1"}},
		{Op: "update", Table: "notes", Where: map[string]any{"body": "batch1"}, Values: map[string]any{"n": 3}},
	})
	if err != nil || len(results) != 2 {
		t.Fatalf("batch: %#v %v", results, err)
	}
	if err := alice.KVSet(ctx, "token", map[string]any{"count": 2}); err != nil {
		t.Fatal(err)
	}
	if err := bob.KVSet(ctx, "token", "bob"); err != nil {
		t.Fatal(err)
	}
	value, err := alice.KVGet(ctx, "token")
	if err != nil || fmt.Sprint(value.(map[string]any)["count"]) != "2" {
		t.Fatalf("kv isolation: %#v %v", value, err)
	}
	if _, err := alice.KVDelete(ctx, "token"); err != nil {
		t.Fatal(err)
	}
	if value, _ := alice.KVGet(ctx, "token"); value != nil {
		t.Fatalf("kv delete left value: %#v", value)
	}
	if value, _ := bob.KVGet(ctx, "token"); value != "bob" {
		t.Fatalf("bob kv lost: %#v", value)
	}
}

func tableDecl(table string, fields map[string]any, options DefineOptions) TableDeclaration {
	return TableDeclaration{Table: table, Fields: fields, Options: options}
}

func declareReq(version int, tables []TableDeclaration, migrations ...Migration) DeclareRequest {
	return DeclareRequest{StorageVersion: version, Tables: tables, Migrations: migrations}
}

func TestSchemaVersionDowngradeAndMigration(t *testing.T) {
	ctx := t.Context()
	db := openSQLiteStorage(t)
	h := newStorageHarness(t, db, "inst-a")
	client := h.addConsumer(t, "consumer-a")
	v1Fields := map[string]any{
		"id": "unsigned", "name": "string", "unused": map[string]any{"type": "string", "unique": true},
		"count": map[string]any{"type": "integer", "default": 0},
	}
	if _, err := client.Define(ctx, "things", v1Fields, DefineOptions{Primary: "id", AutoInc: true}); err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"a", "b"} {
		if _, err := client.Create(ctx, "things", map[string]any{"name": name, "unused": fmt.Sprintf("x%d", i), "count": 2}); err != nil {
			t.Fatal(err)
		}
	}
	// Compatible addition does not require a version bump.
	safeFields := map[string]any{
		"id": "unsigned", "name": "string", "unused": map[string]any{"type": "string", "unique": true},
		"count": map[string]any{"type": "integer", "default": 0},
		"extra": map[string]any{"type": "string", "nullable": true},
		"tag":   map[string]any{"type": "string", "default": "none"},
	}
	if _, err := client.Define(ctx, "things", safeFields, DefineOptions{
		Primary: "id", AutoInc: true,
		Indexes: []Index{{Fields: []string{"name"}}},
	}); err != nil {
		t.Fatal(err)
	}
	// A new unique index and a breaking rename require a version bump.
	if _, err := client.Define(ctx, "things", safeFields, DefineOptions{
		Primary: "id", AutoInc: true,
		Indexes: []Index{{Fields: []string{"name", "tag"}, Unique: true}},
	}); !errors.Is(err, ErrMigration) {
		t.Fatalf("unique index without bump: %v", err)
	}
	legacyNoBump := map[string]any{
		"id": "unsigned", "unused": map[string]any{"type": "string", "unique": true, "legacy": []string{"name"}},
		"count": map[string]any{"type": "integer", "default": 0},
		"extra": map[string]any{"type": "string", "nullable": true},
		"tag":   map[string]any{"type": "string", "default": "none"},
	}
	if _, err := client.Define(ctx, "things", legacyNoBump, DefineOptions{Primary: "id", AutoInc: true}); !errors.Is(err, ErrMigration) {
		t.Fatalf("legacy rename without bump: %v", err)
	}
	bad := map[string]any{"id": "unsigned", "name": "string"}
	if _, err := client.Define(ctx, "things", bad, DefineOptions{Primary: "id", AutoInc: true}); !errors.Is(err, ErrMigration) {
		t.Fatalf("breaking change without bump: %v", err)
	}
	// Explicit sequential migrations: drop unused/extra, rename name->title via
	// legacy, change count type, transform values.
	v3Fields := map[string]any{
		"id":    "unsigned",
		"title": map[string]any{"type": "string", "legacy": []string{"name"}, "unique": true},
		"count": map[string]any{"type": "text", "default": "0"},
		"tag":   map[string]any{"type": "string", "default": "none"},
	}
	if _, err := client.Declare(ctx, declareReq(3,
		[]TableDeclaration{tableDecl("things", v3Fields, DefineOptions{Primary: "id", AutoInc: true})},
		Migration{Version: 2, Steps: []MigrationStep{
			{Op: "dropField", Table: "things", Field: "unused"},
			{Op: "dropField", Table: "things", Field: "extra"},
			{Op: "transform", Table: "things", Field: "name", Action: "upper"},
		}},
		Migration{Version: 3, Steps: []MigrationStep{
			{Op: "changeType", Table: "things", Field: "count", Type: "text"},
			{Op: "transform", Table: "things", Field: "count", Action: "suffix", Value: "!"},
		}},
	)); err != nil {
		t.Fatal(err)
	}
	rows, err := client.Select(ctx, "things", SelectRequest{Order: "id asc"})
	if err != nil || len(rows) != 2 {
		t.Fatalf("migrated rows: %#v %v", rows, err)
	}
	if rows[0]["title"] != "A" || rows[0]["count"] != "2!" {
		t.Fatalf("migration values: %#v", rows[0])
	}
	next, err := client.Create(ctx, "things", map[string]any{"title": "C", "count": "9", "tag": "x"})
	if err != nil || next["id"].(int64) <= 2 {
		t.Fatalf("auto increment after migration: %#v %v", next, err)
	}
	// Downgrade is rejected before any migration runs and data stays intact.
	if _, err := client.Declare(ctx, declareReq(2,
		[]TableDeclaration{tableDecl("things", map[string]any{"id": "unsigned", "title": "string"}, DefineOptions{Primary: "id", AutoInc: true})},
		Migration{Version: 2, Steps: []MigrationStep{{Op: "dropTable", Table: "things"}}},
	)); !errors.Is(err, ErrDowngrade) {
		t.Fatalf("downgrade: %v", err)
	}
	unchanged, err := client.Select(ctx, "things", SelectRequest{Where: map[string]any{"title": "A"}})
	if err != nil || len(unchanged) != 1 {
		t.Fatalf("downgrade ran migration or damaged data: %#v %v", unchanged, err)
	}
	// A failed final migration rolls back its steps and leaves version/data.
	if _, err := client.Declare(ctx, declareReq(4,
		[]TableDeclaration{tableDecl("things", v3Fields, DefineOptions{Primary: "id", AutoInc: true})},
		Migration{Version: 4, Steps: []MigrationStep{
			{Op: "dropField", Table: "things", Field: "count"},
			{Op: "dropField", Table: "things", Field: "missing"},
		}},
	)); err == nil {
		t.Fatal("failing migration succeeded")
	}
	if version := ownerVersion(t, db, "inst-a", "consumer-a"); version != 3 {
		t.Fatalf("failed migration advanced version to %d", version)
	}
	rows, err = client.Select(ctx, "things", SelectRequest{})
	if err != nil || len(rows) != 3 {
		t.Fatalf("failed migration damaged data: %#v %v", rows, err)
	}
}

func ownerVersion(t *testing.T, db *storage.DB, instance, plugin string) int {
	t.Helper()
	var version int
	if err := db.SQL.QueryRow(db.Bind(`SELECT storage_version FROM plugin_storage_owners WHERE instance_id=? AND plugin_id=?`), instance, plugin).Scan(&version); err != nil {
		t.Fatal(err)
	}
	return version
}

func TestDeclareCommitsEachVersionAndResumes(t *testing.T) {
	ctx := t.Context()
	db := openSQLiteStorage(t)
	h := newStorageHarness(t, db, "inst-a")
	client := h.addConsumer(t, "consumer-a")
	if _, err := client.Define(ctx, "items", map[string]any{
		"id": "unsigned", "name": "string", "count": map[string]any{"type": "integer", "default": 0},
	}, DefineOptions{Primary: "id", AutoInc: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Create(ctx, "items", map[string]any{"name": "a", "count": 2}); err != nil {
		t.Fatal(err)
	}
	finalFields := map[string]any{
		"id": "unsigned", "name": "string", "count": map[string]any{"type": "text", "default": "0"},
	}
	// Version 2 commits independently; failing version 3 must retain version 2.
	if _, err := client.Declare(ctx, declareReq(3,
		[]TableDeclaration{tableDecl("items", finalFields, DefineOptions{Primary: "id", AutoInc: true})},
		Migration{Version: 2, Steps: []MigrationStep{{Op: "transform", Table: "items", Field: "name", Action: "upper"}}},
		Migration{Version: 3, Steps: []MigrationStep{
			{Op: "changeType", Table: "items", Field: "count", Type: "text"},
			{Op: "dropField", Table: "items", Field: "missing"},
		}},
	)); err == nil {
		t.Fatal("version 3 failure unexpectedly succeeded")
	}
	if version := ownerVersion(t, db, "inst-a", "consumer-a"); version != 2 {
		t.Fatalf("version after 2->3 failure = %d, want 2", version)
	}
	rows, err := client.Select(ctx, "items", SelectRequest{})
	if err != nil || len(rows) != 1 || rows[0]["name"] != "A" || fmt.Sprint(rows[0]["count"]) != "2" {
		t.Fatalf("version 2 changes not retained: %#v %v", rows, err)
	}
	// Retry resumes at 2->3.
	if _, err := client.Declare(ctx, declareReq(3,
		[]TableDeclaration{tableDecl("items", finalFields, DefineOptions{Primary: "id", AutoInc: true})},
		Migration{Version: 2, Steps: []MigrationStep{{Op: "transform", Table: "items", Field: "name", Action: "upper"}}},
		Migration{Version: 3, Steps: []MigrationStep{
			{Op: "changeType", Table: "items", Field: "count", Type: "text"},
			{Op: "transform", Table: "items", Field: "count", Action: "suffix", Value: "!"},
		}},
	)); err != nil {
		t.Fatal(err)
	}
	if version := ownerVersion(t, db, "inst-a", "consumer-a"); version != 3 {
		t.Fatalf("version after retry = %d", version)
	}
	rows, err = client.Select(ctx, "items", SelectRequest{})
	if err != nil || len(rows) != 1 || rows[0]["count"] != "2!" {
		t.Fatalf("resumed migration data: %#v %v", rows, err)
	}
	// Missing intermediate migration is rejected before changing anything.
	if _, err := client.Declare(ctx, declareReq(5,
		[]TableDeclaration{tableDecl("items", finalFields, DefineOptions{Primary: "id", AutoInc: true})},
		Migration{Version: 5, Steps: nil},
	)); !errors.Is(err, ErrMigration) {
		t.Fatalf("missing sequential migration: %v", err)
	}
	if version := ownerVersion(t, db, "inst-a", "consumer-a"); version != 3 {
		t.Fatalf("version changed on missing migration: %d", version)
	}
}

func TestCatalogValidationRejectsSilentContractChanges(t *testing.T) {
	ctx := t.Context()
	db := openSQLiteStorage(t)
	h := newStorageHarness(t, db, "inst-a")
	client := h.addConsumer(t, "consumer-a")
	baseFields := map[string]any{
		"id":    "unsigned",
		"name":  "string",
		"note":  map[string]any{"type": "string", "nullable": true},
		"label": map[string]any{"type": "string", "default": "a"},
	}
	options := DefineOptions{Primary: "id", AutoInc: true}
	if _, err := client.Define(ctx, "config", baseFields, options); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Create(ctx, "config", map[string]any{"name": "n1"}); err != nil {
		t.Fatal(err)
	}
	var before string
	if err := db.SQL.QueryRow(`SELECT schema_json FROM plugin_storage_tables WHERE instance_id='inst-a' AND plugin_id='consumer-a' AND logical_name='config'`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name        string
		fields      map[string]any
		options     DefineOptions
		declVersion int
	}{
		{"same category logical type", map[string]any{"id": "unsigned", "name": "text", "note": map[string]any{"type": "string", "nullable": true}, "label": map[string]any{"type": "string", "default": "a"}}, options, 1},
		{"json logical type", map[string]any{"id": "unsigned", "name": "json", "note": map[string]any{"type": "string", "nullable": true}, "label": map[string]any{"type": "string", "default": "a"}}, options, 1},
		{"nullability", map[string]any{"id": "unsigned", "name": "string", "note": "string", "label": map[string]any{"type": "string", "default": "a"}}, options, 1},
		{"default", map[string]any{"id": "unsigned", "name": "string", "note": map[string]any{"type": "string", "nullable": true}, "label": map[string]any{"type": "string", "default": "b"}}, options, 1},
		{"primary", map[string]any{"id": "unsigned", "name": "string", "note": map[string]any{"type": "string", "nullable": true}, "label": map[string]any{"type": "string", "default": "a"}}, DefineOptions{Primary: "name", AutoInc: false}, 1},
		{"autoInc", map[string]any{"id": "unsigned", "name": "string", "note": map[string]any{"type": "string", "nullable": true}, "label": map[string]any{"type": "string", "default": "a"}}, DefineOptions{Primary: "id", AutoInc: false}, 1},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if _, err := client.Declare(ctx, declareReq(test.declVersion,
				[]TableDeclaration{tableDecl("config", test.fields, test.options)},
			)); !errors.Is(err, ErrMigration) {
				t.Fatalf("%s change without migration: %v", test.name, err)
			}
			var after string
			if err := db.SQL.QueryRow(`SELECT schema_json FROM plugin_storage_tables WHERE instance_id='inst-a' AND plugin_id='consumer-a' AND logical_name='config'`).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if after != before {
				t.Fatalf("failed validation overwrote catalog: %s -> %s", before, after)
			}
		})
	}
	// Explicit migrations can change nullability/defaults/primary/autoInc.
	finalFields := map[string]any{
		"id":    "unsigned",
		"name":  map[string]any{"type": "string"},
		"note":  map[string]any{"type": "string", "default": "d"},
		"label": map[string]any{"type": "string", "default": "b"},
	}
	if _, err := client.Declare(ctx, declareReq(2,
		[]TableDeclaration{tableDecl("config", finalFields, DefineOptions{Primary: "name", AutoInc: false})},
		Migration{Version: 2, Steps: []MigrationStep{
			{Op: "transform", Table: "config", Field: "note", Action: "set", Value: "d"},
			{Op: "alterField", Table: "config", Fields: map[string]any{"note": map[string]any{"type": "string", "default": "d"}}},
			{Op: "alterField", Table: "config", Fields: map[string]any{"label": map[string]any{"type": "string", "default": "b"}}},
			{Op: "setPrimary", Table: "config", Field: "name", AutoInc: boolPtr(false)},
		}},
	)); err != nil {
		t.Fatal(err)
	}
	if version := ownerVersion(t, db, "inst-a", "consumer-a"); version != 2 {
		t.Fatalf("explicit contract migration version = %d", version)
	}
	rows, err := client.Select(ctx, "config", SelectRequest{})
	if err != nil || len(rows) != 1 || rows[0]["note"] != "d" || rows[0]["label"] != "a" {
		t.Fatalf("explicit contract migration data: %#v %v", rows, err)
	}
	if _, err := client.Create(ctx, "config", map[string]any{"id": 2, "name": "n2"}); err != nil {
		t.Fatal(err)
	}
	row, err := client.Select(ctx, "config", SelectRequest{Where: map[string]any{"name": "n2"}})
	if err != nil || len(row) != 1 || row[0]["label"] != "b" {
		t.Fatalf("explicit default migration: %#v %v", row, err)
	}
}

func boolPtr(value bool) *bool { return &value }

func TestMultiTableReconcileAtomicAndLegacyRollback(t *testing.T) {
	ctx := t.Context()
	db := openSQLiteStorage(t)
	h := newStorageHarness(t, db, "inst-a")
	client := h.addConsumer(t, "consumer-a")
	if _, err := client.Define(ctx, "first", map[string]any{"id": "unsigned", "oldName": "string"}, DefineOptions{Primary: "id", AutoInc: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Define(ctx, "second", map[string]any{"id": "unsigned", "kind": "string"}, DefineOptions{Primary: "id", AutoInc: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Create(ctx, "first", map[string]any{"oldName": "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Create(ctx, "second", map[string]any{"kind": "y"}); err != nil {
		t.Fatal(err)
	}
	failing := declareReq(2,
		[]TableDeclaration{
			tableDecl("first", map[string]any{"id": "unsigned", "newName": map[string]any{"type": "string", "legacy": []string{"oldName"}}}, DefineOptions{Primary: "id", AutoInc: true}),
			tableDecl("second", map[string]any{"id": "unsigned", "kind": "json"}, DefineOptions{Primary: "id", AutoInc: true}),
		},
		Migration{Version: 2, Steps: []MigrationStep{}},
	)
	if _, err := client.Declare(ctx, failing); !errors.Is(err, ErrMigration) {
		t.Fatalf("multi-table reconcile failure: %v", err)
	}
	if version := ownerVersion(t, db, "inst-a", "consumer-a"); version != 1 {
		t.Fatalf("failed multi-table reconcile advanced version to %d", version)
	}
	// The first table's legacy rename was rolled back with the failed final tx.
	if rows, err := client.Select(ctx, "first", SelectRequest{Order: "id asc"}); err != nil || len(rows) != 1 || rows[0]["oldName"] != "x" {
		t.Fatalf("legacy rename was not rolled back: %#v %v", rows, err)
	}
	good := declareReq(2,
		[]TableDeclaration{
			tableDecl("first", map[string]any{"id": "unsigned", "newName": map[string]any{"type": "string", "legacy": []string{"oldName"}}}, DefineOptions{Primary: "id", AutoInc: true}),
			tableDecl("second", map[string]any{"id": "unsigned", "kind": "string"}, DefineOptions{Primary: "id", AutoInc: true}),
		},
		Migration{Version: 2, Steps: []MigrationStep{}},
	)
	if _, err := client.Declare(ctx, good); err != nil {
		t.Fatal(err)
	}
	rows, err := client.Select(ctx, "first", SelectRequest{})
	if err != nil || len(rows) != 1 || rows[0]["newName"] != "x" {
		t.Fatalf("multi-table legacy rename: %#v %v", rows, err)
	}
}

func TestSplitMergeAndDropTableMigration(t *testing.T) {
	ctx := t.Context()
	db := openSQLiteStorage(t)
	h := newStorageHarness(t, db, "inst-a")
	client := h.addConsumer(t, "consumer-a")
	if _, err := client.Define(ctx, "people", map[string]any{
		"id": "unsigned", "name": "string", "groupName": "string",
	}, DefineOptions{Primary: "id", AutoInc: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Create(ctx, "people", map[string]any{"name": "a", "groupName": "g1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Create(ctx, "people", map[string]any{"name": "b", "groupName": "g2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Declare(ctx, declareReq(2,
		[]TableDeclaration{
			tableDecl("people", map[string]any{"id": "unsigned", "name": "string"}, DefineOptions{Primary: "id", AutoInc: true}),
			tableDecl("groups", map[string]any{"id": "unsigned", "label": "string"}, DefineOptions{Primary: "id", AutoInc: true}),
		},
		Migration{Version: 2, Steps: []MigrationStep{
			{Op: "splitTable", Source: "people", Target: "groups", Fields: map[string]any{
				"id": "unsigned", "label": "string",
			}, Options: &DefineOptions{Primary: "id", AutoInc: true}, Mapping: map[string]string{"label": "groupName"}},
			{Op: "transform", Table: "groups", Field: "label", Action: "upper"},
			{Op: "dropField", Table: "people", Field: "groupName"},
		}},
	)); err != nil {
		t.Fatal(err)
	}
	groups, err := client.Select(ctx, "groups", SelectRequest{Order: "id asc"})
	if err != nil || len(groups) != 2 || groups[0]["label"] != "G1" {
		t.Fatalf("split rows: %#v %v", groups, err)
	}
	if _, err := client.Define(ctx, "merged", map[string]any{
		"id": "unsigned", "label": "string",
	}, DefineOptions{Primary: "id", AutoInc: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Declare(ctx, declareReq(3,
		[]TableDeclaration{
			tableDecl("people", map[string]any{"id": "unsigned", "name": "string"}, DefineOptions{Primary: "id", AutoInc: true}),
			tableDecl("merged", map[string]any{"id": "unsigned", "label": "string"}, DefineOptions{Primary: "id", AutoInc: true}),
		},
		Migration{Version: 3, Steps: []MigrationStep{
			{Op: "mergeTable", Target: "merged", Sources: []string{"groups"}},
			{Op: "dropTable", Table: "groups"},
		}},
	)); err != nil {
		t.Fatal(err)
	}
	merged, err := client.Select(ctx, "merged", SelectRequest{Order: "id asc"})
	if err != nil || len(merged) != 2 {
		t.Fatalf("merged rows: %#v %v", merged, err)
	}
	if _, err := client.Select(ctx, "groups", SelectRequest{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("dropped table still visible: %v", err)
	}
}

func assertMergeRejectedPreserved(t *testing.T, ctx context.Context, db *storage.DB, client Client, instance, plugin, source, sourceField, sourceValue, target string) {
	t.Helper()
	if version := ownerVersion(t, db, instance, plugin); version != 1 {
		t.Fatalf("failed merge changed version to %d", version)
	}
	sourceRows, err := client.Select(ctx, source, SelectRequest{})
	if err != nil || len(sourceRows) != 1 || sourceRows[0][sourceField] != sourceValue {
		t.Fatalf("failed merge damaged source data: %#v %v", sourceRows, err)
	}
	targetRows, err := client.Select(ctx, target, SelectRequest{})
	if err != nil || len(targetRows) != 0 {
		t.Fatalf("failed merge changed target data: %#v %v", targetRows, err)
	}
	for _, logical := range []string{source, target} {
		var count int
		if err := db.SQL.QueryRow(db.Bind(`SELECT COUNT(*) FROM plugin_storage_tables WHERE instance_id=? AND plugin_id=? AND logical_name=?`), instance, plugin, logical).Scan(&count); err != nil || count != 1 {
			t.Fatalf("failed merge changed %q metadata: %d %v", logical, count, err)
		}
	}
}

func TestMergeTableMappingValidation(t *testing.T) {
	ctx := t.Context()
	reject := func(t *testing.T, mapping map[string]string) {
		t.Helper()
		db := openSQLiteStorage(t)
		h := newStorageHarness(t, db, "inst-merge")
		client := h.addConsumer(t, "consumer-merge")
		oldFields := map[string]any{"name": "string"}
		newFields := map[string]any{"label": "string"}
		if _, err := client.Define(ctx, "old", oldFields, DefineOptions{Primary: "name"}); err != nil {
			t.Fatal(err)
		}
		if _, err := client.Define(ctx, "new", newFields, DefineOptions{Primary: "label"}); err != nil {
			t.Fatal(err)
		}
		if _, err := client.Create(ctx, "old", map[string]any{"name": "a"}); err != nil {
			t.Fatal(err)
		}
		_, err := client.Declare(ctx, declareReq(2,
			[]TableDeclaration{tableDecl("new", newFields, DefineOptions{Primary: "label"})},
			Migration{Version: 2, Steps: []MigrationStep{{
				Op: "mergeTable", Target: "new", Sources: []string{"old"}, Mapping: mapping,
			}}},
		))
		if !errors.Is(err, ErrInvalid) {
			t.Fatalf("merge mapping %#v error = %v", mapping, err)
		}
		assertMergeRejectedPreserved(t, ctx, db, client, "inst-merge", "consumer-merge", "old", "name", "a", "new")
	}
	t.Run("no effective mapping", func(t *testing.T) { reject(t, nil) })
	t.Run("misspelled source field", func(t *testing.T) { reject(t, map[string]string{"label": "naem"}) })
	t.Run("bad target field", func(t *testing.T) { reject(t, map[string]string{"lable": "name"}) })

	t.Run("valid renamed mapping", func(t *testing.T) {
		db := openSQLiteStorage(t)
		h := newStorageHarness(t, db, "inst-merge-ok")
		client := h.addConsumer(t, "consumer-merge-ok")
		oldFields := map[string]any{"name": "string"}
		newFields := map[string]any{"label": "string"}
		if _, err := client.Define(ctx, "old", oldFields, DefineOptions{Primary: "name"}); err != nil {
			t.Fatal(err)
		}
		if _, err := client.Define(ctx, "new", newFields, DefineOptions{Primary: "label"}); err != nil {
			t.Fatal(err)
		}
		if _, err := client.Create(ctx, "old", map[string]any{"name": "a"}); err != nil {
			t.Fatal(err)
		}
		if _, err := client.Declare(ctx, declareReq(2,
			[]TableDeclaration{tableDecl("new", newFields, DefineOptions{Primary: "label"})},
			Migration{Version: 2, Steps: []MigrationStep{{
				Op: "mergeTable", Target: "new", Sources: []string{"old"}, Mapping: map[string]string{"label": "name"},
			}}},
		)); err != nil {
			t.Fatal(err)
		}
		rows, err := client.Select(ctx, "new", SelectRequest{})
		if err != nil || len(rows) != 1 || rows[0]["label"] != "a" {
			t.Fatalf("renamed merge rows: %#v %v", rows, err)
		}
		if _, err := client.Select(ctx, "old", SelectRequest{}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("merged source still present: %v", err)
		}
		if version := ownerVersion(t, db, "inst-merge-ok", "consumer-merge-ok"); version != 2 {
			t.Fatalf("valid merge version = %d", version)
		}
	})

	t.Run("valid explicit same-name mapping", func(t *testing.T) {
		db := openSQLiteStorage(t)
		h := newStorageHarness(t, db, "inst-merge-same")
		client := h.addConsumer(t, "consumer-merge-same")
		fields := map[string]any{"label": "string"}
		if _, err := client.Define(ctx, "old", fields, DefineOptions{Primary: "label"}); err != nil {
			t.Fatal(err)
		}
		if _, err := client.Define(ctx, "new", fields, DefineOptions{Primary: "label"}); err != nil {
			t.Fatal(err)
		}
		if _, err := client.Create(ctx, "old", map[string]any{"label": "same"}); err != nil {
			t.Fatal(err)
		}
		if _, err := client.Declare(ctx, declareReq(2,
			[]TableDeclaration{tableDecl("new", fields, DefineOptions{Primary: "label"})},
			Migration{Version: 2, Steps: []MigrationStep{{
				Op: "mergeTable", Target: "new", Sources: []string{"old"}, Mapping: map[string]string{"label": "label"},
			}}},
		)); err != nil {
			t.Fatal(err)
		}
		rows, err := client.Select(ctx, "new", SelectRequest{})
		if err != nil || len(rows) != 1 || rows[0]["label"] != "same" {
			t.Fatalf("same-name merge rows: %#v %v", rows, err)
		}
	})
}

func TestBooleanDeclareReactivation(t *testing.T) {
	run := func(t *testing.T, db *storage.DB, instance string) {
		t.Helper()
		ctx := t.Context()
		h := newStorageHarness(t, db, instance)
		client := h.addConsumer(t, "consumer-bool")
		fields := map[string]any{
			"id":     "unsigned",
			"name":   "string",
			"active": map[string]any{"type": "boolean", "default": false},
		}
		options := DefineOptions{Primary: "id", AutoInc: true}
		if _, err := client.Define(ctx, "flags", fields, options); err != nil {
			t.Fatal(err)
		}
		if _, err := client.Create(ctx, "flags", map[string]any{"name": "on", "active": true}); err != nil {
			t.Fatal(err)
		}
		if _, err := client.Create(ctx, "flags", map[string]any{"name": "off"}); err != nil {
			t.Fatal(err)
		}
		if _, err := client.Declare(ctx, declareReq(1,
			[]TableDeclaration{tableDecl("flags", fields, options)},
		)); err != nil {
			t.Fatalf("re-declaring boolean table: %v", err)
		}
		rows, err := client.Select(ctx, "flags", SelectRequest{Order: "id asc"})
		if err != nil || len(rows) != 2 || rows[0]["active"] != true || rows[1]["active"] != false {
			t.Fatalf("boolean values after re-declare: %#v %v", rows, err)
		}
		badFields := map[string]any{
			"id":     "unsigned",
			"name":   "string",
			"active": map[string]any{"type": "integer", "default": 0},
		}
		if _, err := client.Declare(ctx, declareReq(1,
			[]TableDeclaration{tableDecl("flags", badFields, options)},
		)); !errors.Is(err, ErrMigration) {
			t.Fatalf("implicit boolean to integer change: %v", err)
		}
		rows, err = client.Select(ctx, "flags", SelectRequest{Order: "id asc"})
		if err != nil || len(rows) != 2 || rows[0]["active"] != true || rows[1]["active"] != false {
			t.Fatalf("boolean values after rejected type change: %#v %v", rows, err)
		}
	}
	t.Run("sqlite", func(t *testing.T) {
		run(t, openSQLiteStorage(t), "inst-bool-sqlite")
	})
	t.Run("postgres", func(t *testing.T) {
		base := os.Getenv("FROSTAGENT_TEST_POSTGRES_DSN")
		if base == "" {
			t.Skip("FROSTAGENT_TEST_POSTGRES_DSN is unset")
		}
		config, cleanup := postgresTestConfig(t, base)
		defer cleanup()
		ctx := t.Context()
		db, err := storage.OpenWithConfig(ctx, t.TempDir(), config)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		run(t, db, "inst-bool-pg")
	})
}

func TestPersistenceReenableAndProviderReplacement(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := storage.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	h := newStorageHarness(t, db, "inst-a")
	client := h.addConsumer(t, "consumer-a")
	if _, err := client.Define(ctx, "items", map[string]any{"id": "unsigned", "name": "string"}, DefineOptions{Primary: "id", AutoInc: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Create(ctx, "items", map[string]any{"name": "kept"}); err != nil {
		t.Fatal(err)
	}
	if err := h.manager.Disable("consumer-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Select(ctx, "items", SelectRequest{}); !errors.Is(err, pluginlife.ErrRetired) {
		t.Fatalf("retired handle: %v", err)
	}
	if err := h.manager.Enable(ctx, "consumer-a"); err != nil {
		t.Fatal(err)
	}
	client = h.waitConsumer(t, "consumer-a")
	rows, err := client.Select(ctx, "items", SelectRequest{})
	if err != nil || len(rows) != 1 {
		t.Fatalf("re-enabled data: %#v %v", rows, err)
	}
	// Provider replacement with a different plugin ID must keep consumer data
	// scoped to the consumer, not the provider.
	if err := h.manager.Disable(PluginID); err != nil {
		t.Fatal(err)
	}
	altService, err := NewService(db, "inst-a")
	if err != nil {
		t.Fatal(err)
	}
	alt := pluginlife.Definition{
		ID: "storage-alt", Version: "2", Source: pluginlife.Local, ProvidesServices: []string{ServiceName},
		Activate: func(_ context.Context, run *pluginlife.Run) error {
			return run.ProvideService(ServiceName, operationsFor(altService))
		},
	}
	if err := h.manager.Register(ctx, alt, true); err != nil {
		t.Fatal(err)
	}
	client = h.waitConsumer(t, "consumer-a")
	rows, err = client.Select(ctx, "items", SelectRequest{})
	if err != nil || len(rows) != 1 || rows[0]["name"] != "kept" {
		t.Fatalf("data after provider replacement: %#v %v", rows, err)
	}
	_ = h.manager.Close()
	_ = db.Close()
	// Reopen the same database and instance/plugin: data persists.
	db2, err := storage.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	h2 := newStorageHarness(t, db2, "inst-a")
	client2 := h2.addConsumer(t, "consumer-a")
	rows, err = client2.Select(ctx, "items", SelectRequest{})
	if err != nil || len(rows) != 1 || rows[0]["name"] != "kept" {
		t.Fatalf("reopened data: %#v %v", rows, err)
	}
	// Another instance sharing the database is physically isolated.
	h3 := newStorageHarness(t, db2, "inst-b")
	other := h3.addConsumer(t, "consumer-a")
	if _, err := other.Define(ctx, "items", map[string]any{"id": "unsigned", "name": "string"}, DefineOptions{Primary: "id", AutoInc: true}); err != nil {
		t.Fatal(err)
	}
	if rows, err := other.Select(ctx, "items", SelectRequest{}); err != nil || len(rows) != 0 {
		t.Fatalf("instance isolation: %#v %v", rows, err)
	}
}

func TestCandidateFailureKeepsPublishedStorage(t *testing.T) {
	ctx := t.Context()
	db := openSQLiteStorage(t)
	h := newStorageHarness(t, db, "inst-a")
	client := h.addConsumer(t, "consumer-a")
	if _, err := client.Define(ctx, "items", map[string]any{"id": "unsigned", "name": "string"}, DefineOptions{Primary: "id", AutoInc: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Create(ctx, "items", map[string]any{"name": "ok"}); err != nil {
		t.Fatal(err)
	}
	status, _ := h.manager.Status(PluginID)
	candidate, err := h.manager.Prepare(ctx, PluginID, status.Generation)
	if err != nil {
		t.Fatal(err)
	}
	if err := candidate.Abort(); err != nil {
		t.Fatal(err)
	}
	if rows, err := client.Select(ctx, "items", SelectRequest{}); err != nil || len(rows) != 1 {
		t.Fatalf("aborted candidate disturbed provider: %#v %v", rows, err)
	}
}

func TestConcurrentOperations(t *testing.T) {
	ctx := t.Context()
	db := openSQLiteStorage(t)
	h := newStorageHarness(t, db, "inst-a")
	client := h.addConsumer(t, "consumer-a")
	if _, err := client.Define(ctx, "tasks", map[string]any{
		"id": "unsigned", "label": "string", "done": map[string]any{"type": "boolean", "default": false},
	}, DefineOptions{Primary: "id", AutoInc: true, Indexes: []Index{{Fields: []string{"label"}}}}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			label := fmt.Sprintf("task-%d", i)
			row, err := client.Create(ctx, "tasks", map[string]any{"label": label})
			if err != nil {
				errs <- err
				return
			}
			id := row["id"].(int64)
			if _, err := client.Update(ctx, "tasks", map[string]any{"id": id}, map[string]any{"done": true}); err != nil {
				errs <- err
				return
			}
			if err := client.KVSet(ctx, label, map[string]any{"id": id}); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	rows, err := client.Select(ctx, "tasks", SelectRequest{Where: map[string]any{"done": true}})
	if err != nil || len(rows) != 16 {
		t.Fatalf("concurrent rows: %d %v", len(rows), err)
	}
}

func TestPostgresPluginStorage(t *testing.T) {
	base := os.Getenv("FROSTAGENT_TEST_POSTGRES_DSN")
	if base == "" {
		t.Skip("FROSTAGENT_TEST_POSTGRES_DSN is unset")
	}
	config, cleanup := postgresTestConfig(t, base)
	defer cleanup()
	ctx := t.Context()
	db, err := storage.OpenWithConfig(ctx, t.TempDir(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := newStorageHarness(t, db, "inst-pg")
	client := h.addConsumer(t, "pg-consumer")
	fields := map[string]any{
		"id": "unsigned", "name": "string", "usageCount": "unsigned",
		"active":  map[string]any{"type": "boolean", "default": true},
		"payload": map[string]any{"type": "json", "nullable": true},
	}
	if _, err := client.Define(ctx, "stickers", fields, DefineOptions{
		Primary: "id", AutoInc: true,
		Indexes: []Index{{Fields: []string{"name"}, Unique: true}, {Fields: []string{"usageCount"}}},
	}); err != nil {
		t.Fatal(err)
	}
	row, err := client.Create(ctx, "stickers", map[string]any{"name": "pg", "usageCount": 3, "payload": map[string]any{"a": 1}})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(row["id"]) != "1" || row["active"] != true {
		t.Fatalf("pg created row: %#v", row)
	}
	updated, err := client.Update(ctx, "stickers", map[string]any{"name": "pg"}, map[string]any{"usageCount": 4})
	if err != nil || updated != 1 {
		t.Fatalf("pg update: %d %v", updated, err)
	}
	agg, err := client.Aggregate(ctx, "stickers", AggregateRequest{Aggregate: []AggregateItem{{Op: "sum", Field: "usageCount"}}})
	if err != nil || fmt.Sprint(agg.(map[string]any)["sum_usageCount"]) != "4" {
		t.Fatalf("pg aggregate: %#v %v", agg, err)
	}
	if err := client.KVSet(ctx, "k", []any{1, "two"}); err != nil {
		t.Fatal(err)
	}
	if value, err := client.KVGet(ctx, "k"); err != nil || fmt.Sprint(value) != "[1 two]" {
		t.Fatalf("pg kv: %#v %v", value, err)
	}
	if _, err := client.Declare(ctx, declareReq(2,
		[]TableDeclaration{tableDecl("stickers", map[string]any{
			"id": "unsigned", "name": "string", "usageCount": "string",
		}, DefineOptions{Primary: "id", AutoInc: true})},
		Migration{Version: 2, Steps: []MigrationStep{
			{Op: "changeType", Table: "stickers", Field: "usageCount", Type: "string"},
			{Op: "dropField", Table: "stickers", Field: "active"},
			{Op: "dropField", Table: "stickers", Field: "payload"},
		}},
	)); err != nil {
		t.Fatal(err)
	}
	rows, err := client.Select(ctx, "stickers", SelectRequest{})
	if err != nil || len(rows) != 1 || rows[0]["usageCount"] != "4" {
		t.Fatalf("pg migration: %#v %v", rows, err)
	}
	updated, err = client.Update(ctx, "stickers", map[string]any{"name": "pg"}, map[string]any{"usageCount": "5"})
	if err != nil || updated != 1 {
		t.Fatalf("pg update after migration: %d %v", updated, err)
	}
	next, err := client.Create(ctx, "stickers", map[string]any{"name": "pg2", "usageCount": "1"})
	if err != nil || fmt.Sprint(next["id"]) != "2" {
		t.Fatalf("pg auto increment after migration: %#v %v", next, err)
	}
	if _, err := db.SQL.ExecContext(ctx, db.Bind(`INSERT INTO instances(id, name, created_at) VALUES (?, ?, ?)`), "inst-pg", "pg-delete", "2026-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if err := db.PrepareDeletion(ctx, "inst-pg", 1); err != nil {
		t.Fatal(err)
	}
	if err := db.ConfirmDeletion(ctx, "inst-pg"); err != nil {
		t.Fatal(err)
	}
	pgRows, err := db.SQL.QueryContext(ctx, `SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema()`)
	if err != nil {
		t.Fatal(err)
	}
	var remaining int
	for pgRows.Next() {
		var name string
		if err := pgRows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		if len(name) > len("plugin_storage_t_") && name[:len("plugin_storage_t_")] == "plugin_storage_t_" {
			remaining++
		}
	}
	if err := pgRows.Close(); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("pg plugin storage tables survived deletion: %d", remaining)
	}
	var metadata int
	if err := db.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM plugin_storage_owners WHERE instance_id = 'inst-pg'`).Scan(&metadata); err != nil || metadata != 0 {
		t.Fatalf("pg plugin storage metadata survived deletion: %d %v", metadata, err)
	}
}

func TestPostgresDeclareVersionChainResume(t *testing.T) {
	base := os.Getenv("FROSTAGENT_TEST_POSTGRES_DSN")
	if base == "" {
		t.Skip("FROSTAGENT_TEST_POSTGRES_DSN is unset")
	}
	config, cleanup := postgresTestConfig(t, base)
	defer cleanup()
	ctx := t.Context()
	db, err := storage.OpenWithConfig(ctx, t.TempDir(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	h := newStorageHarness(t, db, "inst-pg-chain")
	client := h.addConsumer(t, "pg-chain")
	if _, err := client.Define(ctx, "items", map[string]any{
		"id": "unsigned", "name": "string", "count": map[string]any{"type": "integer", "default": 0},
	}, DefineOptions{Primary: "id", AutoInc: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Create(ctx, "items", map[string]any{"name": "a", "count": 2}); err != nil {
		t.Fatal(err)
	}
	finalFields := map[string]any{
		"id": "unsigned", "name": "string", "count": map[string]any{"type": "text", "default": "0"},
	}
	if _, err := client.Declare(ctx, declareReq(3,
		[]TableDeclaration{tableDecl("items", finalFields, DefineOptions{Primary: "id", AutoInc: true})},
		Migration{Version: 2, Steps: []MigrationStep{{Op: "transform", Table: "items", Field: "name", Action: "upper"}}},
		Migration{Version: 3, Steps: []MigrationStep{
			{Op: "changeType", Table: "items", Field: "count", Type: "text"},
			{Op: "dropField", Table: "items", Field: "missing"},
		}},
	)); err == nil {
		t.Fatal("pg version 3 failure unexpectedly succeeded")
	}
	if version := ownerVersion(t, db, "inst-pg-chain", "pg-chain"); version != 2 {
		t.Fatalf("pg version after failure = %d, want 2", version)
	}
	rows, err := client.Select(ctx, "items", SelectRequest{})
	if err != nil || len(rows) != 1 || rows[0]["name"] != "A" || fmt.Sprint(rows[0]["count"]) != "2" {
		t.Fatalf("pg version 2 changes not retained: %#v %v", rows, err)
	}
	if _, err := client.Declare(ctx, declareReq(3,
		[]TableDeclaration{tableDecl("items", finalFields, DefineOptions{Primary: "id", AutoInc: true})},
		Migration{Version: 2, Steps: []MigrationStep{{Op: "transform", Table: "items", Field: "name", Action: "upper"}}},
		Migration{Version: 3, Steps: []MigrationStep{
			{Op: "changeType", Table: "items", Field: "count", Type: "text"},
			{Op: "transform", Table: "items", Field: "count", Action: "suffix", Value: "!"},
		}},
	)); err != nil {
		t.Fatal(err)
	}
	rows, err = client.Select(ctx, "items", SelectRequest{})
	if err != nil || len(rows) != 1 || rows[0]["count"] != "2!" {
		t.Fatalf("pg retried migration data: %#v %v", rows, err)
	}
	if _, err := client.Update(ctx, "items", map[string]any{"name": "A"}, map[string]any{"count": "3"}); err != nil {
		t.Fatalf("pg write after migration: %v", err)
	}
}

func TestPluginStorageInstanceDeletionDropsTables(t *testing.T) {
	ctx := t.Context()
	db := openSQLiteStorage(t)
	h := newStorageHarness(t, db, "inst-del")
	client := h.addConsumer(t, "consumer-del")
	if _, err := client.Define(ctx, "items", map[string]any{"id": "unsigned", "name": "string"}, DefineOptions{Primary: "id", AutoInc: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Create(ctx, "items", map[string]any{"name": "gone"}); err != nil {
		t.Fatal(err)
	}
	if err := client.KVSet(ctx, "k", "v"); err != nil {
		t.Fatal(err)
	}
	if err := db.RequireNativeSchema(ctx, "create complete instance backup"); err != nil {
		t.Fatalf("complete backup rejected verified plugin storage data: %v", err)
	}
	if _, err := db.SQL.ExecContext(ctx, db.Bind(`INSERT INTO instances(id, name, created_at) VALUES (?, ?, ?)`), "inst-del", "delete-test", "2026-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if err := db.PrepareDeletion(ctx, "inst-del", 1); err != nil {
		t.Fatal(err)
	}
	if err := db.ConfirmDeletion(ctx, "inst-del"); err != nil {
		t.Fatal(err)
	}
	var tables, owners int
	if err := db.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM plugin_storage_tables WHERE instance_id = 'inst-del'`).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if err := db.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM plugin_storage_owners WHERE instance_id = 'inst-del'`).Scan(&owners); err != nil {
		t.Fatal(err)
	}
	if tables != 0 || owners != 0 {
		t.Fatalf("plugin storage metadata survived deletion: tables=%d owners=%d", tables, owners)
	}
	rows, err := db.SQL.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		t.Fatal(err)
	}
	var remaining int
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		if len(name) > len("plugin_storage_t_") && name[:len("plugin_storage_t_")] == "plugin_storage_t_" {
			remaining++
		}
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("plugin storage physical tables survived deletion: %d", remaining)
	}
}

func TestPluginStorageDeletionRejectsSimilarlyNamedForeignTables(t *testing.T) {
	ctx := t.Context()
	t.Run("prefix lookalike", func(t *testing.T) {
		db := openSQLiteStorage(t)
		if _, err := db.SQL.ExecContext(ctx, `CREATE TABLE plugin_storage_evil (x INTEGER)`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.SQL.ExecContext(ctx, `INSERT INTO plugin_storage_evil(x) VALUES (1)`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.SQL.ExecContext(ctx, db.Bind(`INSERT INTO instances(id, name, created_at) VALUES (?, ?, ?)`), "inst-foreign", "foreign", "2026-01-01T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
		if err := db.ConfirmDeletion(ctx, "inst-foreign"); err == nil {
			t.Fatal("deletion accepted a similarly named foreign table")
		}
		var count int
		if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM plugin_storage_evil`).Scan(&count); err != nil || count != 1 {
			t.Fatalf("foreign table was modified: %d %v", count, err)
		}
	})
	t.Run("tampered catalog physical name", func(t *testing.T) {
		db := openSQLiteStorage(t)
		h := newStorageHarness(t, db, "inst-tamper")
		client := h.addConsumer(t, "consumer-tamper")
		if _, err := client.Define(ctx, "items", map[string]any{"id": "unsigned", "name": "string"}, DefineOptions{Primary: "id", AutoInc: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := client.Create(ctx, "items", map[string]any{"name": "kept"}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.SQL.ExecContext(ctx, `CREATE TABLE plugin_storage_t_foreign_evil (x INTEGER)`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.SQL.ExecContext(ctx, `INSERT INTO plugin_storage_t_foreign_evil(x) VALUES (7)`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.SQL.ExecContext(ctx, db.Bind(`UPDATE plugin_storage_tables SET physical_name=? WHERE instance_id=? AND plugin_id=? AND logical_name=?`), "plugin_storage_t_foreign_evil", "inst-tamper", "consumer-tamper", "items"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.SQL.ExecContext(ctx, db.Bind(`INSERT INTO instances(id, name, created_at) VALUES (?, ?, ?)`), "inst-tamper", "tamper", "2026-01-01T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
		if err := db.PrepareDeletion(ctx, "inst-tamper", 1); err == nil {
			t.Fatal("deletion trusted a tampered catalog physical name")
		}
		if err := db.ConfirmDeletion(ctx, "inst-tamper"); err == nil {
			t.Fatal("confirm deletion trusted a tampered catalog physical name")
		}
		var count int
		if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM plugin_storage_t_foreign_evil`).Scan(&count); err != nil || count != 1 {
			t.Fatalf("foreign table was dropped or modified: %d %v", count, err)
		}
		var rows int
		table := quoteIdent(physicalTable(owner{instance: "inst-tamper", plugin: "consumer-tamper"}, "items"))
		if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&rows); err != nil || rows != 1 {
			t.Fatalf("owned plugin table was dropped on rejected deletion: %d %v", rows, err)
		}
	})
}

func postgresTestConfig(t *testing.T, base string) (storage.Config, func()) {
	t.Helper()
	parsed, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("fa_plugin_storage_%d", time.Now().UnixNano())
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
