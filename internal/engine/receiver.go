package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"dragzone/internal/fsutil"
	"dragzone/internal/identity"
	"dragzone/internal/proto"
)

const partialMaxAge = 7 * 24 * time.Hour

// partialMeta is stored next to a .part file to validate resumable transfers.
type partialMeta struct {
	Version    int       `json:"version"`
	TransferID string    `json:"transfer_id"`
	SenderID   string    `json:"sender_id"`
	FileName   string    `json:"file_name"`
	Size       int64     `json:"size"`
	SHA256     string    `json:"sha256"`
	PartFile   string    `json:"part_file"`
	CreatedAt  time.Time `json:"created_at"`
}

type incomingRecord struct {
	ID          string
	SenderID    string
	FileName    string
	SafeName    string
	Size        int64
	SHA256      string
	State       string // pending, receiving, interrupted, expired, done, cancelled, rejected, failed
	SavedName   string
	PartPath    string
	SidecarPath string
	DestDir     string
	ExpiresAt   time.Time
	CreatedAt   time.Time
}

type acceptPlan struct {
	SafeName    string
	DestDir     string
	PartPath    string
	SidecarPath string
	Offset      int64
	Resuming    bool
}

// offerHandle links a pending incoming offer to its connection and plan.
type offerHandle struct {
	transferID string
	sc         *serverConn
	rec        *incomingRecord
	plan       *acceptPlan
	ctrl       *proto.Control
	hello      HelloInfo
	expiresAt  time.Time
}

// writePartialMeta atomically writes resume metadata. It deliberately skips
// fsync: the metadata is only a hint for resuming, and final file integrity is
// always verified against the SHA-256 carried in the protocol.
func writePartialMeta(path string, meta partialMeta) error {
	b, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".meta-*")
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
	if _, err := tmp.Write(append(b, '\n')); err != nil {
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

func readPartialMeta(path string) (partialMeta, error) {
	var m partialMeta
	b, err := os.ReadFile(path)
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, err
	}
	if m.Version != 1 || !proto.IsValidTransferID(m.TransferID) || !proto.IsValidDeviceID(m.SenderID) ||
		!proto.IsValidSHA256(m.SHA256) || m.Size < 0 || m.PartFile == "" || filepath.Base(m.PartFile) != m.PartFile {
		return m, errors.New("invalid partial metadata")
	}
	return m, nil
}

func fileSizeOf(path string) int64 {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return 0
	}
	return st.Size()
}

// findResumablePartial looks for a partial download left by an interrupted
// transfer of the same file (same sender, size, and SHA-256) so a new offer
// can continue where the previous one stopped. Metadata is validated and the
// final full-file hash check still protects against any stale content.
func (n *Node) findResumablePartial(partialDir, senderID string, size int64, sha, excludeID string) (partialMeta, string, bool) {
	entries, err := os.ReadDir(partialDir)
	if err != nil {
		return partialMeta{}, "", false
	}
	// Partials currently owned by active transfers must not be reused.
	inUse := map[string]bool{}
	n.inboundMu.Lock()
	for _, rec := range n.inbound {
		if rec.State == "receiving" || rec.State == "pending" {
			inUse[filepath.Clean(rec.PartPath)] = true
		}
	}
	n.inboundMu.Unlock()

	var bestMeta partialMeta
	var bestPart string
	var bestTime time.Time
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".json") || name == excludeID+".json" {
			continue
		}
		meta, merr := readPartialMeta(filepath.Join(partialDir, name))
		if merr != nil {
			continue
		}
		if meta.SenderID != senderID || meta.Size != size || meta.SHA256 != sha || meta.TransferID == excludeID {
			continue
		}
		part := filepath.Join(partialDir, meta.PartFile)
		if inUse[filepath.Clean(part)] {
			continue
		}
		info, serr := os.Stat(part)
		if serr != nil || !info.Mode().IsRegular() || info.Size() > size {
			continue
		}
		if bestPart == "" || meta.CreatedAt.After(bestTime) {
			bestMeta, bestPart, bestTime = meta, part, meta.CreatedAt
		}
	}
	if bestPart == "" {
		return partialMeta{}, "", false
	}
	return bestMeta, bestPart, true
}

