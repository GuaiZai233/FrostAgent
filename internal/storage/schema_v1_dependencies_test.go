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
	compatibilityExec(t, db, `INSERT INTO instances(id,name,created_at) VALUES ('synthetic-parent','Synthetic parent','now')`)
	compatibilityExec(t, db, `CREATE TABLE endpoint_ids(id TEXT PRIMARY KEY,instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE)`)
	compatibilityExec(t, db, `INSERT INTO endpoint_ids VALUES ('synthetic-endpoint','synthetic-parent')`)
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
	assertCompatibilityVersions(t, db, SchemaVersion, currentSchemaCompatibilityFloor)
	var instanceID string
	if err := db.SQL.QueryRow(`SELECT instance_id FROM future_extension`).Scan(&instanceID); err != nil || instanceID != "synthetic-parent" {
		t.Fatalf("extension data changed: %q, %v", instanceID, err)
	}
}

func TestV1CleanupProtectsUnrecognizedRetiredTable(t *testing.T) {
	for _, backend := range []Backend{SQLite, Postgres} {
		t.Run(string(backend), func(t *testing.T) {
			_, _, db := compatibilityDatabase(t, backend)
			prepareOldSchema(t, db, 21)
			compatibilityExec(t, db, `CREATE TABLE models(module_state TEXT NOT NULL)`)
			compatibilityExec(t, db, `INSERT INTO models VALUES ('preserve me')`)

			err := db.applyMigration(context.Background(), migrations[len(migrations)-1])
			if err == nil || !strings.Contains(err.Error(), "models") || !strings.Contains(err.Error(), "columns") {
				t.Errorf("cleanup did not identify the unrecognized models table: %v", err)
			}
			var state string
			if err := db.SQL.QueryRow(`SELECT module_state FROM models`).Scan(&state); err != nil || state != "preserve me" {
				t.Errorf("unrecognized table data changed: %q, %v", state, err)
			}
			assertCompatibilityVersions(t, db, 21, 21)
		})
	}
}

func TestV1CleanupProtectsPostgresPartitionedRetiredName(t *testing.T) {
	_, _, db := compatibilityDatabase(t, Postgres)
	prepareOldSchema(t, db, 21)
	compatibilityExec(t, db, `CREATE TABLE endpoint_ids(id TEXT PRIMARY KEY,instance_id TEXT NOT NULL) PARTITION BY LIST(id)`)
	compatibilityExec(t, db, `CREATE TABLE endpoint_partition PARTITION OF endpoint_ids FOR VALUES IN ('synthetic-endpoint')`)
	compatibilityExec(t, db, `INSERT INTO endpoint_ids VALUES ('synthetic-endpoint','preserve me')`)

	err := db.applyMigration(context.Background(), migrations[len(migrations)-1])
	if err == nil || !strings.Contains(err.Error(), "endpoint_ids") || !strings.Contains(err.Error(), "ordinary retired table") {
		t.Errorf("cleanup did not identify the partitioned endpoint_ids table: %v", err)
	}
	var state string
	if err := db.SQL.QueryRow(`SELECT instance_id FROM endpoint_partition`).Scan(&state); err != nil || state != "preserve me" {
		t.Errorf("partition data changed: %q, %v", state, err)
	}
	assertCompatibilityVersions(t, db, 21, 21)
}

func TestV1CleanupProtectsSQLiteGeneratedColumns(t *testing.T) {
	_, _, db := compatibilityDatabase(t, SQLite)
	prepareOldSchema(t, db, 21)
	compatibilityExec(t, db, `CREATE TABLE endpoint_ids(id TEXT PRIMARY KEY,instance_id TEXT NOT NULL, module_state TEXT AS (id || instance_id))`)
	compatibilityExec(t, db, `INSERT INTO endpoint_ids(id,instance_id) VALUES ('preserve',' me')`)

	err := db.applyMigration(context.Background(), migrations[len(migrations)-1])
	if err == nil || !strings.Contains(err.Error(), "endpoint_ids") || !strings.Contains(err.Error(), "columns") {
		t.Errorf("cleanup did not identify the unknown generated column: %v", err)
	}
	var state string
	if err := db.SQL.QueryRow(`SELECT module_state FROM endpoint_ids`).Scan(&state); err != nil || state != "preserve me" {
		t.Errorf("generated column data changed: %q, %v", state, err)
	}
	assertCompatibilityVersions(t, db, 21, 21)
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
	assertCompatibilityVersions(t, db, SchemaVersion, currentSchemaCompatibilityFloor)
	for _, table := range retiredTables {
		var marker string
		if err := unrelated.QueryRow(`SELECT value FROM ` + table).Scan(&marker); err != nil || marker != "preserve me" {
			t.Fatalf("fallback table %s was changed: %q, %v", table, marker, err)
		}
	}
}

