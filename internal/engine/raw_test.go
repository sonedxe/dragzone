package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"dragzone/internal/proto"
)

func rawDial(t *testing.T, sender, receiver *harness) *Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := sender.node.dialPeer(ctx, addrOf(receiver), receiver.node.ID().DeviceID, 3*time.Second)
	if err != nil {
		t.Fatalf("raw dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// rawControl reads the next control frame within timeout, failing the test on
// error. It returns io.EOF-like errors as (nil, err) via rawControlErr.
func rawControl(t *testing.T, conn *Conn, timeout time.Duration) *proto.Control {
	t.Helper()
	ctrl, err := rawControlErr(conn, timeout)
	if err != nil {
		t.Fatalf("expected control frame, got error: %v", err)
	}
	return ctrl
}

func rawControlErr(conn *Conn, timeout time.Duration) (*proto.Control, error) {
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	typ, payload, err := proto.ReadFrame(conn.tlsConn)
	if err != nil {
		return nil, err
	}
	if typ != proto.FrameControl {
		return nil, errBadFrame
	}
	return proto.DecodeControl(payload)
}

// rawReadType reads controls until one of the wanted types arrives, skipping
// acks (and answering pings along the way).
func rawReadType(t *testing.T, conn *Conn, timeout time.Duration, wanted ...string) *proto.Control {
	t.Helper()
	want := map[string]bool{}
	for _, w := range wanted {
		want[w] = true
	}
	deadline := time.Now().Add(timeout)
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			t.Fatalf("timed out waiting for control %v", wanted)
		}
		ctrl, err := rawControlErr(conn, rem)
		if err != nil {
			t.Fatalf("waiting for control %v: %v", wanted, err)
		}
		if want[ctrl.T] {
			return ctrl
		}
		switch ctrl.T {
		case proto.TypeAck:
			continue
		case proto.TypePing:
			replyPong(conn, ctrl.Nonce)
			continue
		}
		t.Fatalf("unexpected control %q (wanted %v): %+v", ctrl.T, wanted, ctrl)
	}
}

func rawSend(t *testing.T, conn *Conn, ctrl *proto.Control) {
	t.Helper()
	_ = conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if err := conn.WriteControl(ctrl); err != nil {
		t.Fatalf("write control %s: %v", ctrl.T, err)
	}
}

func rawSendData(t *testing.T, conn *Conn, id string, offset int64, data []byte) {
	t.Helper()
	idb, err := proto.TransferIDBytes(id)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
	if err := conn.WriteData(idb, offset, data); err != nil {
		t.Fatalf("write data: %v", err)
	}
}

func shaHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// rawSendChunks sends data as consecutive maximum-size data frames starting
// at offset.
func rawSendChunks(t *testing.T, conn *Conn, id string, offset int64, data []byte) {
	t.Helper()
	for len(data) > 0 {
		n := len(data)
		if n > proto.ChunkSize {
			n = proto.ChunkSize
		}
		rawSendData(t, conn, id, offset, data[:n])
		offset += int64(n)
		data = data[n:]
	}
}

func rawOffer(t *testing.T, conn *Conn, id, name string, payload []byte) {
	t.Helper()
	c := proto.NewControl(proto.TypeOffer)
	c.TransferID = id
	c.FileName = name
	c.Size = int64(len(payload))
	c.SHA256 = shaHex(payload)
	rawSend(t, conn, c)
}

func rawEnd(t *testing.T, conn *Conn, id string, payload []byte) {
	t.Helper()
	c := proto.NewControl(proto.TypeEnd)
	c.TransferID = id
	c.Size = int64(len(payload))
	c.SHA256 = shaHex(payload)
	rawSend(t, conn, c)
}

