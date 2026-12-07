package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"

	migrationguide "github.com/GuaiZai233/FrostAgent/migrations"
)

const migrationHistoryTable = ` (
	version INTEGER PRIMARY KEY, id TEXT NOT NULL UNIQUE, checksum TEXT NOT NULL,
	prev_min_compatible_version INTEGER NOT NULL, applied_at TEXT NOT NULL
)`

type migrationHook func(context.Context, *DB, *sql.Tx) error

// Register implementations here alongside the first manifest that uses a hook.
var migrationHooks = map[string]struct{ Up, Down migrationHook }{
	"check_control_token_extra_env": {
		Up: checkControlTokenExtraEnv,
		// The forward guard only reads settings, so there is nothing to undo.
		Down: func(context.Context, *DB, *sql.Tx) error { return nil },
	},
}

func migrationSequence() (migrationguide.Sequence, error) {
	return migrationguide.Load(migrationguide.FS, v1BaselineVersion, SchemaVersion, func(name string) (bool, bool) {
		hook := migrationHooks[name]
		return hook.Up != nil, hook.Down != nil
	})
}

// LegacySettingAliases returns the current destinations of names retired by
// YAML migrations in this scope, including every source of a merged rename.
func LegacySettingAliases(scope string) (map[string]string, error) {
	sequence, err := migrationSequence()
	if err != nil {
		return nil, err
	}
	return sequence.LegacySettingAliases(scope), nil
}

// MigrationState describes the selected database and the guides known to this build.
// A version of zero denotes an uninitialized database.
type MigrationState struct {
	Backend              Backend
	Version              int
	MinCompatibleVersion int
	BaselineVersion      int
	Applied              []migrationguide.Manifest
	Pending              []migrationguide.Manifest
}

// RollbackPlan selects reversible guides in the order they will be undone.
func (s MigrationState) RollbackPlan(target int) ([]migrationguide.Manifest, error) {
	if target < s.BaselineVersion || target >= s.Version {
		return nil, fmt.Errorf("rollback target must be at least v%d and below current schema v%d", s.BaselineVersion, s.Version)
	}
	if s.Version > SchemaVersion {
		return nil, fmt.Errorf("cannot roll back newer schema v%d with this build", s.Version)
	}
	var plan []migrationguide.Manifest
	for i := len(s.Applied) - 1; i >= 0; i-- {
		manifest := s.Applied[i]
		if manifest.Version <= target {
			break
		}
		if !manifest.Reversible {
			return nil, fmt.Errorf("migration v%d (%s) is irreversible", manifest.Version, manifest.ID)
		}
		plan = append(plan, manifest)
	}
	return plan, nil
}

// MigrationStatus inspects schema metadata and validates the history of known
// migrations without upgrading or creating the database.
func MigrationStatus(ctx context.Context, dataDir string, config Config) (MigrationState, error) {
	config, err := NormalizeConfig(config)
	if err != nil {
		return MigrationState{}, err
	}
	if config.Backend == SQLite {
		exists, err := sqliteDatabaseExists(dataDir)
		if err != nil {
			return MigrationState{}, err
		}
		if !exists {
			return newMigrationState(SQLite, 0, 0)
		}
	}
	db, err := openDatabase(ctx, dataDir, config, true)
	if err != nil {
		return MigrationState{}, err
	}
	defer db.Close()
	return db.migrationStatus(ctx)
}

