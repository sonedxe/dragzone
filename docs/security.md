# Security Model

DragZone is a personal file-transfer utility for one user's own devices on a local network. This
document states the assets, the adversaries considered, how the implementation addresses each,
and—importantly—what it does not protect against.

## 1. Assets

- **File contents and metadata** in transit (filenames, sizes, bytes) — want confidentiality,
  integrity and authenticity of both.
- **Local files and folders** of the receiving user — must not be overwritten, read, executed or
  written outside the chosen download folder because of a malicious sender.
- **Device identity keys**, the **trust list** and the **local transfer history** — must not leak,
  be silently replaced, or be tampered with.
- **Update packages and installed binaries** — must be authentic and unmodified before the app
  replaces itself.
- **Availability** of the app and the device (bounded resource usage).

## 2. Adversaries considered

| # | Adversary | Capability |
| --- | --- | --- |
| A1 | Passive network observer on the LAN / Wi-Fi | Can read packets and metadata. |
| A2 | Active network attacker / MITM | Can intercept, drop, modify, replay, redirect packets; can answer at a spoofed address. |
| A3 | Spoofing device on the LAN | Can send crafted discovery announcements (claiming any name/ID), open arbitrary connections, send malformed/hostile protocol frames and offers. |
| A4 | Malicious peer after acceptance | Controls file contents and filename in an offer; can lie about sizes, send bad offsets, truncate, cancel, stall. |
| A5 | Another local user/process on the same machine | Can read world-readable files; can connect to `127.0.0.1` services; cannot read 0600 files of the user or escalate. |
| A6 | Network-level denial of service | Floods discovery ports or connection attempts. |
| A7 | User error / social engineering | Accepting a file from an unverified device, confirming a pairing code without comparing. |
| A8 | Network attacker on the update path | Can intercept or alter update downloads/API responses (e.g., hostile network without TLS failures). |
| A9 | Abusive release feed | Someone able to publish to the configured repo/feed, or a compromised release account, publishes a malicious "update". |

Out of scope: a compromised OS or user account, malware already running with the user's
privileges, a malicious app that tricks the user into granting accessibility, and internet-scale
attackers (DragZone has no internet-facing components).

## 3. Controls in the implementation

### 3.1 Channel security (A1, A2)

- Every connection (probe, transfer, pairing, completion, cancel notification) uses **TLS 1.3**
  over TCP with fresh ephemeral key exchange; Go's `crypto/tls` provides the implementation.
- **Mutual authentication**: both sides present a self-signed Ed25519 certificate; the public key
  *is* the device identity (`DeviceID = SHA-256(pub)[:16]`). Verification checks structure and
  binding of `CN` to the key, then the `hello` frame must match the certificate's ID.
- **Identity pinning on every operation**: outbound connections pass the expected peer ID from
  the peer table; a different authenticated ID is rejected as `identity_mismatch` before any
  application message is sent. A stale address reused by another device therefore cannot receive
  files intended for the original device, and cannot pass itself off as it.
- **Pairing binds trust to keys, not names or addresses**: a device is trusted only after a SAS
  comparison (§3.2).
- **No custom cryptography**: pairing code = HMAC-SHA-256 over the TLS exporter output with
  domain-separated labels and both device IDs; file integrity uses `crypto/sha256`.

### 3.2 Trust establishment — pairing SAS (A2, A3, A7)

- Discovery is advisory: names, platforms and IDs in mDNS/UDP packets are unauthenticated and
  displayed only as hints alongside an **Unverified** badge and the device's short fingerprint.
- Clicking **Verify** opens a dedicated authenticated connection. Both devices derive a 6-digit
  code from the TLS exporter of *that connection* (`ExportKeyingMaterial("dragzone/pairing/v1",
  initiatorID|responderID, 32)`) plus both device IDs. Because the exporter key differs for every
  TLS session, a MITM that terminates two TLS legs produces two different codes with probability
  1 − 10⁻⁶. The users detect this by comparing screens.
