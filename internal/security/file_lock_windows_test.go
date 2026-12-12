package security

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/windows"
)

// Request classic delete-on-close explicitly. DeleteFile can instead unlink
// immediately on recent Windows versions, even while other handles are open.
func pendingDeleteLock(t *testing.T, path string) *os.File {
	t.Helper()
	file, err := openLockFile(path, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = file.Close() })
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.DELETE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(handle)
	deleteFile := byte(1)
	if err := windows.SetFileInformationByHandle(handle, windows.FileDispositionInfo, &deleteFile, 1); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestFileLockWindowsPendingDelete(t *testing.T) {
	for _, action := range []string{"close", "cancel", "timeout"} {
		t.Run(action, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "store.lock")
			old := pendingDeleteLock(t, path)
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				start := time.Now()
				done := make(chan error, 1)
				go func() {
					lock, err := acquireFileLockContext(ctx, path)
					if lock != nil {
						lock.release()
					}
					done <- err
				}()
				synctest.Wait()
				select {
				case err := <-done:
					t.Fatalf("acquisition returned before final close: %v", err)
				default:
				}
				switch action {
				case "close":
					if err := old.Close(); err != nil {
						t.Fatal(err)
					}
					if err := <-done; err != nil {
						t.Fatalf("retry after close: %v", err)
					}
				case "cancel":
					cancel()
					if err := <-done; !errors.Is(err, context.Canceled) || time.Since(start) != 0 {
						t.Fatalf("cancel returned %v after %v", err, time.Since(start))
					}
				case "timeout":
					if err := <-done; err == nil || err.Error() != "security store lock timeout" || time.Since(start) != 3*time.Second {
						t.Fatalf("timeout returned %v after %v", err, time.Since(start))
					}
				}
			})
		})
	}
}

func TestFileLockWindowsAccessDenied(t *testing.T) {
	dir := t.TempDir()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	// Deny only FILE_ADD_FILE in this empty test directory.
	sid := user.User.Sid.String()
	descriptor, err := windows.SecurityDescriptorFromString("D:P(D;;0x2;;;" + sid + ")(A;;FA;;;" + sid + ")")
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		lock, err := acquireFileLock(filepath.Join(dir, "store.lock"))
		if lock != nil {
			lock.release()
		}
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) || time.Since(start) != 0 {
			t.Fatalf("permission failure returned %v after %v", err, time.Since(start))
		}
	})
}
