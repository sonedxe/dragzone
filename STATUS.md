# DragZone — Project Status

> State: **v0.1.0 published** — https://github.com/sonedxe/dragzone (branch `main`, annotated tag `v0.1.0`,
> GitHub release with macOS/Windows/CLI zips + `SHA256SUMS.txt`). macOS verified; Windows cross-built (runtime unverified).
> This file is the resume point for any further work.

## Summary

DragZone is a local-first, peer-to-peer file transfer desktop app for macOS and Windows on the
same LAN: automatic discovery (mDNS + UDP broadcast fallback), manual connect by address,
explicit recipient acceptance with a clean incoming-request modal, direct encrypted TLS 1.3
streaming with windowed flow control, SHA-256 verification, conflict-safe atomic save into
`Documents/DragZone`, bounded automatic resume and manual retry, 6-digit SAS pairing with pinned
device keys, optional auto-accept for verified devices only, session history, settings,
troubleshooting/diagnostics, and light/dark themes.

## Stack (decided and validated)

- **Engine:** pure Go 1.26 (`internal/*`), no CGO. Shared by the desktop app and `cmd/dragzone-cli`.
- **Desktop shell:** Wails v2.17.4 (WKWebView on macOS, WebView2 on Windows), system webview,
  no Node runtime, static vanilla-JS frontend embedded via `go:embed`.
- **Transport/protocol:** TCP + TLS 1.3 (mutual self-signed Ed25519 certs, ALPN `dragzone/1`) +
  DZP/1 (5-byte frame header; JSON control frames; binary data chunks; 16 MiB window, 1 MiB acks;
  offer/accept/reject/ack/end/complete/cancel/error/ping/pong/pair_*).
- **Artifacts:** `release/DragZone-0.1.0-macos-arm64.zip` (4.3 MB), `release/DragZone-0.1.0-windows-amd64.zip`
  (5.1 MB), CLI zips, `release/SHA256SUMS.txt`.

## Verified on this machine (macOS 26.5, Apple M4, Go 1.26.2)

- `go vet ./...` clean; `go test -race ./...` all green (79 tests + subtests; 6 benchmarks).
- `python3 scripts/e2e_cli.py`: all pass (two real CLI processes; discovery, both directions,
  decline, cancel, pairing, trusted transfer).
- `python3 scripts/e2e_gui.py`: all 7 scenarios / 25 assertions pass against the built
  `DragZone.app` (also re-run against the **extracted release zip** and its bundled CLI).
- Real UI automation on the built `.app`: Local Network + Firewall prompts accepted; peer
  discovery; incoming offer modal; real mouse clicks for Accept/Decline/Verify/Trust/Save/
  Retry/Show; pairing code matched CLI (091 350); trusted state; auto-accept for trusted device;
  Settings (toggle, appearance, folder); Troubleshooting + Connect-by-address typed input;
  Browse-files native panel; **real Finder drag-and-drop** into the drop zone; error/unreachable
  states and toast; 900 MiB, 5 GiB (SHA-256 equal to source), 4.58 MB, 11.9 MB, 27.7 MB transfers.
- Idle CPU reduced from ~28 % to ~3.1 % of one core total (Go app 0.7 %, WebKit helpers rest)
  by removing infinite CSS animations; window on screen ~0.26–0.30 s; app RSS ~110 MB + ~98 MB
  WebKit helpers; CLI RSS ~20 MB with 1 GiB transfers.
- Benchmarks: SHA-256 2.8 GB/s; TLS handshake 0.56 ms; 512 MiB in-process 643 MB/s; two-process
  1 GiB random 283 MiB/s (round 1) / 151 MiB/s (round 2, fsync/APFS variance); tiny-file
  round-trip ~20 ms. Full details in `docs/benchmarks.md`.

## Not verified / limitations (honest)

- **Windows runtime**: `DragZone.exe` cross-compiles cleanly (PE32+ x64, 13.7 MB) and Windows
  code paths compile, but it has **never been executed on Windows**. `Documents` Known Folder
  resolution, `MoveFileEx` no-replace, UDP socket options, WebView2 rendering, native dialogs,
  Explorer drag-drop and `explorer /select` remain unverified at runtime.
- **Real macOS ⇄ Windows / two-machine LAN transfers** were not performed (no second host).
- macOS build is arm64, ad-hoc signed (not notarized; Gatekeeper requires Open Anyway).
- No mobile apps yet (protocol + engine + CLI designed for reuse).
- No virus scanning, code signing certificates, installers, auto-update, or persistent history.

## Repository map

```
main.go / app.go / wails.json      Wails shell, bound methods, QA-only localhost control endpoint
frontend/dist/                     index.html, styles.css, app.js (no build step)
internal/engine|proto|discovery|identity|fsutil|config|version
cmd/dragzone-cli/                  Headless node (JSON lines stdin/stdout)
scripts/                           e2e_cli.py, e2e_gui.py, bench_cli.py, bench, build_macos.sh,
                                   build_windows.sh, package.sh
build/                             appicon.png, icon.svg, darwin/Info.plist, windows resources
docs/                              architecture.md, protocol.md, security.md, testing.md,
                                   benchmarks.md, screenshots/ (12 real UI captures)
release/                           zips + SHA256SUMS.txt
```

## Known minor issues / possible follow-ups

1. Speed meter can show a short inflated sample immediately after a long blocking write; ETA
   recovers on the next update. Cosmetic.
2. `172.16.0.2:47833` (VPN utun address) appears in the address list alongside the primary LAN
   address when a VPN is active; it is labelled as a secondary address.
3. Transfer history is session-only (by design); received-file "Show" relies on the path still
   existing.
4. Windows NSIS installer not produced (portable exe only); could be added with `wails build -nsis`
   on a Windows host or with NSIS installed.
5. `scripts/e2e_cli.py` uses the machine default UDP discovery port when not overridden; fine for
   local runs, may collide with a running DragZone instance only in discovery noise (peers are
   filtered by ID).

## Resume / re-verify commands

```bash
cd /Volumes/ARIA/Repositories/dragzone
export PATH="$(go env GOPATH)/bin:$PATH"     # wails CLI v2.17.4
go vet ./... && go test -race ./...
./scripts/package.sh                          # builds macOS + Windows, writes release/ + checksums
go build -o build/bin/dragzone-cli ./cmd/dragzone-cli
python3 scripts/e2e_cli.py
python3 scripts/e2e_gui.py
python3 scripts/bench_cli.py 1024 --random --rounds=2
# Windows runtime validation (needs a Windows 10/11 x64 machine with WebView2):
#   extract release/DragZone-0.1.0-windows-amd64.zip, run DragZone.exe, allow Private networks,
#   transfer both directions with the macOS app on the same LAN, verify SHA-256 and Documents folder.
```
