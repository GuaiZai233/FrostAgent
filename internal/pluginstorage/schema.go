package pluginstorage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"gorm.io/gorm"
)

type fieldDef struct {
	Name       string   `json:"name"`
	Type       string   `json:"type"`
	Nullable   bool     `json:"nullable,omitempty"`
	HasDefault bool     `json:"hasDefault,omitempty"`
	Default    any      `json:"default,omitempty"`
	Legacy     []string `json:"legacy,omitempty"`
	Unique     bool     `json:"unique,omitempty"`
	Index      bool     `json:"index,omitempty"`
}

func (f *fieldDef) valid() bool { return f != nil && f.Name != "" }

type tableSchema struct {
	Table   string               `json:"table,omitempty"`
	Primary string               `json:"primary,omitempty"`
	AutoInc bool                 `json:"autoInc,omitempty"`
	Fields  map[string]*fieldDef `json:"fields"`
	Indexes []Index              `json:"indexes,omitempty"`
}

func parseSchemaJSON(raw string) (tableSchema, error) {
	var schema tableSchema
	if err := json.Unmarshal([]byte(raw), &schema); err != nil {
		return tableSchema{}, fmt.Errorf("%w: stored schema: %v", ErrInvalid, err)
	}
	if schema.Fields == nil {
		schema.Fields = make(map[string]*fieldDef)
	}
	return schema, nil
}

func encodeSchemaJSON(schema tableSchema) (string, error) {
	raw, err := json.Marshal(schema)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func canonicalType(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "string":
		return "string", nil
	case "text":
		return "text", nil
	case "int", "integer", "bigint":
		return "integer", nil
	case "uint", "unsigned":
		return "unsigned", nil
	case "float", "double", "number":
		return "float", nil
	case "bool", "boolean":
		return "boolean", nil
	case "json":
		return "json", nil
	case "date", "datetime", "timestamp":
		return "datetime", nil
	default:
		return "", fmt.Errorf("%w: unknown field type %q", ErrInvalid, raw)
	}
}

func typeCategory(t string) string {
	switch t {
	case "integer", "unsigned":
		return "integer"
	case "float":
		return "float"
	case "boolean":
		return "boolean"
	default:
		return "text"
	}
}

func parseField(name string, raw any) (*fieldDef, error) {
	if !identifierPattern.MatchString(name) {
		return nil, fmt.Errorf("%w: invalid field name %q", ErrInvalid, name)
	}
	field := &fieldDef{Name: name}
	switch value := raw.(type) {
	case string:
		t, err := canonicalType(value)
		if err != nil {
			return nil, err
		}
		field.Type = t
	case []any:
		if len(value) == 0 {
			return nil, fmt.Errorf("%w: empty field definition for %q", ErrInvalid, name)
		}
		base, err := parseField(name, value[0])
		if err != nil {
			return nil, err
		}
		field = base
		for _, legacy := range value[1:] {
			text, ok := legacy.(string)
			if !ok || !identifierPattern.MatchString(text) {
				return nil, fmt.Errorf("%w: invalid legacy field name for %q", ErrInvalid, name)
			}
			field.Legacy = append(field.Legacy, text)
		}
	case map[string]any:
		// Go callers may marshal a typed field spec struct; accept both the
		// lower-case wire keys and the exported struct field names.
		allowed := map[string]bool{"type": true, "nullable": true, "default": true, "legacy": true, "unique": true, "index": true,
			"Name": true, "Type": true, "Nullable": true, "HasDefault": true, "Default": true, "Legacy": true, "Unique": true, "Index": true}
		for key := range value {
			if !allowed[key] {
				return nil, fmt.Errorf("%w: unknown field option %q", ErrInvalid, key)
			}
		}
		tRaw, ok := value["type"]
		if !ok {
			tRaw, ok = value["Type"]
		}
		tText, ok := tRaw.(string)
		if !ok {
			return nil, fmt.Errorf("%w: field %q requires a type", ErrInvalid, name)
		}
		t, err := canonicalType(tText)
		if err != nil {
			return nil, err
		}
		field.Type = t
		if nullable, ok := value["nullable"]; ok {
			b, ok := nullable.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: nullable must be boolean", ErrInvalid)
			}
			field.Nullable = b
		} else if nullable, ok := value["Nullable"]; ok {
			b, ok := nullable.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: nullable must be boolean", ErrInvalid)
			}
			field.Nullable = b
		}
		if def, ok := value["default"]; ok {
			field.HasDefault, field.Default = true, def
		} else if def, ok := value["Default"]; ok {
			field.HasDefault, field.Default = true, def
		}
		if has, ok := value["HasDefault"].(bool); ok && has && !field.HasDefault {
			field.HasDefault, field.Default = true, value["Default"]
		}
		if legacy, ok := value["legacy"]; ok {
			list, ok := legacy.([]any)
			if !ok {
				return nil, fmt.Errorf("%w: legacy must be an array of field names", ErrInvalid)
			}
			for _, item := range list {
				text, ok := item.(string)
				if !ok || !identifierPattern.MatchString(text) {
					return nil, fmt.Errorf("%w: invalid legacy field name", ErrInvalid)
				}
				field.Legacy = append(field.Legacy, text)
			}
		} else if legacy, ok := value["Legacy"]; ok {
			if list, ok := legacy.([]any); ok {
				for _, item := range list {
					text, ok := item.(string)
					if !ok || !identifierPattern.MatchString(text) {
						return nil, fmt.Errorf("%w: invalid legacy field name", ErrInvalid)
					}
					field.Legacy = append(field.Legacy, text)
				}
			}
		}
		if unique, ok := value["unique"]; ok {
			b, ok := unique.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: unique must be boolean", ErrInvalid)
			}
			field.Unique = b
		} else if unique, ok := value["Unique"].(bool); ok {
			field.Unique = unique
		}
		if index, ok := value["index"]; ok {
			b, ok := index.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: index must be boolean", ErrInvalid)
			}
			field.Index = b
		} else if index, ok := value["Index"].(bool); ok {
			field.Index = index
		}
	default:
		return nil, fmt.Errorf("%w: unsupported field definition for %q", ErrInvalid, name)
	}
	return field, nil
}

