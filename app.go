package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"

	"dragzone/internal/config"
	"dragzone/internal/engine"
	"dragzone/internal/sysopen"
	"dragzone/internal/updater"
	"dragzone/internal/version"
)

// App is the Wails-bound bridge between the frontend and the transfer engine.
type App struct {
	ctx context.Context

	mu         sync.RWMutex
	node       *engine.Node
	startupErr error
	qaServer   *http.Server

	updateMu    sync.Mutex
	updateCache *updater.UpdateInfo
}

// UpdateProgress is emitted as the "update_progress" event during InstallUpdate.
type UpdateProgress struct {
	Phase    string `json:"phase"` // downloading | verifying | extracting | installing | restarting
	Received int64  `json:"received,omitempty"`
	Total    int64  `json:"total,omitempty"`
	Percent  int    `json:"percent,omitempty"`
	Message  string `json:"message,omitempty"`
}

// AppInfo is static runtime information for the About/Diagnostics views.
type AppInfo struct {
	Version   string `json:"version"`
	Protocol  int    `json:"protocol"`
	Platform  string `json:"platform"`
	Arch      string `json:"arch"`
	ConfigDir string `json:"config_dir,omitempty"`
	BuildType string `json:"build_type,omitempty"`
	// Universal is true for macOS builds containing both arm64 and x86_64.
	Universal bool `json:"universal"`
	// ReleaseNotes holds the bundled "What's new" text for the running version.
	ReleaseNotes string `json:"release_notes,omitempty"`
}

// NewApp constructs the bound application object.
func NewApp() *App { return &App{} }

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx

	opts := engine.Options{
		AppVersion: version.Version,
		OnEvent:    a.onEngineEvent,
		Logf: func(format string, args ...any) {
			println(fmt.Sprintf("engine: "+format, args...))
		},
	}
	// Optional test-only overrides (used by the automated QA harness).
	if host := strings.TrimSpace(os.Getenv("DRAGZONE_LISTEN")); host != "" {
		opts.ListenHost = host
	}
	node, err := engine.New(opts)
	if err != nil {
		a.mu.Lock()
		a.startupErr = err
		a.mu.Unlock()
		println("engine startup error:", err.Error())
		return
	}
	a.mu.Lock()
	a.node = node
	a.mu.Unlock()

	// Remove leftovers from an earlier in-app update (e.g. DragZone.exe.old)
	// and stale update packages older than a day.
	updater.CleanupLeftovers()
	cleanupStaleUpdates(filepath.Join(node.Store().Dir(), "updates"))
	if node.Store().Config().AutoCheckUpdates() {
		go a.autoUpdateCheck()
	}

	if addr := strings.TrimSpace(os.Getenv("DRAGZONE_QA_CONTROL")); addr != "" {
		a.startQAControl(addr)
	}
}

func (a *App) shutdown(ctx context.Context) {
	if a.qaServer != nil {
		_ = a.qaServer.Close()
	}
	if node := a.getNode(); node != nil {
		node.Close()
	}
}

func (a *App) getNode() *engine.Node {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.node
}

func (a *App) nodeOrErr() (*engine.Node, error) {
	a.mu.RLock()
	node, serr := a.node, a.startupErr
	a.mu.RUnlock()
	if node != nil {
		return node, nil
	}
	if serr != nil {
		return nil, fmt.Errorf("DragZone couldn't start: %v", serr)
	}
	return nil, errors.New("DragZone is still starting")
}

// onEngineEvent forwards engine events to the frontend.
func (a *App) onEngineEvent(ev engine.Event) {
	ctx := a.ctx
	if ctx == nil {
		return
	}
	wailsruntime.EventsEmit(ctx, ev.Type, ev.Data)
}

// ---- Bound methods (exposed to JS as window.go.main.App.*) ----

// GetState returns the full engine snapshot for initial rendering.
func (a *App) GetState() (engine.State, error) {
	node, err := a.nodeOrErr()
	if err != nil {
		return engine.State{}, err
	}
	return node.GetState(), nil
}

