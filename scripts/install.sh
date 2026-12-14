#!/usr/bin/env sh
# User-friendly bootstrap installer for the MANVI CLI (`manvi` and `anthropic-account`).
#
# Usage:
#   bash scripts/install.sh                          # installs `manvi` and `anthropic-account` into ~/.devcouncil/releases/<release_id>/bin and switches ~/.devcouncil/current
#   bash scripts/install.sh --prefix ~/.devcouncil   # explicit managed prefix
#   bash scripts/install.sh --with-components        # also installs DevCouncil's analysis suite (if sibling checkout exists)
#   bash scripts/install.sh --clean-legacy           # remove conflicting legacy copies in ~/.local/bin, ~/.cargo/bin, ~/go/bin
#   bash scripts/install.sh --dry-run                # preview actions without changing anything
#   bash scripts/install.sh --help                   # show this help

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
manvi installer — build and install the MANVI CLI into the managed versioned prefix

Usage:
  bash scripts/install.sh [options]

Options:
  --prefix DIR         Managed install root (default: $DEVCOUNCIL_HOME or ~/.devcouncil;
                       active binaries at <prefix>/current/bin)
  --with-components    Also build DevCouncil analysis components (devmap, dcstore, dcverify, dcgrep, dcredact)
  --clean-legacy       Remove conflicting legacy copies in ~/.local/bin, ~/.cargo/bin, ~/go/bin
  --dry-run            Print the commands that would run without modifying anything
  -h, --help           Show this help

Prerequisites:
  - Go toolchain matching manvi/go.mod (install via https://go.dev/dl/ or `brew install go`)
  - Optional: DevCouncil checkout at ../DevCouncil (or Rust/Cargo) for dcstore/dcverify/dcgrep/devmap

Next after install:
  export PATH="$HOME/.devcouncil/current/bin:$PATH"
  manvi doctor         Check configuration, store reachability, and component paths
  manvi use local      Configure local models (Ollama, LM Studio, vLLM, llama.cpp, Jan)
  manvi use cloud      Configure Claude via Anthropic API
EOF
}

prefix=""
with_components=0
clean_legacy=0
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
    --clean-legacy)
      clean_legacy=1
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

managed_prefix="$prefix"
if [ -z "$managed_prefix" ]; then
  managed_prefix="${DEVCOUNCIL_HOME:-${HOME:-.}/.devcouncil}"
fi
managed_prefix="${managed_prefix%/}"
releases_dir="$managed_prefix/releases"
current_link="$managed_prefix/current"
active_bin_dir="$current_link/bin"
release_id="manvi-$(date -u +%Y%m%dT%H%M%SZ)-$$"
stage_dir="$releases_dir/$release_id"
stage_bin_dir="$stage_dir/bin"

cgo_enabled="${CGO_ENABLED:-0}"

if [ "$dry_run" -eq 1 ]; then
  echo "[dry-run] managed prefix: $managed_prefix"
  echo "[dry-run] stage release:  $stage_bin_dir"
  echo "[dry-run] active bin dir: $active_bin_dir"
  echo "[dry-run] CGO_ENABLED=$cgo_enabled GOBIN=\"$stage_bin_dir\" go -C \"$manvi_mod\" install ./cmd/manvi"
  echo "[dry-run] CGO_ENABLED=0 GOBIN=\"$stage_bin_dir\" go -C \"$manvi_mod\" install ./cmd/anthropic-account"
  echo "[dry-run] health-check \"$stage_bin_dir/manvi\" --version"
  echo "[dry-run] health-check \"$stage_bin_dir/anthropic-account\" version"
  echo "[dry-run] atomically switch \"$current_link\" -> \"releases/$release_id\""
  if [ "$with_components" -eq 1 ]; then
    sibling_dc="$repo_root/../DevCouncil/scripts/install.sh"
    if [ -f "$sibling_dc" ]; then
      echo "[dry-run] bash \"$sibling_dc\" analysis --prefix \"$managed_prefix\""
    else
      echo "[dry-run] sibling ../DevCouncil not found; would print cargo install commands targeting --root \"$current_link\""
    fi
  fi
  exit 0
