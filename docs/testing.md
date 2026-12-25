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
| Unit (37 tests) | `internal/{identity,fsutil,proto,config,discovery}` | Key/cert handling & rejection cases, sanitization, atomic finalize, framing limits, control validation, config/trust/update-toggle persistence, mDNS & UDP discovery, malformed packet rejection. |
| Engine integration & fault injection (54 tests) | `internal/engine/*_test.go` | Real TLS/TCP transfers between in-process Nodes over loopback, raw protocol client attacks, proxy-based drops/throttling/pauses, pairing, discovery end-to-end, peer lifecycle, settings, persistent history, folder→ZIP. |
| Updater (14 tests) | `internal/updater/*_test.go` | SemVer compare, asset selection (universal preferred, arch fallback), checksum-manifest requirement, verified download (tamper/unlisted/digest mismatch rejected), hardened zip extraction, helper-script quoting & syntax, installability refusal outside an app bundle. |
| Benchmarks (6) | `internal/engine/bench_test.go` | SHA-256, TLS handshake, 8 MiB / 64 MiB / 512 MiB transfers, tiny-file round trip. |
| CLI E2E (2 processes) | `scripts/e2e_cli.py` | Real UDP broadcast + mDNS discovery between two processes, transfers both ways, decline, cancel, pairing, trusted transfer. |
| GUI + CLI E2E | `scripts/e2e_gui.py` | Real built `DragZone.app` (Wails window + engine) driven via QA control endpoint + separate CLI process: **9 scenarios** (incl. two app restarts, history persistence, Clear history, folder→ZIP). Runs on the native arm64 slice and on the x86_64 slice under Rosetta 2. |
| Updater E2E | `scripts/e2e_update_macos.py` | Builds a fake newer v0.99.0 release, serves a GitHub-shaped feed locally, updates the real installed app in place and verifies relaunch, version, codesign and universal slices. |
| Manual UI verification | this document §4 | Real mouse/keyboard automation of the built app, Finder drag-and-drop, native dialogs, update dialog, screenshots inspected. |

Commands:

```sh
go vet ./...
go test -race ./...                                   # 105 tests, all pass
python3 scripts/e2e_cli.py                            # ALL CLI E2E CHECKS PASSED
python3 scripts/e2e_gui.py                            # ALL GUI+CLI E2E CHECKS PASSED (9 scenarios)
python3 scripts/e2e_update_macos.py                   # ALL UPDATE E2E CHECKS PASSED
python3 scripts/bench_cli.py 1024 --random --rounds=2
go test ./internal/engine -run '^$' -bench . -benchmem -benchtime=1x
```

### 1.1 Latest results

- `go vet ./...`: clean.
- `go test -race ./...`: **all packages pass**, no data races reported. Engine package runtime
  ≈ 35 s with the race detector.
- `scripts/e2e_cli.py`: **ALL CLI E2E CHECKS PASSED** (run repeatedly).
- `scripts/e2e_gui.py`: **ALL GUI+CLI E2E CHECKS PASSED** — 9 scenarios (run on the arm64 slice,
  on the extracted release zip, and on the x86_64 slice under Rosetta 2).
- `scripts/e2e_update_macos.py`: **ALL UPDATE E2E CHECKS PASSED** — 0.2.0 installed app updated
  itself to a fake 0.99.0 release built from the same sources (universal zip, SHA-256 manifest),
  swapped bundles, passed `codesign --verify --deep --strict`, relaunched as a new process from
  the same path, reported 0.99.0 and then "up to date".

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
| Persistent history (0.2.0) | Completed and declined transfers written to `history.json` (0600) and restored after restart in newest-first order with saved path/name/SHA-256/timestamps; idempotent `complete` reply for a completed receive after receiver restart (no new prompt, no duplicate file); new transfers appear above restored ones; restored rejected outgoing entry retries successfully after restarting both nodes; corrupt file, unknown version, invalid/duplicate/negative-size/non-terminal/control-char entries skipped; bounded to 200 entries (oldest dropped); Clear removes memory + disk + emits `history_cleared`; active/pending offers survive Clear; cleared history stays empty after restart. |
| Folder → ZIP (0.2.0) | Archive name sanitization (`Project`→`Project.zip`, `already.zip` unchanged, `CON`→`_CON.zip`, long/Unicode/invalid chars); nested folders, empty directories, hidden files, Unicode names; symlinks to files included, directory symlinks and special files skipped; pre-compressed formats stored (`.jpg`) and text deflated; estimated size/bytes and progress total match; SHA-256/size reported for archive; received ZIP content byte-identical; original folder untouched; temp archive cleaned after success, rejection+retry (re-zipped) and cancellation during compression (no offer reaches the receiver). |
| Updater (0.2.0) | See updater row above; plus `scripts/e2e_update_macos.py` on the real app. |
| sysopen (0.2.0) | Cross-compiles for darwin/windows/linux (`GOOS=windows go build ./internal/sysopen`); macOS `Reveal` exercised manually via the real “Show” button (Finder opened and selected the received file); Windows raw command line `/select,"<path>"` compiles and is documented as runtime-unverified. |

