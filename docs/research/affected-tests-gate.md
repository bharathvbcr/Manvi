# Study: do the gates go red on broken code? (`MANVI_EXP_AFFECTED_TESTS_GATE`)

- **Study ID**: `affected-tests-gate`
- **Repository**: `Manvi`
- **Flag**: `MANVI_EXP_AFFECTED_TESTS_GATE` (environment variable, reserved for the one prototype the protocol allows)
- **Code references**: `bench/affected_tests_gate/`, `manvi/serve/pr_review_verify.go`, `manvi/serve/pr_review.go`, `manvi/serve/pr_review_tests_gate_exp.go` and `pr_review_tests_gate_plan_exp.go` (prototype), `manvi/sandbox/policy.go`, DevCouncil `backend/go_orchestrator/cmd/dctestselect`
- **Status**: `active`
- **Owning loop**: `manvi-verify`

The sections up to and including "Refuting result" were committed before any
gate ran on any change of this study. Later changes go under "Deviations".

## Why this

DevCouncil's `test-selection` study measured which test *files* DevMap selects.
On 274 mutants its shipped selection missed every failing file on 14.2%. No gate
was executed there. A gate also widens the selection to a package or crate, runs
a command in a sandbox, and turns the outcome into a verdict. This study replays
changes whose effect is known through the gates themselves. No model is called
and nothing is spent. It says nothing about whether agents do better with gates.

## Prior work

ScholarLM was not connected in this session. The survey and verified identifiers
are in DevCouncil's `docs/research/test-selection.md`. What carries over: failures
are confirmed by a second run (Machalica et al. 2018, arXiv:1810.05286); mutants
and reverted real commits are reported apart (Just et al. 2014,
doi:10.1145/2635868.2635929; Luo et al. 2018, arXiv:1807.08823); a coarse
dependency closure is the baseline to beat (Legunsen et al. 2016,
doi:10.1145/2950290.2950361).

## What was already known

- The hypotheses and limits were proposed to the owner and accepted before any
  gate was run on anything.
- The tuning changes and their executed outcomes come from the earlier study and
  have been seen. From those data it is known that on `ripgrep` Manvi's rule would
  have an empty test list on 14 of 28 usable faults.
- **A feasibility probe on healthy toy projects, run after the hypotheses were
  accepted and before this file was committed, found that Manvi's own runner
  (`defaultPRVerifyCmdRunnerForRoot`, bubblewrap 0.9.0) reports `failed` for a
  one-test Go module and a one-test Rust crate, and `passed` for a one-test Python
  project.** The checkout and the Go build cache are read-only inside the sandbox,
  and a `cargo` that is a symlink to `rustup` is executed as `rustup`. Hypothesis 2
  is therefore expected to be refuted for the sandboxed gate on Go and Rust. The
  split below into a sandboxed and an open arm was added because of this probe.
- For the held-out repositories only the clean suite had been run.

## Protocol

**Repositories** (all external, pinned in `bench/affected_tests_gate/corpus.json`).

- Tuning: the nine of the earlier study. `gson` is Java, which the planner does
  not support; it is planned and not executed.
- Held out: `mdbook`, `snapbox` (Rust workspaces with several crates),
  `hyperfine` (a Rust binary with no library), `jinja` (Python), `echo` (Go).
  `toml` was tried and left out: one of its workspace members is a fuzzer that
  never exits under `cargo test`. Rust is over-represented on purpose. No
  TypeScript or Java repository is held out.

**Changes.**

- *Broken*: up to 40 mutants and 15 reverts of real commits per repository, drawn
  by the earlier study's generator (seed `20261225`, at most 3 mutants per file).
  A change counts as broken when the full suite fails on it, fails again on a
  second run, and the failing test never failed in three clean runs. Changes that
  do not build, time out, crash the runner or fail no test are excluded and counted.
- *Harmless*: per held-out repository 20, per tuning repository 5, same seed. Half
  insert a comment line before a definition, half append an unused private
  function to a source file. One counts only if the full suite passes on it.

**Execution.** Each change is committed on the pinned tree, `devmap build` indexes
that commit, and `devmap blast --since <pin> --depth 3` answers, as Manvi asks it.
Manvi's verdict comes from its own Go functions, called from a build-tagged test
file. On held-out repositories every planned command is executed. On tuning, all
Rust changes and ten broken ones of each other repository (first ten by hash of
their id) are executed; the rest are planned only.

**Gates.**

