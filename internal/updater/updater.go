// Package updater implements DragZone's one-click updates using GitHub
// Releases as the update feed. It checks the latest release, selects the
// asset for the current platform/architecture, downloads it with progress,
// verifies its SHA-256 against the release's SHA256SUMS.txt manifest, and
// installs it (macOS: bundle swap via a small relaunch script; Windows:
// executable swap with rollback).
package updater

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultAPIBase is the GitHub REST API endpoint.
	DefaultAPIBase = "https://api.github.com"
	// DefaultRepo is the canonical DragZone repository ("owner/name").
	DefaultRepo = "sonedxe/dragzone"
	// ReleaseDownloadBase is where release assets are published.
	ReleaseDownloadBase = "https://github.com/sonedxe/dragzone/releases/download"

	maxReleaseJSON   = 2 << 20   // 2 MiB
	maxChecksumsSize = 64 << 10  // 64 KiB
	maxAssetSize     = 400 << 20 // 400 MiB update package safety cap
	maxExtractTotal  = 900 << 20 // 900 MiB expanded safety cap
	maxExtractFiles  = 8000
)

var (
	// ErrNoUpdate is returned when installation is requested without an update.
	ErrNoUpdate = errors.New("no update is available")
	// ErrUnsupported is returned on platforms without in-app installation.
	ErrUnsupported = errors.New("in-app updates are not supported on this platform")
	// ErrCannotInstall means the running copy cannot be replaced automatically.
	ErrCannotInstall = errors.New("this copy of DragZone cannot be replaced automatically")
	// ErrChecksum means the downloaded update failed integrity verification.
	ErrChecksum = errors.New("update integrity verification failed")
)

// Client talks to a GitHub-compatible Releases API.
type Client struct {
	APIBase string
	Repo    string
	HTTP    *http.Client
	// AllowInsecure permits http:// asset URLs (only for local QA feeds).
	AllowInsecure bool
}

// NewClient returns a client for the canonical repository.
func NewClient() *Client {
	return &Client{
		APIBase: DefaultAPIBase,
		Repo:    DefaultRepo,
		HTTP:    &http.Client{Timeout: 15 * time.Second},
	}
}

func (c *Client) apiBase() string {
	if c.APIBase != "" {
		return strings.TrimRight(c.APIBase, "/")
	}
	return DefaultAPIBase
}

func (c *Client) repo() string {
	if c.Repo != "" {
		return c.Repo
	}
	return DefaultRepo
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 15 * time.Second}
}

// Asset is a release asset from the GitHub API.
type Asset struct {
	Name        string `json:"name"`
	URL         string `json:"browser_download_url"`
	Size        int64  `json:"size"`
	Digest      string `json:"digest,omitempty"`
	ContentType string `json:"content_type,omitempty"`
}

// UpdateInfo is the result of an update check, also sent to the UI.
type UpdateInfo struct {
	Available      bool   `json:"available"`
	UpToDate       bool   `json:"up_to_date"`
	CurrentVersion string `json:"current_version"`
	LatestVersion  string `json:"latest_version,omitempty"`
	Notes          string `json:"notes,omitempty"`
	PublishedAt    string `json:"published_at,omitempty"`
	HTMLURL        string `json:"html_url,omitempty"`
	AssetName      string `json:"asset_name,omitempty"`
	AssetSize      int64  `json:"asset_size,omitempty"`
	CanInstall     bool   `json:"can_install"`
	Reason         string `json:"reason,omitempty"`

	AssetURL    string `json:"-"`
	SumsURL     string `json:"-"`
	AssetDigest string `json:"-"`
}

type releaseJSON struct {
	TagName     string  `json:"tag_name"`
	Name        string  `json:"name"`
	Body        string  `json:"body"`
	HTMLURL     string  `json:"html_url"`
	PublishedAt string  `json:"published_at"`
	Draft       bool    `json:"draft"`
	Prerelease  bool    `json:"prerelease"`
	Assets      []Asset `json:"assets"`
}

// ParseVersion parses "1.2.3" or "v1.2.3" into numeric components.
func ParseVersion(s string) ([3]int, error) {
	var out [3]int
	v := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "v"))
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, fmt.Errorf("invalid version %q", s)
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, fmt.Errorf("invalid version %q", s)
		}
		out[i] = n
	}
	return out, nil
}

// CompareVersions returns 1 if a > b, -1 if a < b, 0 if equal.
func CompareVersions(a, b string) (int, error) {
	va, err := ParseVersion(a)
	if err != nil {
		return 0, err
	}
	vb, err := ParseVersion(b)
	if err != nil {
		return 0, err
	}
	for i := 0; i < 3; i++ {
		if va[i] > vb[i] {
			return 1, nil
		}
		if va[i] < vb[i] {
			return -1, nil
		}
	}
	return 0, nil
}

// AssetName returns the canonical update package name for a platform/arch.
func AssetName(platform, arch, version string) string {
	return fmt.Sprintf("DragZone-%s-%s-%s.zip", version, platform, arch)
}

