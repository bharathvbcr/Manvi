#!/usr/bin/env bash
# Stamp one release binary. The version is the tag, checked before it is
# interpolated into -ldflags. workflow_dispatch may stamp a tag that is not
# HEAD; a tag push may not.
#
# The binary links the Gusset engine. Policy decisions do not use it — Go's
# fnmatch is the one policy matcher (DevCouncil's docs/gusset-candidates.md)
# — but the archive ships, so it is proven. That takes a native job per target:
# Linux is linked fully static against musl, so it runs on any distribution;
# darwin links libSystem as every macOS binary does. The binary runs its own
# `gusset-check` before it is accepted: parity through the boundary and a real
# Rust panic that must come back as ErrPanic (I2). A static build without an
# unwind table links and matches and then aborts on that panic, which is the
# failure this step exists to catch.
#
# Windows is built CGO_ENABLED=0 and has no engine: gusset supports only unix
# targets and fails the build on GOOS=windows (gusset docs/platforms.md). That
# is the one binary the release ships without it, and it is labelled so in the
# release notes and in its SBOM. It runs `version` instead of `gusset-check`.
#
# MANVI_RELEASE_ENGINE=0 builds the old CGO_ENABLED=0 binary, which has no
# engine to check. For a local dry run only; the workflow never sets it.
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"

# footprint_gate runs scripts/check-footprint-perf.sh. Exit 3 means nothing failed
# but no measured ceiling exists for this target, so the check did not run: that
# is said out loud and is not a failure, and it is never reported as a pass.
footprint_gate() {
  local rc=0
  bash scripts/check-footprint-perf.sh "$@" || rc=$?
  if (( rc == 3 )); then
    printf 'release-build: footprint gate NOT COVERED for %s/%s (no measured ceiling in scripts/footprint-budgets.env)\n' "$goos" "$goarch" >&2
    return 0
  fi
  return "$rc"
}

event="${EVENT_NAME:-}"
if [[ "$event" == "workflow_dispatch" ]]; then
  version="${INPUT_TAG:-}"
else
  version="${REF_NAME:-}"
fi
goos="${GOOS:-}"
goarch="${GOARCH:-}"

case "${goos}/${goarch}" in
  darwin/amd64|darwin/arm64|linux/amd64|linux/arm64|windows/amd64) ;;
  *)
    echo "unsupported target ${goos}/${goarch}" >&2
    exit 1
    ;;
esac

rust_triple=""
args=(--tag "$version")
if [[ "$event" != "workflow_dispatch" ]]; then
  args+=(--require-head)
fi
node scripts/check-release.mjs "${args[@]}"

out="manvi-${version}-${goos}-${goarch}"
engine=1
if [[ "$goos" == windows ]]; then
  out+=".exe"
  engine=0
elif [[ "${MANVI_RELEASE_ENGINE:-1}" == "0" ]]; then
  engine=0
fi
mkdir -p dist
ldflags="-s -w -X main.stampedVersion=${version}"
tags=""

if [[ "$engine" == 0 ]]; then
  echo "building ${goos}/${goarch} without the engine (CGO_ENABLED=0)" >&2
  export CGO_ENABLED=0
else
  case "${goos}/${goarch}" in
    linux/amd64) triple=x86_64-unknown-linux-musl ;;
    linux/arm64) triple=aarch64-unknown-linux-musl ;;
    darwin/amd64) triple=x86_64-apple-darwin ;;
    darwin/arm64) triple=aarch64-apple-darwin ;;
  esac
  if [[ "$goos" == darwin ]]; then
    # One floor for the Rust archive and the clang link. Unset, each picks
    # its own default and clang's is the runner's SDK (macOS 15), so the
    # binary could refuse to start on an older macOS the Go toolchain still
    # supports. 13.0 is Go 1.27's own minimum.
    export MACOSX_DEPLOYMENT_TARGET="${MACOSX_DEPLOYMENT_TARGET:-13.0}"
  fi
  cgo_env="$root/../DevCouncil/rust/gusset-engine/cgo-env.sh"
  if [[ ! -x "$cgo_env" ]]; then
    echo "missing $cgo_env; run scripts/fetch-modules.sh first" >&2
    exit 1
  fi
  # Captured before eval: `eval "$(failing)"` evaluates the empty output and
  # succeeds, and the build then links whatever archive is lying around.
  rust_triple="$triple"
  exports="$("$cgo_env" --export --target="$triple")"
  eval "$exports"
  if [[ "$goos" == linux ]]; then
    : "${GUSSET_STATIC_EXTLDFLAGS:?cgo-env.sh printed no static link flags for $triple}"
    tags="netgo,osusergo"
    ldflags+=" -linkmode external -extldflags '${GUSSET_STATIC_EXTLDFLAGS}'"
  else
    # One clang builds both darwin architectures; -arch picks the one the
    # Rust archive was built for, including x86_64 on an arm64 runner.
    case "$goarch" in
      amd64) export CC="clang -arch x86_64" ;;
      arm64) export CC="clang -arch arm64" ;;
    esac
  fi
