# DragZone Protocol — DZP/1

DZP/1 is the application-layer protocol DragZone uses for discovery verification, pairing and
file transfer. It runs over one TLS 1.3 connection per operation (probe, transfer, pairing, or a
cancel notification) on TCP port **47833** (configurable; fallback ports 47834–47842 or
OS-assigned, advertised via discovery). Discovery itself is described in §8.

- Protocol version: **1** (`v` field in every control message; unsupported versions are rejected
  with `error {code:"version_unsupported"}`).
- TLS ALPN: **`dragzone/1`**.
- All integers on the wire are big-endian. Text is UTF-8.

## 1. Identity and transport security

- Each device owns an **Ed25519** key pair. `DeviceID = lowercase_hex(SHA-256(publicKey)[0:16])`
  (32 hex characters). Short display fingerprint: first 8 hex chars as `XXXX-XXXX`.
- TLS certificate: self-signed X.509 v3, `CN = "dragzone:" + DeviceID`, `O = "DragZone"`,
  `KeyUsage = digitalSignature`, EKU server+client auth, `IsCA = false`, valid 2024–2074
  (deterministic: Ed25519 signatures are deterministic).
- Both sides present certificates (`RequireAnyClientCert`). The client uses
  `InsecureSkipVerify` **only** to replace PKI validation with `VerifyPeerCertificate`, which
  requires: exactly one certificate, Ed25519 key, self-signature valid, not a CA, CN exactly
  `dragzone:<hex(SHA-256(pub)[:16])>`.
- TLS 1.3 only. After the handshake both peers concurrently send `hello`; each verifies that
  `hello.device_id` equals the certificate-derived ID. Outbound dials additionally require the
  authenticated ID to equal the expected peer's ID (probe/transfer/pairing/cancel).
- Certificate validity is *authentication of a key*, not trust. Trust is established only by
  pairing (§6). Encryption and integrity of every connection come from TLS 1.3.

## 2. Framing

```
+----------------------+-----------+----------------------------+
| Length (uint32 BE)   | Type (u8) | Payload (Length bytes)     |
+----------------------+-----------+----------------------------+
     4 bytes               1 byte
```

- `Length` is the payload length, `1 <= Length <= limit(type)`.
- `Type 0x01` **Control**: JSON object (UTF-8), `Length <= 65536`.
- `Type 0x02` **Data**: binary chunk, `Length <= 262168` (24-byte header + 256 KiB).
- Any other type, a zero length, or a length above the limit is a protocol error; the receiver
  sends `error` where possible and closes the connection.

### 2.1 Data frame payload

```
+---------------------+------------------+-------------------------+
| Transfer ID (16 B)  | Offset (uint64)  | File data (1..256 KiB)  |
+---------------------+------------------+-------------------------+
```

`Transfer ID` is the raw 16 bytes of the 32-hex-char transfer ID. `Offset` is the file offset of
the first byte of `File data`. Offsets must be strictly sequential (`offset == bytes received so
far`), monotonic, and `offset + len(data) <= size`.

## 3. Control messages

All control messages are JSON objects with `"v":1` and `"type":"<name>"`. Unknown JSON fields are
ignored; missing/malformed fields fail validation. Shared field names:

| Field | Used by | Meaning |
| --- | --- | --- |
| `device_id` | hello | 32 lowercase hex device ID |
| `name` | hello | display name, 1–192 bytes, printable, non-blank |
| `platform` | hello | `macos`, `windows`, `linux`, `android`, `ios`, … (≤16 printable chars) |
| `app_version` | hello | ≤32 printable chars |
| `features` | hello | ≤16 tokens, each 1–32 printable chars (`resume-v1`, `pair-v1` advertised) |
| `transfer_id` | offer, accept, reject, ack, end, complete, cancel | 32 lowercase hex chars (random 128-bit) |
| `file_name` | offer | original base filename, validated (see §3.1) |
| `size` | offer, end | 0 … 2^40 (1 TiB) |
| `sha256` | offer, end | 64 lowercase hex chars, SHA-256 of the whole file |
| `offset` | accept | 0 … 2^40; resume start offset |
| `received` | ack | 0 … 2^40; bytes written on the receiver |
| `saved_name` | complete | final base filename on the receiver (no separators, ≤300 bytes, printable) |
| `reason` | reject, cancel, pair_cancel, pair_result | closed token set per message |
| `detail` | reject, cancel, error | optional human text (≤256 printable bytes) |
| `code` | error, pair_confirm | error code token / pairing code |
| `nonce` | ping, pong | 1–64 printable chars, echoed |
| `session_id` | pair_begin | 32 lowercase hex chars |
| `approved` | pair_result | boolean |

### 3.1 Filename rules

`file_name` in `offer` must be a plain single path component: valid UTF-8, 1–255 bytes, not `.`
or `..`, no `/`, no `\`, no C0 control characters (0x00–0x1F) and no DEL (0x7F). The receiver
additionally sanitizes before touching its filesystem (`fsutil.SanitizeFileName`): strips any
directory part, drops remaining control and bidi/format characters, replaces `< > : " / \ | ? *`
with `_`, trims leading spaces and trailing spaces/dots, escapes Windows reserved device names
(`CON`, `PRN`, `AUX`, `NUL`, `COM1-9`, `LPT1-9`, with any extension) by prefixing `_`, and
truncates to ≤140 runes / ≤180 bytes preserving the extension. Display and storage names are
rendered with `textContent`, never as HTML.

### 3.2 Message reference

| Type | Direction | Fields (beyond `v`, `type`) | Semantics |
| --- | --- | --- | --- |
| `hello` | both, first frame | `device_id, name, platform, app_version, features` | Identity greeting; `device_id` must match the certificate. |
| `offer` | sender→receiver | `transfer_id, file_name, size, sha256` | Requests transfer of a file with known size and full-file SHA-256. One offer per connection. |
| `accept` | receiver→sender | `transfer_id, offset` | Receiver accepted (or auto-resumed) and is ready to write from `offset`. `offset <= size`. |
| `reject` | receiver→sender | `transfer_id, reason, detail?` | `reason ∈ {declined, timeout, busy, too_large, disabled, cancelled, duplicate, invalid, error}`. Terminal for the offer. |
| `ack` | receiver→sender | `transfer_id, received` | Bytes durably written to the partial file (application-level flow control). |
| `end` | sender→receiver | `transfer_id, size, sha256` | All data sent; asks the receiver to verify and finalize. Must equal the offer values. |
| `complete` | receiver→sender | `transfer_id, saved_name` | The file was written, verified, fsynced, atomically finalized, and the sidecar removed. Final success ack. |
| `cancel` | both directions | `transfer_id, reason, detail?` | Aborts a pending or active transfer. `reason ∈ {user, timeout, write_failed, integrity_failed, protocol_error, sender_error, receiver_error, shutdown, file_changed, storage_failure}`. |
| `error` | both | `code, detail?` | Fatal protocol error; connection closes. `code ∈ {version_unsupported, bad_message, too_large, unexpected_frame, internal, identity_mismatch, timeout}`. |
| `ping` / `pong` | both | `nonce` | Keepalive/echo; `pong` echoes `nonce`. |
| `pair_begin` | initiator→responder | `session_id` | Starts pairing; both sides derive the code from the TLS exporter. |
| `pair_confirm` | both | `code` | User confirmed the code (`ddd ddd`). Receiving side compares with its own code. |
| `pair_cancel` | both | `reason` | `declined`, `timeout`, `cancelled`, `error`, `code_mismatch`. |
| `pair_result` | both | `approved, reason?` | `approved:true` after both confirmations; otherwise failure with reason. |

## 4. Limits and timers

