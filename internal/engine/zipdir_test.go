package engine

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFolderZipName(t *testing.T) {
	cases := map[string]string{
		"Project":          "Project.zip",
		"Design Assets":    "Design Assets.zip",
		"already.zip":      "already.zip",
		"BACKUP.ZIP":       "BACKUP.ZIP",
		"CON":              "_CON.zip",
		"nul":              "_nul.zip",
		"trailing dots...": "trailing dots.zip",
		"a:b?c":            "a_b_c.zip",
		"line\nbreak":      "linebreak.zip",
		"":                 "Folder.zip",
		"..":               "Folder.zip",
		"   ":              "Folder.zip",
	}
	for in, want := range cases {
		if got := folderZipName(in); got != want {
			t.Errorf("folderZipName(%q) = %q, want %q", in, got, want)
		}
	}
	long := folderZipName(strings.Repeat("é", 300))
	if len(long) > 200 || !strings.HasSuffix(long, ".zip") {
		t.Errorf("long folder name not bounded: len=%d", len(long))
	}
}

func TestZipDirectoryContents(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "My Project")
	writeFile(t, filepath.Join(root, "readme.txt"), []byte("hello world"))
	writeFile(t, filepath.Join(root, "sub", "data.json"), []byte(`{"a":1}`))
	jpg := bytes.Repeat([]byte{0xAB, 0xCD, 0xEF, 0x01}, 1000)
	writeFile(t, filepath.Join(root, "sub", "deep", "pic.jpg"), jpg)
	writeFile(t, filepath.Join(root, ".hidden"), []byte("secret"))
	if err := os.MkdirAll(filepath.Join(root, "empty-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "readme.txt"), filepath.Join(root, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "sub"), filepath.Join(root, "linkdir")); err != nil {
		t.Fatal(err)
	}

	est, err := estimateZip(context.Background(), root)
	if err != nil {
		t.Fatalf("estimateZip: %v", err)
	}
	wantBytes := int64(len("hello world") + len(`{"a":1}`) + len(jpg) + len("secret") + len("hello world"))
	if est.TotalBytes != wantBytes {
		t.Fatalf("estimate bytes = %d, want %d", est.TotalBytes, wantBytes)
	}
	if est.Files != 5 || est.Dirs != 3 {
		t.Fatalf("estimate files=%d dirs=%d, want 5/3", est.Files, est.Dirs)
	}

	var progress []int64
	zipPath, size, sha, err := zipDirectory(context.Background(), root, "My Project.zip", func(done int64) {
		progress = append(progress, done)
	})
	if err != nil {
		t.Fatalf("zipDirectory: %v", err)
	}
	defer os.RemoveAll(filepath.Dir(zipPath))
	if filepath.Base(zipPath) != "My Project.zip" {
		t.Fatalf("zip path = %q", zipPath)
	}
	data, err := os.ReadFile(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(data)) != size {
		t.Fatalf("reported size %d != actual %d", size, len(data))
	}
	if sha != shaHex(data) {
		t.Fatalf("reported sha %s != actual %s", sha, shaHex(data))
	}
	if len(progress) == 0 || progress[len(progress)-1] != wantBytes {
		t.Fatalf("progress = %v, want final %d", progress, wantBytes)
	}

	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("zip.OpenReader: %v", err)
	}
	entries := map[string]*zip.File{}
	for _, f := range zr.File {
		entries[f.Name] = f
	}
	wantFiles := map[string][]byte{
		"My Project/readme.txt":       []byte("hello world"),
		"My Project/sub/data.json":    []byte(`{"a":1}`),
		"My Project/sub/deep/pic.jpg": jpg,
		"My Project/.hidden":          []byte("secret"),
		"My Project/link.txt":         []byte("hello world"),
	}
	for name, want := range wantFiles {
		f, ok := entries[name]
		if !ok {
			t.Errorf("missing zip entry %q (have %v)", name, entryNames(entries))
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(rc)
		rc.Close()
		if !bytes.Equal(got, want) {
			t.Errorf("entry %q content mismatch", name)
		}
	}
	wantDirs := []string{"My Project/", "My Project/sub/", "My Project/sub/deep/", "My Project/empty-dir/"}
	for _, d := range wantDirs {
		f, ok := entries[d]
		if !ok || !f.FileInfo().IsDir() {
			t.Errorf("missing directory entry %q", d)
		}
	}
	for name := range entries {
		if strings.Contains(name, "linkdir") {
			t.Errorf("directory symlink was followed: %q", name)
		}
	}
	if entries["My Project/sub/deep/pic.jpg"].Method != zip.Store {
		t.Errorf("already-compressed .jpg should be stored, not deflated")
	}
	if entries["My Project/readme.txt"].Method != zip.Deflate {
		t.Errorf("text file should be deflated")
	}
	// The temp archive lives in its own temp directory.
	if !strings.HasPrefix(filepath.Base(filepath.Dir(zipPath)), "dragzone-zip-") {
		t.Errorf("zip path not in temp dir: %q", zipPath)
	}
}

