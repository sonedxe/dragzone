//go:build !darwin && !windows

package sysopen

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
)

// Reveal opens the containing folder (Linux file managers have no portable
// "select this file" call) and returns ErrNotFound if the file is missing.
func Reveal(path string) error {
	abs, err := validateFile(path)
	if err != nil {
		return err
	}
	return OpenDir(filepath.Dir(abs))
}

// OpenDir opens a folder with the system handler.
func OpenDir(dir string) error {
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return ErrNotFound
	}
	return startDetached(exec.Command("xdg-open", dir))
}

// OpenURL opens an http(s) URL in the default browser.
func OpenURL(url string) error {
	if !(len(url) > 8 && (url[:8] == "https://" || url[:7] == "http://")) {
		return errors.New("unsupported URL")
	}
	return startDetached(exec.Command("xdg-open", url))
}
