# Architecture

DragZone is a local-first desktop file-transfer utility for macOS and Windows (the first
release), designed so that other clients (Android, iOS/iPadOS, CLI, future transports) can reuse
the protocol and engine concepts without redesign.

## 1. Goals and non-goals

**Goals**

- One simple flow: open on both devices → they find each other → drag a file → recipient accepts
  → direct transfer → verified copy saved in a dedicated folder → clear success/failure on both ends.
- Small footprint, no runtime to install, low idle cost, responsive UI during large transfers.
- Reliable, streaming, bounded-memory transfer of arbitrary binary files.
- Safe handling of untrusted peers, filenames, metadata, and resource limits.
- Clear distinction between *discovered*, *reachable*, *verified* and *ready to receive*.
- Engine independent of UI, with a documented wire protocol.

**Non-goals for this release**

- Internet-wide connectivity, NAT traversal, relays, accounts, cloud storage, synchronization,
  file browsing, chat/social features.
- Persistent transfer history or databases (session history lives in memory; only settings and
  verified-device keys persist).
- Antivirus scanning or opening received files.

## 2. Component overview

```
┌────────────────────────────── Desktop application (single binary) ─────────────────────────────┐
│  frontend/dist  (index.html · styles.css · app.js)   — vanilla JS, strict textContent usage   │
│        │ window.go.main.App.*  (bound methods, Promises)     ▲ runtime.EventsOn(events)       │
│  app.go — Wails bridge: settings, dialogs, clipboard, reveal-in-folder, drag-drop paths,       │
│           QA control endpoint (localhost only, enabled solely by DRAGZONE_QA_CONTROL)          │
│        │                                                                                       │
│  internal/engine  (no UI or Wails dependencies; used unchanged by cmd/dragzone-cli)           │
│   ├── Node ── peer table + probing, transfer store, queue + send workers, settings             │
│   ├── conn ── TLS 1.3 handshake, ALPN, hello exchange, graceful close                          │
│   ├── sender ── pre-hash, offer/accept wait, windowed streaming, auto-resume, completion wait │
│   ├── server + receiver ── incoming connections, offer policy, partial files, resume, verify   │
│   ├── pairing ── 6-digit SAS, both-sides confirmation, trust pinning                           │
│   └── events ── peers, transfer, offer, offer_closed, pair_prompt, pair_closed, status, …      │
│  internal/proto        DZP/1 frames, control messages, validation, limits                       │
│  internal/discovery    mDNS (_dragzone._tcp) + UDP broadcast announce/probe fallback (+ status)│
│  internal/identity     Ed25519 key, self-signed X.509 cert, device ID, pairing-code derivation  │
│  internal/fsutil       filename sanitization, conflict-safe atomic finalize, Documents dir      │
│  internal/config       config.json + peers.json (0600, atomic writes)                           │
└────────────────────────────────────────────────────────────────────────────────────────────────┘
```

The same engine also powers `cmd/dragzone-cli`, a headless node with a JSON-lines stdin/stdout
interface used for multi-process E2E tests, benchmarks, scripting, and as a readable reference
client for future mobile implementations.

### 2.1 Package responsibilities

| Package | Responsibility |
| --- | --- |
| `internal/identity` | Long-term Ed25519 key (32-byte seed persisted 0600), deterministic self-signed certificate (`CN=dragzone:<id>`), `DeviceID = hex(SHA-256(pub)[:16])`, strict peer-certificate verification (single self-signed Ed25519 cert, not a CA, CN bound to key), pairing SAS derivation. |
| `internal/proto` | Frame reader/writer, JSON control messages with per-type validation, data frame parsing, protocol constants and limits, transfer-ID generation. |
| `internal/fsutil` | `ValidateOfferName`, `SanitizeFileName`, length/extension-preserving truncation, Windows reserved names, conflict candidate names, atomic no-overwrite `FinalizePart` (POSIX `link(2)` / Windows `MoveFileEx` without replace), Documents directory (macOS `~/Documents`, Windows `SHGetKnownFolderPath(FOLDERID_Documents)` with fallback), atomic config writes. |
| `internal/config` | Settings (`device_name`, `download_dir`, `port`, `auto_accept_trusted`, `appearance`) and trusted peers. Env overrides `DRAGZONE_CONFIG_DIR`, `DRAGZONE_DOWNLOAD_DIR`, `DRAGZONE_PORT`, `DRAGZONE_DISCOVERY_PORT`. Corrupt config is backed up and defaults restored. |
| `internal/discovery` | mDNS registration + periodic browse (`_dragzone._tcp`), UDP broadcast announce every 2.5 s, startup probes, unicast replies, per-subsystem health status. Advisory only. |
| `internal/engine` | Everything stateful: peer reachability probing and expiry, connection establishment, transfer state machines, resume bookkeeping, pairing, policy, events. |
| `cmd/dragzone-cli` | Headless node; JSON events on stdout, JSON commands on stdin. |
| `main.go`, `app.go` | Wails options (frameless-inset macOS title bar, native drop, no Safe-Browsing lookups), bound methods, event forwarding, QA-only localhost control server. |
| `frontend/dist` | Dependency-free SPA: state mirror, incremental active-transfer cards, secure DOM construction, modals (offer, pairing, settings, troubleshooting), toasts, theming. |

