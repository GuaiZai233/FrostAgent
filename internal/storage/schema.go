package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/logs"
	migrationguide "github.com/GuaiZai233/FrostAgent/migrations"
)

// schemaStatements are the immutable v7 baseline. JSON is retained only for
// fields whose shape is intentionally user-defined, such as MCP transport
// parameters and setting values.
var schemaStatements = []string{
	`CREATE TABLE instances (
		id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE, created_at TEXT NOT NULL,
		enabled INTEGER NOT NULL DEFAULT 0, deleting INTEGER NOT NULL DEFAULT 0,
		error TEXT NOT NULL DEFAULT '', credential_targets_json TEXT NOT NULL DEFAULT '[]'
	)`,
	`CREATE TABLE counters (
		key TEXT PRIMARY KEY, value BIGINT NOT NULL
	)`,
	`CREATE TABLE endpoint_ids (
		id TEXT PRIMARY KEY, instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE
	)`,
	`CREATE TABLE settings (
		scope TEXT NOT NULL, instance_id TEXT NOT NULL, key TEXT NOT NULL,
		value TEXT NOT NULL, PRIMARY KEY (scope, instance_id, key)
	)`,
	`CREATE TABLE model_endpoints (
		instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
		id TEXT NOT NULL, display_name TEXT NOT NULL, base_url TEXT NOT NULL,
		api_key_source TEXT NOT NULL, api_key_ref TEXT NOT NULL DEFAULT '',
		enabled INTEGER NOT NULL, position INTEGER NOT NULL,
		PRIMARY KEY (instance_id, id)
	)`,
	`CREATE TABLE model_secrets (
		instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
		ref TEXT NOT NULL, secret TEXT NOT NULL,
		PRIMARY KEY (instance_id, ref)
	)`,
	`CREATE TABLE models (
		instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
		id TEXT NOT NULL, display_name TEXT NOT NULL, endpoint_id TEXT NOT NULL,
		upstream_model TEXT NOT NULL, enabled INTEGER NOT NULL, capabilities TEXT NOT NULL,
		position INTEGER NOT NULL, PRIMARY KEY (instance_id, id),
		FOREIGN KEY (instance_id, endpoint_id) REFERENCES model_endpoints(instance_id, id)
	)`,
	`CREATE TABLE model_bindings (
		instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
		platform TEXT NOT NULL, group_id TEXT NOT NULL, workload TEXT NOT NULL,
		mode TEXT NOT NULL, model_id TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (instance_id, platform, group_id, workload)
	)`,
	`CREATE TABLE model_revisions (
		instance_id TEXT PRIMARY KEY REFERENCES instances(id) ON DELETE CASCADE,
		revision BIGINT NOT NULL
	)`,
	`CREATE TABLE mcp_servers (
		instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
		id TEXT NOT NULL, name TEXT NOT NULL, enabled INTEGER NOT NULL,
		transport_type TEXT NOT NULL, command TEXT NOT NULL DEFAULT '',
		working_dir TEXT NOT NULL DEFAULT '', url TEXT NOT NULL DEFAULT '',
		args_json TEXT NOT NULL DEFAULT '[]', env_json TEXT NOT NULL DEFAULT '{}',
		headers_json TEXT NOT NULL DEFAULT '{}', position INTEGER NOT NULL,
		PRIMARY KEY (instance_id, id)
	)`,
	`CREATE TABLE mcp_tool_policies (
		instance_id TEXT NOT NULL, server_id TEXT NOT NULL, tool_name TEXT NOT NULL,
		enabled INTEGER NOT NULL, PRIMARY KEY (instance_id, server_id, tool_name),
		FOREIGN KEY (instance_id, server_id) REFERENCES mcp_servers(instance_id, id) ON DELETE CASCADE
	)`,
	`CREATE TABLE dialogues (
		instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
		position INTEGER NOT NULL, id TEXT NOT NULL DEFAULT '', scene TEXT NOT NULL DEFAULT '',
		relation TEXT NOT NULL DEFAULT '', user_text TEXT NOT NULL DEFAULT '', preferred TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (instance_id, position)
	)`,
	`CREATE TABLE memory_entries (
		instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
		scope_type TEXT NOT NULL, platform TEXT NOT NULL DEFAULT '', group_id TEXT NOT NULL DEFAULT '',
		id TEXT NOT NULL, owner TEXT NOT NULL, owner_type TEXT NOT NULL DEFAULT '',
		content TEXT NOT NULL, summary TEXT NOT NULL DEFAULT '', evidence TEXT NOT NULL DEFAULT '',
		source_message_id TEXT NOT NULL DEFAULT '', source_sender_id TEXT NOT NULL DEFAULT '',
		source TEXT NOT NULL, visibility TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL, updated_at TEXT NOT NULL, access_count INTEGER NOT NULL DEFAULT 0,
		merged_from_json TEXT NOT NULL DEFAULT '[]',
		PRIMARY KEY (instance_id, scope_type, platform, group_id, id)
	)`,
	`CREATE TABLE memory_tags (
		instance_id TEXT NOT NULL, scope_type TEXT NOT NULL, platform TEXT NOT NULL,
		group_id TEXT NOT NULL, memory_id TEXT NOT NULL, tag TEXT NOT NULL,
		PRIMARY KEY (instance_id, scope_type, platform, group_id, memory_id, tag),
		FOREIGN KEY (instance_id, scope_type, platform, group_id, memory_id)
			REFERENCES memory_entries(instance_id, scope_type, platform, group_id, id) ON DELETE CASCADE
	)`,
	`CREATE INDEX memory_owner_idx ON memory_entries(instance_id, scope_type, platform, group_id, owner)`,
	`CREATE INDEX memory_updated_idx ON memory_entries(instance_id, updated_at)`,
	`CREATE TABLE memory_merge_archives (
		instance_id TEXT NOT NULL, scope_type TEXT NOT NULL, platform TEXT NOT NULL,
		group_id TEXT NOT NULL, merged_id TEXT NOT NULL, owner TEXT NOT NULL,
		merged_at TEXT NOT NULL, sources_json TEXT NOT NULL,
		PRIMARY KEY (instance_id, scope_type, platform, group_id, merged_id),
		FOREIGN KEY (instance_id) REFERENCES instances(id) ON DELETE CASCADE
	)`,
	`CREATE TABLE group_profiles (
		instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
		platform TEXT NOT NULL, group_id TEXT NOT NULL, group_name TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL, PRIMARY KEY (instance_id, platform, group_id)
	)`,
	`CREATE TABLE group_members (
		instance_id TEXT NOT NULL, platform TEXT NOT NULL, group_id TEXT NOT NULL,
		user_id TEXT NOT NULL, nickname TEXT NOT NULL DEFAULT '', card TEXT NOT NULL DEFAULT '',
		role TEXT NOT NULL DEFAULT '', preferred_name TEXT NOT NULL DEFAULT '',
		aliases_json TEXT NOT NULL DEFAULT '[]', source TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL, updated_at TEXT NOT NULL, last_spoke_at TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (instance_id, platform, group_id, user_id),
		FOREIGN KEY (instance_id, platform, group_id)
			REFERENCES group_profiles(instance_id, platform, group_id) ON DELETE CASCADE
	)`,
	`CREATE TABLE memory_catalogs (
		instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
		scope_type TEXT NOT NULL, platform TEXT NOT NULL DEFAULT '', group_id TEXT NOT NULL DEFAULT '',
		owner TEXT NOT NULL, catalog_json TEXT NOT NULL,
		PRIMARY KEY (instance_id, scope_type, platform, group_id, owner)
	)`,
	`CREATE TABLE group_summaries (
		instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
		platform TEXT NOT NULL, group_id TEXT NOT NULL, summary TEXT NOT NULL,
		generation BIGINT NOT NULL, created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
		PRIMARY KEY (instance_id, platform, group_id)
	)`,
	`CREATE TABLE sticker_entries (
		instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
		id TEXT NOT NULL, file_name TEXT NOT NULL, description TEXT NOT NULL DEFAULT '',
		weight INTEGER NOT NULL, status TEXT NOT NULL, model_suspected INTEGER NOT NULL,
		manual_blocked INTEGER NOT NULL, created_at BIGINT NOT NULL, updated_at BIGINT NOT NULL,
		position INTEGER NOT NULL,
		PRIMARY KEY (instance_id, id)
	)`,
	`CREATE TABLE sticker_keywords (
		instance_id TEXT NOT NULL, sticker_id TEXT NOT NULL, position INTEGER NOT NULL,
		keyword TEXT NOT NULL, PRIMARY KEY (instance_id, sticker_id, position),
		FOREIGN KEY (instance_id, sticker_id) REFERENCES sticker_entries(instance_id, id) ON DELETE CASCADE
	)`,
	`CREATE TABLE access_records (
		principal_key TEXT PRIMARY KEY, platform TEXT NOT NULL, user_id TEXT NOT NULL,
		state TEXT NOT NULL, reason TEXT NOT NULL DEFAULT '', locked_at TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL, strike_times_json TEXT NOT NULL DEFAULT '[]',
		last_blocked_hash TEXT NOT NULL DEFAULT '', last_blocked_at TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE TABLE security_audit (
		id TEXT PRIMARY KEY, occurred_at TEXT NOT NULL, platform TEXT NOT NULL,
		user_id TEXT NOT NULL, instance_id TEXT NOT NULL DEFAULT '', session_id TEXT NOT NULL DEFAULT '',
		tool TEXT NOT NULL DEFAULT '', stage TEXT NOT NULL, source TEXT NOT NULL, action TEXT NOT NULL,
		reason TEXT NOT NULL DEFAULT '', content_hash TEXT NOT NULL DEFAULT '', preview TEXT NOT NULL DEFAULT '',
		encoded INTEGER NOT NULL DEFAULT 0, category TEXT NOT NULL DEFAULT '', risk_level TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE TABLE pending_deletions (
		instance_id TEXT PRIMARY KEY REFERENCES instances(id) ON DELETE CASCADE,
		prepared_at TEXT NOT NULL, backup_version INTEGER NOT NULL
	)`,
}

