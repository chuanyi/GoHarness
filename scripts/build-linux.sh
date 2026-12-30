#!/usr/bin/env bash
# Cross-platform build helper. Builds the harness for the host
# platform plus optional cross-compiles for Linux amd64.
#
# CGO cross-compile (Windows → Linux) requires a Linux gcc
# cross-toolchain. The standard ways:
#   - Windows: install WSL + `apt install gcc` + use `wsl` to compile
#   - macOS:  brew install x86_64-linux-gnu-gcc (cross) or use Docker
#   - Docker: `docker run --rm -v $(pwd):/src golang:1.22-cross` + this script
#
# Without CGO, the PTY backend compiles to "pty unavailable: cgo
# disabled" — non-functional but binary builds successfully.
#
# Usage: scripts/build-linux.sh [--nocgo] [--target=linux|host]

set -euo pipefail

cd "$(dirname "$0")/.."

target="linux"
nocgo=0
for arg in "$@"; do
  case "$arg" in
    --nocgo) nocgo=1 ;;
    --target=linux) target="linux" ;;
    --target=host) target="host" ;;
    *) echo "unknown arg: $arg" >&2; exit 1 ;;
  esac
done

# Build-time dependency patches (see README "依赖构建期补丁"). Must run before
# GOOS/GOARCH are exported: `go run` would otherwise build a binary for the
# target platform that cannot execute on this host.
go run ./scripts/modpatch
gobuild=(go build -trimpath -modfile=build/go.patched.mod -ldflags="-s -w")

if [[ "$target" == "linux" ]]; then
  echo "[1/3] Cross-compiling to Linux amd64 ..."
  GOOS=linux GOARCH=amd64
  export GOOS GOARCH
fi

# Default to CGO_ENABLED=1 so PTY backends link. Fall back to CGO_ENABLED=0
# if requested (binary builds but PTY functions return "cgo disabled").
if [[ "$nocgo" -eq 1 ]]; then
  CGO_ENABLED=0 "${gobuild[@]}" -o "bin/go-harness-$(go env GOOS)-$(go env GOARCH)${nocgo:+-nocgo}" ./cmd/go-harness
else
  "${gobuild[@]}" -o "bin/go-harness-$(go env GOOS)-$(go env GOARCH)" ./cmd/go-harness
fi

echo "[2/3] Building terminal-e2e ..."
if [[ "$nocgo" -eq 1 ]]; then
  CGO_ENABLED=0 go build -o bin/terminal-e2e-$(go env GOOS)-$(go env GOARCH)-nocgo ./cmd/terminal-e2e || \
    echo "WARN: terminal-e2e requires CGO for PTY backend; skipped"
else
  go build -o bin/terminal-e2e-$(go env GOOS)-$(go env GOARCH) ./cmd/terminal-e2e
fi

echo "[3/3] Done. Artifacts in bin/"
ls -lh bin/ | grep -E "go-harness|terminal-e2e" || true