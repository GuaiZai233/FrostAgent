package storage

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/logs"
	"github.com/GuaiZai233/FrostAgent/internal/testutil"
	migrationguide "github.com/GuaiZai233/FrostAgent/migrations"
	"github.com/jackc/pgx/v5/pgconn"
)

const legacyControlKey = "MCP_CONTROL_TOKEN"
const legacyAdminKey = "ADMIN_TOKEN"
const currentControlKey = "CONTROL_TOKEN"

func TestYAMLControlTokenMigration(t *testing.T) {
	testYAMLControlTokenMigration(t, SQLite)
}

func TestPostgresMigrationYAMLControlToken(t *testing.T) {
	testYAMLControlTokenMigration(t, Postgres)
}

func testYAMLControlTokenMigration(t *testing.T, backend Backend) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	root, config, db := compatibilityDatabase(t, backend)
	guides, err := migrationSequence()
	if err != nil {
		t.Fatal(err)
	}
	manifest := guides[0]
	assertCompatibilityVersions(t, db, SchemaVersion, currentSchemaCompatibilityFloor)
	assertMigrationHistory(t, db, manifest)
	prepareOldSchema(t, db, v1BaselineVersion)
	compatibilityExec(t, db, `INSERT INTO settings (scope, instance_id, key, value) VALUES ('global', '', ?, 'synthetic-legacy-token'), ('global', '', ?, 'synthetic-legacy-token'), ('instance', 'synthetic-one', ?, 'unrelated-scope'), ('global', 'synthetic-malformed', ?, 'unrelated-id')`,
		legacyControlKey, legacyAdminKey, legacyControlKey, legacyControlKey)
	compatibilityClose(t, db)
	var beforeLogID uint64
	for _, entry := range logs.General.Snapshot() {
		beforeLogID = max(beforeLogID, entry.ID)
	}

	state, err := MigrationStatus(ctx, root, config)
	if err != nil || state.Version != v1BaselineVersion || state.MinCompatibleVersion != v1BaselineVersion || !reflect.DeepEqual(state.Pending, []migrationguide.Manifest(guides)) {
		t.Fatalf("before migration: state=%+v, error=%v", state, err)
	}
	console := captureMigrationConsole(t, func() {
		db, err = OpenWithConfig(ctx, root, config)
	})
	if err != nil {
		t.Fatalf("normal startup did not apply pending migration: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	assertMigrationSetting(t, db, "global", "", currentControlKey, "synthetic-legacy-token")
	assertMissingMigrationSetting(t, db, "global", "", legacyControlKey)
	assertMissingMigrationSetting(t, db, "global", "", legacyAdminKey)
	assertMigrationSetting(t, db, "instance", "synthetic-one", legacyControlKey, "unrelated-scope")
	assertMigrationSetting(t, db, "global", "synthetic-malformed", legacyControlKey, "unrelated-id")
	assertMigrationHistory(t, db, manifest)
	assertCompatibilityVersions(t, db, SchemaVersion, currentSchemaCompatibilityFloor)
	version, floor, err := readMigrationVersions(ctx, db.SQL)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateSupportedCompatibility(version, floor, v1BaselineVersion); err == nil || !strings.Contains(err.Error(), "supports 22") {
		t.Fatalf("v22 compatibility check accepted migrated database: %v", err)
	}
	if err := db.RequireNativeSchema(ctx, "export instance with migration history"); err != nil {
		t.Fatal(err)
	}
	startupLogs := make(map[string]bool)
	for _, entry := range logs.General.Snapshot() {
		if entry.ID > beforeLogID {
			startupLogs[entry.Content] = true
		}
	}
	for _, want := range []string{
		fmt.Sprintf("Applying schema migration v%d (%s): %s", manifest.Version, manifest.ID, manifest.Summary),
		fmt.Sprintf("Applied schema migration v%d (%s)", manifest.Version, manifest.ID),
	} {
		if !startupLogs[want] || !strings.Contains(console, want) {
			t.Errorf("startup migration log missing %q in stored logs or stdout (stdout: %q)", want, console)
		}
	}
	if strings.Contains(console, "synthetic-legacy-token") {
		t.Error("startup disclosed the migrated value on stdout")
	}
	compatibilityExec(t, db, `UPDATE settings SET value='synthetic-rotated-token' WHERE scope='global' AND instance_id='' AND key=?`, currentControlKey)
	compatibilityClose(t, db)
	if err := RollbackMigrations(ctx, root, config, v1BaselineVersion-1); err == nil {
		t.Fatal("accepted rollback before v22")
	}
	if err := RollbackMigrations(ctx, root, config, SchemaVersion); err == nil {
		t.Fatal("accepted rollback to current version")
	}
	if err := RollbackMigrations(ctx, root, config, v1BaselineVersion); err != nil {
		t.Fatal(err)
	}
	db, err = openDatabase(ctx, root, config, true)
	if err != nil {
		t.Fatal(err)
	}
	assertCompatibilityVersions(t, db, v1BaselineVersion, v1BaselineVersion)
	assertMigrationSetting(t, db, "global", "", legacyControlKey, "synthetic-rotated-token")
	assertMigrationSetting(t, db, "global", "", legacyAdminKey, "synthetic-rotated-token")
	assertMissingMigrationSetting(t, db, "global", "", currentControlKey)
	var records int
	if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&records); err != nil || records != 0 {
		t.Fatalf("rollback history rows = %d, error = %v", records, err)
	}
	compatibilityClose(t, db)
	if err := ApplyPendingMigrations(ctx, root, config, MigrationOptions{}); err != nil {
		t.Fatalf("apply after rollback: %v", err)
	}
}

