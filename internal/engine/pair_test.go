package engine

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"
)

var pairCodeRe = regexp.MustCompile(`^[0-9]{3} [0-9]{3}$`)

func TestPairingSuccessTrustAndAutoAccept(t *testing.T) {
	a := newHarness(t, "Alpha Mac", harnessOpts{})
	b := newHarness(t, "Beta PC", harnessOpts{})
	connectBoth(t, a, b)
	aID, bID := a.node.ID().DeviceID, b.node.ID().DeviceID

	// Before pairing both peers are reachable but unverified.
	if p, _ := a.peer(bID); p.State != PeerStateUnverified || p.Trusted {
		t.Fatalf("pre-pair peer state: %+v", p)
	}

	sid, err := a.node.StartPairing(bID)
	if err != nil {
		t.Fatalf("StartPairing: %v", err)
	}
	pa := a.waitPrompt(bID, 3*time.Second)
	pb := b.waitPrompt(aID, 3*time.Second)
	if pa.SessionID != sid || pb.SessionID != sid {
		t.Fatalf("session IDs: promptA=%s promptB=%s sid=%s", pa.SessionID, pb.SessionID, sid)
	}
	if pa.Code != pb.Code {
		t.Fatalf("codes differ: A=%q B=%q", pa.Code, pb.Code)
	}
	if !pairCodeRe.MatchString(pa.Code) {
		t.Fatalf("bad code format %q", pa.Code)
	}
	if pa.Direction != "outgoing" || pb.Direction != "incoming" {
		t.Fatalf("directions: A=%q B=%q", pa.Direction, pb.Direction)
	}
	if pa.PeerName != "Beta PC" || pb.PeerName != "Alpha Mac" {
		t.Fatalf("prompt peer names: %+v %+v", pa, pb)
	}

	// Only Beta approves: nothing may be trusted yet.
	if err := b.node.RespondPair(sid, true); err != nil {
		t.Fatalf("B RespondPair: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if len(a.results()) != 0 || len(b.results()) != 0 {
		t.Fatalf("pairing completed after a single approval")
	}
	if _, ok := a.node.Store().IsTrusted(bID); ok {
		t.Fatal("A trusted B before both approvals")
	}
	if _, ok := b.node.Store().IsTrusted(aID); ok {
		t.Fatal("B trusted A before both approvals")
	}
	if len(a.node.PairPrompts()) != 1 || len(b.node.PairPrompts()) != 0 {
		t.Fatalf("prompts after B approved: A=%d B=%d", len(a.node.PairPrompts()), len(b.node.PairPrompts()))
	}

	// Alpha approves: both sides finish.
	if err := a.node.RespondPair(sid, true); err != nil {
		t.Fatalf("A RespondPair: %v", err)
	}
	ra := a.waitPairResults(1, 3*time.Second)[0]
	rb := b.waitPairResults(1, 3*time.Second)[0]
	if !ra.OK || !rb.OK {
		t.Fatalf("pair results: A=%+v B=%+v", ra, rb)
	}
	if ra.PeerName != "Beta PC" || rb.PeerName != "Alpha Mac" {
		t.Fatalf("pair result names: %+v %+v", ra, rb)
	}
	ta, ok := a.node.Store().IsTrusted(bID)
	if !ok || ta.Name != "Beta PC" {
		t.Fatalf("A trust record: %+v %v", ta, ok)
	}
	tb, ok := b.node.Store().IsTrusted(aID)
	if !ok || tb.Name != "Alpha Mac" {
		t.Fatalf("B trust record: %+v %v", tb, ok)
	}
	if len(ta.PublicKey) == 0 || ta.PairedAt.IsZero() {
		t.Fatalf("incomplete trust record: %+v", ta)
	}
	tp := a.waitPeer(bID, 3*time.Second, func(p Peer) bool { return p.Trusted && p.State == PeerStateReady })
	if tp.Name != "Beta PC" || tp.TrustedName != "Beta PC" {
		t.Fatalf("trusted peer snapshot: %+v", tp)
	}
	b.waitPeer(aID, 3*time.Second, func(p Peer) bool { return p.Trusted && p.State == PeerStateReady })
	if len(a.node.PairPrompts()) != 0 || len(b.node.PairPrompts()) != 0 {
		t.Fatal("pair prompts not cleared")
	}
	// Trust is persisted for future launches.
	taReload, ok := mustLoadStore(t, a.cfgDir).IsTrusted(bID)
	if !ok || taReload.Name != "Beta PC" {
		t.Fatalf("trust not persisted: %+v", taReload)
	}

	// Auto-accept policy for trusted devices: Beta turns it on; Alpha sends a
	// file and Beta must receive it without any prompt.
	auto := true
	if _, err := b.node.UpdateSettings(SettingsPatch{AutoAcceptTrusted: &auto}); err != nil {
		t.Fatalf("enable auto accept: %v", err)
	}
	beforeOfferEvents := b.offerEvents
	path, sum := writePatternFile(t, t.TempDir(), "auto-accepted.zip", 3<<20, 301)
	id := startSend(t, a, b, path)
	sent := a.waitTransfer(id, 15*time.Second, StateDone, StateFailed, StateRejected, StateCancelled)
	recv := b.waitTransfer(id, 10*time.Second, StateDone, StateFailed, StateRejected, StateCancelled)
	if sent.State != StateDone || recv.State != StateDone {
		t.Fatalf("auto-accept transfer: sent=%s (%s) recv=%s (%s)", sent.State, sent.Detail, recv.State, recv.Detail)
	}
	if !sent.PeerTrusted || !recv.PeerTrusted {
		t.Fatalf("trusted flags: sent=%v recv=%v", sent.PeerTrusted, recv.PeerTrusted)
	}
	if b.offerEvents != beforeOfferEvents {
		t.Fatalf("auto-accepted transfer still emitted %d offer prompts", b.offerEvents-beforeOfferEvents)
	}
	if got := fileSHA256(t, recv.SavedPath); got != sum {
		t.Fatalf("hash mismatch")
	}
	b.mu.Lock()
	hist := append([]string(nil), b.history[id]...)
	b.mu.Unlock()
	for _, st := range hist {
		if st == StateIncoming {
			t.Fatalf("auto-accepted transfer entered incoming prompt state: %v", hist)
		}
	}

	// An untrusted device still requires explicit acceptance even though
	// auto-accept is enabled for trusted devices.
	c := newHarness(t, "Gamma Linux", harnessOpts{})
	connectBoth(t, c, b)
	beforeOfferEvents = b.offerEvents
	path2, sum2 := writePatternFile(t, t.TempDir(), "from-stranger.txt", 5000, 302)
	sent2, recv2, offer := sendAndAccept(t, c, b, path2, 10*time.Second)
	if sent2.State != StateDone || recv2.State != StateDone {
		t.Fatalf("untrusted transfer states: %s/%s (%s/%s)", sent2.State, recv2.State, sent2.Detail, recv2.Detail)
	}
	if offer.PeerTrusted {
		t.Fatal("offer from unverified device marked trusted")
	}
	if b.offerEvents != beforeOfferEvents+1 {
		t.Fatalf("expected exactly one prompt for untrusted device, got %d", b.offerEvents-beforeOfferEvents)
	}
	if got := fileSHA256(t, recv2.SavedPath); got != sum2 {
		t.Fatal("hash mismatch for untrusted transfer")
	}

	// Removing trust demotes the device back to unverified.
	if err := b.node.UntrustPeer(aID); err != nil {
		t.Fatalf("UntrustPeer: %v", err)
	}
	if _, ok := b.node.Store().IsTrusted(aID); ok {
		t.Fatal("still trusted after UntrustPeer")
	}
	b.waitPeer(aID, 3*time.Second, func(p Peer) bool { return !p.Trusted && p.State == PeerStateUnverified })
}

func TestPairingDeclined(t *testing.T) {
	a := newHarness(t, "Alpha", harnessOpts{})
	b := newHarness(t, "Beta", harnessOpts{})
	connectBoth(t, a, b)
	aID, bID := a.node.ID().DeviceID, b.node.ID().DeviceID

	sid, err := b.node.StartPairing(aID)
	if err != nil {
		t.Fatalf("StartPairing: %v", err)
	}
	a.waitPrompt(bID, 3*time.Second)
	b.waitPrompt(aID, 3*time.Second)

	if err := a.node.RespondPair(sid, false); err != nil {
		t.Fatalf("decline: %v", err)
	}
	ra := a.waitPairResults(1, 3*time.Second)[0]
	rb := b.waitPairResults(1, 3*time.Second)[0]
	if ra.OK || rb.OK {
		t.Fatalf("declined pairing reported success: %+v %+v", ra, rb)
	}
	if !strings.Contains(strings.ToLower(rb.Message), "declined") {
		t.Errorf("initiator message = %q, want mention of declined", rb.Message)
	}
	if _, ok := a.node.Store().IsTrusted(bID); ok {
		t.Fatal("declined pairing created trust on A")
	}
	if _, ok := b.node.Store().IsTrusted(aID); ok {
		t.Fatal("declined pairing created trust on B")
	}
	// Prompts and sessions must be cleaned up so pairing can be retried.
	if len(a.node.PairPrompts()) != 0 || len(b.node.PairPrompts()) != 0 {
		t.Fatal("prompts left after decline")
	}
	// A second pairing attempt succeeds after a clean decline.
	sid2, err := b.node.StartPairing(aID)
	if err != nil {
		t.Fatalf("second StartPairing: %v", err)
	}
	a.waitPrompt(bID, 3*time.Second)
	b.waitPrompt(aID, 3*time.Second)
	if err := a.node.RespondPair(sid2, true); err != nil {
		t.Fatal(err)
	}
	if err := b.node.RespondPair(sid2, true); err != nil {
		t.Fatal(err)
	}
	a.waitPairResults(2, 3*time.Second)
	b.waitPairResults(2, 3*time.Second)
	if _, ok := a.node.Store().IsTrusted(bID); !ok {
		t.Fatal("second pairing did not establish trust on A")
	}
	if _, ok := b.node.Store().IsTrusted(aID); !ok {
		t.Fatal("second pairing did not establish trust on B")
	}
}

func TestPairingCodeMismatchFailsOnBothSides(t *testing.T) {
	a := newHarness(t, "Alpha", harnessOpts{})
	b := newHarness(t, "Beta", harnessOpts{})
	connectBoth(t, a, b)
	aID, bID := a.node.ID().DeviceID, b.node.ID().DeviceID

	sid, err := a.node.StartPairing(bID)
	if err != nil {
		t.Fatal(err)
	}
	a.waitPrompt(bID, 3*time.Second)
	b.waitPrompt(aID, 3*time.Second)

	// Simulate a man-in-the-middle: the two devices see different codes, so
	// the confirmation code Alpha sends no longer matches Beta's session.
	a.node.pairsMu.Lock()
	sess := a.node.pairs[sid]
	a.node.pairsMu.Unlock()
	if sess == nil {
		t.Fatal("pairing session missing on initiator")
	}
	sess.mu.Lock()
	if sess.code == "000 000" {
		sess.code = "111 111"
	} else {
		sess.code = "000 000"
	}
	sess.mu.Unlock()

	if err := a.node.RespondPair(sid, true); err != nil {
		t.Fatal(err)
	}
	// Beta may already have failed when Alpha's mismatched confirmation arrived;
	// RespondPair then reports that the request is no longer active, which is
	// the expected secure outcome.
	_ = b.node.RespondPair(sid, true)

	ra := a.waitPairResults(1, 3*time.Second)[0]
	rb := b.waitPairResults(1, 3*time.Second)[0]
	if ra.OK || rb.OK {
		t.Fatalf("mismatched codes produced trust: %+v %+v", ra, rb)
	}
	if _, ok := a.node.Store().IsTrusted(bID); ok {
		t.Fatal("trust established despite mismatched code on A")
	}
	if _, ok := b.node.Store().IsTrusted(aID); ok {
		t.Fatal("trust established despite mismatched code on B")
	}
	if len(a.node.PairPrompts()) != 0 || len(b.node.PairPrompts()) != 0 {
		t.Fatal("prompts left after mismatch")
	}
}

func TestPairingCodesAreBoundToTLSConnection(t *testing.T) {
	a := newHarness(t, "Alpha", harnessOpts{})
	b := newHarness(t, "Beta", harnessOpts{})
	aID, bID := a.node.ID().DeviceID, b.node.ID().DeviceID

	// Two independent TLS connections between the same device identities must
	// yield different pairing codes (fresh ephemeral key exchange each time).
	c1 := rawDial(t, a, b)
	c2 := rawDial(t, a, b)
	// rawDial expects receiver ID; derive with initiator=a, responder=b.
	code1, err := derivePairingCode(c1, aID, bID)
	if err != nil {
		t.Fatalf("derive code 1: %v", err)
	}
	code1b, err := derivePairingCode(c1, aID, bID)
	if err != nil || code1b != code1 {
		t.Fatalf("code not deterministic on same connection: %q vs %q (%v)", code1, code1b, err)
	}
	code2, err := derivePairingCode(c2, aID, bID)
	if err != nil {
		t.Fatalf("derive code 2: %v", err)
	}
	if !pairCodeRe.MatchString(code1) || !pairCodeRe.MatchString(code2) {
		t.Fatalf("bad code format: %q %q", code1, code2)
	}
	if code1 == code2 {
		t.Fatalf("two TLS sessions produced the same pairing code %q", code1)
	}
	// Swapping roles changes the code.
	swapped, err := derivePairingCode(c1, bID, aID)
	if err != nil {
		t.Fatal(err)
	}
	if swapped == code1 {
		t.Fatal("swapped roles produced identical code")
	}
}

func TestRespondPairRejectsUnknownSession(t *testing.T) {
	a := newHarness(t, "Alpha", harnessOpts{})
	if err := a.node.RespondPair(strings.Repeat("ab", 16), true); err == nil {
		t.Fatal("RespondPair accepted unknown session")
	}
	// StartPairing with an unknown peer fails cleanly.
	if _, err := a.node.StartPairing(strings.Repeat("cd", 16)); err == nil {
		t.Fatal("StartPairing accepted unknown peer")
	}
}

// Ensure context import stays used if helpers change.
var _ = context.Background
