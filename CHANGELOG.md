# Changelog

All notable changes to DragZone are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses
[Semantic Versioning](https://semver.org/).

## [0.1.0] — 2026-12-25

First public release. macOS (Apple Silicon) build verified on macOS 26.5; Windows x64 build
cross-compiled from the same sources (not yet executed on Windows — see `docs/testing.md`).

### Added

- **Desktop app** (Wails v2, system webview, 11 MB `.app`, 13.7 MB `.exe`):
  - Device identity card with platform, fingerprint and copyable address; header status pill
    (`Ready to receive` / `Ready · limited discovery` / `Not listening`).
  - Nearby devices with distinct states: *Checking…*, *Not verified yet* (amber **Verify**),
    *Ready to send* + green **Verified** badge, *unreachable* with reason and **Remove** for
    manual devices; selection drives the drop target; drop directly onto a device card.
  - Drop zone with native file drop (absolute paths on macOS and Windows) and a native
    multi-file picker; drop targets map to the selected or hovered device.
  - Incoming request modal: sender, platform, fingerprint, verified/unverified pill, filename,
    size, type, full destination path, resume offset, safety note, 2-minute countdown, Accept /
    Decline; queue counter for additional requests; exit animation and toast feedback.
  - Active transfers updated in place: percent, bytes/total, speed, ETA, indeterminate states
    for queued/waiting, amber interrupted/resuming state, cancel button.
  - Session history with verified/saved/delivered/declined/failed states, reveal in
    Finder/Explorer (**Show**) and **Retry** for outgoing transfers.
  - Pairing modal with large 6-digit code, fingerprint and both-sides confirmation.
  - Settings: device name, download folder picker, *Auto-accept from verified devices* (off by
    default), appearance (System / Light / Dark), verified-device list with **Forget**.
  - Troubleshooting & diagnostics: live listener/mDNS/UDP status, copyable addresses, manual
    connect-by-address form, platform tips, **Copy diagnostics**.
  - Toast notifications with actions, accessible focus states, reduced-motion support, and
    dark/light themes; static empty states and zero idle animations.
- **Engine** (`internal/engine`, pure Go, no CGO):
  - TCP + TLS 1.3 transport with mutual self-signed Ed25519 certificates, ALPN `dragzone/1`,
    pinned device IDs and hello exchange.
  - DZP/1 protocol: framed JSON control messages and binary 256 KiB data chunks; offer / accept
    / reject / ack / end / complete / cancel / error / ping / pong / pairing messages.
  - 16 MiB windowed flow control with 1 MiB acknowledgements, 30 s write deadlines and 45 s
    stall detection; bounded buffers independent of file size.
  - SHA-256 pre-hash, incremental receiver hash, explicit completion acknowledgement; files are
    finalized atomically into the destination (POSIX hard link / Windows `MoveFileEx`
    no-replace) with `name (1)`, `name (2)` conflict suffixes and never overwrite existing files.
  - Interrupted transfers resume automatically (up to 3 attempts, same transfer ID); manual
    retry uses a fresh ID and can adopt matching partial data by sender, size and SHA-256;
    tampered partials fail integrity verification and are discarded.
  - Cancellation on both sides, including cross-connection cancel when the data socket is
    blocked (authenticated sender check) and graceful TLS close so final control frames are
    delivered.
  - Pairing with 6-digit Short Authentication String derived from the TLS exporter and both
    device IDs; trust pinned in `peers.json`; optional auto-accept only for verified devices.
  - Limits: 1 TiB max file, 64 KiB control frames, 8 pending offers, 2 active incoming
    transfers, 2 send workers, 64 queued sends, 64 concurrent connections, 32 files per drop,
    partial cleanup after 7 days.
- **Discovery**: mDNS / DNS-SD (`_dragzone._tcp`) with UDP broadcast probe/announce fallback
  and manual address entry; background reachability probing with exponential backoff and peer
  expiry; health reporting for diagnostics.
- **File safety**: offer-name validation, receiver-side sanitization (path traversal, control and
  bidi characters, Windows reserved device names, length limits), opaque byte handling, no
  execution or auto-open, temporary files kept under `<DownloadDir>/.dragzone-partial`.
- **Headless CLI** (`dragzone-cli`): JSON-lines event stream on stdout and JSON commands on
  stdin (send, accept/reject/cancel/retry, connect, peers, pair, pair_respond, untrust, state,
  quit) using the same engine; builds for macOS, Windows and Linux.
- **Tests and QA**:
  - 79 tests across identity, fsutil, proto, config, discovery and engine (unit, integration,
    raw-protocol abuse, fault injection via a TCP proxy, race-clean).
  - 6 benchmarks (hashing, TLS handshake, 8/64/512 MiB transfers, tiny-file round trip).
  - `scripts/e2e_cli.py` (two processes with real mDNS/UDP discovery), `scripts/e2e_gui.py`
    (real desktop app + CLI, 7 scenarios), `scripts/bench_cli.py` (two-process throughput/RSS).
- **Build and release**: `scripts/build_macos.sh`, `scripts/build_windows.sh` (mingw-w64
  cross-compile), `scripts/package.sh` (zips + SHA-256 sums); macOS `Info.plist` with
  `NSLocalNetworkUsageDescription` and `NSBonjourServices`; Windows icon, manifest and version
  info; GitHub Actions CI workflow.
- **Documentation**: README with screenshots, architecture and decision records, full DZP/1
  protocol specification, security model and threat analysis, verification report including
  unverified items, benchmark methodology and results, troubleshooting guidance.

### Known limitations

- Windows `.exe` compiled but not executed on Windows; real macOS ⇄ Windows / two-machine LAN
  transfers not yet validated on hardware.
- LAN-only by design: no internet, NAT traversal or relay; networks with client isolation cannot
  be traversed.
- macOS build is arm64 and ad-hoc signed (not notarized).
- No mobile clients yet, no antivirus scanning, no persistent transfer history, no installer or
  auto-update.

[0.1.0]: https://github.com/sonedxe/dragzone/releases/tag/v0.1.0
