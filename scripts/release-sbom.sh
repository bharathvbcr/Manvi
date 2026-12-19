#!/usr/bin/env bash
# Write the CycloneDX SBOM for one release binary: dist/<artifact>.sbom.cdx.json.
#
# The Go module graph comes from the build info inside the binary, the Rust
# crates from `cargo metadata` for the engine's target triple, both through
# manvi/cmd/sbomgen (no third-party tool). A binary built without the engine
# (Windows, or MANVI_RELEASE_ENGINE=0) gets no RUST_TRIPLE and sbomgen checks
# that against the CGO_ENABLED the binary records, so an SBOM cannot omit the
# crates of a binary that links them.
#
# Inputs, set by release-build.sh through GITHUB_ENV or by hand:
#   artifact     file name under dist/ (after signing, so the digest is final)
#   RELEASE_TAG  the tag the binary was stamped with
#   rust_triple  empty when the binary has no engine
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"

: "${artifact:?artifact is required (the file name under dist/)}"
: "${RELEASE_TAG:?RELEASE_TAG is required}"
binary="$root/dist/${artifact}"
test -s "$binary" || { echo "no binary at $binary" >&2; exit 1; }
sbom="${binary}.sbom.cdx.json"

args=(-binary "$binary" -tag "$RELEASE_TAG" -o "$sbom" -pins "$root/scripts/module-pins.txt")
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
if [[ -n "${rust_triple:-}" ]]; then
  manifest="$root/../DevCouncil/rust/gusset-engine/Cargo.toml"
  test -f "$manifest" || { echo "missing $manifest; run scripts/fetch-modules.sh first" >&2; exit 1; }
  # --locked: the committed Cargo.lock decides the graph. --offline: the
  # build just fetched every crate; a metadata run must not reach the network.
  cargo metadata --format-version 1 --locked --offline \
    --manifest-path "$manifest" --filter-platform "$rust_triple" > "$tmp/cargo.json"
  args+=(-cargo-metadata "$tmp/cargo.json" -rust-target "$rust_triple")
fi

go -C manvi run ./cmd/sbomgen "${args[@]}"
test -s "$sbom"
echo "wrote ${sbom#"$root"/}"

if [[ -n "${desktop_artifact:-}" ]]; then
  : "${desktop_rust_target:?desktop_rust_target is required when desktop_artifact is set}"
  desktop_binary="$root/dist/${desktop_artifact}"
  test -s "$desktop_binary" || { echo "no binary at $desktop_binary" >&2; exit 1; }
  desktop_sbom="${desktop_binary}.sbom.cdx.json"
  desktop_manifest="$root/native/Cargo.toml"
  test -f "$desktop_manifest" || { echo "missing $desktop_manifest" >&2; exit 1; }
  cargo metadata --format-version 1 --locked --offline \
    --manifest-path "$desktop_manifest" --filter-platform "$desktop_rust_target" > "$tmp/desktop-cargo.json"
  go -C manvi run ./cmd/sbomgen \
    -rust-only \
    -name manvi-desktop \
    -binary "$desktop_binary" \
    -tag "$RELEASE_TAG" \
    -cargo-metadata "$tmp/desktop-cargo.json" \
    -rust-target "$desktop_rust_target" \
    -o "$desktop_sbom"
  test -s "$desktop_sbom"
  echo "wrote ${desktop_sbom#"$root"/}"
fi

if [[ -n "${account_artifact:-}" ]]; then
  account_binary="$root/dist/${account_artifact}"
  test -s "$account_binary" || { echo "no binary at $account_binary" >&2; exit 1; }
  account_sbom="${account_binary}.sbom.cdx.json"
  go -C manvi run ./cmd/sbomgen \
    -name anthropic-account \
    -binary "$account_binary" \
    -tag "$RELEASE_TAG" \
    -pins "$root/scripts/module-pins.txt" \
    -o "$account_sbom"
  test -s "$account_sbom"
  echo "wrote ${account_sbom#"$root"/}"
fi

if [[ -n "${bridge_artifact:-}" ]]; then
  bridge_binary="$root/dist/${bridge_artifact}"
  test -s "$bridge_binary" || { echo "no binary at $bridge_binary" >&2; exit 1; }
  bridge_sbom="${bridge_binary}.sbom.cdx.json"
  go -C manvi run ./cmd/sbomgen \
    -name manvi-proxy-bridge \
    -binary "$bridge_binary" \
    -tag "$RELEASE_TAG" \
    -pins "$root/scripts/module-pins.txt" \
    -o "$bridge_sbom"
  test -s "$bridge_sbom"
  echo "wrote ${bridge_sbom#"$root"/}"
fi
