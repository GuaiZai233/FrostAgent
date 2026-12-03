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

// In dependency order. These signatures describe the immutable CREATE TABLE
// statements in schemaStatements, which the historical migration tests execute.
type v1RetiredTable struct {
	name, columns, primary, emptyTextDefault string
}

var v1RetiredTables = []v1RetiredTable{
	{"models", "instance_id=text id=text display_name=text endpoint_id=text upstream_model=text enabled=integer capabilities=text position=integer", "instance_id,id", ""},
	{"model_endpoints", "instance_id=text id=text display_name=text base_url=text api_key_source=text api_key_ref=text enabled=integer position=integer", "instance_id,id", "api_key_ref"},
	{"model_secrets", "instance_id=text ref=text secret=text", "instance_id,ref", ""},
	{"endpoint_ids", "id=text instance_id=text", "id", ""},
}

var v1RetiredColumns = []struct{ table, name string }{
	{"dialogues", "scene"}, {"dialogues", "relation"}, {"memory_entries", "visibility"},
}

func (d *DB) applyV1Cleanup(ctx context.Context, tx *sql.Tx) error {
	schema := "main"
	applicationSchema := "main"
	if d.Backend == Postgres {
		name, err := postgresApplicationSchemaName(ctx, tx)
		if err != nil {
			return fmt.Errorf("locate v1 cleanup schema: %w", err)
		}
		applicationSchema = name
		schema = quoteSchemaIdentifier(name)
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
	if d.Backend == Postgres {
		if err := validateV1CleanupInheritance(ctx, tx, schema, present); err != nil {
			return err
		}
		if err := validateV1CleanupColumnConstraints(ctx, tx, applicationSchema); err != nil {
			return err
		}
	}
	for _, table := range v1RetiredTables {
		if present[table.name] {
			if _, err := tx.ExecContext(ctx, `DROP TABLE `+schema+`.`+table.name); err != nil {
				return fmt.Errorf("drop retired table %s: %w", table.name, err)
			}
		}
	}
	for _, column := range v1RetiredColumns {
		if _, err := tx.ExecContext(ctx, `ALTER TABLE `+schema+`.`+column.table+` DROP COLUMN `+column.name); err != nil {
			return fmt.Errorf("drop retired column %s.%s: %w", column.table, column.name, err)
		}
	}
	return nil
}

func (d *DB) validateV1Cleanup(ctx context.Context, tx *sql.Tx, schema string) (map[string]bool, error) {
	tables, err := d.schemaTables(ctx, tx, "")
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
		if err := d.validateV1RetiredTable(ctx, tx, schema, table); err != nil {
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
			lookup = schema + "." + quoteSchemaIdentifier(table)
		}
		keys, err := d.tableForeignKeys(ctx, tx, lookup, "")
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

func (d *DB) validateV1RetiredTable(ctx context.Context, tx *sql.Tx, schema string, table v1RetiredTable) error {
	lookup := table.name
	var columns []schemaColumn
	var err error
	if d.Backend == Postgres {
		lookup = schema + "." + table.name
		// Prevent concurrent DDL from swapping the verified relation before DROP.
		if _, err := tx.ExecContext(ctx, `LOCK TABLE ONLY `+lookup+` IN ACCESS EXCLUSIVE MODE`); err != nil {
			return err
		}
		var ordinary bool
		if err := tx.QueryRowContext(ctx, `SELECT relkind = 'r' AND relpersistence = 'p' AND NOT relispartition
			FROM pg_catalog.pg_class WHERE oid = pg_catalog.to_regclass($1)`, lookup).Scan(&ordinary); err != nil {
			return err
		}
		if !ordinary {
			return fmt.Errorf("table %s is not an ordinary retired table", lookup)
		}
		columns, err = d.tableColumns(ctx, tx, lookup)
	} else {
		// table_xinfo includes generated and hidden columns omitted by table_info.
		columns, err = readSchemaColumns(ctx, tx, `SELECT name,lower(type),"notnull",pk,dflt_value,
			CASE WHEN hidden = 0 THEN '' ELSE 'hidden' END,'' FROM pragma_table_xinfo(?, 'main') ORDER BY cid`, lookup)
	}
	if err != nil {
		return err
	}
	if err := matchColumnLayout(lookup, columns, table.columns); err != nil {
		return err
	}
	primary := strings.Split(table.primary, ",")
	for _, column := range columns {
		position := slices.Index(primary, column.name) + 1
		notNull := !(d.Backend == SQLite && table.name == "endpoint_ids" && column.name == "id")
		if column.primary != position || column.notNull != notNull {
			return fmt.Errorf("table %s has an unrecognized historical primary key or nullability", lookup)
		}
		if column.generated != "" || column.identity != "" {
			return fmt.Errorf("table %s has unrecognized generated or identity columns", lookup)
		}
		expectedDefault := sql.NullString{}
		if column.name == table.emptyTextDefault {
			expectedDefault = sql.NullString{String: "''", Valid: true}
			if d.Backend == Postgres {
				expectedDefault.String += "::text"
			}
		}
		if column.defaultSQL != expectedDefault {
			return fmt.Errorf("table %s column %s has an unrecognized historical default", lookup, column.name)
		}
	}
	keys := []schemaForeignKey{{"instance_id", "instances", "id", "CASCADE", "NO ACTION"}}
	if table.name == "models" {
		keys = append(keys, schemaForeignKey{"instance_id,endpoint_id", "model_endpoints", "instance_id,id", "NO ACTION", "NO ACTION"})
	}
	return d.validateTableConstraints(ctx, tx, lookup, "", keys, nil)
}

func validateV1CleanupInheritance(ctx context.Context, tx *sql.Tx, schema string, retired map[string]bool) error {
	var targets []string
	for _, column := range v1RetiredColumns {
		qualified := schema + "." + column.table
		if slices.Contains(targets, qualified) {
			continue
		}
		// Keep the checked parents locked through DDL so attaching a child
		// cannot race the catalog check. ONLY avoids locking child relations.
		if _, err := tx.ExecContext(ctx, `LOCK TABLE ONLY `+qualified+` IN ACCESS EXCLUSIVE MODE`); err != nil {
			return err
		}
		targets = append(targets, qualified)
	}
	for table := range retired {
		targets = append(targets, schema+"."+table)
	}
	references, args := postgresRelationReferences(targets)
	var parent, child string
	err := tx.QueryRowContext(ctx, `SELECT i.inhparent::regclass::text,i.inhrelid::regclass::text
		FROM pg_catalog.pg_inherits i WHERE i.inhparent IN (`+references+`) OR i.inhrelid IN (`+references+`)
		ORDER BY i.inhparent,i.inhrelid LIMIT 1`, args...).Scan(&parent, &child)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("v1 cleanup cannot change %s: inherited child table %s", parent, child)
}

func validateV1CleanupColumnConstraints(ctx context.Context, tx *sql.Tx, schema string) error {
	rows, err := tx.QueryContext(ctx, `SELECT c.conname,r.relname,a.attname
		FROM pg_catalog.pg_constraint c
		JOIN pg_catalog.pg_class r ON r.oid=c.conrelid
		JOIN pg_catalog.pg_namespace n ON n.oid=r.relnamespace
		JOIN LATERAL unnest(c.conkey) AS column_key(attnum) ON true
		JOIN pg_catalog.pg_attribute a ON a.attrelid=r.oid AND a.attnum=column_key.attnum
		WHERE n.nspname=$1 AND c.contype='c'
		  AND r.relname IN ('dialogues','memory_entries')
		  AND a.attname IN ('scene','relation','visibility')
		ORDER BY r.relname,c.conname,a.attname`, schema)
	if err != nil {
		return err
	}
	defer rows.Close()
	var constraint, table, column string
	if rows.Next() {
		if err := rows.Scan(&constraint, &table, &column); err != nil {
			return err
		}
		return fmt.Errorf("v1 cleanup cannot drop %s.%s: check constraint %s depends on retired column", table, column, constraint)
	}
	return rows.Err()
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
