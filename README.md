# DragZone

[![CI](https://github.com/sonedxe/dragzone/actions/workflows/ci.yml/badge.svg)](https://github.com/sonedxe/dragzone/actions/workflows/ci.yml)
[![Latest release](https://img.shields.io/github/v/release/sonedxe/dragzone?sort=semver)](https://github.com/sonedxe/dragzone/releases/latest)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Platforms](https://img.shields.io/badge/platforms-macOS%20%7C%20Windows-6b9aff)](#installing-and-running)

**Private, direct file transfer between your own computers on the same network.**

Open DragZone on two computers, drop a file, accept it on the other side, and get an intact,
verified copy in `Documents/DragZone`. No accounts, no cloud, no USB drive, no relay — the bytes
go straight from one device to the other over your local network, encrypted with TLS 1.3.

Built for **macOS ⇄ Windows** on the same LAN, with a platform-neutral Go engine and a documented
wire protocol (`DZP/1`) designed to be reused by future mobile clients.

> **Download ready-to-run builds:** see [`release/`](release/) in this repository or the
> [latest GitHub release](https://github.com/sonedxe/dragzone/releases/latest) (attached zips +
> `SHA256SUMS.txt`). Release notes: [CHANGELOG.md](CHANGELOG.md).

| Dark | Light |
| --- | --- |
| ![Main window, verified peer ready](docs/screenshots/04-verified-ready.png) | ![Light theme](docs/screenshots/10-light-theme.png) |

| Incoming request | Live progress |
| --- | --- |
| ![Incoming file request](docs/screenshots/02-incoming-offer-unverified.png) | ![Transfer in progress](docs/screenshots/07-transfer-in-progress.png) |

More screenshots: [pairing code](docs/screenshots/03-pairing-code.png),
[settings](docs/screenshots/05-settings.png),
[troubleshooting](docs/screenshots/06-troubleshooting.png),
[delivered toast](docs/screenshots/08-delivered-toast.png),
[unreachable peer + error](docs/screenshots/11-peer-unreachable-error.png),
[light offer modal](docs/screenshots/09-offer-light-theme.png),
[auto-accepted file](docs/screenshots/12-auto-accepted-received.png).

---

## How it works

1. Open DragZone on both computers. They discover each other automatically on the local network
   (mDNS/Bonjour, with a UDP broadcast fallback).
2. The **Nearby devices** panel shows each device and its state:
   - **Ready to send** + green **Verified** badge — reachable and identity-verified by pairing.
   - **Not verified yet** — reachable, but its identity has not been confirmed (amber **Verify** button).
   - **Checking…** / **Connection refused / No response** — not reachable right now.
   The header pill shows whether *this* device is **Ready to receive**; click it (or the address
   chip) to copy this device's address for manual connections.
3. Select a device (click it) and drop files onto the drop zone — or drop files directly onto the
   device card you want, or click **Browse files**. Drag-and-drop passes the real file paths from
   Finder/Explorer; files are streamed, never loaded into memory.
4. The receiving computer shows an **Incoming file** request with sender, filename, size, file
   type, destination and safety information:
   - **Verified device** (green) — this device's key was confirmed via pairing.
   - **Unverified device** (amber) — fingerprint shown; accept only if you expect it.
   The request can be **Accepted** or **Declined** and expires after 2 minutes.
5. If accepted, the file streams directly to the receiver with live progress, speed and ETA.
   The receiver verifies the full-file **SHA-256**, finalizes the file atomically, and sends an
   explicit completion acknowledgment. Only then do both sides report success.
6. Files are saved to **Documents/DragZone** on macOS and Windows (or a folder you choose in
   Settings). Existing files are **never overwritten** — conflicts become `report (1).pdf`,
   `report (2).pdf`, … Partial/failed downloads never appear in the destination folder.
7. Both sides get a clear notification: success, declined, cancelled, interrupted or failed,
   plus a session history with **Show** (reveal in Finder/Explorer) and **Retry**.

### Verifying a device (pairing)

A device appearing in the list does not mean it is trusted — discovery is only a hint. Click
**Verify** on an unverified device. Both computers display the same 6-digit code derived from the
TLS session and both device keys. If the codes match on both screens, confirm on both; each device
then pins the other's Ed25519 key. From then on the device is **Verified** and shows **Ready**.
If the codes differ, cancel — someone may be impersonating the device.

Optional: **Auto-accept from verified devices** (Settings, off by default) skips the accept prompt
only for devices you have verified. Unverified devices always ask.

### When devices can't find each other

Discovery and direct connections depend on the network. Guest Wi-Fi, "client isolation", VPNs,
and host firewalls can block them. DragZone never silently changes firewall settings and never
falls back to a cloud relay. Instead:

- The **Troubleshooting & diagnostics** view (lifebuoy icon) shows listener status, mDNS/UDP
  health, every usable local address, and platform-specific tips; **Copy diagnostics** produces a
  text report you can paste into a message.
- **Connect by address** lets you enter the other device's IP (and port if shown), e.g.
  `192.168.18.7` or `192.168.18.7:47833`. For two-way manual sending, enter this device's address
  on the other computer as well.
- On first launch macOS asks for **Local Network** access and whether DragZone may **accept incoming
  connections** — both must be allowed. Windows Firewall asks to allow DragZone on **Private**
  networks.

See [docs/testing.md](docs/testing.md) for exactly what was verified and what was not.

---

## Installing and running

### macOS (built and verified here: Apple Silicon, macOS 26.5)

Release artifact: `release/DragZone-0.1.0-macos-arm64.zip` (or the asset on the GitHub release page)

1. Unzip, move **DragZone.app** to `/Applications` (or anywhere you like).
2. First launch: because the app is ad-hoc signed (not notarized with an Apple Developer ID),
   Gatekeeper will block a normal double-click. Open **System Settings → Privacy & Security** and
   click **Open Anyway** for DragZone (or right-click the app → **Open**).
3. Click **Allow / Permitir** on the two macOS prompts: let DragZone find devices on local
   networks, and accept incoming connections (firewall).
4. Open DragZone on the second computer and follow [How it works](#how-it-works).

Requirements: macOS 11+ (Apple Silicon for this artifact; Intel can be built from source with
`wails build -platform darwin/amd64`). First launch creates its identity and settings in
`~/Library/Application Support/DragZone/`.

### Windows (cross-compiled from macOS; **not yet run on a Windows machine**)

Release artifact: `release/DragZone-0.1.0-windows-amd64.zip`

1. Unzip `DragZone.exe` and run it (portable, no installer required).
2. Windows 10/11 ships Microsoft Edge WebView2 Runtime (required to render the UI).
3. If Windows Defender SmartScreen warns about an unrecognized app (the binary is not code-signed),
   choose **More info → Run anyway**.
4. When Windows Security Firewall asks, allow DragZone on **Private** networks so other devices can
   reach it. On first launch accept the prompt for local network discovery.
5. Settings and identity live in `%AppData%\DragZone\`; received files go to
   `%USERPROFILE%\Documents\DragZone` (resolved through the Windows Known Folder API, so redirected
   Documents folders such as OneDrive are honored).

> **Honest status:** the Windows `.exe` is produced by cross-compiling the same Go engine and UI
> tested on macOS, and Windows-specific code paths (Known Folder lookup, `MoveFileEx` no-overwrite
> finalization, UDP socket options, Win32 window options, Wails WebView2 backend) compile cleanly.
> The artifact has **not** been executed on Windows hardware in this environment. See
> [docs/testing.md](docs/testing.md#not-verified).

### Command-line node (optional, for scripting and testing)

`build/bin/dragzone-cli` (macOS) / `dragzone-cli.exe` is a headless DragZone node speaking
newline-delimited JSON on stdin/stdout. It uses the exact same engine.

```sh
dragzone-cli run --name "Lab Mac" --download-dir ~/Downloads/DragZone --policy ask
# stdout: one JSON object per event (ready, peers, offer, transfer, pair_*)
# stdin:  {"cmd":"send","to":"Lab Mac","paths":["/abs/file"]}
#         {"cmd":"accept","transfer_id":"..."} / reject / cancel / retry
#         {"cmd":"connect","addr":"192.168.1.20:47833"} / peers / state / pair / pair_respond / quit
```

---

## Security and privacy summary

- **Transport:** TCP with **TLS 1.3**, mutually authenticated using self-signed Ed25519 device
  certificates (no PKI, no CA), ALPN `dragzone/1`. Certificates are validated structurally and
  bound to the device ID (`SHA-256(pubkey)[:16]`); the peer must prove possession of the matching
  private key in the handshake.
- **Pairing (trust):** explicit, on both devices, via a 6-digit code derived from the TLS exporter
  (channel binding) plus both device IDs, so a man-in-the-middle terminating two TLS sessions sees
  different codes. Trusted keys are pinned in `peers.json` (0600). Device identity key is stored
  in `identity.json` (0600).
- **Incoming files:** always require an explicit accept unless the sender is verified *and* you
  enabled auto-accept. Filenames from peers are validated and sanitized (no path traversal, no
  control/bidi characters, Windows reserved names escaped, length capped). Payloads are opaque
  bytes, never executed or auto-opened. Files are written to `.dragzone-partial/` and moved into
  place only after size and SHA-256 match, using no-overwrite atomic finalization.
- **Resume:** partial files carry metadata (sender, size, SHA-256, name); resuming re-hashes the
  existing prefix and the final full-file SHA-256 must still match, otherwise the partial is
  discarded and the transfer fails.
- **Limits:** 1 TiB per file, 64 KiB control frames, 256 KiB chunks, 16 MiB flow-control window,
  256 KiB/socket write deadlines, 45 s stall timeout, 8 pending offers, 2 active incoming
  transfers, 2 concurrent send workers, 64 concurrent connections, 64 queued sends, 32 files per
  drop.
- **Privacy:** no telemetry, no external HTTP requests, no cloud, no accounts, no database.
  Content Security Policy restricts the UI to bundled assets; Wails' fraudulent-site detection
  (which contacts Google/Apple) is disabled.
- **Known limits:** receiving is not virus-scanned; LAN flooding/DoS from a hostile local device
  is only bounded, not eliminated; TLS 1.3 metadata (that a transfer happens) is visible to the
  network. Full threat model: [docs/security.md](docs/security.md).

---

## Architecture at a glance

```
┌──────────────────────────── DragZone.app / DragZone.exe ───────────────────────────┐
│  UI (vanilla HTML/CSS/JS in system webview: WKWebView / WebView2, no Node runtime) │
│      │ bound Go methods (Wails)              ▲ events (peers, transfer, offer…)   │
│  app.go (Wails bridge: dialogs, clipboard, file drop paths, QA-only control)       │
│      │                                                                             │
│  internal/engine  (UI-agnostic, reusable by CLI and future mobile clients)         │
│   ├─ Node: lifecycle, peer table & probing, transfer store, settings               │
│   ├─ sender / receiver state machines, resume, flow control, limits                │
│   ├─ pairing (SAS) & trust store       ├─ server (incoming connections)            │
│   └─ Conn: TLS 1.3 mutual auth + hello                                             │
│  internal/proto (DZP/1 framing & validation)  internal/discovery (mDNS + UDP)      │
│  internal/identity (Ed25519)  internal/fsutil  internal/config                     │
└────────────────────────────────────────────────────────────────────────────────────┘
```

- **Language:** Go 1.26 — one static binary, no runtime to install, strong stdlib networking and
  cryptography, first-class cross-compilation to macOS and Windows and easy reuse on mobile.
- **Desktop shell:** Wails v2.17.4 — native window with the OS webview, native file drop with real
  paths, native dialogs, clipboard and menus; no bundled browser engine (app bundle 11 MB).
- **Transport:** TCP + TLS 1.3 + compact binary/JSON application protocol (`DZP/1`) rather than
  QUIC/WebRTC/custom transport — rationale and alternatives in
  [docs/architecture.md](docs/architecture.md#decisions-and-alternatives).
- **Protocol spec:** [docs/protocol.md](docs/protocol.md).
- **Measurements:** [docs/benchmarks.md](docs/benchmarks.md).

---

## Building from source

Prerequisites (macOS; verified):

- Go 1.26+, Xcode Command Line Tools
- Wails CLI v2: `go install github.com/wailsapp/wails/v2/cmd/wails@latest` (v2.17.4 used)
- For the Windows cross-build: `brew install mingw-w64`

```sh
# macOS app (production build, embeds frontend/dist)
export PATH="$(go env GOPATH)/bin:$PATH"
wails build -s -skipbindings -trimpath          # -> build/bin/DragZone.app (ad-hoc signed)

# headless CLI
go build -o build/bin/dragzone-cli ./cmd/dragzone-cli

# Windows x64 executable, cross-compiled from macOS
CGO_ENABLED=1 GOOS=windows GOARCH=amd64 \
  CC=x86_64-w64-mingw32-gcc CXX=x86_64-w64-mingw32-g++ \
  wails build -platform windows/amd64 -s -skipbindings -clean -trimpath
# -> build/bin/DragZone.exe
```

`scripts/build_macos.sh`, `scripts/build_windows.sh` and `scripts/package.sh` wrap these steps and
produce the zips and checksums under `release/`.

No frontend toolchain is needed: the UI is plain HTML/CSS/JS in `frontend/dist`, embedded into
the binary with `go:embed` (`-s` skips the Wails frontend build step; `-skipbindings` skips
generated JS bindings because the UI calls the runtime's `window.go.main.App.*` bridge directly).

### Tests and QA

```sh
go test -race ./...                    # unit + integration + fault injection (~45 s)
go test ./internal/engine -run '^$' -bench . -benchmem -benchtime=1x   # benchmarks
python3 scripts/e2e_cli.py             # two real CLI processes: discovery, transfers, decline, cancel, pairing
python3 scripts/e2e_gui.py             # real DragZone.app + CLI: 7 end-to-end scenarios (loopback)
python3 scripts/bench_cli.py 1024 --random --rounds=2   # two-process throughput + peak RSS
```

Test coverage, fault-injection scenarios, manual UI verification and the list of **unverified**
items (Windows runtime, real macOS⇄Windows hardware, real Wi-Fi conditions) are documented in
[docs/testing.md](docs/testing.md). Screenshots in `docs/screenshots/` were captured from the real
running `.app` during those sessions.

---

## Repository layout

```
main.go, app.go, wails.json   Desktop shell (Wails) + bound methods + QA-only control endpoint
frontend/dist/                Static UI: index.html, styles.css, app.js (no build step)
internal/                     Engine packages (engine, proto, discovery, identity, fsutil, config, version)
cmd/dragzone-cli/             Headless node (JSON lines on stdin/stdout)
scripts/                      e2e_cli.py, e2e_gui.py, bench_cli.py, build_macos.sh,
                              build_windows.sh, package.sh
.github/workflows/ci.yml      CI: vet, race tests (-short), CLI builds
build/                        App icon, macOS Info.plist, Windows resources
docs/                         architecture, protocol, security, testing, benchmarks, screenshots
release/                      Built artifacts + SHA256SUMS (also attached to the GitHub release)
CHANGELOG.md, SECURITY.md     Release notes and vulnerability-disclosure policy
STATUS.md                     Engineering status / resume point
```

## Known limitations

- **LAN-first:** no internet connectivity, NAT traversal, or relay. Networks that block
  device-to-device traffic cannot be traversed without additional infrastructure (by design).
- **Windows runtime behavior is unverified** (compiled, not executed here); real macOS⇄Windows
  transfers over a physical LAN remain to be validated on actual hardware.
- No mobile apps yet; the engine and protocol are structured for reuse, and the CLI is a compact
  reference client.
- No virus scanning, code signing/notarization, auto-update, or persistent history (history is
  session-only; only settings and trusted devices are stored).
- macOS artifact is arm64; Intel Macs and Windows ARM64 need their own builds.
- The UI runs in the system webview, so idle memory includes WebKit's helper processes
  (≈210 MB total on macOS; the Go process itself is ≈110 MB). The CLI node uses ≈20 MB.

## License

MIT — see [LICENSE](LICENSE). Third-party components: Wails v2 (MIT), grandcat/zeroconf (MIT),
golang.org/x/sys and x/net (BSD-3-Clause); frontend has no third-party code.