func buildSchema(table string, fieldsRaw map[string]any, options DefineOptions) (tableSchema, error) {
	if !identifierPattern.MatchString(table) {
		return tableSchema{}, fmt.Errorf("%w: invalid table name %q", ErrInvalid, table)
	}
	if len(fieldsRaw) == 0 {
		return tableSchema{}, fmt.Errorf("%w: table %q requires fields", ErrInvalid, table)
	}
	schema := tableSchema{Table: table, Primary: options.Primary, AutoInc: options.AutoInc, Fields: make(map[string]*fieldDef, len(fieldsRaw)), Indexes: append([]Index(nil), options.Indexes...)}
	for name, raw := range fieldsRaw {
		field, err := parseField(name, raw)
		if err != nil {
			return tableSchema{}, err
		}
		if _, duplicate := schema.Fields[name]; duplicate {
			return tableSchema{}, fmt.Errorf("%w: duplicate field %q", ErrInvalid, name)
		}
		schema.Fields[name] = field
	}
	if schema.Primary == "" {
		if _, ok := schema.Fields["id"]; ok {
			schema.Primary = "id"
		}
	}
	if schema.Primary != "" {
		primary, ok := schema.Fields[schema.Primary]
		if !ok {
			return tableSchema{}, fmt.Errorf("%w: primary field %q is not defined", ErrInvalid, schema.Primary)
		}
		primary.Nullable = false
		if schema.AutoInc && typeCategory(primary.Type) != "integer" {
			return tableSchema{}, fmt.Errorf("%w: autoInc requires an integer primary field", ErrInvalid)
		}
		if schema.AutoInc && primary.Type == "integer" && primary.Default != nil {
			return tableSchema{}, fmt.Errorf("%w: autoInc field cannot define a default", ErrInvalid)
		}
	} else if schema.AutoInc {
		return tableSchema{}, fmt.Errorf("%w: autoInc requires a primary field", ErrInvalid)
	}
	for name, field := range schema.Fields {
		if field.HasDefault {
			if _, err := normalizeValue(field, field.Default); err != nil {
				return tableSchema{}, fmt.Errorf("default for %q: %w", name, err)
			}
		}
		if primary, ok := schema.Fields[schema.Primary]; ok && primary.Name == name && schema.AutoInc {
			field.HasDefault = false
		}
		for _, legacy := range field.Legacy {
			if legacy == name {
				return tableSchema{}, fmt.Errorf("%w: field %q cannot be its own legacy name", ErrInvalid, name)
			}
			if _, conflict := schema.Fields[legacy]; conflict {
				return tableSchema{}, fmt.Errorf("%w: legacy name %q conflicts with a declared field", ErrInvalid, legacy)
			}
		}
	}
	for _, index := range schema.Indexes {
		if len(index.Fields) == 0 {
			return tableSchema{}, fmt.Errorf("%w: index requires fields", ErrInvalid)
		}
		seen := make(map[string]bool)
		for _, name := range index.Fields {
			if _, ok := schema.Fields[name]; !ok {
				return tableSchema{}, fmt.Errorf("%w: index field %q is not defined", ErrInvalid, name)
			}
			if seen[name] {
				return tableSchema{}, fmt.Errorf("%w: duplicate index field %q", ErrInvalid, name)
			}
			seen[name] = true
		}
	}
	return schema, nil
}

func desiredIndexes(schema tableSchema) []Index {
	var out []Index
	seen := make(map[string]bool)
	add := func(index Index) {
		key := strings.Join(index.Fields, "\x00") + fmt.Sprintf("/%t", index.Unique)
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, index)
	}
	for _, name := range sortedFieldNames(schema) {
		field := schema.Fields[name]
		if field.Unique {
			add(Index{Fields: []string{name}, Unique: true})
		} else if field.Index {
			add(Index{Fields: []string{name}})
		}
	}
	for _, index := range schema.Indexes {
		add(index)
	}
	return out
}

func sortedFieldNames(schema tableSchema) []string {
	names := make([]string, 0, len(schema.Fields))
	for name := range schema.Fields {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func sqlType(field *fieldDef, backend storage.Backend) string {
	switch typeCategory(field.Type) {
	case "integer":
		if backend == storage.Postgres {
			return "BIGINT"
		}
		return "INTEGER"
	case "float":
		if backend == storage.Postgres {
			return "DOUBLE PRECISION"
		}
		return "REAL"
	case "boolean":
		if backend == storage.Postgres {
			return "BOOLEAN"
		}
		return "INTEGER"
	default:
		return "TEXT"
	}
}

func defaultSQLLiteral(field *fieldDef, backend storage.Backend) (string, error) {
	if !field.HasDefault {
		return "", nil
	}
	if field.Default == nil {
		return "", nil
	}
	value, err := normalizeValue(field, field.Default)
	if err != nil {
		return "", err
	}
	switch typeCategory(field.Type) {
	case "boolean":
		if backend == storage.Postgres {
			if value.(bool) {
				return "DEFAULT TRUE", nil
			}
			return "DEFAULT FALSE", nil
		}
		if value.(bool) {
			return "DEFAULT 1", nil
		}
		return "DEFAULT 0", nil
	case "integer":
		return "DEFAULT " + strconv.FormatInt(value.(int64), 10), nil
	case "float":
		return "DEFAULT " + strconv.FormatFloat(value.(float64), 'g', -1, 64), nil
	default:
		text, ok := value.(string)
		if !ok {
			return "", ErrInvalid
		}
		return "DEFAULT '" + strings.ReplaceAll(text, "'", "''") + "'", nil
	}
}

func columnDDL(field *fieldDef, primary, autoInc bool, backend storage.Backend) (string, error) {
	if primary && autoInc {
		if backend == storage.SQLite {
			ddl := quoteIdent(field.Name) + " INTEGER PRIMARY KEY AUTOINCREMENT"
			if field.Type == "unsigned" {
				ddl += ` CHECK (` + quoteIdent(field.Name) + ` >= 0)`
			}
			return ddl, nil
		}
		ddl := quoteIdent(field.Name) + " BIGSERIAL PRIMARY KEY"
		if field.Type == "unsigned" {
			ddl += ` CHECK (` + quoteIdent(field.Name) + ` >= 0)`
		}
		return ddl, nil
	}
	ddl := quoteIdent(field.Name) + " " + sqlType(field, backend)
	if primary || !field.Nullable {
		ddl += " NOT NULL"
	}
	if primary {
		ddl += " PRIMARY KEY"
	}
	if field.Type == "unsigned" {
		ddl += ` CHECK (` + quoteIdent(field.Name) + ` >= 0)`
	}
	def, err := defaultSQLLiteral(field, backend)
	if err != nil {
		return "", err
	}
	if def != "" {
		ddl += " " + def
	}
	return ddl, nil
}

func createTableDDL(physical string, schema tableSchema, backend storage.Backend) (string, error) {
	columns := make([]string, 0, len(schema.Fields))
	for _, name := range sortedFieldNames(schema) {
		field := schema.Fields[name]
		primary := schema.Primary == name
		ddl, err := columnDDL(field, primary, primary && schema.AutoInc, backend)
		if err != nil {
			return "", err
		}
		columns = append(columns, ddl)
	}
	return "CREATE TABLE " + quoteIdent(physical) + " (" + strings.Join(columns, ", ") + ")", nil
}

func indexDDL(physical string, index Index) string {
	name := physicalIndex(physical, "idx", index.Fields, index.Unique)
	unique := ""
	if index.Unique {
		unique = "UNIQUE "
	}
	return "CREATE " + unique + "INDEX IF NOT EXISTS " + quoteIdent(name) + " ON " + quoteIdent(physical) + " (" + strings.Join(quotedFields(index.Fields), ", ") + ")"
}

func quotedFields(fields []string) []string {
	out := make([]string, len(fields))
	for i, field := range fields {
		out[i] = quoteIdent(field)
	}
	return out
}

type dbColumn struct {
	name    string
	kind    string
	notNull bool
	pk      int
}

func (s *Service) tableColumns(ctx context.Context, q *gorm.DB, physical string) (map[string]dbColumn, error) {
	columns := make(map[string]dbColumn)
	var query string
	var args []any
	if s.db.Backend == storage.Postgres {
		query = `SELECT column_name, data_type, is_nullable = 'NO' FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = ? ORDER BY ordinal_position`
		args = []any{physical}
	} else {
		query = `PRAGMA table_info(` + quoteIdent(physical) + `)`
	}
	rows, err := q.WithContext(ctx).Raw(query, args...).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		if s.db.Backend == storage.Postgres {
			var column dbColumn
			if err := rows.Scan(&column.name, &column.kind, &column.notNull); err != nil {
				return nil, err
			}
			columns[column.name] = column
			continue
		}
		var cid, notNull, pk int
		var name, kind string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &name, &kind, &notNull, &defaultValue, &pk); err != nil {
			return nil, err
		}
		columns[name] = dbColumn{name: name, kind: kind, notNull: notNull != 0, pk: pk}
	}
	return columns, rows.Err()
}

