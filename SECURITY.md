# Security Policy

## Supported versions

| Version | Supported |
| --- | --- |
| 0.1.x | ✅ |

## Reporting a vulnerability

Please **do not open a public issue** for security problems. Use GitHub's private vulnerability
reporting on this repository (**Security → Report a vulnerability**), or contact the maintainer
listed on the GitHub profile [`sonedxe`](https://github.com/sonedxe).

Include: affected version and platform, a description of the issue, steps to reproduce (a
proof-of-concept or failing test is ideal) and the impact you believe it has. You can expect an
initial response within a few days.

## Scope

In scope:

- The transfer engine and protocol (`internal/engine`, `internal/proto`, `internal/discovery`,
  `internal/identity`, `internal/fsutil`) on macOS and Windows.
- The desktop application (`main.go`, `app.go`, `frontend/dist`): for example injection through
  peer-controlled names or filenames, unsafe file handling, unintended network exposure, or
  bypassing the accept/pairing flow.
- Local state handling: identity key, trusted peer list, partial files, file permissions.

Out of scope (documented limitations — see `docs/security.md`):

- An attacker who already controls the user's OS account or has read access to the user's
  files (including `identity.json`).
- A user confirming a pairing code that does not actually match the other device.
- Denial of service by flooding the LAN/host (bounded by limits, not eliminated).
- Anything requiring internet-wide connectivity: DragZone is LAN-only and has no relay.
- The ad-hoc code signature / lack of Apple notarization in the prebuilt macOS artifact.

## Security model

The threat model, the pairing (SAS) protocol, the guarantees provided by TLS 1.3 + pinned
Ed25519 device keys, and the limits of those guarantees are documented in
[`docs/security.md`](docs/security.md). The wire protocol is specified in
[`docs/protocol.md`](docs/protocol.md).