| Gate | What decides |
|---|---|
| `manvi-tests` | `collectAffectedTestPaths` and `runAffectedTestsInDir`: `fail` if any check failed, else `undecided` if any is `not_run` or the list is empty, else `pass` |
| `manvi-fix` | `verifyAutoFixWorktreeWithDevmap` with affected tests requested. `pass` is `Verified: true`; an error because a check was `not_run` is `undecided` |
| `manvi-fix-default` | the same with affected tests not requested, which is the default |
| `dctestselect` | `plan`, `scope`, then the selected commands, or the full suite when `scope` says so. Go and Rust only, because its full suite covers nothing else. The repository sits in DevCouncil's layout with stub modules beside it |
| `dcverify` | `VerifyPresent` on the changed paths. It runs no tests, so it gets no limit |

`manvi-tests` and `manvi-fix` are run twice: **sandboxed**, with Manvi's own
runner under bubblewrap, and **open**, with a plain runner in the same checkout
with a warm build directory. The sandboxed arm is what a user gets. The open arm
isolates selection and verdict logic. The auto-fix path takes its test list from
the reviewed pull request, not from the fix; the replay gives it the list for the
change itself, which favours the gate.

**Baselines.** `package`: the changed package or crate and everything that depends
on it, from the build system alone (a Python or TypeScript repository here is one
package, so this is its full suite). `full`: the full suite, which by construction
fails on every broken change.

**Metrics.** *Missed*: share of broken changes with verdict `pass`. *False alarm*:
share of harmless changes with verdict `fail`. *Undecided*: always beside both.
*Cost*: share of test files in the units executed, and command seconds. Mutants
and reverts are never pooled. Every figure is also given per repository and with
each repository left out. Intervals are 95% percentile bootstraps (10,000
resamples, same seed) over source files within repository. A gate failure on a
harmless change is run again; one that does not repeat is counted and marked.

## Pre-stated hypothesis

On held-out changes:

**H1 (red on broken).** `dctestselect`, `manvi-tests` and `manvi-fix`, as shipped
(sandboxed) and open, each miss at most 5% of broken mutants.

**H2 (green on harmless).** Each of them raises a false alarm on at most 2% of
harmless changes.

**H3 (worth having a graph for).** `package` does not both miss as few broken
mutants as a DevMap-based gate and run no more of the test files.

## Refuting result

- **H1 is refuted for a gate** that misses more than 5% of broken held-out
  mutants. At or below 5% with an interval reaching above it, H1 is unresolved.
- **H2 is refuted for a gate** with a false alarm on more than 2% of harmless
  held-out changes.
- **H3 is refuted for a gate** when `package` is at or below it on both figures.
- A gate that is `undecided` on more than 20% of broken or harmless changes is
  reported as **not usable as a gate**, whatever its other figures.
- A gate that fails H2 on more than half the harmless changes gets no credit
  under H1: failing everything is not catching anything.
- **The study is void** if more than 2% of first-run test failures do not repeat.

**Prototype.** If a Manvi gate fails H1 or H2, one prototype may be built behind
`MANVI_EXP_AFFECTED_TESTS_GATE`, designed on tuning only and committed before any
held-out gate result is computed. It may change which units run, how the runner
is given its scratch space, and what an empty list means. It may not let a
sandboxed command write outside the sandbox's private temporary directory or
reach the network. It is adopted only if, sandboxed and on held-out changes, it
misses at most 5% of mutants, raises at most 2% false alarms, is undecided on at
most 20% of each, and the reverts do not contradict the mutants. Otherwise
`iterate` or `drop`.

## Limits

One machine, one operating system, one sandbox backend. Command seconds depend
on this machine; Manvi's two-minute limit per check can turn a slow build into
`undecided`. The gates' other checks (reviewers, coverage, required checks) are
not replayed.

## Deviations

**2026-12-25, before any gate result on a held-out change was computed.** Three
independent reviews of the harness, on tuning repositories only, found defects.
The hypotheses, limits, seed and repositories are unchanged.

*How a gate is run*

- Manvi verifies an auto-fix in a git worktree it creates under `/tmp`, and its
  bubblewrap sandbox mounts an empty `/tmp`. The harness ran it in a copy
  elsewhere, which hid that. The sandboxed `manvi-fix` arm now runs in such a
  worktree. Its open arm keeps the prepared checkout, so it assumes a worktree with
  dependencies installed.
- No shipped command can run `manvi-fix` with affected tests: `manvi serve`, the
  only caller that can auto-fix, never opts in to running commands. That
  configuration is added as `fix_serve`, and the sandboxed arm reads "if a host opts in".
