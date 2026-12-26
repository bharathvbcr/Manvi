# Study: do the gates go red on broken code? (`MANVI_EXP_AFFECTED_TESTS_GATE`)

- **Study ID**: `affected-tests-gate`
- **Repository**: `Manvi`
- **Flag**: `MANVI_EXP_AFFECTED_TESTS_GATE` (environment variable, reserved for the one prototype the protocol allows)
- **Code references**: `bench/affected_tests_gate/`, `manvi/serve/pr_review_verify.go`, `manvi/serve/pr_review.go`, `manvi/serve/pr_review_tests_gate_exp.go` and `pr_review_tests_gate_plan_exp.go` (prototype), `manvi/sandbox/policy.go`, DevCouncil `backend/go_orchestrator/cmd/dctestselect`
- **Status**: `iterate`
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

Held-out run of 2026-12-25: `mdbook`, `snapbox`, `hyperfine`, `jinja`, `echo`; 123
broken mutants, 39 broken reverts and 100 harmless changes, each with a verdict from
every gate that covers it. Produced by `analyze.py --split held_out`, and recounted
from the raw rows by a second script that shares no code with it.

- *Not void.* All 164 changes that failed a test at first failed one again. Counted by
  test, as the rule was first worded, 70 of 4,242 failures (1.7%) did not repeat, all
  in `echo`. The count per change was chosen after `echo`'s truth run and before any
  gate result; neither count voids the study.
- *Left out.* Of 275 generated breaks, 113 are not usable: 92 fail no test, 19 do not
  build, 1 times out and 1 gave a partial result. `snapbox` has 13 usable mutants and
  no usable revert, so the reverts cover four repositories.

| Gate | Mutants passed (missed) | Reverts passed | Harmless failed (false alarm) | Undecided: broken / harmless | Test files run on mutants | Median seconds on mutants |
|---|---|---|---|---|---|---|
| `package` (baseline) | 0 of 123 | 0 of 39 | 0 of 100 | 0 / 0 | 93% | 2.5 |
| `dctestselect` (Go, Rust) | 0 of 95 | 0 of 26 | 0 of 80 | 0 / 0 | 99.5% | 2.8 |
| `manvi-tests`, open | 4 of 123 | 3 of 39 | 0 of 100 | 14 / 76 | 64% | 1.8 |
| `manvi-tests`, sandboxed | 2 of 123 | 2 of 39 | 30 of 100 | 14 / 65 | 64% | 0.03 |
| `manvi-fix`, open | 14 of 123 | 5 of 39 | 0 of 100 | 6 / 11 | 64% | |
| `manvi-fix`, sandboxed, if a host opts in | 10 of 123 | 3 of 39 | 35 of 100 | 6 / 0 | 64% | |
| `manvi-fix`, as `manvi serve` runs it | 10 of 123 | 3 of 39 | 0 of 100 | 147 / 35 | 0% | |
| `manvi-fix-default` | 123 of 123 | 35 of 39 | 0 of 100 | 2 / 0 | 0% | |
| `dcverify` (runs no tests) | 123 of 123 | 39 of 39 | 0 of 100 | 0 / 0 | | |
| prototype, tests (sandboxed) | 2 of 123 | 2 of 39 | 39 of 100 | 0 / 0 | 87% | 20.3 |
| prototype, fix (sandboxed) | 0 of 123 | 0 of 39 | 39 of 100 | 2 / 0 | 93% | |

- **Neither seconds nor verdicts compare between open and sandboxed rows.** `package`
  was only run open, with a warm build directory. In the sandbox it would meet the
  same obstacles as the others. The prototype builds from nothing every time.
- `package` is the whole suite on 96 of the 123 mutants and 33 of the 39 reverts, and
  the whole suite fails on every broken change by construction. Its zero misses are
  evidence on the other 27 mutants and 6 reverts, nearly all in `mdbook`.
- 65 of the 89 harmless changes that open `manvi-fix` passed, and all 65 that the
  sandboxed and the served one passed, had an empty list and ran no test.
- The shipped sandboxed gates take 0.03 seconds because most commands die before a test starts.

**The pre-stated rules.**

