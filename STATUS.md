# DragZone — Project Status

> Last checkpoint: development paused by user. This file is the resume point.

## What DragZone is

A lightweight, local-first desktop file-transfer utility: open the app on two devices on the same LAN, discover each other automatically, drag a file in, the receiver explicitly accepts, the file streams directly peer-to-peer, is SHA-256 verified on both ends, and is saved atomically into `Documents/DragZone` (or the configured folder). No accounts, no cloud, no relay, no database.

## Stack decision (de-risked and validated)

- **Engine:** pure Go (`internal/*`), no CGO. Cross-compiles everywhere.
- **Desktop shell:** Wails v2.17.4 (system webview: WKWebView on macOS, WebView2 on Windows). No Node.js at runtime, no frontend build step (static HTML/CSS/JS in `frontend/dist`).
- **macOS build:** verified — `wails build` produces a ~7.6 MB `.app` spike in ~13 s.
- **Windows build (cross-compiled from this Mac):** verified with the spike — `CGO_ENABLED=1 GOOS=windows GOARCH=amd64 CC=x86_64-w64-mingw32-gcc CXX=x86_64-w64-mingw32-g++ wails build -platform windows/amd64 …` produced a PE32+ `.exe` in ~10 s. `mingw-w64` is installed via Homebrew. A Windows `.exe` has **not been run on Windows** (no Windows host available).
- **Toolchain present on this machine:** Go 1.26.2, Wails CLI v2.17.4 (`~/go/bin/wails`), Xcode 26.2, mingw-w64 14, Node 24 (not needed by the app), ffmpeg/imagemagick for QA assets.

## Architecture / layout (current)

```
go.mod / go.sum                 module dragzone (Go 1.26)
internal/identity/              Ed25519 device identity, self-signed TLS cert, device ID, pairing code (SAS) derivation + tests (passing)
internal/fsutil/                filename sanitizer, offer-name validation, conflict-free atomic finalize (POSIX hardlink / Windows MoveFileEx), Documents dir (macOS/Linux + Windows KnownFolder) + tests (passing)
internal/proto/                 DZP/1 framing (length+type+payload), control JSON messages, data frames, validation, limits + tests (passing)
internal/config/                config.json + peers.json (trusted devices) stores, env overrides, validation + tests (passing)
internal/discovery/             mDNS (_dragzone._tcp via grandcat/zeroconf) + UDP broadcast probe/announce fallback (same-port reuse, loopback) + tests (passing, incl. real mDNS and UDP on this Mac)
internal/engine/                Node, peers/probing, authenticated Conn (TLS 1.3 mutual self-signed certs, ALPN "dragzone/1", hello), sender, receiver/server, resume, pairing, events
```

### Wire protocol (DZP/1) — implemented

- Transport: TCP + TLS 1.13? **TLS 1.3**, mutual auth with self-signed Ed25519 certs (no PKI), ALPN `dragzone/1`, custom `VerifyPeerCertificate` validating self-signed Ed25519 cert + CN `dragzone:<deviceID>`; hello message exchanged both ways and matched to cert device ID. Device ID = first 16 bytes of SHA-256(public key) (32 hex).
- Frames: `uint32 length | uint8 type | payload` (big-endian). Type 1 = JSON control (≤ 64 KiB), type 2 = data (16-byte transfer ID + uint64 offset + ≤ 256 KiB chunk).
- Control messages: hello, offer, accept (with resume offset), reject, ack, end, complete, cancel, error, ping/pong, pair_begin/pair_confirm/pair_cancel/pair_result.
- Flow control: 16 MiB unacked window, acks every 1 MiB, 250 ms wait polling, 45 s stall timeout, 30 s write deadline.
- Integrity: sender computes full SHA-256 before offer; receiver hashes incrementally; finalizes only after size + hash + `end` message match; explicit `complete` ack required before sender shows success. Partial files written in `<DownloadDir>/.dragzone-partial/<id>.part` + `.json` metadata sidecar, finalized atomically with no-overwrite conflict suffixing ` (1)`, ` (2)`.
- Resume: same transfer ID auto-resume (up to 3 send attempts, backoff 0.8 s/1.6 s) with receiver re-offering offset from existing partial; manual retry creates a fresh ID that can adopt a matching partial by sender+size+SHA-256; tampered partial caught by full-file hash.
- Duplicate handling: completed offer re-answered with `complete`; duplicate pending/active → `reject duplicate`; interrupted ID → resume accept.
- Limits: 1 TiB max file, 64 KiB control, 256 KiB chunks, 8 pending offers, 2 active incoming, 2 send workers, 64 concurrent connections, 64 queued sends, 32 files per drop.
- Cancellation: sender cancel uses same-conn frame while waiting, and a fresh control connection when the data socket may be blocked; receiver verifies the authenticated sender device ID before applying cross-connection cancel; receiver cancel notifies sender and deletes partial.
- Pairing/trust: 6-digit SAS from TLS exporter (`ExportKeyingMaterial("dragzone/pairing/v1", init|resp IDs)`) + HMAC, shown on both devices; both users must confirm; trusted Ed25519 keys stored in `peers.json`; optional auto-accept for trusted devices only (default off).
- Discovery: mDNS service `_dragzone._tcp` TXT `id,name,platform,ver,proto,`; UDP broadcast announce/probe every 2.5 s (directed broadcasts + 127.0.0.1 + limited broadcast, reuse addr/port for multiple instances); manual connect `host[:port]`.
- Peer states: ready (reachable+trusted), unverified (reachable), checking, unreachable; probe every 8 s while reachable, backoff 2/5/10/20 s when failing; discovery-only peers expire after 25 s without sightings/probe success; manual peers persist; inbound-only peers expire after 60 s.