func physicalColumnMatches(field *fieldDef, kind string, backend storage.Backend) bool {
	return strings.EqualFold(strings.TrimSpace(kind), sqlType(field, backend))
}

func (s *Service) tableExists(ctx context.Context, q *gorm.DB, physical string) (bool, error) {
	var query string
	var args []any
	if s.db.Backend == storage.Postgres {
		query = `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = ?`
		args = []any{physical}
	} else {
		query = `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`
		args = []any{physical}
	}
	var count int64
	if err := q.WithContext(ctx).Raw(query, args...).Scan(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

func (s *Service) indexExists(ctx context.Context, q *gorm.DB, name string) (bool, error) {
	var query string
	var args []any
	if s.db.Backend == storage.Postgres {
		query = `SELECT COUNT(*) FROM pg_catalog.pg_indexes WHERE schemaname = current_schema() AND indexname = ?`
		args = []any{name}
	} else {
		query = `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`
		args = []any{name}
	}
	var count int64
	if err := q.WithContext(ctx).Raw(query, args...).Scan(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

type ownerRow struct {
	InstanceID     string `gorm:"column:instance_id"`
	PluginID       string `gorm:"column:plugin_id"`
	StorageVersion int64  `gorm:"column:storage_version"`
}

type tableRow struct {
	InstanceID   string `gorm:"column:instance_id"`
	PluginID     string `gorm:"column:plugin_id"`
	LogicalName  string `gorm:"column:logical_name"`
	PhysicalName string `gorm:"column:physical_name"`
	SchemaJSON   string `gorm:"column:schema_json"`
}

func loadOwnerTx(ctx context.Context, q *gorm.DB, o owner) (int, bool, error) {
	var row ownerRow
	err := q.WithContext(ctx).Table(metaOwners).Where("instance_id = ? AND plugin_id = ?", o.instance, o.plugin).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return int(row.StorageVersion), true, nil
}

func saveOwnerTx(ctx context.Context, q *gorm.DB, o owner, version int, exists bool) error {
	if exists {
		return q.WithContext(ctx).Table(metaOwners).Where("instance_id = ? AND plugin_id = ?", o.instance, o.plugin).
			Update("storage_version", version).Error
	}
	return q.WithContext(ctx).Table(metaOwners).Create(map[string]any{
		"instance_id": o.instance, "plugin_id": o.plugin, "storage_version": version,
	}).Error
}

func loadTableTx(ctx context.Context, q *gorm.DB, o owner, logical string) (string, *tableSchema, bool, error) {
	var row tableRow
	err := q.WithContext(ctx).Table(metaTables).Where("instance_id = ? AND plugin_id = ? AND logical_name = ?", o.instance, o.plugin, logical).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return physicalTable(o, logical), nil, false, nil
	}
	if err != nil {
		return "", nil, false, err
	}
	schema, err := parseSchemaJSON(row.SchemaJSON)
	if err != nil {
		return "", nil, false, err
	}
	return row.PhysicalName, &schema, true, nil
}

func saveTableTx(ctx context.Context, q *gorm.DB, o owner, logical, physical string, schema tableSchema, exists bool) error {
	encoded, err := encodeSchemaJSON(schema)
	if err != nil {
		return err
	}
	if exists {
		return q.WithContext(ctx).Table(metaTables).Where("instance_id = ? AND plugin_id = ? AND logical_name = ?", o.instance, o.plugin, logical).
			Updates(map[string]any{"physical_name": physical, "schema_json": encoded}).Error
	}
	return q.WithContext(ctx).Table(metaTables).Create(map[string]any{
		"instance_id": o.instance, "plugin_id": o.plugin, "logical_name": logical,
		"physical_name": physical, "schema_json": encoded,
	}).Error
}

func (s *Service) ownerVersion(ctx context.Context, o owner) (int, error) {
	if err := s.ensureMeta(ctx); err != nil {
		return 0, err
	}
	var version int64
	err := s.db.SQL.QueryRowContext(ctx, s.db.Bind(`SELECT storage_version FROM `+metaOwners+` WHERE instance_id=? AND plugin_id=?`), o.instance, o.plugin).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return int(version), nil
}

type builtDeclaration struct {
	tables     []decodedTable
	migrations map[int]Migration
}

type decodedTable struct {
	name   string
	schema tableSchema
}

// ValidateDeclaration structurally validates one plugin-level declaration
// without touching the database.
func ValidateDeclaration(req DeclareRequest) error {
	_, err := buildDeclaration(req)
	return err
}

func buildDeclaration(req DeclareRequest) (*builtDeclaration, error) {
	if req.StorageVersion < 0 {
		return nil, fmt.Errorf("%w: storageVersion must not be negative", ErrInvalid)
	}
	if len(req.Tables) == 0 {
		return nil, fmt.Errorf("%w: storage declaration requires at least one table", ErrInvalid)
	}
	result := &builtDeclaration{migrations: make(map[int]Migration, len(req.Migrations))}
	for _, migration := range req.Migrations {
		if migration.Version < 1 {
			return nil, fmt.Errorf("%w: invalid migration version", ErrInvalid)
		}
		if _, duplicate := result.migrations[migration.Version]; duplicate {
			return nil, fmt.Errorf("%w: duplicate migration version %d", ErrInvalid, migration.Version)
		}
		result.migrations[migration.Version] = migration
	}
	seen := make(map[string]bool, len(req.Tables))
	for _, table := range req.Tables {
		if seen[table.Table] {
			return nil, fmt.Errorf("%w: duplicate table declaration %q", ErrInvalid, table.Table)
		}
		seen[table.Table] = true
		schema, err := buildSchema(table.Table, table.Fields, table.Options)
		if err != nil {
			return nil, err
		}
		result.tables = append(result.tables, decodedTable{name: table.Table, schema: schema})
	}
	return result, nil
}

func (s *Service) define(ctx context.Context, o owner, req DefineRequest) error {
	schema, err := buildSchema(req.Table, req.Fields, req.Options)
	if err != nil {
		return err
	}
	s.defineMu.Lock()
	defer s.defineMu.Unlock()
	if err := s.ensureMeta(ctx); err != nil {
		return err
	}
	g, err := s.engine()
	if err != nil {
		return err
	}
	return g.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return s.quotaTx(ctx, o, tx, func() error {
			stored, exists, err := loadOwnerTx(ctx, tx, o)
			if err != nil {
				return err
			}
			desired := 1
			if stored > 0 {
				desired = stored
			}
			if err := s.reconcileTable(ctx, tx, o, schema.Table, schema, false); err != nil {
				return err
			}
			return saveOwnerTx(ctx, tx, o, desired, exists)
		})
	})
}

func (s *Service) declare(ctx context.Context, o owner, req DeclareRequest) error {
	declaration, err := buildDeclaration(req)
	if err != nil {
		return err
	}
	s.defineMu.Lock()
	defer s.defineMu.Unlock()
	if err := s.ensureMeta(ctx); err != nil {
		return err
	}
	g, err := s.engine()
	if err != nil {
		return err
	}
	// Reject incompatible downgrades before opening any migration transaction.
	stored, err := s.ownerVersion(ctx, o)
	if err != nil {
		return err
	}
	desired := req.StorageVersion
	if desired == 0 {
		desired = 1
		if stored > 0 {
			desired = stored
		}
	}
	if stored > desired {
		return fmt.Errorf("%w: stored %d, requested %d", ErrDowngrade, stored, desired)
	}
	if stored == 0 || stored == desired {
		expected := stored
		return g.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			return s.quotaTx(ctx, o, tx, func() error {
				current, exists, err := loadOwnerTx(ctx, tx, o)
				if err != nil {
					return err
				}
				if current != expected {
					return fmt.Errorf("%w: storage version changed concurrently", ErrMigration)
				}
				for _, table := range declaration.tables {
					if err := s.reconcileTable(ctx, tx, o, table.name, table.schema, false); err != nil {
						return err
					}
				}
				return saveOwnerTx(ctx, tx, o, desired, exists)
			})
		})
	}
	for version := stored + 1; version <= desired; version++ {
		if _, ok := declaration.migrations[version]; !ok {
			return fmt.Errorf("%w: missing explicit migration for storageVersion %d", ErrMigration, version)
		}
	}
	// Each intermediate version commits atomically with its own steps before the
	// next version starts. A later failure retains the last successful version.
	for version := stored + 1; version < desired; version++ {
		expected := version - 1
		migration := declaration.migrations[version]
		if err := g.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			return s.quotaTx(ctx, o, tx, func() error {
				current, exists, err := loadOwnerTx(ctx, tx, o)
				if err != nil {
					return err
				}
				if current != expected {
					return fmt.Errorf("%w: storage version changed concurrently", ErrMigration)
				}
				if err := s.applyMigration(ctx, tx, o, migration); err != nil {
					return err
				}
				return saveOwnerTx(ctx, tx, o, version, exists)
			})
		}); err != nil {
			return err
		}
	}
	// The final version's migration, reconciliation of every declared table
	// (including legacy renames), and the final version are one transaction.
	expected := desired - 1
	finalMigration := declaration.migrations[desired]
	return g.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return s.quotaTx(ctx, o, tx, func() error {
			current, exists, err := loadOwnerTx(ctx, tx, o)
			if err != nil {
				return err
			}
			if current != expected {
				return fmt.Errorf("%w: storage version changed concurrently", ErrMigration)
			}
			if err := s.applyMigration(ctx, tx, o, finalMigration); err != nil {
				return err
			}
			for _, table := range declaration.tables {
				if err := s.reconcileTable(ctx, tx, o, table.name, table.schema, true); err != nil {
					return err
				}
			}
			return saveOwnerTx(ctx, tx, o, desired, exists)
		})
	})
}

