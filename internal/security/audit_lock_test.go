package security

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"testing/synctest"
)

func TestFileAuditAppendContextWaitsForFileLock(t *testing.T) {
	for _, tc := range []struct {
		name               string
		cancelWhileWaiting bool
	}{
		{name: "cancelled while locked", cancelWhileWaiting: true},
		{name: "lock released"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "audit.jsonl")
			synctest.Test(t, func(t *testing.T) {
				store := NewAuditStore(path, 10)
				lock, err := acquireFileLock(path + ".lock")
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan error, 1)
				defer func() {
					cancel()
					if lock != nil {
						lock.release()
					}
					<-done
				}()
				go func() {
					defer close(done)
					done <- store.AppendContext(ctx, AuditEvent{ID: "contended"})
				}()
				// This store's semaphore is free, so the append can only be
				// waiting for the lock file held above.
				synctest.Wait()
				select {
				case err := <-done:
					t.Fatalf("append returned without waiting for the file lock: %v", err)
				default:
				}

				if tc.cancelWhileWaiting {
					cancel()
					synctest.Wait()
					select {
					case err := <-done:
						if !errors.Is(err, context.Canceled) {
							t.Fatalf("append error = %v, want context.Canceled", err)
						}
					default:
						t.Fatal("cancelled append did not return while file lock was still held")
					}
				}
				lock.release()
				lock = nil
				if !tc.cancelWhileWaiting {
					if err := <-done; err != nil {
						t.Fatalf("append after lock release: %v", err)
					}
				}
				events, err := store.List(0)
				if err != nil {
					t.Fatal(err)
				}
				if tc.cancelWhileWaiting {
					if len(events) != 0 {
						t.Fatalf("cancelled append persisted an audit record: %+v", events)
					}
				} else if len(events) != 1 || events[0].ID != "contended" {
					t.Fatalf("audit records = %+v, want one contended event", events)
				}
			})
		})
	}
}
