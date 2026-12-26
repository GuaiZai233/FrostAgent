package pluginbackup

import (
	"context"
	"database/sql"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
	"github.com/jackc/pgx/v5"
)

// quotaTxQuerier exposes uncommitted SQL mutations to pluginquota's existing
// accounting APIs. PostgreSQL uses the same describe-exec mode as the storage
// plugin so dynamic SELECT * usage scans survive additive schema changes.
type quotaTxQuerier struct {
	db *storage.DB
	tx *sql.Tx
}

func (q quotaTxQuerier) args(args []any) []any {
	if q.db.Backend != storage.Postgres {
		return args
	}
	out := make([]any, 0, len(args)+1)
	out = append(out, pgx.QueryExecModeDescribeExec)
	return append(out, args...)
}

func (q quotaTxQuerier) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return q.tx.QueryContext(ctx, query, q.args(args)...)
}

func (q quotaTxQuerier) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return q.tx.QueryRowContext(ctx, query, q.args(args)...)
}
