#!/usr/bin/env bash
# Build the macOS desktop app (production, ad-hoc signed) and the headless CLI.
set -euo pipefail
cd "$(dirname "$0")/.."
export PATH="$(go env GOPATH)/bin:$PATH"
command -v wails >/dev/null || { echo "wails CLI v2 not found: go install github.com/wailsapp/wails/v2/cmd/wails@latest" >&2; exit 1; }
# Universal macOS app: Apple Silicon (arm64) + Intel (x86_64) in one bundle.
wails build -platform darwin/universal -s -skipbindings -clean -trimpath
# Universal headless CLI (lipo joins the two architecture builds).
go build -trimpath -o build/bin/dragzone-cli-arm64 ./cmd/dragzone-cli
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -trimpath -o build/bin/dragzone-cli-amd64 ./cmd/dragzone-cli
lipo -create -output build/bin/dragzone-cli build/bin/dragzone-cli-arm64 build/bin/dragzone-cli-amd64
rm -f build/bin/dragzone-cli-arm64 build/bin/dragzone-cli-amd64
echo "Built universal build/bin/DragZone.app and build/bin/dragzone-cli (arm64 + x86_64)"
