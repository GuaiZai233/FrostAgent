package storage

import (
	"context"
	"fmt"
)

// Optional PostgreSQL caches are still writer-owned: publication replaces their
// rows, and queries rely on the vector type/operators. A future schema must not
// turn their existence alone into a promise that the old writer can use them.
func (d *DB) validateEmbeddingCacheLayout(ctx context.Context, q schemaReader, schema string) error {
	for _, contract := range []struct{ table, columns string }{
		{"memory_embedding_scopes", "instance_id=text scope_type=text platform=text group_id=text owner=text fingerprint=text source_hash=text"},
		{"memory_embeddings", "instance_id=text scope_type=text platform=text group_id=text owner=text memory_id=text content_hash=text dimensions=integer"},
	} {
		var exists bool
		if err := q.QueryRowContext(ctx, `SELECT pg_catalog.to_regclass($1) IS NOT NULL`, contract.table).Scan(&exists); err != nil {
			return err
		}
		// Neither table is required until Embedding is enabled. A surviving
		// scopes table is also valid; EnsureEmbeddingStorage can add vectors.
		if !exists {
			continue
		}
		columns, err := d.tableColumns(ctx, q, contract.table)
		if err != nil {
			return err
		}
		if contract.table == "memory_embeddings" {
			if err := validateVectorCacheLayout(ctx, q, columns, contract.columns, schema != ""); err != nil {
				return err
			}
		} else if err := matchColumnLayout(contract.table, columns, contract.columns); err != nil {
			return err
		}
		if err := d.validateWriterConstraints(ctx, q, contract.table, columns, schema); err != nil {
			return err
		}
	}
	return nil
}

func validateVectorCacheLayout(ctx context.Context, q schemaReader, columns []schemaColumn, remainingLayout string, completeOperation bool) error {
	for i := range columns {
		if columns[i].name != "embedding" {
			continue
		}
		var nativeVector bool
		// Resolve the extension-owned type by OID, not its display name or
		// search_path. Fixed vector dimensions would reject a model change.
		if err := q.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_catalog.pg_attribute a
			JOIN pg_catalog.pg_type t ON t.oid = a.atttypid
			JOIN pg_catalog.pg_depend dep ON dep.classid = 'pg_catalog.pg_type'::regclass
				AND dep.objid = t.oid AND dep.refclassid = 'pg_catalog.pg_extension'::regclass AND dep.deptype = 'e'
			JOIN pg_catalog.pg_extension e ON e.oid = dep.refobjid
			WHERE a.attrelid = pg_catalog.to_regclass('memory_embeddings') AND a.attname = 'embedding'
			AND NOT a.attisdropped AND a.atttypmod = -1 AND t.typname = 'vector' AND e.extname = 'vector'
		)`).Scan(&nativeVector); err != nil {
			return err
		}
		if !nativeVector {
			return fmt.Errorf("table memory_embeddings column embedding requires the native pgvector type without fixed dimensions")
		}
		// Qualified type names depend on the search path and can contain spaces.
		columns[i].kind = "vector"
		return matchColumnLayout("memory_embeddings", columns, remainingLayout+" embedding=vector")
	}

	// Future-schema startup needs the vector writer's layout. Complete
	// operations can omit this derived cache even after pgvector is reinstalled.
	if !completeOperation {
		return fmt.Errorf("table memory_embeddings is missing the native pgvector column embedding")
	}
	if err := matchColumnLayout("memory_embeddings", columns, remainingLayout); err != nil {
		return err
	}
	// The dropped ninth attribute distinguishes a native remnant from a
	// fresh eight-column table. Its surviving layout and constraints must
	// still match the native cache.
	var remnant bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM pg_catalog.pg_class c JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid
		WHERE c.oid = pg_catalog.to_regclass('memory_embeddings')
		AND c.relkind = 'r' AND c.relpersistence = 'p' AND NOT c.relispartition
		AND c.relnatts = 9 AND a.attnum = 9 AND a.attisdropped
	)`).Scan(&remnant); err != nil {
		return err
	}
	if !remnant {
		return fmt.Errorf("table memory_embeddings is missing the native pgvector column embedding")
	}
	return nil
}
