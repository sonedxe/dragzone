package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"dragzone/internal/fsutil"
	"dragzone/internal/proto"
)

type sendJob struct {
	transferID string
	peerID     string
	path       string // original file, or folder to compress to ZIP
	zipName    string // offered archive name when path is a folder
	isDir      bool
	ctx        context.Context
}

type xferEntry struct {
	t          Transfer
	cancel     context.CancelFunc
	sourcePath string

	lastBytes   int64
	lastBytesAt time.Time
	speed       float64
	lastEmit    time.Time
}

const maxFilesPerDrop = 32

// SendFiles queues one outgoing transfer per path to the given peer. All paths
// are validated before anything is queued. It returns the new transfer IDs.
func (n *Node) SendFiles(peerID string, paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, errors.New("no files were selected")
	}
	if len(paths) > maxFilesPerDrop {
		return nil, fmt.Errorf("too many files at once (maximum %d)", maxFilesPerDrop)
	}
	p, ok := n.Peer(peerID)
	if !ok {
		return nil, errors.New("that device is no longer nearby — refresh the device list and try again")
	}
	if !p.Reachable {
		return nil, fmt.Errorf("%s isn't reachable right now — check that DragZone is open on both devices and both are on the same network", p.Name)
	}
	if !p.Dialable {
		return nil, fmt.Errorf("%s can connect to you, but you can't reach it directly — add its address under Connect by address, or check that both devices are on the same network", p.Name)
	}

	type checked struct {
		path  string
		name  string
		size  int64
		isDir bool
	}
	files := make([]checked, 0, len(paths))
	for _, raw := range paths {
		if raw == "" {
			return nil, errors.New("empty file path")
		}
		clean := filepath.Clean(raw)
		st, err := os.Stat(clean)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("%q no longer exists", filepath.Base(clean))
			}
			return nil, fmt.Errorf("can't read %q: %v", filepath.Base(clean), err)
		}
		if st.IsDir() {
			// Folders are compressed to a ZIP archive and sent as a normal file.
			base := filepath.Base(clean)
			if base == "" || base == "." || base == string(filepath.Separator) {
				return nil, fmt.Errorf("%q can't be sent as a folder", clean)
			}
			name := folderZipName(base)
			if verr := fsutil.ValidateOfferName(name); verr != nil {
				return nil, fmt.Errorf("%q can't be sent: %v", base, verr)
			}
			files = append(files, checked{path: clean, name: name, isDir: true})
			continue
		}
		if !st.Mode().IsRegular() {
			return nil, fmt.Errorf("%q is not a regular file or folder", filepath.Base(clean))
		}
		if st.Size() > proto.MaxTransferSize {
			return nil, fmt.Errorf("%q is larger than the maximum supported size", filepath.Base(clean))
		}
		name := filepath.Base(clean)
		if err := fsutil.ValidateOfferName(name); err != nil {
			return nil, fmt.Errorf("%q can't be sent: %v", name, err)
		}
		files = append(files, checked{path: clean, name: name, size: st.Size()})
	}

	n.xmu.Lock()
	queued := 0
	for _, e := range n.xfers {
		if e.t.Direction == "send" && (e.t.State == StateQueued || e.t.State == StatePreparing || e.t.State == StateWaiting || e.t.State == StateTransferring || e.t.State == StateInterrupted || e.t.State == StateVerifying) {
			queued++
		}
	}
	if queued+len(files) > sendQueueCapacity {
		n.xmu.Unlock()
		return nil, errors.New("too many transfers are queued — let a few finish first")
	}
	n.xmu.Unlock()

	ids := make([]string, 0, len(files))
	for _, f := range files {
		id, err := proto.NewTransferID()
		if err != nil {
			return ids, fmt.Errorf("cannot generate transfer ID: %w", err)
		}
		ctx, cancel := context.WithCancel(n.ctx)
		detail := ""
		if f.isDir {
			detail = "Folder — compressing to ZIP"
		}
		t := Transfer{
			ID:          id,
			Direction:   "send",
			PeerID:      p.ID,
			PeerName:    p.Name,
			PeerTrusted: p.Trusted,
			FileName:    f.name,
			Size:        f.size,
			State:       StateQueued,
			Detail:      detail,
		}
		n.addTransfer(t, f.path, cancel)
		job := &sendJob{transferID: id, peerID: p.ID, path: f.path, zipName: f.name, isDir: f.isDir, ctx: ctx}
		select {
		case n.queue <- job:
			ids = append(ids, id)
		default:
			cancel()
			n.updateTransfer(id, true, func(t *Transfer) {
				t.State = StateFailed
				t.ErrorCode = "queue_full"
				t.Detail = "Too many transfers are queued"
			})
			return ids, errors.New("too many transfers are queued — let a few finish first")
		}
	}
	return ids, nil
}

