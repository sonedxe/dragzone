package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"dragzone/internal/fsutil"
	"dragzone/internal/identity"
	"dragzone/internal/proto"
)

var errAcceptSendFailed = errors.New("sending accept failed")

type recvState struct {
	rec      *incomingRecord
	ctrl     *proto.Control
	file     *os.File
	hash     hash.Hash
	idBytes  [16]byte
	received int64
	lastAck  int64
}

type serverConn struct {
	n       *Node
	c       *Conn
	mu      sync.Mutex
	active  *recvState
	pending *incomingRecord
	pair    *pairSession
}

// acceptLoop accepts incoming TCP connections, bounding concurrency.
func (n *Node) acceptLoop() {
	defer n.wg.Done()
	for {
		raw, err := n.ln.Accept()
		if err != nil {
			if n.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			// Transient accept failure (e.g. too many open files): back off briefly.
			select {
			case <-time.After(100 * time.Millisecond):
			case <-n.ctx.Done():
				return
			}
			continue
		}
		select {
		case n.connSem <- struct{}{}:
		default:
			_ = raw.Close()
			continue
		}
		n.wg.Add(1)
		go func() {
			defer n.wg.Done()
			defer func() { <-n.connSem }()
			n.handleIncoming(raw)
		}()
	}
}

func (n *Node) handleIncoming(raw net.Conn) {
	defer raw.Close()
	n.trackConn(raw)
	defer n.untrackConn(raw)
	conn, err := n.acceptConn(raw)
	if err != nil {
		return
	}
	defer conn.Close()
	n.noteInbound(conn)
	sc := &serverConn{n: n, c: conn}
	sc.serve()
}

func (sc *serverConn) idleTimeout() time.Duration {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	switch {
	case sc.active != nil:
		return 60 * time.Second
	case sc.pending != nil:
		return offerTimeout + 45*time.Second
	case sc.pair != nil:
		return 6 * time.Minute
	default:
		return 20 * time.Second
	}
}

func (sc *serverConn) serve() {
	for {
		typ, payload, err := sc.c.ReadFrame(sc.idleTimeout())
		if err != nil {
			sc.onDisconnect()
			return
		}
		if typ == proto.FrameData {
			if !sc.handleData(payload) {
				sc.onDisconnect()
				return
			}
			continue
		}
		ctrl, derr := proto.DecodeControl(payload)
		if derr != nil {
			code := proto.ErrCodeBadMessage
			if errors.Is(derr, proto.ErrUnsupportedVersion) {
				code = proto.ErrCodeVersionUnsupported
			}
			sendErrorFrame(sc.c, code, "invalid control message")
			sc.onDisconnect()
			return
		}
		if !sc.handleControl(ctrl) {
			sc.onDisconnect()
			return
		}
	}
}

func (sc *serverConn) handleControl(ctrl *proto.Control) bool {
	sc.mu.Lock()
	defer sc.mu.Unlock()

	switch ctrl.T {
	case proto.TypePing:
		replyPong(sc.c, ctrl.Nonce)
		return true
	case proto.TypePong:
		return true
	case proto.TypePairBegin, proto.TypePairOK, proto.TypePairCancel, proto.TypePairResult:
		return sc.handlePairLocked(ctrl)
	case proto.TypeOffer:
		return sc.handleOfferLocked(ctrl)
	case proto.TypeCancel:
		return sc.handleCancelLocked(ctrl)
	case proto.TypeEnd:
		return sc.handleEndLocked(ctrl)
	case proto.TypeAccept, proto.TypeReject, proto.TypeAck, proto.TypeComplete:
		sendErrorFrame(sc.c, proto.ErrCodeUnexpectedFrame, "unexpected "+ctrl.T)
		return false
	default:
		sendErrorFrame(sc.c, proto.ErrCodeBadMessage, "unsupported message")
		return false
	}
}

func metaMatches(rec *incomingRecord, ctrl *proto.Control, senderID string) bool {
	return rec.SenderID == senderID && rec.SHA256 == ctrl.SHA256 && rec.Size == ctrl.Size
}

