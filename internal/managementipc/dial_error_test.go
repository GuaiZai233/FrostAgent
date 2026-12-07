//go:build linux || windows

package managementipc

import (
	"errors"
	"net"
	"net/url"
	"os"
	"syscall"
	"testing"
)

func TestSystemDialDiagnosticOmitsEndpoint(t *testing.T) {
	const reason = syscall.ENOENT
	raw := &os.PathError{Op: "open", Path: "synthetic-private-path", Err: reason}
	wrapped := &url.Error{
		Op:  "Get",
		URL: "http://frostagent.local/private",
		Err: systemDialError(&net.OpError{Op: "dial", Net: "unix", Err: raw}),
	}
	if got := DialDiagnostic(wrapped); got != reason.Error() {
		t.Fatalf("diagnostic = %q, want %q", got, reason.Error())
	}
	if !errors.Is(wrapped, reason) {
		t.Fatal("dial error lost its underlying OS reason")
	}
	if got := DialDiagnostic(raw); got != "" {
		t.Fatalf("unmarked transport error yielded diagnostic %q", got)
	}
}
