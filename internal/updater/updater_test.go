package updater

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeZip(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range files {
		h := &zip.FileHeader{Name: name, Method: zip.Deflate}
		if strings.Contains(name, "MacOS/") {
			h.SetMode(0o755)
		} else {
			h.SetMode(0o644)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func shaHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestParseAndCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.2.0", "0.1.0", 1},
		{"v0.2.0", "0.1.9", 1},
		{"0.1.0", "0.2.0", -1},
		{"0.2.0", "0.2.0", 0},
		{"v1.0.0", "0.99.99", 1},
		{"0.10.0", "0.9.9", 1},
		{"1.2.3-beta.1", "1.2.2", 1},
	}
	for _, c := range cases {
		got, err := CompareVersions(c.a, c.b)
		if err != nil || got != c.want {
			t.Errorf("CompareVersions(%q,%q) = %d,%v want %d", c.a, c.b, got, err, c.want)
		}
	}
	for _, bad := range []string{"", "1.2", "1.2.3.4", "abc", "1.x.0", "v"} {
		if _, err := ParseVersion(bad); err == nil {
			t.Errorf("ParseVersion(%q) accepted invalid version", bad)
		}
	}
	if _, err := CompareVersions("bad", "0.1.0"); err == nil {
		t.Error("CompareVersions accepted invalid input")
	}
}

type feed struct {
	srv      *httptest.Server
	zipBytes []byte
	sums     string
	tag      string
	assets   []Asset
	body     string
}

func newFeed(t *testing.T, tag string, zipBytes []byte, sums string, extraAssets func(base string) []Asset, hasSums bool) *feed {
	t.Helper()
	f := &feed{zipBytes: zipBytes, sums: sums, tag: tag, body: "## Notes\n- item one\n- item two"}
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		base := f.srv.URL
		assets := []Asset{
			{Name: "DragZone-" + strings.TrimPrefix(f.tag, "v") + "-macos-arm64.zip", URL: base + "/dl/mac.zip", Size: int64(len(f.zipBytes))},
			{Name: "DragZone-" + strings.TrimPrefix(f.tag, "v") + "-windows-amd64.zip", URL: base + "/dl/win.zip", Size: int64(len(f.zipBytes))},
		}
		if hasSums {
			assets = append(assets, Asset{Name: "SHA256SUMS.txt", URL: base + "/dl/SHA256SUMS.txt", Size: int64(len(f.sums))})
		}
		if extraAssets != nil {
			assets = append(assets, extraAssets(base)...)
		}
		rel := releaseJSON{TagName: f.tag, Name: "DragZone " + f.tag, Body: f.body, HTMLURL: "https://github.com/o/r/releases/tag/" + f.tag, PublishedAt: "2026-12-25T00:00:00Z", Assets: assets}
		_ = json.NewEncoder(w).Encode(rel)
	})
	mux.HandleFunc("/dl/mac.zip", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(f.zipBytes) })
	mux.HandleFunc("/dl/win.zip", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(f.zipBytes) })
	mux.HandleFunc("/dl/SHA256SUMS.txt", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(f.sums)) })
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func testClient(srvURL string) *Client {
	return &Client{APIBase: srvURL, Repo: "o/r", AllowInsecure: true}
}

func TestCheckFindsUpdateAndSelectsAsset(t *testing.T) {
	zipBytes := makeZip(t, map[string][]byte{"DragZone.app/Contents/MacOS/DragZone": []byte("bin")})
	sums := shaHex(zipBytes) + "  DragZone-0.2.0-macos-arm64.zip\n"
	f := newFeed(t, "v0.2.0", zipBytes, sums, nil, true)
	c := testClient(f.srv.URL)

	info, err := c.Check(context.Background(), "0.1.0", "macos", "arm64")
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !info.Available || info.UpToDate || !info.CanInstall {
		t.Fatalf("expected available installable update: %+v", info)
	}
	if info.LatestVersion != "0.2.0" || info.CurrentVersion != "0.1.0" {
		t.Fatalf("versions: %+v", info)
	}
	if info.AssetName != "DragZone-0.2.0-macos-arm64.zip" || info.AssetSize != int64(len(zipBytes)) {
		t.Fatalf("asset: %+v", info)
	}
	if info.AssetURL != f.srv.URL+"/dl/mac.zip" || info.SumsURL != f.srv.URL+"/dl/SHA256SUMS.txt" {
		t.Fatalf("urls: %q %q", info.AssetURL, info.SumsURL)
	}
	if info.HTMLURL == "" || !strings.Contains(info.Notes, "item one") {
		t.Fatalf("metadata: %+v", info)
	}

	// Windows picks the windows package.
	win, err := c.Check(context.Background(), "0.1.0", "windows", "amd64")
	if err != nil || !win.Available || win.AssetName != "DragZone-0.2.0-windows-amd64.zip" || !win.CanInstall {
		t.Fatalf("windows check: %+v err=%v", win, err)
	}

	// Same or newer current version -> up to date.
	for _, cur := range []string{"0.2.0", "0.3.0", "1.0.0"} {
		up, err := c.Check(context.Background(), cur, "macos", "arm64")
		if err != nil {
			t.Fatalf("Check(%s): %v", cur, err)
		}
		if up.Available || !up.UpToDate {
			t.Fatalf("current %s: expected up to date, got %+v", cur, up)
		}
	}

	// Unsupported platform/arch combination: update exists but can't install.
	linux, err := c.Check(context.Background(), "0.1.0", "linux", "amd64")
	if err != nil || !linux.Available {
		t.Fatalf("linux check: %+v err=%v", linux, err)
	}
	if linux.CanInstall || linux.Reason == "" {
		t.Fatalf("linux should not be installable: %+v", linux)
	}
}