func (sc *serverConn) handleOfferLocked(ctrl *proto.Control) bool {
	n := sc.n
	if sc.active != nil || sc.pending != nil || sc.pair != nil {
		_ = sendReject(sc.c, ctrl.TransferID, proto.RejectBusy, "another transfer is already in progress on this connection")
		return false
	}

	// Duplicate / resume handling for previously seen transfer IDs.
	n.inboundMu.Lock()
	rec := n.inbound[ctrl.TransferID]
	n.inboundMu.Unlock()
	if rec != nil {
		switch rec.State {
		case "done":
			if metaMatches(rec, ctrl, sc.c.peerID) {
				_ = sendComplete(sc.c, ctrl.TransferID, rec.SavedName)
			} else {
				_ = sendReject(sc.c, ctrl.TransferID, proto.RejectInvalid, "transfer ID already used")
			}
			return false
		case "pending", "receiving":
			_ = sendReject(sc.c, ctrl.TransferID, proto.RejectDuplicate, "transfer already in progress")
			return false
		case "interrupted":
			if !metaMatches(rec, ctrl, sc.c.peerID) {
				_ = sendReject(sc.c, ctrl.TransferID, proto.RejectInvalid, "transfer metadata mismatch")
				return false
			}
			offset := fileSizeOf(rec.PartPath)
			if offset > ctrl.Size {
				offset = ctrl.Size
			}
			if offset < 0 {
				offset = 0
			}
			plan := &acceptPlan{
				SafeName:    rec.SafeName,
				DestDir:     n.store.Config().DownloadDir,
				PartPath:    rec.PartPath,
				SidecarPath: filepath.Join(n.partialDirPath(), rec.ID+".json"),
				Offset:      offset,
				Resuming:    offset > 0,
			}
			if err := sc.acceptLocked(rec, ctrl, plan); err != nil {
				if errors.Is(err, errAcceptSendFailed) {
					_ = sc.c.Close()
					return false
				}
				n.setInboundState(rec, "failed")
				_ = sendReject(sc.c, ctrl.TransferID, proto.RejectError, "storage")
				n.markTerminal(rec.ID, StateFailed, "storage_error", "Couldn't resume the interrupted transfer: "+err.Error(), false)
				return false
			}
			return true
		case "cancelled", "rejected":
			_ = sendReject(sc.c, ctrl.TransferID, proto.RejectCancelled, "transfer was cancelled on this device")
			return false
		default: // expired, failed: allow a fresh attempt with the same ID
			n.inboundMu.Lock()
			if n.inbound[ctrl.TransferID] == rec {
				delete(n.inbound, ctrl.TransferID)
			}
			n.inboundMu.Unlock()
		}
	}

	if n.countInbound("receiving") >= proto.MaxActiveIncoming {
		_ = sendReject(sc.c, ctrl.TransferID, proto.RejectBusy, "too many incoming transfers right now")
		return false
	}
	if n.countPendingOffers() >= proto.MaxPendingOffers {
		_ = sendReject(sc.c, ctrl.TransferID, proto.RejectBusy, "too many pending requests")
		return false
	}

	plan, err := n.planIncoming(ctrl.TransferID, sc.c.peerID, ctrl.FileName, ctrl.Size, ctrl.SHA256)
	if err != nil {
		_ = sendReject(sc.c, ctrl.TransferID, proto.RejectError, "storage")
		return false
	}
	now := time.Now()
	rec = &incomingRecord{
		ID:          ctrl.TransferID,
		SenderID:    sc.c.peerID,
		FileName:    ctrl.FileName,
		SafeName:    plan.SafeName,
		Size:        ctrl.Size,
		SHA256:      ctrl.SHA256,
		State:       "pending",
		PartPath:    plan.PartPath,
		SidecarPath: plan.SidecarPath,
		DestDir:     plan.DestDir,
		CreatedAt:   now,
		ExpiresAt:   now.Add(offerTimeout),
	}
	n.inboundMu.Lock()
	n.inbound[ctrl.TransferID] = rec
	n.inboundMu.Unlock()

	trusted, isTrusted := n.store.IsTrusted(sc.c.peerID)
	peerName := sc.c.hello.Name
	if isTrusted {
		peerName = trusted.Name
	}
	// Policy: auto-accept only from explicitly trusted devices when enabled.
	autoAccept := n.store.Config().AutoAcceptTrusted && isTrusted
	initialState := StateIncoming
	if autoAccept {
		// Do not surface a transient "incoming" prompt state for auto-accepted
		// transfers; the record starts directly in the transferring state.
		initialState = StateTransferring
	}
	n.addTransfer(Transfer{
		ID:          ctrl.TransferID,
		Direction:   "receive",
		PeerID:      sc.c.peerID,
		PeerName:    peerName,
		PeerTrusted: isTrusted,
		FileName:    ctrl.FileName,
		Size:        ctrl.Size,
		State:       initialState,
		SHA256:      ctrl.SHA256,
		Attempt:     1,
	}, "", nil)

	if autoAccept {
		if err := sc.acceptLocked(rec, ctrl, plan); err != nil {
			if errors.Is(err, errAcceptSendFailed) {
				n.setInboundState(rec, "interrupted")
				n.updateTransfer(rec.ID, true, func(t *Transfer) {
					if !IsTerminalState(t.State) {
						t.State = StateInterrupted
						t.Detail = "Connection interrupted — waiting for the sender to resume…"
						t.ErrorCode = "interrupted"
						t.Resumable = true
					}
				})
				time.AfterFunc(receiverResumeWindow, func() { n.expireInterrupted(rec.ID) })
				_ = sc.c.Close()
				return false
			}
			n.setInboundState(rec, "rejected")
			_ = sendReject(sc.c, ctrl.TransferID, proto.RejectError, "storage")
			n.markTerminal(rec.ID, StateFailed, "storage_error", "Couldn't prepare to receive the file: "+err.Error(), false)
			return false
		}
		return true
	}

	sc.pending = rec
	h := &offerHandle{
		transferID: ctrl.TransferID,
		sc:         sc,
		rec:        rec,
		plan:       plan,
		ctrl:       ctrl,
		hello:      sc.c.hello,
		expiresAt:  rec.ExpiresAt,
	}
	n.inboundMu.Lock()
	n.pendingOffers[ctrl.TransferID] = h
	n.inboundMu.Unlock()
	n.emit(Event{Type: EventOffer, Data: n.offerView(h)})

	id := rec.ID
	time.AfterFunc(offerTimeout, func() {
		if late := n.takePendingOffer(id); late != nil {
			late.sc.resolvePending(late, false, proto.RejectTimeout)
		}
	})
	return true
}

