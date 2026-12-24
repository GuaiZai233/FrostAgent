package instanceconfig

import (
	"context"
	"errors"
	"fmt"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/joho/godotenv"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
)

// GlobalKeys are owned by the control plane.
var GlobalKeys = map[string]bool{
	"LISTEN_ADDR": true, "WS_LISTEN_ADDR": true,
	"WS_ALLOWED_ORIGINS": true, "HTTP_ALLOWED_ORIGINS": true,
	"ALCYONE_BASE_URL": true, "ALCYONE_SERVICE_TOKEN": true, "ALCYONE_TIMEOUT": true,
	"SANDBOX_ENABLED": true, "SANDBOX_ALLOW_NETWORK": true, "SANDBOX_BASE_URL": true, "SANDBOX_AUTH_TOKEN": true, "SANDBOX_SESSION_NAMESPACE": true,
	"CONTROL_TOKEN": true, "ALLOW_REMOTE_MCP_MANAGEMENT": true, "MCP_ENFORCE_LOCAL_TOKEN": true,
	"DEFAULT_DIALOGUE_TEMPLATE": true,
	"SECURITY_CONTROL_MODE":     true,
}

// InstanceRestartKeys describes instance-scoped Settings RPC writes that
// rebuild the runtime, including keys whose consumers also support live reads.
var InstanceRestartKeys = map[string]bool{
	"ONEBOT_WS_ENABLED": true,
	"ONEBOT_WS_MODE":    true, "ONEBOT_WS_URL": true, "ONEBOT_WS_TOKEN": true,
	"ONEBOT_WS_INBOUND_TOKEN":   true,
	"MEMORY_REFLECTION_TIMEOUT": true, "GROUP_COMPACT_BUFFER_SIZE": true, "GROUP_COMPACT_MAX_BUFFER_SIZE": true, "GROUP_COMPACT_MIN_INTERVAL": true,
	"BILLING_ENABLED": true, "BILLING_HIDE_RECEIPT": true, "BILLING_MAX_OUTPUT_TOKENS": true, "BILLING_SAFETY_MULTIPLIER": true, "BILLING_PROMPT_PRICE_PER_MILLION": true, "BILLING_COMPLETION_PRICE_PER_MILLION": true,
	"SECURITY_GATEWAY_TIMEOUT": true, "SECURITY_CLASSIFIER_TIMEOUT": true,
	"AGENT_MAX_ITERATIONS": true, "ENABLE_EMBEDDING": true,
	"ENABLE_PROACTIVE_AWARENESS": true, "PROACTIVE_AWARENESS_INTERVAL": true,
	"ENABLE_PROACTIVE_AWARENESS_QUIET_HOURS": true, "PROACTIVE_AWARENESS_QUIET_HOURS_START": true, "PROACTIVE_AWARENESS_QUIET_HOURS_END": true,
	"ENABLE_PROACTIVE_AWARENESS_PRIVATE_WHITELIST": true, "PROACTIVE_AWARENESS_PRIVATE_WHITELIST": true,
	"ENABLE_PROACTIVE_AWARENESS_GROUP_WHITELIST": true, "PROACTIVE_AWARENESS_GROUP_WHITELIST": true,
	"ENABLE_MULTI_SEGMENT_REPLY": true, "MULTI_SEGMENT_REPLY_MAX_SEGMENTS": true,
	"DISABLED_TOOLS": true, "BALANCE_QUERY_CONFIG": true, "TIME_SLEEP_TIMEOUT_SECONDS": true, "RICH_IMAGE_THEME_MODE": true,
}

