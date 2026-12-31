# Contributing to MANVI

There is one gate, and it is `./verify.sh`. Everything below is either how to
make that command pass on your machine or what it will refuse.

---

## 1. What you need installed

Two toolchains, because two invariants have one owner each — the reasoning is
in [TRADE_OFFS.md](docs/TRADE_OFFS.md#2-two-toolchains-because-two-invariants-have-one-owner-each).

**Required.** Without these, the gate cannot run at all:

| Requirement | Why |
|---|---|
| **Go 1.27** (`manvi/go.mod`: floor `go 1.27.0`, CI/release `toolchain go1.27.5`) | The execution plane. Built and tested with `CGO_ENABLED=0`, which the gate exports for you. |
| **Rust, stable (`1.100.0`)** | The analysis plane. `scripts/tool-versions.env` pins `1.100.0` (with `clippy` and `rustfmt`); `crates/Cargo.toml` uses edition 2021 with resolver 3, and `native/Cargo.toml` uses edition 2024 with resolver 3. |
| **A C compiler (`cc`)** | `dc-store` takes `rusqlite` with the `bundled` feature and compiles SQLite from source, rather than linking whatever `libsqlite3` the host ships. |
| **`python3`** | Runs the benchmark rig's 26 suites and parses the test run's skip report inside `verify.sh`. |
| **`git`** | Several tests build a repository to run against. |

**Optional, and the gate says so when they are absent.** Each of these is a
check that will report *NOT COVERED* rather than pass:

```bash
go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14.0
go install golang.org/x/vuln/cmd/govulncheck@v1.8.0
go install go.uber.org/nilaway/cmd/nilaway@v0.0.0-20260918162853-acb8859b9031
cargo install cargo-audit --version 0.22.2
```

`node` (`22.22.2`) and `bun` (the mermaid grammar gate and its `bun audit`), `ruff` (`0.15.20`, for `bench/` and `scripts/*.py`), `sqlite3` (schema readability), and
`script(1)` (TUI terminal restoration) are picked up if present.

**DevCouncil's components.** MANVI links none of them into the Go binary, and `./verify.sh`
builds and tests the eight workspace crates only for its Rust, store-schema and verifier
steps — `devmap` comes from DevCouncil and is not in `crates/`. On a fresh clone, without `devmap` on `PATH`, the repo-navigation gate reports as *not covered*, which is
expected. `crates/` links into DevCouncil's eight component crates (`dc-evidence`, `dc-glob`, `dc-grep`, `dc-parse-repair`, `dc-proc`, `dc-redact`, `dc-store`, `dc-verify`) so the
gate can run against the pinned sibling checkout; at runtime the harness prefers an
installed component (`MANVI_<NAME>_BINARY` -> `PATH` -> local build). `manvi doctor` prints which binary each
component resolved to and whether it answered — read it before assuming which
one you are testing, because an installed component can be older than the
contract the harness expects, and `doctor` is where that shows up.

**Sibling modules and worktrees.** `manvi/go.mod` requires DevCouncil and
gusset at pseudo-versions matching `scripts/module-pins.txt` (no committed
`replace` directives). Sibling checkouts at `../DevCouncil` and `../gusset`
serve the `crates/dc-*` symlinks, the gusset-engine staticlib, and the
`contracts/` mirror checks, at the commits in `scripts/module-pins.txt`. The release gate
(`scripts/check-release.mjs`, run by `./verify.sh`) **fails** when a sibling is
at another commit or has uncommitted edits, and names its HEAD, the pin and the
commit distance. To test against unpinned siblings on purpose, run with
`MANVI_ALLOW_UNPINNED_MODULES=1`; the run then prints `NOT COVERED` lines and
does not count as covering the pins (CI and `--tag` runs ignore the opt-out).
`scripts/fetch-modules.sh` clones the pins beside a checkout. A worktree nested
under the main checkout (`.claude/worktrees/x`, `.gitpulse/worktrees/x`) has no
siblings of its own: run `scripts/fetch-modules.sh --link-main` there to link
the main checkout's pinned siblings, after which `cd manvi && go build ./...`
works. It refuses to replace anything that already exists.

---

## 2. Running the gate

```bash
./verify.sh
```

Three opt-in modes, one flag at a time — run it again for the other:

| Command | What it adds |
|---|---|
| `./verify.sh --fix` | Rewrites formatting in place first, then runs everything. |
| `./verify.sh --race` | The Go suite again under the race detector, with cgo on. |
| `./verify.sh --fuzz` | Every declared fuzz target, actually executed, with a per-target budget. |

`--race` and `--fuzz` are separate from the default run for opposite reasons:
the race detector needs cgo, which the shipped configuration turns off, and the
fuzz sweep spends a budget rather than answering a fixed question.

`./verify.sh --leg NAME` runs one slice of the gate (`./verify.sh --list-legs`
names them): `go-test`, `rust`, `checks` and `bench`. Without it you get every
leg in one process, which is what to run before pushing. CI runs the legs as
parallel jobs, so use `--leg` to reproduce one failing job locally. It
combines with one mode flag, and refuses a mode its leg does not run:
`--race` belongs to `go-test` and `--fuzz` to `checks`.

### Pre-commit hooks (optional)

[`.pre-commit-config.yaml`](.pre-commit-config.yaml) wires file-scoped local
hooks (`repo: local`) for Go (`gofmt`, `golangci-lint`), Rust (`cargo fmt` in
`crates/` and `native/`), Python (`ruff`), documentation/contract checks
(`node scripts/gen-docs.mjs --check`, `npm run check:parity-matrix`,
`npm run check:benchmark-docs`, `npm run check:contracts`), and repository
hygiene (merge conflict markers, JSON/YAML syntax, trailing whitespace). All
language hooks invoke the pinned toolchains from `scripts/tool-versions.env`,
fail closed on non-zero exit codes, and exclude `bench/tasks/` and
`bench/results/` fixtures.

```bash
# Install local git hooks once per clone
pre-commit install

# Run every hook across tracked files
pre-commit run --all-files
```

`pre-commit` is optional for running `./verify.sh` — contributors without
`pre-commit` installed can still run the full gate directly. See
[`AGENTS.md`](AGENTS.md) for the complete local command reference.

### Reading the verdict

The last line is one of two, and the difference matters more than the colour:

- **`PASS all gates`** — every check ran and every check passed.
- **`PASS with gates that did not run:`** — followed by the list. These are
  *not* failures, and they are *not* passes either. A run that ends this way is
  telling you which questions nobody asked.

Some entries are permanent and expected on any machine: the hosted provider
adapters are verified against scripted servers only, `devmap` is not built here,
and no local model server is listening. An entry containing **"is not
installed"** is different — that is a tool from the list above that you can
provide, and CI treats it as a provisioning failure rather than a result.

Nothing in this repository may report a check that could not run the same way it
reports a check that ran and passed. If you find a place that does, that is a
bug worth its own commit.

---

## 3. What the gate will refuse

These are enforced mechanically, so it is cheaper to know them before the build
goes red than after:

- **A skipped test.** `DEVCOUNCIL_TEST_ALLOW_SKIP` (formerly
  `MANVI_TEST_ALLOW_SKIP`, which is refused too) is refused outright, and every
  skip that survives is named in the output. A package whose tests all skip
  still prints `ok`; the gate counts what actually ran.
- **Statement coverage below 78%** across the tree, measured with
  `-coverpkg=./...` so a package is credited for what any test reaches. The
  weakest package is named beside the total.
<!-- BEGIN GENERATED: contributing-go-dependencies -->
- **A new Go dependency.** `manvi/go.mod` currently declares **8 direct dependencies** (`github.com/awnumar/memguard` (cgo-off + cgo), `github.com/bharathvbcr/DevCouncil/backend/go_orchestrator` (cgo-off + cgo), `github.com/bharathvbcr/Manvi/hosttelemetry` (cgo-off + cgo), `github.com/bharathvbcr/gusset` (cgo-only), `github.com/quasilyte/go-ruleguard/dsl` (lint-only), `golang.org/x/sys` (cgo-off + cgo), `modernc.org/sqlite` (cgo-off + cgo), `mvdan.cc/sh/v3` (cgo-off + cgo)) governed by `allowed_base` and `allowed_cgo` in `verify.sh`. Any package outside that allowlist is a build failure rather than something noticed in review, and `./verify.sh` fails if generated dependency blocks drift from `manvi/go.mod` or `verify.sh` (regenerate with `./verify.sh --fix`). The Rust members declare their own; nothing is hoisted to the workspace.
<!-- END GENERATED: contributing-go-dependencies -->
- **A tool without documentation.** Add a native tool and
  `TestToolsReferenceSpecifiesEveryTool` fails until
  [docs/TOOLS_REFERENCE.md](docs/TOOLS_REFERENCE.md) has a specification row for
  it, and `TestDocumentedToolCountMatchesRegistry` fails until every count in
  the prose agrees with the registry.
- **A mermaid diagram that does not parse** with the real grammar.
- **A fuzz target that reports zero executions** under `--fuzz`. A target the
  runner cannot find exits 0 and looks like a pass; the gate reads the counts.
- **`cgo`.** `CGO_ENABLED=0` is a claim this repository makes in its
  architecture and its README, so the default run is the shipped configuration.
- **A patch-pinned `go` directive or missing `toolchain` pin.** Non-fixture Go
  1.27+ modules (everything outside `bench/`) must declare a `.0` or minor-only
  `go` language floor (for example `go 1.27.0`) and a separate patch-pinned
  `toolchain` directive (for example `toolchain go1.27.5`), enforced by
  `scripts/check-go-toolchain.mjs`. Never patch-pin the `go` line: external
  consumers and sibling checkouts on earlier Go 1.27 patch releases fail under
  `GOTOOLCHAIN=local`. For Go security patch bumps, update only `toolchain`; for
  minor upgrades, keep a `.0` floor with a newer `toolchain` patch so `go mod
  tidy` preserves both lines (`hosttelemetry/go.mod` stays minor-only `go 1.27`
  unless it adopts patch-specific CI builds).

---

## 4. Parity fixtures

Two behaviours are pinned to a reference implementation rather than to our own
opinion of them, because Go, Rust, and CPython each have to agree. Both
generators write to **stdout**; the committed TSV is the redirect target.

```bash
# 775 cases, from CPython's own fnmatch — needs nothing but python3.
python3 scripts/gen-fnmatch-parity.py > testdata/fnmatch-parity.tsv
```

`testdata/command-parity.tsv` is a **frozen snapshot**. It used to be generated
by importing DevCouncil's Python `TaskPolicyEngine`; that package is deleted.
`scripts/gen-command-parity.py` refuses to import it and exits 2. Do not set
`DEVCOUNCIL_SRC` or `uv run` a Python `devcouncil` module. The live command
gate is DevCouncil's Go policy, which Manvi links. Edit the TSV only when that
Go policy itself changes, and keep the named divergences in the file header.

`fnmatch-parity.tsv` is still generated from CPython's own `fnmatch`, which
nobody is porting. Regenerate it only when that reference behaviour itself
changed, and say so in the commit. The methodology is in
[VERIFICATION_AND_PARITY.md](docs/VERIFICATION_AND_PARITY.md).

---

## 5. Which repository does this change belong in?

Ask what the change is *about*, not which checkout is open. MANVI wraps
DevCouncil; **DevCouncil owns the components and modules**, and DevCouncil is
upstream for all of them. Waylode consumes both and vendors selected crates.

| The change is about… | It belongs in |
|---|---|
| Diff parsing, what counts as a stub, coverage intersection | DevCouncil — `dcverify` |
| The code graph: extraction, resolution, dead code, impact | DevCouncil — `devmap` |
| The task schema, the lease, mutual exclusion | DevCouncil — `dcstore` |
| Tree walking, ignore rules, search semantics | DevCouncil — `dcgrep` |
| Driving a turn, cancelling a stream, dispatching a tool | MANVI |
| Whether a write is allowed; how a grant is recorded | MANVI — `gate`, `policy`, `grants` |
| Rendering, logging, replay | MANVI — `ui`, `session` |
| What the harness *asks* a component for | DevCouncil's Go clients (`DevCouncil/backend/go_orchestrator/dc/…`), consumed by MANVI |

The last row is the one that goes wrong. `dc/store`, `dc/devmap`, `dc/dcgrep` and
`dc/dcverify` (under `DevCouncil/backend/go_orchestrator/`) are **clients**: they transport answers, they do not compute
them. A client that starts deciding whether a lease is valid — or caching one —
is reimplementing a component badly and on the wrong side of the boundary. A
cached lease is a lease that has already expired somewhere else.

**MANVI links no Rust DevCouncil component crate.** It imports DevCouncil's
pure-Go `backend/go_orchestrator` module (and macOS/Linux release binaries link
the Gusset umbrella archive for the `manvi serve` host policy gates and
`manvi gusset-check`), while every Rust
DevCouncil component is resolved as a binary
(`MANVI_<NAME>_BINARY` → `PATH` → a local build) and spoken to in JSON over
stdio. That rule is what keeps the harness a single static binary on Linux that
another application can embed, so it does not bend for convenience.

**`crates/` holds symlinks into `../DevCouncil/rust/`** (eight crates: `dc-evidence`, `dc-glob`, `dc-grep`, `dc-parse-repair`, `dc-proc`, `dc-redact`, `dc-store`, `dc-verify`) so MANVI can
build and test the Rust components alongside the pinned DevCouncil checkout. Edit components in DevCouncil
and keep `scripts/module-pins.txt` updated. See
[`docs/COMPONENTS_AND_HARNESS.md`](docs/COMPONENTS_AND_HARNESS.md) §7.

**Changing a component's contract** — a field name, a new key, a changed default
— breaks every consumer, not only MANVI. Version the payload (`dcverify` carries
`schema_version`; `devmap` a store `user_version`), fail closed on an unknown
version rather than guessing, and run MANVI's live-contract tests against the
new binary. Those tests are the only thing that will notice.

**Jarvis consumes MANVI the other way round.** It imports `workflow`,
`computer`, `llm/budget` and the `session` privacy API, and pins a MANVI
commit. Removing or renaming an export it calls takes two of its pin bumps (add
the replacement, migrate Jarvis, then remove); the steps are in
[`docs/COMPUTER_USE_FOUNDATIONS.md`](docs/COMPUTER_USE_FOUNDATIONS.md),
"Removing or renaming an export Jarvis calls". `verify.sh` builds Jarvis's
main against your checkout in the `checks` leg, so a one-step removal fails
there.

### Deprecation policy (one-minor window)

That same two-step migration discipline applies across the entire repository
surface so pinned consumers (Waylode, Jarvis, and Vani) never hit silent or
abrupt removals during a minor upgrade:

- **CLI flags and subcommands:** Mark the old flag or subcommand deprecated in
  minor release `vX.Y.x` (`N`), emit a deprecation warning to `stderr` naming
  the replacement and target removal version, keep existing behavior working
  across the entire `vX.Y.x` line, and remove it only in `vX.(Y+1).0`.
- **Environment variables:** Continue honoring the legacy variable with a
  `stderr` deprecation warning naming its replacement for one full minor release
  line (`vX.Y.x`) before removing it in `vX.(Y+1).0`.
- **`manvi serve` protocol and schemas:** Keep deprecated operations and fields
  working (and documented as deprecated in
  [`docs/SERVE_HOST_PLANE.md`](docs/SERVE_HOST_PLANE.md) and
  [`CHANGELOG.md`](CHANGELOG.md)) for at least one full minor line before
  removal or breaking changes.
- **Downstream Go exports:** Follow the two-step pin-bump migration above so
  `scripts/check-consumers.sh` stays green across consumer upgrades.
- **Changelog requirement:** Every deprecation must be recorded under
  `### Deprecated` in [`CHANGELOG.md`](CHANGELOG.md) with its replacement and
  planned removal minor (`vX.(Y+1).0`).

**Explicit exception — fail-closed safety tombstones.** Where keeping a retired
name active would create a silent security or verification bypass (such as
the retired `MANVI_TEST_ALLOW_SKIP` tombstone — historically GAP-19 — where
honoring the old name would silently leave test seams uncovered; live gaps are
tracked in [`docs/gaps.md`](docs/gaps.md)), the old
name is **not** honored for a deprecation window. Instead, it must fail closed
as an explicit tombstone that refuses execution and names its replacement.

---

## 6. Changes, tests, and commits

**Every fix ships with a test that fails against the pre-fix code.** Write the
failing test first and watch it fail; a test written after the fix proves only
that the code does what it does. Tests live in the package they guard. Some
files carry `zfix_`/`zgap_` prefixes — that convention is not written down
anywhere, so match what the package around you does rather than reading meaning
into it.

**Branches** are named by intent: `feat/<topic>`, `fix/<topic>`, `docs/<topic>`
or `chore/<topic>`. Branch from `main`.

**Sign off every commit** (`git commit -s`). The `Signed-off-by` line certifies
the [Developer Certificate of Origin](https://developercertificate.org/): that you
wrote the change or have the right to submit it under this repository's
licenses (`MIT OR Apache-2.0`; see section 8 below). It is required by policy and checked in review (GitHub enforces
sign-off itself only for web-UI commits); a pull request with an unsigned
commit will be asked to add the sign-off (`git rebase --signoff main`, then push).

**Commit messages** are imperative, sentence case, no prefix, no trailing
period, and they say what changed and why. (Branch names carry the intent;
commit subjects do not use Conventional Commits prefixes.)

```
Stop a change nothing scanned from reporting as verified
Give every analysis-plane subprocess its own process group
Add to the WaitGroup before waiting on it
```

The body is where the reasoning goes, and this repository would rather have too
much of it than too little — the comments in `verify.sh` and the
[hardening ledger](docs/HARDENING_LEDGER.md) are what a commit body grows into.

**Add a changelog fragment** in [`changelog.d/`](changelog.d/README.md), in the
same commit as the change, and run `node scripts/render-changelog.mjs`, which
writes [`CHANGELOG.md`](CHANGELOG.md) from the fragments. Entries written
afterwards are reconstructions.

**A defect worth remembering goes in the
[hardening ledger](docs/HARDENING_LEDGER.md)**, with its root cause and the
location of the regression test that now holds it. The ledger is organised by
defect pattern; the changelog is organised by release. Most changes need only
the second.

---

## Pull requests and review

1. Open a pull request against `main` from a branch in your fork. The
   [pull request template](.github/PULL_REQUEST_TEMPLATE.md) asks for the
   `./verify.sh` evidence, the linked issue and the DCO sign-off; fill it in
   rather than deleting it.
2. For anything larger than a fix, start in
   [Discussions](https://github.com/bharathvbcr/Manvi/discussions) or an issue so
   the shape is agreed first. [GOVERNANCE.md](GOVERNANCE.md) says how decisions
   are made.
3. `main` is protected by a ruleset. A contributor's pull request needs one
   approving review, a review from a code owner
   ([`.github/CODEOWNERS`](.github/CODEOWNERS)), every review conversation
   resolved, and the required checks passing (`checks` and `bench`, on Ubuntu and
   macOS). New commits dismiss earlier approvals. Force-pushes to `main` are
   blocked. The maintainer, as repository admin, can bypass the ruleset;
   contributors land through pull requests.
4. Dependency changes are checked by the dependency-review workflow, and pull
   requests are labelled by the paths they touch. Neither replaces `./verify.sh`.
5. Reviews are by one maintainer, so allow time. A pull request with no
   activity for a long stretch is marked stale and closed after a further
   period; it can be reopened.

Other documents: [Code of Conduct](CODE_OF_CONDUCT.md) ·
[Security policy](SECURITY.md) · [Governance](GOVERNANCE.md) ·
[Getting support](SUPPORT.md).

---

## 7. Continuous integration

[`.github/workflows/verify.yml`](.github/workflows/verify.yml) runs `./verify.sh`
on every pull request and every push to `main`, on Linux and macOS, as one
parallel job per leg (`go-test`, `rust`, `checks`, `bench`), so the gate takes as
long as its slowest leg rather than the sum of them. (The Windows job below runs
alongside and still sets how long the whole workflow takes.) Each job installs the
analysis tools its leg uses and then fails if any of them turned out to be
missing, because a CI job that quietly skipped the linter and the vulnerability
scan prints the same green check as one that ran them.

Splitting the script must not let a step fall between legs, and three checks
hold that. `scripts/verify-lib.test.mjs` fails when a step sits outside every
leg region of `verify.sh`, when a leg has no step, or when the legs listed in
`verify.sh`, in `scripts/check-verify-gaps.mjs` and in the workflow matrix
differ. `verify.sh` fails a leg that entered no step. And
`scripts/check-verify-log.sh` takes the leg, refuses a log that names another
one, and compares its gaps and skips only against the entries of
`scripts/verify-expected-gaps.json` that name that leg.

Caches are restored and saved by separate steps, per leg, and a leg saves only
after its own `verify.sh` succeeded. `actions/cache` and setup-go's built-in
cache save in a post step that runs only when the whole job succeeded, which on
a branch that is often red meant nothing was ever saved. Each job's summary
carries a per-step time table (and, for `go-test`, the slowest packages and
tests), so the next change to this pipeline starts from a measurement.

A third job builds the Go plane on `windows-latest` with cgo off and runs `go test
./...` there. `verify.sh` is bash and does not run on Windows, so the Rust planes
and the bash-driven gates are not part of it. The job exists because
`procgroup_other.go` and `mkfifo_other.go` are compiled by nothing else in the
matrix, and because the cross-build alone never ran one of their tests.
`GOOS=windows go vet ./...` is also a `verify.sh` step, so every test file is
known to compile for Windows before it reaches CI. Whether the whole suite
passes on a Windows runner is established by that job's results, not by this
paragraph.

The nightly deep verification runs in its own workflow,
[`.github/workflows/nightly-verify.yml`](.github/workflows/nightly-verify.yml),
on a daily schedule (`schedule`) and on demand through **Run workflow**
(`workflow_dispatch`), keeping nightly signals separate from PR and push runs of
`verify.yml`:

- **Sharded race detection (`race`)**: partitions every Go package in `manvi/`
  into balanced, disjoint, exhaustive shards (`scripts/go-race-shard.sh`),
  running `devcouncil` in two halves (`-run "^Test[A-G]"` and `-skip
  "^Test[A-G]"`) under DevCouncil's cgo environment and streaming `go test
  -json` through `scripts/go-test-report.mjs` into `$GITHUB_STEP_SUMMARY`.
  A shard fails when a test it skipped is not listed in
  `scripts/verify-expected-gaps.json`, or when it ran no test.
  `scripts/verify-lib.test.mjs` enforces that every package in `manvi/` belongs
  to exactly one shard and that the workflow matrix matches
  `scripts/go-race-shard.sh --list-shards`. To run a single shard locally:

  ```bash
  scripts/go-race-shard.sh --list-shards
  scripts/go-race-shard.sh --list-packages devcouncil
  scripts/go-race-shard.sh devcouncil
  ```

- **Adaptive fuzzing (`fuzz`)**: runs `./verify.sh --leg checks --fuzz` with
  `fetch-depth: 0` (so `hosttelemetry` commit ancestry resolves in
  `scripts/check-release.mjs`), keeps `verify.log`, and runs
  `scripts/check-verify-log.sh` so a gate that degraded to `NOT COVERED` or a
  fuzz target below its calibrated floor in `scripts/verify-expected-gaps.json`
  fails the run.
- **Downstream compatibility (`consumer-compat`)**: dispatches and awaits
  Waylode and Vani compatibility workflows via
  `scripts/release-consumer-gate.sh` using `secrets.CONSUMER_DISPATCH_TOKEN`.

Tool and toolchain versions are pinned in `scripts/tool-versions.env`.

Every run uploads its full `verify.log` (or `go test -json` event stream) as an
artifact and puts the verdict or per-package timing report in the job summary,
so the honest half of the verdict is visible without opening the log.

---

## 8. Licensing & Developer Certificate of Origin (DCO 1.1)

MANVI is dual-licensed under the [MIT License](LICENSE-MIT) or the
[Apache License, Version 2.0](LICENSE-APACHE) (`MIT OR Apache-2.0`), at your option.

### Inbound = Outbound Contribution Terms

Unless you explicitly state otherwise, any contribution intentionally submitted
for inclusion in this work by you, as defined in the Apache-2.0 license, shall
be dual-licensed as above (`MIT OR Apache-2.0`), without any additional terms
or conditions.

### Developer Certificate of Origin (DCO 1.1)

We use the [Developer Certificate of Origin 1.1](DCO.txt)
([developercertificate.org](https://developercertificate.org/)) rather than a
separate Contributor License Agreement (CLA). Every commit must carry a
`Signed-off-by:` trailer using your real name and email address:

```bash
git commit -s -m "feat: your change"
```

To add a sign-off to existing commits on your branch:

```bash
git commit --amend -s --no-edit          # single commit
git rebase --signoff main                # multiple commits
```
