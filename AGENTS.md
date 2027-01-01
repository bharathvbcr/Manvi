# AGENTS.md — Coding Agent Guide for MANVI

This file is the root command reference for coding agents working in `bharathvbcr/Manvi`. Every command here mirrors `.github/workflows/verify.yml`, `verify.sh`, `package.json`, and `scripts/tool-versions.env`.

---

## 1. Repository Layout

| Path | Ownership / Purpose |
|---|---|
| `manvi/` | Go execution plane (`CGO_ENABLED=0` default; `manvi/go.mod` pins `.0` floor + separate `toolchain`). |
| `hosttelemetry/` | Standalone Go host-telemetry module (`hosttelemetry/go.mod`). |
| `crates/` | Rust analysis-plane workspace with symlinks into `../DevCouncil/rust/` (`dc-evidence`, `dc-glob`, `dc-grep`, `dc-parse-repair`, `dc-proc`, `dc-redact`, `dc-store`, `dc-verify`). |
| `native/` | Rust desktop broker workspace (edition 2024, independent `Cargo.lock`). |
| `bench/` | Python benchmark rig (`bench/tasks/` holds deliberately broken fixtures; `bench/results/` holds recorded outputs — both excluded from lint/hygiene). |
| `contracts/`, `packages/shared-contracts/` | Shared wire contracts and schemas (`serve.ops.schema.json`). |
| `protocols/` | Vendored `release-train/v1.json` and `schema-versions/v1.json` stack manifests. |
| `scripts/` | Verification, release, doc-generation, and pre-commit scripts + `node --test` suites. |
| `docs/` | Architecture, policy, parity matrix (`docs/parity/`), gaps (`docs/gaps.yaml`, `docs/gaps.md`), hardening ledger. |

---

## 2. Sibling Module Setup

`manvi/go.mod`, `crates/*` symlinks, and `contracts/` mirror checks depend on sibling checkouts at `../DevCouncil` and `../gusset` pinned in `scripts/module-pins.txt`.

```bash
# Main checkout: clone pinned ../DevCouncil and ../gusset beside this repo
bash scripts/fetch-modules.sh

# Nested git worktree (e.g. .claude/worktrees/<name>, .gitpulse/worktrees/<name>):
# symlink the main checkout's pinned siblings without a second clone
bash scripts/fetch-modules.sh --link-main
```

- CI sets `MANVI_REQUIRE_MODULE_PINS=1` and fails closed if any sibling is off-pin or dirty.
- For intentional local testing against unpinned siblings, set `MANVI_ALLOW_UNPINNED_MODULES=1` (reports `NOT COVERED`, never passes as covered; ignored in CI and `--tag` runs).

---

## 3. Main Verification Gate (`./verify.sh`)

`./verify.sh` is the single source of truth enforced by `.github/workflows/verify.yml`.

```bash
# Full gate (all legs in one process — run before pushing)
./verify.sh

# List available legs (must match .github/workflows/verify.yml gate matrix)
./verify.sh --list-legs

# Run a single CI leg locally
./verify.sh --leg go-test
./verify.sh --leg rust
./verify.sh --leg checks
./verify.sh --leg bench

# Opt-in modes (one flag at a time)
./verify.sh --fix                  # Rewrite Go/Rust formatting and generated blocks, then verify
./verify.sh --leg go-test --race   # Go race detector (cgo on; belongs to go-test leg)
./verify.sh --leg checks --fuzz    # Execute every declared fuzz target (belongs to checks leg)
```

### Leg Breakdown (Parity with `.github/workflows/verify.yml`)

| Leg | Primary Checks |
|---|---|
| `go-test` | Go format/vet/tests, hosttelemetry tests, coverage (>= 78% statement coverage; every skipped test is named), Serve NDJSON wire smoke (`scripts/smoke-serve-wire.mjs`), optional `--race`. |
| `rust` | `crates/` `cargo fmt --all -- --check`, `cargo clippy --all-targets -- -D warnings`, `cargo audit`, `cargo test`, DevCouncil host / gusset cgo checks. |
| `checks` | `scripts/verify-lib.test.mjs` and release/script unit tests, `golangci-lint` enforced set + debt ratchet (`manvi/.golangci.yml`, `manvi/.golangci-debt.yml`), `govulncheck`, `nilaway`, `native/` `cargo fmt`/`clippy`/`test`, stack docs, parity matrix, benchmark docs, contracts, mermaid, HTML a11y, research ledger, gap registry, Jarvis consumer compat, footprint gate, optional `--fuzz`. |
| `bench` | Python benchmark harness suites, `ruff check --no-cache bench scripts/*.py` (against `ruff.toml`), offline `manvibench` replay regression gate. |