// AppInfo returns version and platform information.
func (a *App) AppInfo() AppInfo {
	info := AppInfo{
		Version:      version.Version,
		Protocol:     version.ProtocolVersion,
		Platform:     engine.PlatformName(runtime.GOOS),
		Arch:         runtime.GOARCH,
		Universal:    universalBinary(),
		ReleaseNotes: bundledReleaseNotes[version.Version],
	}
	if node := a.getNode(); node != nil {
		info.ConfigDir = node.Status().ConfigDir
	}
	return info
}

// SendFiles queues the given local files for transfer to peerID.
func (a *App) SendFiles(peerID string, paths []string) ([]string, error) {
	node, err := a.nodeOrErr()
	if err != nil {
		return nil, err
	}
	return node.SendFiles(peerID, paths)
}

// PickFiles opens the native multi-file picker and returns the chosen paths.
func (a *App) PickFiles() ([]string, error) {
	if a.ctx == nil {
		return nil, errors.New("not ready")
	}
	paths, err := wailsruntime.OpenMultipleFilesDialog(a.ctx, wailsruntime.OpenDialogOptions{
		Title: "Choose files to send",
	})
	if err != nil {
		return nil, err
	}
	if paths == nil {
		return []string{}, nil
	}
	return paths, nil
}

// PickDownloadDir opens the native folder picker for the save location.
func (a *App) PickDownloadDir() (string, error) {
	if a.ctx == nil {
		return "", errors.New("not ready")
	}
	defaultDir := ""
	if node := a.getNode(); node != nil {
		defaultDir = node.Store().Config().DownloadDir
	}
	dir, err := wailsruntime.OpenDirectoryDialog(a.ctx, wailsruntime.OpenDialogOptions{
		Title:            "Choose where received files are saved",
		DefaultDirectory: defaultDir,
	})
	if err != nil {
		return "", err
	}
	return dir, nil
}

// UpdateSettings validates and applies a settings patch.
func (a *App) UpdateSettings(patch engine.SettingsPatch) (config.Config, error) {
	node, err := a.nodeOrErr()
	if err != nil {
		return config.Config{}, err
	}
	return node.UpdateSettings(patch)
}

// RespondOffer accepts or declines a pending incoming transfer.
func (a *App) RespondOffer(transferID string, accept bool) error {
	node, err := a.nodeOrErr()
	if err != nil {
		return err
	}
	return node.RespondOffer(transferID, accept)
}

// CancelTransfer cancels an active, queued, or pending transfer.
func (a *App) CancelTransfer(transferID string) error {
	node, err := a.nodeOrErr()
	if err != nil {
		return err
	}
	return node.CancelTransfer(transferID)
}

// RetryTransfer starts a fresh outgoing transfer for a finished one.
func (a *App) RetryTransfer(transferID string) (string, error) {
	node, err := a.nodeOrErr()
	if err != nil {
		return "", err
	}
	return node.RetryTransfer(transferID)
}

// StartPairing begins verifying a nearby device with a pairing code.
func (a *App) StartPairing(peerID string) (string, error) {
	node, err := a.nodeOrErr()
	if err != nil {
		return "", err
	}
	return node.StartPairing(peerID)
}

// RespondPair approves or declines a pairing prompt.
func (a *App) RespondPair(sessionID string, approve bool) error {
	node, err := a.nodeOrErr()
	if err != nil {
		return err
	}
	return node.RespondPair(sessionID, approve)
}

// ConnectByAddress connects to a device by IP address or hostname.
func (a *App) ConnectByAddress(addr string) (engine.Peer, error) {
	node, err := a.nodeOrErr()
	if err != nil {
		return engine.Peer{}, err
	}
	return node.ConnectByAddress(addr)
}

// RemovePeer removes a manually added device from the nearby list.
func (a *App) RemovePeer(peerID string) error {
	node, err := a.nodeOrErr()
	if err != nil {
		return err
	}
	return node.RemovePeer(peerID)
}

