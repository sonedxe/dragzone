package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dragzone/internal/proto"
)

func readHistoryFile(t *testing.T, cfgDir string) historyFile {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(cfgDir, historyFileName))
	if err != nil {
		t.Fatalf("read history file: %v", err)
	}
	var hf historyFile
	if err := json.Unmarshal(data, &hf); err != nil {
		t.Fatalf("parse history file: %v", err)
	}
	return hf
}

func TestHistoryPersistsAcrossRestart(t *testing.T) {
	a := newHarness(t, "Alpha", harnessOpts{})
	b := newHarness(t, "Beta", harnessOpts{})
	connectBoth(t, a, b)

	// A -> B completed transfer.
	path, sum := writePatternFile(t, t.TempDir(), "contract.pdf", 1<<20, 501)
	sent1, recv1, _ := sendAndAccept(t, a, b, path, 15*time.Second)
	if sent1.State != StateDone || recv1.State != StateDone {
		t.Fatalf("transfer 1 failed: %s/%s", sent1.State, recv1.State)
	}
	// A -> B declined transfer.
	path2, _ := writePatternFile(t, t.TempDir(), "declined.bin", 4096, 502)
	id2 := startSend(t, a, b, path2)
	b.waitOffer(id2, 5*time.Second)
	if err := b.node.RespondOffer(id2, false); err != nil {
		t.Fatal(err)
	}
	a.waitTransfer(id2, 5*time.Second, StateRejected)
	recv2 := b.waitTransfer(id2, 5*time.Second, StateRejected)

	// History file permissions and contents on the receiver.
	histPath := filepath.Join(b.cfgDir, historyFileName)
	info, err := os.Stat(histPath)
	if err != nil {
		t.Fatalf("history file not written: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("history file permissions = %o, want 600", perm)
	}
	hf := readHistoryFile(t, b.cfgDir)
	if len(hf.Entries) != 2 || hf.Version != historyVersion {
		t.Fatalf("history entries = %d version=%d", len(hf.Entries), hf.Version)
	}
	if hf.Entries[0].ID != recv1.ID || hf.Entries[0].State != StateDone || hf.Entries[0].SavedPath == "" || hf.Entries[0].SavedName != "contract.pdf" {
		t.Fatalf("unexpected done history entry: %+v", hf.Entries[0])
	}
	// Source paths are only stored for outgoing transfers.
	if hf.Entries[0].SourcePath != "" {
		t.Fatalf("receive history entry contains source_path: %q", hf.Entries[0].SourcePath)
	}
	if hf.Entries[1].ID != recv2.ID || hf.Entries[1].State != StateRejected || hf.Entries[1].Detail != "Declined" {
		t.Fatalf("unexpected rejected history entry: %+v", hf.Entries[1])
	}
	// The sender stores source_path (not saved_path) for retry after restart.
	ahf := readHistoryFile(t, a.cfgDir)
	if len(ahf.Entries) != 2 || ahf.Entries[0].SourcePath != path || ahf.Entries[0].SavedPath != "" {
		t.Fatalf("sender history entries: %+v", ahf.Entries)
	}

	// Restart the receiver: history must be restored.
	b2 := restartHarness(t, b, harnessOpts{})
	st := b2.node.GetState()
	if len(st.Transfers) != 2 {
		t.Fatalf("after restart: %d transfers in state, want 2", len(st.Transfers))
	}
	// Newest first.
	if st.Transfers[0].ID != id2 || st.Transfers[0].State != StateRejected || st.Transfers[0].Detail != "Declined" {
		t.Fatalf("newest restored transfer: %+v", st.Transfers[0])
	}
	tr, ok := b2.node.Transfer(recv1.ID)
	if !ok || tr.State != StateDone || tr.Bytes != tr.Size || tr.SavedName != "contract.pdf" || tr.SavedPath != recv1.SavedPath || tr.SHA256 != sum {
		t.Fatalf("restored done transfer: %+v ok=%v", tr, ok)
	}
	if tr.PeerName != "Alpha" || tr.Direction != "receive" || tr.SavedName != recv1.SavedName {
		t.Fatalf("restored transfer metadata: %+v", tr)
	}
	if tr.CompletedAt == nil || tr.CompletedAt.IsZero() {
		t.Fatalf("restored transfer missing completed_at")
	}

	// Idempotent completion also works after a receiver restart: the sender
	// re-offers the already completed transfer ID and gets "complete" again
	// without a new prompt or a duplicate file.
	conn := rawDial(t, a, b2)
	rawOffer(t, conn, recv1.ID, "contract.pdf", fileBytes(t, path))
	comp := rawReadType(t, conn, 2*time.Second, proto.TypeComplete)
	if comp.SavedName != "contract.pdf" {
		t.Fatalf("idempotent complete after restart = %q", comp.SavedName)
	}
	if len(b2.node.PendingOffers()) != 0 {
		t.Fatal("completed transfer prompted again after restart")
	}
	if entries := hashDirEntries(b2); len(entries) != 1 {
		t.Fatalf("duplicate file created after restart: %v", entries)
	}

	// New transfers after restart appear on top while old history stays.
	path3, sum3 := writePatternFile(t, t.TempDir(), "after-restart.txt", 2048, 503)
	id3 := startSend(t, a, b2, path3)
	b2.waitOffer(id3, 5*time.Second)
	if err := b2.node.RespondOffer(id3, true); err != nil {
		t.Fatal(err)
	}
	recv3 := b2.waitTransfer(id3, 10*time.Second, StateDone)
	if recv3.State != StateDone {
		t.Fatalf("new transfer after restart failed: %s %q", recv3.State, recv3.Detail)
	}
	all := b2.node.GetState().Transfers
	if len(all) != 3 || all[0].ID != id3 || all[1].ID != id2 || all[2].ID != recv1.ID {
		t.Fatalf("transfer order after restart: %d entries", len(all))
	}
	if got := fileSHA256(t, recv3.SavedPath); got != sum3 {
		t.Fatal("new transfer hash mismatch")
	}
	if hf := readHistoryFile(t, b2.cfgDir); len(hf.Entries) != 3 {
		t.Fatalf("persisted entries after new transfer = %d, want 3", len(hf.Entries))
	}
	// Persisted task caps live speed fields at rest (no stale speed in history).
	if all[2].SpeedBPS != 0 || all[2].ETASeconds != 0 {
		t.Fatalf("restored transfer has stale speed: %+v", all[2])
	}
}

func TestHistoryRetryAfterRestart(t *testing.T) {
	a := newHarness(t, "Alpha", harnessOpts{})
	b := newHarness(t, "Beta", harnessOpts{})
	connectBoth(t, a, b)

	// A rejected transfer is recorded on the sender with its source path.
	path, sum := writePatternFile(t, t.TempDir(), "retry-later.zip", 512<<10, 511)
	id := startSend(t, a, b, path)
	b.waitOffer(id, 5*time.Second)
	if err := b.node.RespondOffer(id, false); err != nil {
		t.Fatal(err)
	}
	a.waitTransfer(id, 5*time.Second, StateRejected)

	// Restart both nodes; reconnect.
	a2 := restartHarness(t, a, harnessOpts{})
	b2 := restartHarness(t, b, harnessOpts{})
	old, ok := a2.node.Transfer(id)
	if !ok || old.State != StateRejected {
		t.Fatalf("sender history missing rejected transfer: %+v ok=%v", old, ok)
	}
	connectBoth(t, a2, b2)

	// Retry from the restored history entry.
	newID, err := a2.node.RetryTransfer(id)
	if err != nil {
		t.Fatalf("RetryTransfer after restart: %v", err)
	}
	if newID == id {
		t.Fatal("retry reused old ID")
	}
	b2.waitOffer(newID, 5*time.Second)
	if err := b2.node.RespondOffer(newID, true); err != nil {
		t.Fatal(err)
	}
	sent := a2.waitTransfer(newID, 10*time.Second, StateDone, StateFailed)
	recv := b2.waitTransfer(newID, 10*time.Second, StateDone, StateFailed)
	if sent.State != StateDone || recv.State != StateDone {
		t.Fatalf("retry after restart: sent=%s (%s) recv=%s (%s)", sent.State, sent.Detail, recv.State, recv.Detail)
	}
	if got := fileSHA256(t, recv.SavedPath); got != sum {
		t.Fatal("retry after restart hash mismatch")
	}
	// History order: retry (newest) first, then the old rejected entry.
	all := a2.node.GetState().Transfers
	if len(all) != 2 || all[0].ID != newID || all[1].ID != id {
		t.Fatalf("sender history after retry: %d entries", len(all))
	}
}

func TestHistoryIgnoresCorruptAndInvalidEntries(t *testing.T) {
	// Garbage file: startup must succeed with empty history.
	b := newHarness(t, "Beta", harnessOpts{})
	b.node.Close()
	if err := os.WriteFile(filepath.Join(b.cfgDir, historyFileName), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	b2 := restartHarness(t, b, harnessOpts{})
	if n := len(b2.node.GetState().Transfers); n != 0 {
		t.Fatalf("garbage history produced %d transfers", n)
	}

	// Mixed valid/invalid entries: only valid ones survive.
	now := time.Now().UTC()
	validID := strings.Repeat("1a", 16)
	good := historyRecord{
		ID: validID, Direction: "receive", PeerID: strings.Repeat("ab", 16), PeerName: "Alpha",
		FileName: "ok.pdf", SavedName: "ok.pdf", SavedPath: "/tmp/ok.pdf", Size: 10, SHA256: strings.Repeat("cd", 32),
		State: StateDone, StartedAt: now.Add(-time.Minute), CompletedAt: &now,
	}
	bad := []historyRecord{
		{ID: "short", Direction: "receive", PeerID: strings.Repeat("ab", 16), FileName: "x", State: StateDone},
		{ID: strings.Repeat("2b", 16), Direction: "sideways", PeerID: strings.Repeat("ab", 16), FileName: "x", State: StateDone},
		{ID: strings.Repeat("3c", 16), Direction: "receive", PeerID: strings.Repeat("ab", 16), FileName: "x", State: StateTransferring},
		{ID: strings.Repeat("4d", 16), Direction: "receive", PeerID: strings.Repeat("ab", 16), FileName: "x", Size: -5, State: StateDone},
		{ID: strings.Repeat("5e", 16), Direction: "receive", PeerID: "not-an-id", FileName: "x", State: StateDone},
		{ID: strings.Repeat("6f", 16), Direction: "receive", PeerID: strings.Repeat("ab", 16), FileName: "bad\x00name", State: StateDone},
		good, // duplicate valid record
	}
	data, _ := json.Marshal(historyFile{Version: historyVersion, Entries: append(bad, good)})
	b2.node.Close() // close first so its shutdown history write cannot overwrite the crafted file
	if err := os.WriteFile(filepath.Join(b2.cfgDir, historyFileName), data, 0o600); err != nil {
		t.Fatal(err)
	}
	b3 := restartHarness(t, b2, harnessOpts{})
	trs := b3.node.GetState().Transfers
	if len(trs) != 1 || trs[0].ID != validID || trs[0].State != StateDone {
		t.Fatalf("valid/invalid filtering failed: %+v", trs)
	}
	// Unknown version is ignored entirely.
	b3.node.Close()
	if err := os.WriteFile(filepath.Join(b3.cfgDir, historyFileName), []byte(`{"version":99,"entries":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	b4 := restartHarness(t, b3, harnessOpts{})
	if n := len(b4.node.GetState().Transfers); n != 0 {
		t.Fatalf("unknown history version loaded %d entries", n)
	}
}

func TestHistoryBoundedAndClearable(t *testing.T) {
	base := newHarness(t, "Base", harnessOpts{})
	base.node.Close()
	now := time.Now().UTC()
	entries := make([]historyRecord, 0, MaxHistory+40)
	for i := 0; i < MaxHistory+40; i++ {
		completed := now.Add(time.Duration(i) * time.Second)
		entries = append(entries, historyRecord{
			ID: fmt.Sprintf("%032x", i+1), Direction: "send", PeerID: strings.Repeat("ab", 16), PeerName: "Work PC",
			FileName: fmt.Sprintf("file-%03d.bin", i), Size: int64(i), State: StateDone,
			StartedAt: completed.Add(-time.Second), CompletedAt: &completed, SourcePath: "/tmp/src",
		})
	}
	data, _ := json.Marshal(historyFile{Version: historyVersion, Entries: entries})
	if err := os.WriteFile(filepath.Join(base.cfgDir, historyFileName), data, 0o600); err != nil {
		t.Fatal(err)
	}
	h := restartHarness(t, base, harnessOpts{})
	trs := h.node.GetState().Transfers
	if len(trs) != MaxHistory {
		t.Fatalf("loaded %d entries, want %d", len(trs), MaxHistory)
	}
	// Oldest entries were dropped: first displayed (newest) is the last written.
	if trs[0].ID != fmt.Sprintf("%032x", MaxHistory+40) {
		t.Fatalf("newest entry wrong: %s", trs[0].ID)
	}
	if trs[len(trs)-1].FileName != fmt.Sprintf("file-%03d.bin", 40) {
		t.Fatalf("oldest kept entry wrong: %s", trs[len(trs)-1].FileName)
	}

	// Clearing removes everything from memory and disk and emits an event.
	h.node.ClearHistory()
	h.mu.Lock()
	cleared := h.historyCleared
	h.mu.Unlock()
	waitFor(t, "history cleared event", 2*time.Second, func() bool { return cleared == 1 })
	if n := len(h.node.GetState().Transfers); n != 0 {
		t.Fatalf("after ClearHistory: %d transfers remain", n)
	}
	if hf := readHistoryFile(t, h.cfgDir); len(hf.Entries) != 0 {
		t.Fatalf("history file still has %d entries after clear", len(hf.Entries))
	}
	// After another restart the list stays empty.
	h2 := restartHarness(t, h, harnessOpts{})
	if n := len(h2.node.GetState().Transfers); n != 0 {
		t.Fatalf("cleared history came back after restart: %d", n)
	}
}

func TestHistoryClearKeepsActiveTransfers(t *testing.T) {
	a := newHarness(t, "Alpha", harnessOpts{})
	b := newHarness(t, "Beta", harnessOpts{})
	connectBoth(t, a, b)

	// One completed transfer.
	p1, _ := writePatternFile(t, t.TempDir(), "done.txt", 100, 521)
	_, _, _ = sendAndAccept(t, a, b, p1, 10*time.Second)

	// One pending incoming offer (active, non-terminal).
	p2, _ := writePatternFile(t, t.TempDir(), "pending.bin", 5000, 522)
	pendingID := startSend(t, a, b, p2)
	b.waitOffer(pendingID, 5*time.Second)

	if err := b.node.ClearHistory(); err != nil {
		t.Fatal(err)
	}
	for _, tr := range b.node.GetState().Transfers {
		if tr.State == StateDone {
			t.Fatalf("finished transfer survived ClearHistory: %+v", tr)
		}
	}
	// The pending offer must still be acceptable and complete.
	if err := b.node.RespondOffer(pendingID, true); err != nil {
		t.Fatalf("pending offer lost after ClearHistory: %v", err)
	}
	recv := b.waitTransfer(pendingID, 10*time.Second, StateDone, StateFailed)
	if recv.State != StateDone {
		t.Fatalf("pending transfer after ClearHistory: %s (%s)", recv.State, recv.Detail)
	}
	if hf := readHistoryFile(t, b.cfgDir); len(hf.Entries) != 1 || hf.Entries[0].ID != pendingID {
		t.Fatalf("history after finishing: %+v", hf.Entries)
	}
}
