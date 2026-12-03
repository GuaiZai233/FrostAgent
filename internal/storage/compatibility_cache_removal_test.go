package storage

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func TestPostgresMigrationEmbeddingAfterVectorRemoval(t *testing.T) {
	ctx := context.Background()
	config := postgresVectorRemovalConfig(t)
	root := t.TempDir()
	db := compatibilityReopen(t, root, config)
	populateMigrationFixture(t, db)
	compatibilityExec(t, db, `CREATE EXTENSION vector`)
	if _, err := db.EnsureEmbeddingStorage(ctx); err != nil {
		t.Fatal(err)
	}
	compatibilityExec(t, db, `INSERT INTO memory_embedding_scopes VALUES
		('synthetic-instance','group','qq','synthetic-group','synthetic-owner','synthetic-fingerprint','synthetic-source')`)
	compatibilityExec(t, db, `INSERT INTO memory_embeddings VALUES
		('synthetic-instance','group','qq','synthetic-group','synthetic-owner','memory-1','synthetic-hash',2,'[0.1,0.2]')`)
	compatibilityExec(t, db, `DROP EXTENSION vector CASCADE`)
	compatibilityClose(t, db)
	opened := compatibilityReopen(t, root, config)

	assertRows := func(t *testing.T, wantCache int) {
		t.Helper()
		var vectors, scopes int
		err := opened.SQL.QueryRow(`SELECT (SELECT count(*) FROM memory_embeddings),
			(SELECT count(*) FROM memory_embedding_scopes)`).Scan(&vectors, &scopes)
		if err != nil || vectors != wantCache || scopes != wantCache {
			t.Fatalf("expected %d vector and scope rows, got %d and %d: %v", wantCache, vectors, scopes, err)
		}
		assertMigrationFixture(t, opened)
	}
	t.Run("native-remnant", func(t *testing.T) {
		assertRows(t, 1)
		if err := opened.RequireNativeSchema(ctx, "export a complete instance backup"); err != nil {
			t.Fatalf("full-operation gate rejected native cache after pgvector was removed: %v", err)
		}
		assertRows(t, 1)
	})

	for _, test := range []struct {
		name, reason string
		statements   []string
	}{
		{"unknown-column", "unrecognized columns", []string{
			`ALTER TABLE memory_embeddings ADD COLUMN future_payload TEXT`,
		}},
		{"unknown-constraint", "unrecognized CHECK constraints", []string{
			`ALTER TABLE memory_embeddings ADD CHECK (dimensions > 0)`,
		}},
		{"unknown-dependency", "extension table", []string{
			`CREATE TABLE future_cache_dependency (
				instance_id TEXT, scope_type TEXT, platform TEXT, group_id TEXT, owner TEXT, memory_id TEXT,
				FOREIGN KEY (instance_id,scope_type,platform,group_id,owner,memory_id)
					REFERENCES memory_embeddings ON DELETE CASCADE
			)`,
		}},
		{"same-name-with-no-dropped-slot", "native pgvector", []string{
			`CREATE TABLE future_cache (LIKE memory_embeddings INCLUDING ALL)`,
			`ALTER TABLE future_cache ADD FOREIGN KEY (instance_id,scope_type,platform,group_id,owner)
				REFERENCES memory_embedding_scopes ON DELETE CASCADE`,
			`DROP TABLE memory_embeddings`,
			`ALTER TABLE future_cache RENAME TO memory_embeddings`,
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			tx, err := opened.SQL.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			for _, statement := range test.statements {
				if _, err := tx.ExecContext(ctx, statement); err != nil {
					t.Fatal(err)
				}
			}
			if err := opened.requireNativeSchema(ctx, tx, "export a complete instance backup"); err == nil || !strings.Contains(err.Error(), test.reason) {
				t.Fatalf("expected rejection with %q, got %v", test.reason, err)
			}
		})
	}

	compatibilityExec(t, opened, `CREATE EXTENSION vector`)
	compatibilityClose(t, opened)
	opened = compatibilityReopen(t, root, config)
	t.Run("reinstalled-before-enabling-embedding", func(t *testing.T) {
		assertRows(t, 1)
		if err := opened.RequireNativeSchema(ctx, "export a complete instance backup"); err != nil {
			t.Errorf("full-operation gate rejected native cache after pgvector was reinstalled: %v", err)
		}
		assertRows(t, 1)
		var embeddingExists bool
		if err := opened.SQL.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_attribute
			WHERE attrelid = 'memory_embeddings'::regclass AND attname = 'embedding' AND NOT attisdropped)`).Scan(&embeddingExists); err != nil || embeddingExists {
			t.Fatalf("complete-operation gate rebuilt vector storage: embedding exists=%v, error=%v", embeddingExists, err)
		}
	})
	t.Run("rebuild-after-reinstall", func(t *testing.T) {
		if _, err := opened.EnsureEmbeddingStorage(ctx); err != nil {
			t.Fatalf("recreate native cache after reinstalling pgvector: %v", err)
		}
		assertRows(t, 0)
		if err := opened.RequireNativeSchema(ctx, "export a complete instance backup"); err != nil {
			t.Fatalf("full-operation gate rejected rebuilt cache: %v", err)
		}
	})
}

func postgresVectorRemovalConfig(t *testing.T) Config {
	t.Helper()
	base := os.Getenv("FROSTAGENT_TEST_POSTGRES_DSN")
	if base == "" {
		t.Skip("FROSTAGENT_TEST_POSTGRES_DSN is unset; CI supplies a real PostgreSQL server with pgvector")
	}
	parsed, err := url.Parse(base)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
		t.Fatalf("PostgreSQL test DSN must be a postgres URI: %v", err)
	}
	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	// Dropping the extension affects the whole database, not just its schema.
	name := fmt.Sprintf("fa_cache_removal_%d", time.Now().UnixNano())
	if _, err := admin.Exec(`CREATE DATABASE ` + name + ` TEMPLATE template0`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(`DROP DATABASE ` + name); err != nil {
			t.Errorf("remove cache removal test database: %v", err)
		}
	})
	parsed.Path, parsed.RawPath = "/"+name, ""
	query := parsed.Query()
	query.Del("search_path")
	parsed.RawQuery = query.Encode()
	return Config{Backend: Postgres, DSN: parsed.String()}
}
