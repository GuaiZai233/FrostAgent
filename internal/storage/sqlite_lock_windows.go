package storage

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

func lockFile(file *os.File, inUseErr error) (func() error, error) {
	handle := windows.Handle(file.Fd())
	var offset windows.Overlapped
	if err := windows.LockFileEx(handle, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &offset); err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, inUseErr
		}
		return nil, fmt.Errorf("acquire lease: %w", err)
	}
	return func() error { return windows.UnlockFileEx(handle, 0, 1, 0, &offset) }, nil
}
