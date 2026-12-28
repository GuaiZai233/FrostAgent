//go:build windows

package modelrouter

import (
	"errors"
	"unsafe"

	"github.com/danieljoos/wincred"
	"golang.org/x/sys/windows"
)

var (
	credentialAPI        = windows.NewLazySystemDLL("advapi32.dll")
	readCredentialHeader = credentialAPI.NewProc("CredReadW")
	freeCredentialBuffer = credentialAPI.NewProc("CredFree")
)

// The high-level wincred getter copies the entire secret into Go. Diagnostics
// only inspect the size in the CREDENTIALW header and release the OS buffer.
func windowsCredentialConfigured(target string) bool {
	name, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return false
	}
	type credentialHeader struct {
		flags, typ          uint32
		targetName, comment *uint16
		lastWritten         windows.Filetime
		blobSize            uint32
	}
	const generic = 1
	var header *credentialHeader
	ok, _, _ := readCredentialHeader.Call(uintptr(unsafe.Pointer(name)), generic, 0, uintptr(unsafe.Pointer(&header)))
	if ok == 0 || header == nil {
		return false
	}
	defer freeCredentialBuffer.Call(uintptr(unsafe.Pointer(header)))
	return header.blobSize != 0
}

func readWindowsCredential(target string) (string, bool, error) {
	credential, err := wincred.GetGenericCredential(target)
	if errors.Is(err, wincred.ErrElementNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return string(credential.CredentialBlob), true, nil
}

func writeWindowsCredential(target, apiKey string) error {
	credential := wincred.NewGenericCredential(target)
	if apiKey == "" {
		err := credential.Delete()
		if errors.Is(err, wincred.ErrElementNotFound) {
			return nil
		}
		return err
	}
	credential.UserName = "FrostAgent"
	credential.Comment = "FrostAgent model router API key"
	credential.CredentialBlob = []byte(apiKey)
	return credential.Write()
}