## 3. Runtime design

### 3.1 Node lifecycle

`engine.New` loads config + identity, ensures `<DownloadDir>/.dragzone-partial`, binds the TCP
listener (requested port, falling back to the next 9 free ports then an OS-assigned port, with the
actual port advertised), starts discovery, and launches goroutines: accept loop, maintenance loop
(400 ms tick: probe scheduling, peer expiry), and two send workers consuming a bounded job queue.

Connections are tracked centrally so `Node.Close()` can tear everything down; shutdown resolves
remaining transfers and keeps partial incoming files for future resume.

### 3.2 Peer model (discovered ≠ reachable ≠ verified)

- **Discovered**: mDNS or UDP broadcast sighting → address `ip:port`, name, platform, version,
  sources. Discovery data is unauthenticated.
- **Reachable**: a background probe (`TLS handshake + hello`, 4 s timeout) succeeded against the
  expected device ID. Reachable peers are re-probed every 8 s; failing peers back off 2/5/10/20 s.
  Each probe enforces `expectID == authenticated certificate device ID`, so a different device
  answering at a stale address is reported as unreachable, never mistaken for the peer.
  Discovery-only peers expire after 25 s without sightings or successful probes; manual peers do
  not expire; inbound-only peers (devices that connected to us without being discoverable) expire
  after 60 s and cannot be dialed until their address is known.
- **Verified**: a trust record (device ID, name, public key, timestamp) from a completed pairing.
- **Ready**: reachable + verified. The UI derives its states (`ready`, `unverified`, `checking`,
  `unreachable`) from these flags.

Manual connections (`ConnectByAddress`) parse `host`, `host:port`, `[v6]:port` and
`dragzone://host:port`, dial with a 6 s timeout, validate the DragZone handshake and add the peer
as both-dialable and permanent for the session, with human-readable error mapping (refused,
timeout, non-DragZone service, invalid input). They need no discovery and work on networks that
filter multicast/broadcast.

### 3.3 Connection and authentication (`internal/engine/conn.go`)

Every connection—probe, transfer, pairing, idempotent completion, cross-connection cancel—is a
fresh TLS 1.3 connection with mutual self-signed Ed25519 certificates and ALPN `dragzone/1`.
`VerifyPeerCertificate` performs raw-public-key validation (`identity.ParsePeerCertificate`);
PKI verification is intentionally replaced, not disabled. After the handshake both sides send a
`hello` control frame concurrently and verify that the hello's `device_id` matches the
certificate-derived ID. For outbound connections the caller additionally supplies the expected
peer ID (from the peer table). This authenticates "this is the device with key K" for every byte
exchanged; trust decisions are separate.

### 3.4 Transfers

**Outgoing pipeline** (`SendFiles` → queue → `sendWorker` → `runSend` → `sendOnce`):

1. Validate all paths up front (regular files only, ≤ 1 TiB, valid offer names, ≤ 32 per drop,
   queue capacity) and create `queued` records.
2. Pre-hash the file (SHA-256, 1 MiB buffer, progress as `preparing`), re-stat to detect changes.
3. Up to 3 attempts with 0.8 s / 1.6 s backoff. Each attempt: dial peer, send `offer`, wait up to
   125 s for `accept`/`reject`/`complete`, stream chunks, send `end`, wait for `complete`.
4. Streaming is windowed: at most 16 MiB unacknowledged; receiver acknowledges every 1 MiB and
   at end; sender waits on acks/events/ctx with 250 ms ticks and a 45 s stall timeout. Writes have
   a 30 s deadline. This bounds memory (256 KiB chunks + 1 MiB hash + TLS buffers) and keeps
   senders honest about progress.
