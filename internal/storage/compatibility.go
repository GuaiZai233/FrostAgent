package storage

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"sort"
	"strings"
)

type schemaReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// Resolve the schema containing the metadata relation the application uses.
// current_schema() can instead name an empty first entry in search_path.
func postgresApplicationSchemaName(ctx context.Context, q schemaReader) (string, error) {
	var name string
	err := q.QueryRowContext(ctx, `SELECT n.nspname
		FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE c.oid = pg_catalog.to_regclass('schema_meta')`).Scan(&name)
	return name, err
}

func quoteSchemaIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func hasCompatibilityColumn(ctx context.Context, q schemaReader) (bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT * FROM schema_meta WHERE 1=0`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return false, err
	}
	for _, name := range columns {
		if name == "min_compatible_version" {
			return true, nil
		}
	}
	return false, rows.Err()
}

func addCompatibilityColumn(ctx context.Context, tx *sql.Tx) error {
	has, err := hasCompatibilityColumn(ctx, tx)
	if err != nil || has {
		return err
	}
	// Zero is deliberately invalid. The real value is written in this same
	// transaction; an insert that omits the marker must not declare compatibility.
	_, err = tx.ExecContext(ctx, `ALTER TABLE schema_meta ADD COLUMN min_compatible_version INTEGER NOT NULL DEFAULT 0`)
	return err
}

func validateCompatibility(version, minimum int) error {
	if minimum < 7 || minimum > version {
		return fmt.Errorf("invalid database compatibility range [%d, %d]", minimum, version)
	}
	return nil
}

func validateSupportedCompatibility(version, minimum, supported int) error {
	if err := validateCompatibility(version, minimum); err != nil {
		return err
	}
	if minimum > supported {
		return fmt.Errorf("database schema version %d requires compatible schema %d or newer; this program supports %d", version, minimum, supported)
	}
	return nil
}

func (d *DB) prepareCompatibility(ctx context.Context, expectedVersion int) error {
	tx, err := d.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRowContext(ctx, `SELECT version FROM schema_meta WHERE id = 1`).Scan(&version); err != nil {
		return err
	}
	if version != expectedVersion {
		return fmt.Errorf("database schema changed during compatibility check; retry startup")
	}
	has, err := hasCompatibilityColumn(ctx, tx)
	if err != nil {
		return err
	}
	minimum := version
	if has {
		if err := tx.QueryRowContext(ctx, `SELECT min_compatible_version FROM schema_meta WHERE id = 1`).Scan(&minimum); err != nil {
			return fmt.Errorf("read database compatibility: %w", err)
		}
	} else if version == 15 || version > SchemaVersion {
		// The only pre-marker future layout we know is Computer Use v15.
		// Do not guess compatibility from a version number or missing marker.
		if version != 15 {
			return fmt.Errorf("database schema version %d is newer than supported version %d and has no compatibility declaration", version, SchemaVersion)
		}
		if err := d.validateLegacyComputerUse(ctx, tx); err != nil {
			return fmt.Errorf("unrecognized legacy v15 database: %w", err)
		}
		minimum = 14
	}
	if err := validateSupportedCompatibility(version, minimum, SupportedSchemaVersion); err != nil {
		return err
	}
	if version > SchemaVersion {
		if err := d.validateFutureLayout(ctx, tx); err != nil {
			return fmt.Errorf("database compatibility declaration cannot be used by this program: %w", err)
		}
	}
	if !has {
		if err := addCompatibilityColumn(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, d.Bind(`UPDATE schema_meta SET min_compatible_version = ? WHERE id = 1`), minimum); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RequireNativeSchema protects operations that claim to encompass an entire
// instance, including verified native plugin storage/resource metadata and
// catalog-backed generated physical tables. Opaque module payload records are
// understood structurally even when their formats are unknown. Arbitrary or
// modified SQL extension tables remain outside this contract.
func (d *DB) RequireNativeSchema(ctx context.Context, operation string) error {
	return d.requireNativeSchemaMode(ctx, d.SQL, operation, true)
}

// RequireNativeSchemaForDeletion recognizes only verified native plugin storage
// metadata and catalog-backed generated physical tables.
func (d *DB) RequireNativeSchemaForDeletion(ctx context.Context, operation string) error {
	return d.requireNativeSchemaMode(ctx, d.SQL, operation, true)
}

func (d *DB) requireNativeSchema(ctx context.Context, q schemaReader, operation string) error {
	return d.requireNativeSchemaMode(ctx, q, operation, false)
}

func (d *DB) requireDeletionSchema(ctx context.Context, q schemaReader, operation string) error {
	return d.requireNativeSchemaMode(ctx, q, operation, true)
}

func (d *DB) requireNativeSchemaMode(ctx context.Context, q schemaReader, operation string, allowPluginStorage bool) error {
	var version, minimum int
	if err := q.QueryRowContext(ctx, `SELECT version,min_compatible_version FROM schema_meta WHERE id = 1`).Scan(&version, &minimum); err != nil {
		return err
	}
	if err := validateCompatibility(version, minimum); err != nil {
		return err
	}
	if minimum > SupportedSchemaVersion {
		return fmt.Errorf("%s requires compatible schema %d; this program supports %d", operation, minimum, SupportedSchemaVersion)
	}
	var schema string
	if d.Backend == Postgres {
		var err error
		schema, err = postgresApplicationSchemaName(ctx, q)
		if err != nil {
			return err
		}
	}
	includeScheduled := version >= scheduledTasksSchemaVersion
	if err := d.validateCompatibleLayout(ctx, q, schema, includeScheduled); err != nil {
		return fmt.Errorf("%s cannot preserve the database layout: %w", operation, err)
	}
	if d.Backend == Postgres {
		// Names from the app catalog must not identify different writer
		// relations on the search path when a complete operation skips them.
		var shadowed string
		err := q.QueryRowContext(ctx, `SELECT c.relname
			FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
			WHERE n.nspname=$1 AND c.relname=ANY($2) AND c.relkind IN ('r','p')
			AND c.oid<>pg_catalog.to_regclass(pg_catalog.quote_ident(c.relname))
			ORDER BY c.relname LIMIT 1`, schema, postgresManagedTables(includeScheduled)).Scan(&shadowed)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if err == nil {
			return fmt.Errorf("%s cannot preserve application table %s shadowed on the search path", operation, shadowed)
		}
		// Ordinary operations can preserve independent external modules in
		// place. Complete export/deletion cannot account for their lifecycle.
		var external string
		err = q.QueryRowContext(ctx, `SELECT pg_catalog.format('%I.%I',n.nspname,c.relname)
			FROM pg_catalog.pg_constraint f JOIN pg_catalog.pg_class c ON c.oid=f.conrelid
			JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
			WHERE f.contype='f' AND f.confrelid=pg_catalog.to_regclass('instances')
			AND n.nspname<>$1 ORDER BY n.nspname,c.relname LIMIT 1`, schema).Scan(&external)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if err == nil {
			return fmt.Errorf("%s cannot preserve external module table %s", operation, external)
		}
	}
	tables, err := d.schemaTables(ctx, q, schema)
	if err != nil {
		return err
	}
	var pluginStorageAllowed map[string]bool
	if allowPluginStorage {
		pluginStorageAllowed, err = d.verifiedPluginStorageTables(ctx, q, schema, tables)
		if err != nil {
			return fmt.Errorf("%s cannot verify plugin storage tables: %w", operation, err)
		}
	}
	for _, table := range tables {
		_, core := compatibleCoreColumns[table]
		_, scheduled := compatibleScheduledTaskColumns[table]
		if core || (includeScheduled && scheduled) {
			continue
		}
		if allowPluginStorage && pluginStorageAllowed[table] {
			continue
		}
		switch table {
		case "schema_meta", "storage_selection", "memory_embeddings", "memory_embedding_scopes", "module_migrations", "schema_migrations":
			continue
		case "computer_use_config", "computer_use_projects", "computer_use_tasks":
			if _, err := d.matchColumns(ctx, q, table, compatibleComputerUseColumns[table]); err != nil {
				return err
			}
			continue
		}
		var count int
		quoted := quoteSchemaIdentifier(table)
		if d.Backend == Postgres {
			quoted = quoteSchemaIdentifier(schema) + "." + quoted
		}
		if err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+quoted).Scan(&count); err != nil {
			return err
		}
		if count > 0 {
			return fmt.Errorf("%s cannot preserve unknown module table %q; use a program supporting that module", operation, table)
		}
	}
	return nil
}

// These are the columns owned by the current writer, not an exhaustive description
// of future databases. Extra columns are unsafe while some stores replace rows.
// Updating this contract requires auditing the reader AND writer paths.
var compatibleCoreColumns = map[string]string{
	"module_payloads":       "instance_id=text module_id=text record_id=text format_version=integer payload_base64=text sha256=text requires_rebind=integer",
	"session_images":        "instance_id=text key=text content_type=text size=bigint data=text created_at=bigint last_used_at=bigint",
	"session_states":        "instance_id=text session_id=text revision=bigint payload=text",
	"tool_history":          "instance_id=text ref_id=text platform=text message_type=text target_id=text source_message_id=text occurred_at=bigint record_json=text",
	"chat_history":          "instance_id=text id=text platform=text message_type=text target_id=text message_id=text sender_id=text sender_name=text role=text content=text search_text=text reply_to=text occurred_at=bigint delivery_status=text model=text image_description=text",
	"access_records":        "principal_key=text platform=text user_id=text state=text reason=text locked_at=text updated_at=text strike_times_json=text last_blocked_hash=text last_blocked_at=text",
	"counters":              "key=text value=bigint",
	"dialogues":             "instance_id=text position=integer id=text user_text=text preferred=text",
	"group_members":         "instance_id=text platform=text group_id=text user_id=text nickname=text card=text role=text preferred_name=text aliases_json=text source=text created_at=text updated_at=text last_spoke_at=text",
	"group_profiles":        "instance_id=text platform=text group_id=text group_name=text updated_at=text",
	"group_summaries":       "instance_id=text platform=text group_id=text summary=text generation=bigint created_at=text updated_at=text",
	"instances":             "id=text name=text created_at=text enabled=integer deleting=integer error=text credential_targets_json=text",
	"mcp_servers":           "instance_id=text id=text name=text enabled=integer transport_type=text command=text working_dir=text url=text args_json=text env_json=text headers_json=text position=integer",
	"mcp_tool_policies":     "instance_id=text server_id=text tool_name=text enabled=integer",
	"memory_catalogs":       "instance_id=text scope_type=text platform=text group_id=text owner=text catalog_json=text",
	"memory_entries":        "instance_id=text scope_type=text platform=text group_id=text id=text owner=text owner_type=text content=text summary=text evidence=text source_message_id=text source_sender_id=text source=text created_at=text updated_at=text access_count=integer merged_from_json=text source_media=text summary_dirty=integer",
	"memory_merge_archives": "instance_id=text scope_type=text platform=text group_id=text merged_id=text owner=text merged_at=text sources_json=text",
	"memory_tags":           "instance_id=text scope_type=text platform=text group_id=text memory_id=text tag=text",
	"model_bindings":        "instance_id=text platform=text group_id=text workload=text mode=text model_id=text",
	"model_revisions":       "instance_id=text revision=bigint",
	"pending_deletions":     "instance_id=text prepared_at=text backup_version=integer",
	"provider_endpoints":    "id=text display_name=text base_url=text api_key_source=text api_key_ref=text enabled=integer position=integer api_format=text",
	"provider_models":       "id=text display_name=text endpoint_id=text upstream_model=text enabled=integer capabilities=text position=integer max_input_tokens=integer",
	"provider_revision":     "id=integer revision=bigint",
	"provider_secrets":      "ref=text secret=text",
	"security_audit":        "id=text occurred_at=text platform=text user_id=text instance_id=text session_id=text tool=text stage=text source=text action=text reason=text content_hash=text preview=text encoded=integer category=text risk_level=text",
	"settings":              "scope=text instance_id=text key=text value=text",
	"skills":                "instance_id=text name=text enabled=integer info_json=text body=text package_json=text size_bytes=integer",
	"sticker_entries":       "instance_id=text id=text file_name=text description=text weight=integer status=text model_suspected=integer manual_blocked=integer created_at=bigint updated_at=bigint position=integer",
	"sticker_keywords":      "instance_id=text sticker_id=text position=integer keyword=text",
}

var compatibleScheduledTaskColumns = map[string]string{
	"scheduled_tasks":     "instance_id=text id=text revision=bigint name=text enabled=integer kind=text cron=text run_at=bigint timezone=text platform=text adapter_id=text message_type=text target_id=text content=text tools_json=text next_run_at=bigint created_at=bigint updated_at=bigint deleted_at=bigint",
	"scheduled_task_runs": "instance_id=text task_id=text id=text task_revision=bigint platform=text adapter_id=text message_type=text target_id=text scheduled_at=bigint started_at=bigint finished_at=bigint status=text output=text error=text model=text usage=integer",
}

type schemaColumn struct {
	name, kind string
	notNull    bool
	primary    int
	defaultSQL sql.NullString
	generated  string
	identity   string
}

func (d *DB) tableColumns(ctx context.Context, q schemaReader, table string) ([]schemaColumn, error) {
	query := `SELECT name, lower(type), "notnull", pk, dflt_value, '', '' FROM pragma_table_info(?) ORDER BY cid`
	if d.Backend == Postgres {
		query = `SELECT a.attname, pg_catalog.format_type(a.atttypid, a.atttypmod), a.attnotnull,
			COALESCE(array_position(c.conkey, a.attnum), 0), pg_catalog.pg_get_expr(d.adbin, d.adrelid),
			a.attgenerated, a.attidentity
			FROM pg_catalog.pg_attribute a LEFT JOIN pg_catalog.pg_constraint c
			ON c.conrelid = a.attrelid AND c.contype = 'p'
			LEFT JOIN pg_catalog.pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
			WHERE a.attrelid = pg_catalog.to_regclass($1) AND a.attnum > 0 AND NOT a.attisdropped ORDER BY a.attnum`
	}
	return readSchemaColumns(ctx, q, query, table)
}

func readSchemaColumns(ctx context.Context, q schemaReader, query, table string) ([]schemaColumn, error) {
	rows, err := q.QueryContext(ctx, query, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var columns []schemaColumn
	for rows.Next() {
		var column schemaColumn
		if err := rows.Scan(&column.name, &column.kind, &column.notNull, &column.primary, &column.defaultSQL,
			&column.generated, &column.identity); err != nil {
			return nil, err
		}
		columns = append(columns, column)
	}
	return columns, rows.Err()
}

func (d *DB) matchColumns(ctx context.Context, q schemaReader, table, expected string) ([]schemaColumn, error) {
	columns, err := d.tableColumns(ctx, q, table)
	if err != nil {
		return nil, err
	}
	if err := matchColumnLayout(table, columns, expected); err != nil {
		return nil, err
	}
	return columns, nil
}

func matchColumnLayout(table string, columns []schemaColumn, expected string) error {
	want := strings.Fields(expected)
	if len(columns) != len(want) {
		return fmt.Errorf("table %s has missing or unrecognized columns", table)
	}
	for _, column := range columns {
		found := false
		for _, field := range want {
			found = found || column.name+"="+column.kind == field
		}
		if !found {
			return fmt.Errorf("table %s column %s does not match the supported layout", table, column.name)
		}
	}
	return nil
}

func (d *DB) validateLegacyComputerUse(ctx context.Context, q schemaReader) error {
	tables, err := d.schemaTables(ctx, q, "")
	if err != nil {
		return err
	}
	for _, table := range tables {
		if _, core := compatibleCoreColumns[table]; core {
			continue
		}
		switch table {
		case "schema_meta", "storage_selection", "endpoint_ids", "model_endpoints", "model_secrets", "models", "module_migrations",
			"memory_embeddings", "memory_embedding_scopes", "computer_use_config", "computer_use_projects", "computer_use_tasks":
		default:
			return fmt.Errorf("unrecognized legacy table %s", table)
		}
	}
	for table, expected := range map[string]string{
		"computer_use_config":   "instance_id=text config_json=text",
		"computer_use_projects": "instance_id=text id=text metadata_json=text",
		"computer_use_tasks":    "instance_id=text id=text generation=bigint metadata_json=text",
	} {
		columns, err := d.matchColumns(ctx, q, table, expected)
		if err != nil {
			return err
		}
		for i, column := range columns {
			pk := 0
			if i == 0 || (i == 1 && table != "computer_use_config") {
				pk = i + 1
			}
			if column.primary != pk || (!column.notNull && !(table == "computer_use_config" && i == 0 && d.Backend == SQLite)) {
				return fmt.Errorf("table %s has unrecognized constraints", table)
			}
		}
		keys, err := d.tableForeignKeys(ctx, q, table, "")
		if err != nil {
			return err
		}
		if len(keys) != 1 || keys[0] != (schemaForeignKey{"instance_id", "instances", "id", "CASCADE", "NO ACTION"}) {
			return fmt.Errorf("table %s has unrecognized foreign keys", table)
		}
	}
	oldColumns := legacyCoreColumns()
	delete(oldColumns, "chat_history")
	delete(oldColumns, "session_states")
	delete(oldColumns, "session_images")
	delete(oldColumns, "tool_history")
	oldColumns["provider_endpoints"] = strings.TrimSuffix(oldColumns["provider_endpoints"], " api_format=text")
	return d.validateLayout(ctx, q, oldColumns, "")
}

type schemaForeignKey struct{ column, parent, parentColumn, onDelete, onUpdate string }

func (d *DB) tableForeignKeys(ctx context.Context, q schemaReader, table, schema string) ([]schemaForeignKey, error) {
	// A shorthand SQLite REFERENCES targets the parent's primary key. Only
	// instances(id) is treated specially by the compatibility gate.
	query := `SELECT id, "from", "table",
		COALESCE("to", CASE WHEN lower("table") = 'instances' THEN 'id' ELSE '' END),
		on_delete, on_update FROM pragma_foreign_key_list(?) ORDER BY id, seq`
	args := []any{table}
	if d.Backend == Postgres {
		args = append(args, schema)
		query = `SELECT c.oid, a.attname,
			CASE WHEN pn.nspname = COALESCE(NULLIF($2, ''), current_schema())
				AND parent.oid = pg_catalog.to_regclass(pg_catalog.quote_ident(parent.relname))
				THEN parent.relname ELSE pg_catalog.format('%I.%I', pn.nspname, parent.relname) END, pa.attname,
			CASE c.confdeltype WHEN 'c' THEN 'CASCADE' WHEN 'n' THEN 'SET NULL' WHEN 'd' THEN 'SET DEFAULT' WHEN 'r' THEN 'RESTRICT' ELSE 'NO ACTION' END,
			CASE c.confupdtype WHEN 'c' THEN 'CASCADE' WHEN 'n' THEN 'SET NULL' WHEN 'd' THEN 'SET DEFAULT' WHEN 'r' THEN 'RESTRICT' ELSE 'NO ACTION' END
			FROM pg_catalog.pg_constraint c JOIN pg_catalog.pg_class parent ON parent.oid = c.confrelid
			JOIN pg_catalog.pg_namespace pn ON pn.oid = parent.relnamespace
			CROSS JOIN LATERAL unnest(c.conkey, c.confkey) WITH ORDINALITY AS k(localkey, parentkey, position)
			JOIN pg_catalog.pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.localkey
			JOIN pg_catalog.pg_attribute pa ON pa.attrelid = c.confrelid AND pa.attnum = k.parentkey
			WHERE c.contype = 'f' AND c.conrelid = pg_catalog.to_regclass($1) ORDER BY c.oid, k.position`
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []schemaForeignKey
	var previous int64 = -1
	for rows.Next() {
		var id int64
		var key schemaForeignKey
		if err := rows.Scan(&id, &key.column, &key.parent, &key.parentColumn, &key.onDelete, &key.onUpdate); err != nil {
			return nil, err
		}
		if d.Backend == SQLite {
			// SQLite preserves REFERENCES spelling but resolves names without case.
			key.parent = strings.ToLower(key.parent)
		}
		if id == previous {
			keys[len(keys)-1].column += "," + key.column
			keys[len(keys)-1].parentColumn += "," + key.parentColumn
		} else {
			keys = append(keys, key)
		}
		previous = id
	}
	return keys, rows.Err()
}

func (d *DB) validateFutureLayout(ctx context.Context, q schemaReader) error {
	return d.validateCompatibleLayout(ctx, q, "", true)
}

// A complete PostgreSQL operation supplies the metadata schema. An empty scope
// retains the ordinary startup rules, including the first schema on search_path.
func (d *DB) validateCompatibleLayout(ctx context.Context, q schemaReader, schema string, includeScheduled bool) error {
	columns := compatibleCoreColumns
	if includeScheduled {
		columns = maps.Clone(columns)
		maps.Copy(columns, compatibleScheduledTaskColumns)
	}
	if err := d.validateLayout(ctx, q, columns, schema); err != nil {
		return err
	}
	for table, expected := range compatibleComputerUseColumns {
		columns, err := d.matchColumns(ctx, q, table, expected)
		if err != nil {
			return err
		}
		if err := d.validateWriterConstraints(ctx, q, table, columns, schema); err != nil {
			return err
		}
	}
	return nil
}

func (d *DB) validateLayout(ctx context.Context, q schemaReader, coreColumns map[string]string, schema string) error {
	for table, expected := range coreColumns {
		columns, err := d.matchColumns(ctx, q, table, expected)
		if err != nil {
			return err
		}
		if err := d.validateWriterConstraints(ctx, q, table, columns, schema); err != nil {
			return err
		}
	}
	triggerQuery := `SELECT count(*) FROM sqlite_master WHERE type = 'trigger'`
	var ruleQuery string
	var triggerArgs []any
	if d.Backend == Postgres {
		// Check the application's schema and the actual writer target OIDs
		// when unqualified names resolve to later schemas.
		targets := []string{"schema_meta", "schema_migrations", "memory_embedding_scopes", "memory_embeddings"}
		for table := range coreColumns {
			targets = append(targets, table)
		}
		references, args := postgresRelationReferences(targets)
		triggerArgs = append(args, schema)
		schemaExpr := fmt.Sprintf("COALESCE(NULLIF($%d, ''), current_schema())", len(triggerArgs))
		relationScope := `(n.nspname = ` + schemaExpr + ` OR c.oid IN (` + references + `))`
		// RLS can hide existing rows and silently suppress DELETEs as well as
		// reject writes. Do not infer safety from the startup role bypassing it.
		rowSecurityQuery := `SELECT pg_catalog.format('%I.%I', n.nspname, c.relname)
			FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			WHERE c.relrowsecurity AND ` + relationScope + ` ORDER BY n.nspname, c.relname LIMIT 1`
		var protectedTable string
		err := q.QueryRowContext(ctx, rowSecurityQuery, triggerArgs...).Scan(&protectedTable)
		if err == nil {
			return fmt.Errorf("table %s has enabled row-level security; a newer program is required", protectedTable)
		}
		if err != sql.ErrNoRows {
			return err
		}
		triggerQuery = `SELECT count(*) FROM pg_catalog.pg_trigger t
			JOIN pg_catalog.pg_class c ON c.oid = t.tgrelid
			JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			WHERE NOT t.tgisinternal AND ` + relationScope
		// Table rewrite rules can add writes or suppress the writer's action
		// without appearing in pg_trigger. A view's built-in SELECT rule is
		// not a write hook, so preserve ordinary _RETURN rules.
		ruleQuery = `SELECT count(*) FROM pg_catalog.pg_rewrite r
			JOIN pg_catalog.pg_class c ON c.oid = r.ev_class
			JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			WHERE r.rulename <> '_RETURN' AND ` + relationScope
	}
	var triggers int
	if err := q.QueryRowContext(ctx, triggerQuery, triggerArgs...).Scan(&triggers); err != nil {
		return err
	}
	if triggers != 0 {
		return fmt.Errorf("unrecognized database triggers require a newer program")
	}
	if d.Backend == Postgres {
		var rules int
		if err := q.QueryRowContext(ctx, ruleQuery, triggerArgs...).Scan(&rules); err != nil {
			return err
		}
		if rules != 0 {
			return fmt.Errorf("unrecognized database rewrite rules require a newer program")
		}
		_, scheduled := coreColumns["scheduled_tasks"]
		if err := validatePostgresCrossSchemaReferences(ctx, q, schema, scheduled); err != nil {
			return err
		}
		if err := d.validateEmbeddingCacheLayout(ctx, q, schema); err != nil {
			return err
		}
	}
	tables, err := d.schemaTables(ctx, q, schema)
	if err != nil {
		return err
	}
	for _, table := range tables {
		if _, core := coreColumns[table]; core {
			continue
		}
		lookup := table
		if schema != "" {
			lookup = quoteSchemaIdentifier(schema) + "." + quoteSchemaIdentifier(table)
		}
		keys, err := d.tableForeignKeys(ctx, q, lookup, schema)
		if err != nil {
			return err
		}
		for _, key := range keys {
			// Native vector rows are already disposable along with their scope.
			// Exempt only this existing edge, not other dependencies from a cache.
			if table == "memory_embeddings" && key == (schemaForeignKey{
				"instance_id,scope_type,platform,group_id,owner", "memory_embedding_scopes",
				"instance_id,scope_type,platform,group_id,owner", "CASCADE", "NO ACTION",
			}) {
				continue
			}
			_, core := coreColumns[key.parent]
			// Only the instance ID is immutable: normal instance renames update
			// the unique name and can cascade into, or be blocked by, module rows.
			instanceID := key.parent == "instances" && (key.parentColumn == "id" ||
				(d.Backend == SQLite && strings.EqualFold(key.parentColumn, "id")))
			if (core && !instanceID) || key.parent == "schema_migrations" || key.parent == "memory_embedding_scopes" || key.parent == "memory_embeddings" {
				return fmt.Errorf("extension table %s references mutable table %s; a newer program is required", table, key.parent)
			}
		}
	}
	return nil
}

func postgresManagedTables(includeScheduled bool) []string {
	tables := []string{"schema_migrations", "memory_embedding_scopes", "memory_embeddings"}
	if includeScheduled {
		for table := range compatibleScheduledTaskColumns {
			tables = append(tables, table)
		}
	}
	for table := range compatibleCoreColumns {
		tables = append(tables, table)
	}
	for table := range compatibleComputerUseColumns {
		tables = append(tables, table)
	}
	return tables
}

func validatePostgresCrossSchemaReferences(ctx context.Context, q schemaReader, schema string, includeScheduled bool) error {
	// Foreign keys can reach writer-owned rows from any schema. Resolve targets
	// by OID so unrelated schemas with identically named tables are not rejected.
	references, args := postgresRelationReferences(postgresManagedTables(includeScheduled))
	args = append(args, schema)
	schemaExpr := fmt.Sprintf("COALESCE(NULLIF($%d, ''), current_schema())", len(args))
	// Do not filter by FK action: cascades can mutate unknown data, while
	// restrictive actions can prevent normal writes. The native cache exemption
	// never applies to a table in another schema, even if it has the same name.
	query := `SELECT pg_catalog.format('%I.%I', child_ns.nspname, child.relname),
		pg_catalog.format('%I.%I', parent_ns.nspname, parent.relname)
		FROM pg_catalog.pg_constraint c
		JOIN pg_catalog.pg_class child ON child.oid = c.conrelid
		JOIN pg_catalog.pg_namespace child_ns ON child_ns.oid = child.relnamespace
		JOIN pg_catalog.pg_class parent ON parent.oid = c.confrelid
		JOIN pg_catalog.pg_namespace parent_ns ON parent_ns.oid = parent.relnamespace
		WHERE c.contype = 'f'
		AND (child_ns.nspname <> ` + schemaExpr + ` OR parent_ns.nspname <> ` + schemaExpr + `)
		AND c.confrelid IN (` + references + `)
		AND NOT (
			c.confrelid = pg_catalog.to_regclass('instances')
			AND EXISTS (
				SELECT 1 FROM pg_catalog.pg_attribute a
				WHERE a.attrelid = c.confrelid AND a.attname = 'id' AND NOT a.attisdropped
				AND c.confkey = ARRAY[a.attnum]
			)
		)
		ORDER BY child_ns.nspname, child.relname, c.conname LIMIT 1`
	var child, parent string
	err := q.QueryRowContext(ctx, query, args...).Scan(&child, &parent)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("extension table %s references mutable table %s; a newer program is required", child, parent)
}

func postgresRelationReferences(tables []string) (string, []any) {
	sort.Strings(tables)
	references := make([]string, len(tables))
	args := make([]any, len(tables))
	for i, table := range tables {
		references[i] = fmt.Sprintf("pg_catalog.to_regclass($%d)", i+1)
		args[i] = table
	}
	return strings.Join(references, ", "), args
}

func (d *DB) schemaTables(ctx context.Context, q schemaReader, schema string) ([]string, error) {
	query := `SELECT name FROM sqlite_master WHERE type = 'table' AND lower(name) NOT GLOB 'sqlite_*'`
	var args []any
	if d.Backend == Postgres {
		query = `SELECT tablename FROM pg_catalog.pg_tables WHERE schemaname = COALESCE(NULLIF($1, ''), current_schema())`
		args = []any{schema}
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			return nil, err
		}
		tables = append(tables, table)
	}
	return tables, rows.Err()
}
