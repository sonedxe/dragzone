package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"dragzone/internal/proto"
)

const (
	maxSendAttempts     = 3
	sendDialTimeout     = 5 * time.Second
	acceptWaitTimeout   = 125 * time.Second
	completeWaitTimeout = 90 * time.Second
	sendWriteTimeout    = 30 * time.Second
	sendStallTimeout    = 45 * time.Second
)

type sendResultKind int

const (
	sendOK sendResultKind = iota
	sendCancelled
	sendRejected
	sendPeerCancelled
	sendRetryable
	sendFatal
)

type sendResult struct {
	kind      sendResultKind
	code      string
	detail    string
	savedName string
	resumable bool
}

func (n *Node) peerDisplayName(peerID string) string {
	if p, ok := n.Peer(peerID); ok && p.Name != "" {
		return p.Name
	}
	return "the other device"
}

// sendWorker consumes outgoing transfer jobs.
func (n *Node) sendWorker() {
	defer n.wg.Done()
	for {
		select {
		case <-n.ctx.Done():
			return
		case job := <-n.queue:
			if job == nil {
				continue
			}
			n.runSend(job)
		}
	}
}

// runSend executes one outgoing transfer: prepare (hash a file, or compress a
// folder to ZIP and hash the archive), offer, stream (with bounded automatic
// resume on network failures), and completion handling.
func (n *Node) runSend(job *sendJob) {
	ctx := job.ctx
	id := job.transferID
	if ctx.Err() != nil {
		return
	}
	peerName := n.peerDisplayName(job.peerID)

	srcPath := job.path
	var st1 os.FileInfo
	var sha string

	if job.isDir {
		// Folders are compressed to a temporary ZIP archive which is then sent
		// like any other file. The archive is removed when runSend returns.
		est, err := estimateZip(ctx, srcPath)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			n.markTerminal(id, StateFailed, "zip_failed", fmt.Sprintf("Couldn't read the folder: %v", err), false)
			return
		}
		n.resetMeter(id, 0)
		n.updateTransfer(id, true, func(t *Transfer) {
			t.State = StatePreparing
			t.Detail = "Compressing folder to ZIP…"
			t.Attempt = 1
			t.Size = est.TotalBytes
		})
		zipPath, _, zipSHA, zerr := zipDirectory(ctx, srcPath, filepath.Base(job.zipName), func(done int64) {
			n.updateTransfer(id, false, func(t *Transfer) { t.Bytes = done })
		})
		if zerr != nil {
			if ctx.Err() != nil {
				return
			}
			n.markTerminal(id, StateFailed, "zip_failed", "Couldn't compress the folder: "+zerr.Error(), false)
			return
		}
		defer func() { _ = os.RemoveAll(filepath.Dir(zipPath)) }()
		srcPath = zipPath
		sha = zipSHA
		stZip, serr := os.Stat(zipPath)
		if serr != nil {
			n.markTerminal(id, StateFailed, "file_read_failed", "The compressed folder couldn't be read.", false)
			return
		}
		st1 = stZip
		n.updateTransfer(id, true, func(t *Transfer) {
			t.SHA256 = sha
			t.Size = stZip.Size()
			t.Bytes = 0
		})
	} else {
		st, err := os.Stat(srcPath)
		if err != nil {
			n.markTerminal(id, StateFailed, "file_unreadable", "The file can't be read anymore.", false)
			return
		}
		if !st.Mode().IsRegular() {
			n.markTerminal(id, StateFailed, "not_a_file", "Only regular files and folders can be sent.", false)
			return
		}
		n.resetMeter(id, 0)
		n.updateTransfer(id, true, func(t *Transfer) {
			t.State = StatePreparing
			t.Detail = "Preparing file…"
			t.Attempt = 1
			t.Size = st.Size()
		})
		sum, size, herr := hashFile(ctx, srcPath, func(read int64) {
			n.updateTransfer(id, false, func(t *Transfer) { t.Bytes = read })
		})
		if herr != nil {
			if ctx.Err() != nil {
				return
			}
			n.markTerminal(id, StateFailed, "file_read_failed", fmt.Sprintf("Couldn't read the file: %v", herr), false)
			return
		}
		st2, serr := os.Stat(srcPath)
		if serr != nil || st2.Size() != st.Size() || !st2.ModTime().Equal(st.ModTime()) || size != st.Size() {
			n.markTerminal(id, StateFailed, "file_changed", "The file changed while it was being prepared. Try again.", false)
			return
		}
		sha = sum
		st1 = st
	}

	size := st1.Size()
	for attempt := 1; attempt <= maxSendAttempts; attempt++ {
		if ctx.Err() != nil {
			return
		}
		if attempt > 1 {
			backoff := time.Duration(attempt-1) * 800 * time.Millisecond
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return
			}
		}
		n.resetMeter(id, 0)
		n.updateTransfer(id, true, func(t *Transfer) {
			t.Attempt = attempt
			t.State = StateWaiting
			t.Detail = fmt.Sprintf("Waiting for %s to accept…", peerName)
			t.ErrorCode = ""
			t.Bytes = 0
			t.SHA256 = sha
			t.Size = size
			t.Resumable = false
		})

		res := n.sendOnce(ctx, id, job.peerID, srcPath, st1, sha)
		switch res.kind {
		case sendOK:
			n.updateTransfer(id, true, func(t *Transfer) {
				t.State = StateDone
				t.Bytes = t.Size
				t.SavedName = res.savedName
				t.Detail = ""
				t.ErrorCode = ""
				t.Resumable = false
			})
			return
		case sendCancelled:
			return // CancelTransfer or shutdown already marked the state
		case sendRejected:
			n.markTerminal(id, StateRejected, res.code, res.detail, false)
			return
		case sendPeerCancelled:
			n.markTerminal(id, StateCancelled, res.code, res.detail, res.resumable)
			return
		case sendFatal:
			n.markTerminal(id, StateFailed, res.code, res.detail, res.resumable)
			return
		case sendRetryable:
			if ctx.Err() != nil {
				return
			}
			if attempt >= maxSendAttempts {
				n.markTerminal(id, StateFailed, res.code, res.detail, true)
				return
			}
			n.updateTransfer(id, true, func(t *Transfer) {
				t.State = StateInterrupted
				t.Detail = fmt.Sprintf("%s — reconnecting (attempt %d of %d)…", res.detail, attempt+1, maxSendAttempts)
				t.Resumable = true
			})
		}
	}
}

