package engine

import (
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// proxyConnRule controls one proxied TCP connection.
type proxyConnRule struct {
	// cutAfter closes both sides after this many client→server bytes have been
	// forwarded. Negative means no cut.
	cutAfter int64
}

// tcpProxy is a fault-injection proxy used to test the transfer engine under
// controlled network conditions. TLS runs end-to-end through the proxy, so the
// engine cannot tell that the proxy exists.
type tcpProxy struct {
	t      *testing.T
	ln     net.Listener
	target string

	mu        sync.Mutex
	conns     int
	closed    bool
	active    map[net.Conn]struct{}
	rules     func(connIndex int) proxyConnRule
	paused    bool
	upBytes   int64
	downBytes int64
	peakConn  int
	th        *throttle
	wg        sync.WaitGroup
}

// SetThrottle limits the client→server direction to rateBPS bytes/second
// (0 disables the limit).
func (p *tcpProxy) SetThrottle(rateBPS float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.th == nil {
		p.th = newThrottle(rateBPS)
	} else {
		p.th.setRate(rateBPS)
	}
}

func newTCPProxy(t *testing.T, target string, rules func(connIndex int) proxyConnRule) *tcpProxy {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("proxy listen: %v", err)
	}
	p := &tcpProxy{t: t, ln: ln, target: target, active: map[net.Conn]struct{}{}}
	if rules == nil {
		rules = func(int) proxyConnRule { return proxyConnRule{cutAfter: -1} }
	}
	p.rules = rules
	p.wg.Add(1)
	go p.acceptLoop()
	t.Cleanup(p.Close)
	return p
}

func (p *tcpProxy) Addr() string { return p.ln.Addr().String() }

func (p *tcpProxy) setRules(rules func(int) proxyConnRule) {
	p.mu.Lock()
	p.rules = rules
	p.mu.Unlock()
}

func (p *tcpProxy) Pause() {
	p.mu.Lock()
	p.paused = true
	p.mu.Unlock()
}

func (p *tcpProxy) Resume() {
	p.mu.Lock()
	p.paused = false
	p.mu.Unlock()
}

func (p *tcpProxy) stats() (up, down int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.upBytes, p.downBytes
}

func (p *tcpProxy) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	active := make([]net.Conn, 0, len(p.active))
	for c := range p.active {
		active = append(active, c)
	}
	p.mu.Unlock()
	_ = p.ln.Close()
	for _, c := range active {
		_ = c.Close()
	}
	p.wg.Wait()
}

func (p *tcpProxy) acceptLoop() {
	defer p.wg.Done()
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			_ = client.Close()
			return
		}
		idx := p.conns
		p.conns++
		rule := p.rules(idx)
		p.mu.Unlock()

		server, err := net.DialTimeout("tcp4", p.target, 3*time.Second)
		if err != nil {
			_ = client.Close()
			continue
		}
		p.mu.Lock()
		p.active[client] = struct{}{}
		p.active[server] = struct{}{}
		if len(p.active)/2 > p.peakConn {
			p.peakConn = len(p.active) / 2
		}
		p.mu.Unlock()
		p.wg.Add(2)
		go p.pumpUp(client, server, rule)
		go p.pumpDown(server, client)
	}
}

func (p *tcpProxy) closePair(a, b net.Conn) {
	_ = a.Close()
	_ = b.Close()
	p.mu.Lock()
	delete(p.active, a)
	delete(p.active, b)
	p.mu.Unlock()
}

func (p *tcpProxy) waitWhilePaused() bool {
	for {
		p.mu.Lock()
		paused := p.paused
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return false
		}
		if !paused {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// pumpUp forwards client→server bytes, enforcing pause and cut rules.
func (p *tcpProxy) pumpUp(client, server net.Conn, rule proxyConnRule) {
	defer p.wg.Done()
	defer p.closePair(client, server)
	buf := make([]byte, 16*1024)
	var forwarded int64
	for {
		if !p.waitWhilePaused() {
			return
		}
		_ = client.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		n, err := client.Read(buf)
		if n > 0 {
			data := buf[:n]
			if rule.cutAfter >= 0 && forwarded+int64(len(data)) > rule.cutAfter {
				data = data[:rule.cutAfter-forwarded]
			}
			if len(data) > 0 {
				p.mu.Lock()
				th := p.th
				p.mu.Unlock()
				if th != nil {
					th.consume(len(data))
				}
				if _, werr := server.Write(data); werr != nil {
					return
				}
				forwarded += int64(len(data))
				atomic.AddInt64(&p.upBytes, int64(len(data)))
			}
			if rule.cutAfter >= 0 && forwarded >= rule.cutAfter {
				return // defer closes both sides
			}
		}
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
	}
}

// pumpDown forwards server→client bytes. It sleeps briefly when paused so
// acknowledgments are held back too.
func (p *tcpProxy) pumpDown(server, client net.Conn) {
	defer p.wg.Done()
	defer p.closePair(server, client)
	buf := make([]byte, 16*1024)
	for {
		_ = server.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		n, err := server.Read(buf)
		if n > 0 {
			if !p.waitWhilePaused() {
				return
			}
			if _, werr := client.Write(buf[:n]); werr != nil {
				return
			}
			atomic.AddInt64(&p.downBytes, int64(n))
		}
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
	}
}

// throttledProxy wraps tcpProxy with a simple token-bucket rate limit on the
// client→server direction. Rate is in bytes/second; 0 disables throttling.
type throttle struct {
	mu       sync.Mutex
	rateBPS  float64
	allowAt  time.Time
	burst    float64
	tokens   float64
	lastFill time.Time
}

func newThrottle(rateBPS float64) *throttle {
	return &throttle{rateBPS: rateBPS, tokens: rateBPS, burst: rateBPS, lastFill: time.Now()}
}

func (th *throttle) setRate(rate float64) {
	th.mu.Lock()
	th.rateBPS = rate
	th.tokens = rate
	th.burst = rate
	th.lastFill = time.Now()
	th.mu.Unlock()
}

// consume blocks until n bytes of budget are available at the configured rate.
func (th *throttle) consume(n int) {
	th.mu.Lock()
	defer th.mu.Unlock()
	if th.rateBPS <= 0 {
		return
	}
	now := time.Now()
	th.tokens += now.Sub(th.lastFill).Seconds() * th.rateBPS
	if th.tokens > th.burst {
		th.tokens = th.burst
	}
	th.lastFill = now
	th.tokens -= float64(n)
	if th.tokens < 0 {
		wait := time.Duration(-th.tokens / th.rateBPS * float64(time.Second))
		th.mu.Unlock()
		time.Sleep(wait)
		th.mu.Lock()
		th.tokens = 0
		th.lastFill = time.Now()
	}
}