// A migration is applied once in its own transaction. Released entries must
// never be edited; append a new version for every later schema change.
type migration struct {
	version    int
	statements []string
	// Opt in only after proving older writers preserve the new data. The
	// default raises the compatibility floor to this migration's version.
	preservesCompatibility bool
}

var migrations = []migration{
	{version: 8, statements: []string{
		`CREATE INDEX memory_source_message_idx ON memory_entries(instance_id, scope_type, platform, group_id, source_message_id)`,
	}},
	{version: 9, statements: []string{
		`CREATE INDEX security_audit_occurred_idx ON security_audit(occurred_at DESC, id DESC)`,
	}},
	{version: 10, statements: []string{
		`ALTER TABLE memory_entries ADD COLUMN source_media TEXT NOT NULL DEFAULT ''`,
	}},
	{version: 11, statements: providerSchema},
	{version: 12, statements: []string{`ALTER TABLE provider_models ADD COLUMN max_input_tokens INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE memory_entries ADD COLUMN summary_dirty INTEGER NOT NULL DEFAULT 0`}},
	// Development branches previously shared v12 with different schemas.
	{version: 13},
	// Preserve Skills data already created by the development v12 branch.
	{version: 14, statements: []string{`CREATE TABLE IF NOT EXISTS skills (
		instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE,
		name TEXT NOT NULL, enabled INTEGER NOT NULL DEFAULT 0,
		info_json TEXT NOT NULL, body TEXT NOT NULL, package_json TEXT NOT NULL,
		size_bytes INTEGER NOT NULL, PRIMARY KEY (instance_id, name)
	)`}},
	// v15 was used by the Computer Use development branch. Its module tables
	// are preserved when upgrading to the endpoint-format schema.
	{version: 15, preservesCompatibility: true},
	{version: 16},
	{version: 17, statements: chatHistorySchema},
	{version: 18, statements: toolHistorySchema},
	{version: 19, statements: sessionStateSchema},
	{version: 20, statements: sessionImageSchema},
	{version: 21, statements: chatHistoryModelMediaSchema},
	{version: v1BaselineVersion},
}

