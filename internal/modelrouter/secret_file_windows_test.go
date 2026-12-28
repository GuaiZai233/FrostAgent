package modelrouter

import (
	"fmt"
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

func TestModelServiceCredentialPipe(t *testing.T) {
	path := fmt.Sprintf(`\\.\pipe\FrostAgent.TestModelSecret.%d`, os.Getpid())
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	pipe, err := windows.CreateNamedPipe(name, windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_FIRST_PIPE_INSTANCE, windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 0, 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(pipe)
	checkCredentialPipe(t, path)
}
