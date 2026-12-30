#!/usr/bin/env bash
# ci-coverage.sh — Phase D coverage gate for go-harness.
#
# Runs `go test -cover ./...`, parses per-package coverage, and gates
# each package against its category threshold. Exits 1 if any package
# is below threshold, 0 if all pass.
#
# Usage:
#   bash core/testkit/ci-coverage.sh         # default (Q1 2027 thresholds)
#   QUARTER=Q2 bash core/testkit/ci-coverage.sh   # future quarter thresholds
#   VERBOSE=1 bash core/testkit/ci-coverage.sh    # print every package's coverage
#
# Threshold table (documented in docs/testing.md §3.3):
#
#   Category         Q1 2027  Q2 2027  Q3 2027  Q4 2027
#   controller       70%      80%      85%      90%
#   service          70%      80%      85%      90%
#   utility          60%      70%      80%      85%
#   testkit          50%      60%      70%      80%
#   generated/stub    0%       0%       0%       0%
#   skip             n/a      n/a      n/a      n/a     (binaries, init-only)
#
# Why a shell script and not a Go program: the script is meant to be
# trivially auditable in CI logs. The threshold table is in plain text
# next to the code that consumes it. If you change a threshold, this
# file is what reviewers read.

set -euo pipefail

cd "$(dirname "$0")/../.."  # cd to repo root

# ---------- threshold table ----------

QUARTER="${QUARTER:-Q1_2027}"

case "$QUARTER" in
  Q1_2027)
    THRESHOLD_CONTROLLER=70
    THRESHOLD_SERVICE=70
    THRESHOLD_UTILITY=60
    THRESHOLD_TESTKIT=50
    THRESHOLD_GENERATED=0
    ;;
  Q2_2027)
    THRESHOLD_CONTROLLER=80
    THRESHOLD_SERVICE=80
    THRESHOLD_UTILITY=70
    THRESHOLD_TESTKIT=60
    THRESHOLD_GENERATED=0
    ;;
  Q3_2027)
    THRESHOLD_CONTROLLER=85
    THRESHOLD_SERVICE=85
    THRESHOLD_UTILITY=80
    THRESHOLD_TESTKIT=70
    THRESHOLD_GENERATED=0
    ;;
  Q4_2027)
    THRESHOLD_CONTROLLER=90
    THRESHOLD_SERVICE=90
    THRESHOLD_UTILITY=85
    THRESHOLD_TESTKIT=80
    THRESHOLD_GENERATED=0
    ;;
  *)
    echo "Unknown QUARTER: $QUARTER (use Q1_2027 / Q2_2027 / Q3_2027 / Q4_2027)" >&2
    exit 2
    ;;
esac

# ---------- run tests with coverage ----------

# `go test -cover` output looks like:
#   ok  	go-harness/core/mcp-client/testmockserver	0.146s	coverage: 100.0% of statements
#   ?   	go-harness/cmd/mock-mcp-server	[no test files]
#   FAIL	go-harness/...	...
#
# We capture all output and parse only the "ok" lines. Test failures
# do NOT abort the gate — we still want the coverage report so we
# can see what each package would score. The failure summary is
# printed separately at the end.
COVERAGE_OUTPUT=$(go test -cover -count=1 -p=1 -short -timeout=300s ./... 2>&1) || true
TEST_FAILURES=$(printf '%s\n' "$COVERAGE_OUTPUT" | grep -E "^(FAIL|--- FAIL)" || true)

# ---------- categorize each package ----------

