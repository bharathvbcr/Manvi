#!/usr/bin/env bash
# Offline contract and coherence replay CI script for Manvi.
# Runs Manvi's pinned-fixture replay tests and, when sibling forge-sched is
# present, invokes the cross-repo forge-coherence harness.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

echo "=== 1. Running Manvi serve coherence replay tests ==="
if ! (cd "$ROOT/manvi" && CGO_ENABLED=0 go test -v -count=1 -run 'TestCoherenceReplay' ./serve/...); then
  TMP_MOD="$(mktemp -d)"
  trap 'rm -rf "$TMP_MOD"' EXIT
  cp "$ROOT/manvi/go.mod" "$ROOT/manvi/go.sum" "$TMP_MOD/"
  (cd "$ROOT/manvi" && CGO_ENABLED=0 go test -mod=mod -modfile="$TMP_MOD/go.mod" -v -count=1 -run 'TestCoherenceReplay' ./serve/...)
fi

if [[ -x "$ROOT/../forge-sched/itest/coherence-ci.sh" ]]; then
  echo "=== 2. Running cross-repo forge-sched coherence CI harness ==="
  MANVI_DIR="$ROOT" bash "$ROOT/../forge-sched/itest/coherence-ci.sh"
fi

echo "PASS: Manvi coherence replay checks passed."