func TestRawOfferWithTraversalNameIsRejected(t *testing.T) {
	a := newHarness(t, "Attacker", harnessOpts{})
	b := newHarness(t, "Victim", harnessOpts{})
	conn := rawDial(t, a, b)
	id, _ := proto.NewTransferID()
	// Build the offer manually: EncodeControl doesn't validate, so this sends
	// a path-traversal file name over the wire.
	c := proto.NewControl(proto.TypeOffer)
	c.TransferID = id
	c.FileName = "../escape.txt"
	c.Size = 5
	c.SHA256 = shaHex([]byte("hello"))
	rawSend(t, conn, c)
	errCtrl := rawReadType(t, conn, 2*time.Second, proto.TypeError)
	if errCtrl.Code != proto.ErrCodeBadMessage {
		t.Fatalf("error code = %q, want bad_message", errCtrl.Code)
	}
	// Connection must be closed by the receiver.
	if _, err := rawControlErr(conn, time.Second); err == nil {
		t.Fatal("receiver kept connection open after invalid offer")
	}
	if _, ok := b.offer(id); ok {
		t.Fatal("invalid offer surfaced to user")
	}
	if entries := hashDirEntries(b); len(entries) != 0 {
		t.Fatalf("files created: %v", entries)
	}
	// Nothing may be created outside the download folder either.
	parent := filepath.Dir(b.dl)
	if _, err := os.Stat(filepath.Join(parent, "escape.txt")); !os.IsNotExist(err) {
		t.Fatal("path traversal wrote outside the download folder")
	}
	// Receiver remains healthy for well-behaved peers.
	good := rawDial(t, a, b)
	goodID := mustID(t)
	rawOffer(t, good, goodID, "ok.txt", []byte("x"))
	b.waitOffer(goodID, 2*time.Second)
	if err := b.node.RespondOffer(goodID, false); err != nil {
		t.Fatalf("decline valid offer: %v", err)
	}
	if rej := rawReadType(t, good, 2*time.Second, proto.TypeReject); rej.Reason != proto.RejectDeclined {
		t.Fatalf("valid offer reject = %q", rej.Reason)
	}
}

