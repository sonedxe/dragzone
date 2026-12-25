# Testing and Verification

Environment used for all results below (unless stated otherwise):

- MacBook with **Apple M4** (10 cores), 16 GB RAM, macOS **26.5**, APFS SSD
- Go **1.26.2** (darwin/arm64), Wails **v2.17.4**, Xcode 26.2, mingw-w64 14.0
- No Windows machine, no second physical computer, no physical Wi-Fi/LAN peer was available.
  Everything network-related was exercised over loopback and the machine's own LAN interface
  (`192.168.18.83`) with real TCP/TLS/UDP/mDNS sockets.

## 1. Automated suites

| Suite | Location | What it covers |
| --- | --- | --- |
| Unit (39 tests) | `internal/{identity,fsutil,proto,config,discovery}` | Key/cert handling & rejection cases, sanitization, atomic finalize, framing limits, control validation, config/trust persistence, mDNS & UDP discovery, malformed packet rejection. |
| Engine integration & fault injection (43 tests) | `internal/engine/*_test.go` | Real TLS/TCP transfers between in-process Nodes over loopback, raw protocol client attacks, proxy-based drops/throttling/pauses, pairing, discovery end-to-end, peer lifecycle, settings. |
| Benchmarks (6) | `internal/engine/bench_test.go` | SHA-256, TLS handshake, 8 MiB / 64 MiB / 512 MiB transfers, tiny-file round trip. |
| CLI E2E (2 processes) | `scripts/e2e_cli.py` | Real UDP broadcast + mDNS discovery between two processes, transfers both ways, decline, cancel, pairing, trusted transfer. |
| GUI + CLI E2E | `scripts/e2e_gui.py` | Real built `DragZone.app` (Wails window + engine) driven via QA control endpoint + separate CLI process: 7 scenarios. |
| Manual UI verification | this document §4 | Real mouse/keyboard automation of the built app, Finder drag-and-drop, screenshots inspected. |

Commands:

```sh
go vet ./...
go test -race ./...                                   # 79 tests, all pass (~35 s)
python3 scripts/e2e_cli.py                            # ALL CLI E2E CHECKS PASSED
python3 scripts/e2e_gui.py                            # ALL GUI+CLI E2E CHECKS PASSED
python3 scripts/bench_cli.py 1024 --random --rounds=2
go test ./internal/engine -run '^$' -bench . -benchmem -benchtime=1x
```

### 1.1 Latest results

- `go vet ./...`: clean.
- `go test -race ./...`: **all packages pass**, no data races reported. Engine package runtime
  ≈ 33 s with the race detector.
- `scripts/e2e_cli.py`: **ALL CLI E2E CHECKS PASSED** (run repeatedly).
- `scripts/e2e_gui.py`: **ALL GUI+CLI E2E CHECKS PASSED** (7 scenarios, 25 assertions).

### 1.2 Engine test matrix (what is actually asserted)