### Engine test status

- `internal/identity`, `internal/fsutil`, `internal/proto`, `internal/config`, `internal/discovery`: **all passing**.
- `internal/engine` (executed so far, all passing):
  - `TestBasicTransferBothDirections` (0 B, 13 B, 1 KiB, 2 MiB, 9 MiB, both directions, hashes verified, partials empty)
  - `TestOfferDeclined`, `TestOfferTimeoutAutoRejects`, `TestExistingFileConflictGetsSuffix`, `TestFileNameSanitizationOnReceive`
  - `TestAutoResumeAfterConnectionDrop` (18 MiB cut of 40 MiB, attempt 2)
  - `TestAutoResumeTwiceUsesThreeAttempts`
  - `TestResumeExhaustedThenManualRetryContinuesFromPartial` (new ID adopts partial)
  - `TestSenderCancelWhileWaitingForAcceptance`, `TestSenderCancelDuringTransferOverSlowLink`, `TestReceiverCancelDuringTransfer`, `TestWriteFailureKeepsPartialAndManualRetryResumes`
  - `TestPausedLinkBackpressureKeepsInflightBounded`, `TestSlowLinkReportsProgressAndCompletes` (18 MiB @ 6 MiB/s link ≈ 2.2 s, speed/ETA reported)
  - `TestSourceFileCorruptedAfterHashIsRejectedByIntegrityCheck`
  - `TestCancelQueuedOrPreparingTransfer`, `TestLargeFileStreamingKeepsMemoryBounded` (192 MiB)
- `internal/engine/raw_test.go`: **just written, NOT yet compiled/run**. Known fix needed before running:
  - `TestRawOfferWithTraversalNameIsRejected` ends with a fresh valid offer and then wrongly calls `rawReadType(..., proto.TypeError)` — replace the last 3 lines with a check that the fresh offer is simply accepted as pending (e.g. `b.waitOffer(id, 2*time.Second)` + decline) after capturing the fresh offer ID.
  - Verify `rawReadType` skips acks/pings as intended and unused imports are removed.
- `internal/engine/pair_test.go` and `node_test.go` are **not written yet** (pairing/trust/auto-accept, discovery end-to-end via UDP & mDNS, manual-connect error cases, peer expiry/reconnect, identity mismatch, settings updates, inbound-only peers).

## Known defects / open items

1. `raw_test.go` compile/finish as noted above.
2. Speed meter shows occasional inflated sample right after a blocking write (test logs peak 62 MiB/s on a throttled link); acceptable for UI but could be smoothed (time-based EWMA/ticker).
3. Cross-connection cancel path and same-connection cancel path are implemented; rerun the full suite with `-race` once tests are added.
4. `ConnectByAddress` allows one-directional manual sending (device that dials can send; the other side sees the dialer as inbound-only). UI should explain/handle with the improved error from `SendFiles`.
5. mDNS/UDP on macOS 15+ may trigger the OS "Local Network" permission prompt for the bundled `.app`; document in troubleshooting and verify when the real app runs.
6. `go vet ./...` passes for `internal/...`; run `go vet ./...` after UI/CLI added.

## Remaining work (in order)

