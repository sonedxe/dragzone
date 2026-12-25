package engine

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"dragzone/internal/identity"
	"dragzone/internal/proto"
)

var (
	errIdentityMismatch = errors.New("peer identity mismatch")
	errHandshakeFailed  = errors.New("tls handshake failed")
	errProtocolMismatch = errors.New("protocol mismatch")
	errBadFrame         = errors.New("unexpected frame")
)

const (
	tlsHandshakeTimeout = 10 * time.Second
)

// HelloInfo is the validated hello received from a peer.
type HelloInfo struct {
	DeviceID   string
	Name       string
	Platform   string
	AppVersion string
	Features   []string
}

// Conn is an authenticated DragZone connection: TLS 1.3 with mutual
// self-signed Ed25519 certificates, negotiated ALPN, and exchanged hellos.
type Conn struct {
	tlsConn    *tls.Conn
	w          *proto.Writer
	hello      HelloInfo
	peerID     string
	peerPub    ed25519.PublicKey
	remoteAddr string
}

// Close closes the connection.
func (c *Conn) Close() error { return c.tlsConn.Close() }

// GracefulClose sends a TLS close_notify on the write side, then briefly
// drains inbound bytes before closing. Closing a socket that still has unread
// inbound data makes TCP emit RST, which can discard the final control frame
// we just sent (for example a cancel or complete message). Draining avoids
// that race so the peer reliably observes the last frame before EOF.
func (c *Conn) GracefulClose(linger time.Duration) {
	_ = c.tlsConn.CloseWrite()
	_ = c.tlsConn.SetReadDeadline(time.Now().Add(linger))
	_, _ = io.Copy(io.Discard, c.tlsConn)
	_ = c.tlsConn.Close()
}

// SetReadDeadline sets the read deadline on the underlying TLS connection.
func (c *Conn) SetReadDeadline(t time.Time) error { return c.tlsConn.SetReadDeadline(t) }

// SetWriteDeadline sets the write deadline on the underlying TLS connection.
func (c *Conn) SetWriteDeadline(t time.Time) error { return c.tlsConn.SetWriteDeadline(t) }

// WriteControl writes a control frame.
func (c *Conn) WriteControl(ctrl *proto.Control) error { return c.w.WriteControl(ctrl) }

// WriteData writes a data frame.
func (c *Conn) WriteData(id [16]byte, offset int64, data []byte) error {
	return c.w.WriteData(id, offset, data)
}

// ReadFrame reads one frame with an optional idle deadline (zero clears it).
func (c *Conn) ReadFrame(idle time.Duration) (byte, []byte, error) {
	if idle > 0 {
		_ = c.tlsConn.SetReadDeadline(time.Now().Add(idle))
	}
	return proto.ReadFrame(c.tlsConn)
}

// ConnectionState returns the TLS connection state (used for pairing codes).
func (c *Conn) ConnectionState() tls.ConnectionState { return c.tlsConn.ConnectionState() }

// closeWithReset closes the TLS connection; it exists so callers do not need
// the raw type.
func (c *Conn) rawConn() net.Conn { return c.tlsConn.NetConn() }

func (n *Node) helloControl() *proto.Control {
	cfg := n.store.Config()
	c := proto.NewControl(proto.TypeHello)
	c.DeviceID = n.id.DeviceID
	c.Name = cfg.DeviceName
	c.Platform = n.platform
	c.AppVersion = n.version
	c.Features = []string{proto.FeatureResume, proto.FeaturePair}
	return c
}

func classifyTLS(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, errIdentityMismatch) || errors.Is(err, errProtocolMismatch) {
		return err
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return err
	}
	return fmt.Errorf("%w: %v", errHandshakeFailed, err)
}

// finishConn completes the DragZone handshake on an established TLS
// connection: checks ALPN, extracts the authenticated device ID, exchanges
// hello messages and verifies that the hello device ID matches the
// certificate. The deadline parameter bounds the hello exchange.
func (n *Node) finishConn(tlsConn *tls.Conn, remoteAddr, expectID string, deadline time.Time) (*Conn, error) {
	state := tlsConn.ConnectionState()
	if state.NegotiatedProtocol != proto.ALPN {
		return nil, fmt.Errorf("%w: negotiated ALPN %q", errProtocolMismatch, state.NegotiatedProtocol)
	}
	if len(state.PeerCertificates) != 1 {
		return nil, fmt.Errorf("%w: missing peer certificate", errHandshakeFailed)
	}
	peerID, peerPub, err := identity.ParsePeerCertificate([][]byte{state.PeerCertificates[0].Raw})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errHandshakeFailed, err)
	}
	if expectID != "" && peerID != expectID {
		return nil, fmt.Errorf("%w: address belongs to %s, expected %s", errIdentityMismatch, peerID, expectID)
	}

	_ = tlsConn.SetWriteDeadline(deadline)
	w := proto.NewWriter(tlsConn)
	if err := w.WriteControl(n.helloControl()); err != nil {
		return nil, fmt.Errorf("%w: send hello: %v", errHandshakeFailed, err)
	}
	_ = tlsConn.SetReadDeadline(deadline)
	typ, payload, err := proto.ReadFrame(tlsConn)
	if err != nil {
		return nil, fmt.Errorf("%w: read hello: %v", errHandshakeFailed, err)
	}
	if typ != proto.FrameControl {
		return nil, fmt.Errorf("%w: expected hello control frame", errHandshakeFailed)
	}
	ctrl, err := proto.DecodeControl(payload)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errHandshakeFailed, err)
	}
	if ctrl.T != proto.TypeHello {
		return nil, fmt.Errorf("%w: expected hello, got %s", errHandshakeFailed, ctrl.T)
	}
	if ctrl.DeviceID != peerID {
		return nil, fmt.Errorf("%w: hello device id does not match certificate", errIdentityMismatch)
	}
	_ = tlsConn.SetDeadline(time.Time{})
	c := &Conn{
		tlsConn: tlsConn,
		w:       w,
		peerID:  peerID,
		peerPub: peerPub,
		hello: HelloInfo{
			DeviceID:   ctrl.DeviceID,
			Name:       ctrl.Name,
			Platform:   ctrl.Platform,
			AppVersion: ctrl.AppVersion,
			Features:   ctrl.Features,
		},
		remoteAddr: remoteAddr,
	}
	return c, nil
}