// resolvePending resolves a pending offer after a user decision or timeout.
func (sc *serverConn) resolvePending(h *offerHandle, accept bool, rejectReason string) {
	n := sc.n
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.pending != h.rec || h.rec.State != "pending" {
		return
	}
	sc.pending = nil
	if !accept {
		if rejectReason == "" {
			rejectReason = proto.RejectDeclined
		}
		n.setInboundState(h.rec, "rejected")
		_ = sendReject(sc.c, h.transferID, rejectReason, "")
		reason := "declined"
		if rejectReason == proto.RejectTimeout {
			reason = "timeout"
		}
		n.emit(Event{Type: EventOfferClose, Data: OfferClosed{TransferID: h.transferID, Reason: reason}})
		n.updateTransfer(h.transferID, true, func(t *Transfer) {
			if t.State == StateIncoming {
				t.State = StateRejected
				t.ErrorCode = rejectReason
				if rejectReason == proto.RejectTimeout {
					t.Detail = "Request timed out"
				} else {
					t.Detail = "Declined"
				}
			}
		})
		_ = sc.c.Close()
		return
	}
	n.emit(Event{Type: EventOfferClose, Data: OfferClosed{TransferID: h.transferID, Reason: "accepted"}})
	if err := sc.acceptLocked(h.rec, h.ctrl, h.plan); err != nil {
		if errors.Is(err, errAcceptSendFailed) {
			n.setInboundState(h.rec, "interrupted")
			n.updateTransfer(h.transferID, true, func(t *Transfer) {
				if t.State == StateIncoming {
					t.State = StateInterrupted
					t.Detail = "Connection interrupted — waiting for the sender to resume…"
					t.ErrorCode = "interrupted"
					t.Resumable = true
				}
			})
			time.AfterFunc(receiverResumeWindow, func() { n.expireInterrupted(h.transferID) })
			_ = sc.c.Close()
			return
		}
		n.setInboundState(h.rec, "rejected")
		_ = sendReject(sc.c, h.transferID, proto.RejectError, "storage")
		n.updateTransfer(h.transferID, true, func(t *Transfer) {
			if t.State == StateIncoming {
				t.State = StateFailed
				t.ErrorCode = "storage_error"
				t.Detail = "Couldn't prepare to receive the file: " + err.Error()
			}
		})
		_ = sc.c.Close()
	}
}

