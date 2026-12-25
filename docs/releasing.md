# Versioning, Releases and Updates

## 1. Versioning policy (Semantic Versioning 2.0.0)

DragZone uses [SemVer](https://semver.org/): `MAJOR.MINOR.PATCH`.

| Change | Version bump | Example |
| --- | --- | --- |
| Bug fixes only, no new features or settings | **PATCH** (`0.2.x`) | 0.2.0 → 0.2.1 |
| New backwards-compatible features, UI additions, new settings, new local files | **MINOR** (`0.x`) | 0.1.0 → 0.2.0 |
| Breaking changes (for `0.y.z` these may also land in MINOR; from 1.0.0 in MAJOR) | MINOR pre-1.0 / MAJOR ≥1.0 | 1.0.0 → 2.0.0 |

Notes for the `0.y.z` phase (initial development):

- The public API is not frozen yet, but we still keep changes backwards compatible whenever
  possible: 0.1.0 and 0.2.0 speak the same protocol and accept each other's transfers.
- **Why 0.2.0 and not 0.1.1 for the v0.1.0 follow-up:** that release added real functionality
  (persistent history + Clear, one-click in-app updates with their own dialog/settings/external
  check, folder→ZIP compression, universal Intel+Apple Silicon build) alongside the Windows
  “Show” fix. New features ⇒ MINOR ⇒ **0.2.0**. If only the “Show” fix had shipped, it would
  have been **0.1.1**.
- The **wire protocol is versioned independently** (`DZP/1`, `"v":1` in control messages).
  Protocol changes that break compatibility require a new protocol version and a `hello`
  capability negotiation; the app version does not have to change for protocol-only work, and a
  protocol bump does not automatically imply an app MAJOR bump while the protocol remains
  backwards compatible.
- Displayed/compared versions are `vX.Y.Z` (leading `v` only in tags; the updater strips it).
  Pre-release tags (`-rc.1`) are ignored by the update feed because it uses GitHub's
  `/releases/latest` endpoint (which excludes drafts and pre-releases).

Where the version lives (must match at release time):

| Location | Purpose |
| --- | --- |
| `internal/version/version.go` → `var Version` | Single source of truth at runtime, `--version`, protocol `hello`, update checks, `scripts/package.sh` (reads it with `sed`) |
| `wails.json` → `info.productVersion` | Bundle/executable metadata (macOS `Info.plist`, Windows version resource) |
| `CHANGELOG.md` | Human-readable notes, top section must match the new version |
| `release_notes.go` → `bundledReleaseNotes[version]` | “What's new in vX” shown in Settings → About on that build |
| Git tag `vX.Y.Z` + GitHub Release | Distribution and the live update feed |

## 2. How in-app updates work

1. **Feed:** GitHub Releases of `sonedxe/dragzone`.
   `GET https://api.github.com/repos/sonedxe/dragzone/releases/latest` (no auth; the only external
   request the app makes). It is checked ~2.5 s after launch when *Check for updates
   automatically* is on (default) and whenever the user clicks *Check for updates*.
   `DRAGZONE_UPDATE_API` / `DRAGZONE_UPDATE_REPO` override the feed for QA (http allowed only for
   overrides).
2. **Version comparison:** `tag_name` (leading `v` stripped) is compared numerically with the
   running version. A higher version makes the update *available*; release body (`body`) becomes
   “What's new”; `html_url` is used for *Release notes* (opened only after validating that it is
   `https://github.com/sonedxe/dragzone/...`).
3. **Asset selection:** expected name `DragZone-<ver>-<platform>-<arch>.zip`
   (`platform` ∈ `macos`, `windows`; `arch` ∈ `universal`, `arm64`, `amd64`). On macOS the
   **universal** package is preferred (`DragZone-<ver>-macos-universal.zip`, Apple Silicon + Intel
   in one bundle) with `macos-arm64` / `macos-amd64` as fallback. `SHA256SUMS.txt` must be present
   and list the chosen package; otherwise the update is shown as *not installable* (manual
   download only).
4. **Download & verification:** first the checksum manifest is fetched; then the zip is streamed
   to `<ConfigDir>/updates/<asset>.zip` (400 MiB safety cap, progress events every ~150 ms). The
   SHA-256 must match both `SHA256SUMS.txt` and, when present, the asset `digest` from the API. On
   failure nothing is kept.
