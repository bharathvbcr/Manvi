#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

# 1. Verify Manvi's exported pricing catalog matches live anthropic.AllPrices()
#    and passes every golden vector.
(
  cd "$ROOT/manvi"
  go run ./cmd/export-pricing --check --out "$ROOT/contracts/pricing-catalog.v1.json"
  go test -count=1 ./llm/anthropic -run 'TestExportedPricingCatalogUpToDate|TestPricingGoldenVectors'
)

# 2. If sibling Waylode checkouts exist (or are passed via WAYLODE_REPOS),
#    verify their embedded pricing catalog and golden vectors are byte-identical.
check_repo() {
  local repo_dir="$1"
  local label="$2"
  local cat_dst="$repo_dir/src-tauri/src/insights/pricing-catalog.v1.json"
  local vec_dst="$repo_dir/src-tauri/src/insights/pricing-golden-vectors.v1.json"

  if [ ! -f "$cat_dst" ]; then
    echo "pricing-parity: missing $cat_dst ($label)" >&2
    exit 1
  fi
  if ! cmp -s "$ROOT/contracts/pricing-catalog.v1.json" "$cat_dst"; then
    echo "pricing-parity: $label pricing-catalog.v1.json drifted from Manvi contracts/pricing-catalog.v1.json" >&2
    exit 1
  fi
  if [ ! -f "$vec_dst" ]; then
    echo "pricing-parity: missing $vec_dst ($label)" >&2
    exit 1
  fi
  if ! cmp -s "$ROOT/contracts/pricing-golden-vectors.v1.json" "$vec_dst"; then
    echo "pricing-parity: $label pricing-golden-vectors.v1.json drifted from Manvi contracts/pricing-golden-vectors.v1.json" >&2
    exit 1
  fi
  echo "pricing-parity: $label matches Manvi pricing contract and golden vectors"
}

if [ "$#" -gt 0 ]; then
  for dir in "$@"; do
    check_repo "$dir" "$(basename "$dir")"
  done
else
  for sibling in GitPulse GitPulse-labs; do
    if [ -d "$ROOT/../$sibling/src-tauri/src/insights" ]; then
      check_repo "$ROOT/../$sibling" "$sibling"
    fi
  done
fi
