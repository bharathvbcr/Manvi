#!/usr/bin/env bash
# Publish the GitHub Release for the tag that triggered this workflow.
#
# Notes are read from docs/releases/<tag>.md on disk. They are not assigned
# to an environment variable: GitHub caps those at 48 KB, and a notes file
# past that cap fails after the binaries have already been built.
#
# A second run edits the existing release and re-uploads artifacts. Creating
# again is what fails a re-run after the assets already exist.
#
# Besides the binaries the release carries one CycloneDX SBOM per binary
# (<binary>.sbom.cdx.json, see release-sbom.sh), the versioned contract
# package (manvi-contracts-<version>.tgz) and serve.ops.schema.json,
# SHA256SUMS over binaries, SBOMs, and contract assets, PROVENANCE.json, and
# keyless Cosign signature bundles (SHA256SUMS.bundle, PROVENANCE.json.bundle).
# The provenance names the commit, workflow run, verify run, pinned modules and
# toolchain, and repeats each binary's digest, so a downloader can verify the
# bundles with `cosign verify-blob --bundle` and check every artifact with
# `shasum -c`. Keyless signing is skipped when RELEASE_DRY_RUN=1 or
# RELEASE_UNSIGNED=1 so dry runs do not write to the Sigstore transparency log.
#
# RELEASE_UNSIGNED=1 (a dry run with allow_unsigned and no Apple secrets) expects
# the darwin binaries under their ...-UNSIGNED names and puts an UNSIGNED banner
# at the top of the notes. Every release's notes end with a build-variants
# footer that says the Windows binary has no Gusset engine and is not signed.
# The notes shipped are dist/RELEASE_NOTES.md: banner + docs/releases/<tag>.md +
# footer. The curated file is not edited.
#
# RELEASE_DRY_RUN=1 (workflow_dispatch) does every check, builds the files and
# prints the gh commands instead of running them. The tag need not exist then.
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"

: "${RELEASE_TAG:?RELEASE_TAG is required}"
: "${RELEASE_COMMIT:?RELEASE_COMMIT is required}"
dry_run="${RELEASE_DRY_RUN:-0}"

unsigned="${RELEASE_UNSIGNED:-0}"
check_args=(--tag "$RELEASE_TAG" --assets dist)
if [[ "$unsigned" == "1" ]]; then
  check_args+=(--unsigned)
fi
if [[ "$dry_run" != "1" ]]; then
  check_args+=(--require-head)
fi
node scripts/check-release.mjs "${check_args[@]}"

curated="docs/releases/${RELEASE_TAG}.md"
contract_version="${RELEASE_TAG#manvi/}"
contract_version="${contract_version#v}"
contract_tarball="dist/manvi-contracts-${contract_version}.tgz"
contract_schema="dist/serve.ops.schema.json"
binaries=()
while IFS= read -r file; do binaries+=("$file"); done < <(find dist -maxdepth 1 -type f \( -name 'manvi-*' -o -name 'anthropic-account-*' \) ! -name '*.sbom.cdx.json' ! -name 'manvi-contracts-*.tgz' | sort)
sboms=()
while IFS= read -r file; do sboms+=("$file"); done < <(find dist -maxdepth 1 -type f \( -name 'manvi-*.sbom.cdx.json' -o -name 'anthropic-account-*.sbom.cdx.json' \) | sort)
if [[ "${#binaries[@]}" -ne 17 || "${#sboms[@]}" -ne 17 || ! -s dist/SHA256SUMS || ! -s "$contract_tarball" || ! -s "$contract_schema" ]]; then
  echo "expected 17 binaries (5 manvi + 5 manvi-desktop + 5 anthropic-account + 2 manvi-proxy-bridge), 17 SBOMs, SHA256SUMS, $contract_tarball and $contract_schema; found ${#binaries[@]} binaries and ${#sboms[@]} SBOMs" >&2
  printf '  %s\n' "${binaries[@]}" "${sboms[@]}" >&2
  exit 1
fi

