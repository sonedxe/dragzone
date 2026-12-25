package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"dragzone/internal/config"
	"dragzone/internal/discovery"
	"dragzone/internal/identity"
	"dragzone/internal/version"
)

const (
	sendQueueCapacity = 64
	maxIncomingConns  = 64
	maxSendWorkers    = 2
)

// Timing parameters (variables so tests can shorten them).
var (
	offerTimeout         = 120 * time.Second
	receiverResumeWindow = 60 * time.Second
)

// Options configures a Node.
type Options struct {
	// ConfigDir overrides the config directory (default config.DefaultDir()).
	ConfigDir string
	// AppVersion is advertised to peers.
	AppVersion string
	// Platform overrides the detected platform name (used in tests).
	Platform string
	// ListenHost restricts the TCP listener (e.g. "127.0.0.1" in tests).
	ListenHost string
	// DiscoveryPort overrides the UDP discovery port (default 47834 or env).
	DiscoveryPort int
	// NoMDNS disables mDNS discovery.
	NoMDNS bool
	// NoUDP disables UDP broadcast discovery.
	NoUDP bool
	// OnEvent receives engine events. It must not block.
	OnEvent func(Event)
	// Logf receives diagnostic log lines (optional).
	Logf func(format string, args ...any)
}

// Node is a running DragZone engine instance.
type Node struct {
	opts     Options
	id       *identity.Identity
	store    *config.Store
	platform string
	version  string

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	ln           net.Listener
	port         int
	requested    int
	portFallback bool
	listenHost   string
	listenErr    error
	closed       bool

	disc *discovery.Manager

	// maintenanceWake nudges the maintenance loop (capacity 1).
	maintenanceWake chan struct{}

	// Peers
	pmu   sync.Mutex
	peers map[string]*peerState

	// Transfers
	xmu       sync.Mutex
	xfers     map[string]*xferEntry
	xferOrder []string
	queue     chan *sendJob
	// histMu serializes history file writes (xmu must not be held while writing).
	histMu sync.Mutex

	// Incoming transfer bookkeeping
	inboundMu     sync.Mutex
	inbound       map[string]*incomingRecord
	pendingOffers map[string]*offerHandle
	inboundByConn map[string]*serverConn
	partialDir    string
	dirMu         sync.RWMutex

	// Pairing
	pairsMu sync.Mutex
	pairs   map[string]*pairSession

	// Connection tracking / limits
	connsMu sync.Mutex
	conns   map[net.Conn]struct{}
	connSem chan struct{}
	bg      sync.WaitGroup

	closeOnce sync.Once
}

// spawn runs fn in a tracked background goroutine unless the node is closed.
func (n *Node) spawn(fn func()) bool {
	n.connsMu.Lock()
	if n.closed {
		n.connsMu.Unlock()
		return false
	}
	n.bg.Add(1)
	n.connsMu.Unlock()
	go func() {
		defer n.bg.Done()
		fn()
	}()
	return true
}

// PlatformName maps Go's GOOS to the protocol's platform token.
func PlatformName(goos string) string {
	switch goos {
	case "darwin":
		return "macos"
	case "windows":
		return "windows"
	case "linux":
		return "linux"
	case "android":
		return "android"
	case "ios":
		return "ios"
	default:
		return goos
	}
}

func defaultDiscoveryPort() int {
	if v := strings.TrimSpace(os.Getenv("DRAGZONE_DISCOVERY_PORT")); v != "" {
		if p, err := strconv.Atoi(v); err == nil && p > 0 && p <= 65535 {
			return p
		}
	}
	return config.DefaultDiscoveryPort
}

// New initializes and starts a Node: identity, config, listener, discovery,
// maintenance, and transfer workers.
func New(opts Options) (*Node, error) {
	if opts.ConfigDir == "" {
		opts.ConfigDir = config.DefaultDir()
	}
	if opts.AppVersion == "" {
		opts.AppVersion = version.Version
	}
	if opts.Platform == "" {
		opts.Platform = PlatformName(runtime.GOOS)
	}
	if opts.DiscoveryPort == 0 {
		opts.DiscoveryPort = defaultDiscoveryPort()
	}
	if opts.OnEvent == nil {
		opts.OnEvent = func(Event) {}
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}

	store, err := config.Load(opts.ConfigDir)
	if err != nil {
		return nil, err
	}
	id, err := identity.LoadOrCreate(store.Dir())
	if err != nil {
		return nil, err
	}
	cfg := store.Config()
	partialDir, err := config.EnsureDownloadDir(cfg.DownloadDir)
	if err != nil {
		return nil, err
	}

	n := &Node{
		opts:            opts,
		id:              id,
		store:           store,
		platform:        opts.Platform,
		version:         opts.AppVersion,
		peers:           map[string]*peerState{},
		xfers:           map[string]*xferEntry{},
		inbound:         map[string]*incomingRecord{},
		pendingOffers:   map[string]*offerHandle{},
		inboundByConn:   map[string]*serverConn{},
		pairs:           map[string]*pairSession{},
		queue:           make(chan *sendJob, sendQueueCapacity),
		conns:           map[net.Conn]struct{}{},
		connSem:         make(chan struct{}, maxIncomingConns),
		partialDir:      partialDir,
		listenHost:      opts.ListenHost,
		maintenanceWake: make(chan struct{}, 1),
	}
	n.ctx, n.cancel = context.WithCancel(context.Background())

	ln, port, fallback, err := listenWithFallback(opts.ListenHost, cfg.Port)
	if err != nil {
		return nil, fmt.Errorf("engine: cannot listen on TCP port %d: %w", cfg.Port, err)
	}
	n.ln = ln
	n.port = port
	n.requested = cfg.Port
	n.portFallback = fallback

	n.disc = discovery.New(discovery.Options{
		Self:          n.announcement(),
		DiscoveryPort: opts.DiscoveryPort,
		EnableMDNS:    !opts.NoMDNS,
		EnableUDP:     !opts.NoUDP,
		OnPeer:        n.onDiscovered,
		Logf:          opts.Logf,
	})

	n.loadHistory()
	n.cleanupOldPartials()

	n.wg.Add(1 + 1 + maxSendWorkers)
	go n.acceptLoop()
	go n.maintenanceLoop()
	for i := 0; i < maxSendWorkers; i++ {
		go n.sendWorker()
	}
	if !opts.NoMDNS || !opts.NoUDP {
		n.disc.Start()
	}
	return n, nil
}

