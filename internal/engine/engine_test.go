package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBasicTransferBothDirections(t *testing.T) {
	a := newHarness(t, "Alpha Mac", harnessOpts{})
	b := newHarness(t, "Beta PC", harnessOpts{})
	connectBoth(t, a, b)

	srcDir := t.TempDir()
	sizes := []struct {
		name string
		size int64
		seed int64
	}{
		{"empty.txt", 0, 1},
		{"hello.txt", 13, 2},
		{"notes.txt", 1024, 3},
		{"report.docx", 2 << 20, 4},
		{"asset.glb", 9 << 20, 5},
	}

	// a -> b
	for _, tf := range sizes {
		path, sum := writePatternFile(t, srcDir, tf.name, tf.size, tf.seed)
		sent, recv, offer := sendAndAccept(t, a, b, path, 20*time.Second)
		if sent.State != StateDone || recv.State != StateDone {
			t.Fatalf("%s a->b: states %s/%s details %q / %q", tf.name, sent.State, recv.State, sent.Detail, recv.Detail)
		}
		if offer.FileName != tf.name || offer.Size != tf.size || offer.SafeName != tf.name {
			t.Fatalf("%s: bad offer %+v", tf.name, offer)
		}
		if offer.PeerName != "Alpha Mac" || offer.PeerTrusted {
			t.Fatalf("%s: bad offer peer info %+v", tf.name, offer)
		}
		if sent.SHA256 != sum || recv.SHA256 != sum {
			t.Fatalf("%s: sha mismatch sent=%s recv=%s want=%s", tf.name, sent.SHA256, recv.SHA256, sum)
		}
		if sent.Bytes != tf.size || recv.Bytes != tf.size || recv.SavedName != tf.name {
			t.Fatalf("%s: bytes/name mismatch: sent %d recv %d saved %q", tf.name, sent.Bytes, recv.Bytes, recv.SavedName)
		}
		wantPath := filepath.Join(b.dl, tf.name)
		if recv.SavedPath != wantPath {
			t.Fatalf("%s: saved path = %q, want %q", tf.name, recv.SavedPath, wantPath)
		}
		if got := fileSHA256(t, wantPath); got != sum {
			t.Fatalf("%s: received file hash %s, want %s", tf.name, got, sum)
		}
		if got := fileSHA256(t, path); got != sum {
			t.Fatalf("%s: original file changed!", tf.name)
		}
	}

	// b -> a
	for _, tf := range sizes {
		path, sum := writePatternFile(t, srcDir, "rev-"+tf.name, tf.size, tf.seed+100)
		sent, recv, offer := sendAndAccept(t, b, a, path, 20*time.Second)
		if sent.State != StateDone || recv.State != StateDone {
			t.Fatalf("rev-%s b->a: states %s/%s details %q / %q", tf.name, sent.State, recv.State, sent.Detail, recv.Detail)
		}
		if offer.FileName != "rev-"+tf.name || offer.PeerName != "Beta PC" {
			t.Fatalf("rev-%s: bad offer %+v", tf.name, offer)
		}
		if got := fileSHA256(t, recv.SavedPath); got != sum {
			t.Fatalf("rev-%s: hash %s != %s", tf.name, got, sum)
		}
		if strings.Contains(recv.SavedPath, "rev-") == false {
			t.Fatalf("unexpected saved path %q", recv.SavedPath)
		}
	}
	// Partial directory must be empty after all transfers.
	if left := partialEntries(b); len(left) != 0 {
		t.Fatalf("partial files left behind on receiver: %v", left)
	}
}