func (d *DB) migrationStatus(ctx context.Context) (MigrationState, error) {
	tx, err := d.SQL.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return MigrationState{}, err
	}
	defer tx.Rollback()
	if err := d.setMigrationSearchPath(ctx, tx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return newMigrationState(d.Backend, 0, 0)
		}
		return MigrationState{}, err
	}
	columns, err := d.tableColumns(ctx, tx, "schema_meta")
	if err != nil {
		return MigrationState{}, fmt.Errorf("inspect schema metadata: %w", err)
	}
	if len(columns) == 0 {
		return newMigrationState(d.Backend, 0, 0)
	}
	for _, column := range columns {
		if column.name == "min_compatible_version" {
			version, minimum, err := readMigrationVersions(ctx, tx)
			if errors.Is(err, sql.ErrNoRows) {
				return newMigrationState(d.Backend, 0, 0)
			}
			if err != nil {
				return MigrationState{}, err
			}
			return d.migrationStateWithHistory(ctx, tx, version, minimum)
		}
	}
	var version int
	if err := tx.QueryRowContext(ctx, `SELECT version FROM schema_meta WHERE id=1`).Scan(&version); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return newMigrationState(d.Backend, 0, 0)
		}
		return MigrationState{}, fmt.Errorf("read schema version: %w", err)
	}
	if version < 7 {
		return MigrationState{}, fmt.Errorf("database schema version %d predates the v7 SQL baseline", version)
	}
	if version > v1BaselineVersion {
		return MigrationState{}, fmt.Errorf("database schema version %d has no compatibility declaration", version)
	}
	// Old databases lacked the marker. Startup still validates their layout
	// before deriving and persisting the compatibility floor.
	return d.migrationStateWithHistory(ctx, tx, version, 0)
}

func (d *DB) migrationStateWithHistory(ctx context.Context, tx *sql.Tx, version, minimum int) (MigrationState, error) {
	state, err := newMigrationState(d.Backend, version, minimum)
	if err != nil {
		return MigrationState{}, err
	}
	if version >= v1BaselineVersion {
		if err := d.verifyMigrationHistory(ctx, tx, state); err != nil {
			return MigrationState{}, err
		}
	}
	return state, nil
}

func newMigrationState(backend Backend, version, minimum int) (MigrationState, error) {
	sequence, err := migrationSequence()
	if err != nil {
		return MigrationState{}, err
	}
	state := MigrationState{Backend: backend, Version: version, MinCompatibleVersion: minimum, BaselineVersion: v1BaselineVersion}
	for _, manifest := range sequence {
		if manifest.Version <= version {
			state.Applied = append(state.Applied, manifest)
		} else {
			state.Pending = append(state.Pending, manifest)
		}
	}
	return state, nil
}

// MigrationOptions controls reporting and backup for explicit migrations. The
// callbacks run while the selected database connection is open.
type MigrationOptions struct {
	// BeforeChange can reject a plan that changed since it was previewed.
	BeforeChange func(MigrationState) error
	// ReportSQLiteBackup requests a SQLite snapshot before making any changes.
	ReportSQLiteBackup func(path string)
	OnApplied          func(migrationguide.Manifest)
}

// ApplyPendingMigrations initializes a new database or upgrades the selected
// database through all legacy and YAML migrations without starting the server.
func ApplyPendingMigrations(ctx context.Context, dataDir string, config Config, opts MigrationOptions) error {
	config, err := NormalizeConfig(config)
	if err != nil {
		return err
	}
	releaseSelection, err := AcquireSelectionLease(ctx, dataDir)
	if err != nil {
		return err
	}
	defer releaseSelection()
	db, state, existed, err := openMigrationDatabase(ctx, dataDir, config)
	if err != nil {
		return err
	}
	defer db.Close()
	if state.Version >= SchemaVersion {
		if state.MinCompatibleVersion > SupportedSchemaVersion {
			return fmt.Errorf("database requires compatible schema v%d or newer; this build supports v%d", state.MinCompatibleVersion, SupportedSchemaVersion)
		}
		if opts.BeforeChange != nil {
			return opts.BeforeChange(state)
		}
		return nil
	}
	if err := db.beforeMigrationChange(ctx, dataDir, state, existed, opts); err != nil {
		return err
	}
	return db.upgradeSchema(ctx, state, opts.OnApplied)
}

