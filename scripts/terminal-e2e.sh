#!/usr/bin/env bash
# Cross-platform terminal PTY e2e. Builds cmd/terminal-e2e and runs it.
# Usage: scripts/terminal-e2e.sh [--keep-on-fail] [--verbose] [--only=N]
# Exit 0 = all scenarios pass; non-zero = first failing scenario.

set -euo pipefail

cd "$(dirname "$0")/.."

# 1. Build the e2e binary. CGO forced because PTY backends are CGO.
echo "[1/3] Building terminal-e2e (CGO_ENABLED=1) ..."
CGO_ENABLED=1 go build -o bin/terminal-e2e ./cmd/terminal-e2e

# 2. Pick a clean $GOHARNESS_HOME (the binary uses process-local state,
# but it forces the env var for downstream tooling).
if [[ -z "${GOHARNESS_HOME:-}" ]]; then
  case "$(uname -s)" in
    Linux|Darwin)
      GOHARNESS_HOME="$(mktemp -d)"
      ;;
    MINGW*|CYGWIN*|MSYS*)
      GOHARNESS_HOME="$(mktemp -d -t go-harness-XXXXXX)"
      ;;
    *)
      GOHARNESS_HOME="$(mktemp -d)"
      ;;
  esac
  export GOHARNESS_HOME
fi

# 3. Run with race detector.
echo "[2/3] Running 6 representative scenarios ..."
exec ./bin/terminal-e2e "$@"