// markTerminal transitions a transfer to a terminal state unless it is
// already terminal (so user cancellation always wins).
func (n *Node) markTerminal(id, state, code, detail string, resumable bool) {
	n.updateTransfer(id, true, func(t *Transfer) {
		if IsTerminalState(t.State) {
			return
		}
		t.State = state
		t.ErrorCode = code
		t.Detail = detail
		t.Resumable = resumable
	})
}

type readerEvent struct {
	kind string // proto.TypeComplete / Cancel / Reject / Error, "proto", "eof"
	ctrl *proto.Control
	err  error
}

// cancelTransferAtPeer delivers a cancel frame to the peer over a fresh
// control connection. It is used when the data connection is blocked writing
// (for example the user cancels while the network is stalled), where sending
// on the existing connection could sit behind queued file data.
func (n *Node) cancelTransferAtPeer(peerID, transferID, reason, detail string) {
	addr, ok := n.peerDialTarget(peerID)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(n.ctx, 3*time.Second)
	defer cancel()
	conn, err := n.dialPeer(ctx, addr, peerID, 3*time.Second)
	if err != nil {
		return
	}
	defer conn.Close()
	_ = sendCancel(conn, transferID, reason, detail)
}

// sendOnce performs one connection attempt of an outgoing transfer.
func (n *Node) sendOnce(ctx context.Context, id, peerID, path string, st1 os.FileInfo, sha string) sendResult {
	size := st1.Size()
	peerName := n.peerDisplayName(peerID)

	addr, ok := n.peerDialTarget(peerID)
	if !ok {
		return sendResult{kind: sendFatal, code: "unreachable", detail: fmt.Sprintf("%s is no longer reachable on the network", peerName)}
	}

	dctx, dcancel := context.WithTimeout(ctx, sendDialTimeout)
	conn, err := n.dialPeer(dctx, addr, peerID, sendDialTimeout)
	dcancel()
	if err != nil {
		if ctx.Err() != nil {
			return sendResult{kind: sendCancelled}
		}
		if errors.Is(err, errIdentityMismatch) {
			return sendResult{kind: sendFatal, code: "identity_mismatch", detail: "The device at that address didn't match the expected identity, so nothing was sent."}
		}
		return sendResult{kind: sendRetryable, code: "network", detail: "Connection failed (" + describeDialError(err) + ")", resumable: true}
	}
	defer conn.Close()
	n.trackConn(conn.tlsConn)
	defer n.untrackConn(conn.tlsConn)

	// Helper for user/shutdown cancellation while connected, used before any
	// bulk data write can block (waiting for acceptance). No partial TLS
	// record is pending at that point, so the cancel fits on this connection.
	abort := func() sendResult {
		_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_ = sendCancel(conn, id, proto.CancelUser, "")
		return sendResult{kind: sendCancelled}
	}
	// Once bulk streaming starts, a write may be blocked behind a full socket
	// buffer. Cancellation then aborts local I/O by expiring deadlines and
	// tells the receiver over a separate control connection.
	abortViaPeer := func() sendResult {
		n.cancelTransferAtPeer(peerID, id, proto.CancelUser, "")
		return sendResult{kind: sendCancelled}
	}

	offer := proto.NewControl(proto.TypeOffer)
	offer.TransferID = id
	offer.FileName = filepath.Base(path)
	offer.Size = size
	offer.SHA256 = sha
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err := conn.WriteControl(offer); err != nil {
		if ctx.Err() != nil {
			return sendResult{kind: sendCancelled}
		}
		return sendResult{kind: sendRetryable, code: "network", detail: "Connection lost while sending the request", resumable: true}
	}

	// --- Wait for accept / reject / early complete ---
	var offset int64
	accepted := false
	decisionDeadline := time.Now().Add(acceptWaitTimeout)
	for !accepted {
		if ctx.Err() != nil {
			return abort()
		}
		typ, payload, rerr := readFrameCtx(ctx, conn, decisionDeadline)
		if rerr != nil {
			if ctx.Err() != nil {
				return abort()
			}
			if isTimeoutErr(rerr) {
				return sendResult{kind: sendRejected, code: "timeout", detail: fmt.Sprintf("%s didn't respond in time", peerName)}
			}
			return sendResult{kind: sendRetryable, code: "network", detail: "Connection lost while waiting for " + peerName, resumable: true}
		}
		if typ != proto.FrameControl {
			return sendResult{kind: sendFatal, code: "protocol_error", detail: "Protocol error: unexpected data before the transfer was accepted."}
		}
		ctrl, derr := proto.DecodeControl(payload)
		if derr != nil {
			return sendResult{kind: sendFatal, code: "protocol_error", detail: "Protocol error: invalid response from " + peerName + "."}
		}
		switch ctrl.T {
		case proto.TypeAccept:
			if ctrl.TransferID != id || ctrl.Offset < 0 || ctrl.Offset > size {
				return sendResult{kind: sendFatal, code: "protocol_error", detail: "Protocol error: invalid acceptance from " + peerName + "."}
			}
			offset = ctrl.Offset
			accepted = true
		case proto.TypeReject:
			if ctrl.TransferID != id {
				return sendResult{kind: sendFatal, code: "protocol_error", detail: "Protocol error: mismatched transfer ID."}
			}
			return rejectResult(ctrl, peerName)
		case proto.TypeComplete:
			if ctrl.TransferID != id {
				return sendResult{kind: sendFatal, code: "protocol_error", detail: "Protocol error: mismatched transfer ID."}
			}
			return sendResult{kind: sendOK, savedName: ctrl.SavedName}
		case proto.TypeCancel:
			if ctrl.TransferID != id {
				return sendResult{kind: sendFatal, code: "protocol_error", detail: "Protocol error: mismatched transfer ID."}
			}
			return cancelResult(ctrl, peerName)
		case proto.TypeError:
			return errorFrameResult(ctrl)
		case proto.TypePing:
			replyPong(conn, ctrl.Nonce)
		default:
			return sendResult{kind: sendFatal, code: "protocol_error", detail: "Protocol error: unexpected " + ctrl.T + " from " + peerName + "."}
		}
	}

	// --- Stream the file from offset ---
	f, err := os.Open(path)
	if err != nil {
		_ = sendCancel(conn, id, proto.CancelSenderError, "file no longer readable")
		return sendResult{kind: sendFatal, code: "file_unreadable", detail: "The file can't be read anymore."}
	}
	defer f.Close()
	stNow, err := f.Stat()
	if err != nil || stNow.Size() != st1.Size() || !stNow.ModTime().Equal(st1.ModTime()) {
		_ = sendCancel(conn, id, proto.CancelFileChanged, "file changed")
		return sendResult{kind: sendFatal, code: "file_changed", detail: "The file changed before it could be sent. Try again."}
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			_ = sendCancel(conn, id, proto.CancelSenderError, "seek failed")
			return sendResult{kind: sendFatal, code: "file_unreadable", detail: "The file can't be read anymore."}
		}
	}
	idBytes, _ := proto.TransferIDBytes(id)
	n.resetMeter(id, offset)
	n.updateTransfer(id, true, func(t *Transfer) {
		t.State = StateTransferring
		t.Bytes = offset
		t.Detail = ""
	})
	_ = conn.SetReadDeadline(time.Time{})
	// When ctx is cancelled (user cancel or shutdown), expire pending I/O so
	// a blocked WriteData/read returns immediately instead of waiting for its
	// full timeout. The TLS connection is abandoned afterwards; the receiver
	// is notified over a fresh control connection (abortViaPeer).
	stopWatch := context.AfterFunc(ctx, func() {
		now := time.Now()
		_ = conn.SetWriteDeadline(now)
		_ = conn.SetReadDeadline(now)
	})
	defer stopWatch()

	events := make(chan readerEvent, 16)
	ackCh := make(chan struct{}, 1)
	var acked atomic.Int64
	acked.Store(offset)

	// Reader goroutine: processes acks and terminal messages from the receiver.
	go func() {
		for {
			typ, payload, rerr := proto.ReadFrame(conn.tlsConn)
			if rerr != nil {
				select {
				case events <- readerEvent{kind: "eof", err: rerr}:
				default:
				}
				return
			}
			if typ != proto.FrameControl {
				select {
				case events <- readerEvent{kind: "proto", err: errors.New("unexpected data frame from receiver")}:
				default:
				}
				return
			}
			ctrl, derr := proto.DecodeControl(payload)
			if derr != nil {
				select {
				case events <- readerEvent{kind: "proto", err: derr}:
				default:
				}
				return
			}
			switch ctrl.T {
			case proto.TypeAck:
				if ctrl.TransferID != id || ctrl.Received < 0 || ctrl.Received > size {
					select {
					case events <- readerEvent{kind: "proto", err: errors.New("invalid ack")}:
					default:
					}
					return
				}
				if ctrl.Received > acked.Load() {
					acked.Store(ctrl.Received)
					select {
					case ackCh <- struct{}{}:
					default:
					}
				}
			case proto.TypeComplete, proto.TypeCancel, proto.TypeReject, proto.TypeError:
				events <- readerEvent{kind: ctrl.T, ctrl: ctrl}
			case proto.TypePing:
				replyPong(conn, ctrl.Nonce)
			default:
				select {
				case events <- readerEvent{kind: "proto", err: fmt.Errorf("unexpected %s from receiver", ctrl.T)}:
				default:
				}
				return
			}
		}
	}()

	handleEvent := func(ev readerEvent) *sendResult {
		switch ev.kind {
		case "eof":
			r := sendResult{kind: sendRetryable, code: "network", detail: "Connection lost while sending", resumable: true}
			return &r
		case "proto":
			r := sendResult{kind: sendFatal, code: "protocol_error", detail: "Protocol error: " + ev.err.Error() + "."}
			return &r
		case proto.TypeComplete:
			if ev.ctrl.TransferID != id {
				r := sendResult{kind: sendFatal, code: "protocol_error", detail: "Protocol error: mismatched transfer ID."}
				return &r
			}
			r := sendResult{kind: sendOK, savedName: ev.ctrl.SavedName}
			return &r
		case proto.TypeCancel:
			if ev.ctrl.TransferID != id {
				r := sendResult{kind: sendFatal, code: "protocol_error", detail: "Protocol error: mismatched transfer ID."}
				return &r
			}
			r := cancelResult(ev.ctrl, peerName)
			return &r
		case proto.TypeReject:
			if ev.ctrl.TransferID != id {
				r := sendResult{kind: sendFatal, code: "protocol_error", detail: "Protocol error: mismatched transfer ID."}
				return &r
			}
			r := rejectResult(ev.ctrl, peerName)
			return &r
		case proto.TypeError:
			r := errorFrameResult(ev.ctrl)
			return &r
		}
		return nil
	}

	var result *sendResult
	buf := make([]byte, proto.ChunkSize)
	next := offset
	lastProgress := time.Now()
	lastProgressBytes := offset

	checkEvents := func() *sendResult {
		for {
			select {
			case ev := <-events:
				if r := handleEvent(ev); r != nil {
					return r
				}
			default:
				return nil
			}
		}
	}

	for next < size && result == nil {
		if r := checkEvents(); r != nil {
			result = r
			break
		}
		if ctx.Err() != nil {
			r := abortViaPeer()
			result = &r
			break
		}
		a := acked.Load()
		if a > lastProgressBytes {
			lastProgressBytes = a
			lastProgress = time.Now()
		}
		if next-a >= proto.WindowSize {
			// Flow-control window full: wait for acknowledgments.
			select {
			case ev := <-events:
				if r := handleEvent(ev); r != nil {
					result = r
				}
			case <-ackCh:
			case <-ctx.Done():
				r := abortViaPeer()
				result = &r
			case <-time.After(250 * time.Millisecond):
				if time.Since(lastProgress) > sendStallTimeout {
					r := sendResult{kind: sendRetryable, code: "stalled", detail: "The receiver stopped responding", resumable: true}
					result = &r
				}
			}
			continue
		}
		want := int64(len(buf))
		if rem := size - next; rem < want {
			want = rem
		}
		nread, rerr := io.ReadFull(f, buf[:want])
		if nread > 0 {
			_ = conn.SetWriteDeadline(time.Now().Add(sendWriteTimeout))
			if werr := conn.WriteData(idBytes, next, buf[:nread]); werr != nil {
				if ctx.Err() != nil {
					r := abortViaPeer()
					result = &r
				} else if r := checkEvents(); r != nil {
					// A cancel/complete from the receiver may have arrived
					// while the socket write was blocked; it takes priority
					// over retrying the connection.
					result = r
				} else {
					r := sendResult{kind: sendRetryable, code: "network", detail: "Connection lost while sending", resumable: true}
					result = &r
				}
				break
			}
			next += int64(nread)
			n.updateTransfer(id, false, func(t *Transfer) { t.Bytes = next })
		}
		if rerr != nil {
			_ = conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
			if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
				_ = sendCancel(conn, id, proto.CancelFileChanged, "file shrank while sending")
				r := sendResult{kind: sendFatal, code: "file_changed", detail: "The file changed while it was being sent.", resumable: true}
				result = &r
			} else {
				_ = sendCancel(conn, id, proto.CancelSenderError, "read error")
				r := sendResult{kind: sendFatal, code: "file_read_failed", detail: fmt.Sprintf("Couldn't read the file while sending: %v", rerr)}
				result = &r
			}
			break
		}
	}
	if result != nil {
		return *result
	}

	// --- End of data: ask the receiver to verify and finalize ---
	n.updateTransfer(id, true, func(t *Transfer) {
		t.State = StateVerifying
		t.Bytes = size
		t.Detail = fmt.Sprintf("Verifying on %s…", peerName)
	})
	end := proto.NewControl(proto.TypeEnd)
	end.TransferID = id
	end.Size = size
	end.SHA256 = sha
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err := conn.WriteControl(end); err != nil {
		if ctx.Err() != nil {
			r := abortViaPeer()
			return r
		}
		return sendResult{kind: sendRetryable, code: "network", detail: "Connection lost before confirmation", resumable: true}
	}
	deadline := time.Now().Add(completeWaitTimeout)
	for {
		if r := checkEvents(); r != nil {
			if r.kind == sendRetryable {
				// A completion may still be in flight only if the connection died;
				// retrying the offer makes the receiver re-send complete if it
				// already finished.
				r.detail = "Connection lost before confirmation"
			}
			return *r
		}
		if ctx.Err() != nil {
			r := abortViaPeer()
			return r
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return sendResult{kind: sendRetryable, code: "timeout", detail: "Timed out waiting for confirmation", resumable: true}
		}
		if rem > 250*time.Millisecond {
			rem = 250 * time.Millisecond
		}
		select {
		case ev := <-events:
			if r := handleEvent(ev); r != nil {
				if r.kind == sendRetryable {
					r.detail = "Connection lost before confirmation"
				}
				return *r
			}
		case <-ctx.Done():
			r := abortViaPeer()
			return r
		case <-time.After(rem):
		}
	}
}