// RetryTransfer starts a fresh transfer for a finished outgoing transfer,
// reusing its peer and source file (a new transfer ID is generated so the
// receiver prompts again). Partial data on the receiver may still allow the
// new transfer to resume from where it stopped.
func (n *Node) RetryTransfer(id string) (string, error) {
	n.xmu.Lock()
	e := n.xfers[id]
	if e == nil {
		n.xmu.Unlock()
		return "", errors.New("transfer not found")
	}
	dir, peerID, src := e.t.Direction, e.t.PeerID, e.sourcePath
	state := e.t.State
	n.xmu.Unlock()
	if dir != "send" {
		return "", errors.New("only outgoing transfers can be retried")
	}
	if !IsTerminalState(state) {
		return "", errors.New("transfer is still in progress")
	}
	if src == "" {
		return "", errors.New("original file path is unknown")
	}
	ids, err := n.SendFiles(peerID, []string{src})
	if err != nil {
		return "", err
	}
	return ids[0], nil
}

func (n *Node) addTransfer(t Transfer, sourcePath string, cancel context.CancelFunc) {
	now := time.Now()
	t.StartedAt = now
	t.UpdatedAt = now
	e := &xferEntry{t: t, cancel: cancel, sourcePath: sourcePath, lastBytesAt: now}
	n.xmu.Lock()
	n.xfers[t.ID] = e
	n.xferOrder = append(n.xferOrder, t.ID)
	n.pruneLocked()
	n.xmu.Unlock()
	n.emit(Event{Type: EventTransfer, Data: t})
}

func (n *Node) pruneLocked() {
	if len(n.xferOrder) <= MaxHistory {
		return
	}
	excess := len(n.xferOrder) - MaxHistory
	drop := map[string]bool{}
	for _, id := range n.xferOrder {
		if excess == 0 {
			break
		}
		if e := n.xfers[id]; e != nil && IsTerminalState(e.t.State) {
			drop[id] = true
			excess--
		}
	}
	if len(drop) == 0 {
		return
	}
	for id := range drop {
		delete(n.xfers, id)
	}
	kept := make([]string, 0, len(n.xferOrder)-len(drop))
	for _, id := range n.xferOrder {
		if !drop[id] {
			kept = append(kept, id)
		}
	}
	n.xferOrder = kept
}

