package engine

import (
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"dragzone/internal/discovery"
)

func strPtr(s string) *string { return &s }

func TestUDPDiscoveryEndToEndTransfer(t *testing.T) {
	discPort := freeUDPPortT(t)
	a := newHarness(t, "UDP Mac", harnessOpts{udp: true, discoveryID: discPort, listenAll: true})
	b := newHarness(t, "UDP PC", harnessOpts{udp: true, discoveryID: discPort, listenAll: true})
	aID, bID := a.node.ID().DeviceID, b.node.ID().DeviceID

	// Both nodes must discover and verify reachability without manual connect.
	pa := b.waitPeer(aID, 10*time.Second, func(p Peer) bool { return p.Reachable })
	pb := a.waitPeer(bID, 10*time.Second, func(p Peer) bool { return p.Reachable })
	if pa.State != PeerStateUnverified || pb.State != PeerStateUnverified {
		t.Fatalf("states: B sees A as %s, A sees B as %s", pa.State, pb.State)
	}
	if pa.Name != "UDP Mac" || pa.Platform != "macos" || pb.Name != "UDP PC" || pb.Platform != "macos" {
		t.Fatalf("peer metadata: %+v %+v", pa, pb)
	}
	// Both sides see each other's broadcast announcements (a peer may first
	// become reachable through the other side's probe, so allow the next
	// announcement to arrive).
	pa = b.waitPeer(aID, 6*time.Second, func(p Peer) bool { return p.Reachable && containsStr(p.Sources, "broadcast") })
	pb = a.waitPeer(bID, 6*time.Second, func(p Peer) bool { return p.Reachable && containsStr(p.Sources, "broadcast") })
	if !pa.Dialable || !pb.Dialable {
		t.Fatalf("discovered peers should be dialable: %+v %+v", pa, pb)
	}
	if pa.Manual || pb.Manual {
		t.Fatal("discovered peers marked manual")
	}

	// Status reflects UDP discovery activity.
	st := a.node.Status()
	if !st.Discovery.UDPListening || st.Discovery.DiscoveryPort != discPort {
		t.Fatalf("discovery status: %+v", st.Discovery)
	}
	if st.Discovery.LastAnnounce.IsZero() {
		t.Fatalf("no announce recorded: %+v", st.Discovery)
	}

	path, sum := writePatternFile(t, t.TempDir(), "via-discovery.glb", 3<<20, 401)
	sent, recv, offer := sendAndAccept(t, a, b, path, 20*time.Second)
	if sent.State != StateDone || recv.State != StateDone {
		t.Fatalf("states sent=%s (%s) recv=%s (%s)", sent.State, sent.Detail, recv.State, recv.Detail)
	}
	if offer.PeerName != "UDP Mac" || offer.Size != 3<<20 {
		t.Fatalf("offer: %+v", offer)
	}
	if got := fileSHA256(t, recv.SavedPath); got != sum {
		t.Fatalf("hash mismatch over discovered transfer")
	}

	// B -> A direction over the same discovery.
	path2, sum2 := writePatternFile(t, t.TempDir(), "reply.zip", 1<<20, 402)
	sent2, recv2, _ := sendAndAccept(t, b, a, path2, 20*time.Second)
	if sent2.State != StateDone || recv2.State != StateDone {
		t.Fatalf("reverse states: %s/%s", sent2.State, recv2.State)
	}
	if got := fileSHA256(t, recv2.SavedPath); got != sum2 {
		t.Fatalf("reverse hash mismatch")
	}
}