| Area | Tests |
| --- | --- |
| Basic transfer | 0 B, 13 B, 1 KiB, 2 MiB, 9 MiB in both directions; SHA-256 equality; source untouched; partial dir empty; conflict suffixing (`photo (2).jpg`); filename sanitization (`CON.txt` → `_CON.txt`, `weird:name?.txt` → `weird_name_.txt`, `...` → `file`). |
| Decisions & timeouts | Decline (sender `rejected` with “declined”, receiver `rejected`, no files, double-respond rejected); 120 s-style timeout (shortened) auto-rejects on both sides; duplicate/invalid respond errors. |
| Cancellation | Sender cancel while waiting; sender cancel mid-stream over a throttled proxy (cross-connection cancel path); receiver cancel mid-stream; cancel while queued/preparing; cancel pending offer via raw client; cross-connection cancel from a third device is ignored. All assert no final or partial files remain and both sides converge. |
| Resume | One drop (40 MiB file cut at 18 MiB → attempt 2 completes); two drops (3 attempts); exhausted attempts → `failed` resumable with partial + sidecar kept → manual retry with a fresh ID shows `Resuming` + offset and completes; resume after write failure (`write_failed`, 40 MiB); tampered partial (raw 1 MiB prefix corrupted) → resume accept → `integrity_failed` → partial discarded; valid raw resume completes; corrupted source file after hashing (mtime preserved) → receiver rejects with integrity failure, no file saved. |
| Flow control & slow links | Proxy pause mid-transfer: sender bytes stay within window + ~4 MiB socket slack, transfer finishes correctly after resume; token-bucket throttled link (6 MiB/s, 18 MiB file): elapsed ≥ 1.5 s, positive speed and ETA reported, SHA-256 matches. |
| Duplicate & idempotency | Re-offer of a completed ID returns `complete` without prompting or duplicating the file; duplicate pending → `reject duplicate`; duplicate while receiving → `reject duplicate` and original finishes intact. |
| Limits | 8 pending offers accepted, 9th gets `reject busy`; 2 active incoming receives, 3rd gets `reject busy`; 64 queued; 32 files/drop; folders, missing files, control characters in names, unknown peers, inbound-only peers rejected with clear errors. |
| Protocol abuse (raw client) | Path-traversal offer `../escape.txt` → `error bad_message`, no prompt, nothing written outside/inside; data before accept → `error unexpected_frame`; unsupported version → `error version_unsupported`; unknown type → `bad_message`; sender sending `accept` → `unexpected_frame`; oversized frame header → connection closed, receiver still healthy; wrong data offset → `cancel protocol_error`, partial removed; zero-byte file via raw protocol completes. |
| Security / identity | Ed25519 cert parse/verify tests (chain, garbage, tampered signature, wrong CN, CA cert all rejected); pairing: both approvals required, decline, code mismatch fails both sides, codes deterministic per connection and different across connections/role swap; identity mismatch when another device takes a peer's address → sender fails `identity_mismatch`, impostor sees no offer/file. |
| Pairing/trust | 6-digit code format and equality on both sides, directions, persistence of trust records, auto-accept only for verified peers (trusted peering completes with zero prompt events; untrusted still prompts), manual-only acceptance for trusted peer when auto-accept off, untrust demotes to unverified, re-pair after decline works. |
| Discovery & peers | UDP discovery end-to-end transfer both ways; mDNS end-to-end transfer; three peers + late join; malformed discovery packets ignored; peer expiry and refresh; manual peers persist while offline and reconnect after app restart; inbound-only peer can receive from us but we get a clear “can't reach it directly” error until we add its address; manual connect errors (refused, non-DragZone TCP service, invalid input, `localhost`, idempotent repeat); address parsing table; port fallback when the requested port is busy; settings rename propagates on next probe, download folder change redirects new receives, invalid settings rejected, appearance fallback. |
| Memory | 192 MiB transfer completes with SHA-256 match; terminal records clear speed/ETA; measured separately in `docs/benchmarks.md` (RSS stays ~20 MB for the headless node with 1 GiB files). |

Notable defects found **by** these tests and fixed during development: receiver-side cancel could
lose its `cancel` frame to a TCP RST when closing with unread data (fixed with `GracefulClose`:
`close_notify` + bounded drain); sender cancellation could hang behind a 30 s socket write during
stalls (fixed with context-driven deadline expiry + fresh-control-connection cancel); pairing
sessions originally used two different IDs (fixed by carrying the initiator's `session_id` in
`pair_begin`); `RefreshPeers` did not force an immediate re-probe; partial metadata writes were
needlessly fsynced (~20 ms → tiny-file latency reduced).

## 2. GUI + CLI E2E (`scripts/e2e_gui.py`)

Launches the built `DragZone.app/Contents/MacOS/DragZone` with a temporary config dir and
loopback-only listener plus a `dragzone-cli` process, then drives both:

1. CLI → app (3 MiB pdf): offer appears in app state; accepted via engine decision API; both
   report `done`; SHA-256 equal.
2. App → CLI (12 MiB glb): CLI sees offer (sender, filename, size); accepts; both `done`;
   SHA-256 equal in the CLI's download folder.
