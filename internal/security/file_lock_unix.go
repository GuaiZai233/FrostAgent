//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package security

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func openLockFile(path string, create bool) (*os.File, error) {
	if create {
		return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	}
	// Don't block on a FIFO or follow a symlink substituted after Lstat.
	return os.OpenFile(path, os.O_WRONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
}

func tryLockFile(file *os.File) (bool, error) {
	err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		return false, nil
	}
	return err == nil, err
}