# Return the category for a given Go import path (go-harness/...).
# Categories: controller / service / utility / testkit / generated / skip
categorize() {
  local path="$1"
  case "$path" in
    # Binaries — covered by integration tests, skip.
    go-harness/cmd/go-harness)                    echo "skip" ;;
    go-harness/cmd/dump-manifest)                 echo "skip" ;;
    go-harness/cmd/dump-session)                  echo "skip" ;;
    go-harness/cmd/planmode-e2e)                  echo "skip" ;;
    go-harness/cmd/workflow-e2e)                  echo "skip" ;;
    go-harness/cmd/repair-message-ids)            echo "skip" ;;

    # Mock binaries — covered by L1 in testmockserver sub-packages.
    go-harness/cmd/mock-*)                        echo "generated" ;;

    # Generated / stub — no testable logic.
    go-harness/boot)                              echo "generated" ;;

    # Controllers (typert surface layer).
    go-harness/host/typert/controllers/*)         echo "controller" ;;

    # Test fixtures — exercise their own coverage.
    go-harness/core/testkit)                      echo "testkit" ;;
    go-harness/core/subagent-acp/testmockserver)  echo "testkit" ;;
    go-harness/core/mcp-client/testmockserver)    echo "testkit" ;;

    # Utilities.
    go-harness/util/*)                            echo "utility" ;;
    go-harness/util)                              echo "utility" ;;
    go-harness/host/frontend-static)              echo "utility" ;;
    go-harness/host/subprocess*)                  echo "utility" ;;
    go-harness/host/directory-picker-browse)      echo "utility" ;;
    go-harness/infra/httpserver)                  echo "utility" ;;

    # Default — production code (controller/service surface).
    *)                                            echo "service" ;;
  esac
}

# Return the threshold for a category.
threshold_for() {
  case "$1" in
    controller) echo "$THRESHOLD_CONTROLLER" ;;
    service)    echo "$THRESHOLD_SERVICE" ;;
    utility)    echo "$THRESHOLD_UTILITY" ;;
    testkit)    echo "$THRESHOLD_TESTKIT" ;;
    generated)  echo "$THRESHOLD_GENERATED" ;;
    skip)       echo "-1" ;; # sentinel: never gated
    *)          echo "?" ;;
  esac
}

# ---------- gate ----------

violations=0
total_pkgs=0
gated_pkgs=0

# Parse the "ok" lines. Format: "ok<TAB-or-space><path><TAB><time><TAB>coverage: NN.N% of statements"
# Use awk for robust field splitting (handles variable whitespace).
# Use process substitution (< <(...)) instead of pipe (|) so the while
# loop runs in the parent shell — counters update correctly.
while IFS='|' read -r path coverage; do
  [ -n "$path" ] || continue
  [ -n "$coverage" ] || continue

  total_pkgs=$((total_pkgs + 1))

  # Extract "NN.N%" from "coverage: NN.N% of statements"
  pct=$(echo "$coverage" | sed -n 's/coverage: \([0-9.]*\)%.*/\1/p')
  [ -n "$pct" ] || continue

  category=$(categorize "$path")
  threshold=$(threshold_for "$category")
  gated_pkgs=$((gated_pkgs + 1))

  if [ "$threshold" = "-1" ]; then
    [ "${VERBOSE:-0}" = "1" ] && echo "  [skip]    $path ($category)"
    continue
  fi

  # Integer comparison via awk (bash can't do float).
  below=$(awk -v p="$pct" -v t="$threshold" 'BEGIN { print (p+0 < t) ? 1 : 0 }')

  if [ "$below" = "1" ]; then
    violations=$((violations + 1))
    printf "  [FAIL]    %-60s %5s%% < %s%%  (%s)\n" "$path" "$pct" "$threshold" "$category"
  else
    [ "${VERBOSE:-0}" = "1" ] && printf "  [ok]      %-60s %5s%% >= %s%%  (%s)\n" "$path" "$pct" "$threshold" "$category"
  fi
done < <(printf '%s\n' "$COVERAGE_OUTPUT" | awk -F'\t' '
  /^ok[ \t]/ {
    path = $2
    coverage = $4
    if (path == "" || coverage == "") next  # no coverage reported — skip
    print path "|" coverage
  }
')

# ---------- summary ----------

echo ""
echo "Coverage gate ($QUARTER): $((gated_pkgs - violations))/$gated_pkgs packages pass"
if [ "$violations" -gt 0 ]; then
  echo "  $violations package(s) below threshold"
fi
if [ -n "$TEST_FAILURES" ]; then
  echo ""
  echo "Test failures (do not block coverage report but must be fixed):"
  printf '%s\n' "$TEST_FAILURES" | head -20
fi
if [ "$violations" -gt 0 ]; then
  exit 1
fi
exit 0