- **Two-sided confirmation**: a device stores the peer's key only after its own user confirms
  *and* the peer's `pair_confirm` arrived with a matching code. A single user cannot complete
  pairing alone. A mismatching confirmation fails both sides (`code_mismatch`).
- If a user confirms without actually comparing the codes (A7), an active MITM present during
  first pairing could succeed; this is inherent to display-comparison pairing. Subsequent
  connections are pinned to the stored key, so the attacker must remain present at first pairing
  only. Re-pairing an existing device repeats the full flow.
- **Verified ≠ immune to a compromised device**: if a verified device's private key is stolen
  (file `identity.json`, mode 0600), the thief can impersonate it. There is no revocation list;
  the user can **Forget** a trusted device in Settings.

### 3.3 Incoming offers and decisions (A3, A4, A7)

- Nothing is accepted automatically by default. Each offer shows sender name, verified/unverified
  status, fingerprint, filename, size, type, destination and a safety note. Requests expire after
  120 s.
- **Auto-accept** exists only as an explicit opt-in setting and applies only to devices in the
  verified trust store. Unverified devices always prompt.
- All offer fields are validated before display or use (types, ranges, hex, filename rules).
- Unknown protocol versions and malformed frames are rejected (`error` + close) without creating
  state; invalid offers fail validation before a transfer record exists.

### 3.4 Filesystem safety (A4)

- **Opaque bytes**: payloads are only written to a partial file and hashed; never parsed,
  executed, or auto-opened. “Show in folder” reveals the containing folder in the OS file manager.
- **Destination confined**: destination = configured download folder (default
  `Documents/DragZone`) + sanitized base name. No sender-controlled path component is ever used.
  Sanitization removes separators, control and bidi characters, escapes Windows device names,
  trims trailing dots/spaces, and caps length preserving the extension.
- **No overwrite**: finalization attempts `link(2)` on POSIX (atomic, fails if exists) and
  `MoveFileEx` without `MOVEFILE_REPLACE_EXISTING` on Windows (fails if exists), iterating
  `name (1)`, `name (2)`, … The receiver never writes to an existing path.
- **Atomic availability of completed files**: data is written to
  `<DownloadDir>/.dragzone-partial/<id>.part` (directory 0700, files 0600) on the same filesystem,
  `fsync`ed, then finalized by link/rename. Partial or failed downloads never appear as final
  files in the destination folder.
- **Integrity before finalization**: size and full-file SHA-256 must match the offer (and the
  `end` frame); a mismatch deletes the partial and reports failure to both sides. A resumed
  prefix is re-hashed and still covered by the final hash; the partial's sidecar (sender ID, size,
  SHA-256, name) is validated and matched by sender + size + SHA-256 before reuse. Tampered or
  stale partials therefore cannot produce a “successful” corrupt file.
- **Cleanup**: cancelled and integrity-failed partials are deleted immediately; abandoned
  partials/sidecars older than 7 days are removed at startup; they never live outside the partial
  directory.

### 3.5 Memory, CPU and connection limits (A3, A6)

- Frame parsing allocates at most `MaxDataSize` (≈256 KiB) per read and rejects oversized
  headers before allocating; control payloads are capped at 64 KiB and JSON-decoded with fixed
  structs (no unbounded copies, no unsafe deserialization).
- Streaming uses fixed buffers (256 KiB chunk buffer + 1 MiB hash buffer + 16 MiB max in-flight
  window); memory usage does not grow with file size.
- Limits: 64 concurrent incoming connections (excess immediately closed), 10 s handshake
  deadline, idle timeouts, 8 pending offers, 2 active incoming, 2 send workers, 64 queued sends,
  32 files per drop, 1 TiB max file size.
- Every blocking network operation has a deadline or context; cancellations and disconnects
  release file handles, delete or retain partials per policy, and clear pending maps. Tests run
  under the Go race detector.
- Flooding is mitigated but not eliminated: a hostile LAN host can still consume CPU/bandwidth
  for connection attempts or discovery packets until it is blocked at the network layer.

### 3.6 Cancellation authorization