// RollbackMigrations undoes the YAML migrations above targetVersion. The full
// rollback plan and history are checked before the first transaction is written.
func RollbackMigrations(ctx context.Context, dataDir string, config Config, targetVersion int, options ...MigrationOptions) error {
	if targetVersion < v1BaselineVersion || targetVersion >= SchemaVersion {
		return fmt.Errorf("rollback target must be between v%d and v%d", v1BaselineVersion, SchemaVersion-1)
	}
	config, err := NormalizeConfig(config)
	if err != nil {
		return err
	}
	if config.Backend == SQLite {
		exists, err := sqliteDatabaseExists(dataDir)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("no SQLite database to roll back")
		}
	}
	releaseSelection, err := AcquireSelectionLease(ctx, dataDir)
	if err != nil {
		return err
	}
	defer releaseSelection()
	db, state, existed, err := openMigrationDatabase(ctx, dataDir, config)
	if err != nil {
		return err
	}
	defer db.Close()
	plan, err := state.RollbackPlan(targetVersion)
	if err != nil {
		return err
	}
	var opts MigrationOptions
	if len(options) > 0 {
		opts = options[0]
	}
	if err := db.beforeMigrationChange(ctx, dataDir, state, existed, opts); err != nil {
		return err
	}
	for _, manifest := range plan {
		if err := db.rollbackYAMLMigration(ctx, manifest); err != nil {
			return err
		}
		if opts.OnApplied != nil {
			opts.OnApplied(manifest)
		}
	}
	return nil
}

func openMigrationDatabase(ctx context.Context, dataDir string, config Config) (*DB, MigrationState, bool, error) {
	var existed bool
	if config.Backend == SQLite {
		var err error
		existed, err = sqliteDatabaseExists(dataDir)
		if err != nil {
			return nil, MigrationState{}, false, err
		}
	}
	db, err := openDatabase(ctx, dataDir, config, false)
	if err != nil {
		return nil, MigrationState{}, false, err
	}
	state, err := db.migrationStatus(ctx)
	if err != nil {
		db.Close()
		return nil, MigrationState{}, false, err
	}
	return db, state, existed, nil
}

