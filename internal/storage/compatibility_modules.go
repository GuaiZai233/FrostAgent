package storage

import (
	"context"
	"database/sql"
	"fmt"
)

const endpointMetadataMigration = "provider-endpoint-api-format/v1"
const computerUseMetadataMigration = "computer-use-metadata/v1"

var compatibleComputerUseColumns = map[string]string{
	"computer_use_config":   "instance_id=text config_json=text",
	"computer_use_projects": "instance_id=text id=text metadata_json=text",
	"computer_use_tasks":    "instance_id=text id=text generation=bigint metadata_json=text",
}

var computerUseSchema = []struct{ table, statement string }{
	{"computer_use_config", `CREATE TABLE IF NOT EXISTS computer_use_config (instance_id TEXT PRIMARY KEY REFERENCES instances(id) ON DELETE CASCADE, config_json TEXT NOT NULL)`},
	{"computer_use_projects", `CREATE TABLE IF NOT EXISTS computer_use_projects (instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE, id TEXT NOT NULL, metadata_json TEXT NOT NULL, PRIMARY KEY(instance_id,id))`},
	{"computer_use_tasks", `CREATE TABLE IF NOT EXISTS computer_use_tasks (instance_id TEXT NOT NULL REFERENCES instances(id) ON DELETE CASCADE, id TEXT NOT NULL, generation BIGINT NOT NULL, metadata_json TEXT NOT NULL, PRIMARY KEY(instance_id,id))`},
}

func (d *DB) ensureEndpointMetadataTx(ctx context.Context, tx *sql.Tx) error {
	columns, err := d.tableColumns(ctx, tx, "provider_endpoints")
	if err != nil {
		return err
	}
	found := false
	for _, column := range columns {
		if column.name == "api_format" {
			if column.kind != "text" || !column.notNull {
				return fmt.Errorf("invalid endpoint API format column")
			}
			found = true
		}
	}
	if !found {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE provider_endpoints ADD COLUMN api_format TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	return nil
}

// Module migrations have stable IDs independent of the core schema cursor.
// The v15 compatibility build can install these without renumbering its core.
func (d *DB) ensureCompatibilityModules(ctx context.Context) error {
	tx, err := d.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Resolve module tables on the runtime search path before restricting core
	// migration writes to the application schema.
	missing := make(map[string]bool)
	for _, schema := range computerUseSchema {
		table := schema.table
		columns, err := d.tableColumns(ctx, tx, table)
		if err != nil {
			return err
		}
		exists := len(columns) != 0
		if !exists && d.Backend == Postgres {
			// PostgreSQL also permits tables with zero columns.
			if err := tx.QueryRowContext(ctx, `SELECT pg_catalog.to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil {
				return err
			}
		}
		if !exists {
			missing[table] = true
			continue
		}
		if err := matchColumnLayout(table, columns, compatibleComputerUseColumns[table]); err != nil {
			return err
		}
	}
	if err := d.setMigrationSearchPath(ctx, tx); err != nil {
		return err
	}
	columns, err := d.tableColumns(ctx, tx, "module_migrations")
	if err != nil {
		return err
	}
	if len(columns) > 0 {
		var count int
		if err := tx.QueryRowContext(ctx, d.Bind(`SELECT COUNT(*) FROM module_migrations WHERE id IN (?, ?)`), endpointMetadataMigration, computerUseMetadataMigration).Scan(&count); err != nil {
			return err
		}
		endpointColumns, err := d.tableColumns(ctx, tx, "provider_endpoints")
		if err != nil {
			return err
		}
		formatFound := false
		for _, column := range endpointColumns {
			if column.name == "api_format" && column.kind == "text" && column.notNull {
				formatFound = true
			}
		}
		if count == 2 && formatFound && len(missing) == 0 {
			return tx.Commit()
		}
	}
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS module_migrations (id TEXT PRIMARY KEY)`); err != nil {
		return err
	}
	if err := d.ensureEndpointMetadataTx(ctx, tx); err != nil {
		return err
	}
	for _, schema := range computerUseSchema {
		if !missing[schema.table] {
			continue
		}
		if _, err := tx.ExecContext(ctx, schema.statement); err != nil {
			return err
		}
		if _, err := d.matchColumns(ctx, tx, schema.table, compatibleComputerUseColumns[schema.table]); err != nil {
			return err
		}
	}
	for _, id := range []string{endpointMetadataMigration, computerUseMetadataMigration} {
		if _, err := tx.ExecContext(ctx, d.Bind(`INSERT INTO module_migrations(id) VALUES (?) ON CONFLICT(id) DO NOTHING`), id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
