package storage

import (
	"context"
	"net/url"
	"strings"
	"testing"
)

func TestV1CleanupProtectsSQLitePrefixedExtension(t *testing.T) {
	_, _, db := compatibilityDatabase(t, SQLite)
	prepareOldSchema(t, db, 21)
	compatibilityExec(t, db, `CREATE TABLE endpoint_ids(id TEXT PRIMARY KEY)`)
	compatibilityExec(t, db, `INSERT INTO endpoint_ids VALUES ('synthetic-endpoint')`)
	compatibilityExec(t, db, `CREATE TABLE sqliteExtension(endpoint_id TEXT NOT NULL REFERENCES endpoint_ids(id) ON DELETE CASCADE)`)
	compatibilityExec(t, db, `INSERT INTO sqliteExtension VALUES ('synthetic-endpoint')`)

	err := db.applyMigration(context.Background(), migrations[len(migrations)-1])
	if err == nil || !strings.Contains(err.Error(), "sqliteExtension") || !strings.Contains(err.Error(), "endpoint_ids") {
		var remaining int
		_ = db.SQL.QueryRow(`SELECT COUNT(*) FROM sqliteExtension`).Scan(&remaining)
		t.Fatalf("cleanup did not protect prefixed extension (rows = %d): %v", remaining, err)
	}
	assertCompatibilityVersions(t, db, 21, 21)
	var endpoint string
	if err := db.SQL.QueryRow(`SELECT endpoint_id FROM sqliteExtension`).Scan(&endpoint); err != nil || endpoint != "synthetic-endpoint" {
		t.Fatalf("extension data changed: %q, %v", endpoint, err)
	}
}

func TestV1CleanupAllowsSQLiteShorthandForeignKey(t *testing.T) {
	root, config, db := compatibilityDatabase(t, SQLite)
	prepareOldSchema(t, db, 21)
	compatibilityExec(t, db, `INSERT INTO instances(id,name,created_at) VALUES ('synthetic-parent','Synthetic parent','now')`)
	compatibilityExec(t, db, `CREATE TABLE future_extension(instance_id TEXT REFERENCES instances ON DELETE CASCADE)`)
	compatibilityExec(t, db, `INSERT INTO future_extension VALUES ('synthetic-parent')`)
	compatibilityClose(t, db)

	db = compatibilityReopen(t, root, config)
	assertCompatibilityVersions(t, db, 22, 22)
	var instanceID string
	if err := db.SQL.QueryRow(`SELECT instance_id FROM future_extension`).Scan(&instanceID); err != nil || instanceID != "synthetic-parent" {
		t.Fatalf("extension data changed: %q, %v", instanceID, err)
	}
}

func TestV1CleanupLeavesPostgresFallbackTablesAlone(t *testing.T) {
	root, config, db := compatibilityDatabase(t, Postgres)
	prepareOldSchema(t, db, 21)
	var active string
	if err := db.SQL.QueryRow(`SELECT current_schema()`).Scan(&active); err != nil {
		t.Fatal(err)
	}
	fallback, unrelated := compatibilityModuleSchema(t, config, active+`.fallback"Schema`)
	retiredTables := []string{"models", "model_endpoints", "model_secrets", "endpoint_ids"}
	for _, table := range retiredTables {
		for _, statement := range []string{`CREATE TABLE ` + table + ` (value text)`, `INSERT INTO ` + table + ` VALUES ('preserve me')`} {
			if _, err := unrelated.Exec(statement); err != nil {
				t.Fatal(err)
			}
		}
	}
	compatibilityClose(t, db)

	dsn, err := url.Parse(config.DSN)
	if err != nil {
		t.Fatal(err)
	}
	query := dsn.Query()
	query.Set("search_path", active+`,"`+strings.ReplaceAll(fallback, `"`, `""`)+`"`)
	dsn.RawQuery = query.Encode()
	config.DSN = dsn.String()
	db = compatibilityReopen(t, root, config)
	assertCompatibilityVersions(t, db, 22, 22)
	for _, table := range retiredTables {
		var marker string
		if err := unrelated.QueryRow(`SELECT value FROM ` + table).Scan(&marker); err != nil || marker != "preserve me" {
			t.Fatalf("fallback table %s was changed: %q, %v", table, marker, err)
		}
	}
}

func TestPostgresMigrationCompleteOperationsProtectComputerUseDependents(t *testing.T) {
	ctx := context.Background()
	_, config, db := compatibilityDatabase(t, Postgres)
	compatibilitySeedComputerUse(t, db)
	id := "synthetic-instance"
	if err := db.PrepareDeletion(ctx, id, 1); err != nil {
		t.Fatal(err)
	}
	compatibilityExec(t, db, `UPDATE schema_meta SET version=? WHERE id=1`, SchemaVersion+1)
	var active string
	if err := db.SQL.QueryRow(`SELECT current_schema()`).Scan(&active); err != nil {
		t.Fatal(err)
	}
	external, moduleDB := compatibilityModuleSchema(t, config, active+"_module")
	parent := compatibilityQualifiedTable(active, "computer_use_projects")
	child := compatibilityQualifiedTable(external, "project_details")
	compatibilityExec(t, db, `CREATE TABLE `+child+` (
		instance_id text NOT NULL, project_id text NOT NULL, payload text NOT NULL,
		FOREIGN KEY(instance_id,project_id) REFERENCES `+parent+` (instance_id,id) ON DELETE CASCADE)`)
	compatibilityExec(t, db, `INSERT INTO `+child+` VALUES (?, 'synthetic-project', 'must survive')`, id)

	for _, check := range []struct {
		operation string
		err       error
	}{
		{"backup", db.RequireNativeSchema(ctx, "export a complete instance backup")},
		{"deletion", db.ConfirmDeletion(ctx, id)},
	} {
		if check.err == nil || !strings.Contains(check.err.Error(), "project_details") || !strings.Contains(check.err.Error(), "computer_use_projects") {
			t.Errorf("%s did not reject external Computer Use dependency: %v", check.operation, check.err)
		}
	}
	var payload string
	if err := moduleDB.QueryRow(`SELECT payload FROM project_details`).Scan(&payload); err != nil || payload != "must survive" {
		t.Fatalf("external data changed: %q, %v", payload, err)
	}
}