func defaultsEqual(a, b *fieldDef) (bool, error) {
	if a.HasDefault != b.HasDefault {
		return false, nil
	}
	if !a.HasDefault {
		return true, nil
	}
	left, err := normalizeValue(a, a.Default)
	if err != nil {
		return false, err
	}
	right, err := normalizeValue(b, b.Default)
	if err != nil {
		return false, err
	}
	return reflect.DeepEqual(left, right), nil
}

func (s *Service) reconcileTable(ctx context.Context, tx *gorm.DB, o owner, logical string, schema tableSchema, versionAdvanced bool) error {
	physical, storedSchema, exists, err := loadTableTx(ctx, tx, o, logical)
	if err != nil {
		return err
	}
	existsInDB, err := s.tableExists(ctx, tx, physical)
	if err != nil {
		return err
	}
	schema.Table = logical
	if !exists {
		if existsInDB {
			return fmt.Errorf("%w: untracked physical table for %q", ErrMigration, logical)
		}
		ddl, err := createTableDDL(physical, schema, s.db.Backend)
		if err != nil {
			return err
		}
		if err := tx.WithContext(ctx).Exec(ddl).Error; err != nil {
			return err
		}
		for _, index := range desiredIndexes(schema) {
			if err := tx.WithContext(ctx).Exec(indexDDL(physical, index)).Error; err != nil {
				return err
			}
		}
		return saveTableTx(ctx, tx, o, logical, physical, schema, false)
	}
	if !existsInDB {
		return fmt.Errorf("%w: catalog table %q has no physical table", ErrMigration, logical)
	}
	columns, err := s.tableColumns(ctx, tx, physical)
	if err != nil {
		return err
	}
	catalog := storedSchema
	// Handle declared legacy renames only when the storage version advanced.
	for _, name := range sortedFieldNames(schema) {
		field := schema.Fields[name]
		if _, ok := catalog.Fields[name]; ok {
			continue
		}
		for _, legacy := range field.Legacy {
			storedField, ok := catalog.Fields[legacy]
			if !ok {
				continue
			}
			if _, inDB := columns[legacy]; !inDB {
				return fmt.Errorf("%w: catalog field %q is missing from the physical table", ErrMigration, legacy)
			}
			if !versionAdvanced {
				return fmt.Errorf("%w: renaming legacy field %q to %q requires a storageVersion bump with an explicit migration", ErrMigration, legacy, name)
			}
			if err := tx.WithContext(ctx).Exec(`ALTER TABLE ` + quoteIdent(physical) + ` RENAME COLUMN ` + quoteIdent(legacy) + ` TO ` + quoteIdent(name)).Error; err != nil {
				return err
			}
			column := columns[legacy]
			column.name = name
			delete(columns, legacy)
			columns[name] = column
			delete(catalog.Fields, legacy)
			renamed := *storedField
			renamed.Name = name
			catalog.Fields[name] = &renamed
			if catalog.Primary == legacy {
				catalog.Primary = name
			}
			break
		}
	}
	// The catalog must describe the actual database before it can be compared
	// with or replaced by the declared schema.
	for name, field := range catalog.Fields {
		column, ok := columns[name]
		if !ok {
			return fmt.Errorf("%w: catalog field %q is missing from the physical table", ErrMigration, name)
		}
		if !physicalColumnMatches(field, column.kind, s.db.Backend) {
			return fmt.Errorf("%w: physical column %q does not match the stored catalog", ErrMigration, name)
		}
	}
	for name := range columns {
		if _, ok := catalog.Fields[name]; !ok {
			return fmt.Errorf("%w: physical column %q is absent from the stored catalog", ErrMigration, name)
		}
	}
	if catalog.Primary != schema.Primary || catalog.AutoInc != schema.AutoInc {
		return fmt.Errorf("%w: primary key or autoInc changes require a matching explicit migration", ErrMigration)
	}
	for name := range catalog.Fields {
		if _, ok := schema.Fields[name]; !ok {
			return fmt.Errorf("%w: field %q is no longer declared; drop it with an explicit versioned migration", ErrMigration, name)
		}
	}
	var rows int64
	hasRows := false
	countRows := func() error {
		if hasRows {
			return nil
		}
		if err := tx.WithContext(ctx).Table(physical).Count(&rows).Error; err != nil {
			return err
		}
		hasRows = true
		return nil
	}
	for _, name := range sortedFieldNames(schema) {
		field := schema.Fields[name]
		storedField, ok := catalog.Fields[name]
		if !ok {
			if !field.Nullable && !field.HasDefault {
				if err := countRows(); err != nil {
					return err
				}
				if rows > 0 {
					return fmt.Errorf("%w: adding non-null field %q without a default requires an explicit migration", ErrMigration, name)
				}
			}
			ddl, err := columnDDL(field, false, false, s.db.Backend)
			if err != nil {
				return err
			}
			if err := tx.WithContext(ctx).Exec(`ALTER TABLE ` + quoteIdent(physical) + ` ADD COLUMN ` + ddl).Error; err != nil {
				return err
			}
			continue
		}
		if storedField.Type != field.Type {
			return fmt.Errorf("%w: field %q logical type change from %s to %s requires an explicit migration", ErrMigration, name, storedField.Type, field.Type)
		}
		if storedField.Nullable != field.Nullable {
			return fmt.Errorf("%w: field %q nullability change requires an explicit migration", ErrMigration, name)
		}
		equal, err := defaultsEqual(storedField, field)
		if err != nil {
			return err
		}
		if !equal {
			return fmt.Errorf("%w: field %q default change requires an explicit migration", ErrMigration, name)
		}
	}
	// Verify the physical table now implements the declared schema exactly.
	columns, err = s.tableColumns(ctx, tx, physical)
	if err != nil {
		return err
	}
	if len(columns) != len(schema.Fields) {
		return fmt.Errorf("%w: physical table %q does not implement the declared schema", ErrMigration, logical)
	}
	for name, field := range schema.Fields {
		column, ok := columns[name]
		if !ok || !physicalColumnMatches(field, column.kind, s.db.Backend) {
			return fmt.Errorf("%w: physical table %q does not implement field %q", ErrMigration, logical, name)
		}
	}
	for _, index := range desiredIndexes(schema) {
		name := physicalIndex(physical, "idx", index.Fields, index.Unique)
		existsIndex, err := s.indexExists(ctx, tx, name)
		if err != nil {
			return err
		}
		if existsIndex {
			continue
		}
		if index.Unique && !versionAdvanced {
			return fmt.Errorf("%w: adding unique index on %s requires a storageVersion bump with an explicit migration", ErrMigration, logical)
		}
		if err := tx.WithContext(ctx).Exec(indexDDL(physical, index)).Error; err != nil {
			return err
		}
	}
	return saveTableTx(ctx, tx, o, logical, physical, schema, true)
}