fi

cleanup_stage() {
  if [ -n "${stage_dir:-}" ] && [ -d "$stage_dir" ]; then
    rm -rf "$stage_dir"
  fi
}

mkdir -p "$stage_bin_dir"

# Carry forward existing binaries/symlinks from the currently active release
# so installing manvi preserves DevCouncil binaries in ~/.devcouncil/current/bin.
if [ -d "$active_bin_dir" ]; then
  for entry in "$active_bin_dir"/*; do
    [ -e "$entry" ] || [ -L "$entry" ] || continue
    base="$(basename "$entry")"
    case "$base" in
      manvi|manvi.exe|anthropic-account|anthropic-account.exe) continue ;;
    esac
    cp -a "$entry" "$stage_bin_dir/$base"
  done
fi

echo "Staging manvi and anthropic-account into $stage_bin_dir ..."
if ! CGO_ENABLED="$cgo_enabled" GOBIN="$stage_bin_dir" go -C "$manvi_mod" install ./cmd/manvi; then
  cleanup_stage
  exit 1
fi
if ! CGO_ENABLED=0 GOBIN="$stage_bin_dir" go -C "$manvi_mod" install ./cmd/anthropic-account; then
  cleanup_stage
  exit 1
fi

staged_bin="$stage_bin_dir/manvi"
if [ ! -x "$staged_bin" ] && [ -x "${staged_bin}.exe" ]; then
  staged_bin="${staged_bin}.exe"
fi

if [ ! -x "$staged_bin" ]; then
  echo "install.sh: expected staged binary at $staged_bin" >&2
  cleanup_stage
  exit 1
fi

if ! "$staged_bin" --version >/dev/null 2>&1; then
  echo "install.sh: staged manvi health check failed; leaving $current_link untouched" >&2
  cleanup_stage
  exit 1
fi

staged_account_bin="$stage_bin_dir/anthropic-account"
if [ ! -x "$staged_account_bin" ] && [ -x "${staged_account_bin}.exe" ]; then
  staged_account_bin="${staged_account_bin}.exe"
fi

if [ ! -x "$staged_account_bin" ]; then
  echo "install.sh: expected staged binary at $staged_account_bin" >&2
  cleanup_stage
  exit 1
fi

if ! "$staged_account_bin" version >/dev/null 2>&1; then
  echo "install.sh: staged anthropic-account health check failed; leaving $current_link untouched" >&2
  cleanup_stage
  exit 1
fi

# Atomically switch <managed_prefix>/current -> releases/<release_id>.
tmp_link="$managed_prefix/.current.tmp-$$"
rm -f "$tmp_link"
ln -s "releases/$release_id" "$tmp_link"
if ! mv -Tf "$tmp_link" "$current_link" 2>/dev/null; then
  rm -f "$tmp_link"
  ln -sfn "releases/$release_id" "$current_link"
fi

# Prune older releases while keeping at least the 3 most recent (minimum 2 for rollback).
if [ -d "$releases_dir" ]; then
  count=0
  for rel in $(ls -1t "$releases_dir" 2>/dev/null || true); do
    count=$((count + 1))
    if [ "$count" -gt 3 ] && [ "$rel" != "$release_id" ]; then
      rm -rf "$releases_dir/$rel"
    fi
  done
fi

installed_bin="$active_bin_dir/$(basename "$staged_bin")"
installed_account_bin="$active_bin_dir/$(basename "$staged_account_bin")"

if [ "$with_components" -eq 1 ]; then
  sibling_dc="$repo_root/../DevCouncil/scripts/install.sh"
  if [ -f "$sibling_dc" ]; then
    echo "Installing DevCouncil analysis suite from $repo_root/../DevCouncil into $managed_prefix ..."
    bash "$sibling_dc" analysis --prefix "$managed_prefix"
  else
    echo "Note: sibling ../DevCouncil checkout not found." >&2
    if [ -n "$DEVCOUNCIL_RELEASE_TAG" ]; then
      echo "Install prebuilt devmap for ${DEVCOUNCIL_RELEASE_TAG} (no Rust toolchain required):" >&2
      echo "  curl --proto '=https' --tlsv1.2 -LsSf https://github.com/bharathvbcr/DevCouncil/releases/download/${DEVCOUNCIL_RELEASE_TAG}/devmap-cli-installer.sh | sh" >&2
      echo "Or install DevCouncil analysis components with Cargo (pinned to ${DEVCOUNCIL_RELEASE_TAG}):" >&2
      echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --tag ${DEVCOUNCIL_RELEASE_TAG} --locked --force --root \"$current_link\" devmap-cli" >&2
      echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --tag ${DEVCOUNCIL_RELEASE_TAG} --locked --force --root \"$current_link\" --bin dcstore dc-store" >&2
      echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --tag ${DEVCOUNCIL_RELEASE_TAG} --locked --force --root \"$current_link\" --bin dcverify dc-verify" >&2
      echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --tag ${DEVCOUNCIL_RELEASE_TAG} --locked --force --root \"$current_link\" --bin dcgrep dc-grep" >&2
    else
      dc_rev="$(read_devcouncil_pin_commit "$repo_root/scripts/module-pins.txt" || true)"
      if [ -n "$dc_rev" ]; then
        echo "Install DevCouncil analysis components with Cargo (pinned to commit ${dc_rev} from scripts/module-pins.txt):" >&2
        echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --rev ${dc_rev} --locked --force --root \"$current_link\" devmap-cli" >&2
        echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --rev ${dc_rev} --locked --force --root \"$current_link\" --bin dcstore dc-store" >&2
        echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --rev ${dc_rev} --locked --force --root \"$current_link\" --bin dcverify dc-verify" >&2
        echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --rev ${dc_rev} --locked --force --root \"$current_link\" --bin dcgrep dc-grep" >&2
      else
        echo "ERROR: could not determine pinned DevCouncil tag or commit from scripts/module-pins.txt." >&2
        exit 1
      fi
    fi
  fi
fi

# Detect legacy copies in ~/.local/bin, ~/.cargo/bin, ~/go/bin.
legacy_found=""
for legacy_dir in "${HOME:-}/.local/bin" "${HOME:-}/.cargo/bin" "${HOME:-}/go/bin"; do
  for bin_name in manvi manvi.exe anthropic-account anthropic-account.exe; do
    cand="$legacy_dir/$bin_name"
    if [ -e "$cand" ] || [ -L "$cand" ]; then
      if [ "$cand" != "$installed_bin" ] && [ "$cand" != "$installed_account_bin" ]; then
        if [ "$clean_legacy" -eq 1 ]; then
          rm -f "$cand"
          echo "Removed legacy binary: $cand"
        else
          legacy_found="${legacy_found}  - ${cand}
"
        fi
      fi
    fi
  done
done

if [ -n "$legacy_found" ]; then
  echo "" >&2
  echo "Note: detected legacy manvi copies outside $active_bin_dir:" >&2
  printf '%s' "$legacy_found" >&2
  echo "Place $active_bin_dir first on PATH, or re-run with --clean-legacy to remove them." >&2
fi

echo ""
echo "Installed: $installed_bin (release $release_id)"
"$installed_bin" --version || true
echo "Installed: $installed_account_bin (release $release_id)"
"$installed_account_bin" version || true

case ":${PATH:-}:" in
  ":$active_bin_dir:"*) ;;
  *)
    echo ""
    echo "Place $active_bin_dir first on your PATH so shells and Waylode resolve the active release:"
    echo "  export PATH=\"$active_bin_dir:\$PATH\""
    ;;
esac

echo ""
echo "Next steps:"
echo "  1. Check components and environment:  manvi doctor"
echo "  2. Pick local or cloud mode:          manvi use local   # or: manvi use cloud"
echo "  3. Launch interactive TUI:            manvi"