func TestOfferDeclined(t *testing.T) {
	a := newHarness(t, "Sender", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	connectBoth(t, a, b)
	path, _ := writePatternFile(t, t.TempDir(), "secret.pdf", 4096, 7)
	id := startSend(t, a, b, path)
	offer := b.waitOffer(id, 5*time.Second)
	if offer.FileName != "secret.pdf" || offer.Size != 4096 {
		t.Fatalf("bad offer: %+v", offer)
	}
	if err := b.node.RespondOffer(id, false); err != nil {
		t.Fatalf("RespondOffer(false): %v", err)
	}
	sent := a.waitTransfer(id, 5*time.Second, StateRejected, StateFailed, StateCancelled)
	recv := b.waitTransfer(id, 5*time.Second, StateRejected, StateDone, StateFailed)
	if sent.State != StateRejected || !strings.Contains(sent.Detail, "declined") {
		t.Fatalf("sender result = %s %q", sent.State, sent.Detail)
	}
	if recv.State != StateRejected || recv.Detail != "Declined" {
		t.Fatalf("receiver result = %s %q", recv.State, recv.Detail)
	}
	b.waitOfferGone(id, 2*time.Second)
	if entries := hashDirEntries(b); len(entries) != 0 {
		t.Fatalf("declined transfer created files: %v", entries)
	}
	if left := partialEntries(b); len(left) != 0 {
		t.Fatalf("declined transfer left partial files: %v", left)
	}
	// Responding twice must fail harmlessly.
	if err := b.node.RespondOffer(id, true); err == nil {
		t.Fatal("second RespondOffer succeeded")
	}
}

func TestOfferTimeoutAutoRejects(t *testing.T) {
	restoreTiming(t)
	offerTimeout = 350 * time.Millisecond
	a := newHarness(t, "Sender", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	connectBoth(t, a, b)
	path, _ := writePatternFile(t, t.TempDir(), "slow.bin", 2048, 9)
	id := startSend(t, a, b, path)
	b.waitOffer(id, 3*time.Second)
	sent := a.waitTransfer(id, 5*time.Second, StateRejected, StateFailed, StateDone)
	if sent.State != StateRejected || sent.ErrorCode != "timeout" {
		t.Fatalf("sender after timeout = %s/%s %q", sent.State, sent.ErrorCode, sent.Detail)
	}
	recv := b.waitTransfer(id, 5*time.Second, StateRejected, StateDone, StateFailed)
	if recv.State != StateRejected || recv.ErrorCode != "timeout" {
		t.Fatalf("receiver after timeout = %s/%s %q", recv.State, recv.ErrorCode, recv.Detail)
	}
	b.waitOfferGone(id, 2*time.Second)
	if entries := hashDirEntries(b); len(entries) != 0 {
		t.Fatalf("timed-out transfer created files: %v", entries)
	}
	// The offer can no longer be accepted.
	if err := b.node.RespondOffer(id, true); err == nil {
		t.Fatal("RespondOffer after timeout succeeded")
	}
}

func TestExistingFileConflictGetsSuffix(t *testing.T) {
	a := newHarness(t, "Sender", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	connectBoth(t, a, b)

	// Pre-existing files in the receiver's folder.
	existing1 := []byte("original one")
	existing2 := []byte("original two")
	if err := os.WriteFile(filepath.Join(b.dl, "photo.jpg"), existing1, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.dl, "photo (1).jpg"), existing2, 0o644); err != nil {
		t.Fatal(err)
	}
	path, sum := writePatternFile(t, t.TempDir(), "photo.jpg", 300_000, 11)
	sent, recv, _ := sendAndAccept(t, a, b, path, 10*time.Second)
	if sent.State != StateDone || recv.State != StateDone {
		t.Fatalf("states %s/%s %q/%q", sent.State, recv.State, sent.Detail, recv.Detail)
	}
	if recv.SavedName != "photo (2).jpg" || sent.SavedName != "photo (2).jpg" {
		t.Fatalf("saved names: recv %q sent %q", recv.SavedName, sent.SavedName)
	}
	if got := fileSHA256(t, filepath.Join(b.dl, "photo (2).jpg")); got != sum {
		t.Fatalf("new file hash mismatch")
	}
	if got := fileBytes(t, filepath.Join(b.dl, "photo.jpg")); string(got) != string(existing1) {
		t.Fatal("existing file overwritten")
	}
	if got := fileBytes(t, filepath.Join(b.dl, "photo (1).jpg")); string(got) != string(existing2) {
		t.Fatal("existing (1) file overwritten")
	}
	if got := fileSHA256(t, path); got != sum {
		t.Fatal("source file modified")
	}
}

func TestFileNameSanitizationOnReceive(t *testing.T) {
	a := newHarness(t, "Sender", harnessOpts{})
	b := newHarness(t, "Receiver", harnessOpts{})
	connectBoth(t, a, b)
	// These names are legal in a protocol offer (no separators/control chars)
	// but must be sanitized before touching the receiver's filesystem.
	for _, name := range []string{"CON.txt", "weird:name?.txt", "..."} {
		path, sum := writePatternFile(t, t.TempDir(), name, 100, 21)
		sent, recv, _ := sendAndAccept(t, a, b, path, 10*time.Second)
		if recv.State != StateDone {
			t.Fatalf("%q: receiver state %s (%s)", name, recv.State, recv.Detail)
		}
		if sent.State != StateDone {
			t.Fatalf("%q: sender state %s (%s)", name, sent.State, sent.Detail)
		}
		if filepath.Dir(recv.SavedPath) != b.dl {
			t.Fatalf("%q saved outside download dir: %q", name, recv.SavedPath)
		}
		if got := fileSHA256(t, recv.SavedPath); got != sum {
			t.Fatalf("%q hash mismatch", name)
		}
		switch name {
		case "CON.txt":
			if recv.SavedName != "_CON.txt" {
				t.Fatalf("CON.txt saved as %q", recv.SavedName)
			}
		case "weird:name?.txt":
			if recv.SavedName != "weird_name_.txt" {
				t.Fatalf("weird name saved as %q", recv.SavedName)
			}
		case "...":
			if recv.SavedName != "file" {
				t.Fatalf("... saved as %q", recv.SavedName)
			}
		}
	}
}