func (s *Service) applyMigration(ctx context.Context, tx *gorm.DB, o owner, migration Migration) error {
	for _, step := range migration.Steps {
		if err := s.applyMigrationStep(ctx, tx, o, step); err != nil {
			return fmt.Errorf("migration version %d op %q: %w", migration.Version, step.Op, err)
		}
	}
	return nil
}

func (s *Service) applyMigrationStep(ctx context.Context, tx *gorm.DB, o owner, step MigrationStep) error {
	switch step.Op {
	case "dropTable":
		return s.migrateDropTable(ctx, tx, o, step.Table)
	case "dropField":
		return s.migrateDropField(ctx, tx, o, step.Table, step.Field)
	case "addField":
		return s.migrateAddField(ctx, tx, o, step)
	case "renameField":
		return s.migrateRenameField(ctx, tx, o, step.Table, step.From, step.To)
	case "changeType":
		return s.migrateChangeType(ctx, tx, o, step.Table, step.Field, step.Type)
	case "alterField":
		return s.migrateAlterField(ctx, tx, o, step)
	case "setPrimary":
		return s.migrateSetPrimary(ctx, tx, o, step)
	case "transform":
		return s.migrateTransform(ctx, tx, o, step)
	case "createTable":
		options := DefineOptions{}
		if step.Options != nil {
			options = *step.Options
		}
		schema, err := buildSchema(step.Table, step.Fields, options)
		if err != nil {
			return err
		}
		return s.txCreateTable(ctx, tx, o, step.Table, schema)
	case "splitTable":
		return s.migrateSplitTable(ctx, tx, o, step)
	case "mergeTable":
		return s.migrateMergeTable(ctx, tx, o, step)
	default:
		return fmt.Errorf("%w: unknown migration op %q", ErrInvalid, step.Op)
	}
}

func (s *Service) txCreateTable(ctx context.Context, tx *gorm.DB, o owner, logical string, schema tableSchema) error {
	physical, _, exists, err := loadTableTx(ctx, tx, o, logical)
	if err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("%w: table %q already exists", ErrInvalid, logical)
	}
	ddl, err := createTableDDL(physical, schema, s.db.Backend)
	if err != nil {
		return err
	}
	if err := tx.WithContext(ctx).Exec(ddl).Error; err != nil {
		return err
	}
	for _, index := range desiredIndexes(schema) {
		if err := tx.WithContext(ctx).Exec(indexDDL(physical, index)).Error; err != nil {
			return err
		}
	}
	return saveTableTx(ctx, tx, o, logical, physical, schema, false)
}

func (s *Service) migrateDropTable(ctx context.Context, tx *gorm.DB, o owner, table string) error {
	physical, _, exists, err := loadTableTx(ctx, tx, o, table)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if err := tx.WithContext(ctx).Exec(`DROP TABLE ` + quoteIdent(physical)).Error; err != nil {
		return err
	}
	return tx.WithContext(ctx).Table(metaTables).Where("instance_id = ? AND plugin_id = ? AND logical_name = ?", o.instance, o.plugin, table).Delete(&map[string]any{}).Error
}

