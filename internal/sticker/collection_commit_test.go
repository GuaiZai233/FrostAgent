package sticker

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func TestCollectionRechecksStoreAndSQLCommit(t *testing.T) {
	for _, stage := range []string{"store cancellation", "store epoch", "SQL wait", "SQL commit", "file commit"} {
		for _, state := range []string{"new", "duplicate", "existing file"} {
			t.Run(stage+"/"+state, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				dir := t.TempDir()
				var store *Store
				var err error
				if stage == "file commit" {
					store, err = NewStore(dir)
				} else {
					t.Setenv("FROSTAGENT_DB_DRIVER", "sqlite")
					t.Setenv("FROSTAGENT_DB_DSN", filepath.Join(t.TempDir(), "fixture.db"))
					db, openErr := storage.Open(ctx, t.TempDir())
					if openErr != nil {
						t.Fatal(openErr)
					}
					defer db.Close()
					if err := db.CreateInstance(ctx, storage.InstanceRecord{ID: "fixture", Name: "fixture", CreatedAt: time.Now()}, 1); err != nil {
						t.Fatal(err)
					}
					store, err = NewSQLStore(db, "fixture", dir)
				}
				if err != nil {
					t.Fatal(err)
				}
				image := []byte("GIF89a collection fixture")
				id := HashBytes(image)
				path := filepath.Join(dir, id+".gif")
				switch state {
				case "duplicate":
					if err := store.Add(id, id+".gif", image); err != nil {
						t.Fatal(err)
					}
				case "existing file":
					if err := os.WriteFile(path, image, 0644); err != nil {
						t.Fatal(err)
					}
				}
				worker := NewInactiveSummarizer(store, nil, nil)
				s := NewStealer(store, worker)
				policy := &CollectionPolicy{Commit: allowCollection}
				s.SetPolicy(policy)
				s.ObserveScoped("group:fixture", "msg", 0, "connection", nil, false)
				epoch, retire := context.WithCancel(t.Context())
				defer retire()
				checks := 0
				check := func() error {
					checks++
					if checks == 2 && (stage == "SQL commit" || stage == "file commit") {
						retire()
					}
					return epoch.Err()
				}
				collect := func() error {
					_, _, err := s.CollectObservedScoped(ctx, "group:fixture", "msg", 0, "connection",
						func(context.Context, string, int) ([]byte, error) { return image, nil }, policy, goCollectionDecision(), allowCollection, check)
					return err
				}
				done := make(chan error, 1)
				var conn *sql.Conn
				deadline := time.Now().Add(5 * time.Second)
				switch stage {
				case "store cancellation", "store epoch":
					store.mu.RLock()
					go func() { done <- collect() }()
					// A queued writer prevents new readers, even while our first
					// read lock prevents it from reaching the write section.
					for store.mu.TryRLock() {
						store.mu.RUnlock()
						if time.Now().After(deadline) {
							store.mu.RUnlock()
							t.Fatal("collector did not reach the store lock")
						}
						runtime.Gosched()
					}
					if stage == "store cancellation" {
						cancel()
					} else {
						retire()
					}
					store.mu.RUnlock()
				case "SQL wait":
					db := store.db.SQL.(*sql.DB)
					db.SetMaxOpenConns(1)
					conn, err = db.Conn(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					defer conn.Close()
					before := db.Stats().WaitCount
					go func() { done <- collect() }()
					for db.Stats().WaitCount == before {
						if time.Now().After(deadline) {
							t.Fatal("collector did not wait for SQL")
						}
						runtime.Gosched()
					}
					cancel()
				default:
					done <- collect()
				}
				select {
				case err := <-done:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("expected cancellation, got %v", err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("collection ignored cancellation")
				}
				if conn != nil {
					conn.Close()
				}
				var reopened *Store
				if store.db != nil {
					reopened, err = NewSQLStore(store.db, "fixture", dir)
				} else {
					reopened, err = NewStore(dir)
				}
				if err != nil {
					t.Fatal(err)
				}
				for _, view := range []*Store{store, reopened} {
					e, ok := view.Get(id)
					if ok != (state == "duplicate") || (ok && e.Weight != 1) || len(worker.queue) != 0 {
						t.Fatalf("stale mutation: found=%v entry=%+v queue=%d", ok, e, len(worker.queue))
					}
				}
				data, err := os.ReadFile(path)
				if state == "new" && !os.IsNotExist(err) || state != "new" && (err != nil || !bytes.Equal(data, image)) {
					t.Fatalf("unexpected image after rollback: %q, %v", data, err)
				}
			})
		}
	}
}
