package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

const scheduledTasksSchemaVersion = 24

const SchemaVersion = 24

// SupportedSchemaVersion includes the additive layout understood by this build.
const SupportedSchemaVersion = SchemaVersion

type Backend string

const (
	SQLite   Backend = "sqlite"
	Postgres Backend = "postgres"
)

type DB struct {
	skillStates           sync.Map
	EmbeddingStorageReady atomic.Bool
	// CatalogMutationMu protects a full restore from concurrent catalog writes.
	// Acquire it before ModelRouterMu when both are needed.
	CatalogMutationMu sync.Mutex
	// ModelRouterMu serializes shared catalog, credentials and route snapshots.
	ModelRouterMu sync.RWMutex
	SQL           SQLConnection
	Backend       Backend

	pinnedSearchPath   atomic.Value // string, set before the DB is returned to callers
	releaseSQLiteLease func() error
	closeOnce          sync.Once
	closeErr           error
}

type Config struct {
	Backend Backend `json:"backend"`
	DSN     string  `json:"dsn"`
}

func Open(ctx context.Context, dataDir string) (*DB, error) {
	return OpenWithConfig(ctx, dataDir, Config{Backend: SQLite})
}

func OpenWithConfig(ctx context.Context, dataDir string, config Config) (*DB, error) {
	db, err := openDatabase(ctx, dataDir, config, false)
	if err != nil {
		return nil, err
	}
	if db.Backend == SQLite {
		if _, err = db.SQL.ExecContext(ctx, `PRAGMA journal_mode = WAL`); err != nil {
			db.Close()
			return nil, fmt.Errorf("configure SQLite: %w", err)
		}
	}
	if err = db.initSchema(ctx); err != nil {
		db.Close()
		return nil, err
	}
	if err = db.pinApplicationSearchPath(ctx); err != nil {
		db.Close()
		return nil, err
	}
	if err = db.ensureCompatibilityModules(ctx); err != nil {
		db.Close()
		return nil, err
	}
	if err = db.detectEmbeddingStorage(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func sqliteDatabasePath(dataDir string) string {
	return filepath.Join(dataDir, "frostagent.db")
}

func sqliteDSN(dataDir string, readOnly bool) (string, error) {
	path, err := filepath.Abs(sqliteDatabasePath(dataDir))
	if err != nil {
		return "", err
	}
	if !readOnly {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return "", fmt.Errorf("create database directory: %w", err)
		}
	}
	path = filepath.ToSlash(path)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	query := url.Values{"_pragma": {"busy_timeout(10000)", "foreign_keys(1)"}}
	if readOnly {
		query.Set("mode", "ro")
	}
	return (&url.URL{Scheme: "file", Path: path, RawQuery: query.Encode()}).String(), nil
}

// openDatabase connects without initializing the schema. SQLite and PostgreSQL
// writers acquire an application lease before using the database.
func openDatabase(ctx context.Context, dataDir string, config Config, readOnly bool) (*DB, error) {
	config, err := NormalizeConfig(config)
	if err != nil {
		return nil, err
	}
	var conn *sql.DB
	db := &DB{Backend: config.Backend}
	if config.Backend == Postgres {
		config, err := pgx.ParseConfig(config.DSN)
		if err != nil {
			return nil, fmt.Errorf("parse PostgreSQL connection address: %w", err)
		}
		if !readOnly {
			// All application queries use this one physical connection. Every new
			// connection must acquire the lease before database/sql can use it, so a
			// lost backend session cannot reconnect and write without ownership.
			conn = stdlib.OpenDB(*config, stdlib.OptionAfterConnect(func(ctx context.Context, physical *pgx.Conn) error {
				var acquired bool
				if err := physical.QueryRow(ctx, "SELECT pg_try_advisory_lock(736417141)").Scan(&acquired); err != nil {
					return fmt.Errorf("acquire database lease: %w", err)
				}
				if !acquired {
					return errors.New("another FrostAgent process is using this PostgreSQL database")
				}
				return db.restorePinnedSearchPath(ctx, physical)
			}))
		} else {
			conn = stdlib.OpenDB(*config, stdlib.OptionAfterConnect(func(ctx context.Context, physical *pgx.Conn) error {
				if _, err := physical.Exec(ctx, "SET default_transaction_read_only = on"); err != nil {
					return fmt.Errorf("configure read-only database connection: %w", err)
				}
				return db.restorePinnedSearchPath(ctx, physical)
			}))
		}
	} else {
		dsn, err := sqliteDSN(dataDir, readOnly)
		if err != nil {
			return nil, err
		}
		if !readOnly {
			db.releaseSQLiteLease, err = acquireSQLiteLease(dataDir)
			if err != nil {
				return nil, err
			}
		}
		// These settings are connection-local. Apply them to replacements too,
		// including after discarding a connection that failed snapshot cleanup.
		conn, err = sql.Open("sqlite", dsn)
		if err != nil {
			return nil, errors.Join(err, db.Close())
		}
	}
	db.SQL = conn
	conn.SetMaxOpenConns(1)
	conn.SetConnMaxLifetime(0)
	if err := conn.PingContext(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("connect database: %w", err), db.Close())
	}
	return db, nil
}