| Constant | Value |
| --- | --- |
| Max control payload | 64 KiB |
| Data chunk | 256 KiB (≥1 byte) |
| Flow-control window | 16 MiB unacknowledged |
| Ack interval | every ≥1 MiB received (and end implies full receipt) |
| Max file size | 1 TiB |
| Max pending offers (awaiting user) | 8 |
| Max active incoming transfers | 2 |
| Send workers / queued sends | 2 / 64 |
| Files per UI drop | 32 |
| Concurrent incoming connections | 64 (semaphore; excess closed) |
| Outgoing attempts (auto-resume) | 3, backoff 0.8 s then 1.6 s |
| TCP dial timeout | 5 s (manual connect: 6 s; cancel notification: 3 s) |
| TLS handshake timeout | 10 s |
| Offer decision timeout | 120 s (sender waits 125 s) |
| Completion wait | 90 s |
| Socket write deadline | 30 s during data, 5 s for control frames, 2 s for cancel |
| Sender stall timeout (no ack progress while window full) | 45 s |
| Receiver interrupted → expired | 60 s (partial + metadata kept for manual retry) |
| Partial file retention | 7 days (cleanup at startup) |
| Pairing session timeout | 6 min |
| Probe timeout / interval / failure backoff | 4 s / 8 s reachable / 2, 5, 10, 20 s |
| Peer expiry (non-manual) | 25 s without discovery sighting or successful probe |
| Inbound-only peer TTL | 60 s |

## 5. Transfer flows

### 5.1 Normal transfer

```
sender                                              receiver
  │ ── TLS 1.3 handshake, ALPN dragzone/1 ─────────────► │
  │ ── hello ─────────────────────────────────────────► │
  │ ◄───────────────────────────────────────── hello ── │
  │ ── offer{id,name,size,sha256} ────────────────────► │   validate, dedupe, limits, plan
  │                                                     │   (no partial match → offset 0)
  │ ◄────────────────────── accept{id,offset:0} ─────── │   after user Accept/policy
  │ ── data(offset=0) … data(offset=n) ───────────────► │   write to .part, hash
  │ ◄──────────────────────────── ack{received≥1MiB} ── │   every ≥1 MiB
  │      … window ≤ 16 MiB unacked …                    │
  │ ── end{id,size,sha256} ───────────────────────────► │   received==size? hash==sha? fsync
  │                                                     │   finalize no-overwrite; rm sidecar
  │ ◄───────────────────── complete{id,saved_name} ─── │
  │   success (only now)                                │   success
```

### 5.2 Receiver decision

- New offer → `incoming` record + UI prompt (or immediate acceptance when
  `auto_accept_trusted && peer verified`).
- Decline → `reject{reason:"declined"}`; no file is created.
- No decision in 120 s → `reject{reason:"timeout"}`.
- While awaiting a decision the receiver still reads the connection so a sender `cancel` or a
  disconnect withdraws the prompt immediately (`offer_closed`).

### 5.3 Automatic resume after connection loss

1. Sender's connection fails mid-transfer (EOF, reset, stall, write deadline). Partial data stays
   on the receiver (`.dragzone-partial/<id>.part` + `<id>.json` with sender, name, original size,
   SHA-256, part filename). Receiver marks the transfer `interrupted` and starts a 60 s timer.
2. Sender (still within 3 attempts) waits 0.8 s / 1.6 s and dials the peer again with the **same
   `transfer_id`** and a fresh `offer` carrying the same `name`, `size`, `sha256`.
3. Receiver sees the `interrupted` record with matching sender/size/SHA-256. It sizes the partial
   file, truncates it to that offset, re-hashes the existing prefix, rewrites the sidecar, and
   replies `accept{id, offset}` **without prompting again**.
4. Sender seeks to `offset` and streams the remainder. `end` verification covers the entire file
   (prefix + new bytes). Any mismatch (e.g., corrupted partial) → `cancel{integrity_failed}`,
   partial deleted, both sides report failure.

