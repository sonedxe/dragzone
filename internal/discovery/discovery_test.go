package discovery

import (
	"encoding/json"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"
)

func freeUDPPort(t *testing.T) int {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := pc.LocalAddr().(*net.UDPAddr).Port
	_ = pc.Close()
	return port
}

type collector struct {
	mu    sync.Mutex
	peers map[string]PeerInfo
}

func (c *collector) onPeer(p PeerInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.peers == nil {
		c.peers = map[string]PeerInfo{}
	}
	c.peers[p.DeviceID] = p
}

func (c *collector) get(id string) (PeerInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.peers[id]
	return p, ok
}

func (c *collector) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.peers)
}

const (
	idA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	idB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	idC = "cccccccccccccccccccccccccccccccc"
)

func TestUDPDiscoveryFindsPeers(t *testing.T) {
	port := freeUDPPort(t)
	ca, cb := &collector{}, &collector{}
	a := New(Options{
		Self:          Announcement{DeviceID: idA, Name: "Mac A", Platform: "macos", AppVersion: "1.0.0", Port: 50001},
		DiscoveryPort: port,
		EnableUDP:     true,
		OnPeer:        ca.onPeer,
	})
	b := New(Options{
		Self:          Announcement{DeviceID: idB, Name: "Windows B", Platform: "windows", AppVersion: "1.0.0", Port: 50002},
		DiscoveryPort: port,
		EnableUDP:     true,
		OnPeer:        cb.onPeer,
	})
	a.Start()
	b.Start()
	defer a.Close()
	defer b.Close()

	deadline := time.Now().Add(6 * time.Second)
	var pa, pb PeerInfo
	for time.Now().Before(deadline) {
		var oka, okb bool
		pa, oka = ca.get(idB)
		pb, okb = cb.get(idA)
		if oka && okb {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if pa.DeviceID != idB {
		t.Fatalf("A did not discover B: %+v (status %+v)", ca.peers, a.Status())
	}
	if pb.DeviceID != idA {
		t.Fatalf("B did not discover A: %+v (status %+v)", cb.peers, b.Status())
	}
	if pa.Name != "Windows B" || pa.Platform != "windows" || pa.Version != "1.0.0" {
		t.Fatalf("A saw wrong metadata for B: %+v", pa)
	}
	if pb.Name != "Mac A" || pb.Platform != "macos" {
		t.Fatalf("B saw wrong metadata for A: %+v", pb)
	}
	if _, portStr, _ := net.SplitHostPort(pa.Address); portStr != "50002" {
		t.Fatalf("A saw wrong TCP port for B: %q", pa.Address)
	}
	if _, portStr, _ := net.SplitHostPort(pb.Address); portStr != "50001" {
		t.Fatalf("B saw wrong TCP port for A: %q", pb.Address)
	}
	// A must never report itself as a peer.
	if _, self := ca.get(idA); self {
		t.Fatal("A delivered its own announcement")
	}
	st := a.Status()
	if !st.UDPListening || st.UDPError != "" {
		t.Fatalf("UDP status unhealthy: %+v", st)
	}
	if st.LastAnnounce.IsZero() {
		t.Fatalf("no announcement recorded: %+v", st)
	}
}

func TestUDPDiscoveryThreePeersAndLateJoin(t *testing.T) {
	discPort := freeUDPPort(t)
	ca, cb, cc := &collector{}, &collector{}, &collector{}
	mk := func(id, name string, tcpPort int, c *collector) *Manager {
		return New(Options{
			Self:          Announcement{DeviceID: id, Name: name, Platform: "macos", AppVersion: "1.0.0", Port: tcpPort},
			DiscoveryPort: discPort,
			EnableUDP:     true,
			OnPeer:        c.onPeer,
		})
	}
	a := mk(idA, "A", 50011, ca)
	b := mk(idB, "B", 50012, cb)
	a.Start()
	b.Start()
	time.Sleep(600 * time.Millisecond)
	// C joins late.
	c := mk(idC, "C", 50013, cc)
	c.Start()
	defer a.Close()
	defer b.Close()
	defer c.Close()

	deadline := time.Now().Add(7 * time.Second)
	for time.Now().Before(deadline) {
		if ca.count() == 2 && cb.count() == 2 && cc.count() == 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if ca.count() != 2 {
		t.Errorf("A sees %d peers, want 2: %+v", ca.count(), ca.peers)
	}
	if cb.count() != 2 {
		t.Errorf("B sees %d peers, want 2: %+v", cb.count(), cb.peers)
	}
	if cc.count() != 2 {
		t.Errorf("C sees %d peers, want 2: %+v", cc.count(), cc.peers)
	}
}

func TestUDPDiscoveryIgnoresMalformed(t *testing.T) {
	port := freeUDPPort(t)
	c := &collector{}
	m := New(Options{
		Self:          Announcement{DeviceID: idA, Name: "A", Platform: "macos", AppVersion: "1", Port: 50021},
		DiscoveryPort: port,
		EnableUDP:     true,
		OnPeer:        c.onPeer,
	})
	m.Start()
	defer m.Close()
	time.Sleep(150 * time.Millisecond)

	conn, err := net.Dial("udp4", "127.0.0.1:"+itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	bad := []any{
		"not json",
		map[string]any{"t": "announce", "proto": 2, "id": idB, "name": "B", "platform": "macos", "ver": "1", "port": 50022},
		map[string]any{"t": "announce", "proto": 1, "id": "short", "name": "B", "platform": "macos", "ver": "1", "port": 50022},
		map[string]any{"t": "announce", "proto": 1, "id": idB, "name": "", "platform": "macos", "ver": "1", "port": 50022},
		map[string]any{"t": "announce", "proto": 1, "id": idB, "name": "B", "platform": "macos", "ver": "1", "port": 0},
		map[string]any{"t": "announce", "proto": 1, "id": idB, "name": "B", "platform": "macos", "ver": "1", "port": 70000},
		map[string]any{"t": "announce", "proto": 1, "id": idB, "name": "B\nC", "platform": "macos", "ver": "1", "port": 50022},
	}
	for _, b := range bad {
		var payload []byte
		if s, ok := b.(string); ok {
			payload = []byte(s)
		} else {
			payload, _ = json.Marshal(b)
		}
		_, _ = conn.Write(payload)
	}
	// A valid one afterwards must still be accepted.
	good, _ := json.Marshal(map[string]any{"t": "announce", "proto": 1, "id": idB, "name": "Good B", "platform": "windows", "ver": "1.0", "port": 50022})
	_, _ = conn.Write(good)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if p, ok := c.get(idB); ok {
			if p.Name != "Good B" || p.Source != "broadcast" {
				t.Fatalf("unexpected peer %+v", p)
			}
			// Only the valid announcement should have been accepted.
			if c.count() != 1 {
				t.Fatalf("accepted %d peers", c.count())
			}
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("valid announcement not delivered after malformed ones: %+v", c.peers)
}

func TestMDNSDiscoveryFindsPeers(t *testing.T) {
	if testing.Short() {
		t.Skip("mDNS test takes several seconds")
	}
	ca, cb := &collector{}, &collector{}
	a := New(Options{
		Self:          Announcement{DeviceID: idA, Name: "mDNS Mac A", Platform: "macos", AppVersion: "1.0.0", Port: 50031},
		DiscoveryPort: freeUDPPort(t),
		EnableMDNS:    true,
		OnPeer:        ca.onPeer,
	})
	b := New(Options{
		Self:          Announcement{DeviceID: idB, Name: "mDNS Win B", Platform: "windows", AppVersion: "1.0.0", Port: 50032},
		DiscoveryPort: freeUDPPort(t),
		EnableMDNS:    true,
		OnPeer:        cb.onPeer,
	})
	a.Start()
	b.Start()
	defer a.Close()
	defer b.Close()

	deadline := time.Now().Add(12 * time.Second)
	var pa, pb PeerInfo
	for time.Now().Before(deadline) {
		var oka, okb bool
		pa, oka = ca.get(idB)
		pb, okb = cb.get(idA)
		if oka && okb {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if pa.DeviceID != idB {
		t.Fatalf("A did not discover B via mDNS (A status: %+v, B status: %+v)", a.Status(), b.Status())
	}
	if pb.DeviceID != idA {
		t.Fatalf("B did not discover A via mDNS (B status: %+v)", b.Status())
	}
	if pa.Source != "mdns" || pa.Name != "mDNS Win B" || pa.Platform != "windows" {
		t.Fatalf("bad mDNS peer info: %+v", pa)
	}
	if pa.Address == "" || pb.Address == "" {
		t.Fatalf("missing addresses: %q %q", pa.Address, pb.Address)
	}
}

func TestBroadcastTargets(t *testing.T) {
	targets := broadcastTargets(47834)
	if len(targets) == 0 {
		t.Fatal("no broadcast targets")
	}
	hasLimited := false
	hasLoopback := false
	for _, tg := range targets {
		if tg.Port != 47834 {
			t.Errorf("target port = %d", tg.Port)
		}
		if tg.IP.Equal(net.IPv4bcast) {
			hasLimited = true
		}
		if tg.IP.Equal(net.IPv4(127, 0, 0, 1)) {
			hasLoopback = true
		}
	}
	if !hasLimited || !hasLoopback {
		t.Fatalf("expected limited broadcast and loopback targets: %v", targets)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }
