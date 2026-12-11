//go:build windows

package managementipc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"unsafe"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

const defaultEndpoint = `\\.\pipe\FrostAgent.Management`

func localPipe(path string) bool {
	return strings.HasPrefix(strings.ToLower(path), `\\.\pipe\`) && !strings.ContainsAny(strings.TrimPrefix(strings.ToLower(path), `\\.\pipe\`), "\\/")
}
func processToken(pid uint32) (windows.Token, error) {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(process)
	var token windows.Token
	err = windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token)
	return token, err
}
func serviceIdentity(token windows.Token, pid uint32) bool {
	user, err := token.GetTokenUser()
	if err != nil {
		return false
	}
	return administrator(token) || user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) || registeredServicePID(pid)
}

// Only the administrator-configured FrostAgent service may lend trust to a
// non-administrator account. Shared LocalService/NetworkService SIDs are not identities.
func registeredServicePID(pid uint32) bool {
	manager, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return false
	}
	defer windows.CloseServiceHandle(manager)
	name, _ := windows.UTF16PtrFromString("FrostAgent")
	service, err := windows.OpenService(manager, name, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return false
	}
	defer windows.CloseServiceHandle(service)
	var status windows.SERVICE_STATUS_PROCESS
	var size uint32
	err = windows.QueryServiceStatusEx(service, windows.SC_STATUS_PROCESS_INFO, (*byte)(unsafe.Pointer(&status)), uint32(unsafe.Sizeof(status)), &size)
	return err == nil && status.ProcessId == pid && (status.CurrentState == windows.SERVICE_RUNNING || status.CurrentState == windows.SERVICE_START_PENDING)
}

type pipeListener struct{ net.Listener }

func (l *pipeListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		handle, ok := conn.(interface{ Fd() uintptr })
		var pid uint32
		if !ok || windows.GetNamedPipeClientProcessId(windows.Handle(handle.Fd()), &pid) != nil {
			conn.Close()
			continue
		}
		token, err := processToken(pid)
		if err != nil {
			conn.Close()
			continue
		}
		elevated := administrator(token)
		token.Close()
		if !elevated {
			conn.Close()
			continue
		}
		return conn, nil
	}
}
func Listen(path string) (net.Listener, error) {
	if !localPipe(path) {
		return nil, errors.New("IPC must use a local named pipe")
	}
	token := windows.GetCurrentProcessToken()
	if !serviceIdentity(token, uint32(os.Getpid())) {
		return nil, errors.New("Windows backend must run elevated or as a Windows service account")
	}
	user, err := token.GetTokenUser()
	if err != nil {
		return nil, err
	}
	// The service SID needs to create server instances. Client admission also
	// checks elevation, so a non-administrator service account cannot manage.
	descriptor := "D:P(A;;GA;;;BA)(A;;GA;;;SY)"
	if !administrator(token) && !user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		descriptor += fmt.Sprintf("(A;;0x0012019f;;;%s)", user.User.Sid.String())
	}
	pipe, err := winio.ListenPipe(path, &winio.PipeConfig{SecurityDescriptor: descriptor, InputBufferSize: 65536, OutputBufferSize: 65536})
	if err != nil {
		return nil, err
	}
	return &pipeListener{Listener: pipe}, nil
}
func validatePipeClient(path string) error {
	if !localPipe(path) {
		return newDialError("remote named pipes are forbidden")
	}
	if !administrator(windows.GetCurrentProcessToken()) {
		return newDialError("local management requires an elevated administrator terminal")
	}
	return nil
}

// Preflight checks the local endpoint without waiting for a free pipe instance.
func Preflight(ctx context.Context, path string) error {
	if err := validatePipeClient(path); err != nil {
		return err
	}
	return probePipe(ctx, path)
}

func probePipe(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return systemDialError(err)
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return systemDialError(err)
	}
	// Match Go-winio's access and anonymous impersonation level in a single open.
	handle, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_ANONYMOUS, 0)
	if err == windows.ERROR_PIPE_BUSY {
		// The write will wait for a slot and verify the peer on its own connection.
		return systemDialError(ctx.Err())
	}
	if err != nil {
		return systemDialError(err)
	}
	defer windows.CloseHandle(handle)
	var flags uint32
	if err := windows.GetNamedPipeInfo(handle, &flags, nil, nil, nil); err != nil {
		return systemDialError(err)
	}
	return verifyPipeServer(handle)
}

func Dial(ctx context.Context, path string) (net.Conn, error) {
	if err := validatePipeClient(path); err != nil {
		return nil, err
	}
	conn, err := winio.DialPipeContext(ctx, path)
	if err != nil {
		return nil, systemDialError(err)
	}
	handle, ok := conn.(interface{ Fd() uintptr })
	if !ok {
		conn.Close()
		return nil, newDialError("cannot verify local management server identity")
	}
	if err := verifyPipeServer(windows.Handle(handle.Fd())); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func verifyPipeServer(handle windows.Handle) error {
	var pid uint32
	if err := windows.GetNamedPipeServerProcessId(handle, &pid); err != nil {
		return newDialError("cannot verify local management server identity")
	}
	token, err := processToken(pid)
	if err != nil {
		return newDialError("cannot read local management server identity")
	}
	defer token.Close()
	if !serviceIdentity(token, pid) {
		return newDialError("untrusted local management server")
	}
	return nil
}

func administrator(token windows.Token) bool {
	if !token.IsElevated() {
		return false
	}
	groups, err := token.GetTokenGroups()
	if err != nil {
		return false
	}
	for _, group := range groups.AllGroups() {
		if group.Sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) && group.Attributes&windows.SE_GROUP_ENABLED != 0 && group.Attributes&windows.SE_GROUP_USE_FOR_DENY_ONLY == 0 {
			return true
		}
	}
	return false
}