// planIncoming prepares the destination name, partial path, and resume offset
// for a new incoming offer.
func (n *Node) planIncoming(transferID, senderID, fileName string, size int64, sha string) (*acceptPlan, error) {
	cfg := n.store.Config()
	partialDir := n.partialDirPath()
	if err := os.MkdirAll(partialDir, 0o700); err != nil {
		return nil, fmt.Errorf("cannot create working folder: %w", err)
	}
	plan := &acceptPlan{
		SafeName:    fsutil.SanitizeFileName(fileName),
		DestDir:     cfg.DownloadDir,
		PartPath:    filepath.Join(partialDir, transferID+".part"),
		SidecarPath: filepath.Join(partialDir, transferID+".json"),
	}
	oldMeta, oldPart, ok := n.findResumablePartial(partialDir, senderID, size, sha, transferID)
	if !ok {
		return plan, nil
	}
	offset := fileSizeOf(oldPart)
	if offset > size {
		offset = size
	}
	if oldPart != plan.PartPath {
		if err := os.Rename(oldPart, plan.PartPath); err != nil {
			// The partial couldn't be taken over; start from scratch.
			return plan, nil
		}
		_ = os.Remove(filepath.Join(partialDir, oldMeta.TransferID+".json"))
		// Supersede the old interrupted record, if any.
		n.supersedeInterrupted(oldMeta.TransferID)
	}
	plan.Offset = offset
	plan.Resuming = offset > 0
	return plan, nil
}

// supersedeInterrupted closes out a previous interrupted incoming transfer
// whose partial file has been adopted by a new transfer.
func (n *Node) supersedeInterrupted(oldID string) {
	n.inboundMu.Lock()
	rec := n.inbound[oldID]
	if rec == nil || rec.State != "interrupted" {
		n.inboundMu.Unlock()
		return
	}
	rec.State = "expired"
	n.inboundMu.Unlock()
	n.updateTransfer(oldID, true, func(t *Transfer) {
		if t.State == StateInterrupted {
			t.State = StateCancelled
			t.ErrorCode = "superseded"
			t.Detail = "Resumed as a newer transfer"
			t.Resumable = false
		}
	})
}

// expireInterrupted gives up on an interrupted incoming transfer after the
// resume window passes. The partial file and metadata stay on disk for a
// while so a manual retry can still reuse them.
func (n *Node) expireInterrupted(id string) {
	n.inboundMu.Lock()
	rec := n.inbound[id]
	if rec == nil || rec.State != "interrupted" {
		n.inboundMu.Unlock()
		return
	}
	rec.State = "expired"
	n.inboundMu.Unlock()
	n.updateTransfer(id, true, func(t *Transfer) {
		if t.State == StateInterrupted {
			t.State = StateFailed
			t.ErrorCode = "interrupted"
			t.Detail = "Connection lost — the sender didn't resume. Ask them to send it again to continue from where it stopped."
			t.Resumable = true
		}
	})
}

// cleanupOldPartials removes partial downloads and metadata older than a week.
func (n *Node) cleanupOldPartials() {
	dir := n.partialDirPath()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	now := time.Now()
	referenced := map[string]bool{}
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, ent.Name())
		meta, merr := readPartialMeta(path)
		info, ierr := ent.Info()
		stale := false
		if merr != nil {
			stale = ierr == nil && now.Sub(info.ModTime()) > partialMaxAge
		} else {
			referenced[meta.PartFile] = true
			if now.Sub(meta.CreatedAt) > partialMaxAge {
				stale = true
			}
			if _, serr := os.Stat(filepath.Join(dir, meta.PartFile)); serr != nil {
				stale = true
			}
		}
		if stale {
			_ = os.Remove(path)
			if merr == nil {
				_ = os.Remove(filepath.Join(dir, meta.PartFile))
			}
		}
	}
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || strings.HasSuffix(name, ".json") || referenced[name] {
			continue
		}
		if info, ierr := ent.Info(); ierr == nil && now.Sub(info.ModTime()) > partialMaxAge {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

func (n *Node) countInbound(state string) int {
	n.inboundMu.Lock()
	defer n.inboundMu.Unlock()
	c := 0
	for _, rec := range n.inbound {
		if rec.State == state {
			c++
		}
	}
	return c
}

func (n *Node) countPendingOffers() int {
	n.inboundMu.Lock()
	defer n.inboundMu.Unlock()
	return len(n.pendingOffers)
}

func (n *Node) takePendingOffer(transferID string) *offerHandle {
	n.inboundMu.Lock()
	defer n.inboundMu.Unlock()
	h := n.pendingOffers[transferID]
	if h != nil {
		delete(n.pendingOffers, transferID)
	}
	return h
}

func (n *Node) setInboundState(rec *incomingRecord, state string) {
	if rec == nil {
		return
	}
	n.inboundMu.Lock()
	rec.State = state
	n.inboundMu.Unlock()
}

func (n *Node) deleteInboundRecord(id string) {
	n.inboundMu.Lock()
	delete(n.inbound, id)
	n.inboundMu.Unlock()
}

func (n *Node) bindInboundConn(id string, sc *serverConn) {
	n.inboundMu.Lock()
	n.inboundByConn[id] = sc
	n.inboundMu.Unlock()
}

func (n *Node) unbindInboundConn(id string) {
	n.inboundMu.Lock()
	delete(n.inboundByConn, id)
	n.inboundMu.Unlock()
}

// PendingOffers returns the currently pending incoming offers.
func (n *Node) PendingOffers() []OfferView {
	n.inboundMu.Lock()
	defer n.inboundMu.Unlock()
	out := make([]OfferView, 0, len(n.pendingOffers))
	for _, h := range n.pendingOffers {
		out = append(out, n.offerView(h))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ExpiresAt.Before(out[j].ExpiresAt) })
	return out
}