// RefreshPeers re-probes the network and all known peers.
func (a *App) RefreshPeers() ([]engine.Peer, error) {
	node, err := a.nodeOrErr()
	if err != nil {
		return nil, err
	}
	return node.RefreshPeers(), nil
}

// UntrustPeer removes a device from the trusted list.
func (a *App) UntrustPeer(deviceID string) error {
	node, err := a.nodeOrErr()
	if err != nil {
		return err
	}
	return node.UntrustPeer(deviceID)
}

// CopyText copies text to the system clipboard.
func (a *App) CopyText(text string) {
	if a.ctx != nil {
		_ = wailsruntime.ClipboardSetText(a.ctx, text)
	}
}

// ShowInFolder reveals a received file in Finder / Explorer / file manager,
// selecting the file itself whenever the platform supports it (macOS Finder
// and Windows Explorer). If the file is gone, its folder is opened and an
// error explains that.
func (a *App) ShowInFolder(path string) error {
	if err := sysopen.Reveal(path); err != nil {
		if errors.Is(err, sysopen.ErrNotFound) {
			return errors.New("the file is no longer there — opened its folder instead")
		}
		return fmt.Errorf("couldn't open the file manager: %v", err)
	}
	return nil
}

// OpenDownloadFolder opens the configured save folder in the file manager.
func (a *App) OpenDownloadFolder() error {
	node, err := a.nodeOrErr()
	if err != nil {
		return err
	}
	dir := node.Store().Config().DownloadDir
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("couldn't create %s: %v", dir, err)
	}
	if err := sysopen.OpenDir(dir); err != nil {
		return fmt.Errorf("couldn't open the folder: %v", err)
	}
	return nil
}

// cleanupStaleUpdates removes downloaded update packages and helper scripts
// left behind by older or interrupted updates. Recent files are left alone
// because the relaunch helper may still be running right after a restart.
func cleanupStaleUpdates(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	for _, ent := range entries {
		info, ierr := ent.Info()
		if ierr != nil || info.ModTime().After(cutoff) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(dir, ent.Name()))
	}
}

// ClearHistory removes finished transfers from the Recent list and deletes
// the persisted history file. Active transfers are not affected.
func (a *App) ClearHistory() error {
	node, err := a.nodeOrErr()
	if err != nil {
		return err
	}
	return node.ClearHistory()
}

// ---- In-app updates (GitHub Releases as the update feed) ----

func (a *App) updateClient() *updater.Client {
	c := updater.NewClient()
	c.HTTP = &http.Client{Timeout: 20 * time.Second}
	if base := strings.TrimSpace(os.Getenv("DRAGZONE_UPDATE_API")); base != "" {
		// QA/self-hosted feed override (e.g. http://127.0.0.1:8080).
		c.APIBase = base
		c.AllowInsecure = true
	}
	if repo := strings.TrimSpace(os.Getenv("DRAGZONE_UPDATE_REPO")); repo != "" {
		c.Repo = repo
	}
	return c
}

func (a *App) emitUpdateProgress(p UpdateProgress) {
	if a.ctx != nil {
		wailsruntime.EventsEmit(a.ctx, "update_progress", p)
	}
}

// checkUpdateFresh queries the release feed and annotates the result with
// whether this running copy can be replaced in place.
func (a *App) checkUpdateFresh(ctx context.Context) (updater.UpdateInfo, error) {
	c := a.updateClient()
	platform := engine.PlatformName(runtime.GOOS)
	info, err := c.Check(ctx, version.Version, platform, runtime.GOARCH)
	if err != nil {
		return updater.UpdateInfo{}, err
	}
	if info.Available && info.CanInstall {
		if ierr := updater.InstallabilityCheck(); ierr != nil {
			info.CanInstall = false
			info.Reason = ierr.Error()
		}
	}
	if info.Available && info.CanInstall {
		// Keep the download location only in the server-side cache.
	}
	a.updateMu.Lock()
	cp := *info
	a.updateCache = &cp
	a.updateMu.Unlock()
	return *info, nil
}