func (s *Service) migrateDropField(ctx context.Context, tx *gorm.DB, o owner, table, field string) error {
	physical, schema, exists, err := loadTableTx(ctx, tx, o, table)
	if err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	if _, ok := schema.Fields[field]; !ok {
		return fmt.Errorf("%w: unknown field %q", ErrInvalid, field)
	}
	if schema.Primary == field {
		return fmt.Errorf("%w: cannot drop primary field", ErrInvalid)
	}
	var rows []map[string]any
	if err := tx.WithContext(ctx).Table(physical).Find(&rows).Error; err != nil {
		return err
	}
	delete(schema.Fields, field)
	copied := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out := make(map[string]any, len(schema.Fields))
		for name := range schema.Fields {
			if value, ok := row[name]; ok {
				out[name] = value
			}
		}
		copied = append(copied, out)
	}
	return s.rebuildTable(ctx, tx, o, table, *schema, copied)
}

func (s *Service) migrateAddField(ctx context.Context, tx *gorm.DB, o owner, step MigrationStep) error {
	physical, schema, exists, err := loadTableTx(ctx, tx, o, step.Table)
	if err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	var field *fieldDef
	if len(step.Fields) > 0 {
		for name, raw := range step.Fields {
			parsed, err := parseField(name, raw)
			if err != nil {
				return err
			}
			field = parsed
		}
	} else if step.Field != "" && step.Type != "" {
		parsed, err := parseField(step.Field, map[string]any{"type": step.Type, "default": step.Value})
		if err != nil {
			return err
		}
		if step.Value == nil {
			parsed.HasDefault = false
		}
		field = parsed
	}
	if field == nil {
		return fmt.Errorf("%w: addField requires field definition", ErrInvalid)
	}
	if _, duplicate := schema.Fields[field.Name]; duplicate {
		return fmt.Errorf("%w: field %q already exists", ErrInvalid, field.Name)
	}
	ddl, err := columnDDL(field, false, false, s.db.Backend)
	if err != nil {
		return err
	}
	if err := tx.WithContext(ctx).Exec(`ALTER TABLE ` + quoteIdent(physical) + ` ADD COLUMN ` + ddl).Error; err != nil {
		return err
	}
	schema.Fields[field.Name] = field
	return saveTableTx(ctx, tx, o, step.Table, physical, *schema, true)
}

func (s *Service) migrateRenameField(ctx context.Context, tx *gorm.DB, o owner, table, from, to string) error {
	if !identifierPattern.MatchString(to) {
		return ErrInvalid
	}
	physical, schema, exists, err := loadTableTx(ctx, tx, o, table)
	if err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	field, ok := schema.Fields[from]
	if !ok {
		return fmt.Errorf("%w: unknown field %q", ErrInvalid, from)
	}
	if _, duplicate := schema.Fields[to]; duplicate {
		return fmt.Errorf("%w: target field %q exists", ErrInvalid, to)
	}
	if err := tx.WithContext(ctx).Exec(`ALTER TABLE ` + quoteIdent(physical) + ` RENAME COLUMN ` + quoteIdent(from) + ` TO ` + quoteIdent(to)).Error; err != nil {
		return err
	}
	delete(schema.Fields, from)
	field.Name = to
	schema.Fields[to] = field
	if schema.Primary == from {
		schema.Primary = to
	}
	return saveTableTx(ctx, tx, o, table, physical, *schema, true)
}

func (s *Service) migrateChangeType(ctx context.Context, tx *gorm.DB, o owner, table, fieldName, rawType string) error {
	newType, err := canonicalType(rawType)
	if err != nil {
		return err
	}
	physical, schema, exists, err := loadTableTx(ctx, tx, o, table)
	if err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	field, ok := schema.Fields[fieldName]
	if !ok {
		return fmt.Errorf("%w: unknown field %q", ErrInvalid, fieldName)
	}
	oldType := field.Type
	if typeCategory(oldType) == typeCategory(newType) {
		field.Type = newType
		return saveTableTx(ctx, tx, o, table, physical, *schema, true)
	}
	field.Type = newType
	if field.HasDefault && field.Default != nil {
		convertedDefault, err := convertTypeValue(oldType, newType, field.Default)
		if err != nil {
			return err
		}
		if _, err := normalizeValue(field, convertedDefault); err != nil {
			return fmt.Errorf("changeType default for %s: %w", fieldName, err)
		}
		field.Default = convertedDefault
	}
	// Rebuild the table through GORM using the new schema so SQLite and
	// PostgreSQL share identical conversion semantics.
	var rows []map[string]any
	if err := tx.WithContext(ctx).Table(physical).Find(&rows).Error; err != nil {
		return err
	}
	converted := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out := make(map[string]any, len(row))
		for name, value := range row {
			if name == fieldName {
				value, err = convertTypeValue(oldType, newType, value)
				if err != nil {
					return err
				}
				value, err = normalizeValue(field, value)
				if err != nil {
					return fmt.Errorf("changeType %s %s->%s value %#v (%T): %w", fieldName, oldType, newType, value, value, err)
				}
				if typeCategory(field.Type) == "boolean" {
					if b, ok := value.(bool); ok {
						if s.db.Backend == storage.SQLite {
							if b {
								value = int64(1)
							} else {
								value = int64(0)
							}
						}
					}
				} else if field.Type == "json" {
					if text, ok := value.(string); ok {
						value = text
					}
				}
			} else if def, ok := schema.Fields[name]; ok {
				value = toDBValue(def, value)
			}
			out[name] = value
		}
		converted = append(converted, out)
	}
	return s.rebuildTable(ctx, tx, o, table, *schema, converted)
}

func (s *Service) migrateAlterField(ctx context.Context, tx *gorm.DB, o owner, step MigrationStep) error {
	if len(step.Fields) != 1 {
		return fmt.Errorf("%w: alterField requires exactly one field definition", ErrInvalid)
	}
	var fieldName string
	var raw any
	for name, value := range step.Fields {
		fieldName, raw = name, value
	}
	if step.Field != "" && step.Field != fieldName {
		return fmt.Errorf("%w: alterField field mismatch", ErrInvalid)
	}
	physical, schema, exists, err := loadTableTx(ctx, tx, o, step.Table)
	if err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	existing, ok := schema.Fields[fieldName]
	if !ok {
		return fmt.Errorf("%w: unknown field %q", ErrInvalid, fieldName)
	}
	next, err := parseField(fieldName, raw)
	if err != nil {
		return err
	}
	if typeCategory(existing.Type) != typeCategory(next.Type) {
		return fmt.Errorf("%w: alterField cannot change SQL type category; use changeType", ErrMigration)
	}
	if schema.Primary == fieldName {
		next.Nullable = false
		if schema.AutoInc {
			if typeCategory(next.Type) != "integer" {
				return fmt.Errorf("%w: autoInc primary must remain an integer", ErrInvalid)
			}
			next.HasDefault = false
		}
	}
	if next.HasDefault {
		if _, err := normalizeValue(next, next.Default); err != nil {
			return err
		}
	}
	var rows []map[string]any
	if err := tx.WithContext(ctx).Table(physical).Find(&rows).Error; err != nil {
		return err
	}
	schema.Fields[fieldName] = next
	copied := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out := make(map[string]any, len(schema.Fields))
		for name := range schema.Fields {
			if value, ok := row[name]; ok {
				out[name] = value
			}
		}
		copied = append(copied, out)
	}
	return s.rebuildTable(ctx, tx, o, step.Table, *schema, copied)
}

