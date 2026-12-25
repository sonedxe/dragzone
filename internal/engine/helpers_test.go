package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"dragzone/internal/config"
)

// harness wraps a Node and records its event stream for assertions.
type harness struct {
	t      *testing.T
	node   *Node
	cfgDir string
	dl     string

	mu             sync.Mutex
	peers          map[string]Peer
	transfers      map[string]Transfer
	history        map[string][]string
	xferOrder      []string
	offers         map[string]OfferView
	prompts        map[string]PairPrompt
	pairResults    []PairResult
	trusted        []config.TrustedPeer
	cfg            config.Config
	status         Status
	eventCount     int
	offerEvents    int
	historyCleared int
	opts           harnessOpts
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return p
}

func freeUDPPortT(t *testing.T) int {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := pc.LocalAddr().(*net.UDPAddr).Port
	_ = pc.Close()
	return p
}

type harnessOpts struct {
	udp         bool
	mdns        bool
	discoveryID int
	fixedPort   int
	listenHost  string
	listenAll   bool
	edit        func(*config.Config)
}

func newHarness(t *testing.T, name string, opts harnessOpts) *harness {
	t.Helper()
	cfgDir := t.TempDir()
	dl := filepath.Join(t.TempDir(), "DragZone")
	st, err := config.Load(cfgDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Update(func(c *config.Config) error {
		c.DeviceName = name
		c.DownloadDir = dl
		c.Port = freeTCPPort(t)
		if opts.fixedPort > 0 {
			c.Port = opts.fixedPort
		}
		if opts.edit != nil {
			opts.edit(c)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h := &harness{
		t:         t,
		cfgDir:    cfgDir,
		dl:        dl,
		peers:     map[string]Peer{},
		transfers: map[string]Transfer{},
		history:   map[string][]string{},
		offers:    map[string]OfferView{},
		prompts:   map[string]PairPrompt{},
		cfg:       st.Config(),
		opts:      opts,
	}
	listenHost := opts.listenHost
	if listenHost == "" && !opts.listenAll {
		listenHost = "127.0.0.1"
	}
	node, err := New(Options{
		ConfigDir:     cfgDir,
		AppVersion:    "test",
		ListenHost:    listenHost,
		DiscoveryPort: opts.discoveryID,
		NoMDNS:        !opts.mdns,
		NoUDP:         !opts.udp,
		OnEvent:       h.onEvent,
	})
	if err != nil {
		t.Fatalf("New(%s): %v", name, err)
	}
	h.node = node
	h.status = node.Status()
	t.Cleanup(func() { node.Close() })
	return h
}

// restartHarness stops a node and starts a fresh one with the same identity,
// config directory, download folder, and TCP port (simulating an app restart).
func restartHarness(t *testing.T, old *harness, opts harnessOpts) *harness {
	t.Helper()
	old.node.Close()
	h := &harness{
		t:         t,
		cfgDir:    old.cfgDir,
		dl:        old.dl,
		peers:     map[string]Peer{},
		transfers: map[string]Transfer{},
		history:   map[string][]string{},
		offers:    map[string]OfferView{},
		prompts:   map[string]PairPrompt{},
		cfg:       old.cfg,
		opts:      opts,
	}
	listenHost := opts.listenHost
	if listenHost == "" && !opts.listenAll {
		listenHost = "127.0.0.1"
	}
	node, err := New(Options{
		ConfigDir:     h.cfgDir,
		AppVersion:    "test",
		ListenHost:    listenHost,
		DiscoveryPort: opts.discoveryID,
		NoMDNS:        !opts.mdns,
		NoUDP:         !opts.udp,
		OnEvent:       h.onEvent,
	})
	if err != nil {
		t.Fatalf("restart New: %v", err)
	}
	h.node = node
	h.status = node.Status()
	h.cfg = node.Store().Config()
	t.Cleanup(func() { node.Close() })
	return h
}

func (h *harness) onEvent(ev Event) {
	h.mu.Lock()
	switch ev.Type {
	case EventPeers:
		m := map[string]Peer{}
		for _, p := range ev.Data.([]Peer) {
			m[p.ID] = p
		}
		h.peers = m
	case EventTransfer:
		t := ev.Data.(Transfer)
		if prev, seen := h.transfers[t.ID]; !seen {
			h.xferOrder = append(h.xferOrder, t.ID)
			h.history[t.ID] = append(h.history[t.ID], t.State)
		} else if prev.State != t.State {
			h.history[t.ID] = append(h.history[t.ID], t.State)
		}
		h.transfers[t.ID] = t
	case EventOffer:
		o := ev.Data.(OfferView)
		h.offers[o.TransferID] = o
		h.offerEvents++
	case EventOfferClose:
		c := ev.Data.(OfferClosed)
		delete(h.offers, c.TransferID)
	case EventPairPrompt:
		p := ev.Data.(PairPrompt)
		h.prompts[p.SessionID] = p
	case EventPairClosed:
		r := ev.Data.(PairResult)
		delete(h.prompts, r.SessionID)
		h.pairResults = append(h.pairResults, r)
	case EventTrusted:
		h.trusted = ev.Data.([]config.TrustedPeer)
	case EventConfig:
		h.cfg = ev.Data.(config.Config)
	case EventHistoryCleared:
		h.historyCleared++
	case EventStatus:
		h.status = ev.Data.(Status)
	}
	h.eventCount++
	h.mu.Unlock()
}

func (h *harness) peer(id string) (Peer, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p, ok := h.peers[id]
	return p, ok
}

func (h *harness) peerList() []Peer {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]Peer, 0, len(h.peers))
	for _, p := range h.peers {
		out = append(out, p)
	}
	return out
}

func (h *harness) transfer(id string) (Transfer, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	tr, ok := h.transfers[id]
	return tr, ok
}

func (h *harness) offer(id string) (OfferView, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	o, ok := h.offers[id]
	return o, ok
}

func (h *harness) historyOf(id string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.history[id]...)
}

func (h *harness) historyHas(id, state string) bool {
	for _, s := range h.historyOf(id) {
		if s == state {
			return true
		}
	}
	return false
}

func (h *harness) prompt(peerID string) (PairPrompt, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range h.prompts {
		if p.PeerID == peerID {
			return p, true
		}
	}
	return PairPrompt{}, false
}

func (h *harness) results() []PairResult {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]PairResult(nil), h.pairResults...)
}