func TestYAMLControlTokenMigrationFromAdminOnly(t *testing.T) {
	testYAMLControlTokenMigrationFromAdminOnly(t, SQLite)
}

func TestPostgresMigrationYAMLControlTokenFromAdminOnly(t *testing.T) {
	testYAMLControlTokenMigrationFromAdminOnly(t, Postgres)
}

func testYAMLControlTokenMigrationFromAdminOnly(t *testing.T, backend Backend) {
	t.Helper()
	ctx := context.Background()
	root, config, db := compatibilityDatabase(t, backend)
	prepareOldSchema(t, db, v1BaselineVersion)
	compatibilityExec(t, db, `INSERT INTO settings VALUES ('global', '', ?, 'synthetic-admin-token')`, legacyAdminKey)
	compatibilityClose(t, db)

	db, err := OpenWithConfig(ctx, root, config)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	assertCompatibilityVersions(t, db, SchemaVersion, currentSchemaCompatibilityFloor)
	assertMigrationSetting(t, db, "global", "", currentControlKey, "synthetic-admin-token")
	assertMissingMigrationSetting(t, db, "global", "", legacyAdminKey)
	assertMissingMigrationSetting(t, db, "global", "", legacyControlKey)
}

func captureMigrationConsole(t *testing.T, run func()) string {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "stdout-*")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	func() {
		original := os.Stdout
		os.Stdout = file
		defer func() { os.Stdout = original }()
		run()
	}()
	output, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(output)
}

func assertMigrationHistory(t *testing.T, db *DB, manifest migrationguide.Manifest) {
	t.Helper()
	var id, checksum, appliedAt string
	var previous int
	err := db.SQL.QueryRow(db.Bind(`SELECT id, checksum, prev_min_compatible_version, applied_at FROM schema_migrations WHERE version=?`), manifest.Version).Scan(&id, &checksum, &previous, &appliedAt)
	if err != nil || id != manifest.ID || checksum != manifest.Checksum || previous != v1BaselineVersion {
		t.Fatalf("migration history = (%q, %q, %d), error = %v", id, checksum, previous, err)
	}
	if _, err := time.Parse(time.RFC3339Nano, appliedAt); err != nil {
		t.Fatalf("invalid applied_at: %v", err)
	}
}

func assertMigrationSetting(t *testing.T, db *DB, scope, instance, key, want string) {
	t.Helper()
	var value string
	err := db.SQL.QueryRow(db.Bind(`SELECT value FROM settings WHERE scope=? AND instance_id=? AND key=?`), scope, instance, key).Scan(&value)
	if err != nil || value != want {
		t.Fatalf("setting %s/%s/%s = %q, error = %v", scope, instance, key, value, err)
	}
}

func assertMissingMigrationSetting(t *testing.T, db *DB, scope, instance, key string) {
	t.Helper()
	var value string
	err := db.SQL.QueryRow(db.Bind(`SELECT value FROM settings WHERE scope=? AND instance_id=? AND key=?`), scope, instance, key).Scan(&value)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("setting %s/%s/%s still present, error = %v", scope, instance, key, err)
	}
}