func truncateText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	// Avoid cutting a UTF-8 rune in half.
	cut := max
	for cut > 0 && (s[cut]&0xc0) == 0x80 {
		cut--
	}
	return s[:cut] + "\n…"
}

func (c *Client) validAssetURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	return c.AllowInsecure && u.Scheme == "http"
}

// Check fetches the latest published release and compares it with
// currentVersion for the given platform ("macos", "windows", ...) and arch
// ("arm64", "amd64").
func (c *Client) Check(ctx context.Context, currentVersion, platform, arch string) (*UpdateInfo, error) {
	info := &UpdateInfo{CurrentVersion: currentVersion}
	endpoint := fmt.Sprintf("%s/repos/%s/releases/latest", c.apiBase(), c.repo())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "DragZone-Updater")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("couldn't reach GitHub Releases: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, errors.New("no published release was found")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub Releases returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxReleaseJSON+1))
	if err != nil {
		return nil, fmt.Errorf("couldn't read release information: %w", err)
	}
	if len(body) > maxReleaseJSON {
		return nil, errors.New("release information is unexpectedly large")
	}
	var rel releaseJSON
	if err := json.Unmarshal(body, &rel); err != nil {
		return nil, fmt.Errorf("invalid release information: %w", err)
	}
	latest := strings.TrimPrefix(strings.TrimSpace(rel.TagName), "v")
	if _, err := ParseVersion(latest); err != nil {
		return nil, fmt.Errorf("release has an invalid version tag %q", rel.TagName)
	}
	if rel.Draft || rel.Prerelease {
		info.UpToDate = true
		return info, nil
	}
	cmp, err := CompareVersions(latest, currentVersion)
	if err != nil {
		return nil, fmt.Errorf("cannot compare versions: %w", err)
	}
	info.LatestVersion = latest
	info.HTMLURL = rel.HTMLURL
	info.PublishedAt = rel.PublishedAt
	info.Notes = truncateText(strings.TrimSpace(rel.Body), 6000)
	if cmp <= 0 {
		info.UpToDate = true
		return info, nil
	}
	info.Available = true

	// Pick the asset for this platform/architecture. On macOS the universal
	// build (Apple Silicon + Intel in one package) is preferred when published;
	// otherwise fall back to the architecture-specific package.
	wanted := []string{AssetName(platform, arch, latest)}
	if platform == "macos" {
		wanted = append([]string{AssetName("macos", "universal", latest)}, wanted...)
	}
	var asset *Asset
	var sums *Asset
	for i := range rel.Assets {
		a := &rel.Assets[i]
		if a.Name == "SHA256SUMS.txt" {
			sums = a
		}
	}
	for _, want := range wanted {
		for i := range rel.Assets {
			if rel.Assets[i].Name == want {
				asset = &rel.Assets[i]
				break
			}
		}
		if asset != nil {
			break
		}
	}
	if asset == nil {
		info.Reason = fmt.Sprintf("No update package is available for %s/%s.", platform, arch)
		return info, nil
	}
	if !c.validAssetURL(asset.URL) || asset.Size <= 0 || asset.Size > maxAssetSize {
		info.Reason = "The update package has an unexpected size or location."
		return info, nil
	}
	if sums == nil || !c.validAssetURL(sums.URL) {
		info.Reason = "The release is missing its SHA-256 checksum manifest, so the update can't be verified automatically."
		return info, nil
	}
	info.AssetName = asset.Name
	info.AssetURL = asset.URL
	info.AssetSize = asset.Size
	info.AssetDigest = asset.Digest
	info.SumsURL = sums.URL
	info.CanInstall = true
	return info, nil
}

func fetchSmall(ctx context.Context, hc *http.Client, rawURL string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "DragZone-Updater")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download returned HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, errors.New("response is larger than expected")
	}
	return b, nil
}

// ParseChecksums parses a SHA256SUMS.txt manifest ("<hex>  <name>" lines).
func ParseChecksums(data []byte) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		sum := strings.ToLower(fields[0])
		name := strings.TrimPrefix(strings.Join(fields[1:], " "), "*")
		if len(sum) != 64 {
			continue
		}
		if _, err := hex.DecodeString(sum); err != nil {
			continue
		}
		out[filepath.Base(name)] = sum
	}
	return out
}