Notable defects found **by** these tests and fixed during development: receiver-side cancel could
lose its `cancel` frame to a TCP RST when closing with unread data (fixed with `GracefulClose`:
`close_notify` + bounded drain); sender cancellation could hang behind a 30 s socket write during
stalls (fixed with context-driven deadline expiry + fresh-control-connection cancel); pairing
sessions originally used two different IDs (fixed by carrying the initiator's `session_id` in
`pair_begin`); `RefreshPeers` did not force an immediate re-probe; partial metadata writes were
needlessly fsynced (~20 ms → tiny-file latency reduced).

### 1.3 Defects found during 0.2.0 work

- JS syntax/logic: when the update section of `app.js` was rewritten, the theme and
  offer/pairing modal sections that followed it were accidentally dropped in the same edit — caught
  immediately by launching the real app (fatal overlay) and restored from git; the fatal overlay
  now prints the JS message + stack.
- Update dialog footer rendered empty because `refreshUpdateModal()` ran before the modal was
  attached to the DOM; fixed in `setModal` (refresh after attach).
- Settings → About status line showed only “Version …” until an update event arrived; now
  refreshed when the Settings modal opens.
- The macOS relaunch helper initially used plain `open`, losing `DRAGZONE_*` env overrides in QA;
  it now executes the new binary directly when those variables are present.
- `refreshUpdateSettingsUI()` is now called on settings open, and the desktop E2E's app-restart
  helper issues a second QA call to avoid a transient race observed once under Rosetta.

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
8. History across a **real app restart**: quit, relaunch the same app/config, verify all six
   finished transfers are restored with saved path/conflict name/flags/bytes, `history.json`
   exists with mode 0600, peer reconnects and remains untrusted (step 7), then `clear_history`
   empties memory + disk and stays empty after another restart.
9. Folder → ZIP: send a folder with nested files; CLI receives an offer named `Project Folder.zip`;
   the downloaded ZIP contains the folder tree with byte-identical contents; sender history
   records the delivered ZIP; the original folder is untouched.

The same script was run forcing the **x86_64 slice** of the universal app and CLI via
`arch -x86_64` (Rosetta 2 on Apple Silicon): all 9 scenarios passed. `app_info` reports
`arch=amd64, universal=true` in that mode.

### 2.1 Updater E2E (`scripts/e2e_update_macos.py`)

Builds the current app (universal) and a fake newer version `0.99.0` with
`-ldflags "-X dragzone/internal/version.Version=0.99.0"`, packages it as
`DragZone-0.99.0-macos-universal.zip` + `SHA256SUMS.txt`, serves a GitHub-Releases-shaped feed on
`127.0.0.1`, launches the installed 0.2.0 copy with `DRAGZONE_UPDATE_API` pointing at it and
verifies: update detected (current 0.2.0 → 0.99.0, universal asset, `can_install`), `app_info`
reports universal + DZP/1, `install_update` swaps the bundle in place, the old process exits, a
new process runs from the same path reporting 0.99.0, the bundle passes `codesign --verify
--deep --strict` and contains `arm64` + `x86_64`, the backup bundle is gone, and the new version
reports itself up to date.

The same flow was also exercised by hand with **real mouse clicks** on the built app against a
local mock feed: title-bar pill → update dialog (installed v0.2.0 → available v0.2.1, notes,
size, `macOS · Universal (Apple Silicon + Intel)`) → **Update now** → live download progress
(“Downloading… 7.06 MB of 9.36 MB (75%)”) → automatic swap and relaunch → new window running
0.2.1 without the update pill.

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
| Update pill + dialog (0.2.0) | Real click on the subtle `Update v0.2.1` pill in the title bar opened the *Software update* dialog: INSTALLED v0.2.0 → AVAILABLE v0.2.1, “Released 25 dic 2026 · 9.36 MB · macOS · Universal (Apple Silicon + Intel)”, release notes card, helper text, Later / Release notes / Update now. Real click on **Update now** showed the progress bar and then updated + relaunched the app (see §2.1). Screenshots 13–15. |
| Settings → About & updates (0.2.0) | Rendered via headless Chromium from the same `frontend/dist` with sample state while the test screen was locked (screenshot 16): About card “DragZone v0.2.0 · Protocol DZP/1 · macOS · Apple Silicon (arm64) · Universal”, *What's new in v0.2.0* expandable notes, “Version v0.2.0 · update v0.2.1 is available” + *Check for updates*, auto-check switch, Verified devices. Also checked in the real app code path (`refreshUpdateSettingsUI` on modal open). |
| History + Clear (0.2.0) | Verified through the real app across restarts in `e2e_gui.py` step 8 and in the real app window (history rows restored, *Clear* button visible next to *Open download folder*). |
| Folder drag-and-drop | Engine + GUI E2E step 9 cover folder→ZIP; the real Finder drag automation in §4 was performed with a file (`notes.txt`); folder dropping uses the same drop callback with paths and was exercised via the app's `SendFiles` equivalent in `e2e_gui.py`. |
| Minimum size | Window at 940×654 (the OS-enforced minimum height is 654 with the hidden title bar): sidebar, drop zone, recent list with 5 rows all fit; no clipping/overflow. |
| Light theme (10) | Switched via Settings segmented control (System/Light/Dark); text contrast, cards, badges, selected state, toast all legible. |
| Idle CPU check | First measurement showed ~28 % CPU across WebKit processes due to infinite CSS animations (status dot pulse, radar rings, progress sheen). Removed idle animations → re-measured ~3 % total (see benchmarks). |

