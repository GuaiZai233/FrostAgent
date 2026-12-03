package storage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestReadSnapshotFailureReleasesTransaction(t *testing.T) {
	for _, backend := range []Backend{SQLite, Postgres} {
		t.Run(string(backend), func(t *testing.T) {
			_, _, db := compatibilityDatabase(t, backend)
			defer db.Close()
			ctx := context.Background()
			failure := errors.New("synthetic export failure")
			var connection SQLConnection
			err := db.ReadSnapshot(ctx, func(view *DB) error {
				connection = view.SQL
				if _, err := view.SQL.ExecContext(ctx, `DELETE FROM instances`); !errors.Is(err, errSnapshotWrite) {
					t.Fatalf("snapshot write: %v", err)
				}
				if _, err := view.SQL.Begin(); !errors.Is(err, errSnapshotWrite) {
					t.Fatalf("snapshot Begin: %v", err)
				}
				if _, err := view.SQL.BeginTx(ctx, nil); !errors.Is(err, errSnapshotWrite) {
					t.Fatalf("snapshot BeginTx: %v", err)
				}
				if err := view.SQL.Close(); !errors.Is(err, errSnapshotWrite) {
					t.Fatalf("snapshot Close: %v", err)
				}
				return view.ReadSnapshot(ctx, func(nested *DB) error {
					if nested != view {
						t.Fatal("nested export opened a separate snapshot")
					}
					if err := nested.SQL.PingContext(ctx); err != nil {
						t.Fatal(err)
					}
					return failure
				})
			})
			if !errors.Is(err, failure) {
				t.Fatalf("export error lost: %v", err)
			}
			if err := connection.PingContext(ctx); !errors.Is(err, sql.ErrTxDone) {
				t.Fatalf("failed export left a live transaction: %v", err)
			}
			compatibilityExec(t, db, `INSERT INTO instances(id,name,created_at) VALUES ('after-failure','Writable','now')`)
			if err := db.ReadSnapshot(ctx, func(view *DB) error { return view.SQL.PingContext(ctx) }); err != nil {
				t.Fatalf("export retry: %v", err)
			}
		})
	}
}