### 5.4 Manual retry with a fresh ID, adopting an old partial

`RetryTransfer` starts a new transfer with a new `transfer_id`. On `offer`, if no record exists
for the new ID, the receiver scans `.dragzone-partial/*.json` for a sidecar from the same sender
with the same size and SHA-256 whose `.part` file is not owned by an active transfer. If found,
the part file is renamed to the new ID, the old sidecar is removed, the old interrupted record is
superseded, and `accept{offset}` offers the existing bytes (the UI shows “Resumes an interrupted
transfer at X of Y”). The receiver still prompts the user for the new offer. Final full-file
SHA-256 verification catches any stale or tampered partial.

### 5.5 Idempotent completion and duplicates

| Situation | Receiver behavior |
| --- | --- |
| `offer` for a `done` record with identical sender, size, SHA-256 | reply `complete{id, saved_name}` immediately; no prompt, no second file |
| `offer` while the same ID is `pending` or `receiving` | `reject{reason:"duplicate"}` |
| `offer` for an `interrupted` record with matching metadata | resume accept (§5.3) |
| `offer` for an `interrupted` record with different metadata | `reject{reason:"invalid"}` |
| `offer` for a `cancelled`/`rejected` record | `reject{reason:"cancelled"}` |
| `offer` for an `expired`/`failed` record | treated as a new offer (prompt again) |
| duplicate `data` (same offset) | protocol error → `cancel{protocol_error}`, partial deleted |
| `ack` with `received` not increasing or `> size` | protocol error on sender (fatal) |
| duplicate/late `cancel` after `done` | ignored (`cancel` for non-matching ID closes nothing) |

Because a resent `offer` after a lost `complete` yields `complete` again instead of `accept`, the
sender terminates successfully even if the first completion acknowledgment was lost.

### 5.6 Flow control and backpressure

- The sender never has more than `16 MiB` unacknowledged. Every `data` frame adds its length to
  the in-flight count; `ack.received` releases window. Acks are sent after at least `1 MiB` of
  newly written data (not on every chunk), and never for the final byte range unless `end`
  follows (the sender always sends `end` after the last data frame).
- Both sides use synchronous bounded writes and bounded buffers: the sender reuses one 256 KiB
  buffer; the receiver writes each chunk directly to the partial file and hashes it incrementally
  (1 MiB pre-hash buffer on the sender). Memory is independent of file size.
- Sender behavior when blocked on window/acks: wait on acks, incoming control events (cancel,
  complete, errors, EOF), cancellation, and a 250 ms tick; if no ack progress occurs for 45 s the
  attempt fails with a retryable stall error.
- Socket writes have a 30 s deadline; reads during waits are polled at ≤250 ms so user cancel
  is observed promptly even when the socket is stalled.

### 5.7 Cancellation

- **Sender, waiting for acceptance:** sends `cancel{reason:"user"}` on the same connection and
  marks the transfer `cancelled`. Receiver withdraws the pending offer (`offer_closed` reason
  `cancelled`, transfer `cancelled`).
- **Sender, during streaming/verification:** a context watcher expires the connection's read and
  write deadlines, unblocking any 30 s socket write. Because the TLS stream may be in an
  indeterminate state mid-record, the cancel is delivered on a **new authenticated connection**:
  `hello`, then `cancel{transfer_id, reason:"user"}`. The receiver applies it only if the
  authenticated `device_id` equals the original sender of that transfer (otherwise the frame is
  ignored and the connection closed). The receiver deletes the partial and sidecar, marks the
  transfer `cancelled` (“Cancelled by *sender*”), and closes the data connection.
- **Receiver, active:** sends `cancel{reason:"user"}` on the data connection, deletes partial and
  sidecar, marks `cancelled`, then closes gracefully. Sender sees the cancel frame before EOF,
  reports `cancelled` (“Cancelled on *receiver*”).
