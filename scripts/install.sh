#!/usr/bin/env sh
# User-friendly bootstrap installer for the MANVI CLI (`manvi` and `anthropic-account`).
#
# Usage:
#   sh scripts/install.sh                          # installs `manvi` and `anthropic-account` into ~/.devcouncil/releases/<release_id>/bin and switches ~/.devcouncil/current
#   sh scripts/install.sh --prefix ~/.devcouncil   # explicit managed prefix
#   sh scripts/install.sh --manifest FILE          # resolve release tag, commit, and expected schemas from a local release-compat.json
#   sh scripts/install.sh --with-components        # also stages all 5 DevCouncil analysis binaries in the same release before activating
#   sh scripts/install.sh --clean-legacy           # remove legacy copies the new release replaces (only if <prefix>/current/bin is on PATH)
#   sh scripts/install.sh --dry-run                # preview actions without changing anything
#   sh scripts/install.sh --help                   # show this help

set -eu

# Pinned DevCouncil release metadata synced from release-compat.json by
# scripts/sync-devcouncil-pin.mjs. When DEVCOUNCIL_RELEASE_TAG is empty,
# fallback Cargo commands pin to the exact DevCouncil commit recorded in
# scripts/module-pins.txt (never main).
DEVCOUNCIL_RELEASE_TAG=""
DEVCOUNCIL_EXPECTED_DC_STORE_SCHEMA="11"
DEVCOUNCIL_EXPECTED_WORKBENCH_SCHEMA="19"
DEVCOUNCIL_EXPECTED_DEVMAP_SCHEMA="45"

read_devcouncil_pin_commit() {
  pins_file="$1"
  if [ ! -f "$pins_file" ]; then
    return 1
  fi
  awk -F '\t' '$1 == "DevCouncil" && $3 ~ /^[0-9a-f]{40}$/ { print $3; exit }' "$pins_file"
}

is_semver_tag() {
  case "$1" in
    v[0-9]*.[0-9]*.[0-9]*)
      case "$1" in
        *[!v0-9.]*) return 1 ;;
        *) return 0 ;;
      esac
      ;;
    *) return 1 ;;
  esac
}

is_sha40() {
  case "$1" in
    *[!0-9a-f]*|'') return 1 ;;
  esac
  [ "${#1}" -eq 40 ]
}

is_uint() {
  case "$1" in
    ''|*[!0-9]*) return 1 ;;
    *) return 0 ;;
  esac
}

