package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// Bootstrap keeps the database selection and saved PostgreSQL address in the
// default local SQLite database. Application data lives in the selected DB.
type Bootstrap struct {
	db      *sql.DB
	dataDir string
}

func OpenBootstrap(ctx context.Context, dataDir string) (*Bootstrap, error) {
	dsn, err := sqliteDSN(dataDir, false)
	if err != nil {
		return nil, err
	}
	conn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	conn.SetMaxOpenConns(1)
	if err := conn.PingContext(ctx); err != nil {
		conn.Close()
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS storage_selection (
		id INTEGER PRIMARY KEY CHECK (id = 1), backend TEXT NOT NULL, dsn TEXT NOT NULL
	)`); err != nil {
		conn.Close()
		return nil, err
	}
	return &Bootstrap{db: conn, dataDir: dataDir}, nil
}

func (b *Bootstrap) Close() error {
	if b == nil || b.db == nil {
		return nil
	}
	return b.db.Close()
}

func NormalizeConfig(config Config) (Config, error) {
	config.Backend = Backend(strings.ToLower(strings.TrimSpace(string(config.Backend))))
	config.DSN = strings.TrimSpace(config.DSN)
	if config.Backend == "" {
		config.Backend = SQLite
	}
	switch config.Backend {
	case SQLite:
		config.DSN = ""
	case Postgres:
		if config.DSN == "" {
			return Config{}, errors.New("PostgreSQL connection address is required")
		}
	default:
		return Config{}, fmt.Errorf("unsupported database backend %q", config.Backend)
	}
	return config, nil
}

// LoadBootstrapConfig reads the selection without creating a database or
// bootstrap table. A missing selection defaults to SQLite, as in Load.
func LoadBootstrapConfig(ctx context.Context, dataDir string) (Config, error) {
	exists, err := sqliteDatabaseExists(dataDir)
	if err != nil {
		return Config{}, err
	}
	if !exists {
		return Config{Backend: SQLite}, nil
	}
	db, err := openDatabase(ctx, dataDir, Config{Backend: SQLite}, true)
	if err != nil {
		return Config{}, err
	}
	defer db.Close()
	columns, err := db.tableColumns(ctx, db.SQL, "storage_selection")
	if err != nil {
		return Config{}, err
	}
	if len(columns) == 0 {
		return Config{Backend: SQLite}, nil
	}
	return loadStorageSelection(ctx, db.SQL)
}

func (b *Bootstrap) Load(ctx context.Context) (Config, error) {
	return loadStorageSelection(ctx, b.db)
}

func loadStorageSelection(ctx context.Context, q schemaReader) (Config, error) {
	var config Config
	err := q.QueryRowContext(ctx, `SELECT backend, dsn FROM storage_selection WHERE id = 1`).Scan(&config.Backend, &config.DSN)
	if errors.Is(err, sql.ErrNoRows) {
		return Config{Backend: SQLite}, nil
	}
	if err != nil {
		return Config{}, err
	}
	return NormalizeConfig(config)
}

// SwitchLease serializes changes to the selection with explicit migrations.
type SwitchLease struct {
	bootstrap *Bootstrap
	mu        sync.Mutex
	release   func() error
	closeOnce sync.Once
	closeErr  error
}

func (b *Bootstrap) BeginSwitch(ctx context.Context) (*SwitchLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	release, err := acquireSelectionLease(b.dataDir)
	if err != nil {
		return nil, err
	}
	return &SwitchLease{bootstrap: b, release: release}, nil
}

func (l *SwitchLease) Save(ctx context.Context, config Config) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.release == nil {
		return errors.New("storage selection lease is closed")
	}
	return l.bootstrap.save(ctx, config)
}

func (l *SwitchLease) Close() error {
	l.closeOnce.Do(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.release != nil {
			l.closeErr = l.release()
			l.release = nil
		}
	})
	return l.closeErr
}

func (b *Bootstrap) Save(ctx context.Context, config Config) (err error) {
	lease, err := b.BeginSwitch(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lease.Close()) }()
	return lease.Save(ctx, config)
}

func (b *Bootstrap) save(ctx context.Context, config Config) error {
	dsn := strings.TrimSpace(config.DSN)
	var err error
	config, err = NormalizeConfig(config)
	if err != nil {
		return err
	}
	_, err = b.db.ExecContext(ctx, `INSERT INTO storage_selection(id, backend, dsn)
		VALUES (1, ?, ?) ON CONFLICT(id) DO UPDATE SET backend = excluded.backend,
		dsn = CASE WHEN excluded.dsn <> '' THEN excluded.dsn ELSE storage_selection.dsn END`,
		config.Backend, dsn)
	return err
}

// PostgresDSN returns the saved PostgreSQL address, including when SQLite is selected.
func (b *Bootstrap) PostgresDSN(ctx context.Context) (string, error) {
	var dsn string
	err := b.db.QueryRowContext(ctx, `SELECT dsn FROM storage_selection WHERE id = 1`).Scan(&dsn)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return dsn, err
}