- Go treats a file younger than two seconds differently, which made sandboxed Go
  runs pass or fail by timing. Changed Go files are now dated one hour back, and
  the sandbox sees a build cache warmed on the pinned tree only.
- Commands read from an empty standard input, and `USER` and `XDG_RUNTIME_DIR` are
  set, because two `just` tests need them.
- A change whose Go test files keep hanging for three minutes counts as a timeout.

*How it is scored*

- A command that fails on a change is repeated on the unchanged tree. A gate that
  is red there too did not catch the change; this is reported beside every failure
  as "red when clean", and "caught" excludes it.
- A failure on a harmless change is run again on the same change. One that does
  not repeat still counts towards the 2% and is marked.
- The no-credit rule is also reported per repository.
- `dctestselect` covers four of the five held-out repositories. H3 compares each
  gate with `package` on exactly the changes that gate has, and is not claimed
  for a gate that is not usable or gets no credit under H1. It covers
  `dctestselect` and the four `manvi-tests` and `manvi-fix` arms.
- With no event, or only events, the bootstrap has nothing to vary. An exact 95%
  limit over clusters is used there. Changes that share a file, directly or
  through another change, form one cluster.
- The void rule is counted per change, pooled over the held-out repositories: a
  change with a first-run failure of which nothing repeated. Test-level counts are
  printed too; they are inflated in Go, where a panic hides later tests.
- "The reverts do not contradict the mutants" means that the prototype's missed
  share of reverts is at most 5%, or that its interval includes 5%.
- A clean tree is an empty diff, which `dcverify` refuses before any test. When the
  sandboxed `manvi-fix` arm is repeated on the clean tree, that check is skipped.
- "Red when clean" is decided command by command in every arm: a gate is red anyway
  only if every command that failed on the change also fails with nothing changed.
- An auto-fix check that says it could not decide (`degraded`, `incomplete`,
  `unavailable`, `unverified`) counts as undecided, as `not_run` already did. A red
  that no test caused is counted apart.
- The analysis refuses to adopt when any change has no verdict, or any planned
  change no truth.
- A gate is not usable when it is undecided on more than 20% of all broken changes,
  reverts included, or of the harmless ones. The rule said "broken", and the code
  had counted only mutants.
- A harmless change whose first run failed and second passed counts towards the
  void rule.
- An auto-fix that an earlier check stopped is charged for no test files.
- `hono` is left out of the prototype's tuning run. It is red on its unchanged tree
  here, and its hanging `workerd` tests made one change take up to half an hour.
