# DragZone — Project Status

> State: **v0.2.0 published** — https://github.com/sonedxe/dragzone (branch `main`, annotated tag
> `v0.2.0`, GitHub release with macOS universal / Windows / CLI zips + `SHA256SUMS.txt`).
> macOS verified end-to-end incl. in-app self-update and Intel slice under Rosetta; Windows
> cross-built (runtime unverified). This file is the resume point for any further work.

## Summary

DragZone is a local-first, peer-to-peer file transfer desktop app for macOS and Windows on the
same LAN: automatic discovery (mDNS + UDP broadcast fallback), manual connect by address,
explicit recipient acceptance with a clean incoming-request modal, direct encrypted TLS 1.3
streaming with windowed flow control, SHA-256 verification, conflict-safe atomic save into
`Documents/DragZone`, bounded automatic resume and manual retry, 6-digit SAS pairing with pinned
device keys, optional auto-accept for verified devices only, persistent transfer history with
Clear, folders compressed to ZIP on send, one-click in-app updates from GitHub Releases
(subtle title-bar pill + dialog with version comparison and release notes), settings,
troubleshooting/diagnostics, and light/dark themes. macOS build is universal (Apple Silicon +
Intel).

## Stack (decided and validated)

- **Engine:** pure Go 1.26 (`internal/*`), no CGO. Shared by the desktop app and `cmd/dragzone-cli`.
- **Desktop shell:** Wails v2.17.4 (WKWebView on macOS, WebView2 on Windows), system webview,
  no Node runtime, static vanilla-JS frontend embedded via `go:embed`.
- **Transport/protocol:** TCP + TLS 1.3 (mutual self-signed Ed25519 certs, ALPN `dragzone/1`) +
  DZP/1 (unchanged since 0.1.0; 5-byte frame header; JSON control frames; binary data chunks;
  16 MiB window, 1 MiB acks; offer/accept/reject/ack/end/complete/cancel/error/ping/pong/pair_*).
- **Updater:** `internal/updater` — GitHub Releases latest feed, SemVer compare, asset selection
  (`macos-universal` preferred + arch fallback), mandatory `SHA256SUMS.txt` (+ API digest when
  present), hardened zip extraction, macOS `codesign --verify --deep --strict` and detached
  bundle-swap helper with rollback; Windows rename-aside exe swap with leftover cleanup.
- **Versioning:** SemVer 2.0.0; 0.2.0 adds features (MINOR); policy in `docs/releasing.md`.
- **Artifacts:** `release/DragZone-0.2.0-macos-universal.zip` (9.4 MB, arm64+x86_64),
  `release/DragZone-0.2.0-windows-amd64.zip` (5.2 MB), universal + Windows CLI zips,
  `release/SHA256SUMS.txt`.

## Verified on this machine (macOS 26.5, Apple M4, Go 1.26.2, Rosetta 2 available)

- `go vet ./...` clean; `go test -race ./...` all green (**105 tests**; 6 benchmarks).
- `python3 scripts/e2e_cli.py`: all pass (two real CLI processes; discovery, both directions,
  decline, cancel, pairing, trusted transfer).
- `python3 scripts/e2e_gui.py`: all **9 scenarios** pass against the built `DragZone.app`
  (also re-run against the **extracted release zip** and on the **x86_64 slice under Rosetta 2**):
  includes history restored across two real restarts + `history.json` 0600 + Clear stays cleared,
  and folder → `Project Folder.zip` with byte-identical contents.
- `python3 scripts/e2e_update_macos.py`: **ALL UPDATE E2E CHECKS PASSED** — installed 0.2.0
  app detected a local fake `0.99.0` release (universal zip + SHA256SUMS), downloaded, verified,
  swapped its own bundle, passed `codesign --verify --deep --strict`, kept arm64+x86_64, relaunched
  from the same path as a new process reporting 0.99.0, removed the backup, then reported
  up to date.