func mustID(t *testing.T) string {
	t.Helper()
	id, err := proto.NewTransferID()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestRawProtocolViolations(t *testing.T) {
	a := newHarness(t, "Peer", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})

	t.Run("data before accept", func(t *testing.T) {
		conn := rawDial(t, a, b)
		id := mustID(t)
		rawSendData(t, conn, id, 0, []byte("abc"))
		ctrl := rawReadType(t, conn, 2*time.Second, proto.TypeError, proto.TypeCancel)
		if ctrl.T != proto.TypeError || ctrl.Code != proto.ErrCodeUnexpectedFrame {
			t.Fatalf("got %+v, want unexpected_frame error", ctrl)
		}
	})

	t.Run("unsupported version", func(t *testing.T) {
		conn := rawDial(t, a, b)
		c := proto.NewControl(proto.TypeOffer)
		c.V = 2
		c.TransferID = mustID(t)
		c.FileName = "x.bin"
		c.Size = 1
		c.SHA256 = shaHex([]byte("x"))
		rawSend(t, conn, c)
		ctrl := rawReadType(t, conn, 2*time.Second, proto.TypeError)
		if ctrl.Code != proto.ErrCodeVersionUnsupported {
			t.Fatalf("code = %q, want version_unsupported", ctrl.Code)
		}
	})

	t.Run("unknown message type", func(t *testing.T) {
		conn := rawDial(t, a, b)
		rawSend(t, conn, &proto.Control{V: 1, T: "surprise"})
		ctrl := rawReadType(t, conn, 2*time.Second, proto.TypeError)
		if ctrl.Code != proto.ErrCodeBadMessage {
			t.Fatalf("code = %q, want bad_message", ctrl.Code)
		}
	})

	t.Run("unexpected accept from sender", func(t *testing.T) {
		conn := rawDial(t, a, b)
		c := proto.NewControl(proto.TypeAccept)
		c.TransferID = mustID(t)
		rawSend(t, conn, c)
		ctrl := rawReadType(t, conn, 2*time.Second, proto.TypeError)
		if ctrl.Code != proto.ErrCodeUnexpectedFrame {
			t.Fatalf("code = %q, want unexpected_frame", ctrl.Code)
		}
	})

	t.Run("oversized frame header closes connection", func(t *testing.T) {
		conn := rawDial(t, a, b)
		var hdr [5]byte
		binary.BigEndian.PutUint32(hdr[:4], proto.MaxDataSize+10)
		hdr[4] = proto.FrameData
		_, _ = conn.tlsConn.Write(hdr[:])
		if _, err := rawControlErr(conn, 2*time.Second); err == nil {
			t.Fatal("receiver did not close connection after oversized frame header")
		}
		// Receiver still accepts new connections.
		conn2 := rawDial(t, a, b)
		rawSend(t, conn2, pingCtrl())
		if pong := rawReadType(t, conn2, 2*time.Second, proto.TypePong); pong.Nonce != "abc123" {
			t.Fatalf("unexpected pong %+v", pong)
		}
	})

	t.Run("wrong data offset cancels transfer", func(t *testing.T) {
		payload := bytes.Repeat([]byte("z"), 512)
		id := mustID(t)
		conn := rawDial(t, a, b)
		rawOffer(t, conn, id, "offset.bin", payload)
		b.waitOffer(id, 2*time.Second)
		if err := b.node.RespondOffer(id, true); err != nil {
			t.Fatal(err)
		}
		acc := rawReadType(t, conn, 2*time.Second, proto.TypeAccept)
		if acc.Offset != 0 {
			t.Fatalf("accept offset = %d", acc.Offset)
		}
		rawSendData(t, conn, id, 100, payload[:100]) // wrong offset
		cancel := rawReadType(t, conn, 2*time.Second, proto.TypeCancel)
		if cancel.Reason != proto.CancelProtocolError {
			t.Fatalf("cancel reason = %q", cancel.Reason)
		}
		tr := b.waitTransfer(id, 2*time.Second, StateFailed, StateCancelled)
		if tr.State != StateFailed || tr.ErrorCode != "protocol_error" {
			t.Fatalf("receiver transfer = %s/%s", tr.State, tr.ErrorCode)
		}
		waitFor(t, "partials cleaned", 2*time.Second, func() bool { return len(partialEntries(b)) == 0 })
		if entries := hashDirEntries(b); len(entries) != 0 {
			t.Fatalf("files created: %v", entries)
		}
	})

	t.Run("zero byte file via raw protocol", func(t *testing.T) {
		id := mustID(t)
		conn := rawDial(t, a, b)
		empty := []byte{}
		rawOffer(t, conn, id, "empty-raw.txt", empty)
		offer := b.waitOffer(id, 2*time.Second)
		if offer.Size != 0 || offer.FileName != "empty-raw.txt" {
			t.Fatalf("unexpected offer for empty file: %+v", offer)
		}
		if err := b.node.RespondOffer(id, true); err != nil {
			t.Fatal(err)
		}
		acc := rawReadType(t, conn, 2*time.Second, proto.TypeAccept)
		if acc.Offset != 0 {
			t.Fatalf("offset = %d", acc.Offset)
		}
		rawEnd(t, conn, id, empty)
		comp := rawReadType(t, conn, 2*time.Second, proto.TypeComplete)
		if comp.SavedName != "empty-raw.txt" {
			t.Fatalf("saved name = %q", comp.SavedName)
		}
		tr := b.waitTransfer(id, 2*time.Second, StateDone)
		if tr.SavedPath != filepath.Join(b.dl, "empty-raw.txt") {
			t.Fatalf("saved path = %q", tr.SavedPath)
		}
		info, err := os.Stat(tr.SavedPath)
		if err != nil || info.Size() != 0 {
			t.Fatalf("zero-byte file wrong: %v", err)
		}
		if entries := partialEntries(b); len(entries) != 0 {
			t.Fatalf("partials left: %v", entries)
		}
	})
}

func pingCtrl() *proto.Control {
	c := proto.NewControl(proto.TypePing)
	c.Nonce = "abc123"
	return c
}