- `flagged_open` (Manvi with DevCouncil's `DEVMAP_EXP_TEST_SELECTION=1`) is
  exploratory. It tests the rule adopted for Rust on three more Rust repositories.

## Baseline comparison

Pending.

## Decision

Pending. No gate has been run on any change of this study.

## Owning-loop handover spec

Pending the decision.

## Prototype

Designed on the tuning repositories and committed before any gate ran on a
held-out change. It is off unless `MANVI_EXP_AFFECTED_TESTS_GATE=1`.

*What runs.* A changed Rust or Go file selects its crate or package and everything
in its workspace that depends on it, read from the manifests and import lines without running
anything, plus whatever DevMap reached. In Go this crosses into other modules of
the checkout that build against the changed one. A crate its workspace excludes
runs by itself, and one the reader cannot place runs the whole workspace. A changed
file that is not source runs the projects around it in full. In Python and
TypeScript, DevMap's list runs. The project's whole suite runs instead when the
list is empty, is over 64 files or holds a file pytest would not collect by itself,
and always for an auto-fix, because that list was computed for the pull request and
not for the fix. A check may take five minutes, Manvi's existing maximum, instead
of two.

*Where it runs.* In the same bubblewrap sandbox, on a private in-memory copy of the
checkout at the checkout's own path, with build caches in the sandbox's private
`/tmp`. Installed dependencies and git metadata are shown read-only. An auto-fix's
files are shown at the reviewed checkout's path, so its installed dependencies and
editable installs resolve. `cargo` keeps its own name instead of being resolved to
`rustup`. Without bubblewrap the check is reported as not run.

*What nothing means.* A command that exits 0 passes only if its output shows that a
test ran. An error while copying the files,
no planned command, no test run, or dependencies that are not installed is
`not_run`. A fix is verified only when every planned command ran a test and passed.

**Security impact, for the owner to review before any adoption.** The network stays
denied, Unix sockets stay denied, and no host path becomes writable. What changes:

- A command that could write nowhere but `/tmp` can now write to an in-memory copy
  of the checkout that disappears with it. The memory is bounded only by the
  kernel's default for such a mount, half the machine's.
- Manvi reads the checkout's files on the host and streams them into the sandbox.
  It reads through a handle that no link can lead outside the checkout, and leaves
  out the repository secrets it finds. The masks over the checkout, including
  `.git/config`, still apply, and also cover dependency directories shown elsewhere.
- The program named in a command is run by its name on `PATH` after the same check
  on the file it resolves to, that it lies outside the checkout.
- `/bin/sh` and `tar` run inside the sandbox before the command, and the names of
  the files to copy come from `git ls-files` on the host.
- `USER`, `XDG_RUNTIME_DIR` and `TMPDIR` are set.
- When an auto-fix is checked, its worktree on the host is hidden from the command.

A second review, on tuning repositories and toy projects, found errors in the first
version, all fixed before the version that is scored. They included planned commands
that ran no test and still passed, dependents missed in less common manifests, and
a first design of the private copy through which a sandboxed test could read
`.git/config`, which may hold a token.

Known limits, seen on tuning: suites that open Unix sockets (`werkzeug`, `hono`)
stay red in the sandbox, and a repository that is red on its unchanged tree
(`h3`, `hono` with this machine's Node version) is red on every change.
A crate that builds only with features another member turns on fails when it is
tested without that member, and a crate name shared with a dependency is ambiguous
to cargo. A Go module of the checkout whose dependencies are not installed leaves
the check undecided.

Known limits, shown on toy projects by a third review, before the version that is
scored:

- A Rust crate outside the changed crate's workspace that uses it by path is not
  tested, so a break there passes. Go does follow such uses.
- A file the sandbox withholds as a secret is missing for the tests too. A suite
  that reads a tracked `*.key` or `*.pem` fixture is red, and the reason does not
  name the file.
  Tuning then showed it on `chi`, whose HTTPS test reads a tracked certificate: the
  prototype is red there on all five harmless changes. It was left as it is, before
  any held-out result. Showing the file would weaken a mask, and reading such a red
  as undecided is a change to verdicts that the hypothesis does not allow for.
- What git ignores is shown read-only. A test that rewrites an ignored file left by
  an earlier run fails.
- Go packages whose every test skipped, and Node files without a test, count as
  tested, because the default output does not tell.

**Tuning, and the freeze (2026-12-25).** Tuning repositories only, `hono` left out
for the prototype as recorded above. These figures chose the design, so they are no
evidence for it.

| Arm | Mutants passed | Reverts passed | Harmless failed | Harmless undecided |
|---|---|---|---|---|
| `manvi-tests`, sandboxed | 0 of 97 | 0 of 32 | 13 of 40 | 25 of 40 |
| `manvi-fix`, sandboxed | 12 of 97 | 2 of 32 | 15 of 40 | 0 of 40 |
| prototype, tests | 0 of 89 | 0 of 30 | 14 of 35 | 5 of 35 |
| prototype, fix | 0 of 89 | 0 of 30 | 15 of 35 | 4 of 35 |
| `package`, open | 0 of 97 | 0 of 32 | 10 of 40 | 0 of 40 |

Of the shipped sandboxed arm's 85 failed mutants, 80 are also red with nothing
changed. All of the prototype's false alarms are in `chi`, `h3` and `werkzeug`,
which are red in its sandbox with nothing changed.

The prototype, the harness and the analysis are frozen at the commit that adds this
paragraph. No gate had run on a held-out change before it. After it, only faults in
the measuring code may be fixed, each recorded here with what it changed.

**Fault found after the first held-out run (2026-12-25).** The five held-out
repositories, and no tuning one, had been cloned without old file contents. DevMap
refuses to read a change in such a clone when git is older than 2.45, and says
`change_unreadable`. The harness did not look at that and took the empty answer for
"no affected test", on all 262 changes. Every held-out row that used DevMap's list was
wrong, so the whole held-out run, shipped gates and prototype, was set aside and
repeated.

That run had been scored and seen. It put the prototype at no miss and 39 of 100
false alarms, and the shipped gates at nothing useful. Only the harness changed after
it: the clones are made ordinary, and a change DevMap did not read stops the run. The
frozen prototype, the rules and the changes are the same, and the replay binary is
the same file. Every empty list on the tuning repositories was asked for again and is
DevMap's real answer.

The fault also shows how the shipped gate behaves when DevMap cannot read a change:
the auto-fix check called the fix verified on 123 of 123 broken mutants with no test
run, and its result does not mention it. The review's own test check does say
`not_run`, and its DevMap report is marked incomplete.
