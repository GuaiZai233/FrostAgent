//go:build linux || darwin || freebsd

package modelrouter

import (
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestModelServiceCredentialPipe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pipe")
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	// Keep both ends open without writing. A blocking read cannot reach EOF.
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	checkCredentialPipe(t, path)
}