// acceptLocked prepares the partial file (including verifying/resuming an
// existing prefix), writes the resume metadata, sends the accept frame, and
// switches the connection into receiving mode. sc.mu must be held.
func (sc *serverConn) acceptLocked(rec *incomingRecord, ctrl *proto.Control, plan *acceptPlan) error {
	n := sc.n
	if err := os.MkdirAll(plan.DestDir, 0o755); err != nil {
		return fmt.Errorf("cannot create download folder: %w", err)
	}
	if err := os.MkdirAll(n.partialDirPath(), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(plan.PartPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("cannot open partial file: %w", err)
	}
	offset := plan.Offset
	if offset < 0 || offset > ctrl.Size {
		offset = 0
	}
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(plan.SidecarPath)
		_ = os.Remove(plan.PartPath)
	}
	if err := f.Truncate(offset); err != nil {
		cleanup()
		return fmt.Errorf("cannot prepare partial file: %w", err)
	}
	h := sha256.New()
	if offset > 0 {
		if _, err := io.CopyN(h, f, offset); err != nil {
			cleanup()
			return fmt.Errorf("cannot verify existing partial data: %w", err)
		}
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		cleanup()
		return fmt.Errorf("cannot position partial file: %w", err)
	}
	meta := partialMeta{
		Version:    1,
		TransferID: rec.ID,
		SenderID:   rec.SenderID,
		FileName:   rec.FileName,
		Size:       ctrl.Size,
		SHA256:     ctrl.SHA256,
		PartFile:   filepath.Base(plan.PartPath),
		CreatedAt:  time.Now().UTC(),
	}
	if err := writePartialMeta(plan.SidecarPath, meta); err != nil {
		cleanup()
		return fmt.Errorf("cannot write transfer metadata: %w", err)
	}
	accept := proto.NewControl(proto.TypeAccept)
	accept.TransferID = rec.ID
	accept.Offset = offset
	_ = sc.c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := sc.c.WriteControl(accept); err != nil {
		_ = f.Close()
		return fmt.Errorf("%w: %v", errAcceptSendFailed, err)
	}
	idBytes, _ := proto.TransferIDBytes(rec.ID)
	rec.SidecarPath = plan.SidecarPath
	sc.active = &recvState{
		rec:      rec,
		ctrl:     ctrl,
		file:     f,
		hash:     h,
		idBytes:  idBytes,
		received: offset,
		lastAck:  offset,
	}
	n.setInboundState(rec, "receiving")
	n.bindInboundConn(rec.ID, sc)
	n.resetMeter(rec.ID, offset)
	n.updateTransfer(rec.ID, true, func(t *Transfer) {
		t.State = StateTransferring
		t.Bytes = offset
		t.Detail = ""
		t.ErrorCode = ""
		t.Resumable = false
		t.SavedName = ""
		t.SavedPath = ""
	})
	return nil
}

