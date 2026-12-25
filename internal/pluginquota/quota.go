// Package pluginquota provides trusted, restart-safe quota accounting shared by
// the built-in storage, files and assets services. Limits are host-configured
// and persisted per instance/plugin; guest callers can only consume resources.
package pluginquota

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/jackc/pgx/v5"
)

var (
	// ErrQuotaExceeded reports a growth operation rejected by a configured cap.
	ErrQuotaExceeded = errors.New("plugin resource quota exceeded")
	ErrInvalid       = errors.New("plugin resource quota: invalid request")
)

// Querier is satisfied by both *sql.DB and *sql.Tx so accounting can observe
// uncommitted mutations inside the same transaction.
type Querier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type describeQuerier struct {
	q storage.SQLConnection
}

func pgxModeArgs(args []any) []any {
	out := make([]any, 0, len(args)+1)
	out = append(out, pgx.QueryExecModeDescribeExec)
	return append(out, args...)
}

func (d describeQuerier) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return d.q.QueryContext(ctx, query, pgxModeArgs(args)...)
}

func (d describeQuerier) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return d.q.QueryRowContext(ctx, query, pgxModeArgs(args)...)
}

// PluginUsage is one plugin's accounted resource use. AssetBytes counts every
// owned logical reference; the instance total counts unique physical blobs.
type PluginUsage struct {
	PluginID      string `json:"pluginId"`
	DatabaseBytes int64  `json:"databaseBytes"`
	KVBytes       int64  `json:"kvBytes"`
	FileBytes     int64  `json:"fileBytes"`
	AssetBytes    int64  `json:"assetBytes"`
	TotalBytes    int64  `json:"totalBytes"`
	LimitBytes    int64  `json:"limitBytes"`
}

// Limits is the trusted host view of configured caps. Zero means unlimited.
type Limits struct {
	InstanceBytes int64            `json:"instanceBytes"`
	PluginBytes   map[string]int64 `json:"pluginBytes"`
}

// Snapshot is a consistent trusted view of resource usage and limits.
type Snapshot struct {
	InstanceID         string        `json:"instanceId"`
	InstanceBytes      int64         `json:"instanceBytes"`
	InstanceLimitBytes int64         `json:"instanceLimitBytes"`
	AssetPhysicalBytes int64         `json:"assetPhysicalBytes"`
	Plugins            []PluginUsage `json:"plugins"`
	byPlugin           map[string]PluginUsage
}

type lockKey struct {
	db       *storage.DB
	instance string
}

var instanceLocks sync.Map // lockKey -> *sync.Mutex

func sharedInstanceLock(db *storage.DB, instanceID string) *sync.Mutex {
	key := lockKey{db: db, instance: instanceID}
	actual, _ := instanceLocks.LoadOrStore(key, &sync.Mutex{})
	return actual.(*sync.Mutex)
}

// Manager serializes quota-checked persistent mutations for one instance.
type Manager struct {
	db          *storage.DB
	instanceID  string
	instanceDir string
	lock        *sync.Mutex

	schemaMu    sync.Mutex
	schemaReady bool
}

// NewManager binds quota accounting to one instance's shared database and
// private instance directory. Tables are created lazily on first use.
func NewManager(db *storage.DB, instanceDir, instanceID string) (*Manager, error) {
	if db == nil || db.SQL == nil || strings.TrimSpace(instanceID) == "" ||
		instanceID != strings.TrimSpace(instanceID) || strings.TrimSpace(instanceDir) == "" {
		return nil, ErrInvalid
	}
	if db.Backend != storage.SQLite && db.Backend != storage.Postgres {
		return nil, fmt.Errorf("%w: unsupported backend", ErrInvalid)
	}
	return &Manager{
		db: db, instanceDir: instanceDir, instanceID: instanceID,
		lock: sharedInstanceLock(db, instanceID),
	}, nil
}

// Lock serializes quota-checked mutations across storage, files and assets,
// including across runtime generations of the same instance. Callers must not
// recurse into another quota-checked operation while held.
func (m *Manager) Lock() func() {
	m.lock.Lock()
	return m.lock.Unlock
}

func (m *Manager) baseQuerier() Querier {
	if m.db.Backend == storage.Postgres {
		return describeQuerier{q: m.db.SQL}
	}
	return m.db.SQL
}