func TestMDNSDiscoveryEndToEndTransfer(t *testing.T) {
	if testing.Short() {
		t.Skip("mDNS end-to-end test depends on LAN multicast and takes several seconds")
	}
	a := newHarness(t, "mDNS Mac", harnessOpts{mdns: true, listenAll: true})
	b := newHarness(t, "mDNS PC", harnessOpts{mdns: true, listenAll: true})
	bID := b.node.ID().DeviceID
	aID := a.node.ID().DeviceID

	var pa, pb Peer
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		pa, _ = a.peer(bID)
		pb, _ = b.peer(aID)
		if pa.Reachable && pb.Reachable {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !pa.Reachable || !pb.Reachable {
		t.Skipf("mDNS discovery unavailable in this environment (A sees B: %+v, B sees A: %+v; status A: %+v, B: %+v)",
			pa, pb, a.node.Status().Discovery, b.node.Status().Discovery)
	}
	if !containsStr(pa.Sources, "mdns") {
		t.Errorf("A's peer B was not discovered via mdns: %v", pa.Sources)
	}
	if pa.Name != "mDNS PC" || pa.Platform != "macos" {
		t.Errorf("unexpected mDNS peer metadata: %+v", pa)
	}
	path, sum := writePatternFile(t, t.TempDir(), "mdns-transfer.pdf", 1<<20, 403)
	sent, recv, _ := sendAndAccept(t, a, b, path, 20*time.Second)
	if sent.State != StateDone || recv.State != StateDone {
		t.Fatalf("mDNS transfer states: sent=%s (%s) recv=%s (%s)", sent.State, sent.Detail, recv.State, recv.Detail)
	}
	if got := fileSHA256(t, recv.SavedPath); got != sum {
		t.Fatalf("hash mismatch over mDNS-discovered transfer")
	}
}

func TestPeerExpiryAndRefresh(t *testing.T) {
	restoreTiming(t)
	peerExpiry = 700 * time.Millisecond
	probeIntervalReachable = 8 * time.Second
	a := newHarness(t, "Watcher", harnessOpts{})
	ghostID := strings.Repeat("ab", 16)
	closedPort := freeTCPPort(t)
	ghost := discovery.PeerInfo{
		DeviceID: ghostID,
		Name:     "Ghost PC",
		Platform: "windows",
		Version:  "1.0",
		Address:  net.JoinHostPort("127.0.0.1", strconv.Itoa(closedPort)),
		Source:   "broadcast",
	}
	a.node.onDiscovered(ghost)
	p := a.waitPeer(ghostID, 3*time.Second, func(p Peer) bool { return p.State == PeerStateUnreachable })
	if p.LastError != "Connection refused" {
		t.Errorf("unexpected peer error %q", p.LastError)
	}
	if !p.Discovered || p.Manual {
		t.Errorf("ghost flags: %+v", p)
	}
	// Repeated announcements keep the peer alive even though probes fail.
	for i := 0; i < 7; i++ {
		a.node.onDiscovered(ghost)
		time.Sleep(110 * time.Millisecond)
	}
	if _, ok := a.peer(ghostID); !ok {
		t.Fatal("peer expired while announcements were still arriving")
	}
	// Once announcements stop, the peer is removed.
	waitFor(t, "ghost peer expiry", 4*time.Second, func() bool {
		_, ok := a.peer(ghostID)
		return !ok
	})
}

func TestInboundOnlyPeerAndManualUpgrade(t *testing.T) {
	a := newHarness(t, "Alpha", harnessOpts{})
	b := newHarness(t, "Beta", harnessOpts{})
	bID := b.node.ID().DeviceID

	// Only Beta connects to Alpha by address.
	if _, err := b.node.ConnectByAddress(addrOf(a)); err != nil {
		t.Fatalf("B -> A connect: %v", err)
	}
	p := a.waitPeer(bID, 3*time.Second, func(p Peer) bool { return p.Reachable })
	if p.Dialable {
		t.Fatalf("inbound-only peer should not be dialable: %+v", p)
	}
	if p.State != PeerStateUnverified {
		t.Fatalf("state = %s", p.State)
	}
	if p.Address != "127.0.0.1" {
		t.Errorf("inbound peer address = %q", p.Address)
	}
	// Alpha cannot send to Beta yet, and gets an explanatory error.
	path, _ := writePatternFile(t, t.TempDir(), "from-alpha.txt", 1024, 411)
	if _, err := a.node.SendFiles(bID, []string{path}); err == nil || !strings.Contains(err.Error(), "can't reach it directly") {
		t.Fatalf("SendFiles to inbound-only peer error = %v", err)
	}
	// Beta can send to Alpha because Beta dialed it.
	pathB, sumB := writePatternFile(t, t.TempDir(), "from-beta.txt", 2048, 412)
	sent, recv, _ := sendAndAccept(t, b, a, pathB, 10*time.Second)
	if sent.State != StateDone || recv.State != StateDone {
		t.Fatalf("B->A states: %s/%s", sent.State, recv.State)
	}
	if got := fileSHA256(t, recv.SavedPath); got != sumB {
		t.Fatal("hash mismatch")
	}
	// Alpha adds Beta's address manually: now Alpha can dial Beta.
	if _, err := a.node.ConnectByAddress(addrOf(b)); err != nil {
		t.Fatalf("A manual connect to B: %v", err)
	}
	p = a.waitPeer(bID, 3*time.Second, func(p Peer) bool { return p.Dialable && p.Reachable })
	if !p.Manual {
		t.Errorf("expected manual flag: %+v", p)
	}
	pathA, sumA := writePatternFile(t, t.TempDir(), "from-alpha-now.txt", 4096, 413)
	sent2, recv2, _ := sendAndAccept(t, a, b, pathA, 10*time.Second)
	if sent2.State != StateDone || recv2.State != StateDone {
		t.Fatalf("A->B states: %s/%s", sent2.State, recv2.State)
	}
	if got := fileSHA256(t, recv2.SavedPath); got != sumA {
		t.Fatal("hash mismatch")
	}
}

func TestParseManualAddress(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"192.168.1.5", "192.168.1.5:47833", false},
		{" 192.168.1.5:5555 ", "192.168.1.5:5555", false},
		{"dragzone://10.0.0.8:47900/", "10.0.0.8:47900", false},
		{"work-pc.local", "work-pc.local:47833", false},
		{"[::1]:47833", "[::1]:47833", false},
		{"::1", "[::1]:47833", false},
		{"", "", true},
		{"   ", "", true},
		{"host:0", "", true},
		{"host:70000", "", true},
		{"host:abc", "", true},
		{"a b", "", true},
		{"http://192.168.1.5", "", true},
		{"user@host", "", true},
		{strings.Repeat("x", 300), "", true},
		{":47833", "", true},
	}
	for _, c := range cases {
		got, err := parseManualAddress(c.in, 47833)
		if c.wantErr {
			if err == nil {
				t.Errorf("parseManualAddress(%q) = %q, want error", c.in, got)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("parseManualAddress(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
}

func TestConnectByAddressErrors(t *testing.T) {
	a := newHarness(t, "Alpha", harnessOpts{})
	b := newHarness(t, "Beta", harnessOpts{})

	// Closed port -> connection refused with actionable message.
	closed := freeTCPPort(t)
	_, err := a.node.ConnectByAddress("127.0.0.1:" + strconv.Itoa(closed))
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("refused error = %v", err)
	}

	// A plain TCP service that is not DragZone.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				buf := make([]byte, 64)
				_, _ = c.Read(buf)
				_, _ = c.Write([]byte("HTTP/1.1 400 Bad Request\r\n\r\n"))
				_ = c.Close()
			}(c)
		}
	}()
	_, err = a.node.ConnectByAddress(ln.Addr().String())
	if err == nil || !strings.Contains(err.Error(), "isn't a compatible DragZone device") {
		t.Fatalf("non-DragZone service error = %v", err)
	}
	if len(a.node.Peers()) != 0 {
		t.Fatalf("failed connect added a peer: %+v", a.node.Peers())
	}

	// Invalid input.
	if _, err := a.node.ConnectByAddress("not an address"); err == nil {
		t.Fatal("accepted invalid address")
	}

	// Success via hostname (localhost) and a device with trailing slash form.
	p, err := a.node.ConnectByAddress("localhost:" + strconv.Itoa(b.node.Port()))
	if err != nil {
		t.Fatalf("connect via localhost: %v", err)
	}
	if p.ID != b.node.ID().DeviceID || !p.Reachable || p.Name != "Beta" {
		t.Fatalf("unexpected peer %+v", p)
	}
	// Repeating the same connect is idempotent (same peer entry).
	if _, err := a.node.ConnectByAddress(addrOf(b)); err != nil {
		t.Fatalf("repeat connect: %v", err)
	}
	count := 0
	for _, pr := range a.node.Peers() {
		if pr.ID == b.node.ID().DeviceID {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("peer duplicated after reconnect: %d entries", count)
	}
}

func TestIdentityMismatchPreventsSendingToImpostor(t *testing.T) {
	a := newHarness(t, "Alpha", harnessOpts{})
	b := newHarness(t, "Beta", harnessOpts{})
	bPort := b.node.Port()
	bID := b.node.ID().DeviceID
	connectBoth(t, a, b)

	// Beta shuts down; an impostor with a different identity takes its port.
	b.node.Close()
	impostor := newHarness(t, "Impostor", harnessOpts{fixedPort: bPort})
	if impostor.node.Port() != bPort {
		t.Fatalf("impostor failed to bind Beta's port %d (got %d)", bPort, impostor.node.Port())
	}
	if impostor.node.ID().DeviceID == bID {
		t.Fatal("impostor has same identity as Beta")
	}

	path, _ := writePatternFile(t, t.TempDir(), "secret.pdf", 1<<20, 421)
	ids, err := a.node.SendFiles(bID, []string{path})
	if err != nil {
		t.Fatalf("SendFiles: %v", err)
	}
	id := ids[0]
	sent := a.waitTransfer(id, 15*time.Second, StateFailed, StateDone, StateRejected, StateCancelled)
	if sent.State != StateFailed || sent.ErrorCode != "identity_mismatch" {
		t.Fatalf("sender = %s/%s detail=%q", sent.State, sent.ErrorCode, sent.Detail)
	}
	if !strings.Contains(sent.Detail, "identity") {
		t.Errorf("detail = %q", sent.Detail)
	}
	// The impostor must never have seen an offer or file.
	time.Sleep(200 * time.Millisecond)
	if offers := impostor.node.PendingOffers(); len(offers) != 0 {
		t.Fatalf("impostor received offers: %+v", offers)
	}
	if tr, ok := impostor.transfer(id); ok {
		t.Fatalf("impostor received transfer record: %+v", tr)
	}
	if entries := hashDirEntries(impostor); len(entries) != 0 {
		t.Fatalf("impostor received files: %v", entries)
	}
}

