package discovery

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

const (
	udpAnnounceInterval = 2500 * time.Millisecond
	maxUDPPacket        = 2048
)

type wirePacket struct {
	T        string `json:"t"` // "announce" | "probe"
	ID       string `json:"id,omitempty"`
	Name     string `json:"name,omitempty"`
	Platform string `json:"platform,omitempty"`
	Ver      string `json:"ver,omitempty"`
	Port     int    `json:"port,omitempty"`
	UDPPort  int    `json:"udp,omitempty"`
	Proto    int    `json:"proto,omitempty"`
}

func (m *Manager) startUDP() {
	port := m.opts.DiscoveryPort
	conn, err := listenUDP4Platform(port)
	if err != nil {
		m.updateStatus(func(s *Status) {
			s.UDPListening = false
			s.UDPError = err.Error()
		})
		m.opts.Logf("discovery: UDP broadcast listener unavailable on port %d: %v", port, err)
		return
	}
	m.mu.Lock()
	m.udpConn = conn
	m.mu.Unlock()
	m.updateStatus(func(s *Status) {
		s.UDPListening = true
		s.UDPError = ""
	})

	m.wg.Add(3)
	go m.udpReadLoop(conn)
	go m.udpAnnounceLoop()
	go m.initialProbes()
}

func (m *Manager) initialProbes() {
	defer m.wg.Done()
	for _, d := range []time.Duration{120 * time.Millisecond, 1100 * time.Millisecond} {
		select {
		case <-time.After(d):
			m.sendProbe()
		case <-m.ctx.Done():
			return
		}
	}
}

func (m *Manager) udpReadLoop(conn *net.UDPConn) {
	defer m.wg.Done()
	buf := make([]byte, maxUDPPacket)
	for {
		n, addr, err := conn.ReadFromUDP(buf)
		if err != nil {
			if m.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			m.updateStatus(func(s *Status) { s.UDPError = err.Error() })
			time.Sleep(150 * time.Millisecond)
			continue
		}
		if n == 0 || n >= maxUDPPacket || addr == nil || addr.IP == nil {
			continue
		}
		var p wirePacket
		if json.Unmarshal(buf[:n], &p) != nil || p.Proto != ProtocolVersion {
			continue
		}
		self := m.currentSelf()
		if p.ID != "" && p.ID == self.DeviceID {
			continue
		}
		switch p.T {
		case "announce":
			if !validDeviceID(p.ID) || !validPeerFields(p.Name, p.Platform, p.Ver, p.Port) {
				continue
			}
			ip := addr.IP
			if ip.IsUnspecified() {
				continue
			}
			m.deliver(PeerInfo{
				DeviceID: p.ID,
				Name:     strings.TrimSpace(p.Name),
				Platform: p.Platform,
				Version:  p.Ver,
				Address:  net.JoinHostPort(ip.String(), fmt.Sprintf("%d", p.Port)),
				Source:   "broadcast",
			})
		case "probe":
			if validDeviceID(p.ID) {
				udpPort := p.UDPPort
				if udpPort < 1 || udpPort > 65535 {
					udpPort = m.opts.DiscoveryPort
				}
				m.updateStatus(func(s *Status) { s.LastProbeReceived = time.Now() })
				go m.respondToProbe(addr.IP, udpPort)
			}
		}
	}
}

func (m *Manager) respondToProbe(fromIP net.IP, udpPort int) {
	payload := m.makeAnnounce()
	targets := append(broadcastTargets(m.opts.DiscoveryPort), &net.UDPAddr{IP: fromIP, Port: udpPort})
	m.writeUDPMany(payload, targets)
}

func (m *Manager) makeAnnounce() []byte {
	self := m.currentSelf()
	name := self.Name
	if len(name) > 180 {
		name = name[:180]
	}
	p := wirePacket{
		T:        "announce",
		ID:       self.DeviceID,
		Name:     name,
		Platform: self.Platform,
		Ver:      self.AppVersion,
		Port:     self.Port,
		UDPPort:  m.opts.DiscoveryPort,
		Proto:    ProtocolVersion,
	}
	b, _ := json.Marshal(p)
	return b
}

func (m *Manager) sendAnnounce() {
	if m.ctx.Err() != nil {
		return
	}
	m.writeUDPMany(m.makeAnnounce(), broadcastTargets(m.opts.DiscoveryPort))
	m.updateStatus(func(s *Status) { s.LastAnnounce = time.Now() })
}

func (m *Manager) sendProbe() {
	if m.ctx.Err() != nil {
		return
	}
	p := wirePacket{T: "probe", ID: m.currentSelf().DeviceID, UDPPort: m.opts.DiscoveryPort, Proto: ProtocolVersion}
	b, _ := json.Marshal(p)
	m.writeUDPMany(b, broadcastTargets(m.opts.DiscoveryPort))
}

// writeUDPMany sends payload to every target best-effort. UDP sends do not
// block; per-target errors (for example interfaces without broadcast routes)
// are ignored.
func (m *Manager) writeUDPMany(payload []byte, targets []*net.UDPAddr) {
	m.mu.Lock()
	conn := m.udpConn
	m.mu.Unlock()
	if conn == nil {
		return
	}
	_ = conn.SetWriteDeadline(time.Now().Add(250 * time.Millisecond))
	for _, t := range targets {
		if t != nil {
			_, _ = conn.WriteToUDP(payload, t)
		}
	}
}

func (m *Manager) udpAnnounceLoop() {
	defer m.wg.Done()
	select {
	case <-time.After(90 * time.Millisecond):
		m.sendAnnounce()
	case <-m.ctx.Done():
		return
	}
	ticker := time.NewTicker(udpAnnounceInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			m.sendAnnounce()
		}
	}
}

// broadcastTargets lists the broadcast addresses used for UDP discovery:
// limited broadcast, each IPv4 broadcast-capable interface's directed
// broadcast address, and loopback (so two instances on one machine discover
// each other).
func broadcastTargets(port int) []*net.UDPAddr {
	seen := map[string]bool{}
	var out []*net.UDPAddr
	add := func(ip net.IP) {
		if ip == nil || ip.To4() == nil {
			return
		}
		s := ip.To4().String()
		if seen[s] {
			return
		}
		seen[s] = true
		out = append(out, &net.UDPAddr{IP: ip.To4(), Port: port})
	}
	add(net.IPv4bcast)
	add(net.IPv4(127, 0, 0, 1))
	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 || ifc.Flags&net.FlagBroadcast == 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipn.IP.To4()
			if ip4 == nil || len(ipn.Mask) < 4 {
				continue
			}
			mask := ipn.Mask[len(ipn.Mask)-4:]
			b := make(net.IP, 4)
			for i := 0; i < 4; i++ {
				b[i] = ip4[i] | ^mask[i]
			}
			add(b)
		}
	}
	return out
}

func validDeviceID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func printable(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func validPeerFields(name, platform, ver string, port int) bool {
	return strings.TrimSpace(name) != "" && len(name) <= 192 && printable(name) &&
		len(platform) <= 16 && printable(platform) &&
		len(ver) <= 32 && printable(ver) &&
		port >= 1 && port <= 65535
}
