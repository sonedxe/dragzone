//go:build !windows

package fsutil

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// claimAndMove atomically links partPath at dest (which fails if dest exists)
// and then removes partPath. The hard link makes "does not overwrite" atomic
// on POSIX filesystems. If hard links are unsupported, it falls back to
// reserving dest with O_EXCL and renaming over the reservation.
func claimAndMove(partPath, dest string) (bool, error) {
	err := os.Link(partPath, dest)
	if err == nil {
		_ = os.Remove(partPath)
		return true, nil
	}
	if errors.Is(err, os.ErrExist) {
		return false, nil
	}
	var linkErr *os.LinkError
	if errors.As(err, &linkErr) {
		switch {
		case errors.Is(linkErr.Err, syscall.EPERM),
			errors.Is(linkErr.Err, syscall.EOPNOTSUPP),
			errors.Is(linkErr.Err, syscall.ENOTSUP),
			errors.Is(linkErr.Err, syscall.EXDEV),
			errors.Is(linkErr.Err, syscall.ENOSYS):
			return reserveAndRename(partPath, dest)
		}
	}
	return false, err
}

func reserveAndRename(partPath, dest string) (bool, error) {
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		return false, err
	}
	_ = f.Close()
	if err := os.Rename(partPath, dest); err != nil {
		_ = os.Remove(dest)
		return false, err
	}
	return true, nil
}

// DocumentsDir returns the user's Documents directory.
func DocumentsDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Documents"), nil
}
