# Performance & Benchmarks

All numbers were measured on the development machine unless noted otherwise:

- Apple **M4** (10 cores), 16 GB RAM, macOS 26.5, internal APFS SSD (1.8 TB volume), wired-free
  same-host loopback traffic (no Wi-Fi hop, no switch, no second host).
- Go 1.26.2, Wails 2.17.4. Single runs are reported as observed; treat small deltas as noise.

Reproduce:

```sh
go test ./internal/engine -run '^$' -bench 'Benchmark(HashSHA256_1GiB|TLSHandshakeLoopback|SmallFileRoundTrip|Transfer8MiB|Transfer512MiB)$' \
  -benchmem -benchtime=2s
python3 scripts/bench_cli.py 1024 --random --rounds=2
```

## 1. Engine micro/macro benchmarks (in-process, loopback TLS)

Command: `go test ./internal/engine -run '^$' -bench . -benchmem -benchtime=2s` (512 MiB with `-benchtime=3x`).

| Benchmark | Result | Notes |
| --- | --- | --- |
| `HashSHA256_1GiB` | **382 ms → 2.81 GB/s**; 1.0 MB allocated, 7 allocs | Streaming pre-hash (1 MiB buffer) using Go's SHA-256 (hardware accelerated). |
| `TLSHandshakeLoopback` | **0.56 ms/op**; 687 KB allocated, 1,207 allocs | Full TCP + TLS 1.3 mutual Ed25519 handshake + `hello` exchange + close. Probes use this path. |
| `SmallFileRoundTrip` (24 B file) | **~20.3 ms/op**; 2.06 MB allocated, 1,776 allocs | End-to-end sequential: pre-hash, handshake, offer/prompt/accept, data, receiver fsync + finalize + complete. Dominated by two `fsync`/APFS flushes and per-transfer setup, not by I/O size. ≈ 49 files/s sequential. |
| `Transfer8MiB` | **37.5 ms/op → 213 MB/s** end-to-end | Includes pre-hash, handshake, windowed stream, SHA-256 verify, `fsync`, finalize. |
| `Transfer64MiB` | see `-bench` output; comparable to 512 MiB minus fixed overheads | |
| `Transfer512MiB` | **796 ms/op → 643 MB/s** end-to-end; 560 MB allocated over the whole transfer (≈1.1× file size churn, not resident simultaneously) | Zero-filled (sparse) source file on APFS. Steady-state throughput includes pre-hash (≈180 ms of the 796 ms) and receiver `fsync`. |

Interpretation:

- Hashing is not the bottleneck (2.8 GB/s). The 16 MiB window with 1 MiB acks allows the sender to
  saturate loopback while keeping memory flat.
- For 8 MiB the fixed costs (pre-hash ~3 ms, two fsyncs, handshake, finalize) dominate; at 512 MiB
  the pipeline approaches steady state.
- Peak memory is independent of file size: the sender holds one 256 KiB frame buffer, a 1 MiB
  hash buffer, TLS record buffers and the Go runtime; the receiver holds one 256 KiB read buffer
  (from `ReadFrame`), a 1 MiB hash state and the window counters.

## 2. Two-process measurement (`scripts/bench_cli.py`)

Two independent `dragzone-cli` processes (separate config dirs and download dirs) connected over
`127.0.0.1`, **1 GiB of random data** (`os.urandom`), receiver auto-accepting:

| Round | Wire time (transferring → done on receiver) | Throughput | End-to-end incl. sender pre-hash | End-to-end throughput |
| --- | --- | --- | --- | --- |
| 1 | 3.618 s | **283 MiB/s** (297 MB/s) | 4.011 s | 255 MiB/s |
| 2 | 6.761 s | **151 MiB/s** (159 MB/s) | 7.156 s | 143 MiB/s |

- SHA-256 of source and received file matched (`sha256_match: true`).
- **Peak RSS:** sender **19.0 MB**, receiver **20.1 MB** for 1 GiB files — memory does not scale
  with file size.
- The second round was slower because the receiver must flush 1 GiB to the SSD (two `fsync`s per
  file) and APFS writeback/compression background work varies; both numbers are far above a
  1 GbE link (≈118 MB/s) so on real LANs the network will be the bottleneck. This is reported as
  observed rather than averaged away.

Additional desktop-app observations in the same session (real `.app` + CLI, same host, real LAN
address `192.168.18.83`):

- 900 MiB random file: sender-side flow completed within the first 1–2 s of accept at >500 MB/s
  as reported by the progress UI; received SHA-256 matched `shasum`.
- 5 GiB sparse file: progress UI showed **≈620–640 MB/s**, ETA counting down from ~8 s; received
  file SHA-256 matched. The sparse source (zero pages served from APFS without disk read) makes
  this an optimistic upper bound, not a general disk-to-disk figure.

## 3. Desktop application footprint (macOS universal build, 0.2.0)