| Gate | Usable | H1, misses at most 5% | H2, false alarms at most 2% | H3, `package` is no substitute |
|---|---|---|---|---|
| `dctestselect` | yes | unresolved (0.0%, up to 6.4%) | unresolved (0.0%, up to 5.8%) | **refuted** |
| `manvi-tests`, sandboxed | **no** | unresolved (1.6%, up to 5.04%) | **refuted** (30%) | not claimed |
| `manvi-tests`, open | **no** | unresolved (3.3%, 0.0 to 7.3%) | unresolved (0.0%, up to 4.7%) | not claimed |
| `manvi-fix`, sandboxed | yes | **refuted** (8.1%, 3.3 to 14.0%) | **refuted** (35%) | stands, see below |
| `manvi-fix`, open | yes | **refuted** (11.4%, 5.1 to 18.8%) | unresolved (0.0%, up to 4.7%) | stands, see below |
| `manvi-fix`, as served | **no** | **refuted** (8.1%, 3.3 to 14.0%) | unresolved (0.0%, up to 4.7%) | |
| prototype, tests | yes | unresolved (1.6%, up to 5.04%) | **refuted** (39%) | stands, see below |
| prototype, fix | yes | unresolved (0.0%, up to 5.1%) | **refuted** (39%) | stands, see below |

Sandboxed `manvi-fix` fails more than half the harmless changes in `jinja` (16 of 20),
and so does sandboxed `manvi-tests` (11 of 20); both prototype arms do in `echo` (19)
and `mdbook` (20). By the no-credit rule, applied per repository, their reds count for
nothing there.

The H1 refutation of sandboxed and served `manvi-fix` rests on `mdbook`: without it
they miss 4 of 97 (4.1%). Open `manvi-fix` stays refuted whichever repository is left out.

No gate is shown to meet H1 or H2. "Unresolved" at zero events means that this many
source files cannot rule out a rate above the limit.

H3 "stands" only by its letter: `package` runs more of the test files. It is not a
point in favour of any gate. Open, where the comparison is fair, `package` missed
nothing and DevMap's list missed some, for a median of 1.8 seconds against 2.5. The
prototype's fix arm saves under one point of the test files.

**A red that says nothing.** Manvi's shipped sandboxed gates are mostly red whenever
they have a test to run, whatever the change is. The rerun on the unchanged tree finds
91 of the 110 mutants that sandboxed `manvi-tests` failed to be red there too. Of the
other 19, 13 are in `echo` and ran no test either: Go could not write its build cache,
which is warm for the unchanged tree and so hides this from the rerun. **A test caught 6 of
123 mutants, all in `jinja`.** Sandboxed `manvi-fix` caught no mutant, because all its 109
reds are red with nothing changed. The prototype caught 61 (tests) and 63 (fix) of 123;
its other 60 reds are of this kind, all in `echo` and `mdbook`.

**What each miss was.**

- *Sandboxed `manvi-fix`*: all 13 (10 mutants, 3 reverts) had an empty test list. No
  test ran, and the fix was called verified.
- *Open `manvi-fix`*: the same 13, plus 6 where the tests that ran did not reach the
  break. In one `mdbook` change a dependent crate held the failing test. In the other
  the right crate was tested, but alone it is built without its `search` feature, so
  neither the changed file nor its tests were compiled. The other 4 are in `jinja`.
- *The 4 in `jinja`* (2 mutants, 2 reverts, all in `filters.py`): DevMap's list was
  `tests/test_regression.py` alone, and it does not fail. They are also the
  prototype's only misses; its fix arm runs the whole suite and caught them.

**What each false alarm of the prototype was.** All 39 are also red with nothing
changed. The causes were found after scoring by running the prototype's own runner on
the unchanged trees, and removing them turned both suites green. This was a
diagnosis and is in no figure above.

- `echo`, 19 of 20: its TLS tests read a tracked certificate and key
  (`_fixture/certs/*.pem`), which the sandbox withholds as secrets. This is the limit
  recorded on `chi` before the freeze. The twentieth change only runs a package
  without such a test.
- `mdbook`, 20 of 20: two causes, each enough by itself. The prototype puts cargo's
  build directory outside the checkout, and three tests start `cargo` from inside it
  and expect to be under the workspace. And a git-ignored `book/` directory, left by an
  earlier run of the suite on this machine, is read-only in the sandbox, where a test
  wants to replace it. A fresh clone does not have the second.

**By repository**: mutants missed / harmless failed.

