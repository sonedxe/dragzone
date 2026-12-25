#!/usr/bin/env bash
# Cross-compile the Windows x64 desktop app and CLI from macOS/Linux with mingw-w64.
# Requires: x86_64-w64-mingw32-gcc / g++ (e.g. `brew install mingw-w64`).
set -euo pipefail
cd "$(dirname "$0")/.."
export PATH="$(go env GOPATH)/bin:$PATH"
command -v wails >/dev/null || { echo "wails CLI v2 not found: go install github.com/wailsapp/wails/v2/cmd/wails@latest" >&2; exit 1; }
command -v x86_64-w64-mingw32-gcc >/dev/null || { echo "mingw-w64 not found (brew install mingw-w64)" >&2; exit 1; }
export CGO_ENABLED=1 GOOS=windows GOARCH=amd64
export CC=x86_64-w64-mingw32-gcc CXX=x86_64-w64-mingw32-g++
wails build -platform windows/amd64 -s -skipbindings -clean -trimpath
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -o build/bin/dragzone-cli.exe ./cmd/dragzone-cli
echo "Built build/bin/DragZone.exe and build/bin/dragzone-cli.exe"
