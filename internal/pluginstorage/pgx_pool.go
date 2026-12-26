package pluginstorage

import (
	"context"
	"database/sql"

	"github.com/jackc/pgx/v5"
	"gorm.io/gorm"
)

// pgxConnPool scopes PostgreSQL statement handling to storage-plugin queries.
// It passes pgx.QueryExecModeDescribeExec as a driver option so live schema
// changes on the shared pooled connection never reuse stale cached result
// types, without changing the execution mode for other database users.
type pgxConnPool struct {
	db *sql.DB
}

func pgxModeArgs(args []any) []any {
	out := make([]any, 0, len(args)+1)
	out = append(out, pgx.QueryExecModeDescribeExec)
	return append(out, args...)
}

func (p pgxConnPool) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	return p.db.PrepareContext(ctx, query)
}

func (p pgxConnPool) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return p.db.ExecContext(ctx, query, pgxModeArgs(args)...)
}

func (p pgxConnPool) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return p.db.QueryContext(ctx, query, pgxModeArgs(args)...)
}

func (p pgxConnPool) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return p.db.QueryRowContext(ctx, query, pgxModeArgs(args)...)
}

func (p pgxConnPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	tx, err := p.db.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &pgxTx{tx: tx}, nil
}

type pgxTx struct {
	tx *sql.Tx
}

func (t *pgxTx) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	return t.tx.PrepareContext(ctx, query)
}

func (t *pgxTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return t.tx.ExecContext(ctx, query, pgxModeArgs(args)...)
}

func (t *pgxTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return t.tx.QueryContext(ctx, query, pgxModeArgs(args)...)
}

func (t *pgxTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return t.tx.QueryRowContext(ctx, query, pgxModeArgs(args)...)
}

func (t *pgxTx) Commit() error   { return t.tx.Commit() }
func (t *pgxTx) Rollback() error { return t.tx.Rollback() }