notes="dist/RELEASE_NOTES.md"
# shellcheck disable=SC2016 # the backticks are literal Markdown
{
  if [[ "$unsigned" == "1" ]]; then
    printf '> **UNSIGNED.** The macOS binaries in this release are NOT code-signed or notarized (`-UNSIGNED` in their names). Do not distribute them.\n\n'
  fi
  cat "$curated"
  printf '\n\n---\n\n### Build variants\n\n'
  printf -- '- Each platform ships `manvi` (CLI), `manvi-desktop` (desktop broker), and `anthropic-account` (multi-account launcher, built pure Go with `CGO_ENABLED=0`). Linux (`amd64`, `arm64`) also ships `manvi-proxy-bridge` (static `CGO_ENABLED=0` container allowlist bridge).\n'
  printf -- '- `manvi-<tag>-windows-amd64.exe` is built with `CGO_ENABLED=0`: it has no Gusset engine (gusset supports only unix targets). On Windows, `anthropic-account --credential-fd` returns `"not supported on this platform"`. None of the Windows binaries are Authenticode-signed.\n'
  printf -- '- Every binary (`manvi`, `manvi-desktop`, `anthropic-account`, and `manvi-proxy-bridge`) has a CycloneDX SBOM beside it (`<binary>.sbom.cdx.json`); `SHA256SUMS` covers all binaries, SBOMs, and contract assets (`manvi-contracts-%s.tgz` and `serve.ops.schema.json`).\n' "$contract_version"
  if [[ "$unsigned" == "1" ]]; then
    printf -- '- macOS: UNSIGNED (see above).\n'
    printf -- '- Cosign keyless signature bundles (`SHA256SUMS.bundle`, `PROVENANCE.json.bundle`) are skipped for unsigned runs.\n'
  else
    printf -- '- macOS binaries (`manvi`, `manvi-desktop`, and `anthropic-account`) are signed with a Developer ID certificate and notarized.\n'
    repo_slug="${GH_REPO:-bharathvbcr/Manvi}"
    cert_identity="https://github.com/${repo_slug}/.github/workflows/release.yml@refs/tags/${RELEASE_TAG}"
    printf -- '- `SHA256SUMS` and `PROVENANCE.json` are signed with keyless Cosign (`SHA256SUMS.bundle`, `PROVENANCE.json.bundle`). Verify before checking digests:\n'
    printf -- '  ```bash\n'
    printf -- '  cosign verify-blob --bundle SHA256SUMS.bundle --certificate-identity "%s" --certificate-oidc-issuer "https://token.actions.githubusercontent.com" SHA256SUMS\n' "$cert_identity"
    printf -- '  cosign verify-blob --bundle PROVENANCE.json.bundle --certificate-identity "%s" --certificate-oidc-issuer "https://token.actions.githubusercontent.com" PROVENANCE.json\n' "$cert_identity"
    printf -- '  shasum -a 256 -c SHA256SUMS\n'
    printf -- '  ```\n'
  fi
} > "$notes"

command -v jq >/dev/null || { echo "jq is required to write PROVENANCE.json" >&2; exit 1; }
go_version="$(awk '$1 == "go" && NF >= 2 {print $2; exit}' manvi/go.mod)"
test -n "$go_version" || { echo "could not read Go version from manvi/go.mod" >&2; exit 1; }
module_pins="$(awk -F'\t' '!/^#/ && NF >= 3 {printf "%s=%s\n", $1, $3}' scripts/module-pins.txt)"
jq -n \
  --arg tag "$RELEASE_TAG" \
  --arg commit "$RELEASE_COMMIT" \
  --arg repository "${GITHUB_REPOSITORY:-}" \
  --arg workflow "${GITHUB_WORKFLOW_REF:-}" \
  --arg run_id "${GITHUB_RUN_ID:-}" \
  --arg run_attempt "${GITHUB_RUN_ATTEMPT:-}" \
  --arg server "${GITHUB_SERVER_URL:-https://github.com}" \
  --arg verify_run "${VERIFY_RUN_URL:-}" \
  --arg waylode_run "${WAYLODE_RUN_URL:-}" \
  --arg vani_run "${VANI_RUN_URL:-}" \
  --arg go "$go_version" \
  --arg rust "${RUST_TOOLCHAIN:-}" \
  --arg node "$(node --version)" \
  --arg modules "$module_pins" \
  --rawfile sums dist/SHA256SUMS \
  '{
    tag: $tag,
    commit: $commit,
    repository: $repository,
    workflow: $workflow,
    run: ($server + "/" + $repository + "/actions/runs/" + $run_id),
    run_attempt: $run_attempt,
    verify_run: $verify_run,
    waylode_run: $waylode_run,
    vani_run: $vani_run,
    toolchain: {go: $go, rust: $rust, node: $node},
    modules: ($modules | split("\n") | map(select(length > 0) | split("=") | {(.[0]): .[1]}) | add),
    sha256: ($sums | split("\n") | map(select(length > 0) | capture("^(?<digest>[0-9a-f]{64})  (?<name>.+)$")) | map({(.name): .digest}) | add)
  }' > dist/PROVENANCE.json
