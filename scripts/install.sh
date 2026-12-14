#!/usr/bin/env sh
# User-friendly bootstrap installer for the MANVI CLI (`manvi`).
#
# Usage:
#   bash scripts/install.sh                    # installs `manvi` into $(go env GOBIN) or ~/go/bin
#   bash scripts/install.sh --prefix ~/.local  # installs `manvi` into ~/.local/bin
#   bash scripts/install.sh --with-components  # also installs DevCouncil's analysis suite (if sibling checkout exists)
#   bash scripts/install.sh --dry-run          # preview actions without changing anything
#   bash scripts/install.sh --help             # show this help

set -eu

# Pinned DevCouncil release tag synced from release-compat.json by
# scripts/sync-devcouncil-pin.mjs. When empty, fallback Cargo commands pin to
# the exact DevCouncil commit recorded in scripts/module-pins.txt (never main).
DEVCOUNCIL_RELEASE_TAG=""

read_devcouncil_pin_commit() {
  pins_file="$1"
  if [ ! -f "$pins_file" ]; then
    return 1
  fi
  awk -F '\t' '$1 == "DevCouncil" && $3 ~ /^[0-9a-f]{40}$/ { print $3; exit }' "$pins_file"
}

usage() {
  cat <<'EOF'
manvi installer — build and install the MANVI CLI from this checkout

Usage:
  bash scripts/install.sh [options]

Options:
  --prefix DIR         Install into DIR/bin instead of Go's default bin directory
  --with-components    Also build DevCouncil analysis components (devmap, dcstore, dcverify, dcgrep, dcredact)
  --dry-run            Print the commands that would run without modifying anything
  -h, --help           Show this help

Prerequisites:
  - Go toolchain matching manvi/go.mod (install via https://go.dev/dl/ or `brew install go`)
  - Optional: DevCouncil checkout at ../DevCouncil (or Rust/Cargo) for dcstore/dcverify/dcgrep/devmap

Next after install:
  manvi doctor         Check configuration, store reachability, and component paths
  manvi use local      Configure local models (Ollama, LM Studio, vLLM, llama.cpp, Jan)
  manvi use cloud      Configure Claude via Anthropic API
EOF
}

prefix=""
with_components=0
dry_run=0

while [ "$#" -gt 0 ]; do
  case "$1" in
    -h|--help)
      usage
      exit 0
      ;;
    --dry-run)
      dry_run=1
      shift
      ;;
    --with-components)
      with_components=1
      shift
      ;;
    --prefix)
      shift
      if [ "$#" -eq 0 ] || [ -z "$1" ]; then
        echo "install.sh: --prefix requires a directory" >&2
        exit 2
      fi
      prefix="$1"
      shift
      ;;
    --prefix=*)
      prefix="${1#--prefix=}"
      if [ -z "$prefix" ]; then
        echo "install.sh: --prefix requires a directory" >&2
        exit 2
      fi
      shift
      ;;
    *)
      echo "install.sh: unknown option: $1 (try --help)" >&2
      exit 2
      ;;
  esac
done

case "${DRY_RUN:-}" in
  ''|0) ;;
  *) dry_run=1 ;;
esac

repo_root="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)"
manvi_mod="$repo_root/manvi"

if ! command -v go >/dev/null 2>&1; then
  echo "install.sh: Go toolchain not found on PATH." >&2
  echo "Install Go (matching manvi/go.mod) from https://go.dev/dl/ or 'brew install go', then re-run:" >&2
  echo "  bash scripts/install.sh" >&2
  exit 1
fi

go_bin_dir=""
if [ -n "$prefix" ]; then
  go_bin_dir="${prefix%/}/bin"
else
  go_bin_dir="$(go env GOBIN 2>/dev/null || true)"
  if [ -z "$go_bin_dir" ]; then
    gopath="$(go env GOPATH 2>/dev/null || true)"
    [ -n "$gopath" ] || gopath="${HOME:-.}/go"
    go_bin_dir="${gopath%%:*}/bin"
  fi
fi

cgo_enabled="${CGO_ENABLED:-0}"