func entryNames(m map[string]*zip.File) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func countZipTempDirs() int {
	matches, _ := filepath.Glob(filepath.Join(os.TempDir(), "dragzone-zip-*"))
	return len(matches)
}

func readZipFromDisk(t *testing.T, path string) map[string][]byte {
	t.Helper()
	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatalf("open received zip: %v", err)
	}
	defer zr.Close()
	out := map[string][]byte{}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		rc.Close()
		out[f.Name] = b
	}
	return out
}

func TestSendFolderIsZippedAndDelivered(t *testing.T) {
	tempBefore := countZipTempDirs()
	a := newHarness(t, "Alpha", harnessOpts{})
	b := newHarness(t, "Beta", harnessOpts{})
	connectBoth(t, a, b)

	parent := t.TempDir()
	folder := filepath.Join(parent, "Design Assets")
	textData := []byte("project brief\n")
	binData := bytes.Repeat([]byte{7, 42, 99, 1, 250}, 120000) // ~600 KB
	writeFile(t, filepath.Join(folder, "brief.txt"), textData)
	writeFile(t, filepath.Join(folder, "models", "chair.glb"), binData)
	writeFile(t, filepath.Join(folder, "models", "notes.md"), []byte("# Notes\n- one\n"))
	if err := os.MkdirAll(filepath.Join(folder, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}

	ids, err := a.node.SendFiles(b.node.ID().DeviceID, []string{folder})
	if err != nil {
		t.Fatalf("SendFiles(folder): %v", err)
	}
	if len(ids) != 1 {
		t.Fatalf("expected 1 transfer, got %d", len(ids))
	}
	id := ids[0]
	offer := b.waitOffer(id, 10*time.Second)
	if offer.FileName != "Design Assets.zip" || offer.SafeName != "Design Assets.zip" {
		t.Fatalf("offer name = %q / %q, want Design Assets.zip", offer.FileName, offer.SafeName)
	}
	if offer.Size <= 0 {
		t.Fatalf("offer size = %d", offer.Size)
	}
	// While compressing/waiting the sender names the archive, not the folder.
	tr, _ := a.transfer(id)
	if tr.FileName != "Design Assets.zip" {
		t.Fatalf("sender transfer FileName = %q", tr.FileName)
	}
	if err := b.node.RespondOffer(id, true); err != nil {
		t.Fatal(err)
	}
	sent := a.waitTransfer(id, 20*time.Second, StateDone, StateFailed, StateRejected, StateCancelled)
	recv := b.waitTransfer(id, 10*time.Second, StateDone, StateFailed, StateRejected, StateCancelled)
	if sent.State != StateDone || recv.State != StateDone {
		t.Fatalf("states sent=%s (%s) recv=%s (%s)", sent.State, sent.Detail, recv.State, recv.Detail)
	}
	if recv.SavedName != "Design Assets.zip" || recv.SavedPath != filepath.Join(b.dl, "Design Assets.zip") {
		t.Fatalf("saved as %q at %q", recv.SavedName, recv.SavedPath)
	}
	files := readZipFromDisk(t, recv.SavedPath)
	if !bytes.Equal(files["Design Assets/brief.txt"], textData) {
		t.Errorf("brief.txt content mismatch in received zip")
	}
	if !bytes.Equal(files["Design Assets/models/chair.glb"], binData) {
		t.Errorf("chair.glb content mismatch in received zip (len %d)", len(files["Design Assets/models/chair.glb"]))
	}
	if !bytes.Equal(files["Design Assets/models/notes.md"], []byte("# Notes\n- one\n")) {
		t.Errorf("notes.md content mismatch")
	}
	if len(files) != 3 {
		t.Errorf("received zip has %d files, want 3: %v", len(files), len(files))
	}
	// The original folder is untouched.
	orig, _ := os.ReadFile(filepath.Join(folder, "brief.txt"))
	if !bytes.Equal(orig, textData) {
		t.Errorf("source folder modified")
	}
	// The temporary archive is cleaned up after completion.
	waitFor(t, "zip temp dir cleaned", 3*time.Second, func() bool { return countZipTempDirs() <= tempBefore })
}

func TestFolderRetryRezipsAfterRejection(t *testing.T) {
	a := newHarness(t, "Alpha", harnessOpts{})
	b := newHarness(t, "Beta", harnessOpts{})
	connectBoth(t, a, b)
	folder := filepath.Join(t.TempDir(), "Archive Folder")
	writeFile(t, filepath.Join(folder, "a.txt"), []byte("alpha"))
	writeFile(t, filepath.Join(folder, "sub", "b.txt"), []byte("beta"))

	ids, err := a.node.SendFiles(b.node.ID().DeviceID, []string{folder})
	if err != nil {
		t.Fatal(err)
	}
	id := ids[0]
	b.waitOffer(id, 10*time.Second)
	if err := b.node.RespondOffer(id, false); err != nil {
		t.Fatal(err)
	}
	a.waitTransfer(id, 10*time.Second, StateRejected)
	// Retrying re-zips the folder (the first temp archive was deleted).
	newID, err := a.node.RetryTransfer(id)
	if err != nil {
		t.Fatalf("RetryTransfer: %v", err)
	}
	offer := b.waitOffer(newID, 10*time.Second)
	if offer.FileName != "Archive Folder.zip" {
		t.Fatalf("retry offer name = %q", offer.FileName)
	}
	if err := b.node.RespondOffer(newID, true); err != nil {
		t.Fatal(err)
	}
	recv := b.waitTransfer(newID, 20*time.Second, StateDone, StateFailed)
	if recv.State != StateDone {
		t.Fatalf("retry state = %s (%s)", recv.State, recv.Detail)
	}
	files := readZipFromDisk(t, recv.SavedPath)
	if string(files["Archive Folder/a.txt"]) != "alpha" || string(files["Archive Folder/sub/b.txt"]) != "beta" {
		t.Fatalf("retry zip contents wrong: %v", files)
	}
}

func TestFolderCancelWhileCompressing(t *testing.T) {
	tempBefore := countZipTempDirs()
	a := newHarness(t, "Alpha", harnessOpts{})
	b := newHarness(t, "Beta", harnessOpts{})
	connectBoth(t, a, b)
	folder := filepath.Join(t.TempDir(), "Big Folder")
	blob := bytes.Repeat([]byte{1, 2, 3, 4, 5, 6, 7, 8}, 1<<20) // 8 MiB incompressible-ish pattern
	for i := 0; i < 8; i++ {
		writeFile(t, filepath.Join(folder, "part-"+string(rune('a'+i))+".bin"), blob)
	}
	ids, err := a.node.SendFiles(b.node.ID().DeviceID, []string{folder})
	if err != nil {
		t.Fatal(err)
	}
	id := ids[0]
	// Wait until compression has actually started, then cancel.
	waitFor(t, "compression started", 5*time.Second, func() bool {
		tr, ok := a.transfer(id)
		return ok && tr.State == StatePreparing && tr.Bytes > 0
	})
	if err := a.node.CancelTransfer(id); err != nil {
		t.Fatalf("CancelTransfer: %v", err)
	}
	sent := a.waitTransfer(id, 5*time.Second, StateCancelled, StateFailed, StateDone)
	if sent.State != StateCancelled {
		t.Fatalf("state after cancel = %s (%s)", sent.State, sent.Detail)
	}
	// No offer should reach the receiver and the temp archive must be removed.
	time.Sleep(250 * time.Millisecond)
	if len(b.node.PendingOffers()) != 0 {
		t.Fatalf("cancelled folder produced an offer")
	}
	waitFor(t, "zip temp dir cleaned after cancel", 3*time.Second, func() bool { return countZipTempDirs() <= tempBefore })
}

func TestFolderWithPreparingProgressDetail(t *testing.T) {
	a := newHarness(t, "Alpha", harnessOpts{})
	b := newHarness(t, "Beta", harnessOpts{})
	connectBoth(t, a, b)
	folder := filepath.Join(t.TempDir(), "Docs")
	data := bytes.Repeat([]byte("compressible text line\n"), 60000) // ~1.4 MB
	writeFile(t, filepath.Join(folder, "big.txt"), data)
	ids, err := a.node.SendFiles(b.node.ID().DeviceID, []string{folder})
	if err != nil {
		t.Fatal(err)
	}
	id := ids[0]
	b.waitOffer(id, 10*time.Second)
	// The archive is much smaller than the source for compressible data.
	tr, _ := a.transfer(id)
	if tr.FileName != "Docs.zip" || tr.State != StateWaiting || tr.Size <= 0 || tr.Size >= int64(len(data)) {
		t.Fatalf("sender state while waiting: %+v (source %d bytes)", tr, len(data))
	}
	if err := b.node.RespondOffer(id, true); err != nil {
		t.Fatal(err)
	}
	recv := b.waitTransfer(id, 15*time.Second, StateDone, StateFailed)
	if recv.State != StateDone {
		t.Fatalf("state = %s (%s)", recv.State, recv.Detail)
	}
	files := readZipFromDisk(t, recv.SavedPath)
	if !bytes.Equal(files["Docs/big.txt"], data) {
		t.Fatalf("compressed folder content mismatch")
	}
}