### Fail-Closed Verdict Rules

- `PASS all gates` means every check ran and passed.
- `PASS with gates that did not run:` lists `NOT COVERED` checks. Never treat `NOT COVERED` as a pass, and never mask non-zero exit codes (e.g., with `|| true`).
- Never skip tests or set `DEVCOUNCIL_TEST_ALLOW_SKIP` / `MANVI_TEST_ALLOW_SKIP` (refused fail-closed).

---

## 4. Documentation, Contract, and Script Checks (`package.json`)

Run the fast Node.js checks directly when editing docs, contracts, workflows, or verification scripts:

```bash
# Stack manifest docs parity (run by verify.yml checks leg)
node scripts/gen-docs.mjs --check
node --test scripts/gen-docs.test.mjs

# Documentation and contract gates (package.json)
npm run check:parity-matrix      # Regenerate: npm run gen:parity-matrix | npm run sync:parity-manifests
npm run check:benchmark-docs     # Regenerate: npm run gen:benchmark-docs
npm run check:contracts          # Shared contracts SHA-256 & serve.ops.schema.json conformance
npm run check:docs-a11y          # HTML docs structural accessibility (requires bun install)
npm run check:mermaid            # Real Mermaid grammar parse check (requires bun install)
npm run check:research-ledger    # docs/research/ledger.json & experimental flag contract
npm run check:specs              # devcouncil spec validate --all --strict

# Verification library, workflow, and .pre-commit-config.yaml unit tests
node --test scripts/verify-lib.test.mjs
```

---

## 5. Pre-Commit Hooks and Pinned Toolchains

`.pre-commit-config.yaml` defines `repo: local` hooks for Go (`go-fmt`, `golangci-lint`), Rust (`rust-fmt-crates`, `rust-fmt-native`), Python (`ruff-check`), docs/contracts (`check-stack-docs`, `check-parity-matrix`, `check-benchmark-docs`, `check-contracts`), and hygiene (`check-merge-conflict`, `check-json`, `check-yaml`, `trailing-whitespace`).

```bash
# Install git hooks locally (optional for ./verify.sh, recommended before committing)
pre-commit install

# Run all hooks across tracked files (bench/tasks/ and bench/results/ stay excluded)
pre-commit run --all-files

# Run a single hook
pre-commit run ruff-check --all-files
```

All analysis tool versions are pinned in `scripts/tool-versions.env` (never install `@latest` or `stable`):

```bash
source scripts/tool-versions.env
go install "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@${GOLANGCI_LINT_VERSION}"
go install "golang.org/x/vuln/cmd/govulncheck@${GOVULNCHECK_VERSION}"
go install "go.uber.org/nilaway/cmd/nilaway@${NILAWAY_VERSION}"
cargo install cargo-audit --locked --version "${CARGO_AUDIT_VERSION}"
pipx install "ruff==${RUFF_VERSION}"
rustup toolchain install "${RUST_TOOLCHAIN}" --profile minimal --component clippy,rustfmt
```

---

## 6. Commit and Pull Request Discipline

- **Sign off every commit** with DCO: `git commit -s`.
- **Never bypass hooks**: `git commit --no-verify` / `-n` is refused by the command gate.
- **Keep `manvi/go.mod` dependencies allowlisted**: any new Go dependency outside `allowed_base` / `allowed_cgo` in `verify.sh` fails the gate.
- **Keep `manvi/go.mod` language floor at `.0`** (e.g. `go 1.27.0`) with a separate `toolchain` directive; never patch-pin the `go` line.
- **Add a changelog fragment** in `changelog.d/` in the same commit as the change, then run `node scripts/render-changelog.mjs`. `CHANGELOG.md` is generated from the fragments; never edit it by hand (see `changelog.d/README.md`).
- **Do not modify `bench/tasks/` fixtures** unless specifically authoring or fixing a benchmark task.