func sqliteDatabaseExists(dataDir string) (bool, error) {
	_, err := os.Stat(sqliteDatabasePath(dataDir))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (d *DB) beforeMigrationChange(ctx context.Context, dataDir string, state MigrationState, existed bool, opts MigrationOptions) error {
	if opts.BeforeChange != nil {
		if err := opts.BeforeChange(state); err != nil {
			return err
		}
	}
	if d.Backend == SQLite && existed && opts.ReportSQLiteBackup != nil {
		file, err := os.CreateTemp(dataDir, fmt.Sprintf("frostagent.db.bak-v%d-%s-*", state.Version, time.Now().UTC().Format("20060102T150405Z")))
		if err != nil {
			return fmt.Errorf("reserve SQLite backup: %w", err)
		}
		path := file.Name()
		if err := file.Close(); err != nil {
			_ = os.Remove(path)
			return fmt.Errorf("close SQLite backup: %w", err)
		}
		// VACUUM INTO creates a consistent standalone snapshot, including data
		// from the WAL. Copying the main database file could miss committed rows.
		if _, err := d.SQL.ExecContext(ctx, `VACUUM main INTO ?`, path); err != nil {
			_ = os.Remove(path)
			return fmt.Errorf("create SQLite backup: %w", err)
		}
		opts.ReportSQLiteBackup(path)
	}
	if d.Backend == SQLite {
		if _, err := d.SQL.ExecContext(ctx, `PRAGMA journal_mode = WAL`); err != nil {
			return fmt.Errorf("configure SQLite: %w", err)
		}
	}
	return nil
}

func readMigrationVersions(ctx context.Context, q schemaReader) (version, minimum int, err error) {
	err = q.QueryRowContext(ctx, `SELECT version, min_compatible_version FROM schema_meta WHERE id=1`).Scan(&version, &minimum)
	if err != nil {
		return 0, 0, fmt.Errorf("read schema metadata: %w", err)
	}
	return version, minimum, validateCompatibility(version, minimum)
}

func (d *DB) setMigrationSearchPath(ctx context.Context, tx *sql.Tx) error {
	if d.Backend != Postgres {
		return nil
	}
	schema, err := postgresApplicationSchemaName(ctx, tx)
	if err != nil {
		return fmt.Errorf("find application schema for migration: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_catalog.set_config('search_path', $1, true)`, quoteSchemaIdentifier(schema)); err != nil {
		return fmt.Errorf("set application schema for migration: %w", err)
	}
	return nil
}

func (d *DB) migrationHistoryName(ctx context.Context, q schemaReader) (string, error) {
	if d.Backend == SQLite {
		return "main.schema_migrations", nil
	}
	schema, err := postgresApplicationSchemaName(ctx, q)
	if err != nil {
		return "", fmt.Errorf("find migration history schema: %w", err)
	}
	return quoteSchemaIdentifier(schema) + ".schema_migrations", nil
}

func (d *DB) applyYAMLMigration(ctx context.Context, manifest migrationguide.Manifest) error {
	return d.runYAMLMigration(ctx, manifest, false)
}

func (d *DB) rollbackYAMLMigration(ctx context.Context, manifest migrationguide.Manifest) error {
	return d.runYAMLMigration(ctx, manifest, true)
}

func (d *DB) runYAMLMigration(ctx context.Context, manifest migrationguide.Manifest, down bool) error {
	if err := d.migrateYAMLTransaction(ctx, manifest, down); err != nil {
		action := "apply"
		if down {
			action = "roll back"
		}
		return fmt.Errorf("%s migration v%d (%s): %w", action, manifest.Version, manifest.ID, err)
	}
	return nil
}

func (d *DB) migrateYAMLTransaction(ctx context.Context, manifest migrationguide.Manifest, down bool) error {
	tx, err := d.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := d.setMigrationSearchPath(ctx, tx); err != nil {
		return err
	}
	version, floor, err := readMigrationVersions(ctx, tx)
	if err != nil {
		return err
	}
	expected, next, nextFloor := manifest.FromVersion, manifest.Version, migrationFloor(manifest, floor)
	if down {
		expected, next = next, expected
	}
	if version != expected {
		return fmt.Errorf("expected schema v%d, found v%d; rerun migration status", expected, version)
	}
	history, err := d.migrationHistoryName(ctx, tx)
	if err != nil {
		return err
	}
	if down {
		nextFloor, err = d.readMigrationHistoryRow(ctx, tx, history, manifest)
		if err != nil {
			return err
		}
		if err := checkMigrationFloor(manifest, nextFloor, floor); err != nil {
			return err
		}
	} else {
		if err := validatePreviousMigrationFloor(manifest, floor); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS `+history+migrationHistoryTable); err != nil {
			return fmt.Errorf("create migration history: %w", err)
		}
	}
	for i := range manifest.Steps {
		if down {
			i = len(manifest.Steps) - 1 - i
		}
		step := manifest.Steps[i]
		if err := d.runMigrationStep(ctx, tx, step, down); err != nil {
			return fmt.Errorf("step %d (%s): %w", i+1, step.Type, err)
		}
	}
	if down {
		_, err = tx.ExecContext(ctx, `DELETE FROM `+history+d.Bind(` WHERE version=?`), version)
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO `+history+d.Bind(` (version, id, checksum, prev_min_compatible_version, applied_at) VALUES (?, ?, ?, ?, ?)`),
			manifest.Version, manifest.ID, manifest.Checksum, floor, time.Now().UTC().Format(time.RFC3339Nano))
	}
	if err != nil {
		return fmt.Errorf("write migration history: %w", err)
	}
	result, err := tx.ExecContext(ctx, d.Bind(`UPDATE schema_meta SET version=?, min_compatible_version=? WHERE id=1 AND version=? AND min_compatible_version=?`),
		next, nextFloor, version, floor)
	if err != nil {
		return fmt.Errorf("update schema metadata: %w", err)
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return fmt.Errorf("schema metadata changed during migration (rows updated: %d, error: %v)", count, err)
	}
	return tx.Commit()
}

func migrationFloor(manifest migrationguide.Manifest, previous int) int {
	if manifest.PreservesCompatibility {
		return previous
	}
	return manifest.Version
}

func (d *DB) verifyMigrationHistory(ctx context.Context, tx *sql.Tx, state MigrationState) error {
	history, err := d.migrationHistoryName(ctx, tx)
	if err != nil {
		return err
	}
	var exists bool
	if d.Backend == Postgres {
		err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_class WHERE oid=pg_catalog.to_regclass($1) AND relkind IN ('r', 'p'))`, history).Scan(&exists)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM main.sqlite_schema WHERE type='table' AND name='schema_migrations')`).Scan(&exists)
	}
	if err != nil {
		return fmt.Errorf("read migration history: %w", err)
	}
	if !exists {
		if len(state.Applied) == 0 {
			return nil
		}
		return fmt.Errorf("read migration history: schema_migrations table is missing for schema v%d", state.Version)
	}
	if state.Version <= SchemaVersion {
		var ahead int
		err := tx.QueryRowContext(ctx, `SELECT version FROM `+history+d.Bind(` WHERE version>? ORDER BY version LIMIT 1`), state.Version).Scan(&ahead)
		if err == nil {
			return fmt.Errorf("migration history v%d is ahead of schema v%d", ahead, state.Version)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read migration history: %w", err)
		}
	}

	version, floor := state.Version, state.MinCompatibleVersion
	for i := len(state.Applied) - 1; i >= 0; i-- {
		manifest := state.Applied[i]
		previous, err := d.readMigrationHistoryRow(ctx, tx, history, manifest)
		if err != nil {
			return err
		}
		// A future migration may have changed the floor. The chain between
		// known migrations can still be checked in that case.
		if version == manifest.Version {
			if err := checkMigrationFloor(manifest, previous, floor); err != nil {
				return err
			}
		}
		version, floor = manifest.FromVersion, previous
	}
	return nil
}

