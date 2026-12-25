package engine

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"dragzone/internal/identity"
	"dragzone/internal/proto"
)

const pairSessionTimeout = 6 * time.Minute

// pairSession tracks one pairing exchange over a dedicated connection.
// Both devices display the same 6-digit code derived from the TLS exporter of
// this connection plus both device IDs; each user must explicitly confirm.
type pairSession struct {
	n            *Node
	id           string
	conn         *Conn
	peerID       string
	peerName     string
	peerPlatform string
	peerPub      ed25519.PublicKey
	role         string // "initiator" | "responder"
	direction    string // "outgoing" | "incoming"
	code         string

	mu             sync.Mutex
	localApproved  bool
	remoteApproved bool
	finished       bool
}

func newSessionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func normalizePairCode(s string) string {
	return strings.ReplaceAll(s, " ", "")
}

// derivePairingCode computes the short authentication string for a paired
// connection from the TLS 1.3 exporter (channel-bound) and both device IDs.
func derivePairingCode(conn *Conn, initiatorID, responderID string) (string, error) {
	state := conn.ConnectionState()
	exporter, err := state.ExportKeyingMaterial(
		identity.PairingExporterLabel,
		identity.PairingExporterContext(initiatorID, responderID),
		32,
	)
	if err != nil {
		return "", err
	}
	return identity.PairingCode(exporter, initiatorID, responderID), nil
}

// StartPairing begins verifying the identity of a reachable peer. Both
// devices show a code; the peer becomes trusted only after both users confirm
// that the codes match.
func (n *Node) StartPairing(peerID string) (string, error) {
	p, ok := n.Peer(peerID)
	if !ok {
		return "", errors.New("that device is no longer nearby")
	}
	if !p.Reachable {
		return "", fmt.Errorf("%s isn't reachable right now", p.Name)
	}
	n.pairsMu.Lock()
	for _, s := range n.pairs {
		if s.peerID == peerID {
			n.pairsMu.Unlock()
			return "", errors.New("pairing with this device is already in progress")
		}
	}
	n.pairsMu.Unlock()
	addr, ok := n.peerDialTarget(peerID)
	if !ok {
		return "", fmt.Errorf("%s isn't directly reachable right now", p.Name)
	}
	ctx, cancel := context.WithTimeout(n.ctx, 6*time.Second)
	defer cancel()
	conn, derr := n.dialPeer(ctx, addr, peerID, 6*time.Second)
	if derr != nil {
		return "", fmt.Errorf("couldn't connect to %s (%s)", p.Name, describeDialError(derr))
	}
	code, cerr := derivePairingCode(conn, n.id.DeviceID, peerID)
	if cerr != nil {
		_ = conn.Close()
		return "", fmt.Errorf("couldn't derive a pairing code: %v", cerr)
	}
	sid, serr := newSessionID()
	if serr != nil {
		_ = conn.Close()
		return "", serr
	}
	sess := &pairSession{
		n:            n,
		id:           sid,
		conn:         conn,
		peerID:       peerID,
		peerName:     p.Name,
		peerPlatform: conn.hello.Platform,
		peerPub:      conn.peerPub,
		role:         "initiator",
		direction:    "outgoing",
		code:         code,
	}
	n.pairsMu.Lock()
	n.pairs[sid] = sess
	n.pairsMu.Unlock()
	n.trackConn(conn.tlsConn)

	begin := proto.NewControl(proto.TypePairBegin)
	begin.SessionID = sid
	if err := sendControl(conn, begin); err != nil {
		sess.failLocal("error", "Connection lost while starting pairing")
		return "", errors.New("connection lost while starting pairing")
	}
	n.emit(Event{Type: EventPairPrompt, Data: PairPrompt{
		SessionID:    sid,
		PeerID:       peerID,
		PeerName:     p.Name,
		PeerShortID:  identity.FormatShortID(peerID),
		PeerPlatform: conn.hello.Platform,
		Code:         code,
		Direction:    "outgoing",
	}})
	if !n.spawn(sess.initiatorReadLoop) {
		sess.failLocal("cancelled", "DragZone is closing")
		return "", errNodeClosed
	}
	return sid, nil
}

func (s *pairSession) initiatorReadLoop() {
	defer s.n.untrackConn(s.conn.tlsConn)
	defer s.conn.Close()
	for {
		ctrl, err := readControlFrame(s.conn, pairSessionTimeout)
		if err != nil {
			s.onConnClosed()
			return
		}
		switch ctrl.T {
		case proto.TypePing:
			replyPong(s.conn, ctrl.Nonce)
			continue
		case proto.TypePairOK, proto.TypePairCancel, proto.TypePairResult:
			if s.onControl(ctrl) {
				return
			}
		case proto.TypePairBegin:
			s.failWithNotify("error", "Protocol error during pairing")
			return
		default:
			s.failWithNotify("error", "Protocol error during pairing")
			return
		}
	}
}