// ControlPlaneRestartKeys retains the legacy Control Plane classification.
// SQL saves apply these settings in-process. The specific effects below are
// independent of whether saving also rebuilds instance runtimes.
var ControlPlaneRestartKeys = map[string]bool{
	// Rebind listeners on address change.
	"LISTEN_ADDR": true, "WS_LISTEN_ADDR": true,
	// Read current origin policy and credentials on management requests.
	"HTTP_ALLOWED_ORIGINS": true, "CONTROL_TOKEN": true,
	// Replace the billing client, update the sandbox snapshot or refresh the controller timeout.
	"ALCYONE_BASE_URL": true, "ALCYONE_SERVICE_TOKEN": true, "ALCYONE_TIMEOUT": true,
	"SANDBOX_BASE_URL": true, "SANDBOX_AUTH_TOKEN": true, "SANDBOX_SESSION_NAMESPACE": true,
	"SECURITY_GATEWAY_TIMEOUT": true, "SECURITY_CLASSIFIER_TIMEOUT": true,
	// Reserved compatibility keys with no effect on management authentication.
	"ALLOW_REMOTE_MCP_MANAGEMENT": true, "MCP_ENFORCE_LOCAL_TOKEN": true,
}

// SharedKeys can be configured at both global (control plane) and instance scopes.
var SharedKeys = map[string]bool{
	"SECURITY_GATEWAY_TIMEOUT":    true,
	"SECURITY_CLASSIFIER_TIMEOUT": true,
}
var keyPattern = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_]*$")

var retiredGlobalKeys = sync.OnceValue(func() map[string]string {
	// Storage validates the same guides before opening the settings table.
	aliases, _ := storage.LegacySettingAliases("global")
	return aliases
})

func isRetiredGlobalKey(key string) bool {
	_, retired := retiredGlobalKeys()[strings.ToUpper(key)]
	return retired
}

type Store struct {
	mu              sync.RWMutex
	path            string
	values          map[string]string
	overrides       map[string]string
	global          bool
	raw             string
	loadErr         error
	accessErr       error
	unconfirmed     bool
	db              *storage.DB
	dbScope         string
	dbID            string
	botLoopRevision uint64
}

// OpenDatabase loads application settings exclusively from SQL. Process
// environment is not used as an application setting source.
func OpenDatabase(db *storage.DB, instanceID string, global bool) (*Store, error) {
	scope := "instance"
	if global {
		scope = "global"
		instanceID = ""
	}
	s := &Store{db: db, dbScope: scope, dbID: instanceID, global: global,
		values: map[string]string{}, overrides: map[string]string{}}
	rows, err := db.SQL.QueryContext(context.Background(), db.Bind(`SELECT key, value FROM settings
		WHERE scope = ? AND instance_id = ?`), scope, instanceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		if isRetiredGlobalKey(key) {
			continue
		}
		if !allowed(key, global) {
			return nil, fmt.Errorf("invalid database setting %q", key)
		}
		s.values[key] = value
	}
	return s, rows.Err()
}

// InitializeInstanceSettings installs the initial editable settings atomically.
func InitializeInstanceSettings(db *storage.DB, instanceID string) error {
	defaults, err := godotenv.Unmarshal(Template)
	if err != nil {
		return err
	}
	tx, err := db.SQL.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for key, value := range defaults {
		if !allowed(key, false) {
			continue
		}
		if _, err := tx.Exec(db.Bind(`INSERT INTO settings(scope, instance_id, key, value)
			VALUES ('instance', ?, ?, ?) ON CONFLICT (scope, instance_id, key) DO NOTHING`),
			instanceID, key, value); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func Open(path string, global bool) (*Store, error) {
	s := &Store{path: path, global: global, values: map[string]string{}, overrides: map[string]string{}}
	if global {
		for key := range GlobalKeys {
			if value, exists := os.LookupEnv(key); exists {
				s.overrides[key] = value
			}
		}
	}
	info, err := os.Stat(path)
	if err == nil {
		if !info.Mode().IsRegular() {
			err = fmt.Errorf("配置路径不是普通文件")
		} else {
			err = os.Chmod(path, 0600)
		}
	}
	if err != nil && !os.IsNotExist(err) {
		s.accessErr = err
		s.loadErr = err
		return s, err
	}
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		raw = nil
		err = nil
	}
	if err != nil {
		s.accessErr = err
		s.loadErr = err
		return s, err
	}
	s.raw = string(raw)
	values, err := godotenv.Unmarshal(string(raw))
	if err != nil {
		s.loadErr = err
		return s, err
	}
	for k := range values {
		if !allowed(k, global) {
			delete(values, k)
		}
	}
	s.values = values
	return s, nil
}
func (s *Store) AccessError() error { s.mu.RLock(); defer s.mu.RUnlock(); return s.accessErr }
func (s *Store) Error() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.errorLocked()
}

