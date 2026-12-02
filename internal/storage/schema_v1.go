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

// ModulePayloadSchemaVersion is the first schema whose complete instance ZIPs include module payloads.
const ModulePayloadSchemaVersion = v1BaselineVersion

// In dependency order, with the column layouts from the released v7 schema.
var v1RetiredTables = []struct{ name, columns string }{
	{"models", "instance_id=text id=text display_name=text endpoint_id=text upstream_model=text enabled=integer capabilities=text position=integer"},
	{"model_endpoints", "instance_id=text id=text display_name=text base_url=text api_key_source=text api_key_ref=text enabled=integer position=integer"},
	{"model_secrets", "instance_id=text ref=text secret=text"},
	{"endpoint_ids", "id=text instance_id=text"},
}

func (d *DB) applyV1Cleanup(ctx context.Context, tx *sql.Tx) error {
	schema := "main"
	if d.Backend == Postgres {
		if err := tx.QueryRowContext(ctx, `SELECT pg_catalog.quote_ident(n.nspname)
			FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			WHERE c.oid = pg_catalog.to_regclass('schema_meta')`).Scan(&schema); err != nil {
			return fmt.Errorf("locate v1 cleanup schema: %w", err)
		}
		// Use the metadata schema for the catalog scan and for creation of the
		// module tables later in this transaction. Restore the caller's path on exit.
		if _, err := tx.ExecContext(ctx, `SELECT pg_catalog.set_config('search_path', $1, true)`, schema); err != nil {
			return fmt.Errorf("set v1 cleanup schema: %w", err)
		}
	}
	present, err := d.validateV1Cleanup(ctx, tx, schema)
	if err != nil {
		return err
	}
	for _, table := range v1RetiredTables {
		if present[table.name] {
			if _, err := tx.ExecContext(ctx, `DROP TABLE `+schema+`.`+table.name); err != nil {
				return fmt.Errorf("drop retired table %s: %w", table.name, err)
			}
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

func (d *DB) validateV1Cleanup(ctx context.Context, tx *sql.Tx, schema string) (map[string]bool, error) {
	tables, err := d.schemaTables(ctx, tx)
	if err != nil {
		return nil, err
	}
	retired := make(map[string]bool, len(v1RetiredTables))
	for _, table := range v1RetiredTables {
		if !slices.ContainsFunc(tables, func(name string) bool {
			return name == table.name || (d.Backend == SQLite && strings.EqualFold(name, table.name))
		}) {
			continue
		}
		if err := d.validateV1RetiredTable(ctx, tx, schema, table.name, table.columns); err != nil {
			return nil, err
		}
		retired[table.name] = true
	}
	for _, table := range tables {
		if retired[table] || (d.Backend == SQLite && retired[strings.ToLower(table)]) {
			continue
		}
		lookup := table
		if d.Backend == Postgres {
			lookup = schema + `."` + strings.ReplaceAll(table, `"`, `""`) + `"`
		}
		keys, err := d.tableForeignKeys(ctx, tx, lookup)
		if err != nil {
			return nil, err
		}
		for _, key := range keys {
			if retired[key.parent] {
				return nil, fmt.Errorf("v1 cleanup cannot remove %s: unknown dependent table %s", key.parent, table)
			}
		}
	}
	return retired, nil
}

func (d *DB) validateV1RetiredTable(ctx context.Context, tx *sql.Tx, schema, table, expected string) error {
	qualified := schema + `.` + table
	var columns []schemaColumn
	if d.Backend == Postgres {
		// Prevent concurrent DDL from swapping the verified relation before DROP.
		if _, err := tx.ExecContext(ctx, `LOCK TABLE ONLY `+qualified+` IN ACCESS EXCLUSIVE MODE`); err != nil {
			return err
		}
		var ordinary bool
		if err := tx.QueryRowContext(ctx, `SELECT relkind = 'r' AND NOT relispartition
			FROM pg_catalog.pg_class WHERE oid = pg_catalog.to_regclass($1)`, qualified).Scan(&ordinary); err != nil {
			return err
		}
		if !ordinary {
			return fmt.Errorf("table %s is not an ordinary retired table", qualified)
		}
		var err error
		columns, err = d.tableColumns(ctx, tx, qualified)
		if err != nil {
			return err
		}
	} else {
		// table_xinfo includes generated and hidden columns omitted by table_info.
		rows, err := tx.QueryContext(ctx, `SELECT name,lower(type) FROM pragma_table_xinfo(?, 'main')`, table)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var column schemaColumn
			if err := rows.Scan(&column.name, &column.kind); err != nil {
				return err
			}
			columns = append(columns, column)
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	return matchColumnLayout(qualified, columns, expected)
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
