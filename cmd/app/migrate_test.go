package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/instance"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/GuaiZai233/FrostAgent/internal/testutil"
)

func TestAppDataDirPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name, env, dir, migration string
		args                      []string
	}{
		{"default server", "", "data", "", nil},
		{"server environment", "env-dir", "env-dir", "", nil},
		{"server flag", "env-dir", "cli-dir", "", []string{"--data-dir", "cli-dir"}},
		{"default migrate up", "", "data", "up", []string{"migrate"}},
		{"migrate environment", "env-dir", "env-dir", "status", []string{"migrate", "status"}},
		{"migrate global flag", "env-dir", "cli-dir", "up", []string{"--data-dir", "cli-dir", "migrate", "up"}},
		{"migrate command flag", "env-dir", "cli-dir", "up", []string{"migrate", "--data-dir=cli-dir", "--yes"}},
		{"migrate later flag", "env-dir", "cli-dir", "status", []string{"--data-dir", "outer-dir", "migrate", "status", "--data-dir", "cli-dir"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			getenv := func(key string) string {
				if key == "FROSTAGENT_DATA_DIR" {
					return tc.env
				}
				return ""
			}
			opts, err := parseAppArgs(tc.args, getenv, io.Discard)
			if err != nil || opts.dataDir != tc.dir || opts.migration != tc.migration {
				t.Fatalf("parseAppArgs = %+v, %v", opts, err)
			}
		})
	}
	for _, args := range [][]string{{"migrate", "down"}, {"migrate", "status", "--yes"}, {"migrate", "unknown"}, {"--data-dir="}} {
		if _, err := parseAppArgs(args, func(string) string { return "" }, io.Discard); err == nil {
			t.Errorf("invalid arguments accepted: %v", args)
		}
	}
}

func TestMigrateStatusAndDryRunLeaveUninitializedDataDirAbsent(t *testing.T) {
	root := filepath.Join(t.TempDir(), "not-created")
	for _, args := range [][]string{{"migrate", "status"}, {"migrate", "up", "--dry-run"}} {
		out, err := runTestMigration(t, root, false, "", args...)
		if err != nil || !strings.Contains(out, "Current version: 0") || !strings.Contains(out, "0023-rename-control-token") {
			t.Fatalf("preview = %q, error = %v", out, err)
		}
		if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("preview created the data directory: %v", err)
		}
	}
}

