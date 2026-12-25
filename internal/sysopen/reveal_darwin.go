//go:build darwin

package sysopen

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
)

// Reveal shows the file in Finder with the file selected. If the file no
// longer exists but its folder does, the folder is opened instead and
// ErrNotFound is returned so the caller can tell the user.
func Reveal(path string) error {
	abs, err := validateFile(path)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			if dir := filepath.Dir(abs); dir != "" {
				if st, derr := os.Stat(dir); derr == nil && st.IsDir() {
					_ = startDetached(exec.Command("open", dir))
				}
			}
		}
		return err
	}
	return startDetached(exec.Command("open", "-R", abs))
}

// OpenDir opens a folder in Finder.
func OpenDir(dir string) error {
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return ErrNotFound
	}
	return startDetached(exec.Command("open", dir))
}

// OpenURL opens an http(s) URL in the default browser.
func OpenURL(url string) error {
	if !(len(url) > 8 && (url[:8] == "https://" || url[:7] == "http://")) {
		return errors.New("unsupported URL")
	}
	return startDetached(exec.Command("open", url))
}