// readFrameCtx reads one frame, waking periodically to observe ctx
// cancellation and enforcing an overall deadline. It returns a timeoutError
// when until passes.
func readFrameCtx(ctx context.Context, conn *Conn, until time.Time) (byte, []byte, error) {
	for {
		if err := ctx.Err(); err != nil {
			return 0, nil, err
		}
		wait := 250 * time.Millisecond
		if !until.IsZero() {
			rem := time.Until(until)
			if rem <= 0 {
				return 0, nil, timeoutError{}
			}
			if rem < wait {
				wait = rem
			}
		}
		_ = conn.SetReadDeadline(time.Now().Add(wait))
		typ, payload, err := proto.ReadFrame(conn.tlsConn)
		if err == nil {
			return typ, payload, nil
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			continue
		}
		return 0, nil, err
	}
}

func replyPong(conn *Conn, nonce string) {
	pong := proto.NewControl(proto.TypePong)
	pong.Nonce = nonce
	_ = sendControl(conn, pong)
}

func rejectResult(ctrl *proto.Control, peerName string) sendResult {
	switch ctrl.Reason {
	case proto.RejectDeclined:
		return sendResult{kind: sendRejected, code: "declined", detail: fmt.Sprintf("%s declined the transfer", peerName)}
	case proto.RejectTimeout:
		return sendResult{kind: sendRejected, code: "timeout", detail: fmt.Sprintf("%s didn't respond in time", peerName)}
	case proto.RejectBusy:
		return sendResult{kind: sendRejected, code: "busy", detail: fmt.Sprintf("%s is busy with other transfers right now", peerName)}
	case proto.RejectTooLarge:
		return sendResult{kind: sendRejected, code: "too_large", detail: fmt.Sprintf("%s can't accept a file this large", peerName)}
	case proto.RejectCancelled:
		return sendResult{kind: sendRejected, code: "cancelled", detail: fmt.Sprintf("The transfer was cancelled on %s", peerName)}
	case proto.RejectDuplicate:
		return sendResult{kind: sendRejected, code: "duplicate", detail: fmt.Sprintf("%s already has a pending request for this file", peerName)}
	case proto.RejectDisabled:
		return sendResult{kind: sendRejected, code: "disabled", detail: fmt.Sprintf("%s isn't accepting files right now", peerName)}
	case proto.RejectError:
		return sendResult{kind: sendRejected, code: "receiver_error", detail: fmt.Sprintf("%s couldn't prepare to save the file (storage error)", peerName)}
	default:
		return sendResult{kind: sendRejected, code: "rejected", detail: fmt.Sprintf("%s couldn't accept the transfer (%s)", peerName, ctrl.Reason)}
	}
}