Cross-connection `cancel` frames (used when the sender's data socket is blocked) are accepted only
if the authenticated certificate device ID equals the original sender of the transfer; the tests
include an “intruder cancels someone else's transfer” case that must be ignored.

### 3.7 Local data at rest and privacy (A5)

- Config directory (macOS `~/Library/Application Support/DragZone`, Windows `%AppData%\DragZone`,
  created 0700) contains:
  - `identity.json` (0600): 32-byte Ed25519 seed. No password/biometric protection — anyone who
    can read this file as the user can impersonate the device.
  - `peers.json` (0600): verified device IDs, names, public keys, timestamps.
  - `config.json` (0600): settings; corrupt files are preserved as `.corrupt` and defaults used.
- Partial files and final files are 0600/0644 respectively, created by the app with the user's
  umask; they live in the user's Documents folder (readable by the user and OS backup, as any
  document).
- History and transfer state are **in-memory only** and disappear on quit.
- No telemetry, analytics, update checks, accounts, or external network calls exist. The UI is
  served from embedded assets; a Content-Security-Policy meta tag limits scripts/styles/images to
  self. Wails' `EnableFraudulentWebsiteDetection` (which contacts SmartScreen/Google) is
  disabled. The UI inserts all peer-influenced strings via `textContent`, preventing HTML/script
  injection through device names or filenames.
- The app never changes firewall, sharing, or network settings and never asks for admin rights.
- Unencrypted metadata visible to the LAN: mDNS/UDP announcements (device name, platform, version,
  app-level device ID, TCP port), and the fact of TCP connections to port 47833.
- **Persistent history (0.2.0):** finished transfers are stored as metadata only in
  `<ConfigDir>/history.json` (0600, same user-only folder as the identity key): direction, peer
  ID/name/trust flag, filename, saved name and path (incoming only), size, SHA-256, state, detail,
  error code and timestamps; outgoing entries also store the local source path so **Retry** keeps
  working. No file contents are stored. History from a previous session is re-validated on load
  (field formats, terminal states, size limits, control characters rejected); peer-controlled
  strings are rendered with `textContent` like all other peer data. **Clear** or deleting the file
  removes it. It is local plaintext readable by the user's account and by OS backups, like the
  rest of the config folder.
- **Folder compression (0.2.0):** a dropped folder is read locally and written as a ZIP into a
  private temp directory (`dragzone-zip-*`, mode 0600 files) before sending; the archive is removed
  when the transfer ends. Directory symlinks and special files (sockets, devices, FIFOs) are
  skipped to avoid loops and unexpected reads; at most 100,000 entries / 512 GiB are archived.
  Nothing is extracted on the receiving side automatically — the receiver gets an ordinary,
  opaque `<Folder>.zip`.

### 3.8 Update mechanism (A2, A8, A9)

- **Transport:** the update check and downloads go to GitHub over HTTPS (`api.github.com`,
  `github.com`); URL schemes are restricted to `https` (an `http` exception exists only for the
  explicit `DRAGZONE_UPDATE_API` QA override). The release page link is validated to be
  `https://github.com/sonedxe/dragzone/...` before opening a browser.
- **Integrity:** the updater fetches the release's `SHA256SUMS.txt` first and refuses to install
  anything whose package is not listed; the downloaded zip's SHA-256 must match the manifest and,
  when GitHub provides the asset `digest`, that digest too. Only after verification is the zip
  extracted — with protection against path traversal, absolute paths, symlinks, excessive entry
  counts and expanded-size bombs (≤ 8,000 entries, ≤ 900 MiB expanded, ≤ 400 MiB download).
- **macOS authenticity:** the extracted new `DragZone.app` must pass
  `codesign --verify --deep --strict` before the swap script is launched. The swap happens after
  the running process exits, keeps a backup (`DragZone.app.updating-backup`) for rollback, and
  reopens the old bundle if moving the new one fails. App Translocation and non-writable bundle
  locations are detected and refuse automatic installation with an explanation.
- **Windows:** the new `DragZone.exe` is written beside the current executable and swapped via
  rename with rollback; `.new`/`.old` leftovers are cleaned at startup. The executable is not
  Authenticode-signed, so on Windows the SHA-256 verification of the release asset is the
  integrity control.