func TestSettingsUpdateRenameDownloadDirAndPersistence(t *testing.T) {
	a := newHarness(t, "Alpha", harnessOpts{})
	b := newHarness(t, "Beta", harnessOpts{})
	connectBoth(t, a, b)

	// Rename Alpha.
	upd, err := a.node.UpdateSettings(SettingsPatch{DeviceName: strPtr("Studio Mac")})
	if err != nil {
		t.Fatalf("rename: %v", err)
	}
	if upd.DeviceName != "Studio Mac" {
		t.Fatalf("name = %q", upd.DeviceName)
	}
	if a.node.DeviceInfo().Name != "Studio Mac" {
		t.Fatalf("DeviceInfo name = %q", a.node.DeviceInfo().Name)
	}
	if got := mustLoadStore(t, a.cfgDir).Config().DeviceName; got != "Studio Mac" {
		t.Fatalf("rename not persisted: %q", got)
	}
	// Beta observes the new name after a fresh probe.
	aID := a.node.ID().DeviceID
	b.node.RefreshPeers()
	b.waitPeer(aID, 3*time.Second, func(p Peer) bool { return p.Name == "Studio Mac" })

	// Invalid updates are rejected without changing state.
	if _, err := a.node.UpdateSettings(SettingsPatch{DeviceName: strPtr("   ")}); err == nil {
		t.Fatal("accepted empty name")
	}
	if _, err := a.node.UpdateSettings(SettingsPatch{DeviceName: strPtr(strings.Repeat("x", 49))}); err == nil {
		t.Fatal("accepted overlong name")
	}
	if a.node.Store().Config().DeviceName != "Studio Mac" {
		t.Fatal("invalid update mutated config")
	}
	// Unknown appearance falls back to system rather than failing.
	upd, err = a.node.UpdateSettings(SettingsPatch{Appearance: strPtr("neon")})
	if err != nil || upd.Appearance != "system" {
		t.Fatalf("appearance fallback: %+v %v", upd, err)
	}
	// Automatic update checks can be turned off and on again.
	off, on := false, true
	if upd, err = a.node.UpdateSettings(SettingsPatch{CheckForUpdates: &off}); err != nil || upd.AutoCheckUpdates() {
		t.Fatalf("disable update checks: %+v %v", upd, err)
	}
	if got := mustLoadStore(t, a.cfgDir).Config().AutoCheckUpdates(); got {
		t.Fatal("disabled update check not persisted")
	}
	if upd, err = a.node.UpdateSettings(SettingsPatch{CheckForUpdates: &on}); err != nil || !upd.AutoCheckUpdates() {
		t.Fatalf("enable update checks: %+v %v", upd, err)
	}

	// Change Beta's download folder; a new incoming transfer must be saved there.
	newDL := filepath.Join(t.TempDir(), "New Downloads", "DragZone")
	upd, err = b.node.UpdateSettings(SettingsPatch{DownloadDir: strPtr(newDL)})
	if err != nil {
		t.Fatalf("change download dir: %v", err)
	}
	if upd.DownloadDir != newDL {
		t.Fatalf("download dir = %q", upd.DownloadDir)
	}
	st := b.node.Status()
	if st.DownloadDir != newDL || !strings.HasPrefix(st.PartialDir, newDL) {
		t.Fatalf("status after dir change: %+v", st)
	}
	b.dl = newDL
	path, sum := writePatternFile(t, t.TempDir(), "into-new-folder.docx", 2<<20, 422)
	sent, recv, _ := sendAndAccept(t, a, b, path, 15*time.Second)
	if sent.State != StateDone || recv.State != StateDone {
		t.Fatalf("states: %s/%s (%s/%s)", sent.State, recv.State, sent.Detail, recv.Detail)
	}
	wantPath := filepath.Join(newDL, "into-new-folder.docx")
	if recv.SavedPath != wantPath {
		t.Fatalf("saved path = %q, want %q", recv.SavedPath, wantPath)
	}
	if got := fileSHA256(t, wantPath); got != sum {
		t.Fatal("hash mismatch")
	}
	if left := partialEntries(b); len(left) != 0 {
		t.Fatalf("partials left in new folder: %v", left)
	}
	// Persisted across reload.
	if got := mustLoadStore(t, b.cfgDir).Config().DownloadDir; got != newDL {
		t.Fatalf("download dir not persisted: %q", got)
	}
}