- Real UI automation on the built `.app`: v0.1.0 verification (offer modal, Accept/Decline/
  Verify/Trust/Save/Retry/Show, pairing code, auto-accept, settings, troubleshooting, connect by
  address, Finder drag-and-drop, error states; 900 MiB / 5 GiB / 27.7 MB transfers) plus v0.2.0:
  real click on the `Update v0.2.1` title-bar pill → *Software update* dialog (installed 0.2.0 →
  available 0.2.1, date/size/platform, notes, Later/Release notes/Update now) → real click on
  **Update now** with live progress → swap + relaunch into v0.2.1. Settings → About & updates
  (version, DZP/1, platform/Universal, What's new) rendered via headless Chromium from the same
  frontend with sample data (test screen was locked; screenshot 16).
- Idle CPU reduced in 0.1.0 (~28 % → ~3.1 % of one core total) by removing infinite CSS
  animations; the 0.2.0 update UI stays static at rest. App RSS ≈ 110 MB + ≈ 98 MB WebKit helpers;
  CLI RSS ≈ 20 MB with 1 GiB transfers.
- Benchmarks (engine unchanged since 0.1.0): SHA-256 2.8 GB/s; TLS handshake 0.56 ms; 512 MiB
  in-process 643 MB/s; two-process 1 GiB random 283 / 151 MiB/s; tiny-file round-trip ~20 ms.
  Full details in `docs/benchmarks.md`.

## Not verified / limitations (honest)

- **Windows runtime**: the 0.2.0 `DragZone.exe` cross-compiles cleanly (PE32+ x64, 13.8 MB) and all
  Windows-specific paths compile, but the 0.2.0 build has **not been executed on Windows** by the
  maintainer. v0.1.0 was smoke-tested by the project owner on a real Windows laptop: LAN
  transfers worked; “Show” opened Documents only (fixed in 0.2.0 via
  `explorer.exe /select,"<path>"`). Still unverified at runtime: the Windows self-update swap,
  Windows reveal command, Known Folder/OneDrive resolution, `MoveFileEx`, UDP socket options,
  WebView2 rendering, native dialogs, Explorer drag-and-drop, folder→ZIP on NTFS.
- **Update feed trust anchor:** GitHub repository/release account (SHA-256 manifest + macOS
  codesign verify downloads; no offline release signing key, Windows binary not Authenticode
  signed). See `docs/security.md` §3.8.
- **Real Intel Mac hardware:** x86_64 slice exercised under Rosetta 2 only.
- **Real two-machine macOS ⇄ Windows transfers** by the maintainer (owner's v0.1.0 smoke test is
  the only two-device evidence).
- **Update on Windows** end-to-end (`scripts/e2e_update_macos.py` covers macOS only).
- Apps before 0.2.0 (v0.1.0) have no updater: one manual install of 0.2.0 is needed, then updates
  are one click.
- macOS app is ad-hoc signed (not notarized; Gatekeeper requires Open Anyway on first launch).
- No mobile apps yet; no virus scanning; Windows ARM64 / Linux desktop builds not produced.
- Folder → ZIP needs temporary disk space ≈ archive size and is not resumable mid-compression
  (retry re-zips); limits 100,000 items / 512 GiB.

## Repository map

```
main.go / app.go / wails.json      Wails shell, bound methods (history/update/sysopen), QA endpoint
app_arch_darwin.go / _other        Universal-binary detection (lipo) for About
release_notes.go                   Bundled "What's new" per version
frontend/dist/                     index.html, styles.css, app.js (no build step)
internal/engine|proto|discovery|identity|fsutil|config|updater|sysopen|version
cmd/dragzone-cli/                  Headless node (JSON lines stdin/stdout)
scripts/                           e2e_cli.py, e2e_gui.py, e2e_update_macos.py, bench_cli.py,
                                   build_macos.sh, build_windows.sh, package.sh
build/                             appicon.png, icon.svg, darwin/Info.plist, windows resources
docs/                              architecture.md, protocol.md, security.md, testing.md,
                                   benchmarks.md, releasing.md, screenshots/ (16 captures)
release/                           zips + SHA256SUMS.txt
```

## Known minor issues / possible follow-ups

1. Speed meter can show a short inflated sample immediately after a long blocking write; ETA
   recovers on the next update. Cosmetic.
2. `172.16.0.2:47833` (VPN utun address) appears in the address list alongside the primary LAN
   address when a VPN is active; it is labelled as a secondary address.
3. “Show” for a file that was moved/deleted opens its containing folder with a message; history
   keeps the original saved path (no automatic relocation).
4. Update package is not a signed manifest beyond `SHA256SUMS.txt` + macOS codesign; Windows exe
   is not code-signed. An offline release-signing key pinned in the app would be the next hardening
   step (documented in docs/security.md §3.8).
5. Windows NSIS installer not produced (portable exe only); portable + writable install folder is
   required for in-place updates (the dialog explains read-only locations).
6. `scripts/e2e_cli.py` uses the machine default UDP discovery port when not overridden; fine for
   local runs, may collide with a running DragZone instance only in discovery noise (peers are
   filtered by ID).
7. `docs/screenshots/16-settings-about.png` is a headless-Chromium render of the real frontend with
   sample data (not captured from the live app window, because the test screen locked).

## Resume / re-verify commands

```bash
cd /Volumes/ARIA/Repositories/dragzone
export PATH="$(go env GOPATH)/bin:$PATH"     # wails CLI v2.17.4
go vet ./... && go test -race ./...
./scripts/build_macos.sh                      # universal .app + universal CLI
./scripts/package.sh                          # builds macOS + Windows, writes release/ + checksums
python3 scripts/e2e_cli.py
python3 scripts/e2e_gui.py                    # 9 scenarios (native arm64)
python3 scripts/e2e_update_macos.py           # real self-update against local fake 0.99.0 feed
python3 scripts/bench_cli.py 1024 --random --rounds=2
# Intel slice under Rosetta 2 (Apple Silicon host):
printf '#!/bin/sh\nexec arch -x86_64 "%s/build/bin/DragZone.app/Contents/MacOS/DragZone" "$@"\n' "$PWD" > /tmp/dz-app-x86.sh
printf '#!/bin/sh\nexec arch -x86_64 "%s/build/bin/dragzone-cli" "$@"\n' "$PWD" > /tmp/dz-cli-x86.sh
chmod +x /tmp/dz-app-x86.sh /tmp/dz-cli-x86.sh
DRAGZONE_APP=/tmp/dz-app-x86.sh DRAGZONE_CLI=/tmp/dz-cli-x86.sh python3 scripts/e2e_gui.py
# Windows runtime validation (needs a Windows 10/11 x64 machine with WebView2):
#   extract release/DragZone-0.2.0-windows-amd64.zip, run DragZone.exe, allow Private networks,
#   transfer both directions with the macOS app on the same LAN, verify SHA-256 and Documents folder,
#   test Show (explorer selects the file), folder drop → ZIP, history after restart, and a
#   one-click update from the GitHub release page.
```

See `docs/releasing.md` for the versioning policy and full release/update-feed checklist.