- **Trust anchor and residual risk (A9):** an attacker who controls the GitHub repository/release
  (or the account) can publish a new release together with matching checksums, and 0.2.x clients
  would install it. This is inherent to self-updating software without an independent signing
  key/notarized identity: SHA-256 verification protects against corrupted or tampered downloads
  and feed-to-asset mismatches, and the macOS signature check ensures the bundle is internally
  consistent/bundle-signed, but both are produced by the same release pipeline. Mitigations in
  place: updates are opt-out (`check_for_updates`), require the user to open the dialog and press
  **Update now** (no silent background installation — the check itself is automatic and silent),
  the dialog shows the installed and target version and the release notes, and the link to notes
  is validated. Recommended before enabling auto-install at scale: protect the GitHub account with
  2FA, and in a future version sign releases with an offline key pinned in the app (or notarize
  with an Apple Developer ID).
- **Availability of install paths:** `InstallabilityCheck` runs before an update is offered as
  one-click; otherwise the dialog offers only *Download* (release page). The app never elevates
  privileges for updates.
- **Data sent:** the check/download requests carry only standard HTTP headers (User-Agent
  `DragZone-Updater`); no device ID, file names, telemetry or identifiers. Automatic checks can be
  disabled; manual checks still work.

## 4. Platform and implementation caveats

- **macOS Local Network privacy**: the app needs the user to allow Local Network access and
  incoming connections on first launch; without it, LAN addresses are blocked by macOS while
  loopback still works. The bundled `Info.plist` provides `NSLocalNetworkUsageDescription` and
  `NSBonjourServices = _dragzone._tcp` so the prompts explain the purpose.
- **Windows** code paths (Known Folder resolution, `MoveFileEx` no-replace, UDP socket options)
  are compiled but were not executed on Windows in this environment; treat Windows runtime
  security behavior as unverified until tested on real hardware.
- The macOS artifact is ad-hoc signed, not Developer-ID signed or notarized; Gatekeeper requires
  an explicit “Open Anyway”. Users who need distribution-grade integrity should sign and notarize
  their own builds.
- **No antivirus / content moderation**: received files may be malicious; the UI warns that
  DragZone doesn't scan or open them. Trusted devices can auto-deliver files if the user enables
  auto-accept.
- **Denial of service is bounded, not prevented** (see §3.5).
- **Update feed compromise** is not preventable by the SHA-256 checks alone (§3.8); see the trust
  anchor discussion there.
- **Traffic analysis**: an observer on the same network sees that two devices communicate and
  how much data flows, even though contents are encrypted.

## 5. Verification evidence

- `internal/identity` tests: certificate validation rejects chains, garbage, tampered
  signatures, wrong CN, CA certificates; pairing code determinism and sensitivity to exporter/IDs.
- `internal/engine` raw-protocol tests: path-traversal offers are rejected before any prompt or
  file; data before accept, wrong offsets, unsupported versions, unknown frames, oversized
  headers, unexpected control frames, and cross-connection cancel from a non-sender are handled
  safely.
- Engine tests: tampered partial fails integrity verification and leaves no final file; source
  file corruption after hashing is detected by the receiver; identity-mismatch test swaps a
  device behind a peer's address and confirms the impostor receives nothing; pairing tests cover
  single-side approval (no trust), decline, and code mismatch (no trust).
- Updater tests (`internal/updater`): version comparison; asset selection incl. universal
  preference and arch fallback; missing checksum manifest → not installable; tampered package,
  unlisted asset, digest mismatch → refused with nothing left on disk; zip-slip, absolute-path,
  symlink, oversized and over-count archives rejected; shell-quoting and helper-script syntax
  checks; in-place installation refused when not running from an app bundle.
- `scripts/e2e_update_macos.py`: full real self-update of the built app against a local
  GitHub-shaped feed (SHA-256 verified, codesign verified, universal bundle swapped, relaunched
  as new version). The Windows swap path is compiled and unit-covered for its shared parts but not
  executed here (see testing.md, Not verified).
- See [testing.md](testing.md) for commands and results.
