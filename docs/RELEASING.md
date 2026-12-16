# Releasing MANVI

A release requires two tags on the same commit: the root `v<major>.<minor>.<patch>` tag and the Go submodule tag `manvi/v<major>.<minor>.<patch>`. Create and push both together (`git tag vX.Y.Z && git tag manvi/vX.Y.Z && git push origin vX.Y.Z manvi/vX.Y.Z`). Pushing `v<major>.<minor>.<patch>` runs `.github/workflows/release.yml` (pushing `manvi/v*` intentionally does not trigger a duplicate release build). The curated notes live in `docs/releases/<tag>.md`; both `vX.Y.Z` and `manvi/vX.Y.Z` must name the commit that has them (`scripts/check-release.mjs --require-head`).

None of the workflows below has been run on GitHub yet. They are validated with `actionlint` and the script tests (`node --test scripts/check-release.test.mjs scripts/release-scripts.test.mjs`, part of `./verify.sh`). The first real release is the first real test.

## What a release contains

| File | Notes |
|---|---|
| `manvi-<tag>-darwin-amd64`, `-darwin-arm64` | Signed with a Developer ID certificate and notarized. Gusset engine linked. |
| `manvi-<tag>-linux-amd64`, `-linux-arm64` | Fully static (musl). Gusset engine linked. |
| `manvi-<tag>-windows-amd64.exe` | Built `CGO_ENABLED=0`: **no Gusset engine**. Not Authenticode-signed. |
| `manvi-desktop-<tag>-darwin-amd64`, `-darwin-arm64` | Desktop broker (Rust). Signed with a Developer ID certificate and notarized. |
| `manvi-desktop-<tag>-linux-amd64`, `-linux-arm64` | Desktop broker (Rust, musl). |
| `manvi-desktop-<tag>-windows-amd64.exe` | Desktop broker (Rust). Not Authenticode-signed. |
| `anthropic-account-<tag>-darwin-amd64`, `-darwin-arm64` | Multi-account launcher (pure Go, `CGO_ENABLED=0`). Signed with a Developer ID certificate and notarized. |
| `anthropic-account-<tag>-linux-amd64`, `-linux-arm64` | Multi-account launcher (pure Go, `CGO_ENABLED=0`, static). |
| `anthropic-account-<tag>-windows-amd64.exe` | Multi-account launcher (pure Go, `CGO_ENABLED=0`). `--credential-fd` returns `"not supported on this platform"`. Not Authenticode-signed. |
| `<binary>.sbom.cdx.json` | One CycloneDX 1.5 SBOM per binary (`manvi`, `manvi-desktop`, and `anthropic-account`). |
| `SHA256SUMS` | SHA-256 of every binary and every SBOM, for `shasum -c`. |
| `PROVENANCE.json` | Commit, run, verify run, Waylode and Vani compatibility runs, module pins, toolchain (Go, Rust, Node), digests. A record, not a signature. |

### Live hosted & local GPU benchmark gate (`bench-gate`)

Between `build` and `publish`, `release.yml` also invokes `.github/workflows/bench-live.yml` (`bench-gate`) to run multi-repeat `manvibench` sweeps over all 19 tasks on both a hosted API provider and a self-hosted Linux GPU runner (`[self-hosted, linux, gpu]` with OS containment, single-model residency, and pinned `--seed`; see `docs/SELF_HOSTED_GPU_RUNNER.md`). Each cell is evaluated via `scripts/release-bench-gate.sh` (`bench/compare.py --strict-gate --fail-on-regression`) against committed versioned baselines in `bench/ci/live-baselines/`. Any pass-rate drop, metric regression, tool-call decoding spike, protocol drift, missing baseline telemetry, unseeded local row, or unserved episode blocks `publish`.

When an external provider outage causes `n_unserved > 0` with no other failure, a maintainer may trigger a release `workflow_dispatch` with `break_glass_unserved_override: true` and a non-empty `break_glass_reason`, which records an auditable override artifact; pass-rate, metric, decoding-rate, and protocol-drift failures can never be waived by break-glass.

### Downstream consumer gate (Waylode & Vani)