func TestMigrateUpAndDownCreateSQLiteBackups(t *testing.T) {
	root := seedMigrationCLI(t)
	dbPath := filepath.Join(root, "frostagent.db")
	original, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"migrate", "status"}, {"migrate", "up", "--dry-run"}} {
		out, err := runTestMigration(t, root, false, "", args...)
		if err != nil {
			t.Fatal(err)
		}
		for _, expected := range []string{"Backend: sqlite", "Current version: 22", "Minimum compatible version: 22", "0023-rename-control-token", "Requires confirmation: true", "Preserves compatibility: false", "Older binaries supporting schema below v23", "Reversible: true", "MCP_CONTROL_TOKEN → CONTROL_TOKEN", "ADMIN_TOKEN → CONTROL_TOKEN", "on conflict: error"} {
			if !strings.Contains(out, expected) {
				t.Errorf("preview missing %q in %q", expected, out)
			}
		}
		if data, err := os.ReadFile(dbPath); err != nil || !bytes.Equal(data, original) {
			t.Fatalf("preview modified the database file: %v", err)
		}
		assertCLIBackups(t, root, "*", 0)
	}
	out, err := runTestMigration(t, root, false, "", "migrate", "up", "--yes")
	if err != nil || !strings.Contains(out, "Applied v23") || !strings.Contains(out, "Database is at schema v24") || strings.Contains(out, "synthetic-cli-token") {
		t.Fatalf("upgrade output = %q, error = %v", out, err)
	}
	upBackup := assertCLIBackups(t, root, "22", 1)[0]
	if !strings.Contains(out, upBackup) {
		t.Fatalf("backup path missing from output: %q", out)
	}
	assertCLIStoredToken(t, upBackup, 22, "MCP_CONTROL_TOKEN")
	assertCLIStoredToken(t, dbPath, storage.SchemaVersion, "CONTROL_TOKEN")
	if out, err := runTestMigration(t, root, false, "", "migrate", "status"); err != nil || !strings.Contains(out, "Applied: v23") || !strings.Contains(out, "No pending YAML migrations") {
		t.Fatalf("applied status = %q, error = %v", out, err)
	}
	out, err = runTestMigration(t, root, false, "", "migrate", "down", "--to", "22", "--dry-run")
	if err != nil || !strings.Contains(out, "CONTROL_TOKEN → MCP_CONTROL_TOKEN") || !strings.Contains(out, "CONTROL_TOKEN → ADMIN_TOKEN") {
		t.Fatalf("rollback preview = %q, error = %v", out, err)
	}
	assertCLIBackups(t, root, strconv.Itoa(storage.SchemaVersion), 0)
	assertCLIStoredToken(t, dbPath, storage.SchemaVersion, "CONTROL_TOKEN")
	out, err = runTestMigration(t, root, false, "", "migrate", "down", "--to", "22", "--yes")
	if err != nil || !strings.Contains(out, "Rolled back v23") || !strings.Contains(out, "Database is at schema v22") {
		t.Fatalf("rollback output = %q, error = %v", out, err)
	}
	downBackup := assertCLIBackups(t, root, strconv.Itoa(storage.SchemaVersion), 1)[0]
	if !strings.Contains(out, downBackup) {
		t.Fatalf("backup path missing from output: %q", out)
	}
	assertCLIStoredToken(t, downBackup, storage.SchemaVersion, "CONTROL_TOKEN")
	assertCLIStoredToken(t, dbPath, 22, "MCP_CONTROL_TOKEN")
	assertCLIStoredToken(t, dbPath, 22, "ADMIN_TOKEN")
}

func TestMigratePreviewRejectsInvalidHistory(t *testing.T) {
	for _, tc := range []struct{ name, mutation, want string }{
		{"current schema missing table", `DROP TABLE schema_migrations; UPDATE schema_meta SET min_compatible_version=22`, "read migration history"},
		{"future missing table", `DROP TABLE schema_migrations; UPDATE schema_meta SET version=25, min_compatible_version=22`, "read migration history"},
		{"missing row", `DELETE FROM schema_migrations`, "read migration history"},
		{"tampered checksum", `UPDATE schema_migrations SET checksum='synthetic-altered'`, "checksum mismatch"},
		{"tampered floor", `UPDATE schema_meta SET min_compatible_version=22`, "migration history and compatibility floor disagree"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			db, err := storage.Open(context.Background(), root)
			if err != nil {
				t.Fatal(err)
			}
			_, mutationErr := db.SQL.Exec(tc.mutation)
			if err := errors.Join(mutationErr, db.Close()); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"migrate", "status"}, {"migrate", "down", "--to", "22", "--dry-run"}} {
				out, err := runTestMigration(t, root, false, "", args...)
				if err == nil || !strings.Contains(err.Error(), tc.want) || out != "" {
					t.Errorf("%v with invalid history: output=%q, error=%v", args, out, err)
				}
			}
			assertCLIBackups(t, root, "*", 0)
		})
	}
}

