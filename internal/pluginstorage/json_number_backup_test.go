package pluginstorage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func TestBackupJSONPreservesLargeNumbers(t *testing.T) {
	run := func(t *testing.T, db *storage.DB, instance string) {
		ctx := t.Context()
		h := newStorageHarness(t, db, instance)
		writer := h.addConsumer(t, "json-numbers")
		if _, err := writer.Define(ctx, "numbers", map[string]any{
			"id":      "unsigned",
			"payload": "json",
		}, DefineOptions{Primary: "id", AutoInc: true}); err != nil {
			t.Fatal(err)
		}
		original := map[string]any{
			"timestampNs": int64(1760000000000000001),
			"nested": map[string]any{
				"epochNs": int64(1760000000000000001),
				"safe":    int64(9007199254740993),
			},
			"list": []any{
				int64(1760000000000000001),
				map[string]any{"v": int64(9007199254740993)},
			},
		}
		if _, err := writer.Create(ctx, "numbers", map[string]any{"payload": original}); err != nil {
			t.Fatal(err)
		}
		expected, err := json.Marshal(original)
		if err != nil {
			t.Fatal(err)
		}
		readStored := func(pluginID string) string {
			t.Helper()
			physical := storage.PluginStoragePhysicalTable(instance, pluginID, "numbers")
			var stored string
			if err := db.SQL.QueryRow(`SELECT "payload" FROM ` + quoteIdent(physical)).Scan(&stored); err != nil {
				t.Fatalf("read stored JSON for %s: %v", pluginID, err)
			}
			return stored
		}
		assertExact := func(label, pluginID string, client Client) {
			t.Helper()
			rows, err := client.Select(ctx, "numbers", SelectRequest{
				Where: map[string]any{"payload": original},
			})
			if err != nil {
				t.Fatalf("%s equality filter: %v", label, err)
			}
			if len(rows) != 1 {
				t.Fatalf("%s equality filter rows = %d, want 1", label, len(rows))
			}
			if stored := readStored(pluginID); stored != string(expected) {
				t.Fatalf("%s stored JSON = %q, want %q", label, stored, expected)
			}
		}
		assertExact("before", "json-numbers", writer)
		snapshot, err := ExportOwner(ctx, db, instance, "json-numbers")
		if err != nil {
			t.Fatal(err)
		}
		if len(snapshot.Tables) != 1 || len(snapshot.Tables[0].Rows) != 1 {
			t.Fatalf("snapshot = %+v", snapshot)
		}
		if got := string(snapshot.Tables[0].Rows[0]["payload"]); got != string(expected) {
			t.Fatalf("exported JSON = %q, want %q", got, expected)
		}

		archive, err := json.MarshalIndent(snapshot, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		var decoded OwnerSnapshot
		if err := json.Unmarshal(archive, &decoded); err != nil {
			t.Fatal(err)
		}
		tx, err := db.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := RestoreOwnerTx(ctx, db, tx, instance, "json-numbers-restored", decoded); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		restored := h.addConsumer(t, "json-numbers-restored")
		assertExact("after", "json-numbers-restored", restored)
		restoredSnapshot, err := ExportOwner(ctx, db, instance, "json-numbers-restored")
		if err != nil {
			t.Fatal(err)
		}
		if len(restoredSnapshot.Tables) != 1 || len(restoredSnapshot.Tables[0].Rows) != 1 {
			t.Fatalf("restored snapshot = %+v", restoredSnapshot)
		}
		if got := string(restoredSnapshot.Tables[0].Rows[0]["payload"]); got != string(expected) {
			t.Fatalf("re-exported JSON = %q, want %q", got, expected)
		}
	}

	t.Run("sqlite", func(t *testing.T) {
		run(t, openSQLiteStorage(t), "inst-json-sqlite")
	})
	t.Run("postgres", func(t *testing.T) {
		base := os.Getenv("FROSTAGENT_TEST_POSTGRES_DSN")
		if base == "" {
			t.Skip("FROSTAGENT_TEST_POSTGRES_DSN is unset")
		}
		config, cleanup := postgresTestConfig(t, base)
		defer cleanup()
		db, err := storage.OpenWithConfig(t.Context(), filepath.Join(t.TempDir(), "pg"), config)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		run(t, db, "inst-json-pg")
	})
}