if [ "$dry_run" -eq 1 ]; then
  echo "[dry-run] install dir: $go_bin_dir"
  if [ -n "$prefix" ]; then
    echo "[dry-run] CGO_ENABLED=$cgo_enabled GOBIN=\"$go_bin_dir\" go -C \"$manvi_mod\" install ./cmd/manvi"
  else
    echo "[dry-run] CGO_ENABLED=$cgo_enabled go -C \"$manvi_mod\" install ./cmd/manvi"
  fi
  if [ "$with_components" -eq 1 ]; then
    sibling_dc="$repo_root/../DevCouncil/scripts/install.sh"
    if [ -f "$sibling_dc" ]; then
      if [ -n "$prefix" ]; then
        echo "[dry-run] bash \"$sibling_dc\" analysis --prefix \"$prefix\""
      else
        echo "[dry-run] bash \"$sibling_dc\" analysis"
      fi
    else
      echo "[dry-run] sibling ../DevCouncil not found; would print cargo install commands for analysis suite"
    fi
  fi
  exit 0
fi

if [ -n "$prefix" ]; then
  mkdir -p "$go_bin_dir"
  echo "Installing manvi into $go_bin_dir ..."
  CGO_ENABLED="$cgo_enabled" GOBIN="$go_bin_dir" go -C "$manvi_mod" install ./cmd/manvi
else
  echo "Installing manvi into $go_bin_dir ..."
  CGO_ENABLED="$cgo_enabled" go -C "$manvi_mod" install ./cmd/manvi
fi

installed_bin="$go_bin_dir/manvi"
if [ ! -x "$installed_bin" ] && [ -x "${installed_bin}.exe" ]; then
  installed_bin="${installed_bin}.exe"
fi

if [ "$with_components" -eq 1 ]; then
  sibling_dc="$repo_root/../DevCouncil/scripts/install.sh"
  if [ -f "$sibling_dc" ]; then
    echo "Installing DevCouncil analysis suite from $repo_root/../DevCouncil ..."
    if [ -n "$prefix" ]; then
      bash "$sibling_dc" analysis --prefix "$prefix"
    else
      bash "$sibling_dc" analysis
    fi
  else
    echo "Note: sibling ../DevCouncil checkout not found." >&2
    if [ -n "$DEVCOUNCIL_RELEASE_TAG" ]; then
      echo "Install prebuilt devmap for ${DEVCOUNCIL_RELEASE_TAG} (no Rust toolchain required):" >&2
      echo "  curl --proto '=https' --tlsv1.2 -LsSf https://github.com/bharathvbcr/DevCouncil/releases/download/${DEVCOUNCIL_RELEASE_TAG}/devmap-cli-installer.sh | sh" >&2
      echo "Or install DevCouncil analysis components with Cargo (pinned to ${DEVCOUNCIL_RELEASE_TAG}):" >&2
      echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --tag ${DEVCOUNCIL_RELEASE_TAG} --locked --force devmap-cli" >&2
      echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --tag ${DEVCOUNCIL_RELEASE_TAG} --locked --force --bin dcstore dc-store" >&2
      echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --tag ${DEVCOUNCIL_RELEASE_TAG} --locked --force --bin dcverify dc-verify" >&2
      echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --tag ${DEVCOUNCIL_RELEASE_TAG} --locked --force --bin dcgrep dc-grep" >&2
    else
      dc_rev="$(read_devcouncil_pin_commit "$repo_root/scripts/module-pins.txt" || true)"
      if [ -n "$dc_rev" ]; then
        echo "Install DevCouncil analysis components with Cargo (pinned to commit ${dc_rev} from scripts/module-pins.txt):" >&2
        echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --rev ${dc_rev} --locked --force devmap-cli" >&2
        echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --rev ${dc_rev} --locked --force --bin dcstore dc-store" >&2
        echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --rev ${dc_rev} --locked --force --bin dcverify dc-verify" >&2
        echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --rev ${dc_rev} --locked --force --bin dcgrep dc-grep" >&2
      else
        echo "ERROR: could not determine pinned DevCouncil tag or commit from scripts/module-pins.txt." >&2
        exit 1
      fi
    fi
  fi
fi

echo ""
echo "Installed: $installed_bin"
"$installed_bin" --version || true

case ":${PATH:-}:" in
  *":$go_bin_dir:"*) ;;
  *)
    echo ""
    echo "Add $go_bin_dir to your PATH so shells and Waylode find 'manvi':"
    echo "  export PATH=\"$go_bin_dir:\$PATH\""
    ;;
esac

echo ""
echo "Next steps:"
echo "  1. Check components and environment:  manvi doctor"
echo "  2. Pick local or cloud mode:          manvi use local   # or: manvi use cloud"
echo "  3. Launch interactive TUI:            manvi"
