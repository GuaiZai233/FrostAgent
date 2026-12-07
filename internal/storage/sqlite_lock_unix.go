//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package storage

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func lockFile(file *os.File, inUseErr error) (func() error, error) {
	fd := int(file.Fd())
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, inUseErr
		}
		return nil, fmt.Errorf("acquire lease: %w", err)
	}
	return func() error { return unix.Flock(fd, unix.LOCK_UN) }, nil
}