// Ensure creates the resource metadata tables if they are missing.
func (m *Manager) Ensure(ctx context.Context) error {
	m.schemaMu.Lock()
	defer m.schemaMu.Unlock()
	if m.schemaReady {
		return nil
	}
	if err := EnsureSchema(ctx, m.db); err != nil {
		return err
	}
	m.schemaReady = true
	return nil
}

// EnsureSchema creates the shared resource metadata tables. It is idempotent
// and safe to call from services that also run without a quota manager.
func EnsureSchema(ctx context.Context, db *storage.DB) error {
	if db == nil || db.SQL == nil {
		return ErrInvalid
	}
	statements := []string{
		`CREATE TABLE IF NOT EXISTS ` + storage.PluginAssetBlobsTable + ` (
			instance_id TEXT NOT NULL, content_hash TEXT NOT NULL,
			size BIGINT NOT NULL, ref_count BIGINT NOT NULL,
			PRIMARY KEY (instance_id, content_hash)
		)`,
		`CREATE TABLE IF NOT EXISTS ` + storage.PluginAssetRefsTable + ` (
			instance_id TEXT NOT NULL, plugin_id TEXT NOT NULL, ref_id TEXT NOT NULL,
			content_hash TEXT NOT NULL, size BIGINT NOT NULL,
			PRIMARY KEY (instance_id, plugin_id, ref_id)
		)`,
		`CREATE TABLE IF NOT EXISTS ` + storage.PluginResourceQuotasTable + ` (
			instance_id TEXT NOT NULL, plugin_id TEXT NOT NULL,
			limit_bytes BIGINT NOT NULL,
			PRIMARY KEY (instance_id, plugin_id)
		)`,
	}
	for _, statement := range statements {
		if _, err := db.SQL.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

// SetInstanceLimit configures the instance-wide cap. Zero means unlimited.
func (m *Manager) SetInstanceLimit(ctx context.Context, bytes int64) error {
	return m.setLimit(ctx, "", bytes)
}

// SetPluginLimit configures one plugin owner's cap. Zero means unlimited.
func (m *Manager) SetPluginLimit(ctx context.Context, pluginID string, bytes int64) error {
	if pluginID == "" || len(pluginID) > 256 || strings.IndexFunc(pluginID, func(r rune) bool {
		return r == 0 || r == '\n' || r == '\r'
	}) >= 0 {
		return ErrInvalid
	}
	return m.setLimit(ctx, pluginID, bytes)
}

func (m *Manager) setLimit(ctx context.Context, pluginID string, bytes int64) error {
	if bytes < 0 {
		return ErrInvalid
	}
	unlock := m.Lock()
	defer unlock()
	if err := m.Ensure(ctx); err != nil {
		return err
	}
	tx, err := m.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, m.db.Bind(`DELETE FROM `+storage.PluginResourceQuotasTable+` WHERE instance_id = ? AND plugin_id = ?`), m.instanceID, pluginID); err != nil {
		return err
	}
	if bytes > 0 {
		if _, err := tx.ExecContext(ctx, m.db.Bind(`INSERT INTO `+storage.PluginResourceQuotasTable+` (instance_id, plugin_id, limit_bytes) VALUES (?, ?, ?)`), m.instanceID, pluginID, bytes); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Limits returns the currently configured limits without scanning data.
func (m *Manager) Limits(ctx context.Context) (Limits, error) {
	unlock := m.Lock()
	defer unlock()
	if err := m.Ensure(ctx); err != nil {
		return Limits{}, err
	}
	return m.readLimits(ctx, m.baseQuerier())
}

func (m *Manager) readLimits(ctx context.Context, q Querier) (Limits, error) {
	limits := Limits{PluginBytes: map[string]int64{}}
	rows, err := q.QueryContext(ctx, m.db.Bind(`SELECT plugin_id, limit_bytes FROM `+storage.PluginResourceQuotasTable+` WHERE instance_id = ?`), m.instanceID)
	if err != nil {
		if isMissingTable(err) {
			return limits, nil
		}
		return Limits{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var pluginID string
		var limit int64
		if err := rows.Scan(&pluginID, &limit); err != nil {
			return Limits{}, err
		}
		if limit <= 0 {
			continue
		}
		if pluginID == "" {
			limits.InstanceBytes = limit
		} else {
			limits.PluginBytes[pluginID] = limit
		}
	}
	return limits, rows.Err()
}

// ApplicableLimitsLocked cheaply returns the instance and owner caps while the
// caller holds Lock and has ensured schema. Zero means that cap is unlimited.
func (m *Manager) ApplicableLimitsLocked(ctx context.Context, owner string) (instanceBytes, pluginBytes int64, err error) {
	if err := m.Ensure(ctx); err != nil {
		return 0, 0, err
	}
	return m.LimitsForQuerier(ctx, m.baseQuerier(), owner)
}

// LimitsForQuerier cheaply queries the applicable caps through a transaction
// querier so schema transactions never need to scan data when uncapped.
func (m *Manager) LimitsForQuerier(ctx context.Context, q Querier, owner string) (instanceBytes, pluginBytes int64, err error) {
	rows, err := q.QueryContext(ctx, m.db.Bind(`SELECT plugin_id, limit_bytes FROM `+storage.PluginResourceQuotasTable+` WHERE instance_id = ? AND plugin_id IN (?, ?)`), m.instanceID, "", owner)
	if err != nil {
		if isMissingTable(err) {
			return 0, 0, nil
		}
		return 0, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var pluginID string
		var limit int64
		if err := rows.Scan(&pluginID, &limit); err != nil {
			return 0, 0, err
		}
		if limit <= 0 {
			continue
		}
		if pluginID == "" {
			instanceBytes = limit
		} else if pluginID == owner {
			pluginBytes = limit
		}
	}
	return instanceBytes, pluginBytes, rows.Err()
}

// Usage returns a consistent trusted usage snapshot for Phase 3C UI/tests.
func (m *Manager) Usage(ctx context.Context) (Snapshot, error) {
	unlock := m.Lock()
	defer unlock()
	if err := m.Ensure(ctx); err != nil {
		return Snapshot{}, err
	}
	return m.compute(ctx, m.baseQuerier())
}

// SnapshotLocked computes usage while the caller holds Lock and has ensured
// schema. It reads committed state through the shared database handle.
func (m *Manager) SnapshotLocked(ctx context.Context) (Snapshot, error) {
	if err := m.Ensure(ctx); err != nil {
		return Snapshot{}, err
	}
	return m.compute(ctx, m.baseQuerier())
}

// UsageInQuerier computes usage through a transaction querier so callers can
// validate a mutation before committing.
func (m *Manager) UsageInQuerier(ctx context.Context, q Querier) (Snapshot, error) {
	return m.compute(ctx, q)
}

// CheckGrowth validates a known-size growth delta before mutating. Zero or
// negative deltas (same-size, shrinking, deletion) are always allowed.
func (m *Manager) CheckGrowth(before Snapshot, owner string, ownerDelta, instanceDelta int64) error {
	if ownerDelta > 0 {
		plugin := before.plugin(owner)
		if plugin.LimitBytes > 0 && plugin.TotalBytes+ownerDelta > plugin.LimitBytes {
			return ErrQuotaExceeded
		}
	}
	if instanceDelta > 0 {
		if before.InstanceLimitBytes > 0 && before.InstanceBytes+instanceDelta > before.InstanceLimitBytes {
			return ErrQuotaExceeded
		}
	}
	return nil
}

// CheckTransition compares before/after usage snapshots. At or over quota,
// reads/deletes/same-size/shrinking transitions are allowed and growth rejected.
func (m *Manager) CheckTransition(owner string, before, after Snapshot) error {
	oldPlugin := before.plugin(owner)
	newPlugin := after.plugin(owner)
	if newPlugin.LimitBytes > 0 && newPlugin.TotalBytes > newPlugin.LimitBytes && newPlugin.TotalBytes > oldPlugin.TotalBytes {
		return ErrQuotaExceeded
	}
	if after.InstanceLimitBytes > 0 && after.InstanceBytes > after.InstanceLimitBytes && after.InstanceBytes > before.InstanceBytes {
		return ErrQuotaExceeded
	}
	return nil
}

func (s Snapshot) plugin(id string) PluginUsage {
	if s.byPlugin != nil {
		if plugin, ok := s.byPlugin[id]; ok {
			return plugin
		}
	}
	for _, plugin := range s.Plugins {
		if plugin.PluginID == id {
			return plugin
		}
	}
	return PluginUsage{PluginID: id}
}

func (m *Manager) compute(ctx context.Context, q Querier) (Snapshot, error) {
	snapshot := Snapshot{InstanceID: m.instanceID, byPlugin: make(map[string]PluginUsage)}
	plugins := make(map[string]*PluginUsage)
	get := func(id string) *PluginUsage {
		if plugin, ok := plugins[id]; ok {
			return plugin
		}
		plugin := &PluginUsage{PluginID: id}
		plugins[id] = plugin
		snapshot.byPlugin[id] = PluginUsage{PluginID: id}
		return plugin
	}

	var totalDatabase, totalKV int64
	tables, err := m.databaseUsage(ctx, q)
	if err != nil {
		return Snapshot{}, err
	}
	for id, size := range tables {
		get(id).DatabaseBytes += size
		totalDatabase += size
	}
	kv, err := m.kvUsage(ctx, q)
	if err != nil {
		return Snapshot{}, err
	}
	for id, size := range kv {
		get(id).KVBytes += size
		totalKV += size
	}
	files, totalFiles, err := m.fileUsage(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	for id, size := range files {
		get(id).FileBytes += size
	}

	assetRefs, physical, err := m.assetUsage(ctx, q)
	if err != nil {
		return Snapshot{}, err
	}
	for id, size := range assetRefs {
		get(id).AssetBytes += size
	}
	limits, err := m.limitUsage(ctx, q)
	if err != nil {
		return Snapshot{}, err
	}
	snapshot.AssetPhysicalBytes = physical
	if limit, ok := limits[""]; ok {
		snapshot.InstanceLimitBytes = limit
	}
	delete(limits, "")
	for id, limit := range limits {
		get(id).LimitBytes = limit
	}

	ids := make([]string, 0, len(plugins))
	for id := range plugins {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	snapshot.Plugins = make([]PluginUsage, 0, len(ids))
	snapshot.InstanceBytes = totalDatabase + totalKV + totalFiles + physical
	for _, id := range ids {
		plugin := plugins[id]
		plugin.TotalBytes = plugin.DatabaseBytes + plugin.KVBytes + plugin.FileBytes + plugin.AssetBytes
		snapshot.Plugins = append(snapshot.Plugins, *plugin)
		snapshot.byPlugin[id] = *plugin
	}
	return snapshot, nil
}

func (m *Manager) databaseUsage(ctx context.Context, q Querier) (map[string]int64, error) {
	result := make(map[string]int64)
	rows, err := q.QueryContext(ctx, m.db.Bind(`SELECT plugin_id, logical_name, physical_name FROM `+storage.PluginStorageTablesTable+` WHERE instance_id = ?`), m.instanceID)
	if err != nil {
		if isMissingTable(err) {
			return result, nil
		}
		return nil, err
	}
	type tableRef struct{ plugin, logical, physical string }
	var refs []tableRef
	for rows.Next() {
		var ref tableRef
		if err := rows.Scan(&ref.plugin, &ref.logical, &ref.physical); err != nil {
			rows.Close()
			return nil, err
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for _, ref := range refs {
		expected := storage.PluginStoragePhysicalTable(m.instanceID, ref.plugin, ref.logical)
		if ref.physical != expected {
			return nil, fmt.Errorf("plugin storage physical table catalog mismatch for %s/%s", ref.plugin, ref.logical)
		}
		size, err := rowBytes(ctx, q, ref.physical)
		if err != nil {
			return nil, err
		}
		result[ref.plugin] += size
	}
	return result, nil
}

func rowBytes(ctx context.Context, q Querier, table string) (int64, error) {
	rows, err := q.QueryContext(ctx, `SELECT * FROM `+quoteIdent(table))
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return 0, err
	}
	values := make([]any, len(columns))
	pointers := make([]any, len(columns))
	for i := range values {
		pointers[i] = &values[i]
	}
	var total int64
	for rows.Next() {
		for i := range values {
			values[i] = nil
		}
		if err := rows.Scan(pointers...); err != nil {
			return 0, err
		}
		for _, value := range values {
			total += valueBytes(value)
		}
	}
	return total, rows.Err()
}

func valueBytes(value any) int64 {
	switch typed := value.(type) {
	case nil:
		return 0
	case string:
		return int64(len(typed))
	case []byte:
		return int64(len(typed))
	case bool:
		return 1
	case int64, int32, int16, int8, int, uint64, uint32, uint16, uint8, uint, float64, float32:
		return 8
	case time.Time:
		return int64(len(typed.UTC().Format(time.RFC3339Nano)))
	default:
		raw, err := json.Marshal(typed)
		if err != nil {
			return 0
		}
		return int64(len(raw))
	}
}

func (m *Manager) kvUsage(ctx context.Context, q Querier) (map[string]int64, error) {
	result := make(map[string]int64)
	rows, err := q.QueryContext(ctx, m.db.Bind(`SELECT plugin_id, value_json FROM `+storage.PluginStorageKVTable+` WHERE instance_id = ?`), m.instanceID)
	if err != nil {
		if isMissingTable(err) {
			return result, nil
		}
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var pluginID, value string
		if err := rows.Scan(&pluginID, &value); err != nil {
			return nil, err
		}
		result[pluginID] += int64(len(value))
	}
	return result, rows.Err()
}

func (m *Manager) fileUsage(ctx context.Context) (map[string]int64, int64, error) {
	result := make(map[string]int64)
	base := filepath.Join(m.instanceDir, "plugin-files")
	entries, err := os.ReadDir(base)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return result, 0, nil
		}
		return nil, 0, err
	}
	var total int64
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		dir := filepath.Join(base, entry.Name())
		var size int64
		err := filepath.WalkDir(dir, func(path string, item fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if errors.Is(walkErr, os.ErrNotExist) {
					return nil
				}
				return walkErr
			}
			if item.Type()&os.ModeSymlink != 0 || item.IsDir() {
				return nil
			}
			info, infoErr := item.Info()
			if infoErr != nil {
				if errors.Is(infoErr, os.ErrNotExist) {
					return nil
				}
				return infoErr
			}
			if info.Mode().IsRegular() {
				size += info.Size()
			}
			return nil
		})
		if err != nil {
			return nil, 0, fmt.Errorf("measure plugin files: %w", err)
		}
		total += size
		if pluginID, err := hex.DecodeString(entry.Name()); err == nil && len(pluginID) > 0 {
			result[string(pluginID)] += size
		}
	}
	return result, total, nil
}

func (m *Manager) assetUsage(ctx context.Context, q Querier) (map[string]int64, int64, error) {
	refs := make(map[string]int64)
	rows, err := q.QueryContext(ctx, m.db.Bind(`SELECT plugin_id, COALESCE(SUM(size), 0) FROM `+storage.PluginAssetRefsTable+` WHERE instance_id = ? GROUP BY plugin_id`), m.instanceID)
	if err != nil {
		if !isMissingTable(err) {
			return nil, 0, err
		}
	} else {
		for rows.Next() {
			var pluginID string
			var size int64
			if err := rows.Scan(&pluginID, &size); err != nil {
				rows.Close()
				return nil, 0, err
			}
			refs[pluginID] += size
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, 0, err
		}
		if err := rows.Close(); err != nil {
			return nil, 0, err
		}
	}
	var physical int64
	err = q.QueryRowContext(ctx, m.db.Bind(`SELECT COALESCE(SUM(size), 0) FROM `+storage.PluginAssetBlobsTable+` WHERE instance_id = ?`), m.instanceID).Scan(&physical)
	if err != nil && !isMissingTable(err) {
		return nil, 0, err
	}
	return refs, physical, nil
}

func (m *Manager) limitUsage(ctx context.Context, q Querier) (map[string]int64, error) {
	result := make(map[string]int64)
	rows, err := q.QueryContext(ctx, m.db.Bind(`SELECT plugin_id, limit_bytes FROM `+storage.PluginResourceQuotasTable+` WHERE instance_id = ?`), m.instanceID)
	if err != nil {
		if isMissingTable(err) {
			return result, nil
		}
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var pluginID string
		var limit int64
		if err := rows.Scan(&pluginID, &limit); err != nil {
			return nil, err
		}
		result[pluginID] = limit
	}
	return result, rows.Err()
}

func isMissingTable(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "no such table") || strings.Contains(message, "does not exist")
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
