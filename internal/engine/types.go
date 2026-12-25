// Package engine implements DragZone's peer-to-peer transfer engine:
// discovery integration, peer reachability and trust, the authenticated
// connection layer, transfer state machines (send and receive with resume),
// pairing, and an event stream consumed by the UI or CLI.
package engine

import (
	"time"

	"dragzone/internal/config"
	"dragzone/internal/discovery"
)

// Event types emitted to subscribers (OnEvent callback).
const (
	EventPeers          = "peers"           // data: []Peer
	EventTransfer       = "transfer"        // data: Transfer
	EventOffer          = "offer"           // data: OfferView (incoming offer needs a decision)
	EventOfferClose     = "offer_closed"    // data: OfferClosed
	EventPairPrompt     = "pair_prompt"     // data: PairPrompt
	EventPairClosed     = "pair_closed"     // data: PairResult
	EventStatus         = "status"          // data: Status
	EventConfig         = "config"          // data: config.Config
	EventTrusted        = "trusted"         // data: []config.TrustedPeer
	EventHistoryCleared = "history_cleared" // data: nil (finished transfers removed)
)

// Transfer states.
const (
	StateQueued       = "queued"
	StatePreparing    = "preparing"
	StateWaiting      = "waiting"
	StateIncoming     = "incoming" // received offer waiting for the user's decision
	StateTransferring = "transferring"
	StateVerifying    = "verifying"
	StateInterrupted  = "interrupted"
	StateDone         = "done"
	StateFailed       = "failed"
	StateCancelled    = "cancelled"
	StateRejected     = "rejected"
)

// IsTerminalState reports whether a transfer state is final.
func IsTerminalState(s string) bool {
	switch s {
	case StateDone, StateFailed, StateCancelled, StateRejected:
		return true
	}
	return false
}

// Peer connection/trust states exposed to the UI.
const (
	PeerStateReady       = "ready"       // reachable + trusted
	PeerStateUnverified  = "unverified"  // reachable, not paired
	PeerStateChecking    = "checking"    // discovered, first probe pending
	PeerStateUnreachable = "unreachable" // discovered or manual, but TCP/TLS probe failed
)

// MaxHistory is the number of session transfers retained for the UI.
const MaxHistory = 200

// Event is an engine notification.
type Event struct {
	Type string
	Data any
}

// DeviceInfo describes the local device identity.
type DeviceInfo struct {
	ID         string `json:"id"`
	ShortID    string `json:"short_id"`
	Name       string `json:"name"`
	Platform   string `json:"platform"`
	AppVersion string `json:"app_version"`
}

// Peer is a discovered or manually added device.
type Peer struct {
	ID          string    `json:"id"`
	ShortID     string    `json:"short_id"`
	Name        string    `json:"name"`
	Platform    string    `json:"platform"`
	Version     string    `json:"version"`
	Address     string    `json:"address"`
	Sources     []string  `json:"sources"`
	Manual      bool      `json:"manual"`
	Discovered  bool      `json:"discovered"`
	Reachable   bool      `json:"reachable"`
	Trusted     bool      `json:"trusted"`
	TrustedName string    `json:"trusted_name,omitempty"`
	State       string    `json:"state"`
	LatencyMs   int64     `json:"latency_ms"`
	LastSeen    time.Time `json:"last_seen"`
	LastError   string    `json:"last_error,omitempty"`
	Dialable    bool      `json:"dialable"`
}

// Transfer is one send or receive operation (active or historical).
type Transfer struct {
	ID          string     `json:"id"`
	Direction   string     `json:"direction"` // "send" | "receive"
	PeerID      string     `json:"peer_id"`
	PeerName    string     `json:"peer_name"`
	PeerTrusted bool       `json:"peer_trusted"`
	FileName    string     `json:"file_name"`
	SavedName   string     `json:"saved_name,omitempty"`
	SavedPath   string     `json:"saved_path,omitempty"`
	Size        int64      `json:"size"`
	Bytes       int64      `json:"bytes"`
	State       string     `json:"state"`
	Detail      string     `json:"detail,omitempty"`
	SHA256      string     `json:"sha256,omitempty"`
	SpeedBPS    float64    `json:"speed_bps"`
	ETASeconds  float64    `json:"eta_seconds"`
	Attempt     int        `json:"attempt"`
	Resumable   bool       `json:"resumable"`
	ErrorCode   string     `json:"error_code,omitempty"`
	StartedAt   time.Time  `json:"started_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
}

// OfferView is an incoming transfer request awaiting the user's decision.
type OfferView struct {
	TransferID   string    `json:"transfer_id"`
	PeerID       string    `json:"peer_id"`
	PeerName     string    `json:"peer_name"`
	PeerShortID  string    `json:"peer_short_id"`
	PeerPlatform string    `json:"peer_platform"`
	PeerTrusted  bool      `json:"peer_trusted"`
	FileName     string    `json:"file_name"`
	SafeName     string    `json:"safe_name"`
	Size         int64     `json:"size"`
	Resuming     bool      `json:"resuming"`
	ResumeFrom   int64     `json:"resume_from"`
	SavedTo      string    `json:"saved_to"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// OfferClosed tells subscribers that a pending offer is no longer awaiting a decision.
type OfferClosed struct {
	TransferID string `json:"transfer_id"`
	Reason     string `json:"reason"` // accepted | declined | timeout | cancelled | sender_disconnected
}

// PairPrompt asks the user to compare a pairing code on both devices.
type PairPrompt struct {
	SessionID    string `json:"session_id"`
	PeerID       string `json:"peer_id"`
	PeerName     string `json:"peer_name"`
	PeerShortID  string `json:"peer_short_id"`
	PeerPlatform string `json:"peer_platform"`
	Code         string `json:"code"`
	Direction    string `json:"direction"` // "outgoing" | "incoming"
}

// PairResult reports the outcome of a pairing session.
type PairResult struct {
	SessionID string `json:"session_id"`
	PeerID    string `json:"peer_id"`
	PeerName  string `json:"peer_name"`
	OK        bool   `json:"ok"`
	Message   string `json:"message,omitempty"`
}

// Status describes the local node's network and storage configuration.
type Status struct {
	Listening      bool             `json:"listening"`
	Port           int              `json:"port"`
	RequestedPort  int              `json:"requested_port"`
	PortFallback   bool             `json:"port_fallback"`
	Addresses      []string         `json:"addresses"`
	PrimaryAddress string           `json:"primary_address"`
	Discovery      discovery.Status `json:"discovery"`
	DownloadDir    string           `json:"download_dir"`
	PartialDir     string           `json:"partial_dir"`
	ConfigDir      string           `json:"config_dir"`
}

// State is a full snapshot for initial rendering or reconnection.
type State struct {
	Device      DeviceInfo           `json:"device"`
	Status      Status               `json:"status"`
	Config      config.Config        `json:"config"`
	Peers       []Peer               `json:"peers"`
	Transfers   []Transfer           `json:"transfers"`
	Offers      []OfferView          `json:"offers"`
	PairPrompts []PairPrompt         `json:"pair_prompts"`
	Trusted     []config.TrustedPeer `json:"trusted"`
}

// IncomingOffer wraps the latest pending offer for compact event delivery.
// (OfferView itself is small; kept as a named type for clarity in the UI.)
type IncomingOffer = OfferView