func cancelResult(ctrl *proto.Control, peerName string) sendResult {
	switch ctrl.Reason {
	case proto.CancelUser:
		return sendResult{kind: sendPeerCancelled, code: "cancelled_by_peer", detail: fmt.Sprintf("Cancelled on %s", peerName)}
	case proto.CancelIntegrity:
		return sendResult{kind: sendFatal, code: "integrity_failed", detail: fmt.Sprintf("Integrity check failed on %s — the file wasn't saved. You can retry the transfer.", peerName), resumable: true}
	case proto.CancelWriteFailed, proto.CancelStorageFailure:
		return sendResult{kind: sendFatal, code: "receiver_storage", detail: fmt.Sprintf("%s couldn't save the file. You can retry once space is available.", peerName), resumable: true}
	case proto.CancelFileChanged:
		return sendResult{kind: sendFatal, code: "file_changed", detail: "The file changed during the transfer.", resumable: true}
	case proto.CancelTimeout:
		return sendResult{kind: sendPeerCancelled, code: "timeout", detail: fmt.Sprintf("%s timed out and cancelled the transfer", peerName)}
	default:
		return sendResult{kind: sendPeerCancelled, code: ctrl.Reason, detail: fmt.Sprintf("%s cancelled the transfer (%s)", peerName, ctrl.Reason)}
	}
}

func errorFrameResult(ctrl *proto.Control) sendResult {
	switch ctrl.Code {
	case proto.ErrCodeVersionUnsupported:
		return sendResult{kind: sendFatal, code: "incompatible", detail: "The other device runs an incompatible DragZone version."}
	case proto.ErrCodeIdentityMismatch:
		return sendResult{kind: sendFatal, code: "identity_mismatch", detail: "The other device's identity didn't match. Nothing was sent."}
	case proto.ErrCodeTimeout:
		return sendResult{kind: sendRetryable, code: "timeout", detail: "The other device timed out", resumable: true}
	case proto.ErrCodeInternal:
		return sendResult{kind: sendRetryable, code: "peer_error", detail: "The other device hit an internal error", resumable: true}
	default:
		return sendResult{kind: sendFatal, code: "protocol_error", detail: fmt.Sprintf("The other device reported a protocol error (%s).", ctrl.Code)}
	}
}
