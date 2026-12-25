package discovery

import (
	"context"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/grandcat/zeroconf"
)

const (
	mdnsService  = "_dragzone._tcp"
	mdnsDomain   = "local."
	mdnsBrowse   = 9 * time.Second
	mdnsRestart  = 500 * time.Millisecond
)

// mdnsServer is the subset of *zeroconf.Server used by the manager.
type mdnsServer interface {
	Shutdown()
}

func (m *Manager) startMDNS() {
	m.wg.Add(2)
	go func() {
		defer m.wg.Done()
		m.registerMDNS()
	}()
	go m.mdnsBrowseLoop()
}

func (m *Manager) registerMDNS() {
	if m.ctx.Err() != nil {
		return
	}
	self := m.currentSelf()
	instance := "DragZone-" + self.DeviceID
	if len(self.DeviceID) >= 8 {
		instance = "DragZone-" + self.DeviceID[:8]
	}
	name := self.Name
	if len(name) > 180 {
		name = name[:180]
	}
	txt := []string{
		"id=" + self.DeviceID,
		"name=" + name,
		"platform=" + self.Platform,
		"ver=" + self.AppVersion,
		"proto=1",
	}
	port := self.Port
	if port <= 0 || port > 65535 {
		port = 47833
	}
	srv, err := zeroconf.Register(instance, mdnsService, mdnsDomain, port, txt, nil)
	if err != nil {
		m.updateStatus(func(s *Status) {
			s.MDNSAdvertised = false
			s.MDNSError = err.Error()
		})
		return
	}
	m.mu.Lock()
	// If Close or another UpdateSelf raced us, shut the new server down.
	if m.ctx.Err() != nil {
		m.mu.Unlock()
		srv.Shutdown()
		return
	}
	old := m.mdnsServer
	m.mdnsServer = srv
	m.mu.Unlock()
	if old != nil {
		old.Shutdown()
	}
	m.updateStatus(func(s *Status) {
		s.MDNSAdvertised = true
	})
}

func (m *Manager) mdnsBrowseLoop() {
	defer m.wg.Done()
	for {
		if m.ctx.Err() != nil {
			return
		}
		m.browseOnce()
		select {
		case <-time.After(mdnsRestart):
		case <-m.ctx.Done():
			return
		}
	}
}

func (m *Manager) browseOnce() {
	resolver, err := zeroconf.NewResolver(zeroconf.SelectIPTraffic(zeroconf.IPv4))
	if err != nil {
		m.updateStatus(func(s *Status) { s.MDNSError = err.Error() })
		return
	}
	bctx, cancel := context.WithTimeout(m.ctx, mdnsBrowse)
	defer cancel()
	entries := make(chan *zeroconf.ServiceEntry, 32)
	if err := resolver.Browse(bctx, mdnsService, mdnsDomain, entries); err != nil {
		m.updateStatus(func(s *Status) { s.MDNSError = err.Error() })
		return
	}
	m.updateStatus(func(s *Status) {
		s.MDNSBrowsing = true
		s.MDNSError = ""
	})
	for e := range entries {
		if e != nil {
			m.handleMDNSEntry(e)
		}
	}
	// entries is closed when the browse context ends.
}

func parseTXT(txt []string) map[string]string {
	out := make(map[string]string, len(txt))
	for _, kv := range txt {
		i := strings.IndexByte(kv, '=')
		if i <= 0 {
			continue
		}
		out[kv[:i]] = kv[i+1:]
	}
	return out
}

func (m *Manager) handleMDNSEntry(e *zeroconf.ServiceEntry) {
	fields := parseTXT(e.Text)
	id := fields["id"]
	if !validDeviceID(id) || id == m.currentSelf().DeviceID {
		return
	}
	if fields["proto"] != "1" {
		return
	}
	name := fields["name"]
	platform := fields["platform"]
	ver := fields["ver"]
	if !validPeerFields(name, platform, ver, e.Port) {
		return
	}
	var ip net.IP
	for _, a := range e.AddrIPv4 {
		if a4 := a.To4(); a4 != nil && !a4.IsUnspecified() && !a4.IsLoopback() {
			ip = a4
			break
		}
	}
	if ip == nil {
		for _, a := range e.AddrIPv4 {
			if a4 := a.To4(); a4 != nil && a4.IsLoopback() {
				ip = a4
				break
			}
		}
	}
	if ip == nil {
		return
	}
	m.deliver(PeerInfo{
		DeviceID: id,
		Name:     strings.TrimSpace(name),
		Platform: platform,
		Version:  ver,
		Address:  net.JoinHostPort(ip.String(), strconv.Itoa(e.Port)),
		Source:   "mdns",
	})
}