func TestRawCancelWhilePending(t *testing.T) {
	a := newHarness(t, "Peer", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	id := mustID(t)
	conn := rawDial(t, a, b)
	rawOffer(t, conn, id, "waiting.bin", []byte("data"))
	b.waitOffer(id, 2*time.Second)
	c := proto.NewControl(proto.TypeCancel)
	c.TransferID = id
	c.Reason = proto.CancelUser
	rawSend(t, conn, c)
	b.waitOfferGone(id, 2*time.Second)
	tr := b.waitTransfer(id, 2*time.Second, StateCancelled)
	if tr.Detail != "Cancelled by the sender" {
		t.Fatalf("detail = %q", tr.Detail)
	}
	// Accepting afterwards must fail.
	if err := b.node.RespondOffer(id, true); err == nil {
		t.Fatal("accepted a cancelled offer")
	}
	if left := partialEntries(b); len(left) != 0 {
		t.Fatalf("partials left: %v", left)
	}
}

func TestRawTamperedPartialFailsIntegrityAndIsDiscarded(t *testing.T) {
	a := newHarness(t, "Peer", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	payload := make([]byte, 1<<20+333) // just over the 1 MiB ack threshold
	for i := range payload {
		payload[i] = byte(i*31 + 7)
	}
	id := mustID(t)
	conn := rawDial(t, a, b)
	rawOffer(t, conn, id, "tamper.bin", payload)
	b.waitOffer(id, 2*time.Second)
	if err := b.node.RespondOffer(id, true); err != nil {
		t.Fatal(err)
	}
	acc := rawReadType(t, conn, 2*time.Second, proto.TypeAccept)
	if acc.Offset != 0 {
		t.Fatalf("offset = %d", acc.Offset)
	}
	rawSendChunks(t, conn, id, 0, payload[:1<<20])
	// Wait for the receiver to acknowledge 1 MiB, then drop the connection
	// mid-transfer (sender-side network failure).
	ack := rawReadType(t, conn, 3*time.Second, proto.TypeAck)
	if ack.Received != 1<<20 {
		t.Fatalf("ack = %d", ack.Received)
	}
	_ = conn.Close()
	recv := b.waitTransfer(id, 3*time.Second, StateInterrupted)
	if recv.State != StateInterrupted {
		t.Fatalf("expected interrupted, got %s", recv.State)
	}
	waitFor(t, "partial + metadata kept", 2*time.Second, func() bool { return len(partialEntries(b)) == 2 })

	// Corrupt the partial file on disk (simulating disk corruption).
	partPath := filepath.Join(b.dl, ".dragzone-partial", id+".part")
	st, err := os.Stat(partPath)
	if err != nil || st.Size() != 1<<20 {
		t.Fatalf("partial file: %v size=%v", err, st)
	}
	f, err := os.OpenFile(partPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteAt([]byte{0, 1, 2, 3}, 12345)
	_ = f.Close()

	// Sender reconnects and re-offers the same transfer (auto-resume).
	conn2 := rawDial(t, a, b)
	rawOffer(t, conn2, id, "tamper.bin", payload)
	acc2 := rawReadType(t, conn2, 3*time.Second, proto.TypeAccept)
	if acc2.Offset != 1<<20 {
		t.Fatalf("resume offset = %d, want 1MiB", acc2.Offset)
	}
	rawEnd(t, conn2, id, payload)
	cancel := rawReadType(t, conn2, 3*time.Second, proto.TypeCancel)
	if cancel.Reason != proto.CancelIntegrity {
		t.Fatalf("cancel reason = %q, want integrity_failed", cancel.Reason)
	}
	recv = b.waitTransfer(id, 3*time.Second, StateFailed)
	if recv.ErrorCode != "integrity_failed" {
		t.Fatalf("receiver error code = %q", recv.ErrorCode)
	}
	if entries := hashDirEntries(b); len(entries) != 0 {
		t.Fatalf("corrupted file was finalized: %v", entries)
	}
	waitFor(t, "corrupt partial removed", 2*time.Second, func() bool { return len(partialEntries(b)) == 0 })
}

func TestRawValidResumeCompletesAndVerifies(t *testing.T) {
	a := newHarness(t, "Peer", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	payload := make([]byte, 1<<20+333)
	for i := range payload {
		payload[i] = byte(i*17 + 3)
	}
	id := mustID(t)
	conn := rawDial(t, a, b)
	rawOffer(t, conn, id, "resume-ok.bin", payload)
	b.waitOffer(id, 2*time.Second)
	if err := b.node.RespondOffer(id, true); err != nil {
		t.Fatal(err)
	}
	rawReadType(t, conn, 2*time.Second, proto.TypeAccept)
	rawSendChunks(t, conn, id, 0, payload[:1<<20])
	rawReadType(t, conn, 3*time.Second, proto.TypeAck)
	_ = conn.Close()
	b.waitTransfer(id, 3*time.Second, StateInterrupted)

	// Re-offer and finish from the resume offset.
	conn2 := rawDial(t, a, b)
	rawOffer(t, conn2, id, "resume-ok.bin", payload)
	acc := rawReadType(t, conn2, 3*time.Second, proto.TypeAccept)
	if acc.Offset != 1<<20 {
		t.Fatalf("resume offset = %d, want %d", acc.Offset, 1<<20)
	}
	rawSendChunks(t, conn2, id, acc.Offset, payload[acc.Offset:])
	rawEnd(t, conn2, id, payload)
	comp := rawReadType(t, conn2, 3*time.Second, proto.TypeComplete)
	if comp.SavedName != "resume-ok.bin" {
		t.Fatalf("saved name = %q", comp.SavedName)
	}
	recv := b.waitTransfer(id, 2*time.Second, StateDone)
	got, err := os.ReadFile(recv.SavedPath)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("final file mismatch: err=%v len=%d", err, len(got))
	}
	if left := partialEntries(b); len(left) != 0 {
		t.Fatalf("partials left: %v", left)
	}
}

func TestRawDuplicateOffersHandledIdempotently(t *testing.T) {
	a := newHarness(t, "Peer", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	payload := []byte("hello duplicate payload")

	// Complete one transfer with a raw client.
	id := mustID(t)
	conn := rawDial(t, a, b)
	rawOffer(t, conn, id, "dup.txt", payload)
	b.waitOffer(id, 2*time.Second)
	if err := b.node.RespondOffer(id, true); err != nil {
		t.Fatal(err)
	}
	rawReadType(t, conn, 2*time.Second, proto.TypeAccept)
	rawSendData(t, conn, id, 0, payload)
	rawEnd(t, conn, id, payload)
	comp := rawReadType(t, conn, 3*time.Second, proto.TypeComplete)
	if comp.SavedName != "dup.txt" {
		t.Fatalf("saved = %q", comp.SavedName)
	}
	_ = conn.Close()
	b.waitTransfer(id, 2*time.Second, StateDone)

	// Re-offering the completed transfer must return Complete again without
	// prompting or creating a second file.
	conn2 := rawDial(t, a, b)
	rawOffer(t, conn2, id, "dup.txt", payload)
	comp2 := rawReadType(t, conn2, 2*time.Second, proto.TypeComplete)
	if comp2.SavedName != "dup.txt" {
		t.Fatalf("idempotent complete saved = %q", comp2.SavedName)
	}
	if _, pending := b.offer(id); pending {
		t.Fatal("duplicate offer for completed transfer prompted the user")
	}
	if entries := hashDirEntries(b); len(entries) != 1 || entries[0] != "dup.txt" {
		t.Fatalf("unexpected files after duplicate offer: %v", entries)
	}

	// Duplicate offer while the first is still pending: second gets rejected.
	id2 := mustID(t)
	c1 := rawDial(t, a, b)
	rawOffer(t, c1, id2, "pending.bin", payload)
	b.waitOffer(id2, 2*time.Second)
	c2 := rawDial(t, a, b)
	rawOffer(t, c2, id2, "pending.bin", payload)
	rej := rawReadType(t, c2, 2*time.Second, proto.TypeReject)
	if rej.Reason != proto.RejectDuplicate {
		t.Fatalf("duplicate pending reject reason = %q", rej.Reason)
	}
	if _, still := b.offer(id2); !still {
		t.Fatal("original pending offer disappeared")
	}
	if err := b.node.RespondOffer(id2, false); err != nil {
		t.Fatal(err)
	}
	rej1 := rawReadType(t, c1, 2*time.Second, proto.TypeReject)
	if rej1.Reason != proto.RejectDeclined {
		t.Fatalf("original offer reject = %q", rej1.Reason)
	}

	// Duplicate offer while actively receiving: second connection is rejected
	// and the first transfer continues to completion.
	id3 := mustID(t)
	big := bytes.Repeat([]byte("Q"), 4096)
	c3 := rawDial(t, a, b)
	rawOffer(t, c3, id3, "active.bin", big)
	b.waitOffer(id3, 2*time.Second)
	if err := b.node.RespondOffer(id3, true); err != nil {
		t.Fatal(err)
	}
	rawReadType(t, c3, 2*time.Second, proto.TypeAccept)
	rawSendData(t, c3, id3, 0, big[:1024])
	waitFor(t, "receiver got partial data", 2*time.Second, func() bool {
		tr, ok := b.transfer(id3)
		return ok && tr.State == StateTransferring && tr.Bytes == 1024
	})
	c4 := rawDial(t, a, b)
	rawOffer(t, c4, id3, "active.bin", big)
	rejActive := rawReadType(t, c4, 2*time.Second, proto.TypeReject)
	if rejActive.Reason != proto.RejectDuplicate {
		t.Fatalf("active duplicate reject reason = %q", rejActive.Reason)
	}
	rawSendData(t, c3, id3, 1024, big[1024:])
	rawEnd(t, c3, id3, big)
	rawReadType(t, c3, 3*time.Second, proto.TypeComplete)
	tr3 := b.waitTransfer(id3, 2*time.Second, StateDone)
	if got, _ := os.ReadFile(tr3.SavedPath); !bytes.Equal(got, big) {
		t.Fatal("active transfer corrupted by duplicate attempt")
	}
	if left := partialEntries(b); len(left) != 0 {
		t.Fatalf("partials left: %v", left)
	}
}

func TestPendingOffersLimitAndCleanup(t *testing.T) {
	a := newHarness(t, "Peer", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	payload := []byte("1234567890")
	sh := shaHex(payload)

	conns := make([]*Conn, 0, proto.MaxPendingOffers)
	ids := make([]string, 0, proto.MaxPendingOffers)
	for i := 0; i < proto.MaxPendingOffers; i++ {
		id := mustID(t)
		conn := rawDial(t, a, b)
		c := proto.NewControl(proto.TypeOffer)
		c.TransferID = id
		c.FileName = "offer-" + id[:6] + ".bin"
		c.Size = int64(len(payload))
		c.SHA256 = sh
		rawSend(t, conn, c)
		conns = append(conns, conn)
		ids = append(ids, id)
	}
	waitFor(t, "all pending offers registered", 4*time.Second, func() bool {
		return len(b.node.PendingOffers()) == proto.MaxPendingOffers
	})
	// The next offer must be rejected as busy.
	extra := rawDial(t, a, b)
	extraID := mustID(t)
	c := proto.NewControl(proto.TypeOffer)
	c.TransferID = extraID
	c.FileName = "extra.bin"
	c.Size = int64(len(payload))
	c.SHA256 = sh
	rawSend(t, extra, c)
	rej := rawReadType(t, extra, 2*time.Second, proto.TypeReject)
	if rej.Reason != proto.RejectBusy {
		t.Fatalf("extra offer reject = %q, want busy", rej.Reason)
	}

	// Decline all pending offers; none may leave files or partial data behind.
	for i, id := range ids {
		if err := b.node.RespondOffer(id, false); err != nil {
			t.Fatalf("decline %d: %v", i, err)
		}
		r := rawReadType(t, conns[i], 2*time.Second, proto.TypeReject)
		if r.Reason != proto.RejectDeclined {
			t.Fatalf("offer %d reject = %q", i, r.Reason)
		}
	}
	waitFor(t, "no pending offers", 2*time.Second, func() bool { return len(b.node.PendingOffers()) == 0 })
	if entries := hashDirEntries(b); len(entries) != 0 {
		t.Fatalf("declined offers created files: %v", entries)
	}
	if left := partialEntries(b); len(left) != 0 {
		t.Fatalf("declined offers left partials: %v", left)
	}
}

func TestActiveIncomingLimitAndReceiverCancelViaLimitSetup(t *testing.T) {
	a := newHarness(t, "Peer", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	payload := bytes.Repeat([]byte("L"), 1000)
	sh := shaHex(payload)

	type active struct {
		id   string
		conn *Conn
	}
	var actives []active
	for i := 0; i < proto.MaxActiveIncoming; i++ {
		id := mustID(t)
		conn := rawDial(t, a, b)
		rawOffer(t, conn, id, "active-limit.bin", payload)
		b.waitOffer(id, 2*time.Second)
		if err := b.node.RespondOffer(id, true); err != nil {
			t.Fatal(err)
		}
		rawReadType(t, conn, 2*time.Second, proto.TypeAccept)
		rawSendData(t, conn, id, 0, payload[:100])
		waitFor(t, "active receive registered", 2*time.Second, func() bool {
			tr, ok := b.transfer(id)
			return ok && tr.State == StateTransferring && tr.Bytes == 100
		})
		actives = append(actives, active{id: id, conn: conn})
	}
	// Third offer must be rejected while two receives are active.
	conn := rawDial(t, a, b)
	third := mustID(t)
	c := proto.NewControl(proto.TypeOffer)
	c.TransferID = third
	c.FileName = "third.bin"
	c.Size = int64(len(payload))
	c.SHA256 = sh
	rawSend(t, conn, c)
	rej := rawReadType(t, conn, 2*time.Second, proto.TypeReject)
	if rej.Reason != proto.RejectBusy {
		t.Fatalf("third offer reject = %q, want busy", rej.Reason)
	}
	// Receiver cancels both active transfers; senders are told and partials
	// are discarded.
	for _, ac := range actives {
		if err := b.node.CancelTransfer(ac.id); err != nil {
			t.Fatalf("cancel %s: %v", short(ac.id), err)
		}
		cc := rawReadType(t, ac.conn, 2*time.Second, proto.TypeCancel)
		if cc.Reason != proto.CancelUser {
			t.Fatalf("cancel reason = %q", cc.Reason)
		}
		tr := b.waitTransfer(ac.id, 2*time.Second, StateCancelled)
		if tr.State != StateCancelled {
			t.Fatalf("state = %s", tr.State)
		}
	}
	waitFor(t, "partials cleaned", 2*time.Second, func() bool { return len(partialEntries(b)) == 0 })
}

func TestRawCrossConnectionCancelFromSender(t *testing.T) {
	a := newHarness(t, "Peer", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	payload := bytes.Repeat([]byte("C"), 4096)
	id := mustID(t)
	data := rawDial(t, a, b)
	rawOffer(t, data, id, "xconn.bin", payload)
	b.waitOffer(id, 2*time.Second)
	if err := b.node.RespondOffer(id, true); err != nil {
		t.Fatal(err)
	}
	rawReadType(t, data, 2*time.Second, proto.TypeAccept)
	rawSendData(t, data, id, 0, payload[:512])
	waitFor(t, "receiving", 2*time.Second, func() bool {
		tr, ok := b.transfer(id)
		return ok && tr.Bytes == 512
	})
	// Cancel arrives on a second connection while the data connection stays open.
	ctrl := rawDial(t, a, b)
	c := proto.NewControl(proto.TypeCancel)
	c.TransferID = id
	c.Reason = proto.CancelUser
	rawSend(t, ctrl, c)
	tr := b.waitTransfer(id, 2*time.Second, StateCancelled)
	if tr.ErrorCode != "cancelled_by_peer" {
		t.Fatalf("receiver state=%s code=%s", tr.State, tr.ErrorCode)
	}
	// The data connection is closed by the receiver.
	if _, err := rawControlErr(data, 2*time.Second); err == nil {
		t.Fatal("data connection still open after cross-connection cancel")
	}
	waitFor(t, "partial cleaned", 2*time.Second, func() bool { return len(partialEntries(b)) == 0 })

	// A different, non-sender device cannot cancel someone else's transfer.
	cNode := newHarness(t, "Intruder", harnessOpts{})
	id2 := mustID(t)
	data2 := rawDial(t, a, b)
	rawOffer(t, data2, id2, "protected.bin", payload)
	b.waitOffer(id2, 2*time.Second)
	if err := b.node.RespondOffer(id2, true); err != nil {
		t.Fatal(err)
	}
	rawReadType(t, data2, 2*time.Second, proto.TypeAccept)
	rawSendData(t, data2, id2, 0, payload[:256])
	waitFor(t, "receiving", 2*time.Second, func() bool {
		tr, ok := b.transfer(id2)
		return ok && tr.Bytes == 256
	})
	intruder := rawDial(t, cNode, b)
	c2 := proto.NewControl(proto.TypeCancel)
	c2.TransferID = id2
	c2.Reason = proto.CancelUser
	rawSend(t, intruder, c2)
	time.Sleep(200 * time.Millisecond)
	tr2, _ := b.transfer(id2)
	if tr2.State != StateTransferring {
		t.Fatalf("intruder cancelled transfer: state %s", tr2.State)
	}
	// Finish the transfer to prove it is intact.
	rawSendData(t, data2, id2, 256, payload[256:])
	rawEnd(t, data2, id2, payload)
	rawReadType(t, data2, 3*time.Second, proto.TypeComplete)
	done := b.waitTransfer(id2, 2*time.Second, StateDone)
	got, _ := os.ReadFile(done.SavedPath)
	if !bytes.Equal(got, payload) {
		t.Fatal("file corrupted")
	}
}

// Ensure io import is used (for EOF comparisons in callers).
var _ = io.EOF