// failActiveLocked aborts the active receive: notifies the sender, closes the
// partial file, and updates state. keepPartial retains the partial + metadata
// so the transfer can resume.
func (sc *serverConn) failActiveLocked(reason, code, detail string, keepPartial bool) {
	n := sc.n
	as := sc.active
	if as == nil {
		return
	}
	sc.active = nil
	_ = sc.c.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_ = sendCancel(sc.c, as.rec.ID, reason, "")
	_ = as.file.Close()
	n.unbindInboundConn(as.rec.ID)
	if keepPartial {
		n.setInboundState(as.rec, "interrupted")
		id := as.rec.ID
		time.AfterFunc(receiverResumeWindow, func() { n.expireInterrupted(id) })
	} else {
		_ = os.Remove(as.rec.PartPath)
		_ = os.Remove(as.rec.SidecarPath)
		n.setInboundState(as.rec, "failed")
	}
	n.updateTransfer(as.rec.ID, true, func(t *Transfer) {
		if IsTerminalState(t.State) {
			return
		}
		t.State = StateFailed
		t.ErrorCode = code
		t.Detail = detail
		t.Resumable = keepPartial
	})
	sc.c.GracefulClose(1500 * time.Millisecond)
}

// handleData processes one file-data frame. It returns false when the
// connection should be closed.
func (sc *serverConn) handleData(payload []byte) bool {
	n := sc.n
	sc.mu.Lock()
	defer sc.mu.Unlock()
	as := sc.active
	if as == nil {
		sendErrorFrame(sc.c, proto.ErrCodeUnexpectedFrame, "file data without an accepted transfer")
		return false
	}
	idBytes, offset, data, err := proto.ParseDataFrame(payload)
	if err != nil || idBytes != as.idBytes || offset != as.received || len(data) == 0 || offset+int64(len(data)) > as.ctrl.Size {
		sc.failActiveLocked(proto.CancelProtocolError, "protocol_error", "Protocol error: invalid file data was received.", false)
		return false
	}
	if _, werr := as.file.Write(data); werr != nil {
		sc.failActiveLocked(proto.CancelWriteFailed, "write_failed", "Couldn't save the file ("+werr.Error()+"). Free up disk space and retry — the transfer will continue where it stopped.", true)
		return false
	}
	_, _ = as.hash.Write(data)
	as.received += int64(len(data))
	received := as.received
	size := as.ctrl.Size
	id := as.rec.ID
	n.updateTransfer(id, false, func(t *Transfer) { t.Bytes = received })
	if received-as.lastAck >= proto.AckInterval && received < size {
		as.lastAck = received
		_ = sendAck(sc.c, id, received)
	}
	return true
}

// handleEndLocked validates the transfer, finalizes the file atomically, and
// sends the explicit completion acknowledgment.
func (sc *serverConn) handleEndLocked(ctrl *proto.Control) bool {
	n := sc.n
	as := sc.active
	if as == nil {
		sendErrorFrame(sc.c, proto.ErrCodeUnexpectedFrame, "end without an accepted transfer")
		return false
	}
	if ctrl.TransferID != as.rec.ID || ctrl.Size != as.ctrl.Size || ctrl.SHA256 != as.ctrl.SHA256 {
		sc.failActiveLocked(proto.CancelProtocolError, "protocol_error", "Protocol error: mismatched transfer summary.", false)
		return false
	}
	computed := hex.EncodeToString(as.hash.Sum(nil))
	if as.received != as.ctrl.Size || computed != as.ctrl.SHA256 {
		sc.failActiveLocked(proto.CancelIntegrity, "integrity_failed", "Integrity check failed — the file was discarded.", false)
		return false
	}
	if err := as.file.Sync(); err != nil {
		sc.failActiveLocked(proto.CancelStorageFailure, "storage_failure", "Couldn't finish writing the file ("+err.Error()+"). The transfer was kept for retry.", true)
		return false
	}
	if err := as.file.Close(); err != nil {
		sc.failActiveLocked(proto.CancelStorageFailure, "storage_failure", "Couldn't finish writing the file ("+err.Error()+"). The transfer was kept for retry.", true)
		return false
	}
	destDir := as.rec.DestDir
	if destDir == "" {
		destDir = n.store.Config().DownloadDir
	}
	finalName, finalPath, ferr := fsutil.FinalizePart(as.rec.PartPath, destDir, as.rec.SafeName)
	if ferr != nil {
		// The file is complete and verified on disk but couldn't be moved into
		// place; keep it for a retry.
		sc.active = nil
		n.unbindInboundConn(as.rec.ID)
		n.setInboundState(as.rec, "interrupted")
		_ = sendCancel(sc.c, as.rec.ID, proto.CancelStorageFailure, "")
		id := as.rec.ID
		time.AfterFunc(receiverResumeWindow, func() { n.expireInterrupted(id) })
		n.updateTransfer(id, true, func(t *Transfer) {
			if IsTerminalState(t.State) {
				return
			}
			t.State = StateFailed
			t.ErrorCode = "storage_failure"
			t.Detail = "Couldn't save the file into " + destDir + ": " + ferr.Error()
			t.Resumable = true
		})
		_ = sc.c.Close()
		return false
	}
	_ = os.Remove(as.rec.SidecarPath)
	n.unbindInboundConn(as.rec.ID)
	n.setInboundState(as.rec, "done")
	as.rec.SavedName = finalName
	// Send completion acknowledgment before closing; if it fails the sender
	// will re-offer and receive this same completion (the record is "done").
	_ = sendComplete(sc.c, as.rec.ID, finalName)
	sc.active = nil
	n.updateTransfer(as.rec.ID, true, func(t *Transfer) {
		t.State = StateDone
		t.Bytes = t.Size
		t.SavedName = finalName
		t.SavedPath = finalPath
		t.Detail = ""
		t.ErrorCode = ""
		t.Resumable = false
	})
	sc.c.GracefulClose(1500 * time.Millisecond)
	return false
}