5. Failures are classified: retryable network errors trigger automatic resume with the **same
   transfer ID** in `interrupted` state; rejections, integrity failures, peer cancellations and
   protocol errors are terminal. After 3 failed attempts the transfer is `failed` with
   `resumable = true`; **Retry** creates a fresh ID so the receiver prompts again, while the
   receiver may adopt the old partial by SHA-256 metadata.
6. Success is only declared on `complete {saved_name}` from the receiver.

**Incoming pipeline** (`acceptLoop` → `handleIncoming` → `serverConn.serve`):

- Bounded by a 64-connection semaphore; 10 s handshake deadline, idle timeouts per state.
- An `offer` is validated (proto layer), deduplicated against in-memory records:
  - `done` + same metadata → resend `complete` (idempotent completion even if the earlier ack
    was lost);
  - `pending`/`receiving` → `reject duplicate`;
  - `interrupted` + matching metadata → auto-accept resume at the partial file's length;
  - `cancelled`/`rejected` → `reject cancelled`.
- New offers are checked against limits (2 active receives, 8 pending decisions) and planned:
  sanitized name, destination folder captured now, either a fresh partial path or adoption of an
  older partial whose sidecar matches sender + size + SHA-256.
- Policy: prompt the user (`incoming` + offer event, 120 s timeout → `reject timeout`), or
  auto-accept only when `auto_accept_trusted` is enabled and the sender is verified. Auto-accepted
  records start directly in `transferring` (no transient prompt state).
- `accept` is sent only after the partial file is ready: truncate/extend to offset, hash the
  existing prefix (so the final full-file hash covers resumed bytes), write the resume sidecar,
  then `accept {offset}`. Data frames must match ID, expected offset and size; each is written to
  the partial file and hashed incrementally; progress updates are throttled to ≤ 4/s.
- `end` requires `received == size`, `end.size == offer.size`, `end.sha256 == offer.sha256`, and
  computed hash == offered hash. Then `fsync`, close, **atomic no-overwrite finalize**, remove
  sidecar, send `complete {saved_name}`, close gracefully. Any mismatch sends `cancel` with a
  precise reason and deletes the bad partial.
- On connection loss during an active receive the partial and sidecar remain and the record
  becomes `interrupted`; a 60 s timer (`expireInterrupted`) turns it into `failed` if the sender
  never resumes (partials are still adoptable by a manual retry). Cleanup at startup removes
  partial/Sidecar files older than 7 days.

**Cancellation and final-frame delivery**

- Sender cancels while waiting for acceptance on the same connection; once bulk streaming starts
  a socket write may be blocked, so a `context.AfterFunc` expires local I/O deadlines and the
  cancel is delivered over a **fresh authenticated control connection**. The receiver applies a
  cancel only if the authenticated device ID equals the transfer's original sender.
- Receiver cancels notify the sender on the data connection and delete the partial.
- When a receiver sends a terminal frame (`cancel`, `complete`) and closes with unread data still
  in its socket, TCP would emit RST and could discard the frame. `Conn.GracefulClose` therefore
  sends a TLS `close_notify`, drains inbound briefly (≤ 1.5 s) and then closes. This was found and
  fixed via the race-detector test run (see `docs/testing.md`).

### 3.5 Pairing (SAS)

1. Initiator dials the peer (expected ID pinned), derives
   `exporter = TLS-ExportKeyingMaterial("dragzone/pairing/v1", "init|resp device IDs", 32)` and
   `code = HMAC-SHA256(exporter, "dragzone-pair-code-v1|init|resp") mod 1e6` formatted `ddd ddd`.
2. `pair_begin {session_id}` carries the initiator's session ID so both sides share it.
3. Responder derives the same code from its end of the same TLS connection and shows a prompt.
   Neither side can finish alone: each must call `pair_confirm {code}` after its user confirms.
4. On receiving the peer's confirmation each side checks its code against its own; a mismatch
   fails both sides (`code_mismatch`). When both confirmations are exchanged, each side stores the
   peer's device ID, name and Ed25519 public key in `peers.json` and emits `pair_closed ok`.
5. Cancellation/decline/connection loss clean up prompts and sessions. Trust persists across
   restarts; `UntrustPeer` removes it and the device reverts to *unverified*.

### 3.6 Events and UI mirror

The engine emits immutable snapshots (`peers`, `transfer`, `offer`, `offer_closed`, `pair_prompt`,
`pair_closed`, `status`, `config`, `trusted`). `app.go` forwards them with
`runtime.EventsEmit`. The frontend keeps a mirror and:

- updates active-transfer cards **in place** (progress events arrive ≤ 4/s; rebuilding DOM would
  lose focus/hover);