func listenWithFallback(host string, requested int) (ln net.Listener, port int, fallback bool, err error) {
	if requested < 1 || requested > 65535 {
		requested = config.DefaultPort
	}
	addr := func(p int) string {
		return net.JoinHostPort(host, strconv.Itoa(p))
	}
	ln, err = net.Listen("tcp", addr(requested))
	if err == nil {
		return ln, requested, false, nil
	}
	firstErr := err
	for p := requested + 1; p <= requested+9 && p <= 65535; p++ {
		if l2, e2 := net.Listen("tcp", addr(p)); e2 == nil {
			return l2, p, true, nil
		}
	}
	if l2, e2 := net.Listen("tcp", addr(0)); e2 == nil {
		return l2, l2.Addr().(*net.TCPAddr).Port, true, nil
	}
	return nil, 0, false, firstErr
}

func (n *Node) announcement() discovery.Announcement {
	cfg := n.store.Config()
	return discovery.Announcement{
		DeviceID:   n.id.DeviceID,
		Name:       cfg.DeviceName,
		Platform:   n.platform,
		AppVersion: n.version,
		Port:       n.port,
	}
}

// Close stops the node, closing the listener, discovery, and all connections.
// Active transfers are interrupted; partially received files are kept for a
// later resume.
func (n *Node) Close() {
	n.closeOnce.Do(func() {
		n.cancel()
		n.connsMu.Lock()
		n.closed = true
		n.connsMu.Unlock()
		if n.ln != nil {
			_ = n.ln.Close()
		}
		if n.disc != nil {
			n.disc.Close()
		}
		n.connsMu.Lock()
		for c := range n.conns {
			_ = c.Close()
		}
		n.connsMu.Unlock()
		n.wg.Wait()
		n.bg.Wait()

		// Resolve anything still marked active after shutdown.
		n.xmu.Lock()
		for _, e := range n.xfers {
			if !IsTerminalState(e.t.State) {
				e.t.State = StateCancelled
				e.t.Detail = "DragZone closed"
				e.t.SpeedBPS = 0
				e.t.ETASeconds = 0
				now := time.Now()
				e.t.CompletedAt = &now
				e.t.UpdatedAt = now
				if e.cancel != nil {
					e.cancel()
				}
			}
		}
		n.xmu.Unlock()
		n.persistHistory()
	})
}

// ID returns the local device identity.
func (n *Node) ID() *identity.Identity { return n.id }

// Store returns the config store.
func (n *Node) Store() *config.Store { return n.store }

// Port returns the actual TCP listening port.
func (n *Node) Port() int { return n.port }

// DiscoveryPort returns the UDP discovery port in use.
func (n *Node) DiscoveryPort() int { return n.opts.DiscoveryPort }

// DeviceInfo returns the local device summary.
func (n *Node) DeviceInfo() DeviceInfo {
	cfg := n.store.Config()
	return DeviceInfo{
		ID:         n.id.DeviceID,
		ShortID:    n.id.ShortID,
		Name:       cfg.DeviceName,
		Platform:   n.platform,
		AppVersion: n.version,
	}
}

func (n *Node) emit(ev Event) {
	if n.opts.OnEvent != nil {
		n.opts.OnEvent(ev)
	}
}

func (n *Node) trackConn(c net.Conn) {
	n.connsMu.Lock()
	if n.closed {
		n.connsMu.Unlock()
		_ = c.Close()
		return
	}
	n.conns[c] = struct{}{}
	n.connsMu.Unlock()
}

func (n *Node) untrackConn(c net.Conn) {
	n.connsMu.Lock()
	delete(n.conns, c)
	n.connsMu.Unlock()
}

func (n *Node) partialDirPath() string {
	n.dirMu.RLock()
	defer n.dirMu.RUnlock()
	return n.partialDir
}

func (n *Node) setPartialDir(p string) {
	n.dirMu.Lock()
	n.partialDir = p
	n.dirMu.Unlock()
}

// GetState returns a complete snapshot of node state for UI initialization.
func (n *Node) GetState() State {
	cfg := n.store.Config()
	return State{
		Device:      n.DeviceInfo(),
		Status:      n.Status(),
		Config:      cfg,
		Peers:       n.Peers(),
		Transfers:   n.Transfers(),
		Offers:      n.PendingOffers(),
		PairPrompts: n.PairPrompts(),
		Trusted:     n.store.Trusted(),
	}
}

// EmitStatus publishes a status snapshot (used after discovery changes).
func (n *Node) EmitStatus() {
	n.emit(Event{Type: EventStatus, Data: n.Status()})
}

var errNodeClosed = errors.New("engine: node is closed")

func (n *Node) isClosed() bool {
	n.connsMu.Lock()
	defer n.connsMu.Unlock()
	return n.closed
}
