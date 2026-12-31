#!/usr/bin/env bash
# Partition manvi/ Go packages into balanced, disjoint, exhaustive shards for
# `go test -race` and run one shard under DevCouncil's cgo environment,
# streaming `go test -json` through scripts/go-test-report.mjs.
#
#   scripts/go-race-shard.sh --list-shards
#   scripts/go-race-shard.sh --list-packages <shard>
#   scripts/go-race-shard.sh <shard>
#
# Every package in `go list ./...` under manvi/ belongs to exactly one shard by
# construction: heavy packages get dedicated shards (and are verified to exist
# in `go list ./...` so a rename fails loudly), and every remaining package is
# sorted and split deterministically between `other-even` and `other-odd`.
#
# Environment:
#   MANVI_RACE_JSON_DIR      directory for go-test-race-<shard>*.json (default: /tmp)
#   MANVI_RACE_TIMEOUT       per-package go test -timeout (default: 15m)
#   MANVI_RACE_PACKAGES_FILE test seam: newline-delimited package list instead of `go list ./...`
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
ALL_SHARDS="devcouncil serve cmd-manvi ui-agent other-even other-odd"

DEVCOUNCIL_PKG="github.com/bharathvbcr/Manvi/manvi/devcouncil"
DEVCOUNCIL_FIRST_HALF="^Test[A-G]"
SERVE_PKG="github.com/bharathvbcr/Manvi/manvi/serve"
CMD_MANVI_PKG="github.com/bharathvbcr/Manvi/manvi/cmd/manvi"
UI_AGENT_PKGS="github.com/bharathvbcr/Manvi/manvi/ui/tui
github.com/bharathvbcr/Manvi/manvi/agent
github.com/bharathvbcr/Manvi/manvi/codingagent"

EXPLICIT_PKGS="$DEVCOUNCIL_PKG
$SERVE_PKG
$CMD_MANVI_PKG
$UI_AGENT_PKGS"

usage() {
  printf 'usage: %s --list-shards | --list-packages <shard> | <shard>\n' "$0" >&2
  printf '  shards: %s\n' "$ALL_SHARDS" >&2
  exit 2
}

list_all_packages() {
  if [[ -n "${MANVI_RACE_PACKAGES_FILE:-}" ]]; then
    tr -d '\r' < "$MANVI_RACE_PACKAGES_FILE" | LC_ALL=C sort -u
  else
    (cd "$ROOT/manvi" && go list ./...) | tr -d '\r' | LC_ALL=C sort -u
  fi
}

verify_explicit_packages() {
  local all="$1"
  local pkg
  while IFS= read -r pkg; do
    [[ -n "$pkg" ]] || continue
    if ! grep -qxF "$pkg" <<<"$all"; then
      printf 'go-race-shard: expected package %s is not in `go list ./...`; update scripts/go-race-shard.sh\n' "$pkg" >&2
      exit 1
    fi
  done <<<"$EXPLICIT_PKGS"
}

packages_for_shard() {
  local shard="$1"
  local all
  all="$(list_all_packages)"
  verify_explicit_packages "$all"

  case "$shard" in
    devcouncil)
      printf '%s\n' "$DEVCOUNCIL_PKG"
      ;;
    serve)
      printf '%s\n' "$SERVE_PKG"
      ;;
    cmd-manvi)
      printf '%s\n' "$CMD_MANVI_PKG"
      ;;
    ui-agent)
      printf '%s\n' "$UI_AGENT_PKGS"
      ;;
    other-even|other-odd)
      local rest
      rest="$(printf '%s\n' "$all" | grep -vxFf <(printf '%s\n' "$EXPLICIT_PKGS") || true)"
      if [[ -z "$rest" ]]; then
        printf 'go-race-shard: no remaining packages for shard %s\n' "$shard" >&2
        exit 1
      fi
      if [[ "$shard" == "other-even" ]]; then
        printf '%s\n' "$rest" | awk 'NR % 2 == 1 { print }'
      else
        printf '%s\n' "$rest" | awk 'NR % 2 == 0 { print }'
      fi
      ;;
    *)
      printf 'go-race-shard: unknown shard: %s\n' "$shard" >&2
      usage
      ;;
  esac
}

run_go_race() {
  local json_out="$1"
  shift
  local timeout="${MANVI_RACE_TIMEOUT:-15m}"
  (
    cd "$ROOT/manvi"
    go test -race -json -count=1 -p 1 -timeout "$timeout" "$@" \
      | tee "$json_out" \
      | node "$ROOT/scripts/go-test-report.mjs" text
  )
}

run_shard() {
  local shard="$1"
  local pkgs
  pkgs="$(packages_for_shard "$shard")"
  if [[ -z "$pkgs" ]]; then
    printf 'go-race-shard: shard %s resolved to zero packages\n' "$shard" >&2
    exit 1
  fi

  local engine_env_script="$ROOT/../DevCouncil/rust/gusset-engine/cgo-env.sh"
  if [[ ! -x "$engine_env_script" ]]; then
    printf 'go-race-shard: DevCouncil gusset-engine/cgo-env.sh is missing at %s; run scripts/fetch-modules.sh\n' "$engine_env_script" >&2
    exit 1
  fi
  local engine_exports
  engine_exports="$("$engine_env_script" --export)"
  eval "$engine_exports"

  local json_dir="${MANVI_RACE_JSON_DIR:-/tmp}"
  mkdir -p "$json_dir"

  if [[ "$shard" == "devcouncil" ]]; then
    # Mirror the windows job split: run both halves regardless of the first
    # half's verdict so every failure in devcouncil is surfaced in one run.
    local st1=0 st2=0
    run_go_race "$json_dir/go-test-race-devcouncil-1.json" -run "$DEVCOUNCIL_FIRST_HALF" "$DEVCOUNCIL_PKG" || st1=$?
    run_go_race "$json_dir/go-test-race-devcouncil-2.json" -skip "$DEVCOUNCIL_FIRST_HALF" "$DEVCOUNCIL_PKG" || st2=$?
    if (( st1 != 0 || st2 != 0 )); then
      return 1
    fi
    return 0
  fi

  # Package import paths carry no spaces or glob characters.
  # shellcheck disable=SC2086
  run_go_race "$json_dir/go-test-race-${shard}.json" $pkgs
}

case "${1:-}" in
  --list-shards)
    # shellcheck disable=SC2086
    printf '%s\n' $ALL_SHARDS
    ;;
  --list-packages)
    [[ $# -eq 2 ]] || usage
    packages_for_shard "$2"
    ;;
  ""|-h|--help)
    usage
    ;;
  *)
    [[ $# -eq 1 ]] || usage
    run_shard "$1"
    ;;
esac