func (s *Service) migrateSetPrimary(ctx context.Context, tx *gorm.DB, o owner, step MigrationStep) error {
	physical, schema, exists, err := loadTableTx(ctx, tx, o, step.Table)
	if err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	fieldName := step.Field
	field, ok := schema.Fields[fieldName]
	if !ok {
		return fmt.Errorf("%w: unknown primary field %q", ErrInvalid, fieldName)
	}
	autoInc := schema.Primary == fieldName && schema.AutoInc
	if step.AutoInc != nil {
		autoInc = *step.AutoInc
	}
	if autoInc && typeCategory(field.Type) != "integer" {
		return fmt.Errorf("%w: autoInc requires an integer primary field", ErrInvalid)
	}
	field.Nullable = false
	if autoInc {
		field.HasDefault = false
	}
	schema.Primary = fieldName
	schema.AutoInc = autoInc
	var rows []map[string]any
	if err := tx.WithContext(ctx).Table(physical).Find(&rows).Error; err != nil {
		return err
	}
	copied := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out := make(map[string]any, len(schema.Fields))
		for name := range schema.Fields {
			if value, ok := row[name]; ok {
				out[name] = value
			}
		}
		copied = append(copied, out)
	}
	return s.rebuildTable(ctx, tx, o, step.Table, *schema, copied)
}

func convertTypeValue(from, to string, value any) (any, error) {
	if value == nil {
		return nil, nil
	}
	if typeCategory(to) == "text" {
		if to == "json" {
			raw, err := json.Marshal(value)
			if err != nil {
				return nil, err
			}
			return string(raw), nil
		}
		return fmt.Sprint(value), nil
	}
	var text string
	switch v := value.(type) {
	case []byte:
		text = string(v)
	case string:
		text = v
	}
	switch typeCategory(to) {
	case "integer":
		if text != "" || from == "string" || from == "text" {
			parsed, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
			if err != nil {
				// Fall back to numeric values below when not a string source.
				text = ""
			} else {
				return parsed, nil
			}
		}
		switch v := value.(type) {
		case int64:
			return v, nil
		case int:
			return int64(v), nil
		case float64:
			if math.Trunc(v) != v {
				return nil, fmt.Errorf("%w: cannot convert fractional value to integer", ErrInvalid)
			}
			return int64(v), nil
		case bool:
			if v {
				return int64(1), nil
			}
			return int64(0), nil
		}
		return nil, fmt.Errorf("%w: cannot convert %T to integer", ErrInvalid, value)
	case "float":
		switch v := value.(type) {
		case int64:
			return float64(v), nil
		case float64:
			return v, nil
		case bool:
			if v {
				return 1.0, nil
			}
			return 0.0, nil
		case string:
			return strconv.ParseFloat(strings.TrimSpace(v), 64)
		default:
			return strconv.ParseFloat(strings.TrimSpace(fmt.Sprint(value)), 64)
		}
	case "boolean":
		switch v := value.(type) {
		case bool:
			return v, nil
		case int64:
			return v != 0, nil
		case float64:
			return v != 0, nil
		case string:
			switch strings.ToLower(strings.TrimSpace(v)) {
			case "true", "1", "yes":
				return true, nil
			case "false", "0", "no":
				return false, nil
			}
		}
		return nil, fmt.Errorf("%w: cannot convert value to boolean", ErrInvalid)
	}
	return value, nil
}

func (s *Service) rebuildTable(ctx context.Context, tx *gorm.DB, o owner, table string, schema tableSchema, rows []map[string]any) error {
	physical, _, exists, err := loadTableTx(ctx, tx, o, table)
	if err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	temp := physical + "_m"
	ddl, err := createTableDDL(temp, schema, s.db.Backend)
	if err != nil {
		return err
	}
	if err := tx.WithContext(ctx).Exec(ddl).Error; err != nil {
		return err
	}
	for _, row := range rows {
		if len(row) == 0 {
			continue
		}
		if err := tx.WithContext(ctx).Table(temp).Create(row).Error; err != nil {
			return err
		}
	}
	if err := tx.WithContext(ctx).Exec(`DROP TABLE ` + quoteIdent(physical)).Error; err != nil {
		return err
	}
	if err := tx.WithContext(ctx).Exec(`ALTER TABLE ` + quoteIdent(temp) + ` RENAME TO ` + quoteIdent(physical)).Error; err != nil {
		return err
	}
	if s.db.Backend == storage.Postgres && schema.AutoInc && schema.Primary != "" {
		// The table rebuild creates a fresh sequence. Advance it past the
		// explicitly copied primary keys so the next insert cannot collide.
		query := `SELECT pg_catalog.setval(pg_catalog.pg_get_serial_sequence(?, ?), COALESCE((SELECT MAX(` + quoteIdent(schema.Primary) + `) FROM ` + quoteIdent(physical) + `), 0) + 1, false)`
		if err := tx.WithContext(ctx).Exec(query, physical, schema.Primary).Error; err != nil {
			return err
		}
	}
	for _, index := range desiredIndexes(schema) {
		if err := tx.WithContext(ctx).Exec(indexDDL(physical, index)).Error; err != nil {
			return err
		}
	}
	return saveTableTx(ctx, tx, o, table, physical, schema, true)
}

func (s *Service) migrateTransform(ctx context.Context, tx *gorm.DB, o owner, step MigrationStep) error {
	physical, schema, exists, err := loadTableTx(ctx, tx, o, step.Table)
	if err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	field, ok := schema.Fields[step.Field]
	if !ok {
		return fmt.Errorf("%w: unknown field %q", ErrInvalid, step.Field)
	}
	if schema.Primary == "" {
		return fmt.Errorf("%w: transform requires a primary field", ErrInvalid)
	}
	var rows []map[string]any
	if err := tx.WithContext(ctx).Table(physical).Find(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		value, err := transformValue(row, field, step)
		if err != nil {
			return err
		}
		if err := tx.WithContext(ctx).Table(physical).Where(quoteIdent(schema.Primary)+" = ?", row[schema.Primary]).
			Update(step.Field, toDBValue(field, value)).Error; err != nil {
			return err
		}
	}
	return nil
}

