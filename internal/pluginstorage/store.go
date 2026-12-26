// Package pluginstorage implements the built-in storage plugin. It exposes a
// declarative public service over the shared storage.DB connection. Business
// plugins never receive the database handle or raw SQL; every operation is
// scoped by the host-supplied instance and the lifecycle-supplied consumer
// plugin ID.
package pluginstorage

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginquota"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const (
	ServiceName = "storage"
	PluginID    = "storage"

	metaOwners = storage.PluginStorageOwnersTable
	metaTables = storage.PluginStorageTablesTable
	metaKV     = storage.PluginStorageKVTable
)

var (
	ErrInvalid   = errors.New("plugin storage: invalid request")
	ErrNotFound  = errors.New("plugin storage: table is not defined")
	ErrDowngrade = errors.New("plugin storage: storageVersion downgrade is not supported")
	ErrMigration = errors.New("plugin storage: migration required")
)

var identifierPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,47}$`)

type owner struct {
	instance string
	plugin   string
}

// Service is the built-in storage provider. It is safe for concurrent use; the
// single shared database connection serializes SQL statements while schema
// definition and migrations take an additional serialization lock.
type Service struct {
	db         *storage.DB
	instanceID string
	quota      *pluginquota.Manager
	gormMu     sync.Mutex
	gormDB     *sql.DB
	gorm       *gorm.DB
	defineMu   sync.Mutex
	metaMu     sync.Mutex
	metaReady  bool
}

func NewService(db *storage.DB, instanceID string) (*Service, error) {
	return NewServiceWithQuota(db, instanceID, nil)
}

// NewServiceWithQuota binds storage mutations to the instance's shared quota
// accounting manager.
func NewServiceWithQuota(db *storage.DB, instanceID string, quota *pluginquota.Manager) (*Service, error) {
	if db == nil || db.SQL == nil || strings.TrimSpace(instanceID) == "" || instanceID != strings.TrimSpace(instanceID) {
		return nil, ErrInvalid
	}
	if db.Backend != storage.SQLite && db.Backend != storage.Postgres {
		return nil, fmt.Errorf("%w: unsupported backend", ErrInvalid)
	}
	return &Service{db: db, instanceID: instanceID, quota: quota}, nil
}

// engine returns the GORM facade bound to the current shared connection. It is
// initialized lazily so runtime construction stays compatible with temporary
// SQL connection wrappers used by restore/rollback paths; actual data
// operations still require the shared *sql.DB pool.
func (s *Service) engine() (*gorm.DB, error) {
	sqlDB, ok := s.db.SQL.(*sql.DB)
	if !ok || sqlDB == nil {
		return nil, fmt.Errorf("%w: database pool unavailable", ErrInvalid)
	}
	s.gormMu.Lock()
	defer s.gormMu.Unlock()
	if s.gorm != nil && s.gormDB == sqlDB {
		return s.gorm, nil
	}
	var dialector gorm.Dialector
	switch s.db.Backend {
	case storage.SQLite:
		dialector = sqliteDialector{conn: sqlDB}
	case storage.Postgres:
		dialector = postgres.New(postgres.Config{Conn: pgxConnPool{db: sqlDB}})
	default:
		return nil, fmt.Errorf("%w: unsupported backend", ErrInvalid)
	}
	g, err := gorm.Open(dialector, &gorm.Config{
		Logger:                 logger.Default.LogMode(logger.Silent),
		SkipDefaultTransaction: true,
		DisableAutomaticPing:   true,
	})
	if err != nil {
		return nil, err
	}
	s.gorm, s.gormDB = g, sqlDB
	return g, nil
}

func (s *Service) ensureMeta(ctx context.Context) error {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	if s.metaReady {
		return nil
	}
	statements := []string{
		`CREATE TABLE IF NOT EXISTS ` + metaOwners + ` (
			instance_id TEXT NOT NULL, plugin_id TEXT NOT NULL,
			storage_version BIGINT NOT NULL,
			PRIMARY KEY (instance_id, plugin_id)
		)`,
		`CREATE TABLE IF NOT EXISTS ` + metaTables + ` (
			instance_id TEXT NOT NULL, plugin_id TEXT NOT NULL, logical_name TEXT NOT NULL,
			physical_name TEXT NOT NULL, schema_json TEXT NOT NULL,
			PRIMARY KEY (instance_id, plugin_id, logical_name)
		)`,
		`CREATE TABLE IF NOT EXISTS ` + metaKV + ` (
			instance_id TEXT NOT NULL, plugin_id TEXT NOT NULL, key TEXT NOT NULL,
			value_json TEXT NOT NULL,
			PRIMARY KEY (instance_id, plugin_id, key)
		)`,
	}
	for _, statement := range statements {
		if _, err := s.db.SQL.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	s.metaReady = true
	return nil
}

func gormQuerier(tx *gorm.DB) (pluginquota.Querier, error) {
	if tx == nil || tx.Statement == nil {
		return nil, fmt.Errorf("%w: transaction querier unavailable", ErrInvalid)
	}
	if q, ok := tx.Statement.ConnPool.(pluginquota.Querier); ok {
		return q, nil
	}
	return nil, fmt.Errorf("%w: transaction querier unavailable", ErrInvalid)
}

// mutate serializes persistent writes with files/assets quota accounting,
// runs the mutation in one transaction and rejects growth that would exceed a
// configured cap, rolling the transaction back atomically. Uncapped instances
// and owners bypass expensive usage scans entirely.
func (s *Service) mutate(ctx context.Context, o owner, fn func(*gorm.DB) (any, error)) (any, error) {
	if s.quota != nil {
		unlock := s.quota.Lock()
		defer unlock()
	}
	if err := s.ensureMeta(ctx); err != nil {
		return nil, err
	}
	enforce := false
	if s.quota != nil {
		if err := s.quota.Ensure(ctx); err != nil {
			return nil, err
		}
		instanceLimit, pluginLimit, err := s.quota.ApplicableLimitsLocked(ctx, o.plugin)
		if err != nil {
			return nil, err
		}
		enforce = instanceLimit > 0 || pluginLimit > 0
	}
	g, err := s.engine()
	if err != nil {
		return nil, err
	}
	var result any
	err = g.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var before pluginquota.Snapshot
		var q pluginquota.Querier
		if enforce {
			var qerr error
			q, qerr = gormQuerier(tx)
			if qerr != nil {
				return qerr
			}
			before, qerr = s.quota.UsageInQuerier(ctx, q)
			if qerr != nil {
				return qerr
			}
		}
		value, err := fn(tx)
		if err != nil {
			return err
		}
		if enforce {
			after, err := s.quota.UsageInQuerier(ctx, q)
			if err != nil {
				return err
			}
			if err := s.quota.CheckTransition(o.plugin, before, after); err != nil {
				return err
			}
		}
		result = value
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// quotaTx runs one schema transaction body with the same before/after quota
// check used by data mutations, rolling back DDL, data, catalog and version on
// failure. Uncapped instances/owners skip usage scans.
func (s *Service) quotaTx(ctx context.Context, o owner, tx *gorm.DB, mutate func() error) error {
	if s.quota == nil {
		return mutate()
	}
	q, err := gormQuerier(tx)
	if err != nil {
		return err
	}
	instanceLimit, pluginLimit, err := s.quota.LimitsForQuerier(ctx, q, o.plugin)
	if err != nil {
		return err
	}
	if instanceLimit == 0 && pluginLimit == 0 {
		return mutate()
	}
	before, err := s.quota.UsageInQuerier(ctx, q)
	if err != nil {
		return err
	}
	if err := mutate(); err != nil {
		return err
	}
	after, err := s.quota.UsageInQuerier(ctx, q)
	if err != nil {
		return err
	}
	return s.quota.CheckTransition(o.plugin, before, after)
}

func (s *Service) callerOwner(ctx context.Context) (owner, error) {
	caller, ok := pluginlife.ServiceCallerFromContext(ctx)
	if !ok || caller.ConsumerID == "" {
		return owner{}, fmt.Errorf("%w: missing host-supplied caller identity", ErrInvalid)
	}
	return owner{instance: s.instanceID, plugin: caller.ConsumerID}, nil
}

func physicalTable(o owner, logical string) string {
	return storage.PluginStoragePhysicalTable(o.instance, o.plugin, logical)
}

func physicalIndex(physical, kind string, fields []string, unique bool) string {
	return storage.PluginStorageIndexName(physical, kind, fields, unique)
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func decodeInput(input any, dst any) error {
	raw, err := json.Marshal(input)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if decoder.More() {
		return ErrInvalid
	}
	return nil
}

// OperationInput is the wire input shared by Go and controlled TypeScript
// callers. Fields are declarative; owner identity is never accepted from input.
type DefineRequest struct {
	Table   string         `json:"table"`
	Fields  map[string]any `json:"fields"`
	Options DefineOptions  `json:"options,omitempty"`
}

type TableDeclaration struct {
	Table   string         `json:"table"`
	Fields  map[string]any `json:"fields"`
	Options DefineOptions  `json:"options,omitempty"`
}

// DeclareRequest is one plugin-level storage declaration. All tables and the
// sequential migrations belong to the same storageVersion.
type DeclareRequest struct {
	StorageVersion int                `json:"storageVersion"`
	Tables         []TableDeclaration `json:"tables"`
	Migrations     []Migration        `json:"migrations,omitempty"`
}

type DeclareResult struct {
	StorageVersion int `json:"storageVersion"`
}

type DefineOptions struct {
	Primary string  `json:"primary,omitempty"`
	AutoInc bool    `json:"autoInc,omitempty"`
	Indexes []Index `json:"indexes,omitempty"`
}

type Index struct {
	Name   string   `json:"name,omitempty"`
	Fields []string `json:"fields"`
	Unique bool     `json:"unique,omitempty"`
}

type Migration struct {
	Version int             `json:"version"`
	Steps   []MigrationStep `json:"steps"`
}

type MigrationStep struct {
	Op      string            `json:"op"`
	Table   string            `json:"table,omitempty"`
	Target  string            `json:"target,omitempty"`
	Field   string            `json:"field,omitempty"`
	From    string            `json:"from,omitempty"`
	To      string            `json:"to,omitempty"`
	Fields  map[string]any    `json:"fields,omitempty"`
	Mapping map[string]string `json:"mapping,omitempty"`
	Options *DefineOptions    `json:"options,omitempty"`
	Type    string            `json:"type,omitempty"`
	Action  string            `json:"action,omitempty"`
	Value   any               `json:"value,omitempty"`
	Source  string            `json:"source,omitempty"`
	Sources []string          `json:"sources,omitempty"`
	Where   any               `json:"where,omitempty"`
	AutoInc *bool             `json:"autoInc,omitempty"`
}

type CreateRequest struct {
	Table  string         `json:"table"`
	Values map[string]any `json:"values"`
}

type SelectRequest struct {
	Table  string   `json:"table"`
	Fields []string `json:"fields,omitempty"`
	Where  any      `json:"where,omitempty"`
	Order  any      `json:"order,omitempty"`
	Limit  int      `json:"limit,omitempty"`
	Offset int      `json:"offset,omitempty"`
}

type UpdateRequest struct {
	Table  string         `json:"table"`
	Where  any            `json:"where,omitempty"`
	Values map[string]any `json:"values"`
}

type RemoveRequest struct {
	Table string `json:"table"`
	Where any    `json:"where,omitempty"`
}

type AggregateRequest struct {
	Table     string          `json:"table"`
	Where     any             `json:"where,omitempty"`
	Aggregate []AggregateItem `json:"aggregate"`
	GroupBy   []string        `json:"groupBy,omitempty"`
	Order     any             `json:"order,omitempty"`
	Limit     int             `json:"limit,omitempty"`
	Offset    int             `json:"offset,omitempty"`
}

type AggregateItem struct {
	Op    string `json:"op"`
	Field string `json:"field,omitempty"`
	As    string `json:"as,omitempty"`
}

type BatchRequest struct {
	Operations []Operation `json:"operations"`
}

type TransactionRequest struct {
	Operations []Operation `json:"operations"`
}

type Operation struct {
	Op         string          `json:"op"`
	Table      string          `json:"table,omitempty"`
	Values     map[string]any  `json:"values,omitempty"`
	Where      any             `json:"where,omitempty"`
	Fields     []string        `json:"fields,omitempty"`
	Order      any             `json:"order,omitempty"`
	Limit      int             `json:"limit,omitempty"`
	Offset     int             `json:"offset,omitempty"`
	Aggregate  []AggregateItem `json:"aggregate,omitempty"`
	GroupBy    []string        `json:"groupBy,omitempty"`
	Key        string          `json:"key,omitempty"`
	Value      any             `json:"value,omitempty"`
	Operations []Operation     `json:"operations,omitempty"`
}

type KVSetRequest struct {
	Key   string `json:"key"`
	Value any    `json:"value"`
}

type KVGetRequest struct {
	Key string `json:"key"`
}

type KVDeleteRequest struct {
	Key string `json:"key"`
}

type TableSchema struct {
	Table          string `json:"table"`
	StorageVersion int    `json:"storageVersion"`
}

func operationsFor(s *Service) map[string]pluginlife.Handler {
	return map[string]pluginlife.Handler{
		"define":      s.handleDefine,
		"declare":     s.handleDeclare,
		"create":      s.handleCreate,
		"select":      s.handleSelect,
		"update":      s.handleUpdate,
		"remove":      s.handleRemove,
		"aggregate":   s.handleAggregate,
		"batch":       s.handleBatch,
		"transaction": s.handleTransaction,
		"kv_set":      s.handleKVSet,
		"kv_get":      s.handleKVGet,
		"kv_delete":   s.handleKVDelete,
	}
}

func (s *Service) handleDefine(ctx context.Context, input any) (any, error) {
	var req DefineRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	o, err := s.callerOwner(ctx)
	if err != nil {
		return nil, err
	}
	if s.quota != nil {
		unlock := s.quota.Lock()
		defer unlock()
		if err := s.quota.Ensure(ctx); err != nil {
			return nil, err
		}
	}
	if err := s.define(ctx, o, req); err != nil {
		return nil, err
	}
	version, err := s.ownerVersion(ctx, o)
	if err != nil {
		return nil, err
	}
	return TableSchema{Table: req.Table, StorageVersion: version}, nil
}

func (s *Service) handleDeclare(ctx context.Context, input any) (any, error) {
	var req DeclareRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	o, err := s.callerOwner(ctx)
	if err != nil {
		return nil, err
	}
	if s.quota != nil {
		unlock := s.quota.Lock()
		defer unlock()
		if err := s.quota.Ensure(ctx); err != nil {
			return nil, err
		}
	}
	if err := s.declare(ctx, o, req); err != nil {
		return nil, err
	}
	version, err := s.ownerVersion(ctx, o)
	if err != nil {
		return nil, err
	}
	return DeclareResult{StorageVersion: version}, nil
}

func (s *Service) handleCreate(ctx context.Context, input any) (any, error) {
	var req CreateRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	o, err := s.callerOwner(ctx)
	if err != nil {
		return nil, err
	}
	return s.mutate(ctx, o, func(tx *gorm.DB) (any, error) {
		return s.create(ctx, tx, o, req.Table, req.Values)
	})
}

func (s *Service) handleSelect(ctx context.Context, input any) (any, error) {
	var req SelectRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	o, err := s.callerOwner(ctx)
	if err != nil {
		return nil, err
	}
	g, err := s.engine()
	if err != nil {
		return nil, err
	}
	return s.selectRows(ctx, g, o, req)
}

func (s *Service) handleUpdate(ctx context.Context, input any) (any, error) {
	var req UpdateRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	o, err := s.callerOwner(ctx)
	if err != nil {
		return nil, err
	}
	return s.mutate(ctx, o, func(tx *gorm.DB) (any, error) {
		return s.update(ctx, tx, o, req)
	})
}

func (s *Service) handleRemove(ctx context.Context, input any) (any, error) {
	var req RemoveRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	o, err := s.callerOwner(ctx)
	if err != nil {
		return nil, err
	}
	return s.mutate(ctx, o, func(tx *gorm.DB) (any, error) {
		return s.remove(ctx, tx, o, req)
	})
}

func (s *Service) handleAggregate(ctx context.Context, input any) (any, error) {
	var req AggregateRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	o, err := s.callerOwner(ctx)
	if err != nil {
		return nil, err
	}
	g, err := s.engine()
	if err != nil {
		return nil, err
	}
	return s.aggregate(ctx, g, o, req)
}

func (s *Service) handleKVSet(ctx context.Context, input any) (any, error) {
	var req KVSetRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	o, err := s.callerOwner(ctx)
	if err != nil {
		return nil, err
	}
	return s.mutate(ctx, o, func(tx *gorm.DB) (any, error) {
		if err := s.kvSetTx(ctx, tx, o, req.Key, req.Value); err != nil {
			return nil, err
		}
		return true, nil
	})
}

func (s *Service) handleKVGet(ctx context.Context, input any) (any, error) {
	var req KVGetRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	o, err := s.callerOwner(ctx)
	if err != nil {
		return nil, err
	}
	return s.kvGet(ctx, o, req.Key)
}

func (s *Service) handleKVDelete(ctx context.Context, input any) (any, error) {
	var req KVDeleteRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	o, err := s.callerOwner(ctx)
	if err != nil {
		return nil, err
	}
	return s.mutate(ctx, o, func(tx *gorm.DB) (any, error) {
		return s.kvDeleteTx(ctx, tx, o, req.Key)
	})
}

func (s *Service) handleBatch(ctx context.Context, input any) (any, error) {
	var req BatchRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	o, err := s.callerOwner(ctx)
	if err != nil {
		return nil, err
	}
	var results []any
	_, err = s.mutate(ctx, o, func(tx *gorm.DB) (any, error) {
		results = nil
		for _, op := range req.Operations {
			value, err := s.executeOperation(ctx, tx, o, op, false)
			if err != nil {
				return nil, err
			}
			results = append(results, value)
		}
		return map[string]any{"results": results}, nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"results": results}, nil
}

func (s *Service) handleTransaction(ctx context.Context, input any) (any, error) {
	var req TransactionRequest
	if err := decodeInput(input, &req); err != nil {
		return nil, err
	}
	o, err := s.callerOwner(ctx)
	if err != nil {
		return nil, err
	}
	var results []any
	_, err = s.mutate(ctx, o, func(tx *gorm.DB) (any, error) {
		results = nil
		for _, op := range req.Operations {
			value, err := s.executeOperation(ctx, tx, o, op, true)
			if err != nil {
				return nil, err
			}
			results = append(results, value)
		}
		return map[string]any{"results": results}, nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"results": results}, nil
}

func (s *Service) executeOperation(ctx context.Context, tx *gorm.DB, o owner, op Operation, inTransaction bool) (any, error) {
	switch op.Op {
	case "create":
		return s.create(ctx, tx, o, op.Table, op.Values)
	case "select":
		return s.selectRows(ctx, tx, o, SelectRequest{Table: op.Table, Fields: op.Fields, Where: op.Where, Order: op.Order, Limit: op.Limit, Offset: op.Offset})
	case "update":
		return s.update(ctx, tx, o, UpdateRequest{Table: op.Table, Where: op.Where, Values: op.Values})
	case "remove":
		return s.remove(ctx, tx, o, RemoveRequest{Table: op.Table, Where: op.Where})
	case "aggregate":
		return s.aggregate(ctx, tx, o, AggregateRequest{Table: op.Table, Where: op.Where, Aggregate: op.Aggregate, GroupBy: op.GroupBy, Order: op.Order, Limit: op.Limit, Offset: op.Offset})
	case "batch":
		if inTransaction {
			return nil, fmt.Errorf("%w: nested batch", ErrInvalid)
		}
		var results []any
		for _, nested := range op.Operations {
			value, err := s.executeOperation(ctx, tx, o, nested, true)
			if err != nil {
				return nil, err
			}
			results = append(results, value)
		}
		return map[string]any{"results": results}, nil
	case "kv_set":
		if err := s.kvSetTx(ctx, tx, o, op.Key, op.Value); err != nil {
			return nil, err
		}
		return true, nil
	case "kv_delete":
		return s.kvDeleteTx(ctx, tx, o, op.Key)
	case "transaction":
		return nil, fmt.Errorf("%w: nested transaction", ErrInvalid)
	default:
		return nil, fmt.Errorf("%w: unknown operation %q", ErrInvalid, op.Op)
	}
}

func (s *Service) tableOwner(ctx context.Context, o owner, table string) (string, *tableSchema, error) {
	if err := s.ensureMeta(ctx); err != nil {
		return "", nil, err
	}
	var physical, schemaJSON string
	err := s.db.SQL.QueryRowContext(ctx, s.db.Bind(`SELECT physical_name, schema_json FROM `+metaTables+` WHERE instance_id=? AND plugin_id=? AND logical_name=?`), o.instance, o.plugin, table).Scan(&physical, &schemaJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, ErrNotFound
	}
	if err != nil {
		return "", nil, err
	}
	schema, err := parseSchemaJSON(schemaJSON)
	if err != nil {
		return "", nil, err
	}
	return physical, &schema, nil
}

func (s *Service) loadTable(ctx context.Context, o owner, logical string) (string, *tableSchema, error) {
	if !identifierPattern.MatchString(logical) {
		return "", nil, fmt.Errorf("%w: invalid table name", ErrInvalid)
	}
	return s.tableOwner(ctx, o, logical)
}

func (s *Service) deriveTable(ctx context.Context, q *gorm.DB, o owner, table string) (string, *tableSchema, error) {
	if !identifierPattern.MatchString(table) {
		return "", nil, fmt.Errorf("%w: invalid table name", ErrInvalid)
	}
	if err := s.ensureMeta(ctx); err != nil {
		return "", nil, err
	}
	var physical, schemaJSON string
	var row struct {
		PhysicalName string
		SchemaJSON   string
	}
	err := q.WithContext(ctx).Table(metaTables).Select("physical_name, schema_json").
		Where("instance_id = ? AND plugin_id = ? AND logical_name = ?", o.instance, o.plugin, table).
		Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", nil, ErrNotFound
	}
	if err != nil {
		return "", nil, err
	}
	physical, schemaJSON = row.PhysicalName, row.SchemaJSON
	schema, err := parseSchemaJSON(schemaJSON)
	if err != nil {
		return "", nil, err
	}
	return physical, &schema, nil
}

func (s *Service) create(ctx context.Context, tx *gorm.DB, o owner, table string, values map[string]any) (any, error) {
	physical, schema, err := s.deriveTable(ctx, tx, o, table)
	if err != nil {
		return nil, err
	}
	row, err := normalizeValues(schema, values, true)
	if err != nil {
		return nil, err
	}
	// Fill defaults and validate required fields.
	for name, field := range schema.Fields {
		if _, ok := row[name]; ok {
			continue
		}
		if field.HasDefault {
			v, err := normalizeValue(field, field.Default)
			if err != nil {
				return nil, err
			}
			row[name] = v
			continue
		}
		if field.Nullable {
			row[name] = nil
			continue
		}
		if schema.AutoInc && schema.Primary == name {
			continue
		}
		return nil, fmt.Errorf("%w: field %q is required", ErrInvalid, name)
	}
	if len(row) == 0 {
		return nil, fmt.Errorf("%w: no values to insert", ErrInvalid)
	}
	if err := tx.WithContext(ctx).Table(physical).Create(row).Error; err != nil {
		return nil, err
	}
	if schema.Primary != "" && schema.AutoInc {
		if _, ok := row[schema.Primary]; !ok || row[schema.Primary] == nil {
			var id int64
			if s.db.Backend == storage.Postgres {
				if err := tx.WithContext(ctx).Raw(`SELECT currval(pg_catalog.pg_get_serial_sequence(?, ?))`, physical, schema.Primary).Scan(&id).Error; err != nil {
					return nil, err
				}
			} else {
				if err := tx.WithContext(ctx).Raw(`SELECT last_insert_rowid()`).Scan(&id).Error; err != nil {
					return nil, err
				}
			}
			row[schema.Primary] = id
		}
	}
	return rowToOutput(schema, row), nil
}

func (s *Service) selectRows(ctx context.Context, tx *gorm.DB, o owner, req SelectRequest) (any, error) {
	physical, schema, err := s.deriveTable(ctx, tx, o, req.Table)
	if err != nil {
		return nil, err
	}
	if err := validateFieldList(schema, req.Fields); err != nil {
		return nil, err
	}
	whereSQL, args, err := buildWhere(schema, req.Where)
	if err != nil {
		return nil, err
	}
	orderSQL, err := buildOrder(schema, req.Order)
	if err != nil {
		return nil, err
	}
	limit, offset, err := bounds(req.Limit, req.Offset)
	if err != nil {
		return nil, err
	}
	query := tx.WithContext(ctx).Table(physical)
	if whereSQL != "" {
		query = query.Where(whereSQL, args...)
	}
	if orderSQL != "" {
		query = query.Order(orderSQL)
	}
	if limit > 0 {
		query = query.Limit(limit)
	}
	if offset > 0 {
		query = query.Offset(offset)
	}
	var rows []map[string]any
	if err := query.Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		if len(req.Fields) > 0 {
			projected := make(map[string]any, len(req.Fields))
			for _, name := range req.Fields {
				if v, ok := row[name]; ok {
					projected[name] = convertFromDB(schema.Fields[name], v)
				}
			}
			out = append(out, projected)
			continue
		}
		out = append(out, rowToOutput(schema, row))
	}
	return out, nil
}

func (s *Service) update(ctx context.Context, tx *gorm.DB, o owner, req UpdateRequest) (any, error) {
	physical, schema, err := s.deriveTable(ctx, tx, o, req.Table)
	if err != nil {
		return nil, err
	}
	values, err := normalizeValues(schema, req.Values, false)
	if err != nil {
		return nil, err
	}
	if len(values) == 0 {
		return nil, fmt.Errorf("%w: no values to update", ErrInvalid)
	}
	if schema.Primary != "" {
		if _, ok := values[schema.Primary]; ok {
			return nil, fmt.Errorf("%w: primary field %q cannot be updated", ErrInvalid, schema.Primary)
		}
	}
	whereSQL, args, err := buildWhere(schema, req.Where)
	if err != nil {
		return nil, err
	}
	query := tx.WithContext(ctx).Table(physical)
	if whereSQL != "" {
		query = query.Where(whereSQL, args...)
	}
	updates := make(map[string]any, len(values))
	for name, value := range values {
		updates[name] = toDBValue(schema.Fields[name], value)
	}
	result := query.Updates(updates)
	if result.Error != nil {
		return nil, result.Error
	}
	return result.RowsAffected, nil
}

func (s *Service) remove(ctx context.Context, tx *gorm.DB, o owner, req RemoveRequest) (any, error) {
	physical, schema, err := s.deriveTable(ctx, tx, o, req.Table)
	if err != nil {
		return nil, err
	}
	whereSQL, args, err := buildWhere(schema, req.Where)
	if err != nil {
		return nil, err
	}
	query := tx.WithContext(ctx).Table(physical)
	if whereSQL != "" {
		query = query.Where(whereSQL, args...)
	}
	result := query.Delete(&map[string]any{})
	if result.Error != nil {
		return nil, result.Error
	}
	return result.RowsAffected, nil
}

func (s *Service) aggregate(ctx context.Context, tx *gorm.DB, o owner, req AggregateRequest) (any, error) {
	physical, schema, err := s.deriveTable(ctx, tx, o, req.Table)
	if err != nil {
		return nil, err
	}
	if len(req.Aggregate) == 0 {
		return nil, fmt.Errorf("%w: aggregate requires at least one item", ErrInvalid)
	}
	if err := validateFieldList(schema, req.GroupBy); err != nil {
		return nil, err
	}
	selects := make([]string, 0, len(req.GroupBy)+len(req.Aggregate))
	seenAlias := make(map[string]bool)
	for _, group := range req.GroupBy {
		if seenAlias[group] {
			continue
		}
		seenAlias[group] = true
		selects = append(selects, quoteIdent(group)+` AS `+quoteIdent(group))
	}
	for _, item := range req.Aggregate {
		op := strings.ToLower(item.Op)
		if op != "count" && op != "sum" && op != "avg" && op != "min" && op != "max" {
			return nil, fmt.Errorf("%w: unsupported aggregate %q", ErrInvalid, item.Op)
		}
		field := item.Field
		if op == "count" && field == "" {
			field = "*"
		} else if !schema.Fields[field].valid() {
			return nil, fmt.Errorf("%w: unknown field %q", ErrInvalid, field)
		}
		alias := item.As
		if alias == "" {
			if field == "*" {
				alias = "count"
			} else {
				alias = op + "_" + field
			}
		}
		if !identifierPattern.MatchString(alias) {
			return nil, fmt.Errorf("%w: invalid aggregate alias", ErrInvalid)
		}
		if seenAlias[alias] {
			return nil, fmt.Errorf("%w: duplicate aggregate alias %q", ErrInvalid, alias)
		}
		seenAlias[alias] = true
		arg := "*"
		if field != "*" {
			arg = quoteIdent(field)
		}
		selects = append(selects, strings.ToUpper(op)+`(`+arg+`) AS `+quoteIdent(alias))
	}
	whereSQL, args, err := buildWhere(schema, req.Where)
	if err != nil {
		return nil, err
	}
	orderSQL, err := buildOrder(schema, req.Order)
	if err != nil {
		return nil, err
	}
	limit, offset, err := bounds(req.Limit, req.Offset)
	if err != nil {
		return nil, err
	}
	query := tx.WithContext(ctx).Table(physical).Select(strings.Join(selects, ", "))
	if whereSQL != "" {
		query = query.Where(whereSQL, args...)
	}
	if len(req.GroupBy) > 0 {
		query = query.Group(strings.Join(quotedFields(req.GroupBy), ", "))
	}
	if orderSQL != "" {
		query = query.Order(orderSQL)
	}
	if limit > 0 {
		query = query.Limit(limit)
	}
	if offset > 0 {
		query = query.Offset(offset)
	}
	var rows []map[string]any
	if err := query.Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(req.GroupBy) == 0 {
		if len(rows) == 0 {
			return map[string]any{}, nil
		}
		return normalizeAggregateRow(rows[0]), nil
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out = append(out, normalizeAggregateRow(row))
	}
	return out, nil
}

func normalizeAggregateRow(row map[string]any) map[string]any {
	out := make(map[string]any, len(row))
	for k, v := range row {
		out[k] = normalizeJSONNumber(v)
	}
	return out
}

func (s *Service) kvSet(ctx context.Context, o owner, key string, value any) error {
	if err := s.ensureMeta(ctx); err != nil {
		return err
	}
	g, err := s.engine()
	if err != nil {
		return err
	}
	return g.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return s.kvSetTx(ctx, tx, o, key, value)
	})
}

func (s *Service) kvSetTx(ctx context.Context, tx *gorm.DB, o owner, key string, value any) error {
	if err := validateKVKey(key); err != nil {
		return err
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	_, exists, err := loadOwnerTx(ctx, tx, o)
	if err != nil {
		return err
	}
	if !exists {
		if err := saveOwnerTx(ctx, tx, o, 0, false); err != nil {
			return err
		}
	}
	var count int64
	if err := tx.WithContext(ctx).Table(metaKV).Where("instance_id = ? AND plugin_id = ? AND key = ?", o.instance, o.plugin, key).Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return tx.WithContext(ctx).Table(metaKV).Where("instance_id = ? AND plugin_id = ? AND key = ?", o.instance, o.plugin, key).
			Update("value_json", string(raw)).Error
	}
	return tx.WithContext(ctx).Table(metaKV).Create(map[string]any{
		"instance_id": o.instance, "plugin_id": o.plugin, "key": key, "value_json": string(raw),
	}).Error
}

func (s *Service) kvGet(ctx context.Context, o owner, key string) (any, error) {
	if err := s.ensureMeta(ctx); err != nil {
		return nil, err
	}
	if err := validateKVKey(key); err != nil {
		return nil, err
	}
	var raw string
	err := s.db.SQL.QueryRowContext(ctx, s.db.Bind(`SELECT value_json FROM `+metaKV+` WHERE instance_id=? AND plugin_id=? AND key=?`), o.instance, o.plugin, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return nil, err
	}
	return value, nil
}

func (s *Service) kvDelete(ctx context.Context, o owner, key string) (any, error) {
	if err := s.ensureMeta(ctx); err != nil {
		return nil, err
	}
	g, err := s.engine()
	if err != nil {
		return nil, err
	}
	return s.kvDeleteTx(ctx, g.WithContext(ctx), o, key)
}

func (s *Service) kvDeleteTx(ctx context.Context, tx *gorm.DB, o owner, key string) (any, error) {
	if err := validateKVKey(key); err != nil {
		return nil, err
	}
	result := tx.WithContext(ctx).Table(metaKV).Where("instance_id = ? AND plugin_id = ? AND key = ?", o.instance, o.plugin, key).Delete(&map[string]any{})
	if result.Error != nil {
		return nil, result.Error
	}
	return result.RowsAffected, nil
}

func validateKVKey(key string) error {
	if key == "" || len(key) > 256 || strings.IndexFunc(key, func(r rune) bool { return r == 0 }) >= 0 {
		return fmt.Errorf("%w: invalid kv key", ErrInvalid)
	}
	return nil
}