func (s *Store) errorLocked() error {
	if s.unconfirmed {
		return ErrStateUnavailable
	}
	return s.loadErr
}
func (s *Store) IsDatabase() bool { return s != nil && s.db != nil }

// BotLoopRevision changes after each successful Bot loop setting mutation.
func (s *Store) BotLoopRevision() uint64 {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.botLoopRevision
}

func botLoopSetting(key string) bool {
	return key == "BOT_LOOP_ENABLED" || key == "BOT_LOOP_USER_IDS" || key == "BOT_LOOP_MAX_TURNS" || key == "BOT_LOOP_MODE"
}

func allowed(k string, global bool) bool {
	if !keyPattern.MatchString(k) {
		return false
	}
	if isRetiredGlobalKey(k) {
		return false
	}
	if SharedKeys[k] {
		return true
	}
	if global {
		return GlobalKeys[k]
	}
	return !GlobalKeys[k] && k != "BRAIN_PATH" && k != "DIALOGUE_PATH" && k != "ONEBOT_WS_PATH"
}
func (s *Store) Get(k string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.getLocked(k)
}

// ReadConfirmed calls read with a consistent view of settings only when the
// store state is confirmed. The getter is valid only inside read, which must
// not block or reenter the store.
func (s *Store) ReadConfirmed(read func(get func(string) string)) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := s.errorLocked(); err != nil {
		return err
	}
	read(s.getLocked)
	return nil
}

// TryRead calls read with a consistent view unless a settings writer is pending.
// The getter is valid only inside read, which must not block or reenter the store.
func (s *Store) TryRead(read func(get func(string) string) bool) bool {
	if !s.mu.TryRLock() {
		return false
	}
	defer s.mu.RUnlock()
	return read(s.getLocked)
}

