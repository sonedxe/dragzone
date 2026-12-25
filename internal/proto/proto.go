// Package proto defines the DragZone wire protocol (DZP/1): length-prefixed
// frames carrying JSON control messages and binary file-data chunks.
//
// Framing (all integers big-endian):
//
//	+--------------------+----------+---------------------------+
//	| Length (uint32)    | Type (1) | Payload (Length bytes)    |
//	+--------------------+----------+---------------------------+
//
// Type 0x01 is a JSON control message (payload <= 64 KiB).
// Type 0x02 is a file-data chunk:
//
//	+-------------------+----------------+---------------------+
//	| Transfer ID (16)  | Offset (uint64)| Data (<= 256 KiB)   |
//	+-------------------+----------------+---------------------+
//
// Frames are carried over a single TLS 1.3 connection (ALPN "dragzone/1")
// with mutual self-signed Ed25519 certificates.
package proto

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"

	"dragzone/internal/fsutil"
)

const (
	// Version is the protocol version carried in every control message.
	Version = 1
	// ALPN is the TLS application-layer protocol negotiation value.
	ALPN = "dragzone/1"

	// FrameControl carries a JSON control message.
	FrameControl byte = 0x01
	// FrameData carries a binary file chunk.
	FrameData byte = 0x02

	// HeaderSize is the frame header: 4-byte length + 1-byte type.
	HeaderSize = 5
	// DataHeaderSize is the data frame payload header: 16-byte ID + 8-byte offset.
	DataHeaderSize = 16 + 8
	// MaxControlSize bounds control frames.
	MaxControlSize = 64 << 10
	// ChunkSize is the maximum file payload per data frame.
	ChunkSize = 256 << 10
	// MaxDataSize bounds a data frame payload.
	MaxDataSize = DataHeaderSize + ChunkSize

	// WindowSize is the maximum number of unacknowledged bytes in flight.
	WindowSize = 16 << 20
	// AckInterval is how many received bytes trigger a progress acknowledgment.
	AckInterval = 1 << 20
	// MaxTransferSize is the largest file the protocol accepts (1 TiB).
	MaxTransferSize = 1 << 40
	// MaxPendingOffers bounds incoming offers waiting for a user decision.
	MaxPendingOffers = 8
	// MaxActiveIncoming bounds concurrent accepted incoming transfers.
	MaxActiveIncoming = 2
)

// Control message types.
const (
	TypeHello      = "hello"
	TypeOffer      = "offer"
	TypeAccept     = "accept"
	TypeReject     = "reject"
	TypeAck        = "ack"
	TypeEnd        = "end"
	TypeComplete   = "complete"
	TypeCancel     = "cancel"
	TypeError      = "error"
	TypePing       = "ping"
	TypePong       = "pong"
	TypePairBegin  = "pair_begin"
	TypePairOK     = "pair_confirm"
	TypePairCancel = "pair_cancel"
	TypePairResult = "pair_result"
)

// Reject reasons.
const (
	RejectDeclined  = "declined"
	RejectTimeout   = "timeout"
	RejectBusy      = "busy"
	RejectTooLarge  = "too_large"
	RejectDisabled  = "disabled"
	RejectCancelled = "cancelled"
	RejectDuplicate = "duplicate"
	RejectInvalid   = "invalid"
	RejectError     = "error"
)

// Cancel reasons.
const (
	CancelUser           = "user"
	CancelTimeout        = "timeout"
	CancelWriteFailed    = "write_failed"
	CancelIntegrity      = "integrity_failed"
	CancelProtocolError  = "protocol_error"
	CancelSenderError    = "sender_error"
	CancelReceiverError  = "receiver_error"
	CancelShutdown       = "shutdown"
	CancelFileChanged    = "file_changed"
	CancelStorageFailure = "storage_failure"
)

// Error codes.
const (
	ErrCodeVersionUnsupported = "version_unsupported"
	ErrCodeBadMessage         = "bad_message"
	ErrCodeTooLarge           = "too_large"
	ErrCodeUnexpectedFrame    = "unexpected_frame"
	ErrCodeInternal           = "internal"
	ErrCodeIdentityMismatch   = "identity_mismatch"
	ErrCodeTimeout            = "timeout"
)

// Feature tokens advertised in the hello message.
const (
	FeatureResume = "resume-v1"
	FeaturePair   = "pair-v1"
)

// ErrUnsupportedVersion is returned when a peer speaks a newer protocol.
var ErrUnsupportedVersion = errors.New("proto: unsupported protocol version")

