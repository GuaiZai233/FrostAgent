package security

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func ageLockFile(t *testing.T, path string) {
	t.Helper()
	past := time.Now().Add(-time.Minute)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
}

func mustAcquireLock(t *testing.T, path string) *fileLock {
	t.Helper()
	lock, err := acquireFileLock(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lock.release)
	return lock
}

func TestFileLockDelayedReaperAndCreator(t *testing.T) {
	for _, actor := range []string{"reaper", "creator"} {
		t.Run(actor, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "store.lock")
			if actor == "reaper" {
				if err := os.WriteFile(path, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			// Suspend the first participant after open, before taking the
			// kernel lock. A second waiter reclaims and replaces its file.
			old, err := openLockFile(path, actor == "creator")
			if err != nil {
				t.Fatal(err)
			}
			defer old.Close()
			synctest.Test(t, func(t *testing.T) {
				ageLockFile(t, path)
				acquired := make(chan *fileLock, 1)
				go func() {
					lock, err := acquireFileLock(path)
					if err != nil {
						t.Errorf("replacement: %v", err)
					}
					acquired <- lock
				}()
				synctest.Wait()
				// Some volumes keep the name reserved until old closes. If
				// already replaced, age the winner to force an identity check.
				if len(acquired) != 0 {
					ageLockFile(t, path)
				}
				if actor == "reaper" {
					if reapStaleLock(old) {
						t.Error("delayed reaper removed the replacement")
					}
					_ = old.Close()
				} else if lock, err := claimCreatedLock(old); lock != nil || err != nil {
					t.Errorf("detached creator got lock=%v err=%v", lock, err)
					_ = old.Close()
				}
				winner := <-acquired
				if winner == nil {
					t.Fatal("no replacement owner")
				}
				defer winner.release()
				if !currentLockFile(winner.file) {
					t.Fatal("replacement lock was lost")
				}
			})
		})
	}
}

func TestFileLockReaperOpensFreshReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.lock")
	// A stale observation predates this O_EXCL. The reaper opens the
	// replacement before the creator has taken its kernel lock.
	creator, err := openLockFile(path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer creator.Close()
	reaper, err := openLockFile(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer reaper.Close()
	if reapStaleLock(reaper) {
		t.Fatal("removed a fresh replacement")
	}
	lock, err := claimCreatedLock(creator)
	if err != nil || lock == nil {
		t.Fatalf("fresh creator could not claim its lock: %v", err)
	}
	lock.release()
}

func TestFileLockDelayedRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.lock")
	old := mustAcquireLock(t, path)
	// Model a legacy writer displacing a still-open lock.
	if err := os.Rename(path, path+".displaced"); err != nil {
		t.Fatal(err)
	}
	winner := mustAcquireLock(t, path)
	old.release()
	if !currentLockFile(winner.file) {
		t.Fatal("delayed release removed the replacement lock")
	}
}

func TestFileLockStaleWaiters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.lock")
	synctest.Test(t, func(t *testing.T) {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		ageLockFile(t, path)
		start := make(chan struct{})
		acquired := make(chan *fileLock, 2)
		for range 2 {
			go func() {
				<-start
				lock, err := acquireFileLock(path)
				if err != nil {
					t.Errorf("acquire: %v", err)
				}
				acquired <- lock
			}()
		}
		close(start)
		first := <-acquired
		if first == nil {
			t.Fatal("no first owner")
		}
		ageLockFile(t, path)
		// Even when the winning lock itself ages, the other waiter must
		// stay out until the owner releases it.
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()
		if len(acquired) != 0 || !currentLockFile(first.file) {
			t.Error("waiter displaced an active owner")
		}
		first.release()
		second := <-acquired
		if second == nil {
			t.Fatal("no second owner")
		}
		second.release()
	})
}

func TestFileLockActiveTimeoutAndCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.lock")
	synctest.Test(t, func(t *testing.T) {
		owner := mustAcquireLock(t, path)
		ageLockFile(t, path)
		start := time.Now()
		if lock, err := acquireFileLock(path); lock != nil || err == nil || err.Error() != "security store lock timeout" {
			t.Fatalf("contended lock=%v err=%v, want timeout", lock, err)
		}
		if elapsed := time.Since(start); elapsed != 3*time.Second {
			t.Fatalf("timeout after %s, want 300 retries of 10ms", elapsed)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
		defer cancel()
		if lock, err := acquireFileLockContext(ctx, path); lock != nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("cancelled lock=%v err=%v", lock, err)
		}
		if !currentLockFile(owner.file) {
			t.Fatal("active owner lost its lock")
		}
	})
}

func TestFileLockProcessExit(t *testing.T) {
	const childPath = "FROST_TEST_SECURITY_LOCK_PATH"
	if path := os.Getenv(childPath); path != "" {
		lock, err := acquireFileLock(path)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Println("locked")
		_, _ = os.Stdin.Read(make([]byte, 1))
		// Simulate a crash by exiting without release.
		if !currentLockFile(lock.file) {
			t.Fatal("lost child lock")
		}
		os.Exit(0)
	}
	path := filepath.Join(t.TempDir(), "store.lock")
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestFileLockProcessExit$")
	cmd.Env = append(os.Environ(), childPath+"="+path)
	cmd.Stderr = os.Stderr
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = input.Close()
			_ = cmd.Wait()
		}
	}()
	scanner := bufio.NewScanner(output)
	if !scanner.Scan() || scanner.Text() != "locked" {
		t.Fatalf("child failed to acquire: %q (%v)", scanner.Text(), scanner.Err())
	}
	ageLockFile(t, path)
	if removeStaleLock(path) {
		t.Fatal("reaped a live process's lock")
	}
	_ = input.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	mustAcquireLock(t, path)
}