# Extract a JSON string value for a top-level or nested key (POSIX awk).
extract_json_string() {
  ejs_text="$1"
  ejs_key="$2"
  printf '%s\n' "$ejs_text" | awk -v k="$ejs_key" '
    {
      pat = "\"" k "\"[[:space:]]*:[[:space:]]*\"[^\"]*\""
      if (match($0, pat)) {
        s = substr($0, RSTART, RLENGTH)
        sub(/^[^:]*:[[:space:]]*"/, "", s)
        sub(/"$/, "", s)
        print s
        exit
      }
    }
  '
}

# Extract a JSON numeric or quoted-numeric value for a key (POSIX awk).
extract_json_int() {
  eji_text="$1"
  eji_key="$2"
  printf '%s\n' "$eji_text" | awk -v k="$eji_key" '
    {
      pat = "\"" k "\"[[:space:]]*:[[:space:]]*\"?[0-9]+\"?"
      if (match($0, pat)) {
        s = substr($0, RSTART, RLENGTH)
        sub(/^[^:]*:[[:space:]]*"?/, "", s)
        sub(/"$/, "", s)
        print s
        exit
      }
    }
  '
}

# Extract an integer key inside a named JSON object block (e.g. dc_store -> schema_version).
extract_nested_json_int() {
  enji_file="$1"
  enji_section="$2"
  enji_key="$3"
  awk -v sec="$enji_section" -v k="$enji_key" '
    BEGIN { in_sec = 0; depth = 0 }
    {
      line = $0
      if (!in_sec) {
        pat = "\"" sec "\"[[:space:]]*:[[:space:]]*\\{"
        if (match(line, pat)) {
          in_sec = 1
          line = substr(line, RSTART + RLENGTH - 1)
        } else {
          next
        }
      }
      if (in_sec) {
        kpat = "\"" k "\"[[:space:]]*:[[:space:]]*\"?[0-9]+\"?"
        if (match(line, kpat)) {
          s = substr(line, RSTART, RLENGTH)
          sub(/^[^:]*:[[:space:]]*"?/, "", s)
          sub(/"$/, "", s)
          print s
          exit
        }
        tmp = line
        n_open = gsub(/\{/, "{", tmp)
        tmp = line
        n_close = gsub(/\}/, "}", tmp)
        depth += n_open - n_close
        if (depth <= 0) {
          in_sec = 0
        }
      }
    }
  ' "$enji_file"
}

print_pinned_recovery_commands() {
  pprc_tag="$1"
  pprc_rev="$2"
  pprc_root="$3"
  if [ -n "$pprc_tag" ]; then
    # BEGIN GENERATED: manvi-install-recovery-prebuilt
    echo "Note: published DevCouncil v0.2.3 omits devmap-cli-installer.sh (prebuilt installers ship with v0.2.5); use Cargo below for ${pprc_tag}:" >&2
    # END GENERATED: manvi-install-recovery-prebuilt
    echo "Or install all five DevCouncil analysis components with Cargo (pinned to ${pprc_tag}):" >&2
    echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --tag ${pprc_tag} --locked --force --root \"$pprc_root\" devmap-cli" >&2
    echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --tag ${pprc_tag} --locked --force --root \"$pprc_root\" --bin dcstore dc-store" >&2
    echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --tag ${pprc_tag} --locked --force --root \"$pprc_root\" --bin dcverify dc-verify" >&2
    echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --tag ${pprc_tag} --locked --force --root \"$pprc_root\" --bin dcgrep dc-grep" >&2
    echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --tag ${pprc_tag} --locked --force --root \"$pprc_root\" --bin dcredact dc-redact-cli" >&2
  elif [ -n "$pprc_rev" ]; then
    echo "Install all five DevCouncil analysis components with Cargo (pinned to commit ${pprc_rev}):" >&2
    echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --rev ${pprc_rev} --locked --force --root \"$pprc_root\" devmap-cli" >&2
    echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --rev ${pprc_rev} --locked --force --root \"$pprc_root\" --bin dcstore dc-store" >&2
    echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --rev ${pprc_rev} --locked --force --root \"$pprc_root\" --bin dcverify dc-verify" >&2
    echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --rev ${pprc_rev} --locked --force --root \"$pprc_root\" --bin dcgrep dc-grep" >&2
    echo "  cargo install --git https://github.com/bharathvbcr/DevCouncil.git --rev ${pprc_rev} --locked --force --root \"$pprc_root\" --bin dcredact dc-redact-cli" >&2
  else
    echo "ERROR: could not determine pinned DevCouncil tag or commit from manifest or scripts/module-pins.txt." >&2
  fi
}

find_staged_bin() {
  fsb_dir="$1"
  fsb_name="$2"
  if [ -x "$fsb_dir/$fsb_name" ]; then
    printf '%s\n' "$fsb_dir/$fsb_name"
    return 0
  fi
  if [ -x "$fsb_dir/${fsb_name}.exe" ]; then
    printf '%s\n' "$fsb_dir/${fsb_name}.exe"
    return 0
  fi
  return 1
}

usage() {
  cat <<'EOF'
manvi installer — build and install the MANVI CLI into the managed versioned prefix

Usage:
  sh scripts/install.sh [options]

Options:
  --prefix DIR         Managed install root (default: $DEVCOUNCIL_HOME or ~/.devcouncil;
                       active binaries at <prefix>/current/bin)
  --manifest FILE      Path to a local release-compat.json manifest (or set DEVCOUNCIL_RELEASE_MANIFEST)
  --with-components    Also stage all 5 DevCouncil analysis components (devmap, dcstore, dcverify, dcgrep, dcredact)
                       into the same release before activating
  --clean-legacy       Remove conflicting legacy copies of the 7 binaries (manvi, anthropic-account,
                       devmap, dcstore, dcverify, dcgrep, dcredact) in ~/.local/bin, ~/.cargo/bin, ~/go/bin,
                       but only a name the new release contains, and only when <prefix>/current/bin is on
                       PATH; other copies are skipped and reported. With --dry-run, lists the exact paths.
  --dry-run            Print the commands that would run without modifying anything
  -h, --help           Show this help

Prerequisites:
  - Go toolchain matching manvi/go.mod (install via https://go.dev/dl/ or `brew install go`)
  - Optional: DevCouncil checkout at ../DevCouncil (or DEVCOUNCIL_ROOT) for --with-components

Next after install:
  export PATH="$HOME/.devcouncil/current/bin:$PATH"
  manvi doctor         Check configuration, store reachability, and component paths
  manvi use local      Configure local models (Ollama, LM Studio, vLLM, llama.cpp, Jan)
  manvi use cloud      Configure Claude via Anthropic API
EOF
}

prefix=""
manifest_path="${DEVCOUNCIL_RELEASE_MANIFEST:-}"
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
    --manifest)
      shift
      if [ "$#" -eq 0 ] || [ -z "$1" ]; then
        echo "install.sh: --manifest requires a file path" >&2
        exit 2
      fi
      manifest_path="$1"
      shift
      ;;
    --manifest=*)
      manifest_path="${1#--manifest=}"
      if [ -z "$manifest_path" ]; then
        echo "install.sh: --manifest requires a file path" >&2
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

effective_tag="$DEVCOUNCIL_RELEASE_TAG"
effective_commit="$(read_devcouncil_pin_commit "$repo_root/scripts/module-pins.txt" || true)"
expected_dc_store_schema="$DEVCOUNCIL_EXPECTED_DC_STORE_SCHEMA"
expected_workbench_schema="$DEVCOUNCIL_EXPECTED_WORKBENCH_SCHEMA"
expected_devmap_schema="$DEVCOUNCIL_EXPECTED_DEVMAP_SCHEMA"
pinned_commit="$effective_commit"

if [ -n "$manifest_path" ]; then
  if [ ! -f "$manifest_path" ]; then
    echo "install.sh: release manifest not found: $manifest_path" >&2
    exit 1
  fi
  manifest_raw="$(cat "$manifest_path")"
  m_tag="$(extract_json_string "$manifest_raw" tag || true)"
  m_commit="$(extract_json_string "$manifest_raw" commit || true)"
  m_dc_store="$(extract_nested_json_int "$manifest_path" dc_store schema_version || true)"
  m_workbench="$(extract_nested_json_int "$manifest_path" dc_store workbench_schema || true)"
  m_devmap="$(extract_nested_json_int "$manifest_path" devmap_store current_schema_version || true)"

  if ! is_semver_tag "$m_tag" || ! is_sha40 "$m_commit" || ! is_uint "$m_dc_store" || ! is_uint "$m_workbench"; then
    echo "install.sh: invalid release-compat.json manifest (requires valid tag, 40-char commit, and schemas.dc_store): $manifest_path" >&2
    exit 1
  fi
  # A manifest replaces the expected schema numbers the gate checks against, so it
  # must describe the DevCouncil this checkout is pinned to, not any release.
  if [ -z "$pinned_commit" ]; then
    echo "install.sh: refusing --manifest: cannot read the pinned DevCouncil commit from $repo_root/scripts/module-pins.txt" >&2
    exit 1
  fi
  if [ "$m_commit" != "$pinned_commit" ]; then
    echo "install.sh: refusing manifest $manifest_path: its commit $m_commit differs from the DevCouncil commit pinned in scripts/module-pins.txt ($pinned_commit)" >&2
    exit 1
  fi
  echo "install.sh: using release manifest $manifest_path ($m_tag @ $m_commit) for the expected schema numbers (replacing the numbers built into this script)" >&2
  effective_tag="$m_tag"
  effective_commit="$m_commit"
  expected_dc_store_schema="$m_dc_store"
  expected_workbench_schema="$m_workbench"
  if is_uint "$m_devmap"; then
    expected_devmap_schema="$m_devmap"
  else
    expected_devmap_schema=""
  fi
fi

if ! command -v go >/dev/null 2>&1; then
  echo "install.sh: Go toolchain not found on PATH." >&2
  echo "Install Go (matching manvi/go.mod) from https://go.dev/dl/ or 'brew install go', then re-run:" >&2
  echo "  sh scripts/install.sh" >&2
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
sibling_dc_root="${DEVCOUNCIL_ROOT:-$repo_root/../DevCouncil}"
sibling_dc="$sibling_dc_root/scripts/install.sh"

cgo_enabled="${CGO_ENABLED:-0}"

# True when the release being installed carries an executable named $1 (or $1.exe).
# In a dry run nothing is staged, so answer from what the real run would stage:
# manvi and anthropic-account, the five analysis binaries under --with-components,
# otherwise whatever is carried forward from the active release.
legacy_release_has() {
  lrh_name="$1"
  if [ "$dry_run" -eq 1 ]; then
    case "$lrh_name" in
      manvi|anthropic-account) return 0 ;;
      devmap|dcstore|dcverify|dcgrep|dcredact)
        [ "$with_components" -eq 1 ] && return 0
        ;;
    esac
    find_staged_bin "$active_bin_dir" "$lrh_name" >/dev/null 2>&1
    return
  fi
  find_staged_bin "$stage_bin_dir" "$lrh_name" >/dev/null 2>&1
}

active_bin_on_path() {
  case ":${PATH:-}:" in
    *":$active_bin_dir:"*) return 0 ;;
    *) return 1 ;;
  esac
}

# Scan ~/.local/bin, ~/.cargo/bin and ~/go/bin for copies of the seven binaries.
# Appends existing paths to legacy_found, and under --clean-legacy removes (or, in a
# dry run, lists) only the names the new release contains while its bin dir is on PATH.
# Anything else is skipped and reported in legacy_skipped.
scan_legacy() {
  for sl_dir in "${HOME:-}/.local/bin" "${HOME:-}/.cargo/bin" "${HOME:-}/go/bin"; do
    for sl_name in manvi anthropic-account devmap dcstore dcverify dcgrep dcredact; do
      for sl_ext in "" ".exe"; do
        sl_cand="$sl_dir/$sl_name$sl_ext"
        if [ ! -e "$sl_cand" ] && [ ! -L "$sl_cand" ]; then
          continue
        fi
        # Never touch a link that already resolves to the active release.
        if [ "$sl_cand" -ef "$active_bin_dir/$sl_name$sl_ext" ]; then
          continue
        fi
        if [ "$clean_legacy" -ne 1 ]; then
          legacy_found="${legacy_found}  - ${sl_cand}
"
          continue
        fi
        if ! legacy_release_has "$sl_name"; then
          legacy_skipped="${legacy_skipped}  - ${sl_cand} (release has no ${sl_name})
"
        elif ! active_bin_on_path; then
          legacy_skipped="${legacy_skipped}  - ${sl_cand} (${active_bin_dir} is not on PATH)
"
        elif [ "$dry_run" -eq 1 ]; then
          echo "[dry-run] would remove legacy binary: $sl_cand"
        else
          rm -f "$sl_cand"
          echo "Removed legacy binary: $sl_cand"
        fi
      done
    done
  done
}

report_legacy_skipped() {
  if [ -n "$legacy_skipped" ]; then
    echo "" >&2
    echo "Skipped legacy copies (kept because removing them could leave no reader on PATH):" >&2
    printf '%s' "$legacy_skipped" >&2
    echo "Put $active_bin_dir on PATH and use a release that contains the binary, then re-run with --clean-legacy." >&2
  fi
}

legacy_found=""
legacy_skipped=""

if [ "$dry_run" -eq 1 ]; then
  echo "[dry-run] managed prefix: $managed_prefix"
  echo "[dry-run] stage release:  $stage_bin_dir"
  echo "[dry-run] active bin dir: $active_bin_dir"
  echo "[dry-run] expected schemas: dc_store=$expected_dc_store_schema workbench=$expected_workbench_schema"
  echo "[dry-run] CGO_ENABLED=$cgo_enabled GOBIN=\"$stage_bin_dir\" go -C \"$manvi_mod\" install ./cmd/manvi"
  echo "[dry-run] CGO_ENABLED=0 GOBIN=\"$stage_bin_dir\" go -C \"$manvi_mod\" install ./cmd/anthropic-account"
  echo "[dry-run] health-check \"$stage_bin_dir/manvi\" --version"
  echo "[dry-run] health-check \"$stage_bin_dir/anthropic-account\" version"
  if [ "$with_components" -eq 1 ]; then
    if [ -f "$sibling_dc" ]; then
      echo "[dry-run] sh \"$sibling_dc\" analysis --prefix \"$stage_dir\""
      echo "[dry-run] verify all 5 analysis binaries in \"$stage_bin_dir\": devmap dcstore dcverify dcgrep dcredact"
    else
      echo "[dry-run] sibling DevCouncil checkout not found at $sibling_dc_root; --with-components would fail non-zero and print pinned recovery commands"
    fi
  else
    echo "[dry-run] carry forward existing non-manvi binaries from \"$active_bin_dir\" into \"$stage_bin_dir\""
  fi
  echo "[dry-run] pre-activation schema parity gate on \"$stage_bin_dir\" (expected: dc_store=$expected_dc_store_schema workbench=$expected_workbench_schema devmap=${expected_devmap_schema:-none}; unchecked components print 'schema parity: NOT CHECKED (...)' and fail under --with-components)"
  echo "[dry-run] atomically switch \"$current_link\" -> \"releases/$release_id\""
  if [ "$clean_legacy" -eq 1 ]; then
    echo "[dry-run] --clean-legacy removes a legacy copy only if the new release contains that executable and $active_bin_dir is on PATH:"
    scan_legacy
    report_legacy_skipped
  fi
  exit 0
fi

# Once current points at the stage dir it is the live release and must never be removed.
activated=0
cleanup_stage() {
  if [ "$activated" -eq 0 ] && [ -n "${stage_dir:-}" ] && [ -d "$stage_dir" ]; then
    rm -rf "$stage_dir"
  fi
}
trap 'cleanup_stage; exit 130' INT
trap 'cleanup_stage; exit 143' TERM

verify_staged_schema_parity() {
  vsp_bin_dir="$1"
  vsp_unchecked=""

  # 1. Run dc-parity if explicitly provided via DC_PARITY_BIN or staged in this release.
  vsp_parity_bin=""
  if [ -n "${DC_PARITY_BIN:-}" ] && [ -x "$DC_PARITY_BIN" ]; then
    vsp_parity_bin="$DC_PARITY_BIN"
  elif [ -x "$vsp_bin_dir/dc-parity" ]; then
    vsp_parity_bin="$vsp_bin_dir/dc-parity"
  elif [ -x "$vsp_bin_dir/dc-parity.exe" ]; then
    vsp_parity_bin="$vsp_bin_dir/dc-parity.exe"
  fi

  if [ -n "$vsp_parity_bin" ]; then
    set -- --manvi "$repo_root"
    if [ -d "$sibling_dc_root" ]; then
      set -- "$@" --devcouncil "$sibling_dc_root"
    fi
    vsp_cand="$(find_staged_bin "$vsp_bin_dir" devmap || true)"
    [ -n "$vsp_cand" ] && set -- "$@" --devmap-bin "$vsp_cand"
    vsp_cand="$(find_staged_bin "$vsp_bin_dir" dcstore || true)"
    [ -n "$vsp_cand" ] && set -- "$@" --dcstore-bin "$vsp_cand"
    vsp_cand="$(find_staged_bin "$vsp_bin_dir" dcverify || true)"
    [ -n "$vsp_cand" ] && set -- "$@" --dcverify-bin "$vsp_cand"
    vsp_cand="$(find_staged_bin "$vsp_bin_dir" dcgrep || true)"
    [ -n "$vsp_cand" ] && set -- "$@" --dcgrep-bin "$vsp_cand"

    if ! "$vsp_parity_bin" "$@"; then
      echo "install.sh: pre-activation dc-parity check failed; leaving $current_link untouched" >&2
      return 1
    fi
  fi

  # 2. Direct schema probe on staged/carried-forward dcstore binary.
  vsp_dcstore="$(find_staged_bin "$vsp_bin_dir" dcstore || true)"
  if [ -n "$vsp_dcstore" ]; then
    vsp_ver="$("$vsp_dcstore" --version 2>/dev/null || true)"
    if [ -z "$vsp_ver" ]; then
      echo "install.sh: staged dcstore ($vsp_dcstore) failed --version probe; leaving $current_link untouched" >&2
      return 1
    fi
    vsp_got_store="$(extract_json_int "$vsp_ver" schema_version || true)"
    vsp_got_wb="$(extract_json_int "$vsp_ver" workbench_schema || true)"
    if ! is_uint "$vsp_got_store" || ! is_uint "$vsp_got_wb"; then
      echo "install.sh: staged dcstore ($vsp_dcstore) did not report schema_version and workbench_schema; leaving $current_link untouched" >&2
      return 1
    fi
    if [ "$vsp_got_store" != "$expected_dc_store_schema" ] || [ "$vsp_got_wb" != "$expected_workbench_schema" ]; then
      echo "install.sh: schema parity mismatch for staged dcstore ($vsp_dcstore):" >&2
      echo "  got:      dc_store schema_version=$vsp_got_store, workbench_schema=$vsp_got_wb" >&2
      echo "  expected: dc_store schema_version=$expected_dc_store_schema, workbench_schema=$expected_workbench_schema" >&2
      echo "Leaving $current_link untouched. Re-run with --with-components or install matching DevCouncil binaries." >&2
      return 1
    fi
  else
    vsp_unchecked="${vsp_unchecked}dcstore not staged; "
  fi

  # 3. Direct schema probe on staged/carried-forward devmap binary when manifest provides expected schema.
  vsp_devmap="$(find_staged_bin "$vsp_bin_dir" devmap || true)"
  if [ -z "$vsp_devmap" ]; then
    vsp_unchecked="${vsp_unchecked}devmap not staged; "
  elif [ -z "$expected_devmap_schema" ]; then
    vsp_unchecked="${vsp_unchecked}no devmap schema expectation; "
  else
    vsp_dm_ver="$("$vsp_devmap" --version 2>/dev/null || true)"
    vsp_got_dm="$(printf '%s\n' "$vsp_dm_ver" | awk '{ if (match($0, /[Ss]tore[[:space:]]+[Ss]chema[[:space:]]+[0-9]+/)) { s = substr($0, RSTART, RLENGTH); sub(/.*[[:space:]]/, "", s); print s; exit } }')"
    if [ -z "$vsp_got_dm" ]; then
      vsp_dm_doc="$("$vsp_devmap" doctor --json 2>/dev/null || true)"
      vsp_got_dm="$(extract_json_int "$vsp_dm_doc" expected_schema_version || true)"
    fi
    if ! is_uint "$vsp_got_dm" || [ "$vsp_got_dm" != "$expected_devmap_schema" ]; then
      echo "install.sh: schema parity mismatch for staged devmap ($vsp_devmap):" >&2
      echo "  got:      devmap store schema=${vsp_got_dm:-unknown}" >&2
      echo "  expected: devmap store schema=$expected_devmap_schema" >&2
      echo "Leaving $current_link untouched." >&2
      return 1
    fi
  fi

  # An unchecked component is not a passed one: say so, and refuse under --with-components.
  if [ -n "$vsp_unchecked" ]; then
    vsp_unchecked="${vsp_unchecked%; }"
    echo "schema parity: NOT CHECKED ($vsp_unchecked)" >&2
    if [ "$with_components" -eq 1 ]; then
      echo "install.sh: --with-components requires a completed schema parity check; leaving $current_link untouched" >&2
      return 1
    fi
  else
    echo "schema parity: checked (dcstore, devmap)"
  fi

  return 0
}

mkdir -p "$stage_bin_dir"

echo "Staging manvi and anthropic-account into $stage_bin_dir ..."
if ! CGO_ENABLED="$cgo_enabled" GOBIN="$stage_bin_dir" go -C "$manvi_mod" install ./cmd/manvi; then
  cleanup_stage
  exit 1
fi
if ! CGO_ENABLED=0 GOBIN="$stage_bin_dir" go -C "$manvi_mod" install ./cmd/anthropic-account; then
  cleanup_stage
  exit 1
fi

staged_bin="$(find_staged_bin "$stage_bin_dir" manvi || true)"
if [ -z "$staged_bin" ]; then
  echo "install.sh: expected staged binary at $stage_bin_dir/manvi" >&2
  cleanup_stage
  exit 1
fi

if ! "$staged_bin" --version >/dev/null 2>&1; then
  echo "install.sh: staged manvi health check failed; leaving $current_link untouched" >&2
  cleanup_stage
  exit 1
fi

staged_account_bin="$(find_staged_bin "$stage_bin_dir" anthropic-account || true)"
if [ -z "$staged_account_bin" ]; then
  echo "install.sh: expected staged binary at $stage_bin_dir/anthropic-account" >&2
  cleanup_stage
  exit 1
fi

if ! "$staged_account_bin" version >/dev/null 2>&1; then
  echo "install.sh: staged anthropic-account health check failed; leaving $current_link untouched" >&2
  cleanup_stage
  exit 1
fi

if [ "$with_components" -eq 1 ]; then
  if [ -f "$sibling_dc" ]; then
    echo "Staging DevCouncil analysis suite from $sibling_dc_root into $stage_dir ..."
    if ! sh "$sibling_dc" analysis --prefix "$stage_dir"; then
      echo "install.sh: DevCouncil analysis suite install failed; leaving $current_link untouched" >&2
      print_pinned_recovery_commands "$effective_tag" "$effective_commit" "$current_link"
      cleanup_stage
      exit 1
    fi
    missing_components=""
    for comp_bin in devmap dcstore dcverify dcgrep dcredact; do
      if ! find_staged_bin "$stage_bin_dir" "$comp_bin" >/dev/null 2>&1; then
        missing_components="${missing_components} ${comp_bin}"
      fi
    done
    if [ -n "$missing_components" ]; then
      echo "install.sh: --with-components did not produce all five required DevCouncil binaries (missing:${missing_components}); leaving $current_link untouched" >&2
      print_pinned_recovery_commands "$effective_tag" "$effective_commit" "$current_link"
      cleanup_stage
      exit 1
    fi
  else
    echo "install.sh: --with-components requested, but sibling DevCouncil checkout was not found at $sibling_dc_root; leaving $current_link untouched." >&2
    print_pinned_recovery_commands "$effective_tag" "$effective_commit" "$current_link"
    cleanup_stage
    exit 1
  fi
else
  # Carry forward existing non-manvi binaries/symlinks from the currently active release
  # so installing manvi preserves compatible DevCouncil binaries in ~/.devcouncil/current/bin.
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
fi

# Mandatory pre-activation schema parity gate before switching <managed_prefix>/current.
if ! verify_staged_schema_parity "$stage_bin_dir"; then
  cleanup_stage
  exit 1
fi

# Atomically switch <managed_prefix>/current -> releases/<release_id>.
activated=1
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

# Detect (and, under --clean-legacy, guardedly remove) legacy copies of the 7 binaries.
scan_legacy
report_legacy_skipped

if [ -n "$legacy_found" ]; then
  echo "" >&2
  echo "Note: detected legacy DevCouncil/Manvi copies outside $active_bin_dir:" >&2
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