func TestYAMLControlTokenRenameRejectsSuppressedUpdate(t *testing.T) {
	ctx := context.Background()
	root, config, db := compatibilityDatabase(t, SQLite)
	prepareOldSchema(t, db, v1BaselineVersion)
	compatibilityExec(t, db, `INSERT INTO settings VALUES ('global', '', ?, 'synthetic-legacy-token')`, legacyControlKey)
	compatibilityExec(t, db, `CREATE TRIGGER synthetic_ignore_token_rename BEFORE UPDATE OF key ON settings
		WHEN OLD.scope='global' AND OLD.instance_id='' AND OLD.key='MCP_CONTROL_TOKEN'
		BEGIN SELECT RAISE(IGNORE); END`)
	compatibilityClose(t, db)

	if err := ApplyPendingMigrations(ctx, root, config, MigrationOptions{}); err == nil || !strings.Contains(err.Error(), "step 2 (rename_setting)") {
		t.Errorf("migration with suppressed rename: %v", err)
	}
	probe, err := openDatabase(ctx, root, config, true)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	assertCompatibilityVersions(t, probe, v1BaselineVersion, v1BaselineVersion)
	assertMigrationSetting(t, probe, "global", "", legacyControlKey, "synthetic-legacy-token")
	assertMissingMigrationSetting(t, probe, "global", "", currentControlKey)
	var historyTables int
	if err := probe.SQL.QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE name='schema_migrations'`).Scan(&historyTables); err != nil || historyTables != 0 {
		t.Fatalf("failed migration left a history table: count=%d, error=%v", historyTables, err)
	}
}

func TestYAMLControlTokenConflictPreservesBothRows(t *testing.T) {
	testYAMLControlTokenConflict(t, SQLite)
}

func TestPostgresMigrationYAMLControlTokenConflictPreservesBothRows(t *testing.T) {
	testYAMLControlTokenConflict(t, Postgres)
}

func testYAMLControlTokenConflict(t *testing.T, backend Backend) {
	t.Helper()
	for _, tc := range []struct{ name, key, value, want string }{
		{"empty current key", currentControlKey, "", "already exists"},
		{"equal current key", currentControlKey, "synthetic-legacy-token", "already exists"},
		{"different current key", currentControlKey, "synthetic-existing-token", "already exists"},
		{"different legacy keys", legacyAdminKey, "synthetic-admin-token", "have different values"},
		{"empty legacy value", legacyAdminKey, "", "have different values"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			root, config, db := compatibilityDatabase(t, backend)
			prepareOldSchema(t, db, v1BaselineVersion)
			compatibilityExec(t, db, `CREATE TABLE schema_migrations`+migrationHistoryTable)
			compatibilityExec(t, db, `INSERT INTO settings VALUES ('global', '', ?, 'synthetic-legacy-token'), ('global', '', ?, ?)`, legacyControlKey, tc.key, tc.value)
			before := compatibilitySnapshot(t, db.SQL, backend)
			compatibilityClose(t, db)

			// Run twice to also verify that a failed startup releases its lease.
			for range 2 {
				opened, err := OpenWithConfig(ctx, root, config)
				if opened != nil {
					opened.Close()
				}
				if err == nil || !strings.Contains(err.Error(), "step 2 (rename_setting)") ||
					!strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "synthetic-") {
					t.Fatalf("startup with conflicting token rows: %v", err)
				}
			}
			probe, err := openDatabase(ctx, root, config, true)
			if err != nil {
				t.Fatal(err)
			}
			defer probe.Close()
			assertCompatibilityVersions(t, probe, v1BaselineVersion, v1BaselineVersion)
			var historyRows int
			if err := probe.SQL.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&historyRows); err != nil || historyRows != 0 {
				t.Fatalf("failed migration history rows = %d, error = %v", historyRows, err)
			}
			if after := compatibilitySnapshot(t, probe.SQL, backend); !reflect.DeepEqual(before, after) {
				t.Fatal("conflicting migration changed settings, history, or schema metadata")
			}
		})
	}
}

func TestYAMLControlTokenExtraEnvConflict(t *testing.T) {
	testYAMLControlTokenExtraEnvConflict(t, SQLite)
}

func TestPostgresMigrationYAMLControlTokenExtraEnvConflict(t *testing.T) {
	testYAMLControlTokenExtraEnvConflict(t, Postgres)
}

func testYAMLControlTokenExtraEnvConflict(t *testing.T, backend Backend) {
	t.Helper()
	for _, tc := range []struct {
		name       string
		key        string
		withGlobal bool
	}{
		{name: "extra env only", key: currentControlKey},
		{name: "both rows", key: currentControlKey, withGlobal: true},
		{name: "lowercase extra env key", key: "control_token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			root, config, db := compatibilityDatabase(t, backend)
			prepareOldSchema(t, db, v1BaselineVersion)
			compatibilityExec(t, db, `INSERT INTO settings VALUES ('extra_env', '', ?, 'synthetic-extra-value')`, tc.key)
			if tc.withGlobal {
				compatibilityExec(t, db, `INSERT INTO settings VALUES ('global', '', ?, 'synthetic-legacy-token')`, legacyControlKey)
			}
			before := compatibilitySnapshot(t, db.SQL, backend)
			compatibilityClose(t, db)

			want := fmt.Sprintf("extra_env entry %s collides with the reserved management token setting; rename it in schema v22 before upgrading to v23", tc.key)
			if err := ApplyPendingMigrations(ctx, root, config, MigrationOptions{}); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("apply with conflicting extra_env entry: %v, want %q", err, want)
			}
			probe, err := openDatabase(ctx, root, config, true)
			if err != nil {
				t.Fatal(err)
			}
			defer probe.Close()
			assertCompatibilityVersions(t, probe, v1BaselineVersion, v1BaselineVersion)
			if after := compatibilitySnapshot(t, probe.SQL, backend); !reflect.DeepEqual(before, after) {
				t.Fatal("conflicting migration changed settings, migration history, or schema metadata")
			}
		})
	}
}

func TestPostgresMigrationYAMLUsesApplicationSchema(t *testing.T) {
	ctx := context.Background()
	root, config, db := compatibilityDatabase(t, Postgres)
	prepareOldSchema(t, db, v1BaselineVersion)
	var app string
	if err := db.SQL.QueryRow(`SELECT current_schema()`).Scan(&app); err != nil {
		t.Fatal(err)
	}
	first, _ := compatibilityModuleSchema(t, config, app+`.shadow"Schema`)
	appSettings := compatibilityQualifiedTable(app, "settings")
	shadowSettings := compatibilityQualifiedTable(first, "settings")
	compatibilityExec(t, db, `CREATE TABLE `+shadowSettings+` (LIKE `+appSettings+` INCLUDING ALL)`)
	compatibilityExec(t, db, `CREATE TABLE `+compatibilityQualifiedTable(first, "schema_migrations")+` (unrelated TEXT)`)
	compatibilityExec(t, db, `INSERT INTO `+appSettings+` VALUES ('global', '', ?, 'synthetic-app-token')`, legacyControlKey)
	compatibilityExec(t, db, `INSERT INTO `+shadowSettings+` VALUES ('global', '', ?, 'synthetic-shadow-token')`, legacyControlKey)
	compatibilityClose(t, db)

	dsn, err := url.Parse(config.DSN)
	if err != nil {
		t.Fatal(err)
	}
	query := dsn.Query()
	query.Set("search_path", quoteSchemaIdentifier(first)+","+quoteSchemaIdentifier(app))
	dsn.RawQuery = query.Encode()
	config.DSN = dsn.String()

	if err := ApplyPendingMigrations(ctx, root, config, MigrationOptions{}); err != nil {
		t.Fatal(err)
	}
	state, err := MigrationStatus(ctx, root, config)
	if err != nil || state.Version != SchemaVersion || len(state.Applied) != SchemaVersion-v1BaselineVersion {
		t.Fatalf("status with shadowed history: %+v, %v", state, err)
	}
	checkSettings := func(appKey string) {
		t.Helper()
		probe, err := openDatabase(ctx, root, config, true)
		if err != nil {
			t.Fatal(err)
		}
		defer probe.Close()
		for _, tc := range []struct{ table, key, value string }{
			{appSettings, appKey, "synthetic-app-token"},
			{shadowSettings, legacyControlKey, "synthetic-shadow-token"},
		} {
			var key, value string
			if err := probe.SQL.QueryRow(`SELECT key, value FROM `+tc.table).Scan(&key, &value); err != nil || key != tc.key || value != tc.value {
				t.Fatalf("settings in %s = (%q, %q), error = %v", tc.table, key, value, err)
			}
		}
	}
	checkSettings(currentControlKey)
	if err := RollbackMigrations(ctx, root, config, v1BaselineVersion); err != nil {
		t.Fatal(err)
	}
	checkSettings(legacyControlKey)
}