| Gate | `mdbook` (26 / 20) | `snapbox` (13 / 20) | `hyperfine` (22 / 20) | `jinja` (28 / 20) | `echo` (34 / 20) |
|---|---|---|---|---|---|
| `package` | 0 / 0 | 0 / 0 | 0 / 0 | 0 / 0 | 0 / 0 |
| `dctestselect` | 0 / 0 | 0 / 0 | 0 / 0 | | 0 / 0 |
| `manvi-tests`, open | 2 / 0 | 0 / 0 | 0 / 0 | 2 / 0 | 0 / 0 |
| `manvi-tests`, sandboxed | 0 / 5 | 0 / 8 | 0 / 6 | 2 / 11 | 0 / 0 |
| `manvi-fix`, open | 8 / 0 | 1 / 0 | 3 / 0 | 2 / 0 | 0 / 0 |
| `manvi-fix`, sandboxed | 6 / 5 | 1 / 8 | 3 / 6 | 0 / 16 | 0 / 0 |
| `manvi-fix`, as served | 6 / 0 | 1 / 0 | 3 / 0 | 0 / 0 | 0 / 0 |
| prototype, tests | 0 / 20 | 0 / 0 | 0 / 0 | 2 / 0 | 0 / 19 |
| prototype, fix | 0 / 20 | 0 / 0 | 0 / 0 | 0 / 0 | 0 / 19 |

With one repository left out, lowest to highest:

| Gate | Mutants missed | Reverts missed | Harmless failed |
|---|---|---|---|
| `package`, `dctestselect` | 0% | 0% | 0% |
| `manvi-tests`, open | 2.1 to 4.5% | 3.8 to 12.0% | 0% |
| `manvi-tests`, sandboxed | 0.0 to 2.2% | 0.0 to 8.0% | 23.8 to 37.5% |
| `manvi-fix`, open | 6.2 to 15.7% | 6.2 to 20.0% | 0% |
| `manvi-fix`, sandboxed | 4.1 to 11.2% | 0.0 to 12.0% | 23.8 to 43.8% |
| `manvi-fix`, as served | 4.1 to 11.2% | 0.0 to 12.0% | 0% |
| prototype, tests | 0.0 to 2.2% | 0.0 to 8.0% | 23.8 to 48.8% |
| prototype, fix | 0% | 0% | 23.8 to 48.8% |

The three repositories where the prototype's fix arm works were not picked in advance.
Their clean result is a reason to go on and not evidence of 0%.

**`dctestselect`** sent 120 of 121 broken and 60 of 80 harmless changes to the full
suite. It misses nothing because it narrows almost nothing.

**Exploratory: `flagged_open`**, the selection rule adopted for Rust in DevCouncil's
`test-selection` study. On the three held-out Rust repositories it missed 0 of 61
mutants, where the shipped list missed or left undecided 12. In `snapbox` its command
is red with nothing changed on 19 of 20 harmless changes, because it adds
`examples/demo_trycmd`, a crate outside the workspace that cannot be built at the
pinned commit. Every `snapbox` mutant failed another command too. Whoever graduates that
rule should decide what it does with crates outside the workspace.

## Decision

**`iterate`.** The prototype is not adopted and stays off by default. It meets three of
the four pre-stated conditions in both arms, and fails the fourth by a wide margin: 39
false alarms in 100 harmless changes against a limit of 2.

The rules do not say when to iterate and when to drop. This is a judgement, for these
reasons:

- It does part of what it was built for. By tests that ran and were green without the
  change, its fix arm caught 63 of 123 mutants and 17 of 39 reverts, where the shipped
  sandboxed check caught none. (Both also refuse 2 reverts for a broken call, before any
  test.) It verified none of the 162, where the shipped one verified 13 without running
  a test.
- In `echo` and `mdbook` it is as blind as the shipped gate. The causes there are known,
  and none is about which tests to run.

The study does not support DevMap's list as the only choice of tests in this gate. Open
and on the same changes, it missed mutants that the changed package and its dependents
caught, and the prototype's only misses came from the one place where it still trusted
the list, Python in the tests arm. The evidence is thin, though: `package` was narrower
than the whole suite on 27 mutants only.

A next round is a new study with repositories that have not been seen, because these
five are now known. It should start from three changes:

1. Run the planned commands on the unchanged tree as well when they fail, and report
   `not_run` with the reason if they fail there too. All 39 false alarms would have
   become undecided, and so would about half of the broken changes (81 of 162 in the
   tests arm, 80 in the fix arm). That is honest, but far over the 20% limit, so it does
   not replace the next two.
2. Put the build directory inside the private copy, and make ignored files writable
   in it or leave them out.
3. Decide how tracked `*.pem` and `*.key` fixtures are treated. **This is a security
   decision for the owner.** Showing them weakens a mask that exists to protect keys;
   not showing them leaves every project with a TLS test undecided. `chi` and `echo`
   are two of the three Go repositories in this study.

## Owning-loop handover spec

Nothing graduates. The prototype and its flag stay as they are for the next round.

Five faults of the shipped code were measured here and do not depend on the
prototype. They are for `manvi-verify` to fix under its own review:

1. **A fix is verified when no test ran.** `verifyAutoFixWorktreeWithDevmap` with
   affected tests requested accepts an empty list. Acceptance: an empty list, or a
   DevMap answer that did not read the change, gives `not_run` and
   `Verified: false`, and the result says why. A test must fail without the change.
2. **The sandboxed runner cannot build Go or Rust.** The checkout and the build caches
   are read-only, and a `cargo` that links to `rustup` runs as `rustup`. Acceptance:
   a one-test Go module and a one-test Rust crate are `passed`, and `failed` when
   their test is broken, also when the edit is newer than any build cache.
   Until then a build that could not start should be `not_run` and not `failed`. Any wider write access needs the security review listed under
   "Prototype".
3. **A sandboxed auto-fix test never sees the fix.** Manvi creates the fix's worktree under
   the temporary directory, and bubblewrap puts an empty `/tmp` over it. All 55
   `jinja` and 46 `echo` commands of that check that failed say that the test file or
   `go.mod` does not exist. The Rust ones stop earlier, at fault 2. Acceptance: through
   `verifyAutoFixWorktreeWithDevmap`, with the default runner and a worktree created as
   production creates it, a one-test Python, Go and Rust project is verified, and is
   refused when its test is broken.
4. **The reason for a failure is cut off.** Only the first 4,096 bytes of a command's
   output are kept (`maxPRVerifyOutputExcerpt`), the reviewer's prompt keeps the first
   1,024 of those, and the auto-fix result says only `exited with status N`. Through the
   prototype, which shares the limit, `mdbook` shows a list of crates being compiled
   and never the failing test. Acceptance: the last lines of a failed command appear in
   all three places.
5. **`manvi serve` cannot test an auto-fix.** It is the only shipped caller that can
   auto-fix, and it never opts in to running commands (`manvi review --affected-tests`
   runs tests and never auto-fixes). With affected tests requested it is undecided on
   almost every fix that has a test list, and verifies those that have none. Once fault 1
   is fixed it can verify no such fix. Acceptance: it refuses the combination up
   front, or reports the fix as not verified and says why. Opting in by default would run
   pull-request code and is a security decision for the owner.

Two smaller points for whoever plans the commands: `cargo test -p X` alone can leave
out code behind a feature that a dependent turns on, and a Python suite that writes
into the checkout is red in the read-only sandbox (all 11 false alarms of sandboxed
`manvi-tests` in `jinja`).

For DevCouncil: `dctestselect` sends most changes to the full suite, so its selection
saves very little on these repositories.

## Prototype

Designed on the tuning repositories and committed before any gate ran on a
held-out change. It is off unless `MANVI_EXP_AFFECTED_TESTS_GATE=1`.

*Changed after the measurements*, to meet the repository's startup budget, and not
replayed: the patterns are compiled on first use, and a small matcher replaces
`go/build` for deciding which Go files belong to the host's build. A test holds the
matcher to `go/build`'s answer on every Go file of the standard library and of this
module, except files that need a tool tag such as `goexperiment.x`, which it leaves
out. The numbers above are the frozen build's.

*Also changed after the measurements*, to fit the binary's size ceiling: Go imports are
read with `go/scanner` instead of `go/parser`. A test holds the reader to `go/parser`'s
answer on every Go file of the standard library and of this module, and on every
one-byte change to a sample header.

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
- With the flag on, required checks that the operator configured run through the same
  runner, on the same private copy. (Added with the results; the code is unchanged.)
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