func TestCheckWithoutChecksumManifestIsNotInstallable(t *testing.T) {
	zipBytes := makeZip(t, map[string][]byte{"a.txt": []byte("x")})
	f := newFeed(t, "v0.2.0", zipBytes, "", nil, false)
	info, err := testClient(f.srv.URL).Check(context.Background(), "0.1.0", "macos", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	if !info.Available || info.CanInstall || info.Reason == "" {
		t.Fatalf("expected available but non-installable: %+v", info)
	}
}

func TestCheckErrors(t *testing.T) {
	// HTTP 404 from the API.
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	if _, err := testClient(srv.URL).Check(context.Background(), "0.1.0", "macos", "arm64"); err == nil {
		t.Fatal("expected error for 404")
	}
	// Invalid tag.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"not-a-version","assets":[]}`))
	}))
	defer bad.Close()
	if _, err := testClient(bad.URL).Check(context.Background(), "0.1.0", "macos", "arm64"); err == nil {
		t.Fatal("expected error for invalid tag")
	}
	// Insecure asset URLs are refused when AllowInsecure is false.
	zipBytes := makeZip(t, map[string][]byte{"a.txt": []byte("x")})
	sums := shaHex(zipBytes) + "  DragZone-0.2.0-macos-arm64.zip\n"
	f := newFeed(t, "v0.2.0", zipBytes, sums, nil, true)
	c := testClient(f.srv.URL)
	c.AllowInsecure = false
	info, err := c.Check(context.Background(), "0.1.0", "macos", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	if info.CanInstall {
		t.Fatalf("http asset accepted without AllowInsecure: %+v", info)
	}
	// Unreachable API.
	c2 := testClient("http://127.0.0.1:1")
	c2.HTTP = &http.Client{Timeout: 200_000_000}
	if _, err := c2.Check(context.Background(), "0.1.0", "macos", "arm64"); err == nil {
		t.Fatal("expected network error")
	}
}

func TestDownloadAndVerify(t *testing.T) {
	zipBytes := makeZip(t, map[string][]byte{"DragZone.app/Contents/MacOS/DragZone": []byte("binary-content")})
	sums := "# comment\n" + shaHex(zipBytes) + "  DragZone-0.2.0-macos-arm64.zip\n" + strings.Repeat("0", 64) + "  other.zip\n"
	f := newFeed(t, "v0.2.0", zipBytes, sums, nil, true)
	c := testClient(f.srv.URL)
	info, err := c.Check(context.Background(), "0.1.0", "macos", "arm64")
	if err != nil || !info.CanInstall {
		t.Fatalf("check: %+v %v", info, err)
	}
	dir := t.TempDir()
	var lastReceived, lastTotal int64
	calls := 0
	path, err := c.DownloadAndVerify(context.Background(), info, dir, func(rec, tot int64) {
		calls++
		lastReceived, lastTotal = rec, tot
	})
	if err != nil {
		t.Fatalf("DownloadAndVerify: %v", err)
	}
	if filepath.Base(path) != "DragZone-0.2.0-macos-arm64.zip" {
		t.Fatalf("path = %q", path)
	}
	got, _ := os.ReadFile(path)
	if !bytes.Equal(got, zipBytes) {
		t.Fatal("downloaded bytes differ")
	}
	if calls == 0 || lastReceived != int64(len(zipBytes)) || lastTotal != int64(len(zipBytes)) {
		t.Fatalf("progress: calls=%d rec=%d tot=%d", calls, lastReceived, lastTotal)
	}
	if _, err := os.Stat(path + ".part"); !os.IsNotExist(err) {
		t.Fatal("part file left behind")
	}
	// Extracting the verified package works and preserves the exec bit.
	dest := t.TempDir()
	if err := extractZip(path, dest, maxExtractTotal, maxExtractFiles); err != nil {
		t.Fatalf("extractZip: %v", err)
	}
	st, err := os.Stat(filepath.Join(dest, "DragZone.app", "Contents", "MacOS", "DragZone"))
	if err != nil || st.Mode().Perm()&0o111 == 0 {
		t.Fatalf("extracted executable: %v mode=%v", err, st)
	}
}