func (s *Store) getLocked(k string) string {
	// Never authorize a credential whose persisted replacement is unconfirmed.
	if s.unconfirmed && k == "CONTROL_TOKEN" {
		return ""
	}
	if value, exists := s.overrides[k]; exists {
		return value
	}
	return s.values[k]
}
func (s *Store) HasOverride(k string) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, exists := s.overrides[k]
	return exists
}
func (s *Store) Snapshot() map[string]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v := map[string]string{}
	for k, x := range s.values {
		v[k] = x
	}
	for k, x := range s.overrides {
		v[k] = x
	}
	return v
}
func (s *Store) Raw() (string, error) {
	if s.db != nil {
		return "", fmt.Errorf("raw .env settings are unavailable with SQL storage")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.raw, s.accessErr
}
func (s *Store) Update(k, v string, remove bool) error {
	if !allowed(k, s.global) {
		return fmt.Errorf("字段 %s 不属于此配置", k)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updateLocked(k, v, remove)
}

// Transform serializes a read-modify-write with all other writes to this store.
// The callback must not call back into the store.
func (s *Store) Transform(ctx context.Context, key string, transform func(string) (string, error)) error {
	if !allowed(key, s.global) {
		return fmt.Errorf("字段 %s 不属于此配置", key)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unconfirmed {
		return ErrStateUnavailable
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, overridden := s.overrides[key]; overridden {
		return fmt.Errorf("字段 %s 已由进程环境覆盖", key)
	}
	value, err := transform(s.values[key])
	if err != nil {
		return err
	}
	return s.updateLocked(key, value, false)
}

func (s *Store) updateLocked(k, v string, remove bool) error {
	if s.unconfirmed {
		return ErrStateUnavailable
	}
	if s.db != nil {
		if strings.ContainsRune(v, 0) {
			return fmt.Errorf("setting %s contains NUL", k)
		}
		switch k {
		case "ADMIN_QQ_IDS", "QQ_EXTEND_MESSAGES_TARGET_GROUPS", "QQ_EXTEND_MESSAGES_TARGET_USERS":
			// These keys authorize QQ cross-session sends. Keep statement errors
			// separate from commit errors that require a readback under this lock.
			return applyDatabaseChangesLocked(context.Background(), []DatabaseChange{{Store: s, Key: k, Value: v, Clear: remove}},
				map[string]*Store{s.dbScope + "\x00" + s.dbID: s})
		}
		if remove {
			if _, err := s.db.SQL.Exec(s.db.Bind(`DELETE FROM settings WHERE scope = ? AND instance_id = ? AND key = ?`),
				s.dbScope, s.dbID, k); err != nil {
				return err
			}
			delete(s.values, k)
			if botLoopSetting(k) {
				s.botLoopRevision++
			}
			return nil
		}
		if _, err := s.db.SQL.Exec(s.db.Bind(`INSERT INTO settings(scope, instance_id, key, value)
			VALUES (?, ?, ?, ?) ON CONFLICT (scope, instance_id, key) DO UPDATE SET value = excluded.value`),
			s.dbScope, s.dbID, k, v); err != nil {
			return err
		}
		s.values[k] = v
		if botLoopSetting(k) {
			s.botLoopRevision++
		}
		return nil
	}
	if s.loadErr != nil {
		return fmt.Errorf("配置文件不可解析，请通过原始 .env 编辑修复: %w", s.loadErr)
	}
	if strings.ContainsRune(v, 0) || (k != "SYSTEM_PROMPT" && strings.ContainsAny(v, "\r\n")) {
		return fmt.Errorf("字段 %s 不允许 NUL 或换行", k)
	}
	raw, err := MutateEnv(s.raw, k, v, remove)
	if err != nil {
		return err
	}
	next, err := godotenv.Unmarshal(raw)
	if err != nil {
		return err
	}
	value, exists := next[k]
	if (remove && exists) || (!remove && (!exists || value != v)) {
		return fmt.Errorf("字段 %s 无法安全写入配置", k)
	}
	if err = WriteAtomic(s.path, []byte(raw), 0600); err != nil {
		return err
	}
	for key := range next {
		if !allowed(key, s.global) {
			delete(next, key)
		}
	}
	s.values = next
	s.raw = raw
	if botLoopSetting(k) {
		s.botLoopRevision++
	}
	return nil
}

// ReplaceDatabaseSubset atomically replaces only the selected SQL settings.
// Other keys, including secrets, keep their current values.
func (s *Store) ReplaceDatabaseSubset(keys map[string]bool, values map[string]string) error {
	if s.db == nil {
		return fmt.Errorf("SQL settings are unavailable")
	}
	for key := range keys {
		if !allowed(key, s.global) {
			return fmt.Errorf("字段 %s 不属于此配置", key)
		}
	}
	for key, value := range values {
		if !keys[key] || strings.ContainsRune(value, 0) {
			return fmt.Errorf("invalid imported setting %s", key)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unconfirmed {
		return ErrStateUnavailable
	}
	ctx := context.Background()
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for key := range keys {
		if _, err := tx.ExecContext(ctx, s.db.Bind(`DELETE FROM settings WHERE scope = ? AND instance_id = ? AND key = ?`),
			s.dbScope, s.dbID, key); err != nil {
			return err
		}
		if value, exists := values[key]; exists {
			if _, err := tx.ExecContext(ctx, s.db.Bind(`INSERT INTO settings(scope, instance_id, key, value)
				VALUES (?, ?, ?, ?)`), s.dbScope, s.dbID, key, value); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return reconcileCommitError(map[string]*Store{s.dbScope + "\x00" + s.dbID: s}, err)
	}
	for key := range keys {
		delete(s.values, key)
	}
	for key, value := range values {
		s.values[key] = value
	}
	for key := range keys {
		if botLoopSetting(key) {
			s.botLoopRevision++
			break
		}
	}
	return nil
}

func (s *Store) Replace(raw string) error {
	if s.db != nil {
		return fmt.Errorf("raw .env replacement is unavailable with SQL storage")
	}
	next, err := godotenv.Unmarshal(raw)
	if err != nil {
		return err
	}
	for k := range next {
		if !allowed(k, s.global) {
			return fmt.Errorf("字段 %s 不属于此配置", k)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.accessErr != nil {
		return s.accessErr
	}
	if err := WriteAtomic(s.path, []byte(raw), 0600); err != nil {
		return err
	}
	for _, key := range []string{"BOT_LOOP_ENABLED", "BOT_LOOP_USER_IDS", "BOT_LOOP_MAX_TURNS", "BOT_LOOP_MODE"} {
		if s.values[key] != next[key] {
			s.botLoopRevision++
			break
		}
	}
	s.values = next
	s.raw = raw
	s.loadErr = nil
	return nil
}
func WriteAtomic(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".config-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

var syncDirectory = func(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// WriteAtomicDurable reports whether rename committed the new file before a
// possible directory-sync error. Callers must not roll back committed state as
// though the rename never happened.
func WriteAtomicDurable(path string, data []byte, mode os.FileMode) (committed bool, err error) {
	if err = WriteAtomic(path, data, mode); err != nil {
		return false, err
	}
	return true, syncDirectory(filepath.Dir(path))
}

// SyncDirectory makes a newly created child entry durable where supported.
func SyncDirectory(path string) error { return syncDirectory(path) }

const Template = `# Default values for new SQL instances.
BOT_NAME=助手
BOT_ALIASES=Assistant,Bot
ADMIN_QQ_IDS=
SILENT_IGNORE_USER_IDS=
SYSTEM_PROMPT=你是一个乐于助人的助手。
MAX_CONTEXT_MESSAGES=20
# Per-instance persistent log budget (MiB), oldest entries are removed first.
LOG_STORAGE_MIB=128
MEMORY_REFLECTION_TIMEOUT=10m
ENABLE_AT_IN_GROUP_MSG=true
GROUP_REPLY_ON_MENTION=true
ENABLE_REPLY_IN_GROUP_MSG=false
ENABLE_THINKING_STATUS=true
ENABLE_MULTI_SEGMENT_REPLY=false
MULTI_SEGMENT_REPLY_MAX_SEGMENTS=0
ENABLE_QUOTE_TRACE=true
QUOTE_TRACE_DEPTH=5
BOT_LOOP_USER_IDS=
BOT_LOOP_ENABLED=true
BOT_LOOP_MAX_TURNS=3
BOT_LOOP_MODE=soft
ENABLE_PROACTIVE_AWARENESS=false
PROACTIVE_AWARENESS_INTERVAL=30m - 2h
ENABLE_PROACTIVE_AWARENESS_QUIET_HOURS=true
PROACTIVE_AWARENESS_QUIET_HOURS_START=23:00
PROACTIVE_AWARENESS_QUIET_HOURS_END=07:00
ENABLE_PROACTIVE_AWARENESS_PRIVATE_WHITELIST=false
PROACTIVE_AWARENESS_PRIVATE_WHITELIST=
ENABLE_PROACTIVE_AWARENESS_GROUP_WHITELIST=false
PROACTIVE_AWARENESS_GROUP_WHITELIST=
GROUP_COMPACT_BUFFER_SIZE=20
GROUP_COMPACT_MIN_INTERVAL=30s
CHAT_HISTORY_PRIVATE_ENABLED=true
CHAT_HISTORY_GROUP_WHITELIST=
GROUP_RAW_CONTEXT_MAX_CHARS=12000
MEMORY_EXTRACT_BATCH_MIN=3
MEMORY_EXTRACT_BATCH_MAX=5
BILLING_ENABLED=false
BILLING_HIDE_RECEIPT=false
BILLING_MAX_OUTPUT_TOKENS=2048
BILLING_SAFETY_MULTIPLIER=1.2
AGENT_MAX_ITERATIONS=35
ACTIONSCAT_ENABLED=true
STICKER_ACTIVITY=0
STICKER_ACTIVITY_MODE=bot_turns
ENABLE_STICKER_CONFIRM=false
`