| Metric | Measured | Method |
| --- | --- | --- |
| App bundle size | **23 MB** on disk (`DragZone.app`, universal arm64 + x86_64); zipped release **9.4 MB** | `du -sh` extracted `release/DragZone-0.2.0-macos-universal.zip` |
| Windows executable size | **13.8 MB** (`DragZone.exe`, amd64, cross-compiled; zipped release **5.2 MB**) | `ls -l build/bin/DragZone.exe`, `release/DragZone-0.2.0-windows-amd64.zip` |
| CLI binary | ≈ 19.5 MB universal on macOS (zipped **10.7 MB**); ≈ 10 MB Windows | `lipo`-joined `dragzone-cli`, release zips |
| Engine + QA ready | **0.13–0.17 s** after process start | 3 runs polling status |
| Window on screen | **0.26–0.30 s** after process start | 3 runs polling CGWindowList |
| App process RSS at engine-ready | 72 MB | `ps -o rss` |
| App process RSS after UI loaded (idle) | **110–112 MB** | `ps -o rss` |
| WebKit helper processes (idle) | GPU 43 MB, WebContent 40 MB, Networking 15 MB | `ps` (macOS WebKit always runs these XPC helpers) |
| Total idle memory incl. helpers | **≈210 MB** | sum of the above; this is the cost of using the system webview |
| CLI node RSS (idle / 1 GiB transfer) | ≈ 15–20 MB | `ps` sampling in `bench_cli.py` |

### Idle CPU optimization (measured, then fixed)

Initial idle measurement over a 10 s window: `DragZone` 5.0 %, WebKit GPU 12.0 %, WebKit WebContent
10.6 % (~28 % of one core) with no transfers and no prompts open. Cause: infinite CSS animations
(status-dot pulsing `box-shadow`, radar rings, progress-bar sheen) kept the webview compositing
at display refresh rate. Those idle animations were removed (static dot/rings; progress sheen
removed; only short-lived spinners/indeterminate bars animate while an operation is visibly in
progress).

After the fix, same 10 s idle window:

| Process | CPU time / 10 s | % of one core |
| --- | --- | --- |
| DragZone (Go + Wails) | 0.07 s | 0.7 % |
| com.apple.WebKit.GPU | 0.15 s | 1.5 % |
| com.apple.WebKit.WebContent | 0.09 s | 0.9 % |
| com.apple.WebKit.Networking | 0.00 s | 0.0 % |
| **Total** | **0.31 s** | **≈3.1 %** |

(≈28 % → ≈3 % total; the remaining CPU is WebKit's baseline for a visible window plus the engine's
discovery/probe timers — probes occur every 8 s per reachable peer, discovery announcements every
2.5 s.)

## 4. Protocol behavior under constrained conditions (functional, not throughput)

From the automated fault-injection tests (`internal/engine/fault_test.go`):

- Connection cut mid-transfer (proxy closes after N bytes): automatic resume completes with
  matching SHA-256 on attempt 2 (40 MiB, cut at 18 MiB) and attempt 3 (24 MiB, two cuts at 6 MiB).
- Throttled link (token bucket 6 MiB/s, 18 MiB file): completes in ~2.2 s, positive speed/ETA
  reported continuously; paused link: sender progress stops within window + socket slack, resumes
  cleanly after unpause.
- Tampered partial at resume: detected by full-file SHA-256; transfer fails, no final file, no
  partial left.

## 5. Comparison with alternative transports

No quantitative comparison against QUIC or WebRTC implementations was performed, and none is
claimed. Reasons:

- The requirements are met by TCP + TLS 1.3; both alternatives would carry the same framing,
  streaming, hashing and filesystem pipeline, which dominates our measured runtime.
- On a LAN, all reliable transports converge to link speed (1 GbE ≈ 118 MB/s, Wi-Fi typically
  20–80 MB/s); our loopback pipeline already exceeds those figures several-fold, so protocol
  overhead is not the bottleneck in realistic deployments.
- A fair QUIC/WebRTC comparison would require equivalent security (mutual authentication +
  pairing code binding), equivalent flow-control windows and identical test files/conditions;
  building three comparable stacks was out of scope for the initial release.

If an internet-capable mode is added later, WebRTC/QUIC experiments should be repeated with the
same benchmark harness (`bench_test.go` / `bench_cli.py`) and real WAN conditions, and compared
against this TCP baseline.

## 6. Caveats

- All throughput numbers are **single-host** (loopback or the machine's own LAN interface). Real
  two-host Wi-Fi/Ethernet performance depends on the network and was not measured.
- Sparse/zero files read faster than random files on APFS; random-data CLI numbers (151–283 MiB/s)
  are the more conservative end-to-end figures for local storage, though `fsync` behavior on the
  receiver's SSD is a large variable.
- The app's RSS includes WebKit's helper processes; a native (non-webview) UI could be smaller,
  but would trade away the single-codebase UI and drag-and-drop richness described in
  `docs/architecture.md`.