- rebuilds recent history only when terminal state changes (and every 30 s for relative times);
- constructs all peer-influenced strings (names, filenames, paths, error messages) with
  `textContent` — never `innerHTML` — so a hostile device name or filename cannot inject markup;
- loads state once with `GetState()` (covers events emitted before listeners attach);
- has no framework, no build step, no external network requests, and a CSP meta tag.

The UI has no idle animations (a pulsing status dot and radar rings were removed after measuring
idle CPU at ~28 % across WebKit processes; static styling brought it to ~3 %).

## 4. Decisions and alternatives

### 4.1 Language: Go (chosen) vs Rust

- **Go**: single static binaries, excellent stdlib for TCP/TLS 1.3 (`crypto/tls` has Ed25519
  support and keying-material exporters), simple concurrency for streaming and bounded workers,
  first-class cross-compilation (`GOOS=windows` from macOS in seconds), mature testing and race
  detector, and both desktop-shell ecosystems considered (Wails, Fyne) are Go. Memory footprint
  of the headless node is ~20 MB.
- **Rust**: comparable safety and performance, but heavier compile times, a broader set of crates
  for TLS/QUIC/UI to vet, and cross-compiling a desktop shell to Windows from macOS is more
  involved. Nothing in the requirements demands Rust's advantages over Go for an I/O-bound,
  TLS-protected LAN transfer utility.
- **Node/Electron, Python**: require bundling or installing a runtime and a large dependency tree
  for a small utility; Electron's footprint alone exceeds DragZone's by an order of magnitude.

### 4.2 Desktop shell: Wails v2 (chosen) vs Tauri / Fyne / Flutter / native

- **Wails v2.17.4**: Go backend bound directly to a system webview (WKWebView on macOS, WebView2
  on Windows). No Node.js at runtime, no frontend build needed for vanilla JS, native **file
  drop with absolute paths** on both platforms (`EnableFileDrop` + `runtime.OnFileDrop`), native
  open dialogs (multi-file), hidden-inset macOS title bar, single ~11 MB `.app`. Verified in this
  environment: `wails build` for macOS and a working `windows/amd64` cross-build using mingw-w64
  in ~3 s.
- **Tauri (Rust)**: strong option with a similarly small shell, but combining it with the chosen
  Go engine would mean two toolchains and an IPC boundary; a pure-Rust stack was rejected above.
- **Fyne (Go)**: pure Go and cross-compilable, but its custom-drawn widget toolkit gives less
  design control for a polished, typographically rich UI and its accessibility is weaker than a
  real webview. We wanted native drag-and-drop of large files *and* a high-quality UI; Wails
  provides both.
- **Native SwiftUI + WinUI/WPF**: the best possible platform polish, but two separate UIs, no
  Windows toolchain available here to build/verify the second, and far more code to maintain.
- **Flutter desktop**: bundles its own rendering engine (larger footprint), needs the Flutter
  toolchain for both targets, and again splits the codebase from the Go engine.

### 4.3 Transport: TCP + TLS 1.3 + DZP/1 (chosen) vs QUIC / WebRTC / custom

- **TCP** already provides reliable, ordered, congestion-controlled byte delivery. File transfer
  needs an application protocol on top regardless (offer, accept, framing, progress, cancel,
  resume, verification, completion), so the simplest reliable choice is TCP plus a compact
  application protocol.
- **TLS 1.3** is a mature, audited implementation in Go's standard library; Ed25519 certificates
  are tiny, handshake is one RTT (~0.5 ms locally), and the exporter API gives channel binding for
  pairing without inventing crypto. Using system trust stores would be meaningless for
  self-signed device identities, so certificates are validated as raw device keys.
- **QUIC** would add stream multiplexing and faster connection setup, but the Go QUIC stacks are
  third-party, UDP throughput on some Wi-Fi/firewall setups is throttled or blocked, and we do
  not need independent streams (transfers use one connection each, concurrency is bounded
  elsewhere). It remains a candidate for a future mobile-oriented transport behind the transport
  interface; nothing in DZP/1 depends on TCP specifics.
- **WebRTC data channels** are designed for internet peer connectivity (ICE/STUN/TURN) and add
  heavy dependencies, signalling and, with TURN, a relay dependency — out of scope for a LAN-first
  release with "no mandatory relay". Worth revisiting only if an internet mode is pursued.
- **Custom transport (raw UDP, FEC, etc.)** would re-implement reliability and congestion
  control with worse security and no evidence of benefit on a LAN; rejected.
