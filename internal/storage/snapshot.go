package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
)

type snapshotQueries interface {
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// SQLConnection allows the same readers to run against a single consistent
// transaction during a complete backup. Normal operation uses *sql.DB.
type SQLConnection interface {
	snapshotQueries
	PingContext(context.Context) error
	Exec(string, ...any) (sql.Result, error)
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	Begin() (*sql.Tx, error)
	BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	Close() error
}

var errSnapshotWrite = errors.New("writes are not allowed in a backup snapshot")

type snapshotConnection struct{ snapshotQueries }

func (s snapshotConnection) PingContext(ctx context.Context) error {
	var value int
	return s.QueryRowContext(ctx, `SELECT 1`).Scan(&value)
}

func (snapshotConnection) Exec(string, ...any) (sql.Result, error) { return nil, errSnapshotWrite }
func (snapshotConnection) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return nil, errSnapshotWrite
}
func (snapshotConnection) Begin() (*sql.Tx, error) { return nil, errSnapshotWrite }
func (snapshotConnection) BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error) {
	return nil, errSnapshotWrite
}
func (snapshotConnection) Close() error { return errSnapshotWrite }

// ReadSnapshot owns its connection until fn returns. The view must not escape
// the callback. Its mutexes are separate: database snapshot isolation supplies
// consistency, and it must never wait for a writer holding a live store lock.
// This is for trusted backup readers, not for executing arbitrary SQL.
func (d *DB) ReadSnapshot(ctx context.Context, fn func(*DB) error) (err error) {
	if _, ok := d.SQL.(snapshotConnection); ok {
		return fn(d)
	}
	begin := d.SQL.BeginTx
	if d.Backend == SQLite {
		pool, ok := d.SQL.(interface {
			Conn(context.Context) (*sql.Conn, error)
		})
		if !ok {
			return fmt.Errorf("SQLite backup snapshots require a pinnable connection, got %T", d.SQL)
		}
		conn, connErr := pool.Conn(ctx)
		if connErr != nil {
			return connErr
		}
		defer conn.Close()

		// modernc uses the read-only transaction option to select the BEGIN
		// mode, not to prohibit mutation. query_only guards the query methods
		// too, and is connection-scoped, so pin the connection until it is reset.
		var queryOnly int
		if err := conn.QueryRowContext(ctx, `PRAGMA query_only`).Scan(&queryOnly); err != nil {
			return fmt.Errorf("read SQLite snapshot query_only: %w", err)
		}
		reset := `PRAGMA query_only = OFF`
		if queryOnly != 0 {
			reset = `PRAGMA query_only = ON`
		}
		defer func() {
			// Restore even when the caller's context was canceled. ErrConnDone
			// means database/sql already discarded this pinned connection.
			if _, restoreErr := conn.ExecContext(context.WithoutCancel(ctx), reset); restoreErr != nil && !errors.Is(restoreErr, sql.ErrConnDone) {
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
				err = errors.Join(err, fmt.Errorf("restore SQLite snapshot query_only: %w", restoreErr))
			}
		}()
		if _, err := conn.ExecContext(ctx, `PRAGMA query_only = ON`); err != nil {
			return fmt.Errorf("enable SQLite snapshot query_only: %w", err)
		}
		begin = conn.BeginTx
	}
	tx, err := begin(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	view := &DB{SQL: snapshotConnection{tx}, Backend: d.Backend}
	view.EmbeddingStorageReady.Store(d.EmbeddingStorageReady.Load())
	if err := fn(view); err != nil {
		return err
	}
	return tx.Commit()
}
