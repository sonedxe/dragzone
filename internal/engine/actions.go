package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"dragzone/internal/config"
)

// SettingsPatch carries optional settings updates.
type SettingsPatch struct {
	DeviceName        *string `json:"device_name,omitempty"`
	DownloadDir       *string `json:"download_dir,omitempty"`
	AutoAcceptTrusted *bool   `json:"auto_accept_trusted,omitempty"`
	Appearance        *string `json:"appearance,omitempty"`
	CheckForUpdates   *bool   `json:"check_for_updates,omitempty"`
}

// UpdateSettings validates and persists settings, applying them to the
// running node (rename updates discovery, download folder affects future
// incoming transfers).
func (n *Node) UpdateSettings(patch SettingsPatch) (config.Config, error) {
	cur := n.store.Config()
	next := cur
	if patch.DeviceName != nil {
		next.DeviceName = *patch.DeviceName
	}
	if patch.DownloadDir != nil {
		next.DownloadDir = *patch.DownloadDir
	}
	if patch.AutoAcceptTrusted != nil {
		next.AutoAcceptTrusted = *patch.AutoAcceptTrusted
	}
	if patch.Appearance != nil {
		next.Appearance = *patch.Appearance
	}
	if patch.CheckForUpdates != nil {
		next.CheckForUpdates = config.BoolPtr(*patch.CheckForUpdates)
	}
	prepared, err := config.Prepare(next)
	if err != nil {
		return cur, err
	}
	var newPartialDir string
	dirChanged := prepared.DownloadDir != cur.DownloadDir
	if dirChanged {
		newPartialDir, err = config.EnsureDownloadDir(prepared.DownloadDir)
		if err != nil {
			return cur, err
		}
	}
	updated, err := n.store.Update(func(c *config.Config) error {
		*c = prepared
		return nil
	})
	if err != nil {
		return cur, err
	}
	if dirChanged {
		n.setPartialDir(newPartialDir)
	}
	nameChanged := updated.DeviceName != cur.DeviceName
	if nameChanged && n.disc != nil {
		n.disc.UpdateSelf(n.announcement())
	}
	n.emit(Event{Type: EventConfig, Data: updated})
	n.emit(Event{Type: EventStatus, Data: n.Status()})
	return updated, nil
}

// UntrustPeer removes a device from the trusted list. It remains visible as
// an unverified device if reachable.
func (n *Node) UntrustPeer(deviceID string) error {
	if err := n.store.Untrust(deviceID); err != nil {
		return err
	}
	n.onPeerTrustChanged()
	return nil
}

// RefreshPeers asks discovery to re-probe the network and re-checks all known
// peers immediately.
func (n *Node) RefreshPeers() []Peer {
	if n.disc != nil {
		n.disc.ProbeNow()
	}
	n.pmu.Lock()
	for _, ps := range n.peers {
		if ps.inboundOnly || ps.probing {
			continue
		}
		// Force a fresh probe immediately.
		ps.lastProbeAttempt = time.Time{}
		ps.failCount = 0
	}
	n.pmu.Unlock()
	n.wakeMaintenance()
	return n.Peers()
}

// parseManualAddress accepts "host", "host:port", "[v6]:port" and returns a
// normalized "host:port" string.
func parseManualAddress(raw string, defaultPort int) (string, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "dragzone://")
	s = strings.TrimSuffix(s, "/")
	if s == "" {
		return "", errors.New("enter the other device's address, for example 192.168.1.23")
	}
	if len(s) > 255 {
		return "", errors.New("that address is too long")
	}
	for _, r := range s {
		if r <= 0x20 || r == 0x7f {
			return "", errors.New("that address contains spaces or invalid characters")
		}
	}
	host, portStr, err := net.SplitHostPort(s)
	if err != nil {
		// No port: apply the default port.
		host = strings.Trim(s, "[]")
		portStr = strconv.Itoa(defaultPort)
	}
	if host == "" {
		return "", errors.New("that address is missing a host")
	}
	for _, r := range host {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '.' || r == '-' || r == '_' || r == ':' || r == '%'
		if !ok {
			return "", errors.New("that doesn't look like a local address — enter an IP address or hostname like 192.168.1.23")
		}
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", errors.New("the port must be a number between 1 and 65535")
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), nil
}

// ConnectByAddress connects to a device by IP/hostname (manual discovery).
// On success the device is added to the nearby list and returned.
func (n *Node) ConnectByAddress(raw string) (Peer, error) {
	addr, err := parseManualAddress(raw, n.store.Config().Port)
	if err != nil {
		return Peer{}, err
	}
	ctx, cancel := context.WithTimeout(n.ctx, 6*time.Second)
	defer cancel()
	start := time.Now()
	conn, derr := n.dialPeer(ctx, addr, "", 5*time.Second)
	if derr != nil {
		return Peer{}, manualConnectError(addr, derr)
	}
	latency := time.Since(start)
	hello := conn.hello
	_ = conn.Close()

	now := time.Now()
	n.pmu.Lock()
	ps := n.peers[hello.DeviceID]
	if ps == nil {
		ps = &peerState{id: hello.DeviceID, sources: map[string]bool{}}
		n.peers[hello.DeviceID] = ps
	}
	ps.name = hello.Name
	ps.platform = hello.Platform
	ps.version = hello.AppVersion
	ps.address = addr
	ps.manual = true
	ps.inboundOnly = false
	ps.discovered = false
	ps.sources["manual"] = true
	ps.reachable = true
	ps.latency = latency
	ps.lastSeen = now
	ps.lastProbeOK = now
	ps.failCount = 0
	ps.lastError = ""
	ps.lastProbeAttempt = now
	ps.probing = false
	snap := n.buildPeer(ps)
	n.pmu.Unlock()
	n.emitPeers()
	return snap, nil
}

func manualConnectError(addr string, err error) error {
	switch {
	case errors.Is(err, errHandshakeFailed), errors.Is(err, errProtocolMismatch), errors.Is(err, errIdentityMismatch):
		return fmt.Errorf("something answered at %s, but it isn't a compatible DragZone device", addr)
	case isTimeoutErr(err) || errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("no response from %s — check the address, make sure DragZone is open on the other device, and confirm both devices are on the same network (guest Wi-Fi and client isolation block direct connections)", addr)
	case isConnRefused(err):
		return fmt.Errorf("connection refused at %s — make sure DragZone is open on the other device and that the address and port match what it shows", addr)
	default:
		return fmt.Errorf("couldn't connect to %s: %v", addr, err)
	}
}

func isConnRefused(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection refused") || strings.Contains(msg, "actively refused")
}

// RemovePeer removes a manually added device from the nearby list. Discovered
// devices reappear with their next announcement.
func (n *Node) RemovePeer(peerID string) error {
	n.pmu.Lock()
	ps := n.peers[peerID]
	removed := false
	if ps != nil && ps.manual {
		delete(n.peers, peerID)
		removed = true
	}
	n.pmu.Unlock()
	if !removed {
		return errors.New("only manually added devices can be removed")
	}
	n.emitPeers()
	return nil
}
