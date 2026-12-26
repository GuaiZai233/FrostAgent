package pluginstorage

import (
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func TestKVOnlyBackupAndSchemaMismatch(t *testing.T) {
	run := func(t *testing.T, db *storage.DB, instance string) {
		ctx := t.Context()
		h := newStorageHarness(t, db, instance)
		a := h.addConsumer(t, "kv-owner-a")
		b := h.addConsumer(t, "kv-owner-b")

		nested := map[string]any{
			"outer": map[string]any{
				"inner": []any{float64(1), "two", map[string]any{"enabled": true}},
			},
		}
		if err := a.KVSet(ctx, "nested", nested); err != nil {
			t.Fatal(err)
		}
		if got := ownerVersion(t, db, instance, "kv-owner-a"); got != 0 {
			t.Fatalf("KV-only owner version = %d, want 0", got)
		}
		expected, err := json.Marshal(nested)
		if err != nil {
			t.Fatal(err)
		}
		snapshot, err := ExportOwner(ctx, db, instance, "kv-owner-a")
		if err != nil {
			t.Fatalf("export KV-only owner: %v", err)
		}
		if snapshot.Version != 0 || len(snapshot.Tables) != 0 || len(snapshot.KV) != 1 ||
			snapshot.KV[0].Key != "nested" || string(snapshot.KV[0].Value) != string(expected) {
			t.Fatalf("KV-only snapshot = %+v", snapshot)
		}
		if err := b.KVSet(ctx, "other", map[string]any{"owner": "b"}); err != nil {
			t.Fatal(err)
		}

		tx, err := db.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := RestoreOwnerTx(ctx, db, tx, instance, "kv-restored", snapshot); err != nil {
			tx.Rollback()
			t.Fatalf("restore KV-only snapshot: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		restored := h.addConsumer(t, "kv-restored")
		value, err := restored.KVGet(ctx, "nested")
		if err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(value)
		if err != nil || string(got) != string(expected) {
			t.Fatalf("restored KV = %s (%v), want %s", got, err, expected)
		}
		if value, err := b.KVGet(ctx, "other"); err != nil || value == nil {
			t.Fatalf("owner-b KV isolated? %v %v", value, err)
		}
		if value, err := b.KVGet(ctx, "nested"); err != nil || value != nil {
			t.Fatalf("owner-b saw owner-a KV: %v %v", value, err)
		}

		// A KV-only owner can declare storage later without migrating or losing KV.
		_, err = a.Declare(ctx, DeclareRequest{
			StorageVersion: 1,
			Tables: []TableDeclaration{{
				Table:   "items",
				Fields:  map[string]any{"id": "unsigned", "name": "string"},
				Options: DefineOptions{Primary: "id", AutoInc: true},
			}},
		})
		if err != nil {
			t.Fatalf("declare after KV-only: %v", err)
		}
		if got := ownerVersion(t, db, instance, "kv-owner-a"); got != 1 {
			t.Fatalf("declared owner version = %d, want 1", got)
		}
		if _, err := a.Create(ctx, "items", map[string]any{"name": "kept"}); err != nil {
			t.Fatal(err)
		}
		if value, err := a.KVGet(ctx, "nested"); err != nil || value == nil {
			t.Fatalf("declare lost KV: %v %v", value, err)
		}
		declared, err := ExportOwner(ctx, db, instance, "kv-owner-a")
		if err != nil || declared.Version != 1 || len(declared.Tables) != 1 || len(declared.KV) != 1 {
			t.Fatalf("declared snapshot = %+v, %v", declared, err)
		}

		// Catalog tables without owner metadata must still fail closed.
		orphan := h.addConsumer(t, "orphan-tables")
		if _, err := orphan.Define(ctx, "items", map[string]any{"id": "unsigned", "name": "string"}, DefineOptions{Primary: "id", AutoInc: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.SQL.Exec(db.Bind(`DELETE FROM plugin_storage_owners WHERE instance_id=? AND plugin_id=?`), instance, "orphan-tables"); err != nil {
			t.Fatal(err)
		}
		if _, err := ExportOwner(ctx, db, instance, "orphan-tables"); !errors.Is(err, ErrMigration) {
			t.Fatalf("tables without owner metadata = %v", err)
		}

		// Unknown physical columns absent from the stored catalog must not be
		// silently omitted from exported rows.
		mismatch := h.addConsumer(t, "schema-mismatch")
		if _, err := mismatch.Define(ctx, "items", map[string]any{"id": "unsigned", "name": "string"}, DefineOptions{Primary: "id", AutoInc: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := mismatch.Create(ctx, "items", map[string]any{"name": "row"}); err != nil {
			t.Fatal(err)
		}
		if _, err := ExportOwner(ctx, db, instance, "schema-mismatch"); err != nil {
			t.Fatal(err)
		}
		physical := storage.PluginStoragePhysicalTable(instance, "schema-mismatch", "items")
		if _, err := db.SQL.Exec(`ALTER TABLE "` + physical + `" ADD COLUMN rogue TEXT`); err != nil {
			t.Fatal(err)
		}
		if _, err := ExportOwner(ctx, db, instance, "schema-mismatch"); !errors.Is(err, ErrMigration) {
			t.Fatalf("unrecognized physical column = %v", err)
		}

		// A legitimate additive migration must be visible to a dynamic SELECT *
		// using the existing PostgreSQL describe-exec mode.
		additive := h.addConsumer(t, "additive")
		if _, err := additive.Define(ctx, "items", map[string]any{"id": "unsigned", "name": "string"}, DefineOptions{Primary: "id", AutoInc: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := additive.Create(ctx, "items", map[string]any{"name": "before"}); err != nil {
			t.Fatal(err)
		}
		if first, err := ExportOwner(ctx, db, instance, "additive"); err != nil || len(first.Tables) != 1 || len(first.Tables[0].Rows) != 1 {
			t.Fatalf("pre-migration export = %+v, %v", first, err)
		}
		_, err = additive.Declare(ctx, DeclareRequest{
			StorageVersion: 2,
			Tables: []TableDeclaration{{
				Table:   "items",
				Fields:  map[string]any{"id": "unsigned", "name": "string", "note": map[string]any{"type": "string", "default": "n"}},
				Options: DefineOptions{Primary: "id", AutoInc: true},
			}},
			Migrations: []Migration{{
				Version: 2,
				Steps: []MigrationStep{{
					Op: "addField", Table: "items",
					Fields: map[string]any{"note": map[string]any{"type": "string", "default": "n"}},
				}},
			}},
		})
		if err != nil {
			t.Fatalf("additive migration: %v", err)
		}
		after, err := ExportOwner(ctx, db, instance, "additive")
		if err != nil || len(after.Tables) != 1 || len(after.Tables[0].Rows) != 1 {
			t.Fatalf("post-migration export = %+v, %v", after, err)
		}
		var note string
		if err := json.Unmarshal(after.Tables[0].Rows[0]["note"], &note); err != nil || note != "n" {
			t.Fatalf("post-migration row note = %q, %v (row=%s)", note, err, after.Tables[0].Rows[0]["note"])
		}
	}

	t.Run("sqlite", func(t *testing.T) {
		run(t, openSQLiteStorage(t), "inst-kv-sqlite")
	})
	t.Run("postgres", func(t *testing.T) {
		base := os.Getenv("FROSTAGENT_TEST_POSTGRES_DSN")
		if base == "" {
			t.Skip("FROSTAGENT_TEST_POSTGRES_DSN is unset")
		}
		config, cleanup := postgresTestConfig(t, base)
		defer cleanup()
		db, err := storage.OpenWithConfig(t.Context(), t.TempDir(), config)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		run(t, db, "inst-kv-pg")
	})
}