// GetCachedUpdate returns the most recent update check result, if any.
func (a *App) GetCachedUpdate() *updater.UpdateInfo {
	a.updateMu.Lock()
	defer a.updateMu.Unlock()
	if a.updateCache == nil {
		return nil
	}
	cp := *a.updateCache
	return &cp
}

func (a *App) autoUpdateCheck() {
	select {
	case <-time.After(2500 * time.Millisecond):
	case <-a.ctx.Done():
		return
	}
	ctx, cancel := context.WithTimeout(a.ctx, 15*time.Second)
	defer cancel()
	info, err := a.checkUpdateFresh(ctx)
	if err != nil {
		return // silent when offline or GitHub is unreachable
	}
	// Emitted for both outcomes: UI shows either the update pill (available)
	// or the up-to-date state and current release notes in Settings.
	wailsruntime.EventsEmit(a.ctx, "update_available", info)
}

// CheckForUpdate asks GitHub Releases whether a newer version is available.
// It is used by the manual "Check for updates" action and by QA scripts.
func (a *App) CheckForUpdate() (updater.UpdateInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	info, err := a.checkUpdateFresh(ctx)
	if err != nil {
		return updater.UpdateInfo{}, err
	}
	if a.ctx != nil {
		wailsruntime.EventsEmit(a.ctx, "update_available", info)
	}
	return info, nil
}

// InstallUpdate downloads the latest release, verifies its SHA-256 against the
// release's SHA256SUMS.txt, installs it and restarts DragZone. Progress is
// reported through "update_progress" events.
func (a *App) InstallUpdate() error {
	node, err := a.nodeOrErr()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(a.ctx, 10*time.Minute)
	defer cancel()
	info, err := a.checkUpdateFresh(ctx)
	if err != nil {
		return err
	}
	if !info.Available {
		return updater.ErrNoUpdate
	}
	if !info.CanInstall {
		if info.Reason != "" {
			return errors.New(info.Reason)
		}
		return errors.New("updates can't be installed automatically on this copy of DragZone")
	}
	workDir := filepath.Join(node.Store().Dir(), "updates")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return err
	}
	a.emitUpdateProgress(UpdateProgress{Phase: "downloading", Total: info.AssetSize})
	lastEmit := time.Time{}
	zipPath, err := a.updateClient().DownloadAndVerify(ctx, &info, workDir, func(received, total int64) {
		now := time.Now()
		if now.Sub(lastEmit) < 150*time.Millisecond && received != total {
			return
		}
		lastEmit = now
		pct := 0
		if total > 0 {
			pct = int(received * 100 / total)
		}
		a.emitUpdateProgress(UpdateProgress{Phase: "downloading", Received: received, Total: total, Percent: pct})
	})
	if err != nil {
		return err
	}
	a.emitUpdateProgress(UpdateProgress{Phase: "verifying"})
	if err := updater.Apply(&info, zipPath, workDir, func(phase string) {
		a.emitUpdateProgress(UpdateProgress{Phase: phase})
	}); err != nil {
		return err
	}
	// The package has been extracted (and on macOS handed to the swap helper);
	// the zip itself is no longer needed.
	_ = os.Remove(zipPath)
	// The platform helper now waits for this process to exit, swaps the app
	// and relaunches it. Give the UI a moment to show "Restarting…", then quit.
	go func() {
		time.Sleep(700 * time.Millisecond)
		if a.ctx != nil {
			wailsruntime.Quit(a.ctx)
		}
	}()
	return nil
}

// OpenReleasePage opens the (validated) GitHub release page in the browser.
func (a *App) OpenReleasePage(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, "github.com") {
		return errors.New("unsupported link")
	}
	p := strings.TrimRight(u.Path, "/")
	if p != "/sonedxe/dragzone" && !strings.HasPrefix(p, "/sonedxe/dragzone/") {
		return errors.New("unsupported link")
	}
	return sysopen.OpenURL(u.String())
}