// dialPeer opens a TCP connection to address, performs the authenticated
// DragZone handshake, and returns the ready connection. If expectID is not
// empty, the peer's certificate must authenticate that device ID.
func (n *Node) dialPeer(ctx context.Context, address, expectID string, timeout time.Duration) (*Conn, error) {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	d := net.Dialer{Timeout: timeout, KeepAlive: 15 * time.Second}
	raw, err := d.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(timeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = raw.SetDeadline(deadline)

	tlsConn := tls.Client(raw, n.id.ClientTLSConfig())
	hctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if err := tlsConn.HandshakeContext(hctx); err != nil {
		_ = raw.Close()
		if isTimeoutErr(err) || errors.Is(err, context.DeadlineExceeded) {
			return nil, timeoutError{err: err}
		}
		return nil, classifyTLS(err)
	}
	c, err := n.finishConn(tlsConn, raw.RemoteAddr().String(), expectID, deadline)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	return c, nil
}

// acceptConn performs the server side of the authenticated DragZone handshake.
func (n *Node) acceptConn(raw net.Conn) (*Conn, error) {
	deadline := time.Now().Add(tlsHandshakeTimeout)
	_ = raw.SetDeadline(deadline)
	tlsConn := tls.Server(raw, n.id.ServerTLSConfig())
	ctx, cancel := context.WithDeadline(n.ctx, deadline)
	defer cancel()
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		if isTimeoutErr(err) || errors.Is(err, context.DeadlineExceeded) {
			return nil, timeoutError{err: err}
		}
		return nil, classifyTLS(err)
	}
	c, err := n.finishConn(tlsConn, raw.RemoteAddr().String(), "", deadline)
	if err != nil {
		return nil, err
	}
	return c, nil
}

type timeoutError struct{ err error }

func (e timeoutError) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return "i/o timeout"
}
func (e timeoutError) Timeout() bool   { return true }
func (e timeoutError) Temporary() bool { return true }
func (e timeoutError) Unwrap() error   { return e.err }

func isTimeoutErr(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// sendControl writes a control message with a short write deadline so a
// stalled peer can never block the caller indefinitely.
func sendControl(c *Conn, ctrl *proto.Control) error {
	_ = c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	return c.WriteControl(ctrl)
}

func sendCancel(c *Conn, transferID, reason, detail string) error {
	ctrl := proto.NewControl(proto.TypeCancel)
	ctrl.TransferID = transferID
	ctrl.Reason = reason
	ctrl.Detail = detail
	return sendControl(c, ctrl)
}

func sendReject(c *Conn, transferID, reason, detail string) error {
	ctrl := proto.NewControl(proto.TypeReject)
	ctrl.TransferID = transferID
	ctrl.Reason = reason
	ctrl.Detail = detail
	return sendControl(c, ctrl)
}

func sendComplete(c *Conn, transferID, savedName string) error {
	ctrl := proto.NewControl(proto.TypeComplete)
	ctrl.TransferID = transferID
	ctrl.SavedName = savedName
	return sendControl(c, ctrl)
}

func sendAck(c *Conn, transferID string, received int64) error {
	ctrl := proto.NewControl(proto.TypeAck)
	ctrl.TransferID = transferID
	ctrl.Received = received
	return sendControl(c, ctrl)
}

func sendErrorFrame(c *Conn, code, detail string) {
	ctrl := proto.NewControl(proto.TypeError)
	ctrl.Code = code
	ctrl.Detail = detail
	_ = sendControl(c, ctrl)
}

// readControlFrame reads and validates a control frame, rejecting data frames.
func readControlFrame(c *Conn, idle time.Duration) (*proto.Control, error) {
	typ, payload, err := c.ReadFrame(idle)
	if err != nil {
		return nil, err
	}
	if typ != proto.FrameControl {
		return nil, fmt.Errorf("%w: expected control frame", errBadFrame)
	}
	ctrl, err := proto.DecodeControl(payload)
	if err != nil {
		return nil, err
	}
	return ctrl, nil
}