Visual defects found and fixed: switch text layout (05), resolution of empty/active sections and
unverified/verified/error styling verified across screenshots; no overflow or clipping found in
the final captures.

## 5. User-reported smoke test (outside this repository's automated evidence)

After the v0.1.0 release, the project owner installed the published build on a real Mac and a
real Windows laptop on the same LAN and reported that **transfers between the two worked**. Two
usability problems were reported and are addressed in 0.2.0:

1. The Recent list was empty after reopening the app although received files existed in the
   download folder → **persistent history** (Settings/Recent restore, Clear).
2. Clicking **Show** on Windows opened only the Documents folder instead of selecting the file →
   **`explorer.exe /select,"<path>"` raw command line** via `internal/sysopen`.

This feedback is valuable but is *not* a substitute for the automated matrix above: the 0.2.0
Windows build (including the new reveal command, updater, folder→ZIP and history) has not been
re-executed on Windows hardware in this environment.

## 6. Not verified

These items are **not** validated and must not be claimed as working:

- **Windows runtime behavior of the 0.2.0 build**: no Windows host was available to the
  maintainer. `DragZone.exe` is cross-compiled (PE32+ GUI, universal Go engine, embedded assets,
  icon, manifest, pure-Go WebView2 loader) and all Windows-specific Go files compile
  (`internal/fsutil`, `internal/sysopen`, `internal/updater` apply/cleanup, UDP socket options,
  Wails window options), but the following remain untested by the maintainer at runtime on
  Windows: Known Folder Documents resolution with OneDrive redirection, `MoveFileEx
  WRITE_THROUGH` no-overwrite, `explorer.exe /select,"<path>"` with spaces/Unicode (the reported
  v0.1.0 bug is fixed by construction and by unit-testing the command line on macOS only),
  **the Windows self-update swap** (rename running exe → `.old`, move `.new`, relaunch, cleanup),
  Windows Firewall prompts, WebView2 rendering/fonts and Segoe UI layout, native dialogs,
  Explorer drag-and-drop, and folder→ZIP on NTFS path edge cases (long paths, reserved names).
- **Updater on Windows** end-to-end (`scripts/e2e_update_macos.py` covers macOS only).
- **macOS Intel hardware**: the x86_64 slice was exercised under Rosetta 2 on Apple Silicon (full
  GUI+CLI E2E passed); a real Intel Mac was not available. Windows ARM64 and Linux desktop
  artifacts are not built.
- **Real macOS ⇄ Windows / two-computer transfers by the maintainer**: all automated transfers
  ran between processes on one Mac (loopback and its own LAN IP); the only two-machine evidence is
  the owner's v0.1.0 smoke test described in §5.
- **Gatekeeper first-launch path** on a freshly downloaded copy and the notarized distribution
  experience — the app is ad-hoc signed; the Local Network/Firewall prompts themselves were
  observed and accepted here.
- **mDNS across multi-host networks** in automated tests (only same-host zeroconf peers).
- **Mobile clients** — none exist yet; the protocol and CLI reference are the groundwork.
- **Large-scale soak / fuzzing** — targeted malformed inputs are covered, not exhaustive fuzzing;
  no multi-hour soak was run. Interrupted-receiver expiry (60 s) and 7-day partial cleanup are
  covered by logic inspection/shortened paths. Folder compression limits (100k entries / 512 GiB)
  are enforced in code and unit-tested for smaller bounds, not exercised at full scale.
- **Update feed compromise** — SHA-256 + codesign protect integrity of downloads, but the trust
  anchor is the GitHub repository account (see `docs/security.md` §3.8).
- **Code-signed Windows binary / notarized macOS binary** — no signing certificates were
  available.
