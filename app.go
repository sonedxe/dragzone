package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"

	"dragzone/internal/config"
	"dragzone/internal/engine"
	"dragzone/internal/version"
)

// App is the Wails-bound bridge between the frontend and the transfer engine.
type App struct {
	ctx context.Context

	mu         sync.RWMutex
	node       *engine.Node
	startupErr error
	qaServer   *http.Server
}

// AppInfo is static runtime information for the About/Diagnostics views.
type AppInfo struct {
	Version    string `json:"version"`
	Protocol   int    `json:"protocol"`
	Platform   string `json:"platform"`
	Arch       string `json:"arch"`
	ConfigDir  string `json:"config_dir,omitempty"`
	BuildType  string `json:"build_type,omitempty"`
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
		Version:  version.Version,
		Protocol: version.ProtocolVersion,
		Platform: engine.PlatformName(runtime.GOOS),
		Arch:     runtime.GOARCH,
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

// ShowInFolder reveals a received file in Finder / Explorer / file manager.
func (a *App) ShowInFolder(path string) error {
	if path == "" {
		return errors.New("no file path")
	}
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("the file is no longer there: %v", err)
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", "-R", path)
	case "windows":
		cmd = exec.Command("explorer", "/select,"+filepath.Clean(path))
	default:
		cmd = exec.Command("xdg-open", filepath.Dir(path))
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("couldn't open the file manager: %v", err)
	}
	go func() { _ = cmd.Wait() }()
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
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", dir)
	case "windows":
		cmd = exec.Command("explorer", filepath.Clean(dir))
	default:
		cmd = exec.Command("xdg-open", dir)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("couldn't open the folder: %v", err)
	}
	go func() { _ = cmd.Wait() }()
	return nil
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