func TestDownloadRejectsTamperedOrUnlistedPackages(t *testing.T) {
	goodZip := makeZip(t, map[string][]byte{"a.txt": []byte("original")})
	sums := shaHex(goodZip) + "  DragZone-0.2.0-macos-arm64.zip\n"
	// Server serves different bytes than the checksum manifest describes.
	f := newFeed(t, "v0.2.0", []byte("tampered-bytes-not-a-zip"), sums, nil, true)
	c := testClient(f.srv.URL)
	info, err := c.Check(context.Background(), "0.1.0", "macos", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	// Fix the asset size so Check accepts it (size must be plausible).
	info.AssetSize = int64(len("tampered-bytes-not-a-zip"))
	dir := t.TempDir()
	_, err = c.DownloadAndVerify(context.Background(), info, dir, nil)
	if !errors.Is(err, ErrChecksum) {
		t.Fatalf("tampered download error = %v, want ErrChecksum", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("files left after failed verification: %v", entries)
	}

	// Manifest that does not list our asset.
	f2 := newFeed(t, "v0.2.0", goodZip, strings.Repeat("a", 64)+"  something-else.zip\n", nil, true)
	c2 := testClient(f2.srv.URL)
	info2, _ := c2.Check(context.Background(), "0.1.0", "macos", "arm64")
	if _, err := c2.DownloadAndVerify(context.Background(), info2, t.TempDir(), nil); !errors.Is(err, ErrChecksum) {
		t.Fatalf("unlisted asset error = %v, want ErrChecksum", err)
	}

	// API digest that disagrees with the manifest is refused before download.
	info3, _ := c.Check(context.Background(), "0.1.0", "macos", "arm64")
	info3.AssetDigest = "sha256:" + strings.Repeat("b", 64)
	if _, err := c.DownloadAndVerify(context.Background(), info3, t.TempDir(), nil); !errors.Is(err, ErrChecksum) {
		t.Fatalf("digest mismatch error = %v, want ErrChecksum", err)
	}

	// Non-installable info is refused.
	info4, _ := c.Check(context.Background(), "0.1.0", "macos", "arm64")
	info4.CanInstall = false
	if _, err := c.DownloadAndVerify(context.Background(), info4, t.TempDir(), nil); !errors.Is(err, ErrNoUpdate) {
		t.Fatalf("non-installable error = %v, want ErrNoUpdate", err)
	}
}

func TestExtractZipSafety(t *testing.T) {
	// Path traversal entry.
	for _, bad := range [][]string{
		{"../evil.txt"},
		{"DragZone.app/../../evil.txt"},
		{"/abs/evil.txt"},
		{"a/b/../../../evil.txt"},
	} {
		z := makeZip(t, map[string][]byte{bad[0]: []byte("x")})
		p := filepath.Join(t.TempDir(), "bad.zip")
		if err := os.WriteFile(p, z, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := extractZip(p, t.TempDir(), maxExtractTotal, 100); err == nil {
			t.Errorf("extractZip accepted traversal entry %q", bad[0])
		}
	}
	// Symlink entry.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	h := &zip.FileHeader{Name: "link"}
	h.SetMode(os.ModeSymlink | 0o777)
	w, _ := zw.CreateHeader(h)
	_, _ = w.Write([]byte("/etc/passwd"))
	_ = zw.Close()
	p := filepath.Join(t.TempDir(), "sym.zip")
	_ = os.WriteFile(p, buf.Bytes(), 0o600)
	if err := extractZip(p, t.TempDir(), maxExtractTotal, 100); err == nil {
		t.Error("extractZip accepted a symlink entry")
	}
	// Too many entries / too large.
	many := map[string][]byte{}
	for i := 0; i < 12; i++ {
		many[filepath.Join("d", string(rune('a'+i))+".txt")] = []byte("x")
	}
	zp := filepath.Join(t.TempDir(), "many.zip")
	_ = os.WriteFile(zp, makeZip(t, many), 0o600)
	if err := extractZip(zp, t.TempDir(), maxExtractTotal, 10); err == nil {
		t.Error("extractZip accepted too many entries")
	}
	big := filepath.Join(t.TempDir(), "big.zip")
	_ = os.WriteFile(big, makeZip(t, map[string][]byte{"big.bin": make([]byte, 200000)}), 0o600)
	if err := extractZip(big, t.TempDir(), 100000, 100); err == nil {
		t.Error("extractZip accepted an archive above the size limit")
	}
	// Not a zip.
	notZip := filepath.Join(t.TempDir(), "x.zip")
	_ = os.WriteFile(notZip, []byte("not a zip"), 0o600)
	if err := extractZip(notZip, t.TempDir(), maxExtractTotal, 100); err == nil {
		t.Error("extractZip accepted garbage")
	}
}

func TestParseChecksums(t *testing.T) {
	sums := []byte("# header\n" + strings.Repeat("A", 64) + "  File One.zip\n" + strings.Repeat("b", 64) + " *star.bin\nbroken line\n" + "zz " + "  weird\n")
	m := ParseChecksums(sums)
	if len(m) != 2 {
		t.Fatalf("parsed %d entries: %v", len(m), m)
	}
	if m["File One.zip"] != strings.Repeat("a", 64) {
		t.Errorf("uppercase/multi-word entry: %v", m)
	}
	if m["star.bin"] != strings.Repeat("b", 64) {
		t.Errorf("binary-mode entry: %v", m)
	}
}

func TestCheckPrefersUniversalMacOSAsset(t *testing.T) {
	zipBytes := makeZip(t, map[string][]byte{"DragZone.app/Contents/MacOS/DragZone": []byte("fat-binary")})
	sums := shaHex(zipBytes) + "  DragZone-0.2.0-macos-universal.zip\n"
	uniName := "DragZone-0.2.0-macos-universal.zip"
	extra := func(base string) []Asset {
		return []Asset{
			// The architecture-specific asset is listed first on purpose.
			{Name: "DragZone-0.2.0-macos-arm64.zip", URL: base + "/dl/mac.zip", Size: int64(len(zipBytes))},
			{Name: uniName, URL: base + "/dl/mac.zip", Size: int64(len(zipBytes))},
		}
	}
	f := newFeed(t, "v0.2.0", zipBytes, sums, extra, true)
	c := testClient(f.srv.URL)
	for _, arch := range []string{"arm64", "amd64"} {
		info, err := c.Check(context.Background(), "0.1.0", "macos", arch)
		if err != nil {
			t.Fatalf("Check(%s): %v", arch, err)
		}
		if !info.Available || !info.CanInstall || info.AssetName != uniName {
			t.Fatalf("macos/%s should pick the universal asset, got %+v", arch, info)
		}
		// The universal package verifies and downloads like any other asset.
		path, err := c.DownloadAndVerify(context.Background(), info, t.TempDir(), nil)
		if err != nil || filepath.Base(path) != uniName {
			t.Fatalf("download universal for %s: %q %v", arch, path, err)
		}
	}
}

func TestCheckFallsBackToArchSpecificMacOSAsset(t *testing.T) {
	zipBytes := makeZip(t, map[string][]byte{"a.txt": []byte("x")})
	sums := shaHex(zipBytes) + "  DragZone-0.2.0-macos-amd64.zip\n"
	// Only an Intel-specific package is published (no universal, no arm64).
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		assets := []Asset{
			{Name: "DragZone-0.2.0-macos-amd64.zip", URL: srv.URL + "/dl/mac.zip", Size: int64(len(zipBytes))},
			{Name: "SHA256SUMS.txt", URL: srv.URL + "/dl/SHA256SUMS.txt", Size: int64(len(sums))},
		}
		_ = json.NewEncoder(w).Encode(releaseJSON{TagName: "v0.2.0", HTMLURL: "https://github.com/o/r/releases/tag/v0.2.0", Assets: assets})
	})
	mux.HandleFunc("/dl/mac.zip", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(zipBytes) })
	mux.HandleFunc("/dl/SHA256SUMS.txt", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(sums)) })
	srv = httptest.NewServer(mux)
	defer srv.Close()
	c := testClient(srv.URL)

	info, err := c.Check(context.Background(), "0.1.0", "macos", "amd64")
	if err != nil {
		t.Fatal(err)
	}
	if !info.Available || !info.CanInstall || info.AssetName != "DragZone-0.2.0-macos-amd64.zip" {
		t.Fatalf("amd64 fallback: %+v", info)
	}
	path, err := c.DownloadAndVerify(context.Background(), info, t.TempDir(), nil)
	if err != nil || filepath.Base(path) != "DragZone-0.2.0-macos-amd64.zip" {
		t.Fatalf("amd64 download: %q %v", path, err)
	}
	// An Apple Silicon Mac cannot install an Intel-only package.
	arm, err := c.Check(context.Background(), "0.1.0", "macos", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	if !arm.Available || arm.CanInstall || arm.Reason == "" {
		t.Fatalf("arm64 with only amd64 asset should be non-installable: %+v", arm)
	}
}