func TestReadSnapshotSQLiteRejectsQueryWrites(t *testing.T) {
	_, _, db := compatibilityDatabase(t, SQLite)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	compatibilityExec(t, db, `INSERT INTO instances(id,name,created_at) VALUES ('synthetic-snapshot','before','now')`)
	const update = `UPDATE instances SET name = ? WHERE id = 'synthetic-snapshot' RETURNING name`
	checkRows := func(rows *sql.Rows, err error) error {
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	err := db.ReadSnapshot(ctx, func(view *DB) error {
		return view.ReadSnapshot(ctx, func(nested *DB) error {
			var name string
			for _, result := range []struct {
				method string
				err    error
			}{
				{"Query", checkRows(nested.SQL.Query(update, "Query"))},
				{"QueryContext", checkRows(nested.SQL.QueryContext(ctx, update, "QueryContext"))},
				{"QueryRow", nested.SQL.QueryRow(update, "QueryRow").Scan(&name)},
				{"QueryRowContext", nested.SQL.QueryRowContext(ctx, update, "QueryRowContext").Scan(&name)},
			} {
				if result.err == nil {
					t.Errorf("%s accepted UPDATE RETURNING", result.method)
				}
			}
			return nil // Finish successfully even if the snapshot accepted a write.
		})
	})
	if err != nil {
		t.Fatalf("finish snapshot: %v", err)
	}
	var name string
	if err := db.SQL.QueryRowContext(ctx, `SELECT name FROM instances WHERE id = 'synthetic-snapshot'`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if name != "before" {
		t.Fatalf("snapshot write persisted: name = %q", name)
	}
	if err := db.SQL.QueryRowContext(ctx, update, "after").Scan(&name); err != nil || name != "after" {
		t.Fatalf("normal write immediately after snapshot: name = %q, err = %v", name, err)
	}
}

func TestReadSnapshotSQLiteRestoresQueryOnly(t *testing.T) {
	failure := errors.New("synthetic snapshot failure")
	for _, tc := range []struct {
		name      string
		queryOnly int
		callback  func(context.CancelFunc) error
		wantErr   error
		wantPanic any
	}{
		{name: "success", callback: func(context.CancelFunc) error { return nil }},
		{name: "success_already_readonly", queryOnly: 1, callback: func(context.CancelFunc) error { return nil }},
		{name: "failure", callback: func(context.CancelFunc) error { return failure }, wantErr: failure},
		{name: "canceled", callback: func(cancel context.CancelFunc) error { cancel(); return context.Canceled }, wantErr: context.Canceled},
		{name: "panic", callback: func(context.CancelFunc) error { panic(failure) }, wantPanic: failure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, db := compatibilityDatabase(t, SQLite)
			if tc.queryOnly == 1 {
				compatibilityExec(t, db, `PRAGMA query_only = ON`)
			}
			checkCtx, checkCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer checkCancel()
			ctx, cancel := context.WithCancel(checkCtx)
			defer cancel()
			var err error
			var gotPanic any
			func() {
				defer func() { gotPanic = recover() }()
				err = db.ReadSnapshot(ctx, func(view *DB) error {
					var queryOnly int
					if err := view.SQL.QueryRowContext(ctx, `PRAGMA query_only`).Scan(&queryOnly); err != nil || queryOnly != 1 {
						t.Fatalf("snapshot query_only = %d, err = %v", queryOnly, err)
					}
					return tc.callback(cancel)
				})
			}()
			if gotPanic != tc.wantPanic || !errors.Is(err, tc.wantErr) {
				t.Fatalf("snapshot err = %v, panic = %v; want err = %v, panic = %v", err, gotPanic, tc.wantErr, tc.wantPanic)
			}
			var queryOnly int
			if err := db.SQL.QueryRowContext(checkCtx, `PRAGMA query_only`).Scan(&queryOnly); err != nil || queryOnly != tc.queryOnly {
				t.Fatalf("restored query_only = %d, err = %v; want %d", queryOnly, err, tc.queryOnly)
			}
		})
	}
}

func TestReadSnapshotSQLitePinsQueryOnlyToSnapshotConnection(t *testing.T) {
	_, _, db := compatibilityDatabase(t, SQLite)
	db.SQL.(*sql.DB).SetMaxOpenConns(2)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.ReadSnapshot(ctx, func(view *DB) error {
		var snapshotOnly, pooledOnly int
		if err := db.SQL.QueryRowContext(ctx, `PRAGMA query_only`).Scan(&pooledOnly); err != nil {
			return err
		}
		if err := view.SQL.QueryRowContext(ctx, `PRAGMA query_only`).Scan(&snapshotOnly); err != nil {
			return err
		}
		if snapshotOnly != 1 || pooledOnly != 0 {
			t.Fatalf("query_only: snapshot = %d, other pooled connection = %d", snapshotOnly, pooledOnly)
		}
		// A connection opened while the original is pinned gets the same
		// settings as one opened to replace a discarded connection.
		var foreignKeys, busyTimeout int
		if err := db.SQL.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil {
			return err
		}
		if err := db.SQL.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&busyTimeout); err != nil {
			return err
		}
		if foreignKeys != 1 || busyTimeout != 10000 {
			t.Fatalf("new connection settings: foreign_keys=%d busy_timeout=%d", foreignKeys, busyTimeout)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestReadSnapshotSQLiteDiscardsConnectionWhenQueryOnlyResetFails(t *testing.T) {
	root, _, db := compatibilityDatabase(t, SQLite)
	resetFailure := errors.New("synthetic query_only reset failure")
	pool := sql.OpenDB(snapshotResetFaultConnector{
		driver: db.SQL.(*sql.DB).Driver(),
		dsn:    filepath.Join(root, "frostagent.db"),
		err:    resetFailure,
	})
	t.Cleanup(func() { pool.Close() })
	pool.SetMaxOpenConns(1)
	wrapped := &DB{SQL: pool, Backend: SQLite}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	callbackFailure := errors.New("synthetic snapshot callback failure")
	err := wrapped.ReadSnapshot(ctx, func(view *DB) error {
		if err := view.SQL.PingContext(ctx); err != nil {
			return err
		}
		return callbackFailure
	})
	if !errors.Is(err, callbackFailure) || !errors.Is(err, resetFailure) {
		t.Fatalf("expected callback and reset errors, got %v", err)
	}
	if n := pool.Stats().OpenConnections; n != 0 {
		t.Fatalf("pool retained %d connections after reset failed", n)
	}
	if _, err := pool.ExecContext(ctx, `INSERT INTO instances(id,name,created_at) VALUES ('after-reset-failure','Writable','now')`); err != nil {
		t.Fatalf("write on replacement connection: %v", err)
	}
}

type snapshotResetFaultConnector struct {
	driver driver.Driver
	dsn    string
	err    error
}

func (c snapshotResetFaultConnector) Driver() driver.Driver { return c.driver }

func (c snapshotResetFaultConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return snapshotResetFaultConn{conn.(snapshotResetDriverConn), c.err}, nil
}

type snapshotResetDriverConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ExecerContext
}

type snapshotResetFaultConn struct {
	snapshotResetDriverConn
	err error
}

func (c snapshotResetFaultConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if query == `PRAGMA query_only = OFF` {
		return nil, c.err
	}
	return c.snapshotResetDriverConn.ExecContext(ctx, query, args)
}

func TestReadSnapshotKeepsCoreAndPayloadConsistent(t *testing.T) {
	for _, backend := range []Backend{SQLite, Postgres} {
		t.Run(string(backend), func(t *testing.T) {
			root, config, db := compatibilityDatabase(t, backend)
			defer db.Close()
			compatibilityExec(t, db, `INSERT INTO instances(id,name,created_at) VALUES ('synthetic-a','before','now')`)
			p := ModulePayload{ModuleID: "future.plugin", RecordID: "one", FormatVersion: 1, Data: []byte("before")}
			p.SHA256 = ModulePayloadDigest(p.Data)
			if err := db.SaveModulePayload(context.Background(), "synthetic-a", p, nil); err != nil {
				t.Fatal(err)
			}
			driver, dsn := "sqlite", filepath.Join(root, "frostagent.db")
			if backend == Postgres {
				driver, dsn = "pgx", config.DSN
			}
			writer, err := sql.Open(driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			err = db.ReadSnapshot(context.Background(), func(view *DB) error {
				if err := view.SQL.PingContext(context.Background()); err != nil {
					return err
				}
				var name string
				if err := view.SQL.QueryRow(`SELECT name FROM instances WHERE id='synthetic-a'`).Scan(&name); err != nil {
					return err
				}
				if name != "before" {
					t.Fatal("unexpected initial name")
				}
				tx, err := writer.Begin()
				if err != nil {
					return err
				}
				defer tx.Rollback()
				if _, err := tx.Exec(`UPDATE instances SET name='after' WHERE id='synthetic-a'`); err != nil {
					return err
				}
				if _, err := tx.Exec(db.Bind(`UPDATE module_payloads SET payload_base64='YWZ0ZXI=',sha256=?`), ModulePayloadDigest([]byte("after"))); err != nil {
					return err
				}
				if err := tx.Commit(); err != nil {
					return err
				}
				rows, err := view.ModulePayloads(context.Background(), "synthetic-a")
				if err != nil {
					return err
				}
				if len(rows) != 1 || string(rows[0].Data) != "before" {
					t.Fatal("snapshot mixed core and payload revisions")
				}
				if _, err := view.SQL.Exec(`DELETE FROM instances`); err == nil {
					t.Fatal("snapshot accepted a write")
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			rows, err := db.ModulePayloads(context.Background(), "synthetic-a")
			if err != nil || len(rows) != 1 || string(rows[0].Data) != "after" {
				t.Fatal("writer update did not persist")
			}
		})
	}
}
