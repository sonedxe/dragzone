#!/usr/bin/env bash
# Build the macOS desktop app (production, ad-hoc signed) and the headless CLI.
set -euo pipefail
cd "$(dirname "$0")/.."
export PATH="$(go env GOPATH)/bin:$PATH"
command -v wails >/dev/null || { echo "wails CLI v2 not found: go install github.com/wailsapp/wails/v2/cmd/wails@latest" >&2; exit 1; }
wails build -s -skipbindings -clean -trimpath
go build -trimpath -o build/bin/dragzone-cli ./cmd/dragzone-cli
echo "Built build/bin/DragZone.app and build/bin/dragzone-cli"