// Control is the JSON body of control frames. Fields are shared across
// message types; Validate enforces the per-type requirements.
type Control struct {
	V int    `json:"v"`
	T string `json:"type"`

	// hello
	DeviceID   string   `json:"device_id,omitempty"`
	Name       string   `json:"name,omitempty"`
	Platform   string   `json:"platform,omitempty"`
	AppVersion string   `json:"app_version,omitempty"`
	Features   []string `json:"features,omitempty"`

	// offer / accept / reject / ack / end / complete / cancel
	TransferID string `json:"transfer_id,omitempty"`
	FileName   string `json:"file_name,omitempty"`
	Size       int64  `json:"size,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
	Offset     int64  `json:"offset,omitempty"`
	Received   int64  `json:"received,omitempty"`
	SavedName  string `json:"saved_name,omitempty"`

	// reject / cancel / error / pair_*
	Reason string `json:"reason,omitempty"`
	Detail string `json:"detail,omitempty"`
	// Code is used for error codes and pairing codes.
	Code string `json:"code,omitempty"`

	// ping / pong
	Nonce string `json:"nonce,omitempty"`

	// pair_begin carries the initiator's session ID so both sides share it.
	SessionID string `json:"session_id,omitempty"`

	// pair_result
	Approved bool `json:"approved,omitempty"`
}

// NewControl returns a Control with the protocol version set.
func NewControl(typ string) *Control {
	return &Control{V: Version, T: typ}
}

var validTypes = map[string]bool{
	TypeHello: true, TypeOffer: true, TypeAccept: true, TypeReject: true,
	TypeAck: true, TypeEnd: true, TypeComplete: true, TypeCancel: true,
	TypeError: true, TypePing: true, TypePong: true,
	TypePairBegin: true, TypePairOK: true, TypePairCancel: true, TypePairResult: true,
}

var rejectReasons = map[string]bool{
	RejectDeclined: true, RejectTimeout: true, RejectBusy: true, RejectTooLarge: true,
	RejectDisabled: true, RejectCancelled: true, RejectDuplicate: true, RejectInvalid: true, RejectError: true,
}

var cancelReasons = map[string]bool{
	CancelUser: true, CancelTimeout: true, CancelWriteFailed: true, CancelIntegrity: true,
	CancelProtocolError: true, CancelSenderError: true, CancelReceiverError: true,
	CancelShutdown: true, CancelFileChanged: true, CancelStorageFailure: true,
}

var pairReasons = map[string]bool{
	"declined": true, "timeout": true, "cancelled": true, "error": true, "code_mismatch": true,
}

var errorCodes = map[string]bool{
	ErrCodeVersionUnsupported: true, ErrCodeBadMessage: true, ErrCodeTooLarge: true,
	ErrCodeUnexpectedFrame: true, ErrCodeInternal: true, ErrCodeIdentityMismatch: true,
	ErrCodeTimeout: true,
}

// IsValidTransferID reports whether s is a 32-char lowercase hex transfer ID.
func IsValidTransferID(s string) bool {
	return isLowerHex(s, 32)
}

// IsValidSHA256 reports whether s is a 64-char lowercase hex SHA-256 digest.
func IsValidSHA256(s string) bool {
	return isLowerHex(s, 64)
}

// IsValidDeviceID reports whether s is a 32-char lowercase hex device ID.
func IsValidDeviceID(s string) bool {
	return isLowerHex(s, 32)
}

// IsValidSessionID reports whether s is a 32-char lowercase hex pairing session ID.
func IsValidSessionID(s string) bool {
	return isLowerHex(s, 32)
}

func isLowerHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isPrintableSingleLine(s string, maxBytes int) bool {
	if len(s) > maxBytes {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func validPairCode(code string) bool {
	clean := strings.ReplaceAll(code, " ", "")
	if len(clean) != 6 {
		return false
	}
	for i := 0; i < len(clean); i++ {
		if clean[i] < '0' || clean[i] > '9' {
			return false
		}
	}
	return true
}

func (c *Control) errf(format string, args ...any) error {
	return fmt.Errorf("proto: invalid %q message: "+format, append([]any{c.T}, args...)...)
}

// Validate checks a control message for structural and range validity.
// It returns an error wrapping ErrUnsupportedVersion when the peer speaks a
// different protocol version.
func (c *Control) Validate() error {
	if c.V != Version {
		return fmt.Errorf("%w: peer protocol version %d, supported %d", ErrUnsupportedVersion, c.V, Version)
	}
	if !validTypes[c.T] {
		return fmt.Errorf("proto: unknown control message type %q", c.T)
	}
	switch c.T {
	case TypeHello:
		if !IsValidDeviceID(c.DeviceID) {
			return c.errf("bad device_id")
		}
		if strings.TrimSpace(c.Name) == "" || !isPrintableSingleLine(c.Name, 192) {
			return c.errf("bad name")
		}
		if c.Platform != "" && (len(c.Platform) > 16 || !isPrintableSingleLine(c.Platform, 16)) {
			return c.errf("bad platform")
		}
		if !isPrintableSingleLine(c.AppVersion, 32) {
			return c.errf("bad app_version")
		}
		if len(c.Features) > 16 {
			return c.errf("too many features")
		}
		for _, f := range c.Features {
			if f == "" || len(f) > 32 || !isPrintableSingleLine(f, 32) {
				return c.errf("bad feature")
			}
		}
	case TypeOffer:
		if !IsValidTransferID(c.TransferID) {
			return c.errf("bad transfer_id")
		}
		if err := fsutil.ValidateOfferName(c.FileName); err != nil {
			return c.errf("%v", err)
		}
		if c.Size < 0 || c.Size > MaxTransferSize {
			return c.errf("size out of range")
		}
		if !IsValidSHA256(c.SHA256) {
			return c.errf("bad sha256")
		}
	case TypeAccept:
		if !IsValidTransferID(c.TransferID) {
			return c.errf("bad transfer_id")
		}
		if c.Offset < 0 || c.Offset > MaxTransferSize {
			return c.errf("offset out of range")
		}
	case TypeReject:
		if !IsValidTransferID(c.TransferID) {
			return c.errf("bad transfer_id")
		}
		if !rejectReasons[c.Reason] {
			return c.errf("bad reason")
		}
		if !isPrintableSingleLine(c.Detail, 256) {
			return c.errf("bad detail")
		}
	case TypeAck:
		if !IsValidTransferID(c.TransferID) {
			return c.errf("bad transfer_id")
		}
		if c.Received < 0 || c.Received > MaxTransferSize {
			return c.errf("received out of range")
		}
	case TypeEnd:
		if !IsValidTransferID(c.TransferID) {
			return c.errf("bad transfer_id")
		}
		if c.Size < 0 || c.Size > MaxTransferSize {
			return c.errf("size out of range")
		}
		if !IsValidSHA256(c.SHA256) {
			return c.errf("bad sha256")
		}
	case TypeComplete:
		if !IsValidTransferID(c.TransferID) {
			return c.errf("bad transfer_id")
		}
		if c.SavedName == "" || len(c.SavedName) > 300 || !isPrintableSingleLine(c.SavedName, 300) ||
			strings.ContainsAny(c.SavedName, "/\\") || c.SavedName == "." || c.SavedName == ".." {
			return c.errf("bad saved_name")
		}
	case TypeCancel:
		if !IsValidTransferID(c.TransferID) {
			return c.errf("bad transfer_id")
		}
		if !cancelReasons[c.Reason] {
			return c.errf("bad reason")
		}
		if !isPrintableSingleLine(c.Detail, 256) {
			return c.errf("bad detail")
		}
	case TypeError:
		if !errorCodes[c.Code] {
			return c.errf("bad error code")
		}
		if !isPrintableSingleLine(c.Detail, 256) {
			return c.errf("bad detail")
		}
	case TypePing, TypePong:
		if c.Nonce == "" || len(c.Nonce) > 64 || !isPrintableSingleLine(c.Nonce, 64) {
			return c.errf("bad nonce")
		}
	case TypePairBegin:
		if !IsValidSessionID(c.SessionID) {
			return c.errf("bad session_id")
		}
	case TypePairOK:
		if !validPairCode(c.Code) {
			return c.errf("bad pairing code")
		}
	case TypePairCancel:
		if !pairReasons[c.Reason] {
			return c.errf("bad reason")
		}
	case TypePairResult:
		if !c.Approved && !pairReasons[c.Reason] {
			return c.errf("bad reason")
		}
	default:
		return fmt.Errorf("proto: unhandled message type %q", c.T)
	}
	return nil
}

// ErrFrameTooLarge is returned when a frame exceeds protocol limits.
var ErrFrameTooLarge = errors.New("proto: frame exceeds size limit")

// ErrUnknownFrame is returned for unknown frame types.
var ErrUnknownFrame = errors.New("proto: unknown frame type")

// ErrEmptyFrame is returned for zero-length frames.
var ErrEmptyFrame = errors.New("proto: empty frame")

// ReadFrame reads one frame from r. It allocates at most MaxDataSize bytes.
func ReadFrame(r io.Reader) (typ byte, payload []byte, err error) {
	var hdr [HeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:4])
	typ = hdr[4]
	if n == 0 {
		return 0, nil, ErrEmptyFrame
	}
	var limit uint32
	switch typ {
	case FrameControl:
		limit = MaxControlSize
	case FrameData:
		limit = MaxDataSize
	default:
		return 0, nil, fmt.Errorf("%w: 0x%02x", ErrUnknownFrame, typ)
	}
	if n > limit {
		return 0, nil, fmt.Errorf("%w: %d > %d", ErrFrameTooLarge, n, limit)
	}
	payload = make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return typ, payload, nil
}

// DecodeControl parses and validates a control frame payload.
func DecodeControl(payload []byte) (*Control, error) {
	if len(payload) > MaxControlSize {
		return nil, ErrFrameTooLarge
	}
	var c Control
	if err := json.Unmarshal(payload, &c); err != nil {
		return nil, fmt.Errorf("proto: decode control: %w", err)
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// EncodeControl encodes a control message to JSON, enforcing size limits.
func EncodeControl(c *Control) ([]byte, error) {
	if c.V == 0 {
		c.V = Version
	}
	b, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}
	if len(b) > MaxControlSize {
		return nil, ErrFrameTooLarge
	}
	return b, nil
}

// Writer serializes frames onto a connection. It is safe for concurrent use
// and reuses a single buffer to avoid per-chunk allocations.
type Writer struct {
	mu  sync.Mutex
	w   io.Writer
	buf []byte
}

// NewWriter creates a frame writer.
func NewWriter(w io.Writer) *Writer {
	return &Writer{w: w, buf: make([]byte, HeaderSize+MaxDataSize)}
}

func (fw *Writer) writeFrame(typ byte, payload []byte) error {
	n := len(payload)
	if n == 0 || n > MaxDataSize {
		return ErrFrameTooLarge
	}
	total := HeaderSize + n
	if total > len(fw.buf) {
		return ErrFrameTooLarge
	}
	buf := fw.buf[:total]
	binary.BigEndian.PutUint32(buf[:4], uint32(n))
	buf[4] = typ
	copy(buf[HeaderSize:], payload)
	fw.mu.Lock()
	defer fw.mu.Unlock()
	_, err := fw.w.Write(buf)
	return err
}

// WriteControl encodes and writes a control message.
func (fw *Writer) WriteControl(c *Control) error {
	if c.V == 0 {
		c.V = Version
	}
	b, err := EncodeControl(c)
	if err != nil {
		return err
	}
	if len(b) > MaxControlSize {
		return ErrFrameTooLarge
	}
	return fw.writeFrame(FrameControl, b)
}

// WriteData writes a file-data frame. len(data) must be in (0, ChunkSize].
func (fw *Writer) WriteData(id [16]byte, offset int64, data []byte) error {
	if len(data) == 0 || len(data) > ChunkSize || offset < 0 {
		return errors.New("proto: invalid data frame arguments")
	}
	total := HeaderSize + DataHeaderSize + len(data)
	if total > len(fw.buf) {
		return ErrFrameTooLarge
	}
	buf := fw.buf[:total]
	binary.BigEndian.PutUint32(buf[:4], uint32(DataHeaderSize+len(data)))
	buf[4] = FrameData
	copy(buf[5:21], id[:])
	binary.BigEndian.PutUint64(buf[21:29], uint64(offset))
	copy(buf[29:], data)
	fw.mu.Lock()
	defer fw.mu.Unlock()
	_, err := fw.w.Write(buf)
	return err
}

// ParseDataFrame decodes a data frame payload.
func ParseDataFrame(payload []byte) (id [16]byte, offset int64, data []byte, err error) {
	if len(payload) <= DataHeaderSize || len(payload) > MaxDataSize {
		return id, 0, nil, errors.New("proto: bad data frame length")
	}
	copy(id[:], payload[:16])
	off := int64(binary.BigEndian.Uint64(payload[16:24]))
	if off < 0 {
		return id, 0, nil, errors.New("proto: negative data offset")
	}
	return id, off, payload[24:], nil
}

// TransferIDBytes converts a valid hex transfer ID to 16 bytes.
func TransferIDBytes(id string) ([16]byte, error) {
	var out [16]byte
	b, err := hex.DecodeString(id)
	if err != nil || len(b) != 16 {
		return out, errors.New("proto: invalid transfer id")
	}
	copy(out[:], b)
	return out, nil
}

// NewTransferID returns a random 128-bit transfer ID as 32 lowercase hex chars.
func NewTransferID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// NewNonce returns a random hex nonce.
func NewNonce() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// IsTimeout reports whether err is a network timeout.
func IsTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
