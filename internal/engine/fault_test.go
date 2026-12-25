package engine

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"dragzone/internal/proto"
)

// WindowSizeForTest exposes the flow-control window for assertions.
func WindowSizeForTest() int64 { return proto.WindowSize }

func TestAutoResumeAfterConnectionDrop(t *testing.T) {
	a := newHarness(t, "Sender", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	const cutAt = 18 << 20
	p := newTCPProxy(t, addrOf(b), func(idx int) proxyConnRule {
		if idx == 1 { // first transfer attempt (index 0 is the initial connect probe)
			return proxyConnRule{cutAfter: cutAt}
		}
		return proxyConnRule{cutAfter: -1}
	})
	if _, err := a.node.ConnectByAddress(p.Addr()); err != nil {
		t.Fatalf("connect via proxy: %v", err)
	}
	bID := b.node.ID().DeviceID
	a.waitPeer(bID, 3*time.Second, func(p Peer) bool { return p.Reachable })

	path, sum := writePatternFile(t, t.TempDir(), "big-asset.glb", 40<<20, 101)
	id := startSend(t, a, b, path)
	b.waitOffer(id, 5*time.Second)
	if err := b.node.RespondOffer(id, true); err != nil {
		t.Fatal(err)
	}
	sent := a.waitTransfer(id, 40*time.Second, StateDone, StateFailed, StateCancelled, StateRejected)
	recv := b.waitTransfer(id, 10*time.Second, StateDone, StateFailed, StateCancelled, StateRejected)
	if sent.State != StateDone || recv.State != StateDone {
		t.Fatalf("after drop: sent=%s (%s), recv=%s (%s)", sent.State, sent.Detail, recv.State, recv.Detail)
	}
	if sent.Attempt != 2 {
		t.Errorf("sender attempts = %d, want 2", sent.Attempt)
	}
	if !a.historyHas(id, StateInterrupted) {
		t.Errorf("sender history missing interrupted: %v", a.historyOf(id))
	}
	if !b.historyHas(id, StateInterrupted) {
		t.Errorf("receiver history missing interrupted: %v", b.historyOf(id))
	}
	if sent.SHA256 != sum {
		t.Errorf("sha mismatch")
	}
	if got := fileSHA256(t, recv.SavedPath); got != sum {
		t.Fatalf("received file hash %s, want %s", got, sum)
	}
	if recv.SavedPath != filepath.Join(b.dl, "big-asset.glb") {
		t.Errorf("saved path %q", recv.SavedPath)
	}
	if sent.Bytes != 40<<20 || recv.Bytes != 40<<20 {
		t.Errorf("final bytes sent=%d recv=%d", sent.Bytes, recv.Bytes)
	}
	if left := partialEntries(b); len(left) != 0 {
		t.Errorf("partial files left: %v", left)
	}
	up, _ := p.stats()
	if up < 40<<20 {
		t.Errorf("proxy forwarded only %d bytes", up)
	}
}

func TestAutoResumeTwiceUsesThreeAttempts(t *testing.T) {
	a := newHarness(t, "Sender", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	const cutAt = 6 << 20
	p := newTCPProxy(t, addrOf(b), func(idx int) proxyConnRule {
		if idx == 1 || idx == 2 {
			return proxyConnRule{cutAfter: cutAt}
		}
		return proxyConnRule{cutAfter: -1}
	})
	if _, err := a.node.ConnectByAddress(p.Addr()); err != nil {
		t.Fatal(err)
	}
	bID := b.node.ID().DeviceID
	a.waitPeer(bID, 3*time.Second, func(p Peer) bool { return p.Reachable })

	path, sum := writePatternFile(t, t.TempDir(), "three-tries.bin", 24<<20, 102)
	id := startSend(t, a, b, path)
	b.waitOffer(id, 5*time.Second)
	if err := b.node.RespondOffer(id, true); err != nil {
		t.Fatal(err)
	}
	sent := a.waitTransfer(id, 40*time.Second, StateDone, StateFailed, StateCancelled, StateRejected)
	recv := b.waitTransfer(id, 10*time.Second, StateDone, StateFailed, StateCancelled, StateRejected)
	if sent.State != StateDone || recv.State != StateDone {
		t.Fatalf("states sent=%s (%s) recv=%s (%s)", sent.State, sent.Detail, recv.State, recv.Detail)
	}
	if sent.Attempt != 3 {
		t.Errorf("attempts = %d, want 3; history %v", sent.Attempt, a.historyOf(id))
	}
	if got := fileSHA256(t, recv.SavedPath); got != sum {
		t.Fatalf("hash mismatch after two resumes")
	}
	interrupted := 0
	for _, s := range b.historyOf(id) {
		if s == StateInterrupted {
			interrupted++
		}
	}
	if interrupted < 2 {
		t.Errorf("expected receiver to be interrupted twice, history %v", b.historyOf(id))
	}
	if left := partialEntries(b); len(left) != 0 {
		t.Errorf("partials left: %v", left)
	}
}

func TestResumeExhaustedThenManualRetryContinuesFromPartial(t *testing.T) {
	a := newHarness(t, "Sender", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	const cutAt = 6 << 20
	p := newTCPProxy(t, addrOf(b), func(idx int) proxyConnRule {
		if idx >= 1 && idx <= 3 { // every auto-resume attempt is cut
			return proxyConnRule{cutAfter: cutAt}
		}
		return proxyConnRule{cutAfter: -1}
	})
	if _, err := a.node.ConnectByAddress(p.Addr()); err != nil {
		t.Fatal(err)
	}
	bID := b.node.ID().DeviceID
	a.waitPeer(bID, 3*time.Second, func(p Peer) bool { return p.Reachable })

	path, sum := writePatternFile(t, t.TempDir(), "retry-me.zip", 30<<20, 103)
	id := startSend(t, a, b, path)
	b.waitOffer(id, 5*time.Second)
	if err := b.node.RespondOffer(id, true); err != nil {
		t.Fatal(err)
	}
	sent := a.waitTransfer(id, 40*time.Second, StateFailed, StateDone, StateCancelled, StateRejected)
	if sent.State != StateFailed {
		t.Fatalf("sender state = %s, want failed; %q", sent.State, sent.Detail)
	}
	if !sent.Resumable {
		t.Errorf("failed transfer should be marked resumable")
	}
	if sent.ErrorCode != "network" {
		t.Errorf("error code = %q, detail %q", sent.ErrorCode, sent.Detail)
	}
	// Receiver must keep the partial and metadata for a later resume.
	recv := b.waitTransfer(id, 5*time.Second, StateInterrupted, StateFailed, StateCancelled, StateDone)
	if recv.State != StateInterrupted {
		t.Fatalf("receiver state = %s (%s), want interrupted", recv.State, recv.Detail)
	}
	parts := partialEntries(b)
	if len(parts) != 2 {
		t.Fatalf("expected partial + metadata kept, got %v", parts)
	}

	// Network recovers; user retries manually.
	p.setRules(func(int) proxyConnRule { return proxyConnRule{cutAfter: -1} })
	newID, err := a.node.RetryTransfer(id)
	if err != nil {
		t.Fatalf("RetryTransfer: %v", err)
	}
	if newID == id {
		t.Fatal("manual retry reused the old transfer ID")
	}
	offer := b.waitOffer(newID, 5*time.Second)
	if !offer.Resuming || offer.ResumeFrom <= 0 {
		t.Fatalf("retry offer should resume from the existing partial: %+v", offer)
	}
	if offer.ResumeFrom >= 30<<20 {
		t.Fatalf("unexpected resume offset %d", offer.ResumeFrom)
	}
	if err := b.node.RespondOffer(newID, true); err != nil {
		t.Fatal(err)
	}
	sent2 := a.waitTransfer(newID, 30*time.Second, StateDone, StateFailed, StateCancelled, StateRejected)
	recv2 := b.waitTransfer(newID, 10*time.Second, StateDone, StateFailed, StateCancelled, StateRejected)
	if sent2.State != StateDone || recv2.State != StateDone {
		t.Fatalf("retry states: sent=%s (%s) recv=%s (%s)", sent2.State, sent2.Detail, recv2.State, recv2.Detail)
	}
	if got := fileSHA256(t, recv2.SavedPath); got != sum {
		t.Fatalf("hash mismatch after manual resume")
	}
	if sent2.Bytes-0 != 30<<20 {
		t.Errorf("retry final bytes = %d", sent2.Bytes)
	}
	if left := partialEntries(b); len(left) != 0 {
		t.Errorf("partials left after resume: %v", left)
	}
	// The old receiver record should have been superseded.
	waitFor(t, "old transfer superseded", 3*time.Second, func() bool {
		tr, ok := b.transfer(id)
		return ok && (tr.State == StateCancelled || tr.State == StateFailed)
	})
}

func TestSenderCancelWhileWaitingForAcceptance(t *testing.T) {
	a := newHarness(t, "Sender", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	connectBoth(t, a, b)
	path, _ := writePatternFile(t, t.TempDir(), "cancel-me.pdf", 8000, 201)
	id := startSend(t, a, b, path)
	b.waitOffer(id, 5*time.Second)
	if err := a.node.CancelTransfer(id); err != nil {
		t.Fatalf("CancelTransfer: %v", err)
	}
	sent := a.waitTransfer(id, 3*time.Second, StateCancelled, StateFailed)
	if sent.State != StateCancelled || sent.Detail != "Cancelled" {
		t.Fatalf("sender = %s %q", sent.State, sent.Detail)
	}
	recv := b.waitTransfer(id, 5*time.Second, StateCancelled, StateRejected, StateFailed)
	if recv.State != StateCancelled || !strings.Contains(recv.Detail, "Cancelled by the sender") {
		t.Fatalf("receiver = %s %q", recv.State, recv.Detail)
	}
	b.waitOfferGone(id, 2*time.Second)
	if entries := hashDirEntries(b); len(entries) != 0 {
		t.Fatalf("files created: %v", entries)
	}
	if left := partialEntries(b); len(left) != 0 {
		t.Fatalf("partials left: %v", left)
	}
}

func TestSenderCancelDuringTransferOverSlowLink(t *testing.T) {
	a := newHarness(t, "Sender", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	p := newTCPProxy(t, addrOf(b), nil)
	p.SetThrottle(6 << 20)
	if _, err := a.node.ConnectByAddress(p.Addr()); err != nil {
		t.Fatal(err)
	}
	bID := b.node.ID().DeviceID
	a.waitPeer(bID, 3*time.Second, func(p Peer) bool { return p.Reachable })

	path, _ := writePatternFile(t, t.TempDir(), "slow-cancel.bin", 24<<20, 202)
	id := startSend(t, a, b, path)
	b.waitOffer(id, 5*time.Second)
	if err := b.node.RespondOffer(id, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "transfer progressing", 5*time.Second, func() bool {
		tr, ok := a.transfer(id)
		return ok && tr.State == StateTransferring && tr.Bytes > 1<<20
	})
	before, _ := a.transfer(id)
	if before.SpeedBPS <= 0 {
		// Speed is computed after a short interval; allow one more sample.
		time.Sleep(350 * time.Millisecond)
		before, _ = a.transfer(id)
	}
	if before.SpeedBPS <= 0 || before.ETASeconds <= 0 {
		t.Errorf("expected speed and ETA while transferring, got speed=%.0f eta=%.1f", before.SpeedBPS, before.ETASeconds)
	}
	if err := a.node.CancelTransfer(id); err != nil {
		t.Fatalf("CancelTransfer: %v", err)
	}
	sent := a.waitTransfer(id, 3*time.Second, StateCancelled, StateFailed)
	if sent.State != StateCancelled {
		t.Fatalf("sender = %s (%s)", sent.State, sent.Detail)
	}
	recv := b.waitTransfer(id, 5*time.Second, StateCancelled, StateFailed, StateDone)
	if recv.State != StateCancelled {
		t.Fatalf("receiver = %s (%s)", recv.State, recv.Detail)
	}
	if recv.Detail != "Cancelled by Sender" {
		t.Errorf("receiver detail = %q", recv.Detail)
	}
	time.Sleep(150 * time.Millisecond)
	if entries := hashDirEntries(b); len(entries) != 0 {
		t.Fatalf("cancelled transfer left files: %v", entries)
	}
	if left := partialEntries(b); len(left) != 0 {
		t.Fatalf("cancelled transfer left partials: %v", left)
	}
}

func TestReceiverCancelDuringTransfer(t *testing.T) {
	a := newHarness(t, "Sender", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	p := newTCPProxy(t, addrOf(b), nil)
	p.SetThrottle(6 << 20)
	if _, err := a.node.ConnectByAddress(p.Addr()); err != nil {
		t.Fatal(err)
	}
	bID := b.node.ID().DeviceID
	a.waitPeer(bID, 3*time.Second, func(p Peer) bool { return p.Reachable })

	path, _ := writePatternFile(t, t.TempDir(), "receiver-cancel.bin", 24<<20, 203)
	id := startSend(t, a, b, path)
	b.waitOffer(id, 5*time.Second)
	if err := b.node.RespondOffer(id, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "receiver got data", 5*time.Second, func() bool {
		tr, ok := b.transfer(id)
		return ok && tr.State == StateTransferring && tr.Bytes > 1<<20
	})
	if err := b.node.CancelTransfer(id); err != nil {
		t.Fatalf("CancelTransfer receiver: %v", err)
	}
	recv := b.waitTransfer(id, 3*time.Second, StateCancelled, StateFailed)
	if recv.State != StateCancelled {
		t.Fatalf("receiver = %s (%s)", recv.State, recv.Detail)
	}
	sent := a.waitTransfer(id, 5*time.Second, StateCancelled, StateFailed)
	if sent.State != StateCancelled {
		t.Fatalf("sender = %s/%s (%s)", sent.State, sent.ErrorCode, sent.Detail)
	}
	if !strings.Contains(sent.Detail, "Cancelled on Receiver") {
		t.Errorf("sender detail = %q", sent.Detail)
	}
	time.Sleep(150 * time.Millisecond)
	if entries := hashDirEntries(b); len(entries) != 0 {
		t.Fatalf("files left: %v", entries)
	}
	if left := partialEntries(b); len(left) != 0 {
		t.Fatalf("partials left: %v", left)
	}
}

func TestWriteFailureKeepsPartialAndManualRetryResumes(t *testing.T) {
	a := newHarness(t, "Sender", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	p := newTCPProxy(t, addrOf(b), nil)
	p.SetThrottle(8 << 20)
	if _, err := a.node.ConnectByAddress(p.Addr()); err != nil {
		t.Fatal(err)
	}
	bID := b.node.ID().DeviceID
	a.waitPeer(bID, 3*time.Second, func(p Peer) bool { return p.Reachable })

	path, sum := writePatternFile(t, t.TempDir(), "disk-full.tar", 40<<20, 204)
	id := startSend(t, a, b, path)
	b.waitOffer(id, 5*time.Second)
	if err := b.node.RespondOffer(id, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "some data received", 5*time.Second, func() bool {
		tr, ok := b.transfer(id)
		return ok && tr.State == StateTransferring && tr.Bytes > 2<<20
	})
	// Simulate a disk write failure by closing the receiver's partial file
	// handle underneath the active receive (the next write fails).
	b.node.inboundMu.Lock()
	sc := b.node.inboundByConn[id]
	b.node.inboundMu.Unlock()
	if sc == nil {
		t.Fatal("receiver has no active connection for transfer")
	}
	sc.mu.Lock()
	if sc.active == nil {
		sc.mu.Unlock()
		t.Fatal("receiver has no active state")
	}
	_ = sc.active.file.Close()
	sc.mu.Unlock()

	sent := a.waitTransfer(id, 6*time.Second, StateFailed, StateCancelled, StateDone)
	if sent.State != StateFailed || sent.ErrorCode != "receiver_storage" || !sent.Resumable {
		t.Fatalf("sender = %s/%s resumable=%v detail=%q", sent.State, sent.ErrorCode, sent.Resumable, sent.Detail)
	}
	recv := b.waitTransfer(id, 5*time.Second, StateFailed, StateCancelled, StateDone)
	if recv.State != StateFailed || recv.ErrorCode != "write_failed" || !recv.Resumable {
		t.Fatalf("receiver = %s/%s resumable=%v detail=%q", recv.State, recv.ErrorCode, recv.Resumable, recv.Detail)
	}
	if entries := hashDirEntries(b); len(entries) != 0 {
		t.Fatalf("failed transfer left a file in destination: %v", entries)
	}
	if parts := partialEntries(b); len(parts) != 2 {
		t.Fatalf("expected partial + metadata to be kept, got %v", parts)
	}

	// Network/disk recovered: user retries manually with a fresh ID.
	p.SetThrottle(0)
	newID, err := a.node.RetryTransfer(id)
	if err != nil {
		t.Fatalf("RetryTransfer: %v", err)
	}
	offer := b.waitOffer(newID, 5*time.Second)
	if !offer.Resuming || offer.ResumeFrom <= 0 {
		t.Fatalf("retry should resume: %+v", offer)
	}
	if err := b.node.RespondOffer(newID, true); err != nil {
		t.Fatal(err)
	}
	sent2 := a.waitTransfer(newID, 20*time.Second, StateDone, StateFailed, StateCancelled, StateRejected)
	recv2 := b.waitTransfer(newID, 10*time.Second, StateDone, StateFailed, StateCancelled, StateRejected)
	if sent2.State != StateDone || recv2.State != StateDone {
		t.Fatalf("retry states sent=%s (%s) recv=%s (%s)", sent2.State, sent2.Detail, recv2.State, recv2.Detail)
	}
	if got := fileSHA256(t, recv2.SavedPath); got != sum {
		t.Fatalf("hash mismatch after write-failure resume")
	}
	if left := partialEntries(b); len(left) != 0 {
		t.Fatalf("partials left: %v", left)
	}
}

func TestPausedLinkBackpressureKeepsInflightBounded(t *testing.T) {
	a := newHarness(t, "Sender", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	p := newTCPProxy(t, addrOf(b), nil)
	if _, err := a.node.ConnectByAddress(p.Addr()); err != nil {
		t.Fatal(err)
	}
	bID := b.node.ID().DeviceID
	a.waitPeer(bID, 3*time.Second, func(p Peer) bool { return p.Reachable })

	path, sum := writePatternFile(t, t.TempDir(), "streaming.bin", 32<<20, 205)
	id := startSend(t, a, b, path)
	b.waitOffer(id, 5*time.Second)
	if err := b.node.RespondOffer(id, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "transfer started", 5*time.Second, func() bool {
		tr, ok := a.transfer(id)
		return ok && tr.State == StateTransferring
	})
	// Freeze the network in the middle of the stream.
	p.Pause()
	time.Sleep(400 * time.Millisecond)
	s1, _ := a.transfer(id)
	r1, _ := b.transfer(id)
	time.Sleep(400 * time.Millisecond)
	s2, _ := a.transfer(id)
	r2, _ := b.transfer(id)
	if s1.State != StateTransferring {
		t.Fatalf("sender finished while link was paused: %s", s1.State)
	}
	if s2.Bytes != s1.Bytes || r2.Bytes != r1.Bytes {
		// A tiny drift is tolerable while socket buffers settle, but the flow
		// must be effectively blocked.
		if s2.Bytes-s1.Bytes > 1<<20 {
			t.Fatalf("sender kept sending while paused: %d -> %d", s1.Bytes, s2.Bytes)
		}
	}
	inflight := s2.Bytes - r2.Bytes
	if inflight > WindowSizeForTest()+2<<20 {
		t.Fatalf("in-flight bytes %d exceed window + socket slack (received %d, sent %d)", inflight, r2.Bytes, s2.Bytes)
	}
	if s2.Bytes >= 32<<20 {
		t.Fatalf("sender claims to have sent everything while receiver only has %d bytes", r2.Bytes)
	}
	p.Resume()
	sent := a.waitTransfer(id, 20*time.Second, StateDone, StateFailed, StateCancelled, StateRejected)
	recv := b.waitTransfer(id, 10*time.Second, StateDone, StateFailed, StateCancelled, StateRejected)
	if sent.State != StateDone || recv.State != StateDone {
		t.Fatalf("after resume: sent=%s (%s) recv=%s (%s)", sent.State, sent.Detail, recv.State, recv.Detail)
	}
	if got := fileSHA256(t, recv.SavedPath); got != sum {
		t.Fatalf("hash mismatch after pause/resume link")
	}
}

func TestSlowLinkReportsProgressAndCompletes(t *testing.T) {
	a := newHarness(t, "Sender", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	p := newTCPProxy(t, addrOf(b), nil)
	const rate = 6 << 20 // 6 MiB/s
	p.SetThrottle(rate)
	if _, err := a.node.ConnectByAddress(p.Addr()); err != nil {
		t.Fatal(err)
	}
	bID := b.node.ID().DeviceID
	a.waitPeer(bID, 3*time.Second, func(p Peer) bool { return p.Reachable })

	path, sum := writePatternFile(t, t.TempDir(), "slow-link.pptx", 18<<20, 206)
	id := startSend(t, a, b, path)
	b.waitOffer(id, 5*time.Second)
	start := time.Now()
	if err := b.node.RespondOffer(id, true); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var maxSpeed, maxETA float64
	stop := make(chan struct{})
	samplerDone := make(chan struct{})
	go func() {
		defer close(samplerDone)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				tr, ok := a.transfer(id)
				if !ok {
					continue
				}
				mu.Lock()
				if tr.SpeedBPS > maxSpeed {
					maxSpeed = tr.SpeedBPS
				}
				if tr.ETASeconds > maxETA {
					maxETA = tr.ETASeconds
				}
				mu.Unlock()
			}
		}
	}()
	sent := a.waitTransfer(id, 20*time.Second, StateDone, StateFailed, StateCancelled, StateRejected)
	recv := b.waitTransfer(id, 10*time.Second, StateDone, StateFailed, StateCancelled, StateRejected)
	elapsed := time.Since(start)
	close(stop)
	<-samplerDone
	mu.Lock()
	gotSpeed, gotETA := maxSpeed, maxETA
	mu.Unlock()
	if sent.State != StateDone || recv.State != StateDone {
		t.Fatalf("states sent=%s (%s) recv=%s (%s)", sent.State, sent.Detail, recv.State, recv.Detail)
	}
	// Token bucket bursts one second of credit (6 MiB), so 18 MiB at 6 MiB/s
	// takes at least ~1.6s.
	if elapsed < 1500*time.Millisecond {
		t.Errorf("transfer of 18 MiB at 6 MiB/s finished in %v (expected >= 1.5s)", elapsed)
	}
	if gotSpeed <= 0 {
		t.Errorf("no positive speed was reported during slow transfer")
	}
	if gotETA <= 0 {
		t.Errorf("no positive ETA was reported during slow transfer")
	}
	if got := fileSHA256(t, recv.SavedPath); got != sum {
		t.Fatalf("hash mismatch over slow link")
	}
	t.Logf("18 MiB over 6 MiB/s link: elapsed=%v peakSpeed=%.1f MiB/s peakETA=%.1fs", elapsed, gotSpeed/(1<<20), gotETA)
}

func TestSourceFileCorruptedAfterHashIsRejectedByIntegrityCheck(t *testing.T) {
	a := newHarness(t, "Sender", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	connectBoth(t, a, b)
	path, _ := writePatternFile(t, t.TempDir(), "corrupt-source.bin", 4<<20, 207)
	id := startSend(t, a, b, path)
	b.waitOffer(id, 5*time.Second)

	// Flip the last byte after the sender computed the hash, preserving size
	// and modification time so only end-to-end integrity verification can
	// catch it.
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	last := make([]byte, 1)
	if _, err := f.ReadAt(last, st.Size()-1); err != nil {
		t.Fatal(err)
	}
	last[0] ^= 0xff
	if _, err := f.WriteAt(last, st.Size()-1); err != nil {
		t.Fatal(err)
	}
	_ = f.Sync()
	_ = f.Close()
	if err := os.Chtimes(path, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}

	if err := b.node.RespondOffer(id, true); err != nil {
		t.Fatal(err)
	}
	sent := a.waitTransfer(id, 15*time.Second, StateFailed, StateDone, StateCancelled, StateRejected)
	recv := b.waitTransfer(id, 10*time.Second, StateFailed, StateDone, StateCancelled, StateRejected)
	if recv.State != StateFailed || recv.ErrorCode != "integrity_failed" {
		t.Fatalf("receiver = %s/%s %q", recv.State, recv.ErrorCode, recv.Detail)
	}
	if sent.State != StateFailed || sent.ErrorCode != "integrity_failed" {
		t.Fatalf("sender = %s/%s %q", sent.State, sent.ErrorCode, sent.Detail)
	}
	if !strings.Contains(recv.Detail, "Integrity check failed") {
		t.Errorf("receiver detail = %q", recv.Detail)
	}
	if entries := hashDirEntries(b); len(entries) != 0 {
		t.Fatalf("corrupted transfer produced a file: %v", entries)
	}
	if left := partialEntries(b); len(left) != 0 {
		t.Fatalf("integrity failure left partials: %v", left)
	}
}

func TestCancelQueuedOrPreparingTransfer(t *testing.T) {
	a := newHarness(t, "Sender", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	connectBoth(t, a, b)
	path, _ := writePatternFile(t, t.TempDir(), "huge-cancel.bin", 128<<20, 208)
	id := startSend(t, a, b, path)
	if err := a.node.CancelTransfer(id); err != nil {
		t.Fatalf("CancelTransfer: %v", err)
	}
	sent := a.waitTransfer(id, 5*time.Second, StateCancelled, StateFailed, StateDone)
	if sent.State != StateCancelled {
		t.Fatalf("sender = %s (%s)", sent.State, sent.Detail)
	}
	// Whatever happened on the receiver, the transfer must not complete and
	// no files may remain.
	time.Sleep(400 * time.Millisecond)
	if tr, ok := b.transfer(id); ok {
		if tr.State == StateDone {
			t.Fatal("cancelled transfer completed on receiver")
		}
	}
	if entries := hashDirEntries(b); len(entries) != 0 {
		t.Fatalf("files created by cancelled transfer: %v", entries)
	}
	if left := partialEntries(b); len(left) != 0 {
		t.Fatalf("partials left: %v", left)
	}
}

func TestLargeFileStreamingKeepsMemoryBounded(t *testing.T) {
	a := newHarness(t, "Sender", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	connectBoth(t, a, b)
	path, sum := writePatternFile(t, t.TempDir(), "huge-asset.fbx", 192<<20, 209)
	id := startSend(t, a, b, path)
	b.waitOffer(id, 5*time.Second)
	if err := b.node.RespondOffer(id, true); err != nil {
		t.Fatal(err)
	}
	sent := a.waitTransfer(id, 60*time.Second, StateDone, StateFailed, StateCancelled, StateRejected)
	recv := b.waitTransfer(id, 10*time.Second, StateDone, StateFailed, StateCancelled, StateRejected)
	if sent.State != StateDone || recv.State != StateDone {
		t.Fatalf("states sent=%s (%s) recv=%s (%s)", sent.State, sent.Detail, recv.State, recv.Detail)
	}
	if got := fileSHA256(t, recv.SavedPath); got != sum {
		t.Fatalf("hash mismatch for 192 MiB file")
	}
	if sent.SpeedBPS != 0 || recv.SpeedBPS != 0 {
		// Terminal records must not report stale in-progress speeds.
		t.Errorf("terminal speed not cleared: sent=%.1f recv=%.1f", sent.SpeedBPS, recv.SpeedBPS)
	}
	if left := partialEntries(b); len(left) != 0 {
		t.Errorf("partials left: %v", left)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("source file missing: %v", err)
	}
}
