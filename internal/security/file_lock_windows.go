package security

import (
	"errors"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

var rtlFreeUnicodeString = windows.NewLazySystemDLL("ntdll.dll").NewProc("RtlFreeUnicodeString")

func openLockFile(path string, create bool) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	var ntName windows.NTUnicodeString
	if err := windows.RtlDosPathNameToNtPathName(name, &ntName, nil, nil); err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer rtlFreeUnicodeString.Call(uintptr(unsafe.Pointer(&ntName)))

	// CreateFile maps both STATUS_DELETE_PENDING and a real ACL denial to
	// ERROR_ACCESS_DENIED. Keep the native status from the exclusive create
	// itself, since a second probe could observe an entirely different file.
	attrs := windows.OBJECT_ATTRIBUTES{ObjectName: &ntName, Attributes: windows.OBJ_CASE_INSENSITIVE}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	disposition := uint32(windows.FILE_OPEN)
	if create {
		disposition = windows.FILE_CREATE // O_CREATE | O_EXCL
	}
	var handle windows.Handle
	err = windows.NtCreateFile(&handle, windows.FILE_GENERIC_WRITE|windows.FILE_READ_ATTRIBUTES, &attrs, &windows.IO_STATUS_BLOCK{},
		nil, windows.FILE_ATTRIBUTE_NORMAL, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		disposition, windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_NON_DIRECTORY_FILE, 0, 0)
	if err != nil {
		if status, ok := err.(windows.NTStatus); ok {
			if status == windows.STATUS_DELETE_PENDING || status == windows.STATUS_OBJECT_NAME_COLLISION {
				err = os.ErrExist
			} else {
				err = status.Errno()
			}
		}
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(handle), path), nil
}

func tryLockFile(file *os.File) (bool, error) {
	err := windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return false, nil
	}
	return err == nil, err
}
