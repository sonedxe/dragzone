package engine

import (
	"context"
	"errors"
	"net"
	"sort"
	"strings"
	"time"

	"dragzone/internal/discovery"
	"dragzone/internal/identity"
	"dragzone/internal/proto"
)

var (
	probeIntervalReachable = 8 * time.Second
	peerExpiry             = 25 * time.Second
	inboundPeerTTL         = 60 * time.Second
)

type peerState struct {
	id          string
	name        string
	platform    string
	version     string
	address     string // dialable host:port
	sources     map[string]bool
	manual      bool
	inboundOnly bool
	discovered  bool
	reachable   bool
	latency     time.Duration
	lastSeen    time.Time
	lastProbeOK time.Time

	lastProbeAttempt time.Time
	probing          bool
	failCount        int
	lastError        string
}

type peerProbeResult struct {
	id        string
	address   string
	ok        bool
	latency   time.Duration
	hello     HelloInfo
	err       error
}

// onDiscovered merges a discovery sighting into the peer table. Called from
// discovery goroutines; it only mutates state and wakes the maintenance loop.
func (n *Node) onDiscovered(p discovery.PeerInfo) {
	if !proto.IsValidDeviceID(p.DeviceID) || p.DeviceID == n.id.DeviceID {
		return
	}
	host, port, err := net.SplitHostPort(p.Address)
	if err != nil || host == "" || port == "" {
		return
	}
	now := time.Now()
	n.pmu.Lock()
	ps := n.peers[p.DeviceID]
	changed := false
	if ps == nil {
		ps = &peerState{id: p.DeviceID, sources: map[string]bool{}}
		n.peers[p.DeviceID] = ps
		changed = true
	}
	if ps.name != p.Name || ps.platform != p.Platform || ps.version != p.Version {
		ps.name, ps.platform, ps.version = p.Name, p.Platform, p.Version
		changed = true
	}
	if p.Address != ps.address {
		ps.address = p.Address
		ps.inboundOnly = false
		ps.lastProbeAttempt = time.Time{} // probe the new address immediately
		changed = true
	}
	if !ps.sources[p.Source] {
		ps.sources[p.Source] = true
		changed = true
	}
	ps.discovered = true
	ps.lastSeen = now
	n.pmu.Unlock()
	if changed {
		n.emitPeers()
	}
	n.wakeMaintenance()
}

// noteInbound records that peerID connected to us directly. This makes
// devices reachable that are not visible through discovery.
func (n *Node) noteInbound(c *Conn) {
	now := time.Now()
	n.pmu.Lock()
	ps := n.peers[c.peerID]
	if ps == nil {
		ps = &peerState{id: c.peerID, sources: map[string]bool{}}
		n.peers[c.peerID] = ps
	}
	if ps.name != c.hello.Name || ps.platform != c.hello.Platform || ps.version != c.hello.AppVersion {
		ps.name, ps.platform, ps.version = c.hello.Name, c.hello.Platform, c.hello.AppVersion
	}
	if ps.address == "" {
		ps.inboundOnly = true
		ps.address = remoteIP(c.remoteAddr)
	}
	ps.sources["direct"] = true
	ps.reachable = true
	ps.failCount = 0
	ps.lastError = ""
	ps.lastSeen = now
	ps.lastProbeOK = now
	n.pmu.Unlock()
	n.emitPeers()
}

func remoteIP(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return host
}

func peerHasDialableAddress(ps *peerState) bool {
	if ps.inboundOnly || ps.address == "" {
		return false
	}
	_, _, err := net.SplitHostPort(ps.address)
	return err == nil
}