func (d *DB) readMigrationHistoryRow(ctx context.Context, q schemaReader, history string, manifest migrationguide.Manifest) (int, error) {
	var id, checksum string
	var previous int
	err := q.QueryRowContext(ctx, `SELECT id, checksum, prev_min_compatible_version FROM `+history+d.Bind(` WHERE version=?`), manifest.Version).Scan(&id, &checksum, &previous)
	if err != nil {
		return 0, fmt.Errorf("read migration history for v%d: %w", manifest.Version, err)
	}
	if id != manifest.ID || checksum != manifest.Checksum {
		return 0, fmt.Errorf("migration history ID or checksum mismatch for v%d (%s)", manifest.Version, manifest.ID)
	}
	if err := validatePreviousMigrationFloor(manifest, previous); err != nil {
		return 0, err
	}
	return previous, nil
}

func validatePreviousMigrationFloor(manifest migrationguide.Manifest, previous int) error {
	if manifest.FromVersion == v1BaselineVersion && previous != v1BaselineVersion {
		return fmt.Errorf("invalid previous compatibility floor for v%d: got v%d, want v%d", manifest.Version, previous, v1BaselineVersion)
	}
	if err := validateCompatibility(manifest.FromVersion, previous); err != nil {
		return fmt.Errorf("invalid previous compatibility floor for v%d: %w", manifest.Version, err)
	}
	return nil
}

func checkMigrationFloor(manifest migrationguide.Manifest, previous, floor int) error {
	if migrationFloor(manifest, previous) != floor {
		return fmt.Errorf("migration history and compatibility floor disagree for v%d", manifest.Version)
	}
	return nil
}