- **Receiver, pending offer:** handled by Decline (`reject{reason:"declined"}`).
- **Graceful close:** after sending a terminal control frame on a connection that may still have
  unread inbound data, the sender of the frame calls `CloseWrite()` (TLS `close_notify`), drains
  inbound for up to 1.5 s, then closes. This prevents a TCP RST from discarding the final frame.
- **File changed locally:** if the source file changes during pre-hash it fails before any offer;
  if it changes between hash and streaming (size/mtime check) or shrinks while streaming, the
  sender sends `cancel{reason:"file_changed"}`; if content changes without size/mtime change the
  receiver's integrity check fails and reports `integrity_failed`.

### 5.8 Receiver write and storage failures

- Partial directory creation / open / truncate / prefix hash / sidecar write failure before
  `accept`: reply `reject{reason:"error"}` (sender: rejected, “couldn't prepare to save”). If
  `accept` itself cannot be written, the record becomes `interrupted` and the connection closes;
  the sender's automatic retry resumes it.
- Write failure during data (`ENOSPC`, I/O error): `cancel{reason:"write_failed"}`; partial +
  sidecar are kept; transfer `failed` (`write_failed`, resumable). Sender marks
  `receiver_storage`, resumable; **Retry** creates a new ID and resumes (§5.4).
- `fsync`/finalize failure: `cancel{reason:"storage_failure"}`; partial kept; resumable.
- Integrity failure: `cancel{reason:"integrity_failed"}`; partial and sidecar are deleted; no
  final file; sender marks `integrity_failed` (resumable manually).

## 6. Pairing (Short Authentication String)

```
code = format6( HMAC-SHA256( key   = TLS-ExportKeyingMaterial("dragzone/pairing/v1",
                                                              initiatorID + "|" + responderID, 32),
                             data  = "dragzone-pair-code-v1|" + initiatorID + "|" + responderID )
                mod 1_000_000 )                       // "482 917"
```

1. The initiator dials the peer (authenticated, ID pinned), derives the code, sends
   `pair_begin{session_id}`, and shows its prompt.
2. The responder derives the code on the same TLS connection and shows its prompt.
3. Each user compares the two screens and confirms locally (`pair_confirm{code}`), or cancels
   (`pair_cancel{reason}`).
4. A side that receives `pair_confirm` compares the received `code` (spaces ignored) with its own;
   a mismatch fails the session with `pair_cancel{reason:"code_mismatch"}` on both sides and
   nothing is trusted.
5. Once a side has both its own confirmation sent and the peer's matching confirmation, it stores
   `{device_id, name, public_key, paired_at}` in `peers.json` (0600, atomic write), sends
   `pair_result{approved:true}`, emits `pair_closed{ok:true}`, and closes the connection.
   `pair_result{approved:false, reason}` or `pair_cancel` fails the session.
6. Prompt timeouts and connection loss fail the session (`declined`, `timeout`, `error`).
   Re-pairing an already-trusted device repeats the full flow; `UntrustPeer` removes trust
   locally.

Because the exporter key is unique to each TLS session, an active man-in-the-middle that
terminates two TLS connections obtains two independent exporter keys and therefore two different
codes (with overwhelming probability), which the users detect when comparing screens. The code
derivation is symmetric only if both sides agree on roles and device IDs.

## 7. Errors and failure reasons

- **Error codes:** `version_unsupported` (peer `v` ≠ 1), `bad_message` (invalid JSON/fields or
  unsupported type), `too_large`, `unexpected_frame` (e.g. data before accept, `end` without
  active transfer, sender-sent `accept`), `internal`, `identity_mismatch`, `timeout`.
- **Reject reasons and sender-facing result:**

  | reason | sender state | detail |
  | --- | --- | --- |
  | `declined` | rejected | “*peer* declined the transfer” |
  | `timeout` | rejected | “*peer* didn't respond in time” |
  | `busy` | rejected | “*peer* is busy with other transfers right now” |
  | `too_large` | rejected | “*peer* can't accept a file this large” |
  | `cancelled` | rejected | “The transfer was cancelled on *peer*” |
  | `duplicate` | rejected | “*peer* already has a pending request for this file” |
  | `disabled` | rejected | “*peer* isn't accepting files right now” |
  | `invalid` | rejected | “*peer* couldn't accept the transfer (invalid)” |
  | `error` | rejected (`receiver_error`) | “*peer* couldn't prepare to save the file (storage error)” |

- **Cancel reasons seen by the sender:** `user` → cancelled (“Cancelled on *peer*”);
  `integrity_failed` → failed (`integrity_failed`, resumable); `write_failed`/`storage_failure` →
  failed (`receiver_storage`, resumable); `file_changed` → failed (`file_changed`, resumable);
  `timeout` → cancelled; anything else → cancelled.
- **Retryable network failures** (dial/TLS failure other than identity mismatch, EOF/reset before
  completion, write deadline, 45 s stall, missing `complete`) → automatic resume up to 3 attempts;
  then `failed` with `error_code` `network`/`stalled`/`timeout`, `resumable: true`.
- **Fatal non-retryable:** identity mismatch, version/protocol errors (`protocol_error`),
  file unreadable/changed before send, peer cancel with integrity/storage/file_changed.
- `hello`/frame validation failures produce `error` and connection close without touching
  transfer state.

## 8. Discovery records (outside DZP/1)

### 8.1 mDNS / DNS-SD

- Service: `_dragzone._tcp` in `local.`; instance name `DragZone-<device_id[:8]>`; port = TCP port.
- TXT: `id=<device_id>`, `name=<display name>`, `platform=<platform>`, `ver=<app_version>`,
  `proto=1`. Values are truncated to stay inside DNS TXT limits (name ≤180 bytes).
- Browsing restarts every 9 s to refresh answers; results are advisory (see §1 for verification).

### 8.2 UDP broadcast fallback

- Default UDP port **47834** (env `DRAGZONE_DISCOVERY_PORT`); socket options `SO_REUSEADDR`,
  `SO_REUSEPORT` (non-Windows), `SO_BROADCAST`, bound `0.0.0.0`; multiple instances per host
  allowed.
- Targets: `255.255.255.255:port`, each IPv4 broadcast-capable interface's directed broadcast,
  and `127.0.0.1:port` (same-host instances).
- Packets are single-line JSON ≤2048 bytes:
  - `{"t":"announce","id":"…","name":"…","platform":"…","ver":"…","port":47833,"udp":47834,"proto":1}`
    sent every 2.5 s and ~90 ms after start; responses to probes are sent to the broadcast targets
    plus unicast to the prober's source IP and advertised `udp` port.
  - `{"t":"probe","id":"…","udp":47834,"proto":1}` sent ~120 ms and ~1.1 s after start.
- Receivers validate `proto==1`, 32-hex `id`, non-empty printable fields (name ≤192 bytes,
  platform ≤16, ver ≤32, port 1–65535), ignore their own ID, and parse failures silently.
- The peer address is `source IP : announced TCP port`. Only the engine's authenticated probe
  turns a sighting into *reachable*.

## 9. Versioning and extensibility

- A peer with a different `v` receives `error{code:"version_unsupported"}` on its first control
  frame; `features` in `hello` negotiates optional capabilities (`resume-v1`, `pair-v1` are
  always advertised by v1 peers). New optional JSON fields are ignored by older peers; new
  message types fail validation (`bad_message`) and close that connection only.
- One transfer per connection keeps state machines small. Multiple concurrent transfers use
  multiple connections (bounded by the 2-worker send queue and 2-active incoming limit).
- The `hello` name/platform/app_version fields and the pairing/transfer messages are transport
  agnostic; a future UDP-based transport (e.g. QUIC streams) can carry the same frames with the
  same exporter-based pairing (TLS exporter is available in QUIC as well).