- **Custom application protocol over TLS/TCP**: yes — but deliberately minimal (five-byte frame
  header, JSON control messages, binary data frames). No custom cryptography.

### 4.4 Discovery: mDNS + UDP broadcast fallback + manual (chosen)

- **mDNS/DNS-SD** (`_dragzone._tcp`) is the standard zero-configuration mechanism on macOS and
  Windows and is implemented in-process with `grandcat/zeroconf` (no Bonjour dependency).
- **UDP broadcast probes/announcements** add a second automatic path for networks/apps where
  multicast is filtered; probes get immediate responses so devices starting in any order appear
  quickly.
- **Manual address entry** is always available; discovery only provides hints and every hint is
  verified by an authenticated TLS handshake.
- Bluetooth/AirDrop-style transports and cloud rendezvous were rejected as unnecessary scope.

### 4.5 Identity, trust and file safety

- **Ed25519 raw-public-key TLS with explicit SAS pairing** rather than TOFU-only: TOFU silently
  trusts the first responder; SAS lets two devices prove to their users that they share the same
  session. No passwords/accounts; codes are session-bound by the TLS exporter.
- **Pre-hash + full-file verify at receiver + explicit complete ack**: the sender never claims
  success after merely writing bytes to a socket. Pre-hashing enables resume offsets and file
  size/SHA display before acceptance.
- **Same-ID automatic resume (3 attempts) + fresh-ID manual retry adopting partials by
  SHA-256**: automatic resume is bounded and invisible; manual retry re-prompts for safety while
  still reusing verified partial data.
- **No overwrite, sanitize at the receiver**: the sender validates the name as a base filename;
  the receiver sanitizes independently and never trusts it for paths or overwrite decisions.

## 5. Extending to mobile clients

What a mobile client needs to interoperate with a DragZone desktop node:

1. **Discovery:** browse `_dragzone._tcp` TXT (`id, name, platform, ver, proto=1`) — or use manual
   address entry.
2. **Identity:** an Ed25519 key pair; device ID = `hex(SHA-256(pub)[:16])`; self-signed X.509
   certificate with `CN=dragzone:<id>` and TLS client/server auth EKUs. Platform strings:
   `macos`, `windows`, `linux`, `android`, `ios`.
3. **Transport:** TCP, TLS 1.3, ALPN `dragzone/1`, mutual certs, `hello` exchange validating
   `hello.device_id == cert device ID`.
4. **Protocol:** implement the control/data frames in [protocol.md](protocol.md): offers and
   acceptance, data frames with offset validation, acks every ≤ 1 MiB, `end` with SHA-256,
   `complete`, `cancel`, pairing frames.
5. **Reference:** `cmd/dragzone-cli` (≈380 lines) demonstrates discovery-less and network use of
   every engine operation. Running the engine on Android/iOS via `gomobile` is also feasible since
   `internal/engine`, `proto`, `discovery`, `identity` and `fsutil` are pure Go with no UI or CGO
   dependencies (only `fsutil_windows.go` and `discovery/udp_windows.go` are platform-specific).

The protocol keeps transfer logic independent of transport framing so a future QUIC/WebRTC
transport can reuse the same state machines.

## 6. Build and packaging

- **macOS:** `wails build -s -skipbindings -trimpath` compiles a universal Go binary with
  `-tags desktop,production`, embeds `frontend/dist` and `build/appicon.png` (converted to
  `iconfile.icns`), renders `build/darwin/Info.plist` (bundle ID `com.dragzone.desktop`, minimum
  macOS 11, `NSLocalNetworkUsageDescription`, `NSBonjourServices = _dragzone._tcp`), and ad-hoc
  signs (`codesign -s -`). Not notarized (no Developer ID in this environment).
- **Windows:** the same command family cross-compiles with mingw-w64; Wails generates
  `build/windows/icon.ico`, version info and a per-monitor-V2 DPI-aware manifest. The resulting
  PE32+ GUI executable statically includes the Go runtime and the pure-Go WebView2 loader.
- **CLI:** `go build ./cmd/dragzone-cli` for each target (CGO not required).
- **QA hooks:** `DRAGZONE_QA_CONTROL=127.0.0.1:<port>` exposes a localhost-only JSON endpoint used
  by `scripts/e2e_gui.py`; `DRAGZONE_LISTEN` can restrict the listener to loopback for tests. Both
  are inert unless set. `DRAGZONE_CONFIG_DIR`, `DRAGZONE_DOWNLOAD_DIR`, `DRAGZONE_PORT`,
  `DRAGZONE_DISCOVERY_PORT` exist for tests and power users.