1. Finish & run raw protocol tests, then pairing/trust tests, discovery end-to-end, peer lifecycle, settings, identity-mismatch tests; run `go test -race ./...`.
2. `cmd/dragzone-cli`: headless node for dev/QA/mobile-reference: `run` (config dir, name, listen, policy ask/accept/reject, optional discovery), useful for real two-process/GUI E2E and benchmarks.
3. Wails desktop app: `main.go`, `app.go` (bind engine methods/events to runtime.EventsEmit, file dialog, folder dialog, clipboard, open download folder, `OnFileDrop` with x,y,paths), `wails.json`, `build/` assets (app icon, Info.plist metadata, Windows manifest/info).
4. Frontend (`frontend/dist/index.html`, `app.css`, `app.js`, inline SVG icons; no build step):
   - frameless/inset title bar (drag region), device identity + Ready status, nearby devices list with peer states/trust badges/Verify/Forget/Remove, Connect-by-address, drop zone (plus drop onto peer card + Browse files), transfers list (progress, speed, ETA, cancel, retry), recent history with verified badges + Show in folder, incoming offer modal (sender, filename, size, trusted/unverified fingerprint, destination, safety note, Accept/Decline with countdown), pairing dialog (6-digit SAS), settings modal (device name, download folder, auto-accept trusted toggle, appearance System/Dark/Light), troubleshooting/diagnostics modal (addresses, port, mDNS/UDP health, IP connect form, firewall/guest-network/client-isolation tips, copy diagnostics), toasts, empty states, keyboard/ARIA.
   - Auto light/dark theme via CSS vars + config appearance.
5. Run the real app on macOS; capture screenshots (`screencapture -l<windowid>` or full screen) of every state; inspect and fix visual defects. Drive states via a `--qa`-style localhost control API or manual automation; at minimum verify real drag-drop (CGEvent/AppleScript) or document precisely what was/wasn't verified.
6. Real two-process tests: GUI app ↔ CLI node transfers (receive/send), large file, resume, cancel, pairing/auto-accept.
7. Benchmarks & perf report: loopback TCP throughput, CPU, memory (idle + 1 GiB transfer), app idle RSS/CPU/startup; compare against options qualitatively; write `docs/benchmarks.md`.
8. Build release artifacts: macOS `.app` (self-signed) + zip/dmg; Windows `.exe` (cross-compiled, icon/manifest; optionally NSIS), checksum; document build scripts in `scripts/`.
9. Documentation: `README.md` (install/run macOS & Windows, usage, limitations, verification status), `docs/architecture.md` (with ADR rationale: Go+Wails vs Fyne/Tauri/Electron/Flutter/Rust), `docs/protocol.md`, `docs/security.md` (threat model, SAS pairing, no secrecy claims beyond TLS), `docs/testing.md`, `docs/troubleshooting.md`. Update `STATUS.md`.
10. Final report: what's implemented, how to install/run per platform, tested scenarios, integrity/reliability/perf results, protocol/transport rationale, custom protocol experiment conclusion, unverified items (Windows runtime, cross-OS real hardware).

## Exact resume commands

```bash
cd /Volumes/ARIA/Repositories/dragzone
export PATH="$(go env GOPATH)/bin:$PATH"   # wails CLI
go build ./internal/... && go vet ./internal/...
go test ./internal/identity ./internal/fsutil ./internal/proto ./internal/config ./internal/discovery
go test ./internal/engine -run 'TestRaw' -v        # after fixing raw_test.go tail
go test -race ./internal/...                        # full suite
# macOS app build:
wails build -s -skipbindings -clean -trimpath      # (once main.go/app.go/frontend exist)
# Windows cross-build:
env CGO_ENABLED=1 GOOS=windows GOARCH=amd64 CC=x86_64-w64-mingw32-gcc CXX=x86_64-w64-mingw32-g++ \
  wails build -platform windows/amd64 -s -skipbindings -clean -trimpath
```

## Useful environment facts

- Repo: `/Volumes/ARIA/Repositories/dragzone` (git initialized; see `git log`). No remote.
- Wails v2.17.4 runtime notes: `EnableFileDrop` in `DragAndDrop` options; JS side `window.runtime.OnFileDrop(cb, useDropTarget)`; drop-target CSS custom property default `--wails-drop-target: drop`; `TitleBarHiddenInset` available via `mac.Options{TitleBar: &mac.TitleBar{HiddenInset: true}}`; Linux/Windows options in `pkg/options/windows`.
- Screen capture works: `screencapture -x file.png` (2560×1440 main display; busy desktop, so capture app window by window ID or move it).
- Wails spike at `/tmp/dztest/hello` (can be deleted).
- `go get golang.org/x/net@latest` was required because zeroconf's old x/net doesn't link on Go 1.26.