// buildPeer converts internal state into an immutable UI snapshot.
func (n *Node) buildPeer(ps *peerState) Peer {
	trusted, isTrusted := n.store.IsTrusted(ps.id)
	name := ps.name
	if isTrusted {
		name = trusted.Name
	}
	state := PeerStateChecking
	switch {
	case ps.reachable && isTrusted:
		state = PeerStateReady
	case ps.reachable:
		state = PeerStateUnverified
	case ps.failCount > 0:
		state = PeerStateUnreachable
	}
	sources := make([]string, 0, len(ps.sources))
	for s := range ps.sources {
		sources = append(sources, s)
	}
	sort.Strings(sources)
	return Peer{
		ID:          ps.id,
		ShortID:     identity.FormatShortID(ps.id),
		Name:        name,
		Platform:    ps.platform,
		Version:     ps.version,
		Address:     ps.address,
		Sources:     sources,
		Manual:      ps.manual,
		Discovered:  ps.discovered,
		Reachable:   ps.reachable,
		Trusted:     isTrusted,
		TrustedName: trusted.Name,
		State:       state,
		LatencyMs:   ps.latency.Milliseconds(),
		LastSeen:    ps.lastSeen,
		LastError:   ps.lastError,
		Dialable:    peerHasDialableAddress(ps),
	}
}

func peerRank(p Peer) int {
	switch p.State {
	case PeerStateReady:
		return 0
	case PeerStateUnverified:
		return 1
	case PeerStateChecking:
		return 2
	default:
		return 3
	}
}

// Peers returns a sorted snapshot of known devices.
func (n *Node) Peers() []Peer {
	n.pmu.Lock()
	out := make([]Peer, 0, len(n.peers))
	for _, ps := range n.peers {
		out = append(out, n.buildPeer(ps))
	}
	n.pmu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		ri, rj := peerRank(out[i]), peerRank(out[j])
		if ri != rj {
			return ri < rj
		}
		li, lj := strings.ToLower(out[i].Name), strings.ToLower(out[j].Name)
		if li != lj {
			return li < lj
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Peer returns a snapshot of one peer.
func (n *Node) Peer(id string) (Peer, bool) {
	n.pmu.Lock()
	ps := n.peers[id]
	var p Peer
	ok := ps != nil
	if ok {
		p = n.buildPeer(ps)
	}
	n.pmu.Unlock()
	return p, ok
}

func (n *Node) emitPeers() {
	n.emit(Event{Type: EventPeers, Data: n.Peers()})
}

// wakeMaintenance nudges the maintenance loop to re-evaluate probes.
func (n *Node) wakeMaintenance() {
	select {
	case n.maintenanceWake <- struct{}{}:
	default:
	}
}

// peerDialTarget returns the current dialable address for a peer.
func (n *Node) peerDialTarget(peerID string) (string, bool) {
	n.pmu.Lock()
	defer n.pmu.Unlock()
	ps := n.peers[peerID]
	if ps == nil || !peerHasDialableAddress(ps) {
		return "", false
	}
	return ps.address, true
}

func (n *Node) activeTransferPeerIDs() map[string]bool {
	n.xmu.Lock()
	defer n.xmu.Unlock()
	out := map[string]bool{}
	for _, e := range n.xfers {
		if !IsTerminalState(e.t.State) {
			out[e.t.PeerID] = true
		}
	}
	return out
}

func (n *Node) maintenanceLoop() {
	defer n.wg.Done()
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-ticker.C:
		case <-n.maintenanceWake:
		}
		n.maintenanceTick()
	}
}