// cancelActiveLocked handles a sender cancel for the active transfer on this
// connection. sc.mu must be held.
func (sc *serverConn) cancelActiveLocked(id, reason string) bool {
	if sc.active == nil || sc.active.rec.ID != id {
		return false
	}
	n := sc.n
	as := sc.active
	sc.active = nil
	_ = as.file.Close()
	n.unbindInboundConn(as.rec.ID)
	_ = os.Remove(as.rec.PartPath)
	_ = os.Remove(as.rec.SidecarPath)
	n.setInboundState(as.rec, "cancelled")
	detail := "Cancelled by " + peerDisplay(sc.c.hello.Name)
	code := "cancelled_by_peer"
	if reason == proto.CancelFileChanged {
		detail = "The file changed on the sender — transfer cancelled"
		code = "file_changed"
	}
	n.updateTransfer(as.rec.ID, true, func(t *Transfer) {
		if t.State == StateDone || t.State == StateFailed {
			return
		}
		t.State = StateCancelled
		t.ErrorCode = code
		t.Detail = detail
		t.Resumable = false
	})
	sc.c.GracefulClose(1500 * time.Millisecond)
	return true
}

// cancelPendingLocked withdraws the pending offer on this connection because
// the sender cancelled it. sc.mu must be held.
func (sc *serverConn) cancelPendingLocked(id string) bool {
	if sc.pending == nil || sc.pending.ID != id {
		return false
	}
	n := sc.n
	rec := sc.pending
	sc.pending = nil
	n.takePendingOffer(id)
	n.setInboundState(rec, "cancelled")
	n.updateTransfer(rec.ID, true, func(t *Transfer) {
		if t.State == StateIncoming {
			t.State = StateCancelled
			t.ErrorCode = "cancelled_by_sender"
			t.Detail = "Cancelled by the sender"
		}
	})
	n.emit(Event{Type: EventOfferClose, Data: OfferClosed{TransferID: rec.ID, Reason: "cancelled"}})
	_ = sc.c.Close()
	return true
}

// cancelInboundBySender handles a cancel frame that arrives on a different
// connection than the transfer (used when the sender's data connection is
// blocked). The cancel is accepted only if the authenticated peer is the
// original sender of that transfer.
func (n *Node) cancelInboundBySender(id, senderID, reason string, from *serverConn) bool {
	n.inboundMu.Lock()
	h := n.pendingOffers[id]
	rec := n.inbound[id]
	target := n.inboundByConn[id]
	n.inboundMu.Unlock()
	if h != nil {
		if h.rec.SenderID != senderID || h.sc == from {
			return false
		}
		if taken := n.takePendingOffer(id); taken != nil {
			taken.sc.mu.Lock()
			taken.sc.cancelPendingLocked(id)
			taken.sc.mu.Unlock()
		}
		return true
	}
	if rec != nil && target != nil && target != from && rec.SenderID == senderID {
		target.mu.Lock()
		target.cancelActiveLocked(id, reason)
		target.mu.Unlock()
		return true
	}
	return false
}