func TestSQLiteHotJournalStartupAndMigrationCommands(t *testing.T) {
	for _, tc := range []struct {
		name        string
		version     int
		key         string
		wantVersion int
		wantKey     string
		args        []string
	}{
		{"startup", 22, "MCP_CONTROL_TOKEN", storage.SchemaVersion, "CONTROL_TOKEN", nil},
		{"upgrade", 22, "MCP_CONTROL_TOKEN", storage.SchemaVersion, "CONTROL_TOKEN", []string{"migrate", "up", "--yes"}},
		{"rollback", storage.SchemaVersion, "CONTROL_TOKEN", 22, "MCP_CONTROL_TOKEN", []string{"migrate", "down", "--to", "22", "--yes"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			root := seedMigrationCLI(t)
			if tc.version == storage.SchemaVersion {
				if err := storage.ApplyPendingMigrations(ctx, root, storage.Config{Backend: storage.SQLite}, storage.MigrationOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			crashDir := testutil.SnapshotSQLiteCrash(t, root, `UPDATE settings SET value='synthetic-uncommitted-token'`)
			path := filepath.Join(crashDir, "frostagent.db")
			journal := path + "-journal"
			original := map[string][]byte{}
			for _, file := range []string{path, journal} {
				data, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				original[file] = data
			}
			for _, args := range [][]string{{"migrate", "status"}, {"migrate", "up", "--dry-run"}, {"migrate", "down", "--to", "22", "--dry-run"}} {
				if out, err := runTestMigration(t, crashDir, false, "", args...); !storage.IsSQLiteReadOnlyRollback(err) || out != "" {
					t.Fatalf("%v with hot journal: output=%q, error=%v", args, out, err)
				}
				for file, before := range original {
					if after, err := os.ReadFile(file); err != nil || !bytes.Equal(before, after) {
						t.Fatalf("%v changed %s: %v", args, filepath.Base(file), err)
					}
				}
				if _, err := os.Stat(path + ".lock"); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("%v created a writer lease file: %v", args, err)
				}
			}
			assertCLIBackups(t, crashDir, "*", 0)

			if tc.args == nil {
				gateway, err := newStorageGateway(ctx, crashDir)
				if err != nil {
					t.Fatal(err)
				}
				manager, _, _ := gateway.snapshot()
				token := manager.ControlPlaneGetenv()("CONTROL_TOKEN")
				gateway.Close()
				if token != "synthetic-cli-token" {
					t.Fatalf("startup loaded token %q", token)
				}
				assertCLIBackups(t, crashDir, "*", 0)
			} else {
				if out, err := runTestMigration(t, crashDir, false, "", tc.args...); err != nil || !strings.Contains(out, fmt.Sprintf("Database is at schema v%d", tc.wantVersion)) {
					t.Fatalf("%v after crash: output=%q, error=%v", tc.args, out, err)
				}
				backup := assertCLIBackups(t, crashDir, fmt.Sprint(tc.version), 1)[0]
				assertCLIStoredToken(t, backup, tc.version, tc.key)
			}
			if _, err := os.Stat(journal); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("hot journal remained after recovery: %v", err)
			}
			assertCLIStoredToken(t, path, tc.wantVersion, tc.wantKey)
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var mode string
			if err := db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
				t.Fatalf("journal mode after recovery = %q, error=%v", mode, err)
			}
		})
	}
}

func TestMigrateDownRequiresSQLiteLease(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := storage.Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.SQL.Exec(`INSERT INTO settings VALUES ('global','','CONTROL_TOKEN','synthetic-cli-token')`); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "frostagent.db")
	if out, err := runTestMigration(t, root, false, "", "migrate", "down", "--to", "22", "--dry-run"); err != nil || !strings.Contains(out, "CONTROL_TOKEN → MCP_CONTROL_TOKEN") {
		t.Fatalf("read-only rollback preview with writer open: %q, %v", out, err)
	}
	if out, err := runTestMigration(t, root, false, "", "migrate", "down", "--to", "22", "--yes"); err == nil || !strings.Contains(err.Error(), "another FrostAgent process is using this SQLite database") || strings.Contains(out, "SQLite backup:") {
		t.Fatalf("rollback with writer open: %q, %v", out, err)
	}
	assertCLIBackups(t, root, "*", 0)
	assertCLIStoredToken(t, path, storage.SchemaVersion, "CONTROL_TOKEN")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if out, err := runTestMigration(t, root, false, "", "migrate", "down", "--to", "22", "--yes"); err != nil || !strings.Contains(out, "Rolled back v23") {
		t.Fatalf("rollback after closing writer: %q, %v", out, err)
	}
	assertCLIBackups(t, root, strconv.Itoa(storage.SchemaVersion), 1)
	assertCLIStoredToken(t, path, 22, "MCP_CONTROL_TOKEN")
}