func waitFor(t *testing.T, desc string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", timeout, desc)
		}
		time.Sleep(8 * time.Millisecond)
	}
}

func (h *harness) waitTransfer(id string, timeout time.Duration, states ...string) Transfer {
	h.t.Helper()
	want := map[string]bool{}
	for _, s := range states {
		want[s] = true
	}
	var last Transfer
	waitFor(h.t, fmt.Sprintf("transfer %s state %v", short(id), states), timeout, func() bool {
		tr, ok := h.transfer(id)
		if !ok {
			return false
		}
		last = tr
		return want[tr.State]
	})
	return last
}

func (h *harness) waitOffer(id string, timeout time.Duration) OfferView {
	h.t.Helper()
	var got OfferView
	waitFor(h.t, fmt.Sprintf("offer %s on %s", short(id), h.cfg.DeviceName), timeout, func() bool {
		o, ok := h.offer(id)
		if ok {
			got = o
		}
		return ok
	})
	return got
}

func (h *harness) waitOfferGone(id string, timeout time.Duration) {
	h.t.Helper()
	waitFor(h.t, fmt.Sprintf("offer %s resolved", short(id)), timeout, func() bool {
		_, ok := h.offer(id)
		return !ok
	})
}

func (h *harness) waitPeer(id string, timeout time.Duration, cond func(Peer) bool) Peer {
	h.t.Helper()
	var got Peer
	waitFor(h.t, fmt.Sprintf("peer %s on %s", short(id), h.cfg.DeviceName), timeout, func() bool {
		p, ok := h.peer(id)
		if ok && cond(p) {
			got = p
			return true
		}
		return false
	})
	return got
}

func (h *harness) waitPrompt(peerID string, timeout time.Duration) PairPrompt {
	h.t.Helper()
	var got PairPrompt
	waitFor(h.t, fmt.Sprintf("pair prompt from %s", short(peerID)), timeout, func() bool {
		p, ok := h.prompt(peerID)
		if ok {
			got = p
			return true
		}
		return false
	})
	return got
}