func TestPeerOfflineThenReconnectAfterRestart(t *testing.T) {
	restoreTiming(t)
	probeIntervalReachable = 300 * time.Millisecond
	a := newHarness(t, "Alpha", harnessOpts{})
	b := newHarness(t, "Beta", harnessOpts{})
	bID := b.node.ID().DeviceID
	connectBoth(t, a, b)

	// Beta shuts down; Alpha's probes fail and the peer becomes unreachable.
	b.node.Close()
	p := a.waitPeer(bID, 4*time.Second, func(p Peer) bool { return !p.Reachable })
	if p.State != PeerStateUnreachable {
		t.Fatalf("offline peer state = %s", p.State)
	}
	// Manual peers are kept in the list while offline.
	time.Sleep(400 * time.Millisecond)
	if _, ok := a.peer(bID); !ok {
		t.Fatal("manual peer disappeared while offline")
	}

	// Beta restarts with the same identity, config, and port.
	b2 := restartHarness(t, b, harnessOpts{})
	if b2.node.ID().DeviceID != bID {
		t.Fatalf("restarted node has different identity")
	}
	p = a.waitPeer(bID, 5*time.Second, func(p Peer) bool { return p.Reachable && p.State == PeerStateUnverified })
	if !p.Manual || p.State != PeerStateUnverified {
		t.Fatalf("peer after reconnect: %+v", p)
	}
	// Transfers work again after the restart.
	path, sum := writePatternFile(t, t.TempDir(), "after-restart.bin", 1<<20, 431)
	sent, recv, _ := sendAndAccept(t, a, b2, path, 15*time.Second)
	if sent.State != StateDone || recv.State != StateDone {
		t.Fatalf("after restart states: %s/%s (%s/%s)", sent.State, recv.State, sent.Detail, recv.Detail)
	}
	if got := fileSHA256(t, recv.SavedPath); got != sum {
		t.Fatal("hash mismatch after restart")
	}
}

