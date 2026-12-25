package engine

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dragzone/internal/config"
)

// benchNode is a minimal headless node used by benchmarks.
type benchNode struct {
	n    *Node
	name string
	dl   string

	mu        sync.Mutex
	done      map[string]bool
	failed    map[string]string
	peers     map[string]Peer
	autoOffer bool
}

func newBenchNode(b *testing.B, name, dir string, autoAccept bool) *benchNode {
	b.Helper()
	cfgDir := filepath.Join(dir, name+"-cfg")
	dl := filepath.Join(dir, name+"-dl")
	if err := os.MkdirAll(dl, 0o755); err != nil {
		b.Fatal(err)
	}
	// Pick a free TCP port for this benchmark node.
	ln, lerr := net.Listen("tcp4", "127.0.0.1:0")
	if lerr != nil {
		b.Fatal(lerr)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	st, err := config.Load(cfgDir)
	if err != nil {
		b.Fatal(err)
	}
	if _, err := st.Update(func(c *config.Config) error {
		c.DeviceName = name
		c.DownloadDir = dl
		c.Port = port
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	bn := &benchNode{name: name, dl: dl, done: map[string]bool{}, failed: map[string]string{}, peers: map[string]Peer{}, autoOffer: autoAccept}
	var nodeRef atomic.Pointer[Node]
	node, err := New(Options{
		ConfigDir:  cfgDir,
		AppVersion: "bench",
		ListenHost: "127.0.0.1",
		NoMDNS:     true,
		NoUDP:      true,
		OnEvent: func(ev Event) {
			switch ev.Type {
			case EventTransfer:
				t := ev.Data.(Transfer)
				bn.mu.Lock()
				if t.State == StateDone {
					bn.done[t.ID] = true
				} else if IsTerminalState(t.State) {
					bn.failed[t.ID] = t.State + ": " + t.Detail
				}
				bn.mu.Unlock()
			case EventOffer:
				o := ev.Data.(OfferView)
				if bn.autoOffer {
					go func() {
						if n := nodeRef.Load(); n != nil {
							_ = n.RespondOffer(o.TransferID, true)
						}
					}()
				}
			case EventPeers:
				list := ev.Data.([]Peer)
				bn.mu.Lock()
				bn.peers = map[string]Peer{}
				for _, p := range list {
					bn.peers[p.ID] = p
				}
				bn.mu.Unlock()
			}
		},
	})
	if err != nil {
		b.Fatalf("New(%s): %v", name, err)
	}
	nodeRef.Store(node)
	bn.n = node
	b.Cleanup(func() { node.Close() })
	return bn
}

func (bn *benchNode) id() string { return bn.n.ID().DeviceID }

func (bn *benchNode) waitDone(b *testing.B, ids []string, timeout time.Duration) {
	b.Helper()
	deadline := time.Now().Add(timeout)
	for {
		bn.mu.Lock()
		all := true
		for _, id := range ids {
			if !bn.done[id] {
				all = false
				if msg, bad := bn.failed[id]; bad {
					bn.mu.Unlock()
					b.Fatalf("%s: transfer %s failed: %s", bn.name, id, msg)
				}
			}
		}
		bn.mu.Unlock()
		if all {
			return
		}
		if time.Now().After(deadline) {
			b.Fatalf("%s: timed out waiting for %d transfers", bn.name, len(ids))
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func connectBenchNodes(b *testing.B, a, c *benchNode) {
	b.Helper()
	addrA := net.JoinHostPort("127.0.0.1", fmt.Sprint(a.n.Port()))
	addrC := net.JoinHostPort("127.0.0.1", fmt.Sprint(c.n.Port()))
	if _, err := a.n.ConnectByAddress(addrC); err != nil {
		b.Fatalf("connect a->c: %v", err)
	}
	if _, err := c.n.ConnectByAddress(addrA); err != nil {
		b.Fatalf("connect c->a: %v", err)
	}
	// Wait until probes mark both reachable.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pa, _ := a.n.Peer(c.id())
		pc, _ := c.n.Peer(a.id())
		if pa.Reachable && pc.Reachable {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	b.Fatal("nodes did not become reachable")
}

func makeZeroFile(b *testing.B, path string, size int64) {
	b.Helper()
	f, err := os.Create(path)
	if err != nil {
		b.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		b.Fatal(err)
	}
	_ = f.Close()
}

func BenchmarkHashSHA256_1GiB(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "1g.bin")
	makeZeroFile(b, path, 1<<30)
	b.SetBytes(1 << 30)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := hashFile(context.Background(), path, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTLSHandshakeLoopback(b *testing.B) {
	dir := b.TempDir()
	a := newBenchNode(b, "A", dir, false)
	c := newBenchNode(b, "C", dir, false)
	addr := net.JoinHostPort("127.0.0.1", fmt.Sprint(c.n.Port()))
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		conn, err := a.n.dialPeer(ctx, addr, c.id(), 3*time.Second)
		if err != nil {
			b.Fatal(err)
		}
		_ = conn.Close()
	}
}

func benchTransfer(b *testing.B, size int64) {
	dir := b.TempDir()
	a := newBenchNode(b, "A", dir, false)
	c := newBenchNode(b, "C", dir, true) // auto-accept offers
	connectBenchNodes(b, a, c)
	path := filepath.Join(dir, "payload.bin")
	makeZeroFile(b, path, size)
	b.SetBytes(size)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ids, err := a.n.SendFiles(c.id(), []string{path})
		if err != nil {
			b.Fatalf("SendFiles: %v", err)
		}
		a.waitDone(b, ids, 2*time.Minute)
		c.waitDone(b, ids, 2*time.Minute)
	}
	b.StopTimer()
	if b.N > 0 && size >= 1<<20 {
		// Report effective throughput as a custom metric for readability.
		elapsed := b.Elapsed()
		if elapsed > 0 {
			b.ReportMetric(float64(size)*float64(b.N)/(1<<20)/elapsed.Seconds(), "MB/s")
		}
	}
}

func BenchmarkTransfer8MiB(b *testing.B)  { benchTransfer(b, 8<<20) }
func BenchmarkTransfer64MiB(b *testing.B) { benchTransfer(b, 64<<20) }
func BenchmarkTransfer512MiB(b *testing.B) {
	benchTransfer(b, 512<<20)
}

// BenchmarkSmallFileRoundTrip measures sequential tiny-file transfers
// (including the TLS handshake, offer/accept, hashing, and finalization).
func BenchmarkSmallFileRoundTrip(b *testing.B) {
	dir := b.TempDir()
	a := newBenchNode(b, "A", dir, false)
	c := newBenchNode(b, "C", dir, true)
	connectBenchNodes(b, a, c)
	path := filepath.Join(dir, "tiny.txt")
	if err := os.WriteFile(path, []byte("hello dragzone benchmark payload\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ids, err := a.n.SendFiles(c.id(), []string{path})
		if err != nil {
			b.Fatalf("SendFiles: %v", err)
		}
		a.waitDone(b, ids, 30*time.Second)
		c.waitDone(b, ids, 30*time.Second)
	}
}
