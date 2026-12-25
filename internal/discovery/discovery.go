// Package discovery implements LAN peer discovery using mDNS/DNS-SD
// (_dragzone._tcp) with a UDP broadcast probe/announce fallback for networks
// or platforms where multicast DNS is unavailable.
//
// Discovery results are advisory hints only: the engine treats every
// discovered address as untrusted until an authenticated TLS handshake
// proves which device ID is listening there.
package discovery

import (
	"context"
	"net"
	"sync"
	"time"
)

// ProtocolVersion is advertised in discovery records.
const ProtocolVersion = 1

// PeerInfo is a discovery sighting of another DragZone device.
type PeerInfo struct {
	DeviceID string
	Name     string
	Platform string
	Version  string
	Address  string // ip:port of the peer's TCP listener
	Source   string // "mdns" or "broadcast"
}

// Announcement describes the local device in discovery packets.
type Announcement struct {
	DeviceID   string
	Name       string
	Platform   string
	AppVersion string
	Port       int // TCP transfer port
}

// Status reports the health of discovery subsystems for diagnostics.
type Status struct {
	MDNSEnabled       bool      `json:"mdns_enabled"`
	MDNSAdvertised    bool      `json:"mdns_advertised"`
	MDNSBrowsing      bool      `json:"mdns_browsing"`
	MDNSError         string    `json:"mdns_error,omitempty"`
	UDPEnabled        bool      `json:"udp_enabled"`
	UDPListening      bool      `json:"udp_listening"`
	UDPError          string    `json:"udp_error,omitempty"`
	DiscoveryPort     int       `json:"discovery_port"`
	LastAnnounce      time.Time `json:"last_announce,omitempty"`
	LastProbeReceived time.Time `json:"last_probe_received,omitempty"`
	LastPeerSeen      time.Time `json:"last_peer_seen,omitempty"`
}

// Options configures the discovery manager.
type Options struct {
	Self          Announcement
	DiscoveryPort int
	EnableMDNS    bool
	EnableUDP     bool
	OnPeer        func(PeerInfo)
	Logf          func(format string, args ...any)
}

// Manager runs mDNS and UDP broadcast discovery for one device.
type Manager struct {
	opts    Options
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	started bool

	mu         sync.Mutex
	self       Announcement
	status     Status
	udpConn    *net.UDPConn
	udpReady   bool
	mdnsServer mdnsServer
	mdnsRun    bool
}

// New creates a discovery manager. Call Start to begin advertising/browsing.
func New(opts Options) *Manager {
	if opts.DiscoveryPort == 0 {
		opts.DiscoveryPort = 47834
	}
	if opts.OnPeer == nil {
		opts.OnPeer = func(PeerInfo) {}
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	m := &Manager{opts: opts, self: opts.Self}
	m.status.DiscoveryPort = opts.DiscoveryPort
	m.status.MDNSEnabled = opts.EnableMDNS
	m.status.UDPEnabled = opts.EnableUDP
	return m
}

// Start begins discovery in background goroutines.
func (m *Manager) Start() {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return
	}
	m.started = true
	m.ctx, m.cancel = context.WithCancel(context.Background())
	m.mu.Unlock()

	if m.opts.EnableUDP {
		m.startUDP()
	}
	if m.opts.EnableMDNS {
		m.startMDNS()
	}
}

// Close stops all discovery activity.
func (m *Manager) Close() {
	m.mu.Lock()
	if !m.started {
		m.mu.Unlock()
		return
	}
	m.started = false
	cancel := m.cancel
	conn := m.udpConn
	srv := m.mdnsServer
	m.mdnsServer = nil
	m.udpReady = false
	m.mu.Unlock()

	cancel()
	if conn != nil {
		_ = conn.Close()
	}
	if srv != nil {
		srv.Shutdown()
	}
	m.wg.Wait()
	m.mu.Lock()
	m.status.MDNSAdvertised = false
	m.status.MDNSBrowsing = false
	m.status.UDPListening = false
	m.mu.Unlock()
}

// Status returns a copy of the discovery subsystem status.
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

// UpdateSelf changes the local announcement (for example after a rename) and
// re-publishes it over the active discovery channels.
func (m *Manager) UpdateSelf(ann Announcement) {
	m.mu.Lock()
	m.self = ann
	started := m.started
	udp := m.udpReady
	oldMDNS := m.mdnsServer
	m.mdnsServer = nil
	m.mu.Unlock()

	if oldMDNS != nil {
		oldMDNS.Shutdown()
	}
	if !started {
		return
	}
	if m.opts.EnableMDNS {
		// Re-register in the background so a slow mDNS stack never blocks callers.
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			m.registerMDNS()
		}()
	}
	if udp {
		go m.sendProbe()
	}
}

// AnnounceNow sends an immediate UDP broadcast announcement, if active.
func (m *Manager) AnnounceNow() {
	m.mu.Lock()
	ok := m.udpReady
	m.mu.Unlock()
	if ok {
		go m.sendAnnounce()
	}
}

// ProbeNow sends an immediate discovery probe asking peers to announce.
func (m *Manager) ProbeNow() {
	m.mu.Lock()
	ok := m.udpReady
	m.mu.Unlock()
	if ok {
		go m.sendProbe()
	}
}

func (m *Manager) currentSelf() Announcement {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.self
}

func (m *Manager) updateStatus(fn func(*Status)) {
	m.mu.Lock()
	fn(&m.status)
	m.mu.Unlock()
}

func (m *Manager) deliver(p PeerInfo) {
	if p.DeviceID == "" || p.DeviceID == m.currentSelf().DeviceID {
		return
	}
	m.updateStatus(func(s *Status) { s.LastPeerSeen = time.Now() })
	m.opts.OnPeer(p)
}