3. CLI → app (tiny): app rejects; CLI receives “declined”; no file written.
4. Pairing: both sides show the same code `ddd ddd`; both approve; app shows peer `trusted +
   ready`; trust record present.
5. Trusted + `auto_accept_trusted=true`: transfer completes with no prompt; file intact.
6. Same file again: saved as `notes (1).txt`; original untouched.
7. Untrust, then a 700 MiB transfer accepted and cancelled mid-flight at the receiver: receiver
   `cancelled`, sender `cancelled` (“Cancelled on Mina”), no final file, no partial files.

## 3. Real-LAN manual session (same Mac, real `en0` address 192.168.18.83)

The desktop app was additionally exercised on the machine's LAN interface with macOS's Local
Network and Firewall prompts accepted (they appear on first launch; with the ad-hoc-signed app
they are real OS dialogs and were clicked through). In that session:

- CLI and app discovered each other via mDNS + UDP broadcast + inbound connection and probed
  each other reachable.
- Transfers of 4.58 MB, 11.9 MB, 27.7 MB, 900 MiB (random) and **5 GiB** (sparse) completed with
  matching SHA-256 (`shasum -a 256` equality checked for 4.58 MB, 900 MiB source, 5 GiB files).
- A 6-digit pairing was completed with real clicks on the app and CLI commands; the app then
  showed `Verified` / `Ready to send` and the drop zone showed “to Work Laptop · Verified device”.
- Settings changes (toggle auto-accept, Change folder via native dialog-free path, appearance
  System/Light/Dark) were applied and persisted; auto-accept then delivered a trusted file with
  no prompt.
- With the CLI stopped, the app showed the peer `unreachable — Connection refused`, a muted
  drop zone, a failed transfer row with the error and a Retry button, plus an error toast; after
  restarting the CLI and refreshing, clicking **Retry** delivered the file (renamed `notes (1).txt`
  on the receiver because the CLI already had it) and the sender row showed
  “Delivered · verified as notes (1).txt”.

## 4. Manual UI verification log (real clicks, dialogs and drag-and-drop)

Automation: `osascript`/System Events mouse and keyboard events against the real window on the
main display; screenshots captured with `screencapture -l <window id> -o` and visually inspected.
Screenshots referenced below are in `docs/screenshots/`.

| Step | Result |
| --- | --- |
| Launch via `open -n`, first-run prompts | macOS showed “¿Permitir que DragZone busque dispositivos en las redes locales?” and “¿Deseas que la aplicación DragZone acepte las conexiones de red entrantes?”; both accepted; LAN TLS + transfers then worked. |
| Empty state (screenshot 10 light, earlier dark) | Device card, Ready pill, address chip, looking-for-devices panel, muted drop zone, empty states render correctly. |
| Peer discovered (01) | Card shows name, “Mac · Not verified yet”, amber **Verify** button; card is selected; drop zone reads “to Work Laptop · Unverified device”. |
| Incoming offer (02) | Real click on **Accept file** (initially saw the modal appear from a CLI send); shows sender, fingerprint, size, type, destination, unverified warning, countdown, Decline/Accept. |
| Pairing (03) | Real click on **Verify** opened the modal; code `091 350` matched the CLI prompt; real click on **Codes match — Trust** + CLI approval produced trust toast and `Verified` badges (04). |
| Settings (05) | Real gear click; defect found on first screenshot (switch title/description ran together) → CSS fixed (`display:block`), rebuilt, re-verified. Real toggle of auto-accept + **Save changes** persisted and showed toast. |
| Troubleshooting (06) | Real lifebuoy click; live diagnostics (Status, Port, mDNS “Advertising & browsing”, UDP “Listening on UDP 47834”, addresses with copy rows), tips, Connect-by-address form. Submitted the CLI's address via keyboard → green success message + toast. |
| Sending via picker | Real click on **Browse files** opened the native “Choose files to send” panel; Cmd-Shift-G + path + Enter selected `brand-assets.zip` (29 MB); the transfer went `waiting` (indeterminate bar, 07 shows the equivalent receiving card) and after CLI accept completed with toast “Delivered to Work Laptop — brand-assets.zip · SHA-256 verified” (08). |
| Real Finder drag-and-drop | Finder list-view window; synthesized drag from the `notes.txt` row to the drop zone; app received real path, sent offer to CLI; after CLI accept, `notes.txt` content arrived intact and the GUI row showed delivered. |
| Trusted offer, light theme (09) | Green “Verified device” pill and normal safety note; real click on **Decline** → row “Declined”, CLI told “Mina declined the transfer”. |
| Auto-accept (12) | After enabling in Settings, CLI send produced no modal; toast “Received chair_model.glb — From Work Laptop · saved to … · Show in folder”; recent row `Saved · verified`. |
| In-progress (07) | 5 GiB transfer: card shows “Receiving from Work Laptop · 1017 MB of 5.00 GB · 642 MB/s · 7s left”, 19%, gradient bar, cancel button. |
| Error + retry (11) | With CLI stopped: unreachable peer styling + Remove, muted drop zone, failed row with Retry, error toast with Retry; after restarting the peer, real click on row **Retry** produced a new offer and successful delivery. |
| Show in Finder | Real click on **Show** brought Finder forward and opened the download folder window. |
| Minimum size | Window at 940×654 (the OS-enforced minimum height is 654 with the hidden title bar): sidebar, drop zone, recent list with 5 rows all fit; no clipping/overflow. |
| Light theme (10) | Switched via Settings segmented control (System/Light/Dark); text contrast, cards, badges, selected state, toast all legible. |
| Idle CPU check | First measurement showed ~28 % CPU across WebKit processes due to infinite CSS animations (status dot pulse, radar rings, progress sheen). Removed idle animations → re-measured ~3 % total (see benchmarks). |