// updateTransfer mutates a transfer under lock and emits a throttled update.
// It reports whether an event was emitted. force bypasses throttling.
func (n *Node) updateTransfer(id string, force bool, fn func(t *Transfer)) bool {
	now := time.Now()
	n.xmu.Lock()
	e := n.xfers[id]
	if e == nil {
		n.xmu.Unlock()
		return false
	}
	prevState := e.t.State
	prevBytes := e.t.Bytes
	prevDetail := e.t.Detail
	prevCode := e.t.ErrorCode
	fn(&e.t)
	t := &e.t

	active := t.State == StateTransferring || t.State == StatePreparing
	if active {
		if t.Bytes > e.lastBytes {
			dt := now.Sub(e.lastBytesAt).Seconds()
			if dt >= 150e-3 {
				inst := float64(t.Bytes-e.lastBytes) / dt
				if e.speed <= 0 {
					e.speed = inst
				} else {
					e.speed = 0.6*e.speed + 0.4*inst
				}
				e.lastBytes = t.Bytes
				e.lastBytesAt = now
			}
		}
		t.SpeedBPS = e.speed
		if e.speed > 1 && t.State == StateTransferring && t.Bytes < t.Size {
			t.ETASeconds = float64(t.Size-t.Bytes) / e.speed
		} else {
			t.ETASeconds = 0
		}
	} else {
		t.SpeedBPS = 0
		t.ETASeconds = 0
	}
	if IsTerminalState(t.State) && t.CompletedAt == nil {
		ct := now
		t.CompletedAt = &ct
	}
	t.UpdatedAt = now

	emit := force || t.State != prevState || t.Bytes != prevBytes || t.Detail != prevDetail ||
		!IsTerminalState(t.State) && now.Sub(e.lastEmit) >= 250*time.Millisecond
	var out Transfer
	if emit {
		e.lastEmit = now
		out = *t
	}
	n.xmu.Unlock()
	if emit {
		n.emit(Event{Type: EventTransfer, Data: out})
		// Persist finished transfers so the Recent list survives restarts.
		if IsTerminalState(out.State) && (out.State != prevState || out.Detail != prevDetail || out.ErrorCode != prevCode) {
			n.persistHistory()
		}
	}
	return emit
}

// resetMeter re-bases throughput accounting (after hashing, resume, or retry).
func (n *Node) resetMeter(id string, bytes int64) {
	n.xmu.Lock()
	if e := n.xfers[id]; e != nil {
		e.lastBytes = bytes
		e.lastBytesAt = time.Now()
		e.speed = 0
	}
	n.xmu.Unlock()
}

// Transfer returns a copy of a transfer record.
func (n *Node) Transfer(id string) (Transfer, bool) {
	n.xmu.Lock()
	defer n.xmu.Unlock()
	e := n.xfers[id]
	if e == nil {
		return Transfer{}, false
	}
	return e.t, true
}

// Transfers returns all session transfers, newest first.
func (n *Node) Transfers() []Transfer {
	n.xmu.Lock()
	defer n.xmu.Unlock()
	out := make([]Transfer, 0, len(n.xferOrder))
	for i := len(n.xferOrder) - 1; i >= 0; i-- {
		if e := n.xfers[n.xferOrder[i]]; e != nil {
			out = append(out, e.t)
		}
	}
	return out
}

// CancelTransfer cancels an active, queued, or pending transfer. For outgoing
// transfers the peer is notified; for incoming transfers the partial file is
// discarded. It is a no-op for already finished transfers.
func (n *Node) CancelTransfer(id string) error {
	n.xmu.Lock()
	e := n.xfers[id]
	var dir, state string
	var cancelFn context.CancelFunc
	if e != nil {
		dir, state, cancelFn = e.t.Direction, e.t.State, e.cancel
	}
	n.xmu.Unlock()
	if e == nil {
		return errors.New("transfer not found")
	}
	if IsTerminalState(state) {
		return nil
	}
	if dir == "send" {
		if cancelFn != nil {
			cancelFn()
		}
		n.markTerminal(id, StateCancelled, "cancelled", "Cancelled", false)
		return nil
	}
	return n.cancelIncoming(id)
}

// hashFile computes the SHA-256 of path using streaming I/O and reports
// progress through onProgress (bytes hashed so far).
func hashFile(ctx context.Context, path string, onProgress func(int64)) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 1<<20)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return "", total, err
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
			total += int64(n)
			if onProgress != nil {
				onProgress(total)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", total, rerr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), total, nil
}
