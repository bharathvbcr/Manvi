#!/usr/bin/env bash
# Fail-closed local pre-commit hook runner for MANVI.
#
# Invoked by .pre-commit-config.yaml (repo: local) so every language linter
# uses the exact toolchain versions pinned in scripts/tool-versions.env and
# matches the commands enforced by verify.sh.
#
# Every subcommand fails closed on missing tools or non-zero exit codes.
set -euo pipefail

SCRIPT_DIR="${0%/*}"
if [[ "$SCRIPT_DIR" == "$0" ]]; then
  SCRIPT_DIR="."
fi
ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
# shellcheck disable=SC1091
source "$ROOT/scripts/tool-versions.env"

if [[ $# -lt 1 ]]; then
  echo "usage: scripts/pre-commit-run.sh <go-fmt|golangci-lint|rust-fmt-crates|rust-fmt-native|ruff-check> [files...]" >&2
  exit 2
fi

hook="$1"
shift

require_cmd() {
  local cmd="$1"
  local hint="$2"
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "pre-commit(${hook}): '${cmd}' is not installed." >&2
    if [[ -n "$hint" ]]; then
      echo "  install: ${hint}" >&2
    fi
    exit 1
  fi
}

case "$hook" in
  go-fmt)
    require_cmd gofmt "install Go toolchain declared in manvi/go.mod"
    if [[ $# -gt 0 ]]; then
      unformatted="$(gofmt -l "$@")"
    else
      unformatted="$(cd "$ROOT" && gofmt -l manvi)"
    fi
    if [[ -n "$unformatted" ]]; then
      printf 'gofmt required (run ./verify.sh --fix or gofmt -w):\n%s\n' "$unformatted" >&2
      exit 1
    fi
    ;;

  golangci-lint)
    require_cmd golangci-lint "go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@${GOLANGCI_LINT_VERSION}"
    (cd "$ROOT/manvi" && CGO_ENABLED=0 golangci-lint run --config .golangci.yml ./...)
    ;;

  rust-fmt-crates)
    require_cmd cargo "rustup toolchain install ${RUST_TOOLCHAIN} --component rustfmt"
    if [[ ! -f "$ROOT/crates/dc-store/Cargo.toml" ]]; then
      echo "pre-commit(rust-fmt-crates): crates/ symlinks are unresolved; run 'bash scripts/fetch-modules.sh' (or '--link-main' in a worktree)." >&2
      exit 1
    fi
    (cd "$ROOT/crates" && cargo fmt --all -- --check)
    ;;

  rust-fmt-native)
    require_cmd cargo "rustup toolchain install ${RUST_TOOLCHAIN} --component rustfmt"
    (cd "$ROOT/native" && cargo fmt --all -- --check)
    ;;

  ruff-check)
    require_cmd ruff "pipx install \"ruff==${RUFF_VERSION}\""
    if [[ $# -gt 0 ]]; then
      (cd "$ROOT" && ruff check --no-cache --config ruff.toml "$@")
    else
      (cd "$ROOT" && ruff check --no-cache --config ruff.toml bench scripts/*.py)
    fi
    ;;

  *)
    echo "pre-commit-run.sh: unknown hook '${hook}'" >&2
    exit 2
    ;;
esac
