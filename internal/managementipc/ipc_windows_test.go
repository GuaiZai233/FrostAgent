//go:build windows

package managementipc

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"
	"unsafe"

	"github.com/GuaiZai233/FrostAgent/internal/managementauth"
	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

func TestWindowsLocalOnlyPipeNames(t *testing.T) {
	for _, path := range []string{`\\remote\pipe\FrostAgent.Management`, `\\.\pipe\nested\endpoint`, "pipe"} {
		if localPipe(path) {
			t.Fatalf("accepted nonlocal or malformed pipe %q", path)
		}
	}
	if !localPipe(defaultEndpoint) {
		t.Fatal("default pipe rejected")
	}
}
func TestWindowsProbePipeBusy(t *testing.T) {
	path := fmt.Sprintf(`\\.\pipe\FrostAgent.ProbeBusy.%d`, os.Getpid())
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	// A single connected instance keeps the pipe busy until the test releases it.
	server, err := windows.CreateNamedPipe(name, windows.PIPE_ACCESS_DUPLEX, windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 0, 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(server)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	occupied, err := winio.DialPipeContext(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()

	if err := probePipe(ctx, path); err != nil {
		t.Fatalf("busy pipe should let preflight proceed: %v", err)
	}
	cancel()
	if err := probePipe(ctx, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled probe returned %v", err)
	}
}

func TestWindowsProbePipeDefiniteErrors(t *testing.T) {
	path := fmt.Sprintf(`\\.\pipe\FrostAgent.ProbeErrors.%d`, os.Getpid())
	ctx := context.Background()
	check := func(want error) {
		t.Helper()
		err := probePipe(ctx, path)
		if !errors.Is(err, want) || DialDiagnostic(err) != want.Error() {
			t.Fatalf("probe error = %v, diagnostic = %q, want %v", err, DialDiagnostic(err), want)
		}
	}
	check(windows.ERROR_FILE_NOT_FOUND)

	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	descriptor, err := windows.SecurityDescriptorFromString("D:(D;;GA;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	attrs := windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: descriptor,
	}
	server, err := windows.CreateNamedPipe(name, windows.PIPE_ACCESS_DUPLEX, windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 0, 0, 0, &attrs)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(server)
	check(windows.ERROR_ACCESS_DENIED)
}

func TestWindowsProbePipeAvailablePeer(t *testing.T) {
	path := fmt.Sprintf(`\\.\pipe\FrostAgent.ProbePeer.%d`, os.Getpid())
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	server, err := windows.CreateNamedPipe(name, windows.PIPE_ACCESS_DUPLEX, windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 0, 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(server)

	err = probePipe(context.Background(), path)
	if serviceIdentity(windows.GetCurrentProcessToken(), uint32(os.Getpid())) {
		if err != nil {
			t.Fatalf("trusted pipe failed preflight: %v", err)
		}
	} else if got := DialDiagnostic(err); got != "untrusted local management server" {
		t.Fatalf("untrusted pipe diagnostic = %q, error = %v", got, err)
	}
}

func TestWindowsElevationAndEndpointExclusion(t *testing.T) {
	path := fmt.Sprintf(`\\.\pipe\FrostAgent.Test.%d`, os.Getpid())
	if !administrator(windows.GetCurrentProcessToken()) {
		if listener, err := Listen(path); err == nil {
			listener.Close()
			t.Fatal("unelevated standalone backend was trusted")
		}
		if conn, err := Dial(context.Background(), path); err == nil {
			conn.Close()
			t.Fatal("unelevated client was admitted")
		}
		return
	}
	listener, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	if other, err := Listen(path); err == nil {
		other.Close()
		t.Fatal("second server took endpoint")
	}
	server := Server(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !managementauth.LocalAdmin(r.Context()) {
			t.Error("local identity missing")
		}
		w.WriteHeader(204)
	}))
	defer server.Close()
	go server.Serve(listener)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	conn, err := Dial(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
}
