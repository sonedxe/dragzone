//go:build windows

package sysopen

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// Reveal opens Explorer at the containing folder with the file selected.
//
// The command line is built explicitly as  explorer.exe /select,"C:\path"  so
// the /select switch and the quoted path stay attached even when the path
// contains spaces (the reason a plain exec.Command argument list can open
// Documents instead of the file). If the file is gone, its folder is opened
// and ErrNotFound returned.
func Reveal(path string) error {
	abs, err := validateFile(path)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			openExplorerTarget(filepath.Dir(abs))
		}
		return err
	}
	// Windows file names cannot contain double quotes; strip defensively.
	safe := strings.ReplaceAll(abs, `"`, "")
	cmd := exec.Command("explorer.exe")
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `explorer.exe /select,"` + safe + `"`}
	if err := cmd.Start(); err != nil {
		// Fall back to opening the containing folder.
		if derr := openExplorerTarget(filepath.Dir(abs)); derr == nil {
			return nil
		}
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func openExplorerTarget(target string) error {
	st, err := os.Stat(target)
	if err != nil {
		return ErrNotFound
	}
	if st.IsDir() {
		cmd := exec.Command("explorer.exe")
		cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `explorer.exe "` + strings.ReplaceAll(target, `"`, "") + `"`}
		if err := cmd.Start(); err != nil {
			return err
		}
		go func() { _ = cmd.Wait() }()
		return nil
	}
	return ErrNotFound
}

// OpenDir opens a folder in Explorer.
func OpenDir(dir string) error {
	return openExplorerTarget(dir)
}

// OpenURL opens an http(s) URL in the default browser.
func OpenURL(url string) error {
	if !(len(url) > 8 && (url[:8] == "https://" || url[:7] == "http://")) {
		return errors.New("unsupported URL")
	}
	return startDetached(exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", url))
}