Between `build` and `publish`, `release.yml` runs a `consumer-gate` job (`scripts/release-consumer-gate.sh`) that computes the SHA-256 of the candidate `linux-amd64` binary and dispatches `.github/workflows/manvi-compat.yml` in both Waylode (`bharathvbcr/GitPulse`) and Vani (`bharathvbcr/Vani`). Each downstream workflow verifies the candidate binary's SHA-256 before executing it, runs its live compatibility and integration tests against that binary, and reports pass or fail. `consumer-gate` polls with a bounded 30-minute timeout and fails closed on any non-success, timeout, or API error, blocking `publish` until both consumers pass. The passing run URLs are recorded as `waylode_run` and `vani_run` in `PROVENANCE.json`.

This cross-repository dispatch requires a repository secret `MANVI_CONSUMER_DISPATCH_TOKEN` (a scoped GitHub App token or fine-grained PAT with `actions: write` on `bharathvbcr/GitPulse` and `bharathvbcr/Vani`). The nightly `verify.yml` (`consumer-compat` job) uses the same secret to detect drift against `main` before release day.

### Windows

The Go tree builds for `GOOS=windows` with `CGO_ENABLED=0` (checked with `go build ./cmd/manvi` and `go build ./cmd/anthropic-account`; `verify.yml` also tests it on `windows-latest`). With cgo it does not: gusset supports only unix targets and fails a Windows build with a named error (`gusset/docs/platforms.md`), and the Go runtime's own cgo needs a MinGW toolchain this repository does not provide. So the Windows `manvi` binary is the `CGO_ENABLED=0` build, with no Gusset engine linked. Policy decisions never use the engine on any platform (Go's fnmatch is the one matcher), so what Windows lacks is the engine's boundary self-check (`gusset-check`); the job runs `manvi version` instead. The release notes and the binary's SBOM (`manvi:gusset-engine: not linked`) say so. On Windows, `anthropic-account --credential-fd` returns `"not supported on this platform"` (`manvi/anthropicaccount/fdpipe_other.go`), because inheritable credential pipes are Unix-only. There is no Windows arm64 build.

### SBOM

Format: CycloneDX 1.5 JSON, because the common scanners read it and it carries a dependency graph, purls and an artifact hash. It is generated by `manvi/cmd/sbomgen` (standard library only) from what the toolchains already record: the Go build info embedded in the binary (what `go version -m` prints) and `cargo metadata --locked --filter-platform <triple>` for the Gusset engine's crates. It refuses to write an SBOM that disagrees with the binary: a cgo binary without Rust crates, or Rust crates on a non-cgo binary. `check-release.mjs` refuses to publish an SBOM that is not CycloneDX or does not carry the SHA-256 of its binary.

Versioned Go dependencies (including `DevCouncil` and `gusset`) record their version and commit revision directly from Go's embedded build info. Rust path crates in the linked Gusset engine have no registry source, so `release-sbom.sh` passes `scripts/module-pins.txt` (`-pins`) and the pinned commit is recorded as a `cargo:revision` property (and `go:revision` for any replaced Go module). A path crate or replaced module with no pin fails the SBOM step.

Run it by hand against a binary: `go -C manvi run ./cmd/sbomgen -binary <file> -tag <tag> -o <out>` (add `-pins scripts/module-pins.txt`, `-cargo-metadata`, and `-rust-target` for a binary that links the Gusset engine).

## macOS signing and notarization

`scripts/release-sign-macos.sh` runs `codesign` (hardened runtime, secure timestamp) and `xcrun notarytool` on each darwin binary. The owner adds six secrets under Settings, Secrets and variables, Actions (repository or an environment secret):

| Secret | Value |
|---|---|
| `APPLE_CERTIFICATE_P12_BASE64` | `base64 -i DeveloperIDApplication.p12`: the Developer ID Application certificate with its private key |
| `APPLE_CERTIFICATE_PASSWORD` | The password chosen when exporting the `.p12` |
| `APPLE_SIGNING_IDENTITY` | The identity name, for example `Developer ID Application: Your Name (TEAMID)` (`security find-identity -v -p codesigning`) |
| `APPLE_ID` | The Apple ID that owns the team |
| `APPLE_TEAM_ID` | The 10-character team ID |
| `APPLE_APP_PASSWORD` | An app-specific password for that Apple ID (appleid.apple.com) |

Without all six, the **gate job fails before anything is built**, naming the missing secret names. The one exception is a deliberate `workflow_dispatch` run with `allow_unsigned` ticked. That run builds the darwin binaries named `...-darwin-<arch>-UNSIGNED`, the notes start with an UNSIGNED banner, and the job log carries a warning. A tag push cannot set the input, and `workflow_dispatch` runs are dry runs that publish nothing, so an unsigned release cannot reach GitHub Releases.

