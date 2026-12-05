package testutil

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

// SnapshotSQLiteCrash copies a seeded SQLite database while an uncommitted
// transaction has spilled pages to disk, leaving a hot rollback journal.
func SnapshotSQLiteCrash(t *testing.T, dataDir string, uncommittedSQL string) string {
	t.Helper()
	path := filepath.Join(dataDir, "frostagent.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, stmt := range []string{
		`PRAGMA journal_mode = DELETE`,
		`PRAGMA synchronous = FULL`,
		`PRAGMA cache_size = 4`,
		`PRAGMA cache_spill = ON`,
		`CREATE TABLE journal_probe (id INTEGER PRIMARY KEY, payload BLOB)`,
		`WITH RECURSIVE seq(id) AS (SELECT 1 UNION ALL SELECT id+1 FROM seq WHERE id < 64)
		 INSERT INTO journal_probe SELECT id, zeroblob(3000) FROM seq`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	committed, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, stmt := range []string{uncommittedSQL, `UPDATE journal_probe SET payload=CAST(printf('%03000d', id) AS BLOB)`} {
		if _, err := tx.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	crashDir := t.TempDir()
	for _, source := range []string{path, path + "-journal"} {
		contents, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		if source == path && bytes.Equal(contents, committed) {
			t.Fatal("SQLite did not spill dirty pages before the crash snapshot")
		}
		if err := os.WriteFile(filepath.Join(crashDir, filepath.Base(source)), contents, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return crashDir
}