// handlePairLocked routes pairing frames on a server connection. sc.mu is
// held by the caller.
func (sc *serverConn) handlePairLocked(ctrl *proto.Control) bool {
	n := sc.n
	if ctrl.T == proto.TypePairBegin {
		if sc.pair != nil || sc.active != nil || sc.pending != nil {
			sendErrorFrame(sc.c, proto.ErrCodeBadMessage, "pairing isn't allowed on this connection")
			return false
		}
		code, err := derivePairingCode(sc.c, sc.c.peerID, n.id.DeviceID)
		if err != nil {
			sendErrorFrame(sc.c, proto.ErrCodeInternal, "cannot derive pairing code")
			return false
		}
		sid := ctrl.SessionID
		n.pairsMu.Lock()
		_, exists := n.pairs[sid]
		n.pairsMu.Unlock()
		if exists {
			rej := proto.NewControl(proto.TypePairResult)
			rej.Approved = false
			rej.Reason = "error"
			_ = sendControl(sc.c, rej)
			return false
		}
		sess := &pairSession{
			n:            n,
			id:           sid,
			conn:         sc.c,
			peerID:       sc.c.peerID,
			peerName:     sc.c.hello.Name,
			peerPlatform: sc.c.hello.Platform,
			peerPub:      sc.c.peerPub,
			role:         "responder",
			direction:    "incoming",
			code:         code,
		}
		sc.pair = sess
		n.pairsMu.Lock()
		n.pairs[sid] = sess
		n.pairsMu.Unlock()
		n.emit(Event{Type: EventPairPrompt, Data: PairPrompt{
			SessionID:    sid,
			PeerID:       sess.peerID,
			PeerName:     sess.peerName,
			PeerShortID:  identity.FormatShortID(sess.peerID),
			PeerPlatform: sess.peerPlatform,
			Code:         code,
			Direction:    "incoming",
		}})
		return true
	}
	if sc.pair == nil {
		sendErrorFrame(sc.c, proto.ErrCodeBadMessage, "no pairing session on this connection")
		return false
	}
	sc.pair.onControl(ctrl)
	return true
}

// onControl processes a pairing message. It returns true if the session is
// finished and the read loop should stop.
func (s *pairSession) onControl(ctrl *proto.Control) bool {
	switch ctrl.T {
	case proto.TypePairOK:
		if normalizePairCode(ctrl.Code) != normalizePairCode(s.code) {
			s.failWithNotify("code_mismatch", "The security codes didn't match — pairing was cancelled")
			return true
		}
		s.mu.Lock()
		if s.finished {
			s.mu.Unlock()
			return true
		}
		s.remoteApproved = true
		s.mu.Unlock()
		return s.maybeSucceed()
	case proto.TypePairCancel:
		s.onPeerFailed("declined", s.peerName+" declined pairing")
		return true
	case proto.TypePairResult:
		if ctrl.Approved {
			// The peer already completed pairing (both confirmations were
			// exchanged); if we haven't finished yet we are waiting for its
			// confirmation message, which may arrive before this.
			return s.isFinished()
		}
		s.onPeerFailed(ctrl.Reason, s.peerName+" declined pairing")
		return true
	default:
		s.failWithNotify("error", "Protocol error during pairing")
		return true
	}
}

func (s *pairSession) isFinished() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.finished
}

// RespondPair approves or declines a pairing prompt.
func (n *Node) RespondPair(sessionID string, approve bool) error {
	n.pairsMu.Lock()
	s := n.pairs[sessionID]
	n.pairsMu.Unlock()
	if s == nil {
		return errors.New("this pairing request is no longer active")
	}
	s.mu.Lock()
	if s.finished || s.localApproved {
		s.mu.Unlock()
		return errors.New("this pairing request is no longer active")
	}
	s.mu.Unlock()

	if !approve {
		cancel := proto.NewControl(proto.TypePairCancel)
		cancel.Reason = "declined"
		_ = sendControl(s.conn, cancel)
		s.failLocal("declined", "Pairing was declined")
		return nil
	}
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return nil
	}
	s.localApproved = true
	s.mu.Unlock()

	confirm := proto.NewControl(proto.TypePairOK)
	confirm.Code = s.code
	if err := sendControl(s.conn, confirm); err != nil {
		s.failLocal("error", "Connection lost during pairing")
		return nil
	}
	s.maybeSucceed()
	return nil
}