// DownloadAndVerify downloads the update package into destDir, verifies its
// SHA-256 against the release's checksum manifest (and the API digest, when
// present), and returns the verified zip path. Nothing is kept on failure.
func (c *Client) DownloadAndVerify(ctx context.Context, info *UpdateInfo, destDir string, progress func(received, total int64)) (string, error) {
	if info == nil || !info.Available || !info.CanInstall || info.AssetURL == "" || info.SumsURL == "" {
		return "", ErrNoUpdate
	}
	if !c.validAssetURL(info.AssetURL) || !c.validAssetURL(info.SumsURL) {
		return "", errors.New("update location is not allowed")
	}
	name := filepath.Base(info.AssetName)
	if name != info.AssetName || name == "." || name == ".." {
		return "", errors.New("invalid update asset name")
	}
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return "", err
	}
	hc := c.httpClient()

	// 1. Checksum manifest first, so an unverifiable update is never downloaded.
	sumsData, err := fetchSmall(ctx, hc, info.SumsURL, maxChecksumsSize)
	if err != nil {
		return "", fmt.Errorf("couldn't download the checksum manifest: %w", err)
	}
	expected, ok := ParseChecksums(sumsData)[name]
	if !ok {
		return "", fmt.Errorf("%w: SHA256SUMS.txt does not list %s", ErrChecksum, name)
	}
	if info.AssetDigest != "" {
		if d := strings.TrimPrefix(strings.ToLower(info.AssetDigest), "sha256:"); len(d) == 64 && d != expected {
			return "", fmt.Errorf("%w: release metadata digest does not match SHA256SUMS.txt", ErrChecksum)
		}
	}

	// 2. Stream the asset to a temporary file, hashing as we go.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, info.AssetURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "DragZone-Updater")
	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("download failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download returned HTTP %d", resp.StatusCode)
	}
	finalPath := filepath.Join(destDir, name)
	partPath := finalPath + ".part"
	_ = os.Remove(partPath)
	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(partPath)
		}
	}()
	h := sha256.New()
	buf := make([]byte, 64<<10)
	var received int64
	total := info.AssetSize
	if resp.ContentLength > 0 && resp.ContentLength < total {
		total = resp.ContentLength
	}
	for {
		if err := ctx.Err(); err != nil {
			_ = f.Close()
			return "", err
		}
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			received += int64(n)
			if received > maxAssetSize || (info.AssetSize > 0 && received > info.AssetSize) {
				_ = f.Close()
				return "", errors.New("update package is larger than expected")
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				_ = f.Close()
				return "", werr
			}
			h.Write(buf[:n])
			if progress != nil {
				progress(received, total)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			_ = f.Close()
			return "", fmt.Errorf("download interrupted: %w", rerr)
		}
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if info.AssetSize > 0 && received != info.AssetSize {
		return "", fmt.Errorf("%w: downloaded %d bytes, expected %d", ErrChecksum, received, info.AssetSize)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
		return "", fmt.Errorf("%w: SHA-256 mismatch", ErrChecksum)
	}
	if err := os.Rename(partPath, finalPath); err != nil {
		return "", err
	}
	cleanup = false
	return finalPath, nil
}

// extractZip safely unpacks zipPath into destDir, rejecting path traversal,
// symlinks and oversized archives.
func extractZip(zipPath, destDir string, maxTotal int64, maxEntries int) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("invalid update package: %w", err)
	}
	defer zr.Close()
	if len(zr.File) == 0 || len(zr.File) > maxEntries {
		return errors.New("update package has an unexpected number of entries")
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	cleanDest := filepath.Clean(destDir) + string(os.PathSeparator)
	var total int64
	for _, f := range zr.File {
		name := strings.ReplaceAll(f.Name, "\\", "/")
		if name == "" || strings.HasPrefix(name, "/") {
			return fmt.Errorf("unsafe path in update package: %q", f.Name)
		}
		target := filepath.Join(destDir, filepath.FromSlash(name))
		cleanTarget := filepath.Clean(target)
		if cleanTarget != filepath.Clean(destDir) && !strings.HasPrefix(cleanTarget+string(os.PathSeparator), cleanDest) {
			return fmt.Errorf("unsafe path in update package: %q", f.Name)
		}
		mode := f.Mode()
		if mode&os.ModeSymlink != 0 {
			return fmt.Errorf("update package contains a symbolic link: %q", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(cleanTarget, 0o755); err != nil {
				return err
			}
			continue
		}
		total += int64(f.UncompressedSize64)
		if total > maxTotal {
			return errors.New("update package expands beyond the allowed size")
		}
		if err := os.MkdirAll(filepath.Dir(cleanTarget), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return fmt.Errorf("cannot read update package entry %q: %w", f.Name, err)
		}
		perm := os.FileMode(0o644)
		if mode&0o111 != 0 {
			perm = 0o755
		}
		out, err := os.OpenFile(cleanTarget, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
		if err != nil {
			rc.Close()
			return err
		}
		written, cerr := io.Copy(out, io.LimitReader(rc, int64(f.UncompressedSize64)+1))
		rc.Close()
		closeErr := out.Close()
		if cerr != nil {
			return fmt.Errorf("cannot extract %q: %w", f.Name, cerr)
		}
		if closeErr != nil {
			return closeErr
		}
		if uint64(written) != f.UncompressedSize64 {
			return fmt.Errorf("update package entry %q has an inconsistent size", f.Name)
		}
		if err := os.Chmod(cleanTarget, perm); err != nil {
			return err
		}
	}
	return nil
}