fi

go -C manvi build \
  -trimpath \
  ${tags:+-tags "$tags"} \
  -ldflags "$ldflags" \
  -o "../dist/${out}" \
  ./cmd/manvi
test -s "dist/${out}"

if [[ "$engine" == 0 ]]; then
  # No engine to check; prove the binary at least starts. A Windows binary
  # runs on the windows runner it was built on.
  if [[ "$goos" == windows ]]; then
    "dist/${out}" version
  fi
else
  if [[ "$goos" == linux ]] && ! file "dist/${out}" | grep -q "statically linked"; then
    echo "dist/${out} is not statically linked:" >&2
    file "dist/${out}" >&2
    exit 1
  fi
  if [[ "$goos" == darwin ]]; then
    minos="$(otool -l "dist/${out}" | awk '/LC_BUILD_VERSION/{f=1} f&&/minos/{print $2; exit}')"
    echo "dist/${out}: minimum macOS ${minos:-unknown} (wanted ${MACOSX_DEPLOYMENT_TARGET})"
    # Newer than the target is the failure: the binary would refuse to start
    # on a macOS the release says it supports. Lower is fine.
    lowest="$(printf '%s\n%s\n' "${minos:-99}" "$MACOSX_DEPLOYMENT_TARGET" | sort -V | head -1)"
    if [[ -z "$minos" || "$lowest" != "$minos" ]]; then
      echo "dist/${out} requires macOS ${minos:-unknown}, newer than ${MACOSX_DEPLOYMENT_TARGET}" >&2
      exit 1
    fi
  fi
  # Exit 2 is "engine not linked", 1 a failed check; either refuses the
  # artifact. darwin/amd64 runs under Rosetta on an arm64 runner.
  "dist/${out}" gusset-check
fi
footprint_gate --binary "dist/${out}" --kind manvi-release --os "$goos" --arch "$goarch" --skip-bench

case "${goos}/${goarch}" in
  linux/amd64) desktop_triple=x86_64-unknown-linux-musl ;;
  linux/arm64) desktop_triple=aarch64-unknown-linux-musl ;;
  darwin/amd64) desktop_triple=x86_64-apple-darwin ;;
  darwin/arm64) desktop_triple=aarch64-apple-darwin ;;
  windows/amd64) desktop_triple=x86_64-pc-windows-msvc ;;
esac
desktop_out="manvi-desktop-${version}-${goos}-${goarch}"
desktop_bin="manvi-desktop"
if [[ "$goos" == windows ]]; then
  desktop_out+=".exe"
  desktop_bin+=".exe"
fi
if [[ "$goos" == darwin ]]; then
  export MACOSX_DEPLOYMENT_TARGET="${MACOSX_DEPLOYMENT_TARGET:-13.0}"