// maybeSucceed completes pairing when both sides have confirmed.
func (s *pairSession) maybeSucceed() bool {
	s.mu.Lock()
	if s.finished || !s.localApproved || !s.remoteApproved {
		s.mu.Unlock()
		return false
	}
	s.finished = true
	s.mu.Unlock()

	n := s.n
	peerName := strings.TrimSpace(s.peerName)
	if peerName == "" {
		peerName = "Device " + identity.FormatShortID(s.peerID)
	}
	if _, err := n.store.Trust(s.peerID, peerName, s.peerPub); err != nil {
		res := proto.NewControl(proto.TypePairResult)
		res.Approved = false
		res.Reason = "error"
		_ = sendControl(s.conn, res)
		n.removePair(s.id, s)
		_ = s.conn.Close()
		n.emit(Event{Type: EventPairClosed, Data: PairResult{SessionID: s.id, PeerID: s.peerID, PeerName: peerName, OK: false, Message: "Couldn't save the trusted device: " + err.Error()}})
		return true
	}
	res := proto.NewControl(proto.TypePairResult)
	res.Approved = true
	_ = sendControl(s.conn, res)
	n.removePair(s.id, s)
	n.onPeerTrustChanged()
	n.emit(Event{Type: EventPairClosed, Data: PairResult{SessionID: s.id, PeerID: s.peerID, PeerName: peerName, OK: true, Message: peerName + " is now verified."}})
	_ = s.conn.Close()
	return true
}

// failWithNotify tells the peer pairing failed, then tears the session down.
func (s *pairSession) failWithNotify(reason, message string) {
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return
	}
	s.finished = true
	s.mu.Unlock()
	cancel := proto.NewControl(proto.TypePairCancel)
	cancel.Reason = sanitizePairReason(reason)
	_ = sendControl(s.conn, cancel)
	s.n.removePair(s.id, s)
	_ = s.conn.Close()
	s.n.emit(Event{Type: EventPairClosed, Data: PairResult{SessionID: s.id, PeerID: s.peerID, PeerName: s.peerName, OK: false, Message: message}})
}

// onPeerFailed tears down after receiving a failure from the peer.
func (s *pairSession) onPeerFailed(reason, message string) {
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return
	}
	s.finished = true
	s.mu.Unlock()
	s.n.removePair(s.id, s)
	_ = s.conn.Close()
	s.n.emit(Event{Type: EventPairClosed, Data: PairResult{SessionID: s.id, PeerID: s.peerID, PeerName: s.peerName, OK: false, Message: message}})
}

// failLocal ends the session locally without notifying the peer (used when
// the user declines or the connection is already gone).
func (s *pairSession) failLocal(reason, message string) {
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return
	}
	s.finished = true
	s.mu.Unlock()
	s.n.removePair(s.id, s)
	_ = s.conn.Close()
	s.n.emit(Event{Type: EventPairClosed, Data: PairResult{SessionID: s.id, PeerID: s.peerID, PeerName: s.peerName, OK: false, Message: message}})
}

func (s *pairSession) onConnClosed() {
	s.mu.Lock()
	finished := s.finished
	s.mu.Unlock()
	if finished {
		return
	}
	s.failLocal("error", "Connection lost during pairing")
}

func sanitizePairReason(reason string) string {
	switch reason {
	case "declined", "timeout", "cancelled", "error", "code_mismatch":
		return reason
	}
	return "error"
}

func (n *Node) removePair(id string, s *pairSession) {
	n.pairsMu.Lock()
	if cur := n.pairs[id]; cur == s {
		delete(n.pairs, id)
	}
	n.pairsMu.Unlock()
}

// PairPrompts returns pairing sessions waiting for the local user's decision.
func (n *Node) PairPrompts() []PairPrompt {
	n.pairsMu.Lock()
	sessions := make([]*pairSession, 0, len(n.pairs))
	for _, s := range n.pairs {
		sessions = append(sessions, s)
	}
	n.pairsMu.Unlock()
	out := make([]PairPrompt, 0, len(sessions))
	for _, s := range sessions {
		s.mu.Lock()
		if s.finished || s.localApproved {
			s.mu.Unlock()
			continue
		}
		code, direction := s.code, s.direction
		s.mu.Unlock()
		out = append(out, PairPrompt{
			SessionID:    s.id,
			PeerID:       s.peerID,
			PeerName:     s.peerName,
			PeerShortID:  identity.FormatShortID(s.peerID),
			PeerPlatform: s.peerPlatform,
			Code:         code,
			Direction:    direction,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SessionID < out[j].SessionID })
	return out
}