func TestMigrateConfirmation(t *testing.T) {
	root := seedMigrationCLI(t)
	dbPath := filepath.Join(root, "frostagent.db")
	for _, tc := range []struct {
		name, input string
		interactive bool
		wantErr     bool
	}{
		{"nonterminal", "\n", false, true},
		{"EOF", "", true, true},
		{"cancel", "n\n", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runTestMigration(t, root, tc.interactive, tc.input, "migrate", "up")
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "--yes") {
					t.Fatalf("missing noninteractive help: %v", err)
				}
			} else if err != nil || !strings.Contains(out, "Migration cancelled") {
				t.Fatalf("cancellation output = %q, error = %v", out, err)
			}
			assertCLIStoredToken(t, dbPath, 22, "MCP_CONTROL_TOKEN")
			assertCLIBackups(t, root, "*", 0)
		})
	}
	out, err := runTestMigration(t, root, true, "\r\n", "migrate", "up")
	if err != nil || !strings.Contains(out, "Press Enter") || !strings.Contains(out, "Applied v23") {
		t.Fatalf("confirmed upgrade = %q, error = %v", out, err)
	}
	assertCLIStoredToken(t, dbPath, storage.SchemaVersion, "CONTROL_TOKEN")
}

func TestStorageGatewayFailsFastOnSQLiteLeaseContention(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := storage.Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	gateway, err := newStorageGateway(ctx, root)
	if gateway != nil {
		gateway.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "another FrostAgent process is using this SQLite database") {
		t.Fatalf("gateway open with held SQLite lease: %v", err)
	}
	var count int
	if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='storage_selection'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("gateway created storage_selection before acquiring SQLite lease: count=%d, err=%v", count, err)
	}
}

