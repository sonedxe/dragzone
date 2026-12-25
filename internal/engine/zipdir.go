package engine

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"dragzone/internal/fsutil"
	"dragzone/internal/proto"
)

const (
	// maxZipEntries bounds the number of files/directories archived from a
	// single dropped folder.
	maxZipEntries = 100000
	// maxZipUncompressed bounds the total uncompressed size of a folder.
	maxZipUncompressed = 512 << 30 // 512 GiB
	zipProgressEvery   = 512 << 10
)

type zipEstimate struct {
	TotalBytes int64
	Files      int
	Dirs       int
}

// folderZipName returns the offered file name for a dropped folder, e.g.
// "Project Assets" -> "Project Assets.zip". The name is sanitized so it is
// always a valid offer/destination name on every platform.
func folderZipName(base string) string {
	b := strings.TrimRight(strings.TrimSpace(base), " .")
	if b == "" || b == "." || b == ".." || b == string(filepath.Separator) {
		b = "Folder"
	}
	if !strings.HasSuffix(strings.ToLower(b), ".zip") {
		b += ".zip"
	}
	return fsutil.SanitizeFileName(b)
}

// storedExtensions are already-compressed formats: storing them in the ZIP
// without deflate is faster and produces the same size.
var storedExtensions = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true,
	".heic": true, ".heif": true, ".avif": true,
	".mp4": true, ".mov": true, ".m4v": true, ".mkv": true, ".avi": true, ".webm": true,
	".zip": true, ".gz": true, ".bz2": true, ".xz": true, ".7z": true, ".rar": true,
	".zst": true, ".br": true, ".dmg": true, ".iso": true,
	".mp3": true, ".m4a": true, ".aac": true, ".ogg": true, ".opus": true,
	".glb": true, ".blend": true, ".fbx": true, // usually large binary assets
}

func zipMethodFor(rel string) uint16 {
	if storedExtensions[strings.ToLower(filepath.Ext(rel))] {
		return zip.Store
	}
	return zip.Deflate
}

// zipRootName is the top-level folder name stored inside the archive.
func zipRootName(base string) string {
	name := fsutil.SanitizeFileName(base)
	if name == "" || name == "." || name == ".." {
		return "Folder"
	}
	return name
}

// estimateZip counts the files, directories and total bytes that will be
// archived from root. It follows symlinks that point to regular files and
// skips symlinks to directories (avoiding cycles) and special files.
func estimateZip(ctx context.Context, root string) (zipEstimate, error) {
	var est zipEstimate
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if path == root {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			info, serr := os.Stat(path)
			if serr != nil || !info.Mode().IsRegular() {
				return nil
			}
			est.Files++
			est.TotalBytes += info.Size()
		} else if d.IsDir() {
			est.Dirs++
		} else if d.Type().IsRegular() {
			info, ierr := d.Info()
			if ierr != nil {
				return ierr
			}
			est.Files++
			est.TotalBytes += info.Size()
		}
		if est.Files+est.Dirs > maxZipEntries {
			return fmt.Errorf("the folder has more than %d items", maxZipEntries)
		}
		if est.TotalBytes > maxZipUncompressed {
			return fmt.Errorf("the folder is larger than %d GB", maxZipUncompressed>>30)
		}
		return nil
	})
	if err != nil {
		return zipEstimate{}, err
	}
	return est, nil
}

// zipDirectory streams root into a temporary ZIP file named zipName, returning
// the archive path, its size and its SHA-256. The caller must remove
// filepath.Dir(zipPath) when done. onProgress receives the number of source
// bytes archived so far. Cancellation (ctx) aborts and removes the temp file.
func zipDirectory(ctx context.Context, root, zipName string, onProgress func(done int64)) (zipPath string, size int64, shaHex string, err error) {
	tmpDir, err := os.MkdirTemp("", "dragzone-zip-*")
	if err != nil {
		return "", 0, "", fmt.Errorf("couldn't create a temporary folder: %w", err)
	}
	zipPath = filepath.Join(tmpDir, zipName)
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	f, err := os.OpenFile(zipPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return "", 0, "", err
	}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()

	h := sha256.New()
	zw := zip.NewWriter(io.MultiWriter(f, h))
	rootInfo, err := os.Stat(root)
	if err != nil {
		return "", 0, "", err
	}
	base := zipRootName(filepath.Base(root))

	var done int64
	lastReport := int64(-zipProgressEvery)
	report := func(force bool) {
		if onProgress == nil {
			return
		}
		if force || done-lastReport >= zipProgressEvery {
			lastReport = done
			onProgress(done)
		}
	}
	addDir := func(rel string, info os.FileInfo) error {
		name := base + "/"
		if rel != "." && rel != "" {
			name = base + "/" + filepath.ToSlash(rel) + "/"
		}
		fh := &zip.FileHeader{Name: name, Method: zip.Store}
		fh.Modified = info.ModTime()
		fh.SetMode(info.Mode().Perm() | os.ModeDir | 0o700)
		_, cerr := zw.CreateHeader(fh)
		return cerr
	}
	buf := make([]byte, 1<<20)
	addFile := func(path, rel string, info os.FileInfo) error {
		fh := &zip.FileHeader{Name: base + "/" + filepath.ToSlash(rel), Method: zipMethodFor(rel)}
		perm := info.Mode().Perm()
		if perm == 0 {
			perm = 0o644
		}
		fh.SetMode(perm)
		fh.Modified = info.ModTime()
		w, cerr := zw.CreateHeader(fh)
		if cerr != nil {
			return cerr
		}
		in, oerr := os.Open(path)
		if oerr != nil {
			return oerr
		}
		defer in.Close()
		for {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			n, rerr := in.Read(buf)
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					return werr
				}
				done += int64(n)
				report(false)
			}
			if rerr == io.EOF {
				return nil
			}
			if rerr != nil {
				return rerr
			}
		}
	}

	if err := addDir(".", rootInfo); err != nil {
		return "", 0, "", err
	}
	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if path == root {
			return nil
		}
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		if d.Type()&os.ModeSymlink != 0 {
			info, serr := os.Stat(path)
			if serr != nil || !info.Mode().IsRegular() {
				return nil // skip broken links and directory symlinks
			}
			return addFile(path, rel, info)
		}
		if d.IsDir() {
			info, ierr := d.Info()
			if ierr != nil {
				return ierr
			}
			return addDir(rel, info)
		}
		if !d.Type().IsRegular() {
			return nil // skip sockets, devices, pipes
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		return addFile(path, rel, info)
	})
	if walkErr != nil {
		_ = zw.Close()
		return "", 0, "", walkErr
	}
	if err := ctx.Err(); err != nil {
		_ = zw.Close()
		return "", 0, "", err
	}
	if err := zw.Close(); err != nil {
		return "", 0, "", err
	}
	report(true)
	closed = true
	if err := f.Close(); err != nil {
		return "", 0, "", err
	}
	st, err := os.Stat(zipPath)
	if err != nil {
		return "", 0, "", err
	}
	if st.Size() > proto.MaxTransferSize {
		return "", 0, "", fmt.Errorf("the compressed folder is larger than the %d TiB transfer limit", proto.MaxTransferSize>>40)
	}
	ok = true
	return zipPath, st.Size(), hex.EncodeToString(h.Sum(nil)), nil
}