func (n *Node) maintenanceTick() {
	now := time.Now()
	active := n.activeTransferPeerIDs()
	type probeTarget struct {
		id      string
		address string
	}
	var probes []probeTarget
	removed := false

	n.pmu.Lock()
	for id, ps := range n.peers {
		isActive := active[id]
		// Expiry of stale peers.
		if ps.inboundOnly && !ps.discovered {
			if !isActive && now.Sub(ps.lastSeen) > inboundPeerTTL {
				delete(n.peers, id)
				removed = true
				continue
			}
			continue // inbound-only peers cannot be dialed
		}
		if !ps.manual && !isActive {
			ref := ps.lastSeen
			if ps.lastProbeOK.After(ref) {
				ref = ps.lastProbeOK
			}
			if now.Sub(ref) > peerExpiry {
				delete(n.peers, id)
				removed = true
				continue
			}
		}
		if ps.probing {
			continue
		}
		var interval time.Duration
		if ps.reachable {
			interval = probeIntervalReachable
		} else {
			backoff := []time.Duration{0, 2 * time.Second, 5 * time.Second, 10 * time.Second, 20 * time.Second}
			idx := ps.failCount
			if idx >= len(backoff) {
				idx = len(backoff) - 1
			}
			interval = backoff[idx]
		}
		if now.Sub(ps.lastProbeAttempt) < interval {
			continue
		}
		ps.probing = true
		ps.lastProbeAttempt = now
		probes = append(probes, probeTarget{id: id, address: ps.address})
	}
	n.pmu.Unlock()

	if removed {
		n.emitPeers()
	}
	for _, pt := range probes {
		n.wg.Add(1)
		go n.probePeer(pt.id, pt.address)
	}
}

func (n *Node) probePeer(id, address string) {
	defer n.wg.Done()
	start := time.Now()
	ctx, cancel := context.WithTimeout(n.ctx, 4*time.Second)
	defer cancel()
	conn, err := n.dialPeer(ctx, address, id, 4*time.Second)
	latency := time.Since(start)
	res := peerProbeResult{id: id, address: address, latency: latency}
	if err == nil {
		res.ok = true
		res.hello = conn.hello
		_ = conn.Close()
	} else {
		res.err = err
	}
	if n.ctx.Err() != nil {
		return
	}
	n.applyProbe(res)
}

func (n *Node) applyProbe(res peerProbeResult) {
	now := time.Now()
	changed := false
	n.pmu.Lock()
	ps := n.peers[res.id]
	if ps == nil {
		n.pmu.Unlock()
		return
	}
	ps.probing = false
	if ps.address != res.address {
		// Address changed while probing; schedule a fresh probe.
		ps.lastProbeAttempt = time.Time{}
		n.pmu.Unlock()
		return
	}
	wasReachable := ps.reachable
	prevErr := ps.lastError
	if res.ok {
		ps.reachable = true
		ps.latency = res.latency
		ps.lastProbeOK = now
		ps.failCount = 0
		ps.lastError = ""
		ps.inboundOnly = false
		if res.hello.Name != "" && ps.name != res.hello.Name {
			ps.name = res.hello.Name
			changed = true
		}
		if res.hello.Platform != ps.platform {
			ps.platform = res.hello.Platform
			changed = true
		}
		if res.hello.AppVersion != ps.version {
			ps.version = res.hello.AppVersion
			changed = true
		}
		if !wasReachable {
			changed = true
		}
	} else {
		ps.reachable = false
		ps.failCount++
		ps.lastError = describeDialError(res.err)
		if wasReachable || ps.failCount == 1 || prevErr != ps.lastError {
			changed = true
		}
	}
	n.pmu.Unlock()
	if changed {
		n.emitPeers()
	}
}

// onPeerTrustChanged refreshes derived peer snapshots after trust changes.
func (n *Node) onPeerTrustChanged() {
	n.emitPeers()
	n.emit(Event{Type: EventTrusted, Data: n.store.Trusted()})
}

// describes an error for user-facing peer status.
func describeDialError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, errIdentityMismatch) {
		return "Unexpected device at this address"
	}
	if errors.Is(err, errHandshakeFailed) {
		return "Not a compatible DragZone device"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "No response"
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "connection refused"), strings.Contains(msg, "actively refused"):
		return "Connection refused"
	case strings.Contains(msg, "no route to host"), strings.Contains(msg, "network is unreachable"):
		return "Network unreachable"
	case strings.Contains(msg, "connection reset"):
		return "Connection reset"
	}
	return "Unreachable"
}