func TestPostgresStartupPreservesLaterComputerUseTables(t *testing.T) {
	root, config, db := compatibilityDatabase(t, Postgres)
	compatibilitySeedComputerUse(t, db)
	var app string
	if err := db.SQL.QueryRow(`SELECT current_schema()`).Scan(&app); err != nil {
		t.Fatal(err)
	}
	later, _ := compatibilityModuleSchema(t, config, app+`.computer"Use`)
	for _, table := range []string{"computer_use_config", "computer_use_projects", "computer_use_tasks"} {
		compatibilityExec(t, db, `ALTER TABLE `+compatibilityQualifiedTable(app, table)+` SET SCHEMA `+quoteSchemaIdentifier(later))
	}
	compatibilityExec(t, db, `DELETE FROM module_migrations WHERE id=?`, computerUseMetadataMigration)
	compatibilityClose(t, db)

	dsn, err := url.Parse(config.DSN)
	if err != nil {
		t.Fatal(err)
	}
	query := dsn.Query()
	query.Set("search_path", quoteSchemaIdentifier(app)+","+quoteSchemaIdentifier(later))
	dsn.RawQuery = query.Encode()
	config.DSN = dsn.String()
	opened := compatibilityReopen(t, root, config)
	for _, table := range []string{"computer_use_config", "computer_use_projects", "computer_use_tasks"} {
		var shadowed bool
		if err := opened.SQL.QueryRow(`SELECT pg_catalog.to_regclass($1) IS NOT NULL`, compatibilityQualifiedTable(app, table)).Scan(&shadowed); err != nil || shadowed {
			t.Errorf("application schema shadows %s: %t, %v", table, shadowed, err)
		}
	}
	assertCompatibilityJSON(t, opened)
	var records int
	if err := opened.SQL.QueryRow(`SELECT COUNT(*) FROM `+compatibilityQualifiedTable(app, "module_migrations")+` WHERE id=$1`, computerUseMetadataMigration).Scan(&records); err != nil || records != 1 {
		t.Fatalf("Computer Use migration records in application schema = %d, error = %v", records, err)
	}
}

func TestPostgresMigrationYAMLShadowedSchemaStartup(t *testing.T) {
	ctx := context.Background()
	root, config, db := compatibilityDatabase(t, Postgres)
	prepareOldSchema(t, db, 10)
	var app string
	if err := db.SQL.QueryRow(`SELECT current_schema()`).Scan(&app); err != nil {
		t.Fatal(err)
	}
	shadow, shadowDB := compatibilityModuleSchema(t, config, app+`.startup"Shadow`)
	fallback, fallbackDB := compatibilityModuleSchema(t, config, app+`.fallback`)
	if _, err := fallbackDB.Exec(`CREATE TABLE startup_fallback_marker (id INT PRIMARY KEY); INSERT INTO startup_fallback_marker VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	appSettings := compatibilityQualifiedTable(app, "settings")
	shadowSettings := compatibilityQualifiedTable(shadow, "settings")
	shadowEmbeddings := compatibilityQualifiedTable(shadow, "memory_embeddings")
	compatibilityExec(t, db, `CREATE TABLE `+shadowSettings+` (LIKE `+appSettings+` INCLUDING ALL)`)
	compatibilityExec(t, db, `CREATE TABLE `+shadowEmbeddings+` (id TEXT PRIMARY KEY)`)
	compatibilityExec(t, db, `INSERT INTO `+shadowEmbeddings+` VALUES ('synthetic-shadow-embedding')`)
	compatibilityExec(t, db, `INSERT INTO `+appSettings+` VALUES ('global', '', ?, 'synthetic-app-token')`, legacyControlKey)
	compatibilityExec(t, db, `INSERT INTO `+shadowSettings+` VALUES ('global', '', ?, 'synthetic-shadow-token')`, legacyControlKey)
	shadowBefore := compatibilityPostgresSchemaSnapshot(t, shadowDB)
	compatibilityClose(t, db)

	dsn, err := url.Parse(config.DSN)
	if err != nil {
		t.Fatal(err)
	}
	query := dsn.Query()
	query.Set("search_path", strings.Join([]string{quoteSchemaIdentifier(shadow), quoteSchemaIdentifier(app), quoteSchemaIdentifier(fallback)}, ","))
	dsn.RawQuery = query.Encode()
	opened, err := OpenWithConfig(ctx, root, Config{Backend: Postgres, DSN: dsn.String()})
	if err != nil {
		t.Fatalf("startup with a shadowed schema: %v", err)
	}
	defer opened.Close()
	if opened.EmbeddingStorageReady.Load() {
		t.Fatal("embedding discovery selected the shadow schema")
	}
	assertCompatibilityVersions(t, opened, SchemaVersion, currentSchemaCompatibilityFloor)
	assertRuntimePath := func() {
		t.Helper()
		assertMigrationSetting(t, opened, "global", "", currentControlKey, "synthetic-app-token")
		assertMissingMigrationSetting(t, opened, "global", "", legacyControlKey)
		var marker int
		if err := opened.SQL.QueryRow(`SELECT id FROM startup_fallback_marker`).Scan(&marker); err != nil || marker != 1 {
			t.Fatalf("later fallback schema is unreachable: marker=%d, error=%v", marker, err)
		}
	}
	assertRuntimePath()
	var pid int
	if err := opened.SQL.QueryRow(`SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	var terminated bool
	if err := shadowDB.QueryRow(`SELECT pg_terminate_backend($1, 5000)`, pid).Scan(&terminated); err != nil || !terminated {
		t.Fatalf("terminate PostgreSQL session: terminated=%t, error=%v", terminated, err)
	}
	var nextPID int
	if err := opened.SQL.QueryRow(`SELECT pg_backend_pid()`).Scan(&nextPID); err != nil {
		// The first query may see the server's termination message or a closed
		// socket before database/sql opens a replacement session.
		var pgErr *pgconn.PgError
		var netErr *net.OpError
		adminShutdown := errors.As(err, &pgErr) && pgErr.Code == "57P01"
		connectionLost := errors.As(err, &netErr) || errors.Is(err, io.EOF) ||
			errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, driver.ErrBadConn)
		if !adminShutdown && !connectionLost {
			t.Fatal(err)
		}
		if err := opened.SQL.QueryRow(`SELECT pg_backend_pid()`).Scan(&nextPID); err != nil {
			t.Fatal(err)
		}
	}
	if nextPID == pid {
		t.Fatal("runtime queries did not use a replacement PostgreSQL session")
	}
	assertRuntimePath()
	if after := compatibilityPostgresSchemaSnapshot(t, shadowDB); !reflect.DeepEqual(shadowBefore, after) {
		t.Fatal("startup changed objects or data in the shadow schema")
	}
}

