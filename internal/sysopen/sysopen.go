// Package sysopen opens folders, reveals files and launches URLs using the
// platform's native mechanisms. Keeping it in its own package lets the
// platform-specific commit/quoting details be build-tag checked on every
// target (including cross-compilation).
package sysopen

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// ErrNotFound is returned when the file to reveal no longer exists.
var ErrNotFound = errors.New("file not found")

// startDetached starts a command without waiting for it to finish and reaps
// it in the background.
func startDetached(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// validateFile checks that path exists and returns its cleaned absolute form.
func validateFile(path string) (string, error) {
	if path == "" {
		return "", ErrNotFound
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(abs); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return abs, ErrNotFound
		}
		return abs, fmt.Errorf("cannot access %s: %w", abs, err)
	}
	return abs, nil
}
