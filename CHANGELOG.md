# Changelog

All notable changes to DragZone are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses
[Semantic Versioning](https://semver.org/).

## [0.2.0] — 2026-12-25

Feature release focused on the things noticed while testing v0.1.0 on real Mac + Windows devices.
The wire protocol (DZP/1, v1) is unchanged, so 0.1.0 and 0.2.0 interoperate. Under SemVer 2.0.0
this is a MINOR bump (new functionality, backwards compatible); a fix-only release would be
0.1.1. From 0.2.0 onward updates install in one click inside the app.

### Added

- **Persistent transfer history.** Finished transfers are saved locally to
  `<ConfigDir>/history.json` (0600, metadata only) and restored into the Recent list on every
  launch, with day-aware timestamps (`just now`, `12 min ago`, `yesterday`, `Dec 25`). Retry works
  for restored outgoing transfers (the original local path is kept for that purpose). Completed
  incoming transfers restored from history are still acknowledged idempotently if a sender
  re-offers the same transfer ID after a restart.
- **Clear history**: new *Clear* button next to *Open download folder*; removes finished
  transfers from the list and from `history.json` (active transfers untouched).
- **One-click in-app updates** (macOS and Windows):
  - Checks GitHub Releases (`/releases/latest`) in the background ~2.5 s after startup and on
    demand via *Settings → About & updates → Check for updates*; can be disabled with
    *Check for updates automatically* (`check_for_updates` in `config.json`).
  - A subtle **Update vX.Y.Z** pill appears in the title bar (not a banner pushing content).
    Clicking it opens a **Software update** dialog showing the installed version → available
    version, release date, package size, target platform, the release notes ("What's new"), and
    **Later / Release notes / Update now**. During installation it shows live progress
    (download %, verifying, preparing, installing, restarting) and the title-bar pill reflects
    progress too.
  - The update package is downloaded to `<ConfigDir>/updates/`, verified against the release's
    `SHA256SUMS.txt` (and the GitHub API asset digest when present) before anything is unpacked,
    extracted with zip-slip/symlink/size protections, and on macOS additionally verified with
    `codesign --verify --deep --strict`.
  - macOS: the `.app` bundle is swapped by a detached helper after the old process exits (with
    rollback and backup cleanup) and relaunched. Running from a read-only location or Gatekeeper
    App Translocation is detected and explained instead of failing silently.
  - Windows: `DragZone.exe` is renamed aside, the new executable moved into place (with rollback
    on failure), and the new version started; leftovers (`.old`/`.new`) are cleaned on the next
    start.
  - macOS packages are preferred as `DragZone-<ver>-macos-universal.zip` (Apple Silicon + Intel);
    architecture-specific packages are used as a fallback. Releases without a checksum manifest
    are never installed automatically.
- **Folders are compressed to ZIP and sent.** Dropping (or passing to `SendFiles` / the CLI) one
  or more folders now creates a streaming ZIP archive with progress shown in the transfer card
  (“Compressing folder to ZIP… 42% of 1.2 GB”) and sends the archive as `<Folder>.zip`; the
  receiver accepts it like any other file. Includes nested folders, empty directories, hidden
  files and Unicode names; already-compressed formats (jpg, mp4, zip, glb, …) are stored without
  deflate; symlinks to files are followed, directory symlinks and special files are skipped.
  Limits: 100,000 items / 512 GiB uncompressed. The temporary archive lives in the OS temp folder
  and is removed on completion, failure or cancellation. Retry re-creates the archive.
- **App info in Settings → About & updates**: app logo, current version, protocol (`DZP/1`),
  platform and architecture (`macOS · Apple Silicon (arm64) · Universal`, `macOS · Intel
  (x86_64) · Universal`, `Windows · x64`), and a *What's new in vX.Y.Z* expandable panel with the
  bundled release notes for the running version (or the latest release notes when already on the
  latest version).
- **Universal macOS build**: `DragZone.app` now contains both `arm64` and `x86_64` slices
  (`lipo`), and `dragzone-cli` is universal too. The macOS artifact is renamed
  `DragZone-<ver>-macos-universal.zip`.
- `internal/sysopen`: platform-specific folder/file revealing and URL opening.
- `scripts/e2e_update_macos.py`: reproducible end-to-end updater test (builds a fake 0.99.0
  release, serves a local GitHub-shaped feed, updates the real app, verifies relaunch, signature
  and universal slices).
- 26 new tests (105 total): history persistence/corruption/bounds/clear/retry-after-restart,
  folder ZIP contents/limits/cancel/retry/progress, updater version comparison/asset selection
  (universal preference + fallback)/download verification/tamper rejection/zip extraction safety,
  app-update settings.

### Changed

- `Recent` history is no longer session-only; the README, security model and benchmarks document
  what is stored locally and the single external request (GitHub Releases update check).
- Drop zone reads “Drop files or folders to send”.
- Settings groups are reorganized: *About & updates* now holds app info, release notes, manual
  update check, automatic-check toggle and version status.
- Version is injectable at build time (`-X dragzone/internal/version.Version=…`) and documented
  in `docs/releasing.md` together with the versioning policy.

### Fixed

- **“Show” in Recent now selects the exact file in Windows Explorer.** The previous
  `explorer /select,<path>` invocation let Go quote the whole switch+path argument, which Explorer
  mis-parses and falls back to opening the default Documents folder. The command line is now
  built explicitly as `explorer.exe /select,"<path>"`. If the file no longer exists, its containing
  folder is opened with a clear message (macOS Finder behavior unchanged: `open -R`).
- Update UI stays idle-free like the rest of the app: the title-bar pill and dialog are static
  at rest; only the indeterminate progress bar animates while an update step is running.
- `docs/testing.md` now records the user-reported v0.1.0 Windows smoke test (LAN transfer works;
  “Show” opened Documents only) separately from this repository's own automated evidence.

[0.2.0]: https://github.com/sonedxe/dragzone/releases/tag/v0.2.0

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