func transformValue(row map[string]any, field *fieldDef, step MigrationStep) (any, error) {
	raw := row[field.Name]
	var value any
	switch strings.ToLower(step.Action) {
	case "set":
		value = step.Value
	case "copy":
		if step.From == "" {
			return nil, fmt.Errorf("%w: copy requires from", ErrInvalid)
		}
		value = row[step.From]
	case "upper":
		value = strings.ToUpper(fmt.Sprint(raw))
	case "lower":
		value = strings.ToLower(fmt.Sprint(raw))
	case "trim":
		value = strings.TrimSpace(fmt.Sprint(raw))
	case "prefix":
		value = fmt.Sprint(step.Value) + fmt.Sprint(raw)
	case "suffix":
		value = fmt.Sprint(raw) + fmt.Sprint(step.Value)
	case "add":
		delta, err := valueAsFloat(step.Value)
		if err != nil {
			return nil, err
		}
		base, err := valueAsFloat(raw)
		if err != nil {
			return nil, err
		}
		if typeCategory(field.Type) == "integer" {
			value = int64(base + delta)
		} else {
			value = base + delta
		}
	case "multiply":
		factor, err := valueAsFloat(step.Value)
		if err != nil {
			return nil, err
		}
		base, err := valueAsFloat(raw)
		if err != nil {
			return nil, err
		}
		if typeCategory(field.Type) == "integer" {
			value = int64(base * factor)
		} else {
			value = base * factor
		}
	default:
		return nil, fmt.Errorf("%w: unknown transform action %q", ErrInvalid, step.Action)
	}
	if value == nil && field.Nullable {
		return nil, nil
	}
	converted, err := convertTypeValue(field.Type, field.Type, value)
	if err != nil {
		// try direct normalization (e.g. numeric strings)
		if _, err := normalizeValue(field, value); err != nil {
			return nil, fmt.Errorf("transform %s (%T -> %T) field=%s: %w", step.Action, value, converted, field.Type, err)
		}
		return value, nil
	}
	if _, err := normalizeValue(field, converted); err != nil {
		return nil, fmt.Errorf("transform %s set field=%s value=%#v (%T): %w", step.Action, field.Type, converted, converted, err)
	}
	return converted, nil
}

func valueAsFloat(value any) (float64, error) {
	switch v := value.(type) {
	case json.Number:
		return v.Float64()
	case float64:
		return v, nil
	case int64:
		return float64(v), nil
	case int:
		return float64(v), nil
	case string:
		return strconv.ParseFloat(v, 64)
	default:
		return 0, fmt.Errorf("%w: expected number", ErrInvalid)
	}
}

func (s *Service) migrateSplitTable(ctx context.Context, tx *gorm.DB, o owner, step MigrationStep) error {
	source := step.Source
	if source == "" {
		source = step.Table
	}
	target := step.Target
	if source == "" || target == "" || len(step.Fields) == 0 {
		return fmt.Errorf("%w: splitTable requires source, target and fields", ErrInvalid)
	}
	options := DefineOptions{}
	if step.Options != nil {
		options = *step.Options
	}
	targetSchema, err := buildSchema(target, step.Fields, options)
	if err != nil {
		return err
	}
	physicalSource, sourceSchema, exists, err := loadTableTx(ctx, tx, o, source)
	if err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	if err := s.txCreateTable(ctx, tx, o, target, targetSchema); err != nil {
		return err
	}
	physicalTarget, _, _, err := loadTableTx(ctx, tx, o, target)
	if err != nil {
		return err
	}
	var rows []map[string]any
	if err := tx.WithContext(ctx).Table(physicalSource).Find(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		values := make(map[string]any)
		for name := range targetSchema.Fields {
			sourceName := name
			if step.Mapping != nil {
				if mapped, ok := step.Mapping[name]; ok {
					sourceName = mapped
				}
			}
			if _, ok := sourceSchema.Fields[sourceName]; !ok {
				continue
			}
			value := row[sourceName]
			field := targetSchema.Fields[name]
			restored, err := decodeDBValue(field, value)
			if err != nil {
				return err
			}
			values[name] = toDBValue(field, restored)
		}
		if len(values) == 0 {
			continue
		}
		if err := tx.WithContext(ctx).Table(physicalTarget).Create(values).Error; err != nil {
			return err
		}
	}
	return nil
}

type mergeFieldPair struct {
	target, source string
}

type mergeSourcePlan struct {
	logical, physical string
	pairs             []mergeFieldPair
}

func resolveMergeMapping(targetSchema, sourceSchema *tableSchema, mapping map[string]string) ([]mergeFieldPair, error) {
	for targetName, sourceName := range mapping {
		if _, ok := targetSchema.Fields[targetName]; !ok {
			return nil, fmt.Errorf("%w: mergeTable mapping target field %q does not exist", ErrInvalid, targetName)
		}
		if _, ok := sourceSchema.Fields[sourceName]; !ok {
			return nil, fmt.Errorf("%w: mergeTable mapping source field %q does not exist", ErrInvalid, sourceName)
		}
	}
	pairs := make([]mergeFieldPair, 0, len(targetSchema.Fields))
	for _, targetName := range sortedFieldNames(*targetSchema) {
		sourceName := targetName
		if mapping != nil {
			if mapped, ok := mapping[targetName]; ok {
				sourceName = mapped
			}
		}
		if _, ok := sourceSchema.Fields[sourceName]; !ok {
			continue
		}
		pairs = append(pairs, mergeFieldPair{target: targetName, source: sourceName})
	}
	if len(pairs) == 0 {
		return nil, fmt.Errorf("%w: mergeTable has no effective field mapping", ErrInvalid)
	}
	return pairs, nil
}

func (s *Service) migrateMergeTable(ctx context.Context, tx *gorm.DB, o owner, step MigrationStep) error {
	target := step.Target
	if target == "" {
		target = step.Table
	}
	if target == "" || len(step.Sources) == 0 {
		return fmt.Errorf("%w: mergeTable requires target and sources", ErrInvalid)
	}
	physicalTarget, targetSchema, exists, err := loadTableTx(ctx, tx, o, target)
	if err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	seenSources := make(map[string]bool, len(step.Sources))
	plans := make([]mergeSourcePlan, 0, len(step.Sources))
	for _, source := range step.Sources {
		if source == "" || source == target {
			return fmt.Errorf("%w: cannot merge invalid table into target", ErrInvalid)
		}
		if seenSources[source] {
			return fmt.Errorf("%w: duplicate mergeTable source %q", ErrInvalid, source)
		}
		seenSources[source] = true
		physicalSource, sourceSchema, ok, err := loadTableTx(ctx, tx, o, source)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNotFound
		}
		pairs, err := resolveMergeMapping(targetSchema, sourceSchema, step.Mapping)
		if err != nil {
			return err
		}
		plans = append(plans, mergeSourcePlan{logical: source, physical: physicalSource, pairs: pairs})
	}
	for _, plan := range plans {
		var rows []map[string]any
		if err := tx.WithContext(ctx).Table(plan.physical).Find(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			values := make(map[string]any, len(plan.pairs))
			for _, pair := range plan.pairs {
				field := targetSchema.Fields[pair.target]
				restored, err := decodeDBValue(field, row[pair.source])
				if err != nil {
					return err
				}
				values[pair.target] = toDBValue(field, restored)
			}
			if len(values) == 0 {
				continue
			}
			if err := tx.WithContext(ctx).Table(physicalTarget).Create(values).Error; err != nil {
				return err
			}
		}
		if err := tx.WithContext(ctx).Exec(`DROP TABLE ` + quoteIdent(plan.physical)).Error; err != nil {
			return err
		}
		if err := tx.WithContext(ctx).Table(metaTables).Where("instance_id = ? AND plugin_id = ? AND logical_name = ?", o.instance, o.plugin, plan.logical).Delete(&map[string]any{}).Error; err != nil {
			return err
		}
	}
	return nil
}