func (n *Node) offerView(h *offerHandle) OfferView {
	trusted, isTrusted := n.store.IsTrusted(h.sc.c.peerID)
	name := h.hello.Name
	if isTrusted {
		name = trusted.Name
	}
	platform := h.hello.Platform
	if p, ok := n.Peer(h.sc.c.peerID); ok && p.Platform != "" {
		platform = p.Platform
	}
	return OfferView{
		TransferID:   h.transferID,
		PeerID:       h.sc.c.peerID,
		PeerName:     name,
		PeerShortID:  identity.FormatShortID(h.sc.c.peerID),
		PeerPlatform: platform,
		PeerTrusted:  isTrusted,
		FileName:     h.rec.FileName,
		SafeName:     h.plan.SafeName,
		Size:         h.rec.Size,
		Resuming:     h.plan.Resuming,
		ResumeFrom:   h.plan.Offset,
		SavedTo:      h.plan.DestDir,
		ExpiresAt:    h.expiresAt,
	}
}

// RespondOffer accepts or declines a pending incoming transfer request.
func (n *Node) RespondOffer(transferID string, accept bool) error {
	h := n.takePendingOffer(transferID)
	if h == nil {
		return errors.New("this transfer request is no longer pending")
	}
	reason := proto.RejectDeclined
	if !accept {
		// keep reason
	}
	h.sc.resolvePending(h, accept, reason)
	return nil
}

// cancelIncoming handles CancelTransfer for incoming transfers.
func (n *Node) cancelIncoming(id string) error {
	n.inboundMu.Lock()
	rec := n.inbound[id]
	sc := n.inboundByConn[id]
	hasPending := n.pendingOffers[id] != nil
	n.inboundMu.Unlock()

	if hasPending {
		return n.RespondOffer(id, false)
	}
	if sc != nil {
		return sc.userCancel(id)
	}
	if rec == nil {
		return nil
	}
	n.inboundMu.Lock()
	if rec.State == "interrupted" || rec.State == "expired" || rec.State == "pending" {
		rec.State = "cancelled"
		part, side := rec.PartPath, rec.SidecarPath
		n.inboundMu.Unlock()
		_ = os.Remove(part)
		_ = os.Remove(side)
		n.markTerminal(id, StateCancelled, "cancelled", "Cancelled", false)
		return nil
	}
	n.inboundMu.Unlock()
	return nil
}

func markIncomingFailed(n *Node, rec *incomingRecord, code, detail string) {
	if rec == nil {
		return
	}
	markIncomingFailedID(n, rec.ID, code, detail)
}

func markIncomingFailedID(n *Node, id, code, detail string) {
	n.updateTransfer(id, true, func(t *Transfer) {
		if IsTerminalState(t.State) {
			return
		}
		t.State = StateFailed
		t.ErrorCode = code
		t.Detail = detail
		t.Resumable = false
	})
}
