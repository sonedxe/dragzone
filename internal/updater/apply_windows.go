//go:build windows

package updater

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// InstallabilityCheck reports whether the folder containing the running
// executable is writable (needed to place the new executable next to it).
func InstallabilityCheck() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, _ = filepath.Abs(exe)
	dir := filepath.Dir(exe)
	f, err := os.CreateTemp(dir, ".dz-update-check-*")
	if err != nil {
		return fmt.Errorf("%w: the folder containing DragZone.exe (%s) isn't writable. Move DragZone.exe to a folder you own (for example your user folder) to enable one-click updates", ErrCannotInstall, dir)
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return nil
}

// Apply installs the downloaded update: the new DragZone.exe is extracted
// next to the current one, the running executable is renamed aside (allowed
// on Windows while running), the new one is moved into place (with rollback
// on failure), and the new version is launched. The caller should quit after
// Apply returns nil.
func Apply(info *UpdateInfo, zipPath, workDir string, progress func(phase string)) error {
	if info == nil || info.LatestVersion == "" {
		return ErrNoUpdate
	}
	if err := InstallabilityCheck(); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, e := filepath.EvalSymlinks(exe); e == nil {
		exe = resolved
	}
	exe, _ = filepath.Abs(exe)
	dir := filepath.Dir(exe)
	wantName := filepath.Base(exe)

	if progress != nil {
		progress("extracting")
	}
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("invalid update package: %w", err)
	}
	defer zr.Close()
	var entry *zip.File
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		base := filepath.Base(strings.ReplaceAll(f.Name, "\\", "/"))
		if strings.EqualFold(base, wantName) {
			entry = f
			break
		}
	}
	if entry == nil {
		return fmt.Errorf("the update package does not contain %s", wantName)
	}
	if entry.UncompressedSize64 > 300<<20 {
		return errors.New("the update executable is unexpectedly large")
	}

	newPath := exe + ".new"
	oldPath := exe + ".old"
	_ = os.Remove(newPath)
	rc, err := entry.Open()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(newPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		_ = rc.Close()
		return fmt.Errorf("%w: %v", ErrCannotInstall, err)
	}
	_, cerr := io.Copy(out, io.LimitReader(rc, int64(entry.UncompressedSize64)+1))
	_ = rc.Close()
	if cerr == nil {
		cerr = out.Sync()
	}
	if clerr := out.Close(); cerr == nil {
		cerr = clerr
	}
	if cerr != nil {
		_ = os.Remove(newPath)
		return fmt.Errorf("couldn't prepare the new executable: %w", cerr)
	}

	if progress != nil {
		progress("installing")
	}
	_ = os.Remove(oldPath)
	// A running .exe cannot be overwritten, but it can be renamed aside.
	if err := os.Rename(exe, oldPath); err != nil {
		_ = os.Remove(newPath)
		return fmt.Errorf("%w: Windows couldn't move the running executable aside. Close other copies of DragZone and try again, or download the new version manually", ErrCannotInstall)
	}
	if err := os.Rename(newPath, exe); err != nil {
		_ = os.Rename(oldPath, exe) // roll back to the previous version
		_ = os.Remove(newPath)
		return fmt.Errorf("couldn't place the new executable: %w", err)
	}

	if progress != nil {
		progress("restarting")
	}
	cmd := exec.Command(exe, os.Args[1:]...)
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("the update was installed, but DragZone couldn't restart automatically (%v) — open DragZone again to use the new version", err)
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// CleanupLeftovers removes the previous executable and any partial download
// from an earlier update once they are no longer locked.
func CleanupLeftovers() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	if resolved, e := filepath.EvalSymlinks(exe); e == nil {
		exe = resolved
	}
	_ = os.Remove(exe + ".old")
	_ = os.Remove(exe + ".new")
	// The previous instance may still be exiting while the new one starts.
	go func() {
		time.Sleep(4 * time.Second)
		_ = os.Remove(exe + ".old")
		_ = os.Remove(exe + ".new")
	}()
}