func TestV1CleanupUsesPostgresMetadataSchema(t *testing.T) {
	root, config, db := compatibilityDatabase(t, Postgres)
	prepareOldSchema(t, db, 21)
	var active string
	if err := db.SQL.QueryRow(`SELECT current_schema()`).Scan(&active); err != nil {
		t.Fatal(err)
	}
	first, empty := compatibilityModuleSchema(t, config, active+`.empty"Schema`)
	compatibilityExec(t, db, `CREATE TABLE endpoint_ids(id TEXT PRIMARY KEY,instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE)`)
	// The v22 migration must also create the new module table in the metadata schema.
	compatibilityClose(t, db)
	dsn, err := url.Parse(config.DSN)
	if err != nil {
		t.Fatal(err)
	}
	searchPath := quoteSchemaIdentifier(first) + "," + quoteSchemaIdentifier(active)
	query := dsn.Query()
	query.Set("search_path", searchPath)
	dsn.RawQuery = query.Encode()
	config.DSN = dsn.String()
	db = compatibilityReopen(t, root, config)
	assertCompatibilityVersions(t, db, SchemaVersion, currentSchemaCompatibilityFloor)

	var current, moduleSchema string
	var retiredExists bool
	if err := db.SQL.QueryRow(`SELECT current_schema(), n.nspname, pg_catalog.to_regclass('endpoint_ids') IS NOT NULL
		FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
		WHERE c.oid=pg_catalog.to_regclass('module_payloads')`).Scan(&current, &moduleSchema, &retiredExists); err != nil {
		t.Fatal(err)
	}
	if current != active || moduleSchema != active || retiredExists {
		t.Fatalf("current schema = %q, module schema = %q, retired table exists = %v", current, moduleSchema, retiredExists)
	}
	var tables int
	if err := empty.QueryRow(`SELECT COUNT(*) FROM pg_catalog.pg_tables WHERE schemaname=current_schema()`).Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("first search path schema changed: tables=%d, error=%v", tables, err)
	}
	ctx := context.Background()
	const operation = "export a complete instance backup"
	if err := db.RequireNativeSchema(ctx, operation); err != nil {
		t.Errorf("gate rejected the migrated application schema: %v", err)
	}
	// Exercise the layout gate with unqualified names resolving to the first
	// schema, independently of the connection's pinned startup path.
	requireNativeWithOriginalPath := func() error {
		t.Helper()
		tx, err := db.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `SELECT pg_catalog.set_config('search_path', $1, true)`, searchPath); err != nil {
			t.Fatal(err)
		}
		return db.requireNativeSchema(ctx, tx, operation)
	}
	// The populated table in the application schema must be inspected even
	// when its unqualified name resolves to an empty table in the first schema.
	appExtension := compatibilityQualifiedTable(active, "future_extension")
	shadow := compatibilityQualifiedTable(first, "future_extension")
	compatibilityExec(t, db, `CREATE TABLE `+appExtension+` (value TEXT NOT NULL)`)
	compatibilityExec(t, db, `CREATE TABLE `+shadow+` (value TEXT NOT NULL)`)
	compatibilityExec(t, db, `INSERT INTO `+appExtension+` VALUES ('must survive')`)
	if err := requireNativeWithOriginalPath(); err == nil || !strings.Contains(err.Error(), "future_extension") {
		t.Errorf("gate did not identify the populated application table: %v", err)
	}
	compatibilityExec(t, db, `DROP TABLE `+appExtension)
	compatibilityExec(t, db, `CREATE TABLE `+compatibilityQualifiedTable(first, "external_instance_data")+
		` (instance_id TEXT REFERENCES `+compatibilityQualifiedTable(active, "instances")+` (id) ON DELETE CASCADE)`)
	if err := db.RequireNativeSchema(ctx, operation); err == nil || !strings.Contains(err.Error(), "external_instance_data") {
		t.Errorf("gate did not identify the external instance FK: %v", err)
	}
	compatibilityExec(t, db, `DROP TABLE `+compatibilityQualifiedTable(first, "external_instance_data"))
	compatibilityExec(t, db, `CREATE TABLE `+compatibilityQualifiedTable(first, "counters")+
		` (LIKE `+compatibilityQualifiedTable(active, "counters")+` INCLUDING ALL)`)
	if err := requireNativeWithOriginalPath(); err == nil || !strings.Contains(err.Error(), "counters shadowed") {
		t.Errorf("gate did not identify the shadowed writer relation: %v", err)
	}
	if err := db.RequireNativeSchema(ctx, operation); err != nil {
		t.Errorf("gate rejected the pinned application schema: %v", err)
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
