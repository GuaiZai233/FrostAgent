package storage

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

// v1BaselineVersion is the v1 relational baseline. Removal of these inactive
// legacy values was explicitly approved without archival. Active provider data
// was migrated by v11; never copy the stale provider archives back over the
// active catalog.
const v1BaselineVersion = 22

var v1RetiredTables = []string{"models", "model_endpoints", "model_secrets", "endpoint_ids"}

func (d *DB) applyV1Cleanup(ctx context.Context, tx *sql.Tx) error {
	if err := d.validateV1Cleanup(ctx, tx); err != nil {
		return err
	}
	// Use the same schema as the dependency scan, never another search_path
	// entry if the active schema no longer has the retired table.
	schema := "main"
	if d.Backend == Postgres {
		if err := tx.QueryRowContext(ctx, `SELECT pg_catalog.quote_ident(current_schema())`).Scan(&schema); err != nil {
			return fmt.Errorf("locate v1 cleanup schema: %w", err)
		}
	}
	for _, table := range v1RetiredTables {
		if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS `+schema+`.`+table); err != nil {
			return fmt.Errorf("drop retired table %s: %w", table, err)
		}
	}
	for _, column := range []struct{ table, name string }{
		{"dialogues", "scene"}, {"dialogues", "relation"}, {"memory_entries", "visibility"},
	} {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE `+schema+`.`+column.table+` DROP COLUMN `+column.name); err != nil {
			return fmt.Errorf("drop retired column %s.%s: %w", column.table, column.name, err)
		}
	}
	return nil
}

func (d *DB) validateV1Cleanup(ctx context.Context, q schemaReader) error {
	tables, err := d.schemaTables(ctx, q)
	if err != nil {
		return err
	}
	for _, table := range tables {
		if slices.Contains(v1RetiredTables, table) {
			continue
		}
		keys, err := d.tableForeignKeys(ctx, q, table)
		if err != nil {
			return err
		}
		for _, key := range keys {
			if slices.Contains(v1RetiredTables, key.parent) {
				return fmt.Errorf("v1 cleanup cannot remove %s: unknown dependent table %s", key.parent, table)
			}
		}
	}
	return nil
}

// Derive fresh v1 definitions without mutating the released v7 migration source
// or ever creating obsolete columns. Subsequent additive migrations retain the
// same column order as upgraded databases.
func cleanV1Statement(statement string) string {
	if strings.HasPrefix(statement, "CREATE TABLE dialogues (") {
		statement = strings.Replace(statement, "scene TEXT NOT NULL DEFAULT '',", "", 1)
		statement = strings.Replace(statement, "relation TEXT NOT NULL DEFAULT '',", "", 1)
	}
	if strings.HasPrefix(statement, "CREATE TABLE memory_entries (") {
		statement = strings.Replace(statement, "visibility TEXT NOT NULL DEFAULT '',", "", 1)
	}
	return statement
}

func legacyCoreColumns() map[string]string {
	columns := make(map[string]string, len(compatibleCoreColumns))
	for table, layout := range compatibleCoreColumns {
		columns[table] = layout
	}
	columns["dialogues"] = "instance_id=text position=integer id=text scene=text relation=text user_text=text preferred=text"
	columns["memory_entries"] = strings.Replace(columns["memory_entries"], "source=text ", "source=text visibility=text ", 1)
	delete(columns, "module_payloads")
	return columns
}
