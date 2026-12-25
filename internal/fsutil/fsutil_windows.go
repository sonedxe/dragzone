//go:build windows

package fsutil

import (
	"errors"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

// claimAndMove moves partPath to dest only if dest does not exist. MoveFileEx
// without MOVEFILE_REPLACE_EXISTING fails with ERROR_ALREADY_EXISTS instead of
// overwriting, which keeps existing files safe.
func claimAndMove(partPath, dest string) (bool, error) {
	from, err := windows.UTF16PtrFromString(partPath)
	if err != nil {
		return false, err
	}
	to, err := windows.UTF16PtrFromString(dest)
	if err != nil {
		return false, err
	}
	err = windows.MoveFileEx(from, to, windows.MOVEFILE_WRITE_THROUGH)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_FILE_EXISTS) || errors.Is(err, os.ErrExist) {
		return false, nil
	}
	return false, err
}

var (
	modShell32               = windows.NewLazySystemDLL("shell32.dll")
	modOle32                 = windows.NewLazySystemDLL("ole32.dll")
	procSHGetKnownFolderPath = modShell32.NewProc("SHGetKnownFolderPath")
	procCoTaskMemFree        = modOle32.NewProc("CoTaskMemFree")
)

// folderIDDocuments is FOLDERID_Documents
// {FDD39AD0-238F-46AF-ADB4-6C85480369C7}.
var folderIDDocuments = windows.GUID{
	Data1: 0xFDD39AD0,
	Data2: 0x238F,
	Data3: 0x46AF,
	Data4: [8]byte{0xAD, 0xB4, 0x6C, 0x85, 0x48, 0x03, 0x69, 0xC7},
}

// DocumentsDir returns the user's Documents known folder (honoring folder
// redirection such as OneDrive), falling back to %USERPROFILE%\Documents.
func DocumentsDir() (string, error) {
	var p *uint16
	r0, _, _ := procSHGetKnownFolderPath.Call(
		uintptr(unsafe.Pointer(&folderIDDocuments)),
		0,
		0,
		uintptr(unsafe.Pointer(&p)),
	)
	if r0 == 0 && p != nil {
		defer procCoTaskMemFree.Call(uintptr(unsafe.Pointer(p)))
		if s := windows.UTF16PtrToString(p); s != "" {
			return s, nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Documents"), nil
}