// pinApplicationSearchPath removes schemas that can shadow application tables
// while leaving later schemas available to compatibility modules.
func (d *DB) pinApplicationSearchPath(ctx context.Context) error {
	if d.Backend != Postgres {
		return nil
	}
	appSchema, err := postgresApplicationSchemaName(ctx, d.SQL)
	if err != nil {
		return fmt.Errorf("find application schema for runtime queries: %w", err)
	}
	rows, err := d.SQL.QueryContext(ctx, `SELECT schema FROM pg_catalog.unnest(pg_catalog.current_schemas(false)) AS schema`)
	if err != nil {
		return fmt.Errorf("read PostgreSQL search path: %w", err)
	}
	defer rows.Close()
	var schemas []string
	for rows.Next() {
		var schema string
		if err := rows.Scan(&schema); err != nil {
			return err
		}
		schemas = append(schemas, schema)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	idx := slices.Index(schemas, appSchema)
	if idx <= 0 {
		return nil
	}
	path := schemas[idx:]
	for i, schema := range path {
		path[i] = quoteSchemaIdentifier(schema)
	}
	pinned := strings.Join(path, ",")
	d.pinnedSearchPath.Store(pinned)
	if _, err := d.SQL.ExecContext(ctx, `SELECT pg_catalog.set_config('search_path', $1, false)`, pinned); err != nil {
		return fmt.Errorf("pin PostgreSQL search path: %w", err)
	}
	return nil
}

func (d *DB) restorePinnedSearchPath(ctx context.Context, physical *pgx.Conn) error {
	if pinned, _ := d.pinnedSearchPath.Load().(string); pinned != "" {
		if _, err := physical.Exec(ctx, `SELECT pg_catalog.set_config('search_path', $1, false)`, pinned); err != nil {
			return fmt.Errorf("restore PostgreSQL search path: %w", err)
		}
	}
	return nil
}

func (d *DB) Close() error {
	if d == nil {
		return nil
	}
	d.closeOnce.Do(func() {
		if d.SQL != nil {
			d.closeErr = d.SQL.Close()
		}
		if d.releaseSQLiteLease != nil {
			d.closeErr = errors.Join(d.closeErr, d.releaseSQLiteLease())
		}
	})
	return d.closeErr
}

func (d *DB) Bind(query string) string {
	if d.Backend != Postgres {
		return query
	}
	var out strings.Builder
	n := 0
	for _, char := range query {
		if char == '?' {
			n++
			fmt.Fprintf(&out, "$%d", n)
		} else {
			out.WriteRune(char)
		}
	}
	return out.String()
}