func (d *DB) initSchema(ctx context.Context) error {
	state, err := d.migrationStatus(ctx)
	if err != nil {
		return err
	}
	return d.upgradeSchema(ctx, state, nil)
}

func (d *DB) upgradeSchema(ctx context.Context, state MigrationState, applied func(migrationguide.Manifest)) error {
	version := state.Version
	if version == 0 {
		return d.createSchema(ctx, state.Pending, applied)
	}
	if err := d.prepareCompatibility(ctx, version); err != nil {
		return err
	}
	if version > SchemaVersion {
		// A newer compatible database is used in place, never migrated back.
		return nil
	}
	for _, step := range migrations {
		if step.version <= version {
			continue
		}
		if step.version != version+1 {
			return fmt.Errorf("missing migration from schema version %d", version)
		}
		if err := d.applyMigration(ctx, step); err != nil {
			return err
		}
		version = step.version
	}
	return d.applyYAMLSequence(ctx, version, state.Pending, applied)
}

func (d *DB) applyYAMLSequence(ctx context.Context, version int, pending []migrationguide.Manifest, applied func(migrationguide.Manifest)) error {
	for _, manifest := range pending {
		applying := fmt.Sprintf("Applying schema migration v%d (%s): %s", manifest.Version, manifest.ID, manifest.Summary)
		logs.General.InfoWithConsoleSummary(logs.SYSTEM, applying, applying)
		if err := d.applyYAMLMigration(ctx, manifest); err != nil {
			return err
		}
		completed := fmt.Sprintf("Applied schema migration v%d (%s)", manifest.Version, manifest.ID)
		logs.General.InfoWithConsoleSummary(logs.SYSTEM, completed, completed)
		if applied != nil {
			applied(manifest)
		}
		version = manifest.Version
	}
	if version != SchemaVersion {
		return fmt.Errorf("missing migration from schema version %d", version)
	}
	return nil
}

