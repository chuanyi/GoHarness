#!/usr/bin/env bash
# Regenerate tui/view/*_gsx.go from the .gsx templates with the go-tui
# fork's own generator (the version go.mod's replace points at).
set -euo pipefail
here="$(cd "$(dirname "$0")/.." && pwd)"
gotui="$(cd "$here/internal-deps/go-tui" && pwd)"
(cd "$gotui" && go run ./cmd/tui generate "$here/tui/view")
