package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"dragzone/internal/proto"
)

const (
	historyFileName = "history.json"
	historyVersion  = 1
)

// historyRecord is the on-disk form of a finished transfer. Only metadata is
// stored (no file contents); the file lives in the app config directory with
// 0600 permissions.
type historyRecord struct {
	ID          string     `json:"id"`
	Direction   string     `json:"direction"`
	PeerID      string     `json:"peer_id"`
	PeerName    string     `json:"peer_name"`
	PeerTrusted bool       `json:"peer_trusted"`
	FileName    string     `json:"file_name"`
	SavedName   string     `json:"saved_name,omitempty"`
	SavedPath   string     `json:"saved_path,omitempty"`
	Size        int64      `json:"size"`
	SHA256      string     `json:"sha256,omitempty"`
	State       string     `json:"state"`
	Detail      string     `json:"detail,omitempty"`
	ErrorCode   string     `json:"error_code,omitempty"`
	Resumable   bool       `json:"resumable,omitempty"`
	StartedAt   time.Time  `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
	// SourcePath is kept only for outgoing transfers so that Retry still works
	// after a restart if the local file is still there. It is never sent to
	// the UI.
	SourcePath string `json:"source_path,omitempty"`
}

type historyFile struct {
	Version int             `json:"version"`
	Entries []historyRecord `json:"entries"`
}

func (n *Node) historyPath() string {
	return filepath.Join(n.store.Dir(), historyFileName)
}

// loadHistory restores finished transfers from the previous session into the
// in-memory store so the Recent list survives restarts. Invalid or duplicate
// entries are skipped; a missing file simply means no history yet.
func (n *Node) loadHistory() {
	data, err := os.ReadFile(n.historyPath())
	if err != nil {
		return
	}
	var hf historyFile
	if err := json.Unmarshal(data, &hf); err != nil || hf.Version != historyVersion {
		return
	}
	entries := hf.Entries
	if len(entries) > MaxHistory {
		entries = entries[len(entries)-MaxHistory:]
	}
	now := time.Now()
	n.xmu.Lock()
	defer n.xmu.Unlock()
	for _, rec := range entries {
		if !validHistoryRecord(&rec) {
			continue
		}
		if _, exists := n.xfers[rec.ID]; exists {
			continue
		}
		ct := rec.CompletedAt
		updated := rec.StartedAt
		if ct != nil && !ct.IsZero() {
			updated = *ct
		} else {
			cp := rec.StartedAt
			ct = &cp
		}
		if rec.StartedAt.IsZero() || rec.StartedAt.After(now.Add(24*time.Hour)) {
			rec.StartedAt = updated
		}
		t := Transfer{
			ID:          rec.ID,
			Direction:   rec.Direction,
			PeerID:      rec.PeerID,
			PeerName:    rec.PeerName,
			PeerTrusted: rec.PeerTrusted,
			FileName:    rec.FileName,
			SavedName:   rec.SavedName,
			SavedPath:   rec.SavedPath,
			Size:        rec.Size,
			Bytes:       0,
			State:       rec.State,
			Detail:      rec.Detail,
			SHA256:      rec.SHA256,
			Attempt:     1,
			Resumable:   rec.Resumable,
			ErrorCode:   rec.ErrorCode,
			StartedAt:   rec.StartedAt,
			UpdatedAt:   updated,
			CompletedAt: ct,
		}
		if rec.State == StateDone {
			t.Bytes = rec.Size
		}
		src := ""
		if rec.Direction == "send" {
			src = rec.SourcePath
		}
		e := &xferEntry{t: t, sourcePath: src, lastBytesAt: updated}
		n.xfers[t.ID] = e
		n.xferOrder = append(n.xferOrder, t.ID)
		// Restored "done" receives are remembered as completed incoming
		// transfers so a sender retrying the same transfer ID gets the
		// idempotent completion reply instead of a duplicate prompt.
		if rec.Direction == "receive" && rec.State == StateDone && rec.SavedName != "" {
			if _, ok := n.inbound[rec.ID]; !ok {
				n.inbound[rec.ID] = &incomingRecord{
					ID:        rec.ID,
					SenderID:  rec.PeerID,
					FileName:  rec.FileName,
					SafeName:  rec.SavedName,
					Size:      rec.Size,
					SHA256:    rec.SHA256,
					State:     "done",
					SavedName: rec.SavedName,
				}
			}
		}
	}
}

func validHistoryRecord(rec *historyRecord) bool {
	if !proto.IsValidTransferID(rec.ID) || !proto.IsValidDeviceID(rec.PeerID) {
		return false
	}
	if rec.Direction != "send" && rec.Direction != "receive" {
		return false
	}
	if !IsTerminalState(rec.State) {
		return false
	}
	if rec.Size < 0 || rec.Size > proto.MaxTransferSize {
		return false
	}
	if rec.FileName == "" || len(rec.FileName) > 512 || !printableText(rec.FileName) {
		return false
	}
	if rec.Detail != "" && len(rec.Detail) > 1024 {
		rec.Detail = rec.Detail[:1024]
	}
	if len(rec.PeerName) > 192 || !printableText(rec.PeerName) {
		rec.PeerName = "Device"
	}
	if rec.SHA256 != "" && !proto.IsValidSHA256(rec.SHA256) {
		rec.SHA256 = ""
	}
	if rec.Direction == "send" {
		rec.SavedPath = ""
	}
	return true
}

func printableText(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// historySnapshotLocked returns the terminal transfers in chronological order
// (oldest first). Caller holds xmu.
func (n *Node) historySnapshotLocked() []historyRecord {
	out := make([]historyRecord, 0, len(n.xferOrder))
	for _, id := range n.xferOrder {
		e := n.xfers[id]
		if e == nil || !IsTerminalState(e.t.State) {
			continue
		}
		t := e.t
		rec := historyRecord{
			ID:          t.ID,
			Direction:   t.Direction,
			PeerID:      t.PeerID,
			PeerName:    t.PeerName,
			PeerTrusted: t.PeerTrusted,
			FileName:    t.FileName,
			SavedName:   t.SavedName,
			SavedPath:   t.SavedPath,
			Size:        t.Size,
			SHA256:      t.SHA256,
			State:       t.State,
			Detail:      t.Detail,
			ErrorCode:   t.ErrorCode,
			Resumable:   t.Resumable,
			StartedAt:   t.StartedAt,
			CompletedAt: t.CompletedAt,
		}
		if t.Direction == "send" {
			rec.SourcePath = e.sourcePath
		}
		out = append(out, rec)
	}
	if len(out) > MaxHistory {
		out = out[len(out)-MaxHistory:]
	}
	return out
}

// persistHistory writes the terminal transfers to <ConfigDir>/history.json
// atomically. Writes are serialized; fsync is skipped because losing the very
// latest history entry on a crash is harmless.
func (n *Node) persistHistory() {
	n.xmu.Lock()
	entries := n.historySnapshotLocked()
	n.xmu.Unlock()

	n.histMu.Lock()
	defer n.histMu.Unlock()
	data, err := json.MarshalIndent(historyFile{Version: historyVersion, Entries: entries}, "", "  ")
	if err != nil {
		return
	}
	_ = atomicWriteFast(n.historyPath(), append(data, '\n'), 0o600)
}

// atomicWriteFast writes path via a temp file in the same directory and an
// atomic rename, without fsync.
func atomicWriteFast(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".hist-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// ClearHistory removes all finished transfers from the session list and from
// the persisted history file. Active or queued transfers are untouched.
func (n *Node) ClearHistory() error {
	n.xmu.Lock()
	kept := make([]string, 0, len(n.xferOrder))
	changed := false
	for _, id := range n.xferOrder {
		e := n.xfers[id]
		if e == nil {
			continue
		}
		if IsTerminalState(e.t.State) {
			delete(n.xfers, id)
			changed = true
			continue
		}
		kept = append(kept, id)
	}
	n.xferOrder = kept
	n.xmu.Unlock()
	// Also forget idempotent-completion records for finished receives.
	n.inboundMu.Lock()
	for id, rec := range n.inbound {
		if rec.State == "done" {
			delete(n.inbound, id)
		}
	}
	n.inboundMu.Unlock()
	n.persistHistory()
	if changed {
		n.emit(Event{Type: EventHistoryCleared})
	}
	return nil
}

// HistoryPath returns the path of the persisted history file (for diagnostics).
func (n *Node) HistoryPath() string { return n.historyPath() }