Visual defects found and fixed: switch text layout (05), resolution of empty/active sections and
unverified/verified/error styling verified across screenshots; no overflow or clipping found in
the final captures.

## 5. Not verified

These items are **not** validated and must not be claimed as working:

- **Windows runtime behavior** of `DragZone.exe`: no Windows host was available. It was
  cross-compiled (PE32+ GUI, 13.6 MB, embeds assets, icon, manifest, pure-Go WebView2 loader) and
  all platform-specific Go files compile for `windows/amd64`, and `dragzone-cli.exe` builds for
  Windows, but none of it was executed on Windows. Windows-specific paths that remain untested at
  runtime: `Documents` Known Folder resolution (including OneDrive redirection), `MoveFileEx`
  no-overwrite finalization on NTFS, UDP `SO_REUSEADDR` behavior, Windows Firewall prompts,
  WebView2 rendering/fonts, `explorer /select` reveal, native dialogs, drag-and-drop from
  Explorer, and the app's visual layout under Segoe UI / WebView2.
- **A real macOS ⇄ Windows transfer** (the primary target scenario) and any transfer between
  two physical computers: all transfers here ran between processes on one Mac (loopback and its
  own LAN IP). Protocol behavior is transport-identical, but real Wi-Fi latency/loss, AP/client
  isolation, mixed firewall configurations and cross-OS path handling were not exercised.
- **macOS Intel & Windows ARM64** artifacts (not built).
- **Gatekeeper first-launch path** on a fresh machine (the “Open Anyway” flow) and the full
  notarized distribution experience — the app is ad-hoc signed; the Local Network/Firewall prompts
  themselves were observed and accepted here.
- **mDNS across real multi-host networks** (only same-host zeroconf peers, plus the system
  `dns-sd` tool was available but not used for a multi-machine test).
- **Mobile clients** — none exist yet; the protocol and CLI reference are the groundwork.
- **Large-scale soak / fuzzing** — tests cover targeted malformed inputs, not exhaustive fuzzing;
  no multi-hour soak test was run. Interrupted-receiver expiry (60 s) and 7-day partial cleanup
  are covered by logic inspection and shortened-timer paths rather than a real 60 s wait (the
  expiry function is exercised directly through supersede/manual retry flows).
- **Signed release / auto-update** — out of scope for this build.