func (h *harness) waitPairResults(n int, timeout time.Duration) []PairResult {
	h.t.Helper()
	waitFor(h.t, fmt.Sprintf("%d pair results on %s", n, h.cfg.DeviceName), timeout, func() bool {
		return len(h.results()) >= n
	})
	return h.results()
}

func mustLoadStore(t *testing.T, dir string) *config.Store {
	t.Helper()
	st, err := config.Load(dir)
	if err != nil {
		t.Fatalf("config.Load(%s): %v", dir, err)
	}
	return st
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func addrOf(h *harness) string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(h.node.Port()))
}

// connectBoth adds each node as a manual peer of the other and waits until
// both directions are reachable.
func connectBoth(t *testing.T, a, b *harness) {
	t.Helper()
	if _, err := b.node.ConnectByAddress(addrOf(a)); err != nil {
		t.Fatalf("connect %s -> %s: %v", b.cfg.DeviceName, a.cfg.DeviceName, err)
	}
	if _, err := a.node.ConnectByAddress(addrOf(b)); err != nil {
		t.Fatalf("connect %s -> %s: %v", a.cfg.DeviceName, b.cfg.DeviceName, err)
	}
	a.waitPeer(b.node.ID().DeviceID, 3*time.Second, func(p Peer) bool { return p.Reachable })
	b.waitPeer(a.node.ID().DeviceID, 3*time.Second, func(p Peer) bool { return p.Reachable })
}

// writePatternFile creates a deterministic pseudo-random file and returns its
// path and SHA-256 hex digest.
func writePatternFile(t testing.TB, dir, name string, size int64, seed int64) (string, string) {
	t.Helper()
	path := filepath.Join(dir, name)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	w := io.MultiWriter(f, h)
	rng := rand.New(rand.NewSource(seed))
	buf := make([]byte, 1<<20)
	remaining := size
	for remaining > 0 {
		n := int64(len(buf))
		if remaining < n {
			n = remaining
		}
		if _, err := rng.Read(buf[:n]); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(buf[:n]); err != nil {
			t.Fatal(err)
		}
		remaining -= n
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path, hex.EncodeToString(h.Sum(nil))
}

func fileSHA256(t testing.TB, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func fileBytes(t testing.TB, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// startSend queues a file from -> to and returns the transfer ID.
func startSend(t *testing.T, from, to *harness, path string) string {
	t.Helper()
	ids, err := from.node.SendFiles(to.node.ID().DeviceID, []string{path})
	if err != nil {
		t.Fatalf("SendFiles: %v", err)
	}
	if len(ids) != 1 {
		t.Fatalf("expected 1 transfer ID, got %d", len(ids))
	}
	return ids[0]
}

// sendAndAccept performs a full transfer with explicit acceptance.
func sendAndAccept(t *testing.T, from, to *harness, path string, timeout time.Duration) (Transfer, Transfer, OfferView) {
	t.Helper()
	id := startSend(t, from, to, path)
	offer := to.waitOffer(id, timeout)
	if err := to.node.RespondOffer(id, true); err != nil {
		t.Fatalf("RespondOffer: %v", err)
	}
	sent := from.waitTransfer(id, timeout, StateDone, StateFailed, StateRejected, StateCancelled)
	recv := to.waitTransfer(id, timeout, StateDone, StateFailed, StateRejected, StateCancelled)
	return sent, recv, offer
}

// partialEntries lists files in the download folder's partial directory.
func partialEntries(h *harness) []string {
	entries, err := os.ReadDir(filepath.Join(h.dl, ".dragzone-partial"))
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// hashDirEntries lists the top-level files in the download folder excluding
// the partial directory.
func hashDirEntries(h *harness) []string {
	entries, err := os.ReadDir(h.dl)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.Name() == ".dragzone-partial" {
			continue
		}
		out = append(out, e.Name())
	}
	return out
}

// restoreTiming resets tunable timing variables after a test that changed them.
func restoreTiming(t *testing.T) {
	t.Helper()
	ot, rw, pe, ip := offerTimeout, receiverResumeWindow, peerExpiry, inboundPeerTTL
	t.Cleanup(func() {
		offerTimeout, receiverResumeWindow, peerExpiry, inboundPeerTTL = ot, rw, pe, ip
	})
}