fi
cargo build --manifest-path native/Cargo.toml --release --locked --target "$desktop_triple" -p manvi-desktop
cp "native/target/${desktop_triple}/release/${desktop_bin}" "dist/${desktop_out}"
test -s "dist/${desktop_out}"
if [[ "$goos" == darwin ]]; then
  minos="$(otool -l "dist/${desktop_out}" | awk '/LC_BUILD_VERSION/{f=1} f&&/minos/{print $2; exit}')"
  echo "dist/${desktop_out}: minimum macOS ${minos:-unknown} (wanted ${MACOSX_DEPLOYMENT_TARGET})"
  lowest="$(printf '%s\n%s\n' "${minos:-99}" "$MACOSX_DEPLOYMENT_TARGET" | sort -V | head -1)"
  if [[ -z "$minos" || "$lowest" != "$minos" ]]; then
    echo "dist/${desktop_out} requires macOS ${minos:-unknown}, newer than ${MACOSX_DEPLOYMENT_TARGET}" >&2
    exit 1
  fi
fi
"dist/${desktop_out}" probe >/dev/null
footprint_gate --binary "dist/${desktop_out}" --kind desktop --os "$goos" --arch "$goarch" --skip-startup --skip-bench

# anthropic-account is pure Go and does not link the Gusset Rust engine.
account_out="anthropic-account-${version}-${goos}-${goarch}"
if [[ "$goos" == windows ]]; then
  account_out+=".exe"
fi
account_ldflags="-s -w -X main.stampedVersion=${version}"
CGO_ENABLED=0 go -C manvi build \
  -trimpath \
  -ldflags "$account_ldflags" \
  -o "../dist/${account_out}" \
  ./cmd/anthropic-account
test -s "dist/${account_out}"
if [[ "$goos" == linux ]] && ! file "dist/${account_out}" | grep -q "statically linked"; then
  echo "dist/${account_out} is not statically linked:" >&2
  file "dist/${account_out}" >&2
  exit 1
fi
if [[ "$goos" == darwin ]]; then
  minos="$(otool -l "dist/${account_out}" | awk '/LC_BUILD_VERSION/{f=1} f&&/minos/{print $2; exit}')"
  echo "dist/${account_out}: minimum macOS ${minos:-unknown} (wanted ${MACOSX_DEPLOYMENT_TARGET})"
  lowest="$(printf '%s\n%s\n' "${minos:-99}" "$MACOSX_DEPLOYMENT_TARGET" | sort -V | head -1)"
  if [[ -z "$minos" || "$lowest" != "$minos" ]]; then
    echo "dist/${account_out} requires macOS ${minos:-unknown}, newer than ${MACOSX_DEPLOYMENT_TARGET}" >&2
    exit 1
  fi
fi
"dist/${account_out}" version >/dev/null
footprint_gate --binary "dist/${account_out}" --kind account --os "$goos" --arch "$goarch" --skip-startup --skip-bench

bridge_out=""
if [[ "$goos" == linux ]]; then
  # manvi-proxy-bridge is pure Go, statically linked for read-only mount into
  # Linux --network=none containers under EgressAllowlist.
  bridge_out="manvi-proxy-bridge-${version}-linux-${goarch}"
  CGO_ENABLED=0 go -C manvi build \
    -trimpath \
    -ldflags "-s -w" \
    -o "../dist/${bridge_out}" \
    ./cmd/manvi-proxy-bridge
  test -s "dist/${bridge_out}"
  if ! file "dist/${bridge_out}" | grep -q "statically linked"; then
    echo "dist/${bridge_out} is not statically linked:" >&2
    file "dist/${bridge_out}" >&2
    exit 1
  fi
fi

if [[ -n "${GITHUB_ENV:-}" ]]; then
  printf 'artifact=%s\n' "$out" >> "$GITHUB_ENV"
  printf 'rust_triple=%s\n' "${rust_triple:-}" >> "$GITHUB_ENV"
  printf 'desktop_artifact=%s\n' "$desktop_out" >> "$GITHUB_ENV"
  printf 'desktop_rust_target=%s\n' "$desktop_triple" >> "$GITHUB_ENV"
  printf 'account_artifact=%s\n' "$account_out" >> "$GITHUB_ENV"
  if [[ -n "$bridge_out" ]]; then
    printf 'bridge_artifact=%s\n' "$bridge_out" >> "$GITHUB_ENV"
  fi
fi
if [[ -n "$bridge_out" ]]; then
  echo "built dist/${out}, dist/${desktop_out}, dist/${account_out}, and dist/${bridge_out}"
else
  echo "built dist/${out}, dist/${desktop_out}, and dist/${account_out}"
fi