The Apple ID app password never appears in a command line: it is stored in the temporary keychain with `notarytool store-credentials` (read from its secure prompt, run under `script` for a pty) and later calls use `--keychain-profile`. `security` accepts the `.p12` password and keychain password only as arguments, so those two are visible in `ps` on the runner for the moment they run; GitHub masks them in logs but not in `ps`. The keychain password is random per run and the runner is a single-job VM. The certificate key is imported with `-T /usr/bin/codesign`, not allow-any-application. The `store-credentials` pty step has not been run against Apple.

A bare Mach-O binary cannot have a notarization ticket stapled, so the ticket is not inside the file. Gatekeeper looks it up online on first launch; a download opened on a machine that is offline at that moment is not verified until it is online.

The Windows binary is not signed. Authenticode signing needs a different certificate and was not part of the decision.

## Minor release branches (N and N-1) and consumer notifications

MANVI maintains protected `release/vX.Y` branches for the current minor line (`N`) and the previous minor line (`N-1`). Pushes and pull requests targeting `release/v*` run the full cross-platform `.github/workflows/verify.yml` gate (Linux, macOS, and Windows) with `MANVI_REQUIRE_MODULE_PINS=1`. Patch tags (`vX.Y.Z`) pushed on a `release/vX.Y` branch trigger `.github/workflows/release.yml`, which requires a passing `verify.yml` run on that commit, builds and signs every target, generates SBOMs and `PROVENANCE.json`, publishes the GitHub Release, and dispatches a `manvi_release_published` `repository_dispatch` event to registered consumer repositories.

Cross-repository notifications (`scripts/release-notify-consumers.sh`) use:

- Secret `CONSUMER_DISPATCH_TOKEN`: a GitHub App token or fine-grained PAT with `contents: write` on the registered consumer repositories (`GITHUB_TOKEN` is repository-scoped and cannot dispatch to other repos).
- Variable `MANVI_CONSUMER_REPOS`: comma-separated `owner/repo` list (defaults to `bharathvbcr/GitPulse,bharathvbcr/Jarvis,bharathvbcr/Vani`).

## Rolling back a release

`.github/workflows/rollback-release.yml` (Actions, rollback-release, Run workflow). Inputs:

- `tag` and `confirm`: the tag to withdraw, typed twice. A mismatch changes nothing.
- `reason`: **required** explanation of why the release is being withdrawn. Recorded in the `[YANKED]` GitHub Release banner, `CHANGELOG.md`, the pinned notice issue, and downstream `repository_dispatch` payloads.
- `mode`: `prerelease` (default) or `draft`. Either removes the release from "latest".
- `delete_assets`: also delete the assets. Off by default; cannot be undone.
- `delete_tag`: also delete the git tag. Off by default and separate from everything else; the tag is never deleted otherwise.
- `previous_tag`: the release to restore as latest. Default: the highest-semver published, non-draft, non-pre-release release other than `tag` (by version, not publish date).
- `dry_run`: print the `gh` commands without running them. **On by default**; untick it to withdraw for real.

### Yank and communication checklist

1. The workflow marks the GitHub Release `[YANKED]` in its title and prepends a `[YANKED]` banner with the reason and replacement tag before moving it to `prerelease` or `draft`.
2. `scripts/release-rollback.sh` annotates the matching release section in `CHANGELOG.md` with `[YANKED]` (commit and open a PR for the `CHANGELOG.md` update on `main` and the affected `release/vX.Y` branch).
3. Assets and the git tag are removed afterwards only if explicitly requested, and `previous_tag` is restored as latest (or a warning is printed if none exists).
4. A pinned notice issue (`[YANKED] Release <tag> withdrawn`, labelled `pinned,regression`) is opened automatically via `issues: write`.
5. `scripts/release-notify-consumers.sh` dispatches a `manvi_release_rollback` `repository_dispatch` event with `tag`, `reason`, and `replacement_tag` to every repository in `MANVI_CONSUMER_REPOS`.
6. To publish a fixed release afterwards, backport the fix to the affected `release/vX.Y` branch and cut a new patch tag; do not reuse the withdrawn tag unless you also deleted it. Logic: `scripts/release-rollback.sh`.
