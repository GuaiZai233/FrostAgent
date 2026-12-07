package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	moderncsqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

var (
	errSQLiteWriterInUse = errors.New("another FrostAgent process is using this SQLite database")
	errSelectionInUse    = errors.New("another FrostAgent process is switching or migrating the database")
	sqliteWriterLeases   sync.Map
	selectionLeases      sync.Map
)

func acquireSQLiteLease(dataDir string) (func() error, error) {
	return acquireFileLease(dataDir, "frostagent.db.lock", &sqliteWriterLeases, errSQLiteWriterInUse)
}

// AcquireSelectionLease prevents other startups, switches and explicit
// migrations from changing the selected database while it is being opened.
func AcquireSelectionLease(ctx context.Context, dataDir string) (func() error, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if dataDir != "" {
		if err := os.MkdirAll(dataDir, 0700); err != nil {
			return nil, fmt.Errorf("create database directory: %w", err)
		}
	}
	return acquireSelectionLease(dataDir)
}

func acquireSelectionLease(dataDir string) (func() error, error) {
	return acquireFileLease(dataDir, "frostagent.selection.lock", &selectionLeases, errSelectionInUse)
}

func acquireFileLease(dataDir, filename string, active *sync.Map, inUseErr error) (func() error, error) {
	dir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve lease directory: %w", err)
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve lease directory: %w", err)
	}
	path := filepath.Join(dir, filename)
	if _, held := active.LoadOrStore(path, struct{}{}); held {
		return nil, inUseErr
	}

	// Keep the lock file in place so every process locks the same file, even
	// when one process opens it as another releases its lease.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		active.Delete(path)
		return nil, fmt.Errorf("open lease file: %w", err)
	}
	unlock, err := lockFile(file, inUseErr)
	if err != nil {
		file.Close()
		active.Delete(path)
		return nil, err
	}
	return func() error {
		defer active.Delete(path)
		return errors.Join(unlock(), file.Close())
	}, nil
}

// IsSQLiteReadOnlyRollback reports whether SQLite needs a writable connection
// to roll back a hot journal before it can read the database.
func IsSQLiteReadOnlyRollback(err error) bool {
	var sqlErr *moderncsqlite.Error
	return errors.As(err, &sqlErr) && sqlErr.Code() == sqlite3.SQLITE_READONLY_ROLLBACK
}

// RecoverSQLiteHotJournal lets SQLite recover an existing database while
// holding the same writer lease as startup and explicit migrations.
func RecoverSQLiteHotJournal(ctx context.Context, dataDir string) (err error) {
	exists, err := sqliteDatabaseExists(dataDir)
	if err != nil || !exists {
		return err
	}
	db, err := openDatabase(ctx, dataDir, Config{Backend: SQLite}, false)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	var count int
	if err := db.SQL.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema`).Scan(&count); err != nil {
		return fmt.Errorf("recover SQLite rollback journal: %w", err)
	}
	return nil
}