func TestYAMLSettingConflictPolicies(t *testing.T) {
	testYAMLSettingConflictPolicies(t, SQLite)
}

func TestPostgresMigrationYAMLSettingConflictPolicies(t *testing.T) {
	testYAMLSettingConflictPolicies(t, Postgres)
}

func testYAMLSettingConflictPolicies(t *testing.T, backend Backend) {
	t.Helper()
	for _, tc := range []struct{ policy, target, want string }{
		{"keep_target", "synthetic-target", "synthetic-target"},
		{"keep_target", "", ""},
		{"overwrite", "synthetic-target", "synthetic-source"},
		{"error", "synthetic-source", "synthetic-source"},
	} {
		t.Run(tc.policy+"/"+tc.target, func(t *testing.T) {
			_, _, db := compatibilityDatabase(t, backend)
			prepareOldSchema(t, db, v1BaselineVersion)
			compatibilityExec(t, db, `INSERT INTO settings (scope, instance_id, key, value) VALUES ('instance', 'synthetic-a', 'OLD', 'synthetic-source'), ('instance', 'synthetic-a', 'NEW', ?), ('instance', 'synthetic-b', 'OLD', 'synthetic-only'), ('global', '', 'OLD', 'outside-scope')`, tc.target)
			manifest := migrationguide.Manifest{Version: v1BaselineVersion + 1, FromVersion: v1BaselineVersion, ID: "synthetic-conflict", Checksum: "synthetic-checksum", Steps: []migrationguide.Step{
				{Type: "sql", Statements: []string{`UPDATE settings SET value='synthetic-will-rollback' WHERE scope='global' AND key='OLD'`}},
				{Type: "rename_setting", Scope: "instance", From: "OLD", To: "NEW", OnConflict: tc.policy},
			}}
			before := compatibilitySnapshot(t, db.SQL, backend)
			err := db.applyYAMLMigration(context.Background(), manifest)
			if tc.policy == "error" {
				if err == nil || !strings.Contains(err.Error(), "step 2 (rename_setting)") {
					t.Fatalf("conflicting identical target did not abort: %v", err)
				}
				if after := compatibilitySnapshot(t, db.SQL, backend); !reflect.DeepEqual(before, after) {
					t.Fatal("failure committed earlier steps, history, or schema metadata")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			assertMigrationSetting(t, db, "instance", "synthetic-a", "NEW", tc.want)
			assertMigrationSetting(t, db, "instance", "synthetic-b", "NEW", "synthetic-only")
			assertMissingMigrationSetting(t, db, "instance", "synthetic-a", "OLD")
			assertMissingMigrationSetting(t, db, "instance", "synthetic-b", "OLD")
			assertMigrationSetting(t, db, "global", "", "OLD", "synthetic-will-rollback")
			assertCompatibilityVersions(t, db, v1BaselineVersion+1, v1BaselineVersion+1)
		})
	}
}

func TestYAMLDefaultDeleteAndDialectSteps(t *testing.T) {
	testYAMLDefaultDeleteAndDialectSteps(t, SQLite)
}

func TestPostgresMigrationYAMLDefaultDeleteAndDialectSteps(t *testing.T) {
	testYAMLDefaultDeleteAndDialectSteps(t, Postgres)
}

func testYAMLDefaultDeleteAndDialectSteps(t *testing.T, backend Backend) {
	t.Helper()
	_, _, db := compatibilityDatabase(t, backend)
	prepareOldSchema(t, db, v1BaselineVersion)
	compatibilityExec(t, db, `INSERT INTO instances (id, name, created_at) VALUES ('synthetic-a', 'Example A', 'now'), ('synthetic-b', 'Example B', 'now')`)
	compatibilityExec(t, db, `INSERT INTO settings (scope, instance_id, key, value) VALUES
		('instance', 'synthetic-a', 'DEFAULT', ''), ('global', '', 'DELETE', 'old'), ('instance', 'synthetic-a', 'DELETE', 'retained')`)
	manifest := migrationguide.Manifest{Version: v1BaselineVersion + 1, FromVersion: v1BaselineVersion, ID: "synthetic-add-delete", Checksum: "synthetic-checksum", Steps: []migrationguide.Step{
		{Type: "set_setting_default", Scope: "instance", Key: "DEFAULT", Value: new("default")},
		{Type: "delete_setting", Scope: "global", Key: "DELETE"},
		{Type: "sql",
			SQLite:   []string{`INSERT INTO settings VALUES ('global', '', 'DIALECT', 'sqlite')`},
			Postgres: []string{`INSERT INTO settings VALUES ('global', '', 'DIALECT', 'postgres')`},
		},
	}}
	if err := db.applyYAMLMigration(context.Background(), manifest); err != nil {
		t.Fatal(err)
	}
	assertMigrationSetting(t, db, "instance", "synthetic-a", "DEFAULT", "")
	assertMigrationSetting(t, db, "instance", "synthetic-b", "DEFAULT", "default")
	assertMissingMigrationSetting(t, db, "global", "", "DELETE")
	assertMigrationSetting(t, db, "instance", "synthetic-a", "DELETE", "retained")
	assertMigrationSetting(t, db, "global", "", "DIALECT", string(backend))
}

func TestYAMLCompoundSQLRollsBackOnLaterFailure(t *testing.T) {
	_, _, db := compatibilityDatabase(t, SQLite)
	prepareOldSchema(t, db, v1BaselineVersion)
	before := compatibilitySnapshot(t, db.SQL, SQLite)
	const guide = `version: 23
from_version: 22
id: synthetic-compound-sql
summary: exercise a compound SQL step
requires_confirmation: true
preserves_compatibility: false
reversible: false
steps:
  - type: sql
    description: insert a fixture through a temporary trigger and fail later
    sqlite:
      - |
        CREATE TRIGGER synthetic_migration_trigger AFTER INSERT ON settings
        WHEN NEW.key = 'SYNTHETIC_SOURCE'
        BEGIN
          INSERT INTO settings VALUES ('global', '', 'SYNTHETIC_COPY',
            CASE WHEN NEW.value = 'test' THEN 'copied; COMMIT' ELSE 'unexpected' END);
        END;
      - INSERT INTO settings VALUES ('global', '', 'SYNTHETIC_SOURCE', 'test')
      - INSERT INTO settings VALUES ('global', '', 'SYNTHETIC_COPY', 'duplicate')
`
	sequence, err := migrationguide.Load(fstest.MapFS{"test.yaml": {Data: []byte(guide)}}, v1BaselineVersion, v1BaselineVersion+1, nil)
	if err != nil {
		t.Fatal(err)
	}
	manifest := sequence[0]
	if err := db.applyYAMLMigration(context.Background(), manifest); err == nil || !strings.Contains(err.Error(), "UNIQUE constraint failed") {
		t.Fatalf("expected the trigger to insert a conflicting row, got %v", err)
	}
	if after := compatibilitySnapshot(t, db.SQL, SQLite); !reflect.DeepEqual(before, after) {
		t.Fatal("failed SQL step committed settings, history, or metadata")
	}
	var triggers int
	if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE name='synthetic_migration_trigger'`).Scan(&triggers); err != nil || triggers != 0 {
		t.Fatalf("trigger survived rollback: rows=%d, error=%v", triggers, err)
	}
}

func TestYAMLStatusRejectsMissingMigrationHistory(t *testing.T) {
	for _, version := range []int{SchemaVersion, SchemaVersion + 1} {
		t.Run(fmt.Sprintf("v%d", version), func(t *testing.T) {
			ctx := context.Background()
			root, config, db := compatibilityDatabase(t, SQLite)
			prepareOldSchema(t, db, v1BaselineVersion)
			compatibilityExec(t, db, `UPDATE schema_meta SET version=? WHERE id=1`, version)
			compatibilityExec(t, db, `INSERT INTO settings VALUES ('global', '', ?, 'synthetic-legacy-token')`, legacyControlKey)
			before := compatibilitySnapshot(t, db.SQL, SQLite)
			compatibilityClose(t, db)

			if _, err := MigrationStatus(ctx, root, config); err == nil || !strings.Contains(err.Error(), "read migration history") {
				t.Errorf("status with missing history: %v", err)
			}
			opened, err := OpenWithConfig(ctx, root, config)
			if opened != nil {
				opened.Close()
			}
			if err == nil || !strings.Contains(err.Error(), "read migration history") {
				t.Errorf("startup with missing history: %v", err)
			}
			opts := MigrationOptions{ReportSQLiteBackup: func(string) { t.Error("backup created with missing history") }}
			if err := ApplyPendingMigrations(ctx, root, config, opts); err == nil || !strings.Contains(err.Error(), "read migration history") {
				t.Errorf("upgrade with missing history: %v", err)
			}
			probe, err := openDatabase(ctx, root, config, true)
			if err != nil {
				t.Fatal(err)
			}
			defer probe.Close()
			if after := compatibilitySnapshot(t, probe.SQL, SQLite); !reflect.DeepEqual(before, after) {
				t.Fatal("rejected migration changed the database")
			}
		})
	}
}

func TestSQLiteHotJournalInspectionAndRecovery(t *testing.T) {
	ctx := context.Background()
	root, config, db := compatibilityDatabase(t, SQLite)
	compatibilityExec(t, db, `INSERT INTO settings VALUES ('global', '', 'CONTROL_TOKEN', 'synthetic-committed-token')`)
	compatibilityClose(t, db)
	crashDir := testutil.SnapshotSQLiteCrash(t, root, `UPDATE settings SET value='synthetic-uncommitted-token'`)
	path := sqliteDatabasePath(crashDir)
	files := []string{path, path + "-journal"}
	contents := make([][]byte, len(files))
	for i, file := range files {
		var err error
		contents[i], err = os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
	}
	assertCrashUnchanged := func() {
		t.Helper()
		for i, file := range files {
			if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, contents[i]) {
				t.Fatalf("changed crash file %s: %v", filepath.Base(file), err)
			}
		}
	}
	if _, err := MigrationStatus(ctx, crashDir, config); !IsSQLiteReadOnlyRollback(err) {
		t.Fatalf("read-only migration status with a hot journal: %v", err)
	}
	assertCrashUnchanged()
	if _, err := os.Stat(path + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only migration status created a writer lease file: %v", err)
	}

	release, err := acquireSQLiteLease(crashDir)
	if err != nil {
		t.Fatal(err)
	}
	recoveryErr := RecoverSQLiteHotJournal(ctx, crashDir)
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(recoveryErr, errSQLiteWriterInUse) {
		t.Fatalf("recovery with the writer lease held: %v", recoveryErr)
	}
	assertCrashUnchanged()
	if err := RecoverSQLiteHotJournal(ctx, crashDir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + "-journal"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("hot journal remained after recovery: %v", err)
	}
	if state, err := MigrationStatus(ctx, crashDir, config); err != nil || state.Version != SchemaVersion {
		t.Fatalf("status after recovery: %+v, %v", state, err)
	}
	recovered, err := openDatabase(ctx, crashDir, config, true)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	assertMigrationSetting(t, recovered, "global", "", currentControlKey, "synthetic-committed-token")
}

func TestYAMLSQLiteLeaseBlocksMigrationWriters(t *testing.T) {
	ctx := context.Background()
	root, config, db := compatibilityDatabase(t, SQLite)
	compatibilityExec(t, db, `INSERT INTO settings VALUES ('global', '', ?, 'synthetic-token')`, currentControlKey)
	before := compatibilitySnapshot(t, db.SQL, SQLite)
	opts := MigrationOptions{ReportSQLiteBackup: func(string) { t.Error("backup created while the lease was held") }}
	started := time.Now()
	if other, err := Open(ctx, root); !errors.Is(err, errSQLiteWriterInUse) {
		if other != nil {
			other.Close()
		}
		t.Errorf("second Open: %v", err)
	}
	if err := ApplyPendingMigrations(ctx, root, config, opts); !errors.Is(err, errSQLiteWriterInUse) {
		t.Errorf("apply with open database: %v", err)
	}
	if err := RollbackMigrations(ctx, root, config, v1BaselineVersion, opts); !errors.Is(err, errSQLiteWriterInUse) {
		t.Errorf("rollback with open database: %v", err)
	}
	if elapsed := time.Since(started); elapsed >= 5*time.Second {
		t.Errorf("lease contention did not return promptly: %s", elapsed)
	}
	if paths, err := filepath.Glob(filepath.Join(root, "frostagent.db.bak-*")); err != nil || len(paths) != 0 {
		t.Fatalf("backup files while lease held: %v, %v", paths, err)
	}
	if state, err := MigrationStatus(ctx, root, config); err != nil || state.Version != SchemaVersion {
		t.Errorf("read-only migration status with writer open: %+v, %v", state, err)
	}
	if selected, err := LoadBootstrapConfig(ctx, root); err != nil || selected != config {
		t.Errorf("read-only storage selection with writer open: %+v, %v", selected, err)
	}
	if after := compatibilitySnapshot(t, db.SQL, SQLite); !reflect.DeepEqual(before, after) {
		t.Fatal("rejected writers changed the database")
	}
	compatibilityClose(t, db)
	if err := RollbackMigrations(ctx, root, config, v1BaselineVersion); err != nil {
		t.Fatalf("rollback after close: %v", err)
	}
	if err := ApplyPendingMigrations(ctx, root, config, MigrationOptions{}); err != nil {
		t.Fatalf("apply after close: %v", err)
	}
	compatibilityReopen(t, root, config)
}

func TestSQLiteLeaseAcrossProcesses(t *testing.T) {
	const probeDir = "FROSTAGENT_TEST_SQLITE_LEASE_PROBE"
	ctx := context.Background()
	if root := os.Getenv(probeDir); root != "" {
		db, err := Open(ctx, root)
		if db != nil {
			db.Close()
		}
		if !errors.Is(err, errSQLiteWriterInUse) {
			t.Fatalf("open from another process: %v", err)
		}
		return
	}
	root, _, _ := compatibilityDatabase(t, SQLite)
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, testBinary, "-test.run=^TestSQLiteLeaseAcrossProcesses$")
	child.Env = append(os.Environ(), probeDir+"="+root)
	if output, err := child.CombinedOutput(); err != nil {
		t.Fatalf("SQLite lease subprocess: %v\n%s", err, output)
	}
}

func TestSQLiteReadOnlyInspectionDoesNotCreateLease(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	bootstrap, err := OpenBootstrap(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := bootstrap.Close(); err != nil {
		t.Fatal(err)
	}
	config, err := LoadBootstrapConfig(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	if state, err := MigrationStatus(ctx, root, config); err != nil || state.Version != 0 {
		t.Fatalf("read-only status: %+v, %v", state, err)
	}
	if _, err := os.Stat(filepath.Join(root, "frostagent.db.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only inspection created the lease file: %v", err)
	}
}

func TestYAMLStatusRejectsHistoryAheadOfBaseline(t *testing.T) {
	ctx := context.Background()
	root, config, db := compatibilityDatabase(t, SQLite)
	compatibilityExec(t, db, `UPDATE schema_meta SET version=?, min_compatible_version=? WHERE id=1`, v1BaselineVersion, v1BaselineVersion)
	compatibilityClose(t, db)

	if state, err := MigrationStatus(ctx, root, config); err == nil || !strings.Contains(err.Error(), "ahead of schema") {
		t.Fatalf("status with history ahead of the schema cursor: %+v, %v", state, err)
	}
}

func TestYAMLStatusAllowsUnknownHistoryForNewerSchema(t *testing.T) {
	ctx := context.Background()
	root, config, db := compatibilityDatabase(t, SQLite)
	version := SchemaVersion + 1
	compatibilityExec(t, db, `UPDATE schema_meta SET version=? WHERE id=1`, version)
	compatibilityExec(t, db, `INSERT INTO schema_migrations VALUES (?, 'synthetic-future', 'synthetic-checksum', ?, 'now')`, version, SchemaVersion)
	compatibilityClose(t, db)

	if state, err := MigrationStatus(ctx, root, config); err != nil || state.Version != version || len(state.Applied) != SchemaVersion-v1BaselineVersion || len(state.Pending) != 0 {
		t.Fatalf("status for newer schema with unknown history: %+v, %v", state, err)
	}
}

func TestYAMLRollbackRejectsAlteredMigrationHistory(t *testing.T) {
	for _, tc := range []struct{ name, sql, want string }{
		{"checksum", `UPDATE schema_migrations SET checksum='synthetic-altered'`, "checksum mismatch"},
		{"previous floor above v22", `UPDATE schema_migrations SET prev_min_compatible_version=23`, "invalid previous compatibility floor"},
		{"previous floor below v22", `UPDATE schema_migrations SET prev_min_compatible_version=7 WHERE version=23`, "invalid previous compatibility floor"},
		{"current floor", `UPDATE schema_meta SET min_compatible_version=22`, "migration history and compatibility floor disagree"},
		{"missing row", `DELETE FROM schema_migrations`, "read migration history"},
		{"future row", fmt.Sprintf(`INSERT INTO schema_migrations VALUES (%d, 'synthetic-future', 'synthetic-checksum', 23, 'now')`, SchemaVersion+1), "ahead of schema"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			root, config, db := compatibilityDatabase(t, SQLite)
			compatibilityExec(t, db, `INSERT INTO settings VALUES ('global', '', 'CONTROL_TOKEN', 'synthetic-token')`)
			compatibilityExec(t, db, tc.sql)
			before := compatibilitySnapshot(t, db.SQL, SQLite)
			compatibilityClose(t, db)
			var backupCalled bool
			err := RollbackMigrations(ctx, root, config, v1BaselineVersion, MigrationOptions{ReportSQLiteBackup: func(string) { backupCalled = true }})
			if err == nil || !strings.Contains(err.Error(), tc.want) || backupCalled {
				t.Fatalf("bad migration history: %v, backup created = %t", err, backupCalled)
			}
			db, err = openDatabase(ctx, root, config, true)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if after := compatibilitySnapshot(t, db.SQL, SQLite); !reflect.DeepEqual(before, after) {
				t.Fatal("rejected rollback changed database")
			}
		})
	}
}

func TestPostgresMigrationStatusWhileWriterOpen(t *testing.T) {
	ctx := context.Background()
	root, config, db := compatibilityDatabase(t, Postgres)
	defer compatibilityClose(t, db)
	state, err := MigrationStatus(ctx, root, config)
	if err != nil || state.Version != SchemaVersion || state.MinCompatibleVersion != currentSchemaCompatibilityFloor {
		t.Fatalf("read-only migration status with writer open: %+v, %v", state, err)
	}
	if err := ApplyPendingMigrations(ctx, root, config, MigrationOptions{}); err == nil || !strings.Contains(err.Error(), "another FrostAgent process is using this PostgreSQL database") {
		t.Fatalf("writer apply with open writer: %v", err)
	}
	if err := RollbackMigrations(ctx, root, config, v1BaselineVersion); err == nil || !strings.Contains(err.Error(), "another FrostAgent process is using this PostgreSQL database") {
		t.Fatalf("writer rollback with open writer: %v", err)
	}
}

func TestApplyPendingMigrationsCallsBeforeChangeAtLatestVersion(t *testing.T) {
	ctx := context.Background()
	root, config, db := compatibilityDatabase(t, SQLite)
	compatibilityClose(t, db)
	sentinel := errors.New("stale preview rejected")
	var called bool
	err := ApplyPendingMigrations(ctx, root, config, MigrationOptions{
		BeforeChange: func(state MigrationState) error {
			called = true
			if state.Version != SchemaVersion {
				t.Fatalf("BeforeChange version = %d, want %d", state.Version, SchemaVersion)
			}
			return sentinel
		},
	})
	if !called || !errors.Is(err, sentinel) {
		t.Fatalf("BeforeChange at latest version: called=%t err=%v", called, err)
	}
}