func TestStorageGatewayStartupRespectsSelectionLease(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	root := t.TempDir()
	bootstrap, err := storage.OpenBootstrap(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	defer bootstrap.Close()
	lease, err := bootstrap.BeginSwitch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()

	done := make(chan error, 1)
	go func() {
		gateway, err := newStorageGateway(ctx, root)
		if gateway != nil {
			gateway.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "another FrostAgent process is switching or migrating the database") {
			t.Fatalf("startup with held selection lease: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("startup did not return promptly with the selection lease held")
	}
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	gateway, err := newStorageGateway(ctx, root)
	if err != nil {
		t.Fatalf("startup after releasing selection lease: %v", err)
	}
	gateway.Close()
}

func TestMigrateUpInitializesEmptyDataDir(t *testing.T) {
	root := filepath.Join(t.TempDir(), "fresh")
	out, err := runTestMigration(t, root, false, "", "migrate", "up", "--yes")
	if err != nil || !strings.Contains(out, "Current version: 0") || !strings.Contains(out, "Applied v23") || !strings.Contains(out, "Database is at schema v24") {
		t.Fatalf("fresh migrate up = %q, error = %v", out, err)
	}
	assertCLIBackups(t, root, "*", 0)
	db, err := sql.Open("sqlite", filepath.Join(root, "frostagent.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version, floor int
	if err := db.QueryRow(`SELECT version, min_compatible_version FROM schema_meta WHERE id=1`).Scan(&version, &floor); err != nil || version != storage.SchemaVersion || floor != 23 {
		t.Fatalf("initialized schema = (%d, %d), error = %v", version, floor, err)
	}
}

type promptSignalWriter struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	signal chan struct{}
	once   sync.Once
}

func (w *promptSignalWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	ready := strings.Contains(w.buf.String(), "Press Enter to confirm")
	w.mu.Unlock()
	if ready {
		w.once.Do(func() { close(w.signal) })
	}
	return n, err
}

func (w *promptSignalWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestMigrateUpRejectsConcurrentUpgradeDuringConfirmation(t *testing.T) {
	root := seedMigrationCLI(t)
	opts, err := parseAppArgs([]string{"migrate", "up"}, func(string) string { return root }, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	inR, inW := io.Pipe()
	defer inR.Close()
	out := &promptSignalWriter{signal: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		done <- runMigrationCommand(context.Background(), opts, inR, true, out)
	}()
	<-out.signal
	if err := storage.ApplyPendingMigrations(context.Background(), root, storage.Config{Backend: storage.SQLite}, storage.MigrationOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(inW, "\n"); err != nil {
		t.Fatal(err)
	}
	_ = inW.Close()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "storage selection or schema changed after the preview") {
		t.Fatalf("concurrent upgrade during confirmation: output=%q, err=%v", out.String(), err)
	}
	assertCLIBackups(t, root, "*", 0)
}

func TestPostgresShadowedSchemaManagerStartupAndAuth(t *testing.T) {
	ctx := context.Background()
	config, admin, appSchema := migrationTestPostgres(t)
	root := t.TempDir()
	seed, err := storage.OpenWithConfig(ctx, root, config)
	if err != nil {
		t.Fatal(err)
	}
	// Reconstruct v10 from a fresh database so the gateway exercises both the
	// legacy schema upgrade and the YAML token rename on startup.
	_, seedErr := seed.SQL.Exec(`
		DROP TABLE schema_migrations, module_payloads, session_images, session_states,
			tool_history, chat_history, skills, provider_models, provider_endpoints, provider_secrets, provider_revision;
		DELETE FROM module_migrations WHERE id='opaque-instance-payloads/v1';
		ALTER TABLE memory_entries DROP COLUMN summary_dirty, ADD COLUMN visibility TEXT NOT NULL DEFAULT '';
		ALTER TABLE dialogues ADD COLUMN scene TEXT NOT NULL DEFAULT '', ADD COLUMN relation TEXT NOT NULL DEFAULT '';
		CREATE TABLE endpoint_ids (id TEXT PRIMARY KEY, instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE);
		CREATE TABLE model_endpoints (instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
			id TEXT NOT NULL, display_name TEXT NOT NULL, base_url TEXT NOT NULL,
			api_key_source TEXT NOT NULL, api_key_ref TEXT NOT NULL DEFAULT '', enabled INTEGER NOT NULL,
			position INTEGER NOT NULL, PRIMARY KEY (instance_id, id));
		CREATE TABLE model_secrets (instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
			ref TEXT NOT NULL, secret TEXT NOT NULL, PRIMARY KEY (instance_id, ref));
		CREATE TABLE models (instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
			id TEXT NOT NULL, display_name TEXT NOT NULL, endpoint_id TEXT NOT NULL, upstream_model TEXT NOT NULL,
			enabled INTEGER NOT NULL, capabilities TEXT NOT NULL, position INTEGER NOT NULL,
			PRIMARY KEY (instance_id, id), FOREIGN KEY (instance_id, endpoint_id) REFERENCES model_endpoints(instance_id, id));
		UPDATE schema_meta SET version=10, min_compatible_version=10;
		INSERT INTO settings VALUES ('global','','MCP_CONTROL_TOKEN','synthetic-app-token');`)
	if err := errors.Join(seedErr, seed.Close()); err != nil {
		t.Fatal(err)
	}
	shadow := appSchema + "_shadow"
	shadowSettings := shadow + ".settings"
	shadowEmbeddings := shadow + ".memory_embeddings"
	if _, err := admin.Exec(`CREATE SCHEMA ` + shadow); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(`DROP SCHEMA ` + shadow + ` CASCADE`); err != nil {
			t.Error(err)
		}
	})
	if _, err := admin.Exec(`CREATE TABLE ` + shadowSettings + ` (LIKE ` + appSchema + `.settings INCLUDING ALL);
		INSERT INTO ` + shadowSettings + ` VALUES ('global','','MCP_CONTROL_TOKEN','synthetic-shadow-token');
		CREATE TABLE ` + shadowEmbeddings + ` (id TEXT PRIMARY KEY);
		INSERT INTO ` + shadowEmbeddings + ` VALUES ('synthetic-shadow-embedding');`); err != nil {
		t.Fatal(err)
	}
	dsn, err := url.Parse(config.DSN)
	if err != nil {
		t.Fatal(err)
	}
	query := dsn.Query()
	query.Set("search_path", shadow+","+appSchema)
	dsn.RawQuery = query.Encode()
	bootstrap, err := storage.OpenBootstrap(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	config.DSN = dsn.String()
	if err := errors.Join(bootstrap.Save(ctx, config), bootstrap.Close()); err != nil {
		t.Fatal(err)
	}
	gateway, err := newStorageGateway(ctx, root)
	if err != nil {
		t.Fatalf("start gateway on shadowed PostgreSQL schema: %v", err)
	}
	defer gateway.Close()
	for _, tc := range []struct {
		token string
		want  int
	}{
		{"synthetic-app-token", http.StatusOK},
		{"synthetic-shadow-token", http.StatusUnauthorized},
	} {
		request := httptest.NewRequest(http.MethodGet, "/api/instances/global/extra-env", nil)
		request.Header.Set("Authorization", "Bearer "+tc.token)
		response := httptest.NewRecorder()
		gateway.ServeHTTP(response, request)
		if response.Code != tc.want {
			t.Errorf("management auth with %q returned %d, want %d", tc.token, response.Code, tc.want)
		}
	}
	var settingsCount, embeddingsCount int
	if err := admin.QueryRow(`SELECT (SELECT count(*) FROM `+shadowSettings+`), (SELECT count(*) FROM `+shadowEmbeddings+`)`).Scan(&settingsCount, &embeddingsCount); err != nil || settingsCount != 1 || embeddingsCount != 1 {
		t.Fatalf("shadow rows changed: settings=%d, embeddings=%d, error=%v", settingsCount, embeddingsCount, err)
	}
	var key, value, id string
	if err := admin.QueryRow(`SELECT key, value, id FROM `+shadowSettings+` CROSS JOIN `+shadowEmbeddings).Scan(&key, &value, &id); err != nil ||
		key != "MCP_CONTROL_TOKEN" || value != "synthetic-shadow-token" || id != "synthetic-shadow-embedding" {
		t.Fatalf("shadow schema changed: key=%q, value=%q, embedding=%q, error=%v", key, value, id, err)
	}
}

func TestPostgresStorageSwitchExcludesExplicitMigrations(t *testing.T) {
	config, _, _ := migrationTestPostgres(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	root := seedMigrationCLI(t)
	gateway, err := newStorageGateway(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gateway.Close)
	sqlite := storage.Config{Backend: storage.SQLite}
	const busy = "another FrostAgent process is switching or migrating the database"
	assertSelection := func(want storage.Config) {
		t.Helper()
		if got, err := storage.LoadBootstrapConfig(ctx, root); err != nil || got != want {
			t.Fatalf("unexpected persisted storage selection: backend=%q, error=%v", got.Backend, err)
		}
	}

	atPrepare := make(chan struct{})
	finishSwitch := make(chan struct{})
	gateway.prepare = func(*instance.Manager) error {
		close(atPrepare)
		select {
		case <-finishSwitch:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	switchDone := make(chan error, 1)
	go func() { switchDone <- gateway.switchTo(ctx, config) }()
	select {
	case <-atPrepare:
	case err := <-switchDone:
		t.Fatalf("storage switch stopped before prepare: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	assertSelection(sqlite)
	if out, err := runTestMigration(t, root, false, "", "migrate", "down", "--to", "22", "--yes"); err == nil || !strings.Contains(err.Error(), busy) || strings.Contains(out, "SQLite backup:") {
		t.Fatalf("rollback during switch: output=%q, error=%v", out, err)
	}
	if err := storage.ApplyPendingMigrations(ctx, root, sqlite, storage.MigrationOptions{
		BeforeChange: func(storage.MigrationState) error {
			t.Error("apply reached BeforeChange during a storage switch")
			return errors.New("unexpected callback")
		},
	}); err == nil || !strings.Contains(err.Error(), busy) {
		t.Fatalf("apply during switch: %v", err)
	}
	assertCLIBackups(t, root, "*", 0)
	assertCLIStoredToken(t, filepath.Join(root, "frostagent.db"), storage.SchemaVersion, "CONTROL_TOKEN")
	close(finishSwitch)
	if err := <-switchDone; err != nil {
		t.Fatal(err)
	}
	assertSelection(config)

	// The live PostgreSQL manager owns its writer lease. An explicit SQLite
	// migration can reach BeforeChange and hold the shared selection lease.
	gateway.prepare = nil
	old, _, generation := gateway.snapshot()
	atBeforeChange := make(chan struct{})
	finishMigration := make(chan struct{})
	cancelMigration := errors.New("cancel test migration after checking contention")
	migrationDone := make(chan error, 1)
	go func() {
		migrationDone <- storage.RollbackMigrations(ctx, root, sqlite, 22, storage.MigrationOptions{
			BeforeChange: func(storage.MigrationState) error {
				close(atBeforeChange)
				select {
				case <-finishMigration:
					return cancelMigration
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		})
	}()
	select {
	case <-atBeforeChange:
	case err := <-migrationDone:
		t.Fatalf("explicit migration stopped before BeforeChange: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := gateway.switchTo(ctx, sqlite); err == nil || !strings.Contains(err.Error(), busy) {
		t.Fatalf("storage switch during migration: %v", err)
	}
	if err := gateway.bootstrap.Save(ctx, sqlite); err == nil || !strings.Contains(err.Error(), busy) {
		t.Fatalf("standalone selection save during migration: %v", err)
	}
	if current, selected, newGeneration := gateway.snapshot(); current != old || selected != config || newGeneration != generation {
		t.Fatal("rejected switch replaced the live manager or storage selection")
	}
	if _, err := old.Create("Live manager during migration"); err != nil {
		t.Fatalf("rejected switch closed the previous manager: %v", err)
	}
	assertSelection(config)
	close(finishMigration)
	if err := <-migrationDone; !errors.Is(err, cancelMigration) {
		t.Fatalf("result of paused migration: %v", err)
	}
	assertCLIBackups(t, root, "*", 0)
	assertCLIStoredToken(t, filepath.Join(root, "frostagent.db"), storage.SchemaVersion, "CONTROL_TOKEN")
}

func migrationTestPostgres(t *testing.T) (storage.Config, *sql.DB, string) {
	t.Helper()
	base := os.Getenv("FROSTAGENT_TEST_POSTGRES_DSN")
	if base == "" {
		t.Skip("FROSTAGENT_TEST_POSTGRES_DSN is unset")
	}
	dsn, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	schema := fmt.Sprintf("fa_migrate_cli_%d", time.Now().UnixNano())
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE`); err != nil {
			t.Error(err)
		}
	})
	query := dsn.Query()
	query.Set("search_path", schema)
	dsn.RawQuery = query.Encode()
	return storage.Config{Backend: storage.Postgres, DSN: dsn.String()}, admin, schema
}

func seedMigrationCLI(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	db, err := storage.Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	_, insertErr := db.SQL.Exec(`INSERT INTO settings (scope, instance_id, key, value) VALUES ('global','','CONTROL_TOKEN','synthetic-cli-token')`)
	if err := errors.Join(insertErr, db.Close()); err != nil {
		t.Fatal(err)
	}
	if err := storage.RollbackMigrations(ctx, root, storage.Config{Backend: storage.SQLite}, 22); err != nil {
		t.Fatal(err)
	}
	return root
}

func runTestMigration(t *testing.T, dataDir string, interactive bool, input string, args ...string) (string, error) {
	t.Helper()
	opts, err := parseAppArgs(args, func(string) string { return dataDir }, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	err = runMigrationCommand(context.Background(), opts, strings.NewReader(input), interactive, &output)
	return output.String(), err
}

func assertCLIBackups(t *testing.T, root, version string, want int) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(root, "frostagent.db.bak-v"+version+"-*"))
	if err != nil || len(paths) != want {
		t.Fatalf("found %d backups for v%s, want %d: %v", len(paths), version, want, err)
	}
	return paths
}

func assertCLIStoredToken(t *testing.T, path string, version int, key string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var current, floor int
	wantFloor := min(version, 23) // Schema v24 is an additive migration.
	if err := db.QueryRow(`SELECT version,min_compatible_version FROM schema_meta WHERE id=1`).Scan(&current, &floor); err != nil || current != version || floor != wantFloor {
		t.Fatalf("database version = %d, floor = %d, error = %v", current, floor, err)
	}
	var storedKey, value string
	if err := db.QueryRow(`SELECT key,value FROM settings WHERE scope='global' AND instance_id='' AND key=?`, key).Scan(&storedKey, &value); err != nil || storedKey != key || value != "synthetic-cli-token" {
		t.Fatalf("database token key = %q, want %q, error = %v", storedKey, key, err)
	}
}