// handleCancelLocked processes a cancel frame from the sender.
func (sc *serverConn) handleCancelLocked(ctrl *proto.Control) bool {
	if sc.cancelActiveLocked(ctrl.TransferID, ctrl.Reason) {
		return false
	}
	if sc.cancelPendingLocked(ctrl.TransferID) {
		return false
	}
	// The cancel may have been sent over a fresh control connection while the
	// data connection was blocked; apply it to the matching transfer if the
	// authenticated sender owns it.
	sc.n.cancelInboundBySender(ctrl.TransferID, sc.c.peerID, ctrl.Reason, sc)
	return false
}

// userCancel cancels an active incoming transfer at the receiver's request:
// the sender is told, the partial file is discarded, and the connection is
// closed.
func (sc *serverConn) userCancel(id string) error {
	n := sc.n
	sc.mu.Lock()
	defer sc.mu.Unlock()
	as := sc.active
	if as == nil || as.rec.ID != id {
		return nil
	}
	sc.active = nil
	_ = sc.c.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_ = sendCancel(sc.c, id, proto.CancelUser, "cancelled by receiver")
	_ = as.file.Close()
	_ = os.Remove(as.rec.PartPath)
	_ = os.Remove(as.rec.SidecarPath)
	n.unbindInboundConn(id)
	n.setInboundState(as.rec, "cancelled")
	n.markTerminal(id, StateCancelled, "cancelled", "Cancelled", false)
	sc.c.GracefulClose(1500 * time.Millisecond)
	return nil
}

// onDisconnect handles connection loss: active receives become resumable
// interrupted transfers, pending offers are withdrawn, and pairing sessions
// fail.
func (sc *serverConn) onDisconnect() {
	n := sc.n
	sc.mu.Lock()
	as := sc.active
	pending := sc.pending
	pair := sc.pair
	if as != nil {
		sc.active = nil
		_ = as.file.Close()
		n.unbindInboundConn(as.rec.ID)
	}
	if pending != nil {
		sc.pending = nil
	}
	shuttingDown := n.ctx.Err() != nil
	sc.mu.Unlock()

	if as != nil {
		rec := as.rec
		n.setInboundState(rec, "interrupted")
		if shuttingDown {
			n.updateTransfer(rec.ID, true, func(t *Transfer) {
				if t.State == StateTransferring || t.State == StateVerifying || t.State == StateInterrupted {
					t.State = StateFailed
					t.ErrorCode = "interrupted"
					t.Detail = "Interrupted — DragZone closed before the transfer finished"
					t.Resumable = true
				}
			})
			return
		}
		n.updateTransfer(rec.ID, true, func(t *Transfer) {
			if t.State == StateTransferring || t.State == StateVerifying {
				t.State = StateInterrupted
				t.ErrorCode = "interrupted"
				t.Detail = "Connection interrupted — waiting for the sender to resume…"
				t.Resumable = true
			}
		})
		id := rec.ID
		time.AfterFunc(receiverResumeWindow, func() { n.expireInterrupted(id) })
	}
	if pending != nil {
		rec := pending
		n.takePendingOffer(rec.ID)
		n.deleteInboundRecord(rec.ID)
		n.updateTransfer(rec.ID, true, func(t *Transfer) {
			if t.State == StateIncoming {
				t.State = StateFailed
				t.ErrorCode = "sender_disconnected"
				t.Detail = "The sender disconnected before the transfer started"
			}
		})
		n.emit(Event{Type: EventOfferClose, Data: OfferClosed{TransferID: rec.ID, Reason: "sender_disconnected"}})
	}
	if pair != nil {
		pair.onConnClosed()
	}
}

func peerDisplay(name string) string {
	if name == "" {
		return "the sender"
	}
	return name
}

// PlatformLabel and ShortPeerID are small helpers for UI strings.
func ShortPeerID(id string) string { return identity.FormatShortID(id) }
