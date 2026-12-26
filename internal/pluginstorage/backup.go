package pluginstorage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

// OwnerSnapshot is the complete persistent state owned by one plugin ID in
// one instance: storage version, declarative table schemas with rows, and KV.
// It is the wire form used by centralized instance backups.
type OwnerSnapshot struct {
	Version int             `json:"version"`
	Tables  []TableSnapshot `json:"tables,omitempty"`
	KV      []KVPair        `json:"kv,omitempty"`
}

type TableSnapshot struct {
	Logical string                       `json:"logical"`
	Schema  string                       `json:"schema"`
	Rows    []map[string]json.RawMessage `json:"rows,omitempty"`
}

type KVPair struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

type sqlQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func sqlTableExists(ctx context.Context, db *storage.DB, q sqlQuerier, table string) (bool, error) {
	var count int64
	var err error
	if db.Backend == storage.Postgres {
		err = q.QueryRowContext(ctx, db.Bind(`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = ?`), table).Scan(&count)
	} else {
		err = q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name = ?`, table).Scan(&count)
	}
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// EnsureOwnerSchema creates the built-in storage metadata tables if missing.
func EnsureOwnerSchema(ctx context.Context, db *storage.DB) error {
	s, err := NewService(db, "schema")
	if err != nil {
		return err
	}
	return s.ensureMeta(ctx)
}

// OwnerVersion returns an owner's persisted storage version, or zero when the
// owner has no storage metadata.
func OwnerVersion(ctx context.Context, db *storage.DB, instanceID, pluginID string) (int, error) {
	present, err := sqlTableExists(ctx, db, db.SQL, storage.PluginStorageOwnersTable)
	if err != nil || !present {
		return 0, err
	}
	var version int64
	err = db.SQL.QueryRowContext(ctx, db.Bind(`SELECT storage_version FROM `+metaOwners+` WHERE instance_id=? AND plugin_id=?`), instanceID, pluginID).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return int(version), nil
}

// ExportOwner reads one owner's persistent storage snapshot using the supplied
// database view (normally a consistent snapshot view).
func ExportOwner(ctx context.Context, db *storage.DB, instanceID, pluginID string) (OwnerSnapshot, error) {
	snapshot := OwnerSnapshot{}
	if strings.TrimSpace(pluginID) == "" || instanceID == "" {
		return snapshot, ErrInvalid
	}
	present, err := sqlTableExists(ctx, db, db.SQL, storage.PluginStorageOwnersTable)
	if err != nil {
		return snapshot, err
	}
	if !present {
		return snapshot, nil
	}
	var version int64
	ownerExists := true
	err = db.SQL.QueryRowContext(ctx, db.Bind(`SELECT storage_version FROM `+metaOwners+` WHERE instance_id=? AND plugin_id=?`), instanceID, pluginID).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		ownerExists = false
		err = nil
	}
	if err != nil {
		return snapshot, err
	}
	if ownerExists && version < 0 {
		return snapshot, fmt.Errorf("%w: negative storage version", ErrMigration)
	}
	if !ownerExists {
		tablesPresent, tableErr := sqlTableExists(ctx, db, db.SQL, storage.PluginStorageTablesTable)
		if tableErr != nil {
			return snapshot, tableErr
		}
		if tablesPresent {
			var catalogRows int
			if err := db.SQL.QueryRowContext(ctx, db.Bind(`SELECT COUNT(*) FROM `+metaTables+` WHERE instance_id=? AND plugin_id=?`), instanceID, pluginID).Scan(&catalogRows); err != nil {
				return snapshot, err
			}
			if catalogRows != 0 {
				return snapshot, fmt.Errorf("%w: storage tables exist without owner version", ErrMigration)
			}
		}
	} else {
		snapshot.Version = int(version)
		rows, err := db.SQL.QueryContext(ctx, db.Bind(`SELECT logical_name, physical_name, schema_json FROM `+metaTables+` WHERE instance_id=? AND plugin_id=? ORDER BY logical_name`), instanceID, pluginID)
		if err != nil {
			return snapshot, err
		}
		type tableRef struct{ logical, physical, schema string }
		var refs []tableRef
		for rows.Next() {
			var ref tableRef
			if err := rows.Scan(&ref.logical, &ref.physical, &ref.schema); err != nil {
				rows.Close()
				return snapshot, err
			}
			refs = append(refs, ref)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return snapshot, err
		}
		if err := rows.Close(); err != nil {
			return snapshot, err
		}
		for _, ref := range refs {
			if !identifierPattern.MatchString(ref.logical) {
				return snapshot, fmt.Errorf("%w: invalid logical table %q", ErrInvalid, ref.logical)
			}
			expected := physicalTable(owner{instance: instanceID, plugin: pluginID}, ref.logical)
			if ref.physical != expected {
				return snapshot, fmt.Errorf("%w: catalog physical name %q does not match %q", ErrMigration, ref.physical, expected)
			}
			schema, err := parseSchemaJSON(ref.schema)
			if err != nil {
				return snapshot, err
			}
			if err := validateStoredSchema(ref.logical, schema); err != nil {
				return snapshot, err
			}
			table := TableSnapshot{Logical: ref.logical, Schema: ref.schema}
			tableRows, err := exportRows(ctx, db, expected, schema)
			if err != nil {
				return snapshot, err
			}
			table.Rows = tableRows
			snapshot.Tables = append(snapshot.Tables, table)
		}
	}
	kvPresent, err := sqlTableExists(ctx, db, db.SQL, storage.PluginStorageKVTable)
	if err != nil {
		return snapshot, err
	}
	if kvPresent {
		kvRows, err := db.SQL.QueryContext(ctx, db.Bind(`SELECT key, value_json FROM `+metaKV+` WHERE instance_id=? AND plugin_id=? ORDER BY key`), instanceID, pluginID)
		if err != nil {
			return snapshot, err
		}
		defer kvRows.Close()
		for kvRows.Next() {
			var key, raw string
			if err := kvRows.Scan(&key, &raw); err != nil {
				return snapshot, err
			}
			if err := validateKVKey(key); err != nil {
				return snapshot, err
			}
			if !json.Valid([]byte(raw)) {
				return snapshot, fmt.Errorf("%w: invalid kv json for %q", ErrInvalid, key)
			}
			snapshot.KV = append(snapshot.KV, KVPair{Key: key, Value: json.RawMessage(raw)})
		}
		if err := kvRows.Err(); err != nil {
			return snapshot, err
		}
	}
	if err := ValidateOwnerSnapshot(snapshot); err != nil {
		return OwnerSnapshot{}, err
	}
	return snapshot, nil
}

func exportRows(ctx context.Context, db *storage.DB, physical string, schema tableSchema) ([]map[string]json.RawMessage, error) {
	exists, err := sqlTableExists(ctx, db, db.SQL, physical)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("%w: catalog table has no physical table", ErrMigration)
	}
	query := `SELECT * FROM ` + quoteIdent(physical)
	if schema.Primary != "" {
		query += ` ORDER BY ` + quoteIdent(schema.Primary)
	}
	var rows *sql.Rows
	if db.Backend == storage.Postgres {
		rows, err = db.SQL.QueryContext(ctx, query, pgxModeArgs(nil)...)
	} else {
		rows, err = db.SQL.QueryContext(ctx, query)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	columnSet := make(map[string]bool, len(columns))
	for _, column := range columns {
		columnSet[column] = true
		if _, ok := schema.Fields[column]; !ok {
			return nil, fmt.Errorf("%w: physical table %q has unrecognized column %q", ErrMigration, physical, column)
		}
	}
	for name := range schema.Fields {
		if !columnSet[name] {
			return nil, fmt.Errorf("%w: physical table %q is missing column %q", ErrMigration, physical, name)
		}
	}
	values := make([]any, len(columns))
	pointers := make([]any, len(columns))
	for i := range values {
		pointers[i] = &values[i]
	}
	var out []map[string]json.RawMessage
	for rows.Next() {
		for i := range values {
			values[i] = nil
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, err
		}
		rawRow := make(map[string]any, len(columns))
		for i, column := range columns {
			rawRow[column] = values[i]
		}
		row := make(map[string]json.RawMessage, len(schema.Fields))
		for name, field := range schema.Fields {
			if field.Type == "json" {
				raw, err := rawJSONColumn(rawRow[name])
				if err != nil {
					return nil, err
				}
				row[name] = raw
				continue
			}
			value, err := decodeDBValue(field, rawRow[name])
			if err != nil {
				return nil, err
			}
			encoded, err := json.Marshal(value)
			if err != nil {
				return nil, fmt.Errorf("%w: encode field %q: %v", ErrInvalid, name, err)
			}
			row[name] = json.RawMessage(encoded)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func rawJSONColumn(value any) (json.RawMessage, error) {
	if value == nil {
		return json.RawMessage("null"), nil
	}
	var raw []byte
	switch typed := value.(type) {
	case string:
		raw = []byte(typed)
	case []byte:
		raw = typed
	default:
		return nil, fmt.Errorf("%w: corrupt json value", ErrInvalid)
	}
	if !json.Valid(raw) {
		return nil, fmt.Errorf("%w: corrupt json value", ErrInvalid)
	}
	return json.RawMessage(append([]byte(nil), raw...)), nil
}

// ValidateOwnerSnapshot validates the structural snapshot before any mutation.
func ValidateOwnerSnapshot(snapshot OwnerSnapshot) error {
	if snapshot.Version < 0 {
		return fmt.Errorf("%w: negative storage version", ErrInvalid)
	}
	if snapshot.Version == 0 && len(snapshot.Tables) != 0 {
		return fmt.Errorf("%w: storage tables require version", ErrInvalid)
	}
	seenTables := make(map[string]bool, len(snapshot.Tables))
	for _, table := range snapshot.Tables {
		if !identifierPattern.MatchString(table.Logical) || seenTables[table.Logical] {
			return fmt.Errorf("%w: invalid or duplicate table %q", ErrInvalid, table.Logical)
		}
		seenTables[table.Logical] = true
		schema, err := parseSchemaJSON(table.Schema)
		if err != nil {
			return err
		}
		if err := validateStoredSchema(table.Logical, schema); err != nil {
			return err
		}
		for index, row := range table.Rows {
			if _, err := validateBackupRow(schema, row); err != nil {
				return fmt.Errorf("table %s row %d: %w", table.Logical, index, err)
			}
		}
	}
	seenKeys := make(map[string]bool, len(snapshot.KV))
	for _, pair := range snapshot.KV {
		if err := validateKVKey(pair.Key); err != nil {
			return err
		}
		if seenKeys[pair.Key] {
			return fmt.Errorf("%w: duplicate kv key %q", ErrInvalid, pair.Key)
		}
		seenKeys[pair.Key] = true
		if len(pair.Value) == 0 || !json.Valid(pair.Value) {
			return fmt.Errorf("%w: invalid kv json for %q", ErrInvalid, pair.Key)
		}
	}
	return nil
}

func validateBackupRow(schema tableSchema, row map[string]json.RawMessage) (map[string]any, error) {
	if len(row) != len(schema.Fields) {
		return nil, fmt.Errorf("%w: row field count does not match schema", ErrInvalid)
	}
	out := make(map[string]any, len(row))
	for name, field := range schema.Fields {
		raw, ok := row[name]
		if !ok {
			return nil, fmt.Errorf("%w: missing field %q", ErrInvalid, name)
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			return nil, fmt.Errorf("%w: invalid field %q json", ErrInvalid, name)
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			return nil, fmt.Errorf("%w: trailing content in field %q", ErrInvalid, name)
		}
		normalized, err := normalizeValue(field, value)
		if err != nil {
			return nil, err
		}
		out[name] = normalized
	}
	return out, nil
}

func validateStoredSchema(logical string, schema tableSchema) error {
	if !identifierPattern.MatchString(logical) {
		return fmt.Errorf("%w: invalid table name %q", ErrInvalid, logical)
	}
	if schema.Table != "" && schema.Table != logical {
		return fmt.Errorf("%w: schema table mismatch for %q", ErrInvalid, logical)
	}
	if len(schema.Fields) == 0 {
		return fmt.Errorf("%w: table %q requires fields", ErrInvalid, logical)
	}
	if schema.Primary != "" {
		primary, ok := schema.Fields[schema.Primary]
		if !ok || primary == nil || primary.Nullable {
			return fmt.Errorf("%w: invalid primary field for %q", ErrInvalid, logical)
		}
		if schema.AutoInc && typeCategory(primary.Type) != "integer" {
			return fmt.Errorf("%w: autoInc requires integer primary for %q", ErrInvalid, logical)
		}
	} else if schema.AutoInc {
		return fmt.Errorf("%w: autoInc requires primary for %q", ErrInvalid, logical)
	}
	for name, field := range schema.Fields {
		if field == nil || field.Name != name || !identifierPattern.MatchString(name) {
			return fmt.Errorf("%w: invalid field %q in %q", ErrInvalid, name, logical)
		}
		canonical, err := canonicalType(field.Type)
		if err != nil || canonical != field.Type {
			return fmt.Errorf("%w: invalid field type for %q.%q", ErrInvalid, logical, name)
		}
		if field.HasDefault {
			if _, err := normalizeValue(field, field.Default); err != nil {
				return fmt.Errorf("default for %s.%s: %w", logical, name, err)
			}
		}
		for _, legacy := range field.Legacy {
			if !identifierPattern.MatchString(legacy) || legacy == name {
				return fmt.Errorf("%w: invalid legacy name for %q.%q", ErrInvalid, logical, name)
			}
			if _, conflict := schema.Fields[legacy]; conflict {
				return fmt.Errorf("%w: legacy name %q conflicts in %q", ErrInvalid, legacy, logical)
			}
		}
	}
	for _, index := range schema.Indexes {
		if len(index.Fields) == 0 {
			return fmt.Errorf("%w: index requires fields in %q", ErrInvalid, logical)
		}
		seen := make(map[string]bool, len(index.Fields))
		for _, name := range index.Fields {
			if _, ok := schema.Fields[name]; !ok || seen[name] {
				return fmt.Errorf("%w: invalid index field %q in %q", ErrInvalid, name, logical)
			}
			seen[name] = true
		}
	}
	return nil
}

// RestoreOwnerTx replaces one owner's storage snapshot inside the caller's
// transaction. It rejects storage version downgrades before touching data.
func RestoreOwnerTx(ctx context.Context, db *storage.DB, tx *sql.Tx, instanceID, pluginID string, snapshot OwnerSnapshot) error {
	if strings.TrimSpace(pluginID) == "" || instanceID == "" {
		return ErrInvalid
	}
	if err := ValidateOwnerSnapshot(snapshot); err != nil {
		return err
	}
	current, err := ownerVersionInTx(ctx, db, tx, instanceID, pluginID)
	if err != nil {
		return fmt.Errorf("read owner version: %w", err)
	}
	if current > snapshot.Version {
		return fmt.Errorf("%w: stored %d, snapshot %d", ErrDowngrade, current, snapshot.Version)
	}
	catalogPresent, err := sqlTableExists(ctx, db, tx, storage.PluginStorageTablesTable)
	if err != nil {
		return fmt.Errorf("check catalog table: %w", err)
	}
	kvPresent, err := sqlTableExists(ctx, db, tx, storage.PluginStorageKVTable)
	if err != nil {
		return fmt.Errorf("check kv table: %w", err)
	}
	ownersPresent, err := sqlTableExists(ctx, db, tx, storage.PluginStorageOwnersTable)
	if err != nil {
		return fmt.Errorf("check owners table: %w", err)
	}
	var existing []string
	if catalogPresent {
		rows, err := tx.QueryContext(ctx, db.Bind(`SELECT logical_name, physical_name FROM `+metaTables+` WHERE instance_id=? AND plugin_id=? ORDER BY logical_name`), instanceID, pluginID)
		if err != nil {
			return fmt.Errorf("query owner catalog: %w", err)
		}
		for rows.Next() {
			var logical, stored string
			if err := rows.Scan(&logical, &stored); err != nil {
				rows.Close()
				return err
			}
			if !identifierPattern.MatchString(logical) {
				rows.Close()
				return fmt.Errorf("%w: invalid catalog table %q", ErrInvalid, logical)
			}
			expected := physicalTable(owner{instance: instanceID, plugin: pluginID}, logical)
			if stored != expected {
				rows.Close()
				return fmt.Errorf("%w: catalog physical name %q does not match %q", ErrMigration, stored, expected)
			}
			existing = append(existing, logical)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	for _, logical := range existing {
		physical := physicalTable(owner{instance: instanceID, plugin: pluginID}, logical)
		exists, err := sqlTableExists(ctx, db, tx, physical)
		if err != nil {
			return err
		}
		if exists {
			if _, err := tx.ExecContext(ctx, `DROP TABLE `+quoteIdent(physical)); err != nil {
				return fmt.Errorf("drop existing table: %w", err)
			}
		} else {
			return fmt.Errorf("%w: catalog table %q has no physical table", ErrMigration, logical)
		}
	}
	if catalogPresent {
		if _, err := tx.ExecContext(ctx, db.Bind(`DELETE FROM `+metaTables+` WHERE instance_id=? AND plugin_id=?`), instanceID, pluginID); err != nil {
			return fmt.Errorf("clear catalog: %w", err)
		}
	}
	if kvPresent {
		if _, err := tx.ExecContext(ctx, db.Bind(`DELETE FROM `+metaKV+` WHERE instance_id=? AND plugin_id=?`), instanceID, pluginID); err != nil {
			return fmt.Errorf("clear kv: %w", err)
		}
	}
	if ownersPresent {
		if _, err := tx.ExecContext(ctx, db.Bind(`DELETE FROM `+metaOwners+` WHERE instance_id=? AND plugin_id=?`), instanceID, pluginID); err != nil {
			return fmt.Errorf("clear owner: %w", err)
		}
	}
	for _, table := range snapshot.Tables {
		schema, _ := parseSchemaJSON(table.Schema)
		schema.Table = table.Logical
		physical := physicalTable(owner{instance: instanceID, plugin: pluginID}, table.Logical)
		ddl, err := createTableDDL(physical, schema, db.Backend)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("create restored table: %w", err)
		}
		for _, index := range desiredIndexes(schema) {
			if _, err := tx.ExecContext(ctx, indexDDL(physical, index)); err != nil {
				return fmt.Errorf("create restored index: %w", err)
			}
		}
		fields := sortedFieldNames(schema)
		columns := make([]string, len(fields))
		placeholders := make([]string, len(fields))
		for i, name := range fields {
			columns[i] = quoteIdent(name)
			placeholders[i] = "?"
		}
		insert := db.Bind(`INSERT INTO ` + quoteIdent(physical) + ` (` + strings.Join(columns, ", ") + `) VALUES (` + strings.Join(placeholders, ", ") + `)`)
		var maxPrimary int64
		hasAutoPrimary := false
		for rowIndex, rawRow := range table.Rows {
			normalized, err := validateBackupRow(schema, rawRow)
			if err != nil {
				return fmt.Errorf("table %s row %d: %w", table.Logical, rowIndex, err)
			}
			args := make([]any, 0, len(fields))
			for _, name := range fields {
				field := schema.Fields[name]
				value := toDBValue(field, normalized[name])
				if db.Backend == storage.SQLite && field.Type == "boolean" {
					if b, ok := value.(bool); ok {
						if b {
							value = int64(1)
						} else {
							value = int64(0)
						}
					}
				}
				if schema.AutoInc && schema.Primary == name {
					if number, ok := value.(int64); ok {
						hasAutoPrimary = true
						if number > maxPrimary {
							maxPrimary = number
						}
					}
				}
				args = append(args, value)
			}
			if _, err := tx.ExecContext(ctx, insert, args...); err != nil {
				return fmt.Errorf("insert restored row: %w", err)
			}
		}
		if db.Backend == storage.Postgres && schema.AutoInc && schema.Primary != "" && hasAutoPrimary {
			query := db.Bind(`SELECT pg_catalog.setval(pg_catalog.pg_get_serial_sequence(?, ?), ?, false)`)
			if _, err := tx.ExecContext(ctx, query, physical, schema.Primary, maxPrimary+1); err != nil {
				return fmt.Errorf("advance restored sequence: %w", err)
			}
		}
		if catalogPresent {
			encoded, err := encodeSchemaJSON(schema)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, db.Bind(`INSERT INTO `+metaTables+` (instance_id, plugin_id, logical_name, physical_name, schema_json) VALUES (?,?,?,?,?)`), instanceID, pluginID, table.Logical, physical, encoded); err != nil {
				return err
			}
		}
	}
	if ownersPresent && (snapshot.Version > 0 || len(snapshot.Tables) > 0 || len(snapshot.KV) > 0) {
		if _, err := tx.ExecContext(ctx, db.Bind(`INSERT INTO `+metaOwners+` (instance_id, plugin_id, storage_version) VALUES (?,?,?)`), instanceID, pluginID, snapshot.Version); err != nil {
			return fmt.Errorf("insert owner version: %w", err)
		}
	}
	if kvPresent {
		for _, pair := range snapshot.KV {
			var compact bytes.Buffer
			if err := json.Compact(&compact, pair.Value); err != nil {
				return fmt.Errorf("%w: invalid kv json for %q", ErrInvalid, pair.Key)
			}
			if _, err := tx.ExecContext(ctx, db.Bind(`INSERT INTO `+metaKV+` (instance_id, plugin_id, key, value_json) VALUES (?,?,?,?)`), instanceID, pluginID, pair.Key, compact.String()); err != nil {
				return fmt.Errorf("insert restored kv: %w", err)
			}
		}
	}
	return nil
}

func ownerVersionInTx(ctx context.Context, db *storage.DB, tx *sql.Tx, instanceID, pluginID string) (int, error) {
	present, err := sqlTableExists(ctx, db, tx, storage.PluginStorageOwnersTable)
	if err != nil || !present {
		return 0, err
	}
	var version int64
	err = tx.QueryRowContext(ctx, db.Bind(`SELECT storage_version FROM `+metaOwners+` WHERE instance_id=? AND plugin_id=?`), instanceID, pluginID).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return int(version), nil
}

// PurgeOwnerTx removes only the owner's catalog-backed physical tables,
// schemas, KV and storage version inside the caller's transaction.
func PurgeOwnerTx(ctx context.Context, db *storage.DB, tx *sql.Tx, instanceID, pluginID string) error {
	if strings.TrimSpace(pluginID) == "" || instanceID == "" {
		return ErrInvalid
	}
	catalogPresent, err := sqlTableExists(ctx, db, tx, storage.PluginStorageTablesTable)
	if err != nil {
		return err
	}
	if catalogPresent {
		rows, err := tx.QueryContext(ctx, db.Bind(`SELECT logical_name, physical_name FROM `+metaTables+` WHERE instance_id=? AND plugin_id=? ORDER BY logical_name`), instanceID, pluginID)
		if err != nil {
			return err
		}
		var drop []string
		for rows.Next() {
			var logical, stored string
			if err := rows.Scan(&logical, &stored); err != nil {
				rows.Close()
				return err
			}
			if !identifierPattern.MatchString(logical) {
				rows.Close()
				return fmt.Errorf("%w: invalid catalog table %q", ErrInvalid, logical)
			}
			expected := physicalTable(owner{instance: instanceID, plugin: pluginID}, logical)
			if stored != expected {
				rows.Close()
				return fmt.Errorf("%w: catalog physical name %q does not match %q", ErrMigration, stored, expected)
			}
			drop = append(drop, expected)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, physical := range drop {
			if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS `+quoteIdent(physical)); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, db.Bind(`DELETE FROM `+metaTables+` WHERE instance_id=? AND plugin_id=?`), instanceID, pluginID); err != nil {
			return err
		}
	}
	for _, table := range []string{storage.PluginStorageKVTable, storage.PluginStorageOwnersTable} {
		present, err := sqlTableExists(ctx, db, tx, table)
		if err != nil {
			return err
		}
		if present {
			if _, err := tx.ExecContext(ctx, db.Bind(`DELETE FROM `+table+` WHERE instance_id=? AND plugin_id=?`), instanceID, pluginID); err != nil {
				return err
			}
		}
	}
	return nil
}

// OwnerList returns all plugin IDs that have storage metadata or KV data.
func OwnerList(ctx context.Context, db *storage.DB, instanceID string) ([]string, error) {
	set := make(map[string]bool)
	for _, spec := range []struct{ table, column string }{
		{storage.PluginStorageOwnersTable, "plugin_id"},
		{storage.PluginStorageTablesTable, "plugin_id"},
		{storage.PluginStorageKVTable, "plugin_id"},
	} {
		present, err := sqlTableExists(ctx, db, db.SQL, spec.table)
		if err != nil {
			return nil, err
		}
		if !present {
			continue
		}
		rows, err := db.SQL.QueryContext(ctx, db.Bind(`SELECT DISTINCT `+spec.column+` FROM `+spec.table+` WHERE instance_id=?`), instanceID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			if id != "" {
				set[id] = true
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}