test -s dist/PROVENANCE.json

files=("${binaries[@]}" "${sboms[@]}" "$contract_tarball" "$contract_schema" dist/SHA256SUMS dist/PROVENANCE.json)

if [[ "$dry_run" == "1" ]]; then
  echo "dry run: skipping Cosign keyless signing of dist/SHA256SUMS and dist/PROVENANCE.json"
elif [[ "$unsigned" == "1" ]]; then
  echo "unsigned release: skipping Cosign keyless signing of dist/SHA256SUMS and dist/PROVENANCE.json"
else
  command -v cosign >/dev/null || { echo "cosign is required to sign SHA256SUMS and PROVENANCE.json" >&2; exit 1; }
  cosign sign-blob --yes --bundle dist/SHA256SUMS.bundle dist/SHA256SUMS
  cosign sign-blob --yes --bundle dist/PROVENANCE.json.bundle dist/PROVENANCE.json
  test -s dist/SHA256SUMS.bundle
  test -s dist/PROVENANCE.json.bundle
  files+=(dist/SHA256SUMS.bundle dist/PROVENANCE.json.bundle)
fi

if [[ "$unsigned" != "1" ]]; then
  if [[ -n "${WAYLODE_RELEASE_MANIFEST_SIGNING_KEY:-}" ]]; then
    devcouncil_dir="${DEVCOUNCIL_DIR:-$root/../DevCouncil}"
    sidecar_generator="${devcouncil_dir}/scripts/generate-sidecar-manifest.mjs"
    if [[ ! -f "$sidecar_generator" ]]; then
      echo "missing canonical sidecar manifest generator at $sidecar_generator (run scripts/fetch-modules.sh first)" >&2
      exit 1
    fi
    node "$sidecar_generator" \
      --tool manvi \
      --tag "$RELEASE_TAG" \
      --artifacts dist \
      --out dist/waylode-sidecar-manifest.json \
      --repo-url "${GITHUB_SERVER_URL:-https://github.com}/${GH_REPO:-bharathvbcr/Manvi}"
    test -s dist/waylode-sidecar-manifest.json
    files+=(dist/waylode-sidecar-manifest.json)
  elif [[ "$dry_run" != "1" ]]; then
    echo "WAYLODE_RELEASE_MANIFEST_SIGNING_KEY secret is required to publish signed waylode-sidecar-manifest.json" >&2
    exit 1
  else
    echo "dry run: WAYLODE_RELEASE_MANIFEST_SIGNING_KEY not set; skipping waylode-sidecar-manifest.json generation"
  fi
fi

title="MANVI ${RELEASE_TAG}"

run() {
  if [[ "$dry_run" == "1" ]]; then
    printf 'dry run, would run:'
    printf ' %q' "$@"
    printf '\n'
  else
    "$@"
  fi
}

if [[ "$dry_run" != "1" ]] && gh release view "$RELEASE_TAG" >/dev/null 2>&1; then
  echo "Release $RELEASE_TAG already exists; uploading artifacts and replacing notes."
  gh release upload "$RELEASE_TAG" "${files[@]}" --clobber
  gh release edit "$RELEASE_TAG" --title "$title" --notes-file "$notes" --target "$RELEASE_COMMIT"
else
  run gh release create "$RELEASE_TAG" \
    --target "$RELEASE_COMMIT" \
    --title "$title" \
    --notes-file "$notes" \
    "${files[@]}"
fi