// Quit closes the application.
func (a *App) Quit() {
	if a.ctx != nil {
		wailsruntime.Quit(a.ctx)
	}
}

// ---- QA control server (only enabled when DRAGZONE_QA_CONTROL is set) ----
//
// This localhost-only endpoint lets the automated QA harness drive the same
// engine methods the UI uses while the real window is open, so screenshots
// and two-process E2E tests can exercise real states (offers, transfers,
// pairing). It is never started in normal use.

func (a *App) startQAControl(addr string) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		println("qa control listen error:", err.Error())
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/qa", a.handleQA)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	a.qaServer = srv
	go func() { _ = srv.Serve(ln) }()
	println("qa control listening on", ln.Addr().String())
}

func (a *App) handleQA(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Method    string          `json:"method"`
		Addr      string          `json:"addr,omitempty"`
		Peer      string          `json:"peer,omitempty"`
		Paths     []string        `json:"paths,omitempty"`
		ID        string          `json:"id,omitempty"`
		SessionID string          `json:"session_id,omitempty"`
		Approve   bool            `json:"approve,omitempty"`
		Accept    bool            `json:"accept,omitempty"`
		Patch     json.RawMessage `json:"patch,omitempty"`
		Path      string          `json:"path,omitempty"`
	}
	write := func(ok bool, result any, err error) {
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{"ok": ok}
		if ok {
			resp["result"] = result
		} else {
			resp["error"] = err.Error()
		}
		_ = json.NewEncoder(w).Encode(resp)
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		write(false, nil, err)
		return
	}
	node, err := a.nodeOrErr()
	if err != nil {
		write(false, nil, err)
		return
	}
	switch req.Method {
	case "state":
		write(true, node.GetState(), nil)
	case "app_info":
		write(true, a.AppInfo(), nil)
	case "peers":
		write(true, node.Peers(), nil)
	case "connect":
		p, cerr := node.ConnectByAddress(req.Addr)
		write(cerr == nil, p, cerr)
	case "send":
		ids, serr := node.SendFiles(req.Peer, req.Paths)
		write(serr == nil, ids, serr)
	case "accept":
		write(true, nil, node.RespondOffer(req.ID, true))
	case "reject":
		write(true, nil, node.RespondOffer(req.ID, false))
	case "cancel":
		write(true, nil, node.CancelTransfer(req.ID))
	case "retry":
		id, rerr := node.RetryTransfer(req.ID)
		write(rerr == nil, id, rerr)
	case "pair":
		sid, perr := node.StartPairing(req.Peer)
		write(perr == nil, sid, perr)
	case "pair_respond":
		write(true, nil, node.RespondPair(req.SessionID, req.Approve))
	case "settings":
		var patch engine.SettingsPatch
		if uerr := json.Unmarshal(req.Patch, &patch); uerr != nil {
			write(false, nil, uerr)
			return
		}
		cfg, uerr := node.UpdateSettings(patch)
		write(uerr == nil, cfg, uerr)
	case "untrust":
		write(true, nil, node.UntrustPeer(req.Peer))
	case "remove_peer":
		write(true, nil, node.RemovePeer(req.Peer))
	case "refresh":
		write(true, node.RefreshPeers(), nil)
	case "clear_history":
		write(true, nil, node.ClearHistory())
	case "check_update":
		info, uerr := a.CheckForUpdate()
		write(uerr == nil, info, uerr)
	case "update_info":
		write(true, a.GetCachedUpdate(), nil)
	case "install_update":
		uerr := a.InstallUpdate()
		write(uerr == nil, nil, uerr)
	case "quit":
		write(true, nil, nil)
		go func() {
			time.Sleep(150 * time.Millisecond)
			if a.ctx != nil {
				wailsruntime.Quit(a.ctx)
			}
		}()
	default:
		write(false, nil, errors.New("unknown QA method"))
	}
}