func TestRemovePeerOnlyForManualPeers(t *testing.T) {
	restoreTiming(t)
	a := newHarness(t, "Alpha", harnessOpts{})
	b := newHarness(t, "Beta", harnessOpts{})
	connectBoth(t, a, b)
	bID := b.node.ID().DeviceID
	if err := a.node.RemovePeer("deadbeef"); err == nil {
		t.Fatal("removed unknown peer without error")
	}
	if err := a.node.RemovePeer(bID); err != nil {
		t.Fatalf("remove manual peer: %v", err)
	}
	if _, ok := a.peer(bID); ok {
		t.Fatal("manual peer still present after removal")
	}
}

func TestStartAndStatusListenAddresses(t *testing.T) {
	a := newHarness(t, "Alpha", harnessOpts{})
	aID := a.node.ID().DeviceID
	st := a.node.Status()
	if !st.Listening || st.Port == 0 || st.RequestedPort == 0 {
		t.Fatalf("status: %+v", st)
	}
	if len(st.Addresses) == 0 || st.PrimaryAddress != st.Addresses[0] {
		t.Fatalf("addresses: %+v", st)
	}
	if st.PrimaryAddress != addrOf(a) {
		t.Fatalf("primary address = %q, want %q (loopback-only test listener)", st.PrimaryAddress, addrOf(a))
	}
	state := a.node.GetState()
	if state.Device.ID != aID || state.Device.Name != "Alpha" || state.Device.Platform != "macos" {
		t.Fatalf("state device: %+v", state.Device)
	}
	if state.Device.AppVersion != "test" {
		t.Fatalf("app version: %q", state.Device.AppVersion)
	}
	if state.Config.DeviceName != "Alpha" || state.Status.Port != st.Port {
		t.Fatalf("state mismatch: %+v", state)
	}

	// Port fallback: a second node configured with the same port must still
	// start on a different port.
	b := newHarness(t, "Beta", harnessOpts{fixedPort: a.node.Port()})
	if b.node.Port() == a.node.Port() {
		t.Fatal("second node bound the same port")
	}
	if !b.node.Status().PortFallback {
		t.Errorf("expected port fallback status")
	}
	if b.node.Status().RequestedPort != a.node.Port() {
		t.Errorf("requested port = %d", b.node.Status().RequestedPort)
	}
}

func TestSendFilesValidation(t *testing.T) {
	a := newHarness(t, "Alpha", harnessOpts{})
	b := newHarness(t, "Beta", harnessOpts{})
	connectBoth(t, a, b)
	bID := b.node.ID().DeviceID
	dir := t.TempDir()

	// Missing file.
	if _, err := a.node.SendFiles(bID, []string{filepath.Join(dir, "missing.txt")}); err == nil || !strings.Contains(err.Error(), "no longer exists") {
		t.Fatalf("missing error = %v", err)
	}
	// Empty selection.
	if _, err := a.node.SendFiles(bID, nil); err == nil {
		t.Fatal("empty selection accepted")
	}
	// Unknown peer.
	if _, err := a.node.SendFiles(strings.Repeat("cd", 16), []string{filepath.Join(dir, "x")}); err == nil {
		t.Fatal("unknown peer accepted")
	}
	// Too many files.
	many := make([]string, 0, maxFilesPerDrop+1)
	for i := 0; i < maxFilesPerDrop+1; i++ {
		p, _ := writePatternFile(t, dir, "m"+strconv.Itoa(i)+".txt", 10, int64(i))
		many = append(many, p)
	}
	if _, err := a.node.SendFiles(bID, many); err == nil || !strings.Contains(err.Error(), "too many files") {
		t.Fatalf("too many files error = %v", err)
	}
	// A file name with a newline (legal on POSIX) can't be offered.
	weird, _ := writePatternFile(t, dir, "bad\nname.txt", 10, 1)
	if _, err := a.node.SendFiles(bID, []string{weird}); err == nil || !strings.Contains(err.Error(), "can't be sent") {
		t.Fatalf("control-char name error = %v", err)
	}
	// None of the rejected calls may have queued anything on either side.
	if len(b.node.PendingOffers()) != 0 {
		t.Fatalf("rejected sends produced offers on receiver")
	}
	for _, tr := range a.node.Transfers() {
		if tr.State == StateDone {
			t.Fatalf("rejected send completed: %+v", tr)
		}
	}
}

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