5. **Install:**
   - **macOS:** the zip is extracted to `updates/v<ver>-<pid>/` (zip-slip/symlink/entry/size
     guards), `codesign --verify --deep --strict` must pass for the new `DragZone.app`, then
     `apply-<ver>.sh` is started detached. The app quits (~0.7 s later); the helper waits for the
     old PID to exit, moves the old bundle to `DragZone.app.updating-backup`, moves the new bundle
     into place, removes the quarantine attribute, relaunches (`open` normally; direct execution
     when `DRAGZONE_*` override variables are present), deletes the backup, staging directory and
     itself. If the move fails the backup is restored and the old app reopened. App Translocation
     or a non-writable bundle folder are detected beforehand and reported to the user.
   - **Windows:** the new `DragZone.exe` is extracted next to the running one, the running exe is
     renamed to `DragZone.exe.old` (allowed while running), the new exe renamed into place (rolled
     back on failure), the new version started, and the old app quits. `.old`/`.new` leftovers are
     removed at the next start.
6. **After restart:** the new build runs; the next check reports *up to date* (its own release
   notes are available via GitHub when the running version equals the latest release, or from the
   bundled notes in Settings).
7. **Opt-out:** turning off *Check for updates automatically* stops the startup check; manual
   checks still work. No personal data, identifiers, or file data are sent with the request.

## 3. Release checklist

```sh
# 0. Prerequisites: macOS with Xcode CLT, Go 1.26+, Wails v2.17.4 CLI, mingw-w64 (for Windows)
export PATH="$(go env GOPATH)/bin:$PATH"

# 1. Bump the version in ALL places listed in §1:
#    internal/version/version.go, wails.json, CHANGELOG.md (new section),
#    release_notes.go (bundledReleaseNotes[newVersion]), README/docs artifact names.
#    Update docs/testing.md, docs/benchmarks.md if behavior changed.

# 2. Verify
go vet ./... && go test -race ./...
./scripts/build_macos.sh                      # universal .app + universal CLI
go build -o build/bin/dragzone-cli ./cmd/dragzone-cli   # (overwritten by build_macos.sh; keeps native)
python3 scripts/e2e_cli.py
python3 scripts/e2e_gui.py
python3 scripts/e2e_update_macos.py           # builds a fake 0.99.0 feed and updates the real app
python3 scripts/bench_cli.py 1024 --random --rounds=2

# 3. Build & package (macOS universal, Windows x64, CLIs, SHA256SUMS.txt)
./scripts/package.sh

# 4. Smoke-test the packaged macOS app
(cd release && shasum -a 256 -c SHA256SUMS.txt)

# 5. Publish
git add -A && git commit -m "Release vX.Y.Z"
git tag -a vX.Y.Z -m "DragZone vX.Y.Z" && git push origin main vX.Y.Z
```

Then create the GitHub Release for `vX.Y.Z` (as **latest**, not a pre-release) with:

- Title: `DragZone vX.Y.Z — <short description>`
- Body: the matching `CHANGELOG.md` section plus install instructions
  (macOS: unzip → *Open Anyway* → allow Local Network + incoming connections; Windows: unzip,
  WebView2, allow on Private networks; both: files go to `Documents/DragZone`).
- Assets (names are the update-feed contract — do not rename):
  - `DragZone-X.Y.Z-macos-universal.zip`
  - `DragZone-X.Y.Z-windows-amd64.zip`
  - `dragzone-cli-X.Y.Z-macos-universal.zip`
  - `dragzone-cli-X.Y.Z-windows-amd64.zip`
  - `SHA256SUMS.txt`

The release can be created via the GitHub UI or the REST API
(`POST /repos/sonedxe/dragzone/releases`, then upload each asset to the returned `upload_url`).
Once published, apps running an earlier 0.2.x+ version show the **Update** pill within one check.

## 4. Compatibility notes

- Apps before 0.2.0 (v0.1.0) do not contain the updater and cannot auto-update; users install
  0.2.0 once manually, then receive future updates in one click.
- A release without `SHA256SUMS.txt`, or whose asset names do not match the scheme above, is
  never installed automatically; the dialog falls back to a *Download* button that opens the
  release page.
- macOS packages must be signed (ad-hoc signing from `wails build` is sufficient for
  `codesign --verify --deep --strict`; real Developer ID signing/notarization would additionally
  avoid Gatekeeper warnings and is compatible with this update flow).
- macOS builds created for a single architecture (`darwin/arm64` or `darwin/amd64`) still work if
  published under the matching `-macos-arm64` / `-macos-amd64` asset names; the universal package
  is always preferred when present.
