#!/usr/bin/env bash
# Build macOS + Windows artifacts and assemble release/ with checksums.
# Run on macOS with Go, Wails v2, Xcode CLT and mingw-w64 installed.
set -euo pipefail
cd "$(dirname "$0")/.."
VERSION="$(sed -n 's/^var Version = "\(.*\)"/\1/p' internal/version/version.go)"
STAGE="$(mktemp -d "${TMPDIR:-/tmp}/dz-package.XXXXXX")"
trap 'rm -rf "$STAGE"' EXIT
rm -rf release && mkdir -p release

echo "==> macOS build"
./scripts/build_macos.sh
mkdir -p "$STAGE/mac"
ditto build/bin/DragZone.app "$STAGE/mac/DragZone.app"
cp build/bin/dragzone-cli "$STAGE/mac/dragzone-cli"

echo "==> Windows cross-build"
./scripts/build_windows.sh
mkdir -p "$STAGE/win" "$STAGE/cli-win" "$STAGE/cli-mac"
cp build/bin/DragZone.exe "$STAGE/win/DragZone.exe"
cp build/bin/dragzone-cli.exe "$STAGE/cli-win/dragzone-cli.exe"
cp "$STAGE/mac/dragzone-cli" "$STAGE/cli-mac/dragzone-cli"

cat > "$STAGE/win/README-WINDOWS.txt" <<'EOF'
DragZone for Windows (64-bit, portable)
=======================================
1. Run DragZone.exe. It needs the Microsoft Edge WebView2 Runtime (included with
   Windows 11 and current Windows 10; if missing, install it from Microsoft).
2. This build is not code-signed: if SmartScreen says "Windows protected your PC",
   choose "More info" -> "Run anyway".
3. When Windows Security Firewall asks, allow DragZone on PRIVATE networks so your
   other devices can reach it. On first launch allow local network discovery.
4. Open DragZone on your other computer, wait for it to appear under "Nearby devices",
   then drop files onto the window and accept them on the other side.
   Files are saved to Documents\DragZone (or the folder chosen in Settings).
5. DragZone is LAN-only: no accounts, no cloud, no relay.
NOTE: this executable was cross-compiled from macOS and has not been run on a
Windows machine yet. See docs/testing.md in the repository.
EOF

echo "==> Packaging"
( cd "$STAGE/mac" && zip -qry -X "$OLDPWD/release/DragZone-$VERSION-macos-universal.zip" DragZone.app )
( cd "$STAGE/cli-mac" && zip -qry -X "$OLDPWD/release/dragzone-cli-$VERSION-macos-universal.zip" dragzone-cli )
( cd "$STAGE/win" && zip -qry -X "$OLDPWD/release/DragZone-$VERSION-windows-amd64.zip" DragZone.exe README-WINDOWS.txt )
( cd "$STAGE/cli-win" && zip -qry -X "$OLDPWD/release/dragzone-cli-$VERSION-windows-amd64.zip" dragzone-cli.exe )

( cd release && shasum -a 256 *.zip > SHA256SUMS.txt )
echo "==> release/"
ls -lh release
cat release/SHA256SUMS.txt