func (d *DB) createSchema(ctx context.Context, pending []migrationguide.Manifest, applied func(migrationguide.Manifest)) error {
	if err := d.createV1Baseline(ctx); err != nil {
		return err
	}
	return d.applyYAMLSequence(ctx, v1BaselineVersion, pending, applied)
}

func (d *DB) createV1Baseline(ctx context.Context) error {
	tx, err := d.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := d.setMigrationSearchPath(ctx, tx); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_meta (id INTEGER PRIMARY KEY, version INTEGER NOT NULL)`); err != nil {
		return fmt.Errorf("create schema metadata: %w", err)
	}
	if err := addCompatibilityColumn(ctx, tx); err != nil {
		return err
	}
	for _, statement := range schemaStatements {
		retired := false
		for _, table := range v1RetiredTables {
			if strings.HasPrefix(statement, "CREATE TABLE "+table.name+" (") {
				retired = true
				break
			}
		}
		if retired {
			continue
		}
		statement = cleanV1Statement(statement)
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("create v7 schema: %w", err)
		}
	}
	minimumCompatible := 7
	for _, step := range migrations {
		if !step.preservesCompatibility {
			minimumCompatible = max(minimumCompatible, step.version)
		}
		for _, statement := range step.statements {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("create schema v%d: %w", step.version, err)
			}
		}
		if step.version == 16 {
			if err := d.ensureEndpointMetadataTx(ctx, tx); err != nil {
				return err
			}
		}
		if step.version == 13 {
			if err := d.repairEmbeddingColumns(ctx, tx); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, d.Bind(`INSERT INTO schema_meta(id, version, min_compatible_version) VALUES (1, ?, ?)`), v1BaselineVersion, minimumCompatible); err != nil {
		return fmt.Errorf("write schema version: %w", err)
	}
	if err := createModulePayloads(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) applyMigration(ctx context.Context, step migration) error {
	tx, err := d.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := d.setMigrationSearchPath(ctx, tx); err != nil {
		return err
	}
	var version, minimumCompatible int
	if err := tx.QueryRowContext(ctx, `SELECT version, min_compatible_version FROM schema_meta WHERE id = 1`).Scan(&version, &minimumCompatible); err != nil {
		return fmt.Errorf("read schema version for migration: %w", err)
	}
	if version != step.version-1 {
		return fmt.Errorf("expected schema version %d before migration v%d, got %d", step.version-1, step.version, version)
	}
	if err := validateCompatibility(version, minimumCompatible); err != nil {
		return err
	}
	if step.version == v1BaselineVersion {
		if err := d.applyV1Cleanup(ctx, tx); err != nil {
			return fmt.Errorf("apply schema migration v%d: %w", step.version, err)
		}
	}
	for _, statement := range step.statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("apply schema migration v%d: %w", step.version, err)
		}
	}
	if step.version == 11 {
		if err := d.migrateProviders(ctx, tx); err != nil {
			return err
		}
	}
	if step.version == 16 {
		if err := d.ensureEndpointMetadataTx(ctx, tx); err != nil {
			return err
		}
	}
	if step.version == 13 {
		if err := d.repairEmbeddingColumns(ctx, tx); err != nil {
			return err
		}
	}
	if step.version == v1BaselineVersion {
		if err := createModulePayloads(ctx, tx); err != nil {
			return err
		}
	}
	if !step.preservesCompatibility {
		minimumCompatible = max(minimumCompatible, step.version)
	}
	if _, err := tx.ExecContext(ctx, d.Bind(`UPDATE schema_meta SET version = ?, min_compatible_version = ? WHERE id = 1`), step.version, minimumCompatible); err != nil {
		return fmt.Errorf("advance schema version to %d: %w", step.version, err)
	}
	return tx.Commit()
}
