#!/usr/bin/env bash
# One gate for both planes. Every phase in the strategy ends in a command that
# can fail; this is that command.
#
#   ./verify.sh                 format check, vet/clippy, lint, vulnerabilities, tests, coverage
#   ./verify.sh --fix           rewrite formatting in place first
#   ./verify.sh --race          the Go suite again under the race detector
#   ./verify.sh --fuzz          every declared fuzz target actually executed
#   ./verify.sh --leg NAME      only the steps of one leg (see LEGS below)
#   ./verify.sh --list-legs     the legs, one per line
#
# --fix, --race and --fuzz are opt-in and take one flag at a time; run the
# script twice to get more than one. They are separate from the default run for
# opposite reasons: --race needs cgo, and --fuzz spends a budget per target
# rather than answering a fixed question. --leg combines with any one of them.
#
# Legs. The default run is every leg, in file order, in one process: that is what
# a developer runs and it is unchanged. CI runs one leg per job so the legs run
# in parallel (.github/workflows/verify.yml). Each region of steps below is
# wrapped in `if leg_runs <name>; then … fi # end leg <name>`, and
# scripts/verify-lib.test.mjs fails when a step sits outside every region, when
# a leg has no step, or when the workflow's matrix and this list disagree — so a
# step cannot be dropped by the split without a test going red. A leg that
# executes no step fails rather than passing as an empty run.
#
#   go-test   the Go suite with coverage, the skip report and the cross-boundary counts
#   rust      the Rust workspace and everything that drives its binaries
#   checks    format, vet, lint, vulnerabilities and nil analysis, the native
#             broker, and the release, docs, wire and TUI contracts
#   bench     the benchmark instrument's suites and the Python lint
ALL_LEGS="go-test rust checks bench"
set -euo pipefail

cd "$(dirname "$0")"
FIX=0
RACE=0
FUZZ=0
LEG=""
MODE_FLAGS=0

usage() {
  printf 'usage: %s [--leg NAME] [--fix|--race|--fuzz] | --list-legs\n' "$0" >&2
  printf '  legs: %s\n' "$ALL_LEGS" >&2
  exit 2
}

while (( $# > 0 )); do
  case "$1" in
    --fix)  FIX=1;  MODE_FLAGS=$(( MODE_FLAGS + 1 )) ;;
    --race) RACE=1; MODE_FLAGS=$(( MODE_FLAGS + 1 )) ;;
    --fuzz) FUZZ=1; MODE_FLAGS=$(( MODE_FLAGS + 1 )) ;;
    --leg)
      shift
      [[ -n "${1:-}" ]] || usage
      LEG="$1" ;;
    --list-legs)
      # Word splitting is the point: ALL_LEGS is a space-separated list.
      # shellcheck disable=SC2086
      printf '%s\n' $ALL_LEGS
      exit 0 ;;
    *) usage ;;
  esac
  shift
done
(( MODE_FLAGS <= 1 )) || usage
# An unknown leg is refused, never run as an empty selection: a typo that
# selected nothing would otherwise be a gate that passed by running nothing.
if [[ -n "$LEG" && " $ALL_LEGS " != *" $LEG "* ]]; then
  printf 'unknown leg: %s\n' "$LEG" >&2
  usage
fi
# An option that its leg does not run would be accepted and do nothing, which is
# the failure this script exists to refuse. --race is a step of go-test; --fuzz
# is a step of checks.
if (( RACE )) && [[ -n "$LEG" && "$LEG" != go-test ]]; then
  printf -- '--race is a step of the go-test leg, not of %s\n' "$LEG" >&2
  usage
fi
if (( FUZZ )) && [[ -n "$LEG" && "$LEG" != checks ]]; then
  printf -- '--fuzz is a step of the checks leg, not of %s\n' "$LEG" >&2
  usage
fi

# leg_runs <name>: whether the selected leg includes this region. No selection
# is every leg.
leg_runs() { [[ -z "$LEG" || "$LEG" == "$1" ]]; }

# count_files reports how many files a directory holds, and zero for a directory
# that is not there.
#
# It is a function rather than the `find … | wc -l` it replaces because that
# pipeline killed this script. Most fuzz targets have no committed seed corpus,
# so the directory does not exist, so `find` exits 1 — and under `pipefail`
# that is the pipeline's status, and under `set -e` a failing assignment ends
# the run. The sweep died after its first target, silently, four times, and the
# log simply stopped: no error, no verdict, nothing to distinguish it from a
# machine under load. The check added to stop this gate reporting a stall as a
# defect was itself a stall reported as nothing at all.
count_files() {
  local dir="$1" n
  if [[ ! -d "$dir" ]]; then
    printf '0'
    return 0
  fi
  # `|| true` inside the group, and an explicit `return 0`, because find also
  # exits non-zero on a directory it could only partly read. The count is a
  # diagnostic; it may be approximate. What it may not be is fatal — this
  # helper exists because the version that could fail took the whole gate down
  # without a word.
  n=$( { find "$dir" -type f 2>/dev/null || true; } | wc -l | tr -d ' ' )
  printf '%s' "${n:-0}"
  return 0
}

# VERDICT_REACHED is set only by the final PASS. Until then, any exit — a failed
# command under `set -e`, a signal, an unset variable — is an exit before this
# script decided anything, and the trap below says so.
#
# This exists because that is exactly what happened and nobody could see it. A
# gate that stops early must not be indistinguishable from a gate that finished:
# it is the same invariant every check in this file asserts about the harness,
# and it was the one thing the file did not assert about itself.
VERDICT_REACHED=0

# The Go suite's coverage profile. It is written by the `go test ./...` run
# below rather than by a second run of its own: the coverage flags are part of
# the test cache key, so they have to be on every invocation that wants to stay
# a cache hit, and a coverage step that re-ran the tree would double the gate's
# runtime to measure something the first run already knew.
#
# `-coverpkg=./...` rather than the default, and the difference is not a
# rounding one. By default `go test` credits a package only for the lines its
# *own* tests execute, so `llm/replay` — the offline replay provider that eight
# other packages drive their loop tests through — measures 0.0%, and a gate
# reading that number would report the tree's most-used test vehicle as dead
# code. Instrumenting every package into every test binary answers the question
# this step actually asks: how much of the tree does the suite reach, from
# wherever it is reached. It costs one build of the tree, not one test run.
GO_COVER_PROFILE="$(mktemp -t manvi-cover.XXXXXX)"
# The same run's event stream. The skip report and the cross-boundary counts
# below read it rather than running the suite again.
GO_TEST_JSON="$(mktemp -t manvi-gotest.XXXXXX)"

# The floor the measured number must clear. It is 78 because the suite measured
# 81.7% when this gate was written; the gap is churn headroom, not aspiration.
# Raise it when the real number moves up and stays there. What this must never
# become is a number nobody measured — a floor set above the truth turns every
# run red, and one set at zero makes an unmeasured suite indistinguishable from
# a covered one, which is the failure this whole file exists to prevent.
GO_COVER_FLOOR=78

# Per-step wall time, opt-in. When MANVI_STEP_TIMES names a file, each step
# appends "<seconds><TAB><name>" to it as the next step (or the exit) closes it.
# It is a side file and not a log line on purpose: check-verify-log.sh, the
# verdict summary and the node tests all read verify.log, and a new line in it
# is a change to every one of them. CI sets it so the job summary can say which
# steps the minutes went to; without it this is a no-op. A failed append never
# fails the gate — timing is a diagnostic, not a check.
STEP_NAME=""
STEP_START=0
# How many steps this invocation entered. The verdict prints it with the leg, and
# a selected leg that entered none fails: a region wrapper that stopped matching
# its leg would otherwise leave a job that ran nothing and said PASS.
STEPS_RUN=0
step_mark() {
  if [[ -n "${MANVI_STEP_TIMES:-}" && -n "$STEP_NAME" ]]; then
    { printf '%d\t%s\n' "$(( SECONDS - STEP_START ))" "$STEP_NAME" >>"$MANVI_STEP_TIMES"; } 2>/dev/null || true
  fi
  STEP_START=$SECONDS
}

on_exit() {
  local code=$?
  step_mark
  STEP_NAME=""
  # Guarded rather than `rm -f "${VAR:-}"`. An empty argument is an error to
  # rm on some platforms even under -f, and a trap that fails partway through
  # never reaches the verdict below — which is the one message this trap exists
  # to print.
  if [[ -n "${GO_COVER_PROFILE:-}" ]]; then
    rm -f "$GO_COVER_PROFILE"
  fi
  if [[ -n "${GO_TEST_JSON:-}" ]]; then
    # Opt-in, for the same reason as MANVI_STEP_TIMES: CI keeps the event stream
    # so scripts/go-test-report.mjs can say which tests were slow. It is copied
    # before the removal below and a failed copy never fails the gate.
    if [[ -n "${MANVI_GO_TEST_JSON_OUT:-}" && -s "$GO_TEST_JSON" ]]; then
      cp "$GO_TEST_JSON" "$MANVI_GO_TEST_JSON_OUT" 2>/dev/null || true
    fi
    rm -f "$GO_TEST_JSON"
  fi
  if (( VERDICT_REACHED == 0 )); then
    printf '\n\033[31mINCOMPLETE\033[0m verify.sh exited (status %d) before reaching a verdict.\n' "$code" >&2
    printf '           Nothing above is a pass: the gates that did not run are not gates that passed.\n' >&2
    # An exit before the verdict is never a success, whatever status the shell
    # handed the trap: an arithmetic `set -u` abort under macOS's /bin/bash 3.2
    # reaches here with $? of 0. A status that is already non-zero is kept.
    if (( code == 0 )); then
      code=1
    fi
  fi
  # `exit`, not `return`: the status of a script is what it had when the trap
  # began unless the trap exits, so a `return` from here changed nothing.
  exit "$code"
}
trap on_exit EXIT

# The --fuzz budget, which is per target and adaptive.
#
# A flat budget buys wildly different coverage per target, because the targets
# are not alike. Measured on one 30s-each run: the pure-function targets reached
# 13.6M inputs while FuzzShellDifferentialOracle reached 29,142 and the three
# that drive a real child process reached 40–55k. Those slow ones fork a shell
# or a binary per case, so they are three to four orders of magnitude behind —
# and they are the differential oracles, which is where most of the defects this
# gate has found actually came from. A budget calibrated on the fast targets
# starves exactly the ones worth running.
#
# So a target that clears MANVI_FUZZMIN inputs in its first round is done, and
# one that does not gets the rest of MANVI_FUZZMAX. Two invocations at most,
# because each one re-gathers baseline coverage over the whole corpus and
# looping in small rounds would spend the extra budget on that rather than on
# fuzzing. Nothing here is a list of which targets are slow: that would be a
# second source of truth about the targets, and it would be wrong the first time
# someone made a slow target fast.
FUZZTIME="${MANVI_FUZZTIME:-20s}"
FUZZMIN="${MANVI_FUZZMIN:-1000000}"
FUZZMAX="${MANVI_FUZZMAX:-120s}"

# Seconds, with an optional trailing s. Anything else is refused rather than
# silently passed to `go test`, which would take "2m" and make the arithmetic
# below quietly wrong about how much budget it had spent.
fuzz_seconds() {
  local raw="${1%s}"
  [[ "$raw" =~ ^[0-9]+$ ]] || fail "$2 must be a whole number of seconds (got '$1')"
  printf '%s' "$raw"
}

# Two configurations are certified, and they are not the same program.
#
# The Go plane is first built and tested with cgo off, because "no cgo" is a
# claim this repository makes in four source comments and in its own
# architecture diagram, and a claim no build asserts is a claim that stops being
# true quietly. The process boundary to Rust exists so that it can stay true: a
# store linked in-process would forfeit CGO_ENABLED=0, cross-compilation, and
# the single static binary in one step. Setting it here rather than on the
# individual builds means vet, the test suites and the binaries this gate
# builds are the cgo-off configuration unless a step says otherwise.
#
# Releases are the other one: scripts/release-build.sh links DevCouncil's Rust
# gusset engine in-process, with cgo on. A gate that analysed only the first
# configuration never looked at the files, the packages or the dependency
# graph that ship, so the dependency allowlist, the lint sets, govulncheck and
# nilaway also run under DevCouncil's gusset-engine/cgo-env.sh exports (see
# cgo_on below), the same environment the --race leg and the engine step use.
export CGO_ENABLED=0

fail() { printf '\n\033[31mFAIL\033[0m %s\n' "$1" >&2; exit 1; }
step() { step_mark; STEP_NAME="$1"; STEPS_RUN=$(( STEPS_RUN + 1 )); printf '\n\033[36m==>\033[0m %s\n' "$1"; }

# A gate that could not run must not be indistinguishable from a gate that ran
# and passed. The steps below need tools this repository cannot vendor, so a
# missing one is recorded here and reprinted next to the final verdict rather
# than scrolling past in the middle of a long run.
NOT_COVERED=""
notcovered() {
  NOT_COVERED="${NOT_COVERED}
    - $1"
  printf '\033[33m    NOT COVERED\033[0m: %s\n' "$1"
}
have() { command -v "$1" >/dev/null 2>&1; }

# shellcheck source=scripts/verify-lib.sh
source scripts/verify-lib.sh
# The debug binaries cargo builds in crates/, wherever CARGO_TARGET_DIR puts them.
RUST_DEBUG="$(crates_target_dir)/debug"
# shellcheck source=scripts/tool-versions.env
source scripts/tool-versions.env

# The shipped configuration's cgo environment. cgo-env.sh always runs the
# incremental build (building only when the archive was missing linked whatever
# an older checkout left) and keys Go's caches on the archive's hash, without
# which a rebuilt archive is not relinked and a cached "ok" is replayed against
# the old one. Computed once, by the first leg that needs it.
ENGINE_ENV_SCRIPT="../DevCouncil/rust/gusset-engine/cgo-env.sh"
ENGINE_EXPORTS=""
load_engine_env() {
  [[ -z "$ENGINE_EXPORTS" ]] || return 0
  [[ -x "$ENGINE_ENV_SCRIPT" ]] \
    || fail "DevCouncil gusset-engine/cgo-env.sh is missing at $ENGINE_ENV_SCRIPT; the DevCouncil pin predates it"
  ENGINE_EXPORTS="$("$ENGINE_ENV_SCRIPT" --export)" \
    || fail "DevCouncil gusset-engine staticlib, which exports devcouncil_gusset_init"
}

# cgo_on <command…> runs a command under the shipped configuration. A subshell,
# because the exports turn cgo on and everything after the leg is the cgo-off
# configuration this gate certifies first.
cgo_on() {
  load_engine_env
  ( eval "$ENGINE_EXPORTS" && "$@" )
}
in_manvi() { (cd manvi && "$@"); }

if leg_runs checks; then
step "Release — notes, assets and workflow"
if have node; then
  node --test scripts/check-release.test.mjs scripts/release-scripts.test.mjs scripts/generate-sidecar-manifest.test.mjs scripts/check-verify-gaps.test.mjs scripts/verify-lib.test.mjs scripts/verify-gates-cannot-run.test.mjs scripts/zadv-w24-verify-onexit.test.mjs scripts/go-test-report.test.mjs scripts/bench-gpu-workflow.test.mjs scripts/action-review-scrub.test.mjs scripts/ci-route.test.mjs || fail "release checks"
  if have python3; then
    python3 -m unittest scripts/test_host_plane_fault_harness.py || fail "host-plane fault harness unit tests"
  else
    notcovered "python3 is not installed — host-plane fault harness unit tests did not run"
  fi
  # No array: macOS /bin/bash is 3.2, and an empty "${arr[@]}" under set -u
  # is an unbound variable that fails the gate before it checks anything.
  if [[ -n "${GITHUB_ACTIONS:-}${MANVI_REQUIRE_MODULE_PINS:-}" ]]; then
    gate_release_check --require-pins || fail "release checks"
  else
    gate_release_check || fail "release checks"
  fi
else
  notcovered "node not on PATH — release notes and workflow were not checked"
fi

step "Go — format"
if (( FIX )); then
  gofmt -w manvi
else
  unformatted="$(gofmt -l manvi)"
  [[ -z "$unformatted" ]] || fail "gofmt: $unformatted (run ./verify.sh --fix)"
fi

step "Go — vet"
(cd manvi && go vet ./...) || fail "go vet"
# Vet compiles every test file, so this is also the check that a Unix-only call
# (Setpgid, syscall.Kill, a Stat_t field) has not slipped into a test the
# windows-latest job in verify.yml has to build. Cross-vetting costs seconds and
# needs no Windows machine; running the tests there is that job's work.
(cd manvi && GOOS=windows go vet ./...) || fail "go vet for GOOS=windows"

# Tests that drive a real binary across the Go/Rust boundary fail rather than
# skip when the toolchain is missing, unless an operator opts out explicitly.
# This gate exists because they did once skip: the store package located the
# Rust workspace with a hand-counted relative path, the path was wrong by one
# level, and `go test ./...` printed "ok" for a package that executed nothing.
fi # end leg checks

if leg_runs go-test; then
step "Go — test"
# MANVI_TEST_ALLOW_SKIP is the opt-in's name from before testsupport moved to
# DevCouncil. It no longer opts anything in — testsupport fails a test that
# finds it set — but it is refused here too, by name, so a stale config hears
# about it before a long run rather than from the middle of one.
for allow_skip in DEVCOUNCIL_TEST_ALLOW_SKIP MANVI_TEST_ALLOW_SKIP; do
  if [[ -n "${!allow_skip:-}" ]]; then
    fail "$allow_skip is set; this gate will not certify a run that is permitted to skip seams"
  fi
done
# One run, as a JSON event stream: its exit status is the verdict, and the skip
# report and cross-boundary counts below read the same execution. The suite used
# to run a second time for the skip report, a cache hit its comment claimed and
# the coverage flags it did not match.
# -timeout bounds each package's test binary. Go's default is 10 minutes, and
# on macos-latest ./devcouncil ran 515 s of tests in a passing run and was cut
# off at 598 s in a failing one (runs 44607379939 and 44604378113, 2026-11-19),
# against 189 s on ubuntu-latest: most of its tests run 3 to 10 times slower
# there, none of them alone near the bound. 20 minutes is the bound the Windows
# job already gives each package; a test that hangs is still cut off, by name.
gate_go_test_json manvi "$GO_TEST_JSON" -timeout 20m -coverpkg=./... -coverprofile="$GO_COVER_PROFILE" -covermode=set ./... \
  || fail "go test"

# hosttelemetry/ is a Go module of its own, so ./... from manvi/ never reaches
# it: manvi builds the proxy's copy of the commit manvi/go.mod pins, and
# check-release.mjs holds this tree byte-identical to that commit. Its tests
# run here, with the race detector (it needs cgo, and the module has no cgo of
# its own), and it is vetted for every OS it has a sampler for plus Windows,
# where it has none.
step "Go — hosttelemetry module"
(cd hosttelemetry && go vet ./...) || fail "go vet in hosttelemetry"
for goos in darwin linux windows; do
  (cd hosttelemetry && GOOS="$goos" go vet ./...) || fail "go vet for GOOS=$goos in hosttelemetry"
done
(cd hosttelemetry && CGO_ENABLED=1 go test -race -count=1 ./...) || fail "go test -race in hosttelemetry"
printf '    covered: hosttelemetry vet (host, darwin, linux, windows) and its tests under the race detector\n'

# A package whose tests all skip still prints "ok". Count what actually ran in
# the packages that cross the process boundary, so a silent skip cannot pass.
# The race detector needs cgo, which the default gate deliberately turns off:
# CGO_ENABLED=0 is a claim this repository makes, so the default run has to be
# the shipped configuration. That left `go test -race ./...` — the first thing a
# reviewer of a concurrency-heavy Go project runs — outside every gate, and it
# was not clean: TestConcurrentQueriesDoNotInterfere wedged a full run for ten
# minutes and failed 2 of 5 isolated runs, because forking a shell two dozen
# times over does not survive the race runtime on macOS. Opt-in, but gated.
#
# -p 1 is load-bearing, not tidiness. Package binaries otherwise run one per
# CPU (18 here), each carrying the race runtime and several of them forking
# shells and stub servers. That saturation is the same failure the paragraph
# above describes, scaled up: a tree-wide parallel run wedged for 90 minutes on
# a test that takes 0.99s, while its own package run clean in 78s and the whole
# tree serialised finishes in 4.4 minutes. The detector is measuring the
# machine at that point, not the code, and a gate that reports the machine is
# not a gate. Serialised is well inside the timeout below; if that stops being
# true, raise -p before raising the timeout, because the timeout only buys a
# longer wait for the same answer.
if (( RACE )); then
  step "Go — race detector"
  # cgo on links gussetcheck against the umbrella archive, so the race leg
  # needs the same captured cgo environment as the engine step below. It ran
  # with bare CGO_ENABLED=1 and failed every scheduled run: cannot find
  # -lgusset, for cmd/manvi, gussetcheck and serve.
  cgo_on in_manvi go test -race -count=1 -p 1 -timeout 900s ./... || fail "go test -race"
  printf '    covered: every package under the race detector, with cgo on\n'
fi

# A skipped test is coverage that silently is not there, and nothing in this
# gate could see one. `go test ./...` prints ok whether a package ran its tests
# or skipped every one of them, and the count below covers two packages out of
# forty. DEVCOUNCIL_TEST_ALLOW_SKIP is refused above precisely because a skip must
# not be able to hide — but that only closes the skips this repository's own
# helper produces, not a bare t.Skip anywhere else.
#
# This names them instead of failing on them. Two are legitimate today: the
# frame-sanitisation test skips the fields that action does not draw, and says
# so, with the structural half of the claim asserted by reflection over every
# field of the type in package ui. A rule that failed here would be wrong about
# those; a rule that says nothing was how they stayed invisible. Naming is the
# honest middle, and a skip that appears without a reason a reader accepts is
# then visible in the diff of this gate's own output.
#
# This reads the events of the run above rather than running the suite again.
step "Go — coverage that did not run"
# No test events at all is its own answer, not "nothing skipped": a parser handed
# none of them finds no skips and would report the clean one.
cross_pkgs=(devcouncil serve)
cross_suffixes=()
for pkg in "${cross_pkgs[@]}"; do cross_suffixes+=("/manvi/$pkg"); done
go_report="$(gate_go_json_report "$GO_TEST_JSON" "${cross_suffixes[@]}")" \
  || fail "the Go test event stream could not be read"
skip_observed="$(awk '$1 == "observed" { print $2 }' <<<"$go_report")"
skip_names="$(awk '$1 == "skip" { print $2 }' <<<"$go_report")"
if [[ -z "$skip_observed" ]] || (( skip_observed == 0 )); then
  notcovered 'the instrumented run produced no test results, so whether anything skipped is unknown'
elif [[ -z "$skip_names" ]]; then
  printf '    covered: %s test results seen, none skipped; every case the suite declares was executed\n' "$skip_observed"
else
  # Through notcovered, with the names in the message, so the verdict lists
  # them; printed mid-log only, they scrolled past a PASS.
  notcovered "$(printf '%s of %s test(s) skipped, so their assertions did not run: %s' \
    "$(wc -l <<<"$skip_names" | tr -d ' ')" "$skip_observed" "$(paste -sd ',' - <<<"$skip_names" | sed 's/,/, /g')")"
fi

step "Go — cross-boundary coverage"
# ./dc/store left this module when the client moved into DevCouncil. The
# harness-side callers that still drive the real dcstore binary are
# ./devcouncil and ./serve. A missing directory counted as zero tests and
# failed the gate after the migration, which is a path that no longer
# exists rather than a boundary that was not exercised.
for pkg in "${cross_pkgs[@]}"; do
  ran="$(awk -v s="/manvi/$pkg" '$1 == "ran" && $2 == s { print $3 }' <<<"$go_report")"
  [[ -n "$ran" ]] && (( ran >= 5 )) || fail "./$pkg ran only ${ran:-0} tests; the process boundary is not being exercised"
  printf '    ./%s: %s tests against the real binaries\n' "$pkg" "$ran"
done

# Two steps above count tests that ran and tests that skipped. Neither answers
# how much of the tree those tests actually execute, and until this step the
# only available answer was the number of test files — a measure of how much
# was written, not of how much is reached. A package can carry a dozen test
# files and leave every error path in it untouched.
#
# The floor is deliberately a floor and not a ratchet against the last run.
# A ratchet fails the build for a refactor that deletes covered code, which
# teaches people to delete tests instead.
#
# What must not happen is the third outcome: a profile that is missing, empty,
# or unparseable being read as a pass. An empty file is the dangerous one —
# `go tool cover -func` prints `total: 0.0%` for it and exits 0, so the
# emptiness arrives looking exactly like a measurement of a tree with no tests.
# It is caught before the tool sees it. An unparseable one exits 2 and is
# caught by the status; a parseable one with no total line yields an empty
# string and is caught by the emptiness test. An unmeasured suite is not a
# covered one, and none of the three may reach the floor comparison.
step "Go — statement coverage"
if [[ ! -s "$GO_COVER_PROFILE" ]]; then
  fail "the test run left no coverage profile at $GO_COVER_PROFILE, so the suite's reach is unmeasured"
fi
cover_func="$( (cd manvi && go tool cover -func="$GO_COVER_PROFILE") 2>&1 )" \
  || fail "go tool cover could not read the profile, so the suite's reach is unmeasured: $cover_func"
cover_total="$(awk '$1 == "total:" { gsub(/%/, "", $NF); print $NF }' <<<"$cover_func")"
[[ -n "$cover_total" ]] \
  || fail "the coverage profile carried no total line, so the suite's reach is unmeasured"
awk -v got="$cover_total" -v floor="$GO_COVER_FLOOR" 'BEGIN { exit !(got + 0 >= floor + 0) }' \
  || fail "Go statement coverage is ${cover_total}%, below the ${GO_COVER_FLOOR}% floor"
# The weakest package is named rather than merely averaged into the total,
# because the aggregate is the number that gets quoted and an aggregate clears
# its floor with a package well under it. Naming it costs one line and makes
# the next person's decision about where to write a test an informed one.
cover_worst="$(awk 'NF == 3 {
    split($1, f, ":"); pkg = f[1]; sub(/\/[^\/]*$/, "", pkg)
    gsub(/%/, "", $3); n[pkg]++; total[pkg] += $3
  }
  END { for (k in n) printf "%.1f %s\n", total[k] / n[k], k }' <<<"$cover_func" | sort -n | head -1)"
printf '    covered: %s%% of statements across the tree (floor %s%%); weakest package %s\n' \
  "$cover_total" "$GO_COVER_FLOOR" "${cover_worst:-unknown}"

# The Go plane's third-party dependencies are an allowlist. A package outside
# it is a build failure rather than a thing somebody notices in a diff.
#
# memguard seals credentials at rest and brings memcall, x/crypto and x/sys.
# samber/mo gives absence one spelling at the local provider's credential seam.
# The ruleguard DSL is lint-only — excluded from every build by its tag, which
# is why it must NOT appear below: if it ever does, the tag has stopped working
# and a lint dependency has entered a shipped binary.
# DevCouncil's go_orchestrator is the component module this harness imports.
# It arrives through the replace in manvi/go.mod, not through a proxy. gusset
# is cgo: it is not part of the CGO_ENABLED=0 build and must not appear in that
# graph (if it does, a cgo file was compiled into the cgo-off configuration),
# but it is exactly what releases link, so the second allowlist below names it
# and is checked against the cgo graph under the shipped environment.
#
# valyala/fastjson was measured for this list and refused. On the streaming path
# it saves ~900ns per chunk against a ~16ms gap between tokens. On the code
# graph — the one document big enough to matter — it looked 3x faster until the
# benchmark was corrected to allocate a fresh Parser per call, which is what a
# once-at-startup decode actually does: 8.3x the memory, and slower than
# encoding/json once the parser was made to refuse everything the struct decoder
# refused. The first measurement was not wrong, it was measuring the wrong
# condition.
step "Go — host-plane black-box fault harness"
if ! have python3; then
  notcovered "python3 is not installed — host-plane black-box fault harness did not run"
else
  fault_dir="$(mktemp -d)"
  fault_bin="$fault_dir/manvi"
  if ! (cd manvi && CGO_ENABLED=0 go build -ldflags "-X main.stampedVersion=verify-fault-harness" -o "$fault_bin" ./cmd/manvi); then
    rm -rf "$fault_dir"
    fail "building manvi binary for host-plane black-box fault harness"
  fi
  fault_json="${MANVI_FAULT_REPORT_JSON:-$fault_dir/fault-report.json}"
  fault_md="${MANVI_FAULT_SUMMARY_MD:-$fault_dir/fault-summary.md}"
  fault_status=0
  python3 scripts/host_plane_fault_harness.py "$fault_bin" \
    --mode pr \
    --budgets scripts/fault-harness-budgets.env \
    --json-out "$fault_json" \
    --summary-out "$fault_md" || fault_status=$?
  rm -rf "$fault_dir"
  if (( fault_status != 0 )); then
    fail "host-plane black-box fault harness failed (exit $fault_status)"
  fi
  printf '    covered: host-plane black-box fault harness (stdio + 7 Unix socket fault classes + sustained load)\n'
fi
fi # end leg go-test

if leg_runs checks; then
step "Go — module files are tidy"
# `go mod tidy -diff` exits 1 on a difference and 0 on none, and the diff is the
# message. It needs the replaced sibling modules to resolve, which the steps
# before this one already require. A go.mod carrying a requirement nothing
# imports, or listing a direct one as indirect, is a dependency review that
# reads a file that does not say what the build uses.
tidy_out="$(mktemp)"
if ! (cd manvi && go mod tidy -diff) >"$tidy_out" 2>&1; then
  head -n 60 "$tidy_out" >&2
  rm -f "$tidy_out"
  fail "go mod tidy would change go.mod or go.sum (run go mod tidy in manvi/)"
fi
rm -f "$tidy_out"
printf '    covered: go.mod and go.sum are exactly what go mod tidy writes\n'

step "Go — language floor and toolchain policy"
if have node; then
  node --test scripts/check-go-toolchain.test.mjs || fail "Go toolchain policy unit tests failed"
  node scripts/check-go-toolchain.mjs || fail "Go module violated the language floor / toolchain policy"
  printf '    covered: non-fixture Go modules separate the language floor (go X.Y.0) from the patch-pinned toolchain\n'
else
  notcovered 'node not on PATH — Go language floor / toolchain policy was not checked'
fi

step "Go — dependency surface"
# The module itself is now a dotted path (github.com/bharathvbcr/Manvi/manvi),
# so the domain-path filter below would report every package in this tree as an
# unexpected dependency. Exclude it; the allowlist is for *external* packages.
# mvdan.cc/sh/v3 parses POSIX/Bash command strings into an AST for hard command
# policy guards in manvi/serve/policy.go.
# modernc.org/sqlite (and its pure-Go transitive packages) provides indexed WAL
# session persistence with on-demand event paging (manvi/session/store_sqlite.go).
# github.com/bharathvbcr/Manvi/hosttelemetry is this repository's own host
# telemetry module (hosttelemetry/, adopted in 181b93e8): host memory, swap and
# load snapshots for admission gating in manvi/serve and manvi/devcouncil. It is
# a separate module required by version, so it is listed here rather than
# excluded with manvi itself; its one requirement, golang.org/x/sys, is listed.
allowed_base='github\.com/bharathvbcr/Manvi/hosttelemetry|github\.com/awnumar/(memguard|memcall)|golang\.org/x/(crypto|exp|sys)|github\.com/bharathvbcr/DevCouncil/backend/go_orchestrator|mvdan\.cc/sh/v3|modernc\.org/(sqlite|libc|mathutil|memory)|github\.com/dustin/go-humanize|github\.com/google/uuid|github\.com/mattn/go-isatty|github\.com/ncruces/go-strftime|github\.com/remyoudompheng/bigfft'
allowed_nocgo="^(${allowed_base})(/|$)"
# The shipped configuration adds the Gusset engine's Go side: the cgo wrapper
# and its FFI package. Nothing else may arrive with cgo.
allowed_cgo="^(${allowed_base}|github\.com/bharathvbcr/gusset)(/|$)"
deps_file="$(mktemp)"
gate_deps_list manvi "$deps_file" || { rm -f "$deps_file"; fail "go list -deps could not list the cgo-off build graph"; }
unexpected="$(gate_deps_unexpected "$deps_file" "$allowed_nocgo")"
[[ -z "$unexpected" ]] || { rm -f "$deps_file"; fail "packages outside the allowed dependency surface reached the build graph:
$unexpected
  add them to the allowlist in verify.sh, with the reason, or take them back out of the module"; }
direct="$(grep -cE '^(github\.com/awnumar|github\.com/bharathvbcr/DevCouncil/backend/go_orchestrator|golang\.org/x/(crypto|sys))' "$deps_file")" || direct=0
(( direct > 0 )) || { rm -f "$deps_file"; fail "the cgo-off build graph names no allowed package at all; the listing is not the graph"; }
printf '    covered: the cgo-off build graph holds nothing outside the standard library and %s allowed packages\n' "$direct"
cgo_on gate_deps_list manvi "$deps_file" || { rm -f "$deps_file"; fail "go list -deps could not list the cgo build graph"; }
unexpected="$(gate_deps_unexpected "$deps_file" "$allowed_cgo")"
[[ -z "$unexpected" ]] || { rm -f "$deps_file"; fail "packages outside the allowed dependency surface reached the shipped (cgo) build graph:
$unexpected
  add them to allowed_cgo in verify.sh, with the reason, or take them back out of the module"; }
grep -q '^github\.com/bharathvbcr/gusset$' "$deps_file" \
  || { rm -f "$deps_file"; fail "the cgo build graph does not contain the gusset engine, so this leg is not the shipped configuration"; }
rm -f "$deps_file"
printf '    covered: the shipped (cgo) build graph adds only the gusset engine to that surface\n'

step "Go — lint (enforced set)"
if have golangci-lint; then
  in_manvi golangci-lint run --config .golangci.yml ./... || fail "golangci-lint (enforced set)"
  cgo_on in_manvi golangci-lint run --config .golangci.yml ./... || fail "golangci-lint (enforced set, cgo build)"
  printf '    covered: 21 linters at zero tolerance, plus this repository'"'"'s own ruleguard rules, with cgo off and on\n'
else
  notcovered "golangci-lint is not installed — the enforced lint set did not run"
fi

# The debt set is the checks worth having that this tree does not pass yet.
# 1059 findings is too many to gate on and too many to leave unnamed, so the
# count is recorded per linter and may only go down.
#
# The count is the true one. golangci-lint's own summary said 197 for this same
# tree, because max-issues-per-linter stops at 50, max-same-issues at 3, and
# uniq-by-line keeps one finding per line — three caps, all silent, hiding 850
# findings behind a line that reads like a total. Both config files turn them
# off, which is why the numbers here are larger than any default run reports.
step "Go — lint (debt ratchet)"
if have golangci-lint; then
  # Both configurations, against one recorded count per linter: a finding that
  # only exists in a cgo-tagged file is still debt, and a file only the cgo-off
  # build compiles is still debt. The larger of the two is what is compared.
  # A run that could not load packages is an error, not a count: its report
  # holds typecheck rows and no findings, which reads as every linter at zero.
  debt_counts="$PWD/manvi/.golangci-debt.counts"
  for leg in nocgo cgo; do
    if [[ "$leg" == cgo ]]; then
      debt_verdict="$(cgo_on gate_debt_ratchet manvi .golangci-debt.yml "$debt_counts")" \
        || fail "the cgo debt lint run could not be trusted"
    else
      debt_verdict="$(gate_debt_ratchet manvi .golangci-debt.yml "$debt_counts")" \
        || fail "the debt lint run could not be trusted"
    fi
    regressed="$(sed -n 's/^REGRESSED//p' <<<"$debt_verdict")"
    improved="$(sed -n 's/^IMPROVED//p' <<<"$debt_verdict")"
    [[ -z "$regressed" ]] || fail "lint debt increased (${leg}):${regressed}
  every one of these is a finding this change introduced — fix it, or say why it is not a defect in .golangci.yml"
    if [[ -n "$improved" ]]; then
      printf '    \033[32mimproved\033[0m (%s):%s — lower the numbers in manvi/.golangci-debt.counts\n' "$leg" "$improved"
    fi
  done
  printf '    covered: 10 linters held at or below their recorded counts, with cgo off and on\n'
else
  notcovered "golangci-lint is not installed — the lint debt ratchet did not run"
fi

# manvi/go.mod separates the language floor (go 1.27.0) from the CI/release
# toolchain pin (toolchain go1.27.5) so downstream consumers on earlier Go 1.27
# patch releases still build under GOTOOLCHAIN=local while actions/setup-go and
# govulncheck run on go1.27.5. The looser toolchain resolved to a release with
# seven reachable standard-library vulnerabilities, among them a root escape via
# symlink in os that safefs.go calls directly through os.Root.OpenFile. The
# patch-pinned toolchain directive is where CI and release builds say which one.
step "Go — known vulnerabilities"
if have govulncheck; then
  in_manvi govulncheck ./... || fail "govulncheck found reachable vulnerabilities"
  cgo_on in_manvi govulncheck ./... || fail "govulncheck found reachable vulnerabilities in the cgo build"
  printf '    covered: every advisory reachable from this code, with cgo off and on\n'
else
  notcovered "govulncheck is not installed — reachable vulnerabilities are unchecked"
fi

# nilaway reports possible nil dereferences across package boundaries, which
# neither vet nor staticcheck attempt. It is a ceiling rather than a gate: a
# large share of its findings here are variadic slicing it cannot prove safe,
# and a check tuned until it says nothing is a check nobody reads. The number
# may not grow.
step "Go — nil analysis"
if have nilaway; then
  # 79 until the store's two transports stopped each re-deriving the command
  # from a variadic they had not checked was non-empty; naming it once in run()
  # removed the finding and the panic under it. Ratchets only go down.
  # Raised 70 -> 226 on 2026-12-18 with the owner's approval: the count measured
  # after that day's admin merges (main f4202d36), 226 with cgo off and on on
  # linux and with cgo off for GOOS=darwin, at the nilaway pinned in
  # scripts/tool-versions.env. It goes down from here.
  nilaway_max=226
  # Counted off a colour-stripped copy. The first version of this line matched
  # 'error: Potential nil panic detected' and reported 0 against a real 79,
  # because nilaway writes the verb in red and the ANSI reset sits between
  # 'error: ' and 'Potential'. A gate that reports zero because its pattern
  # stopped matching is the failure this repository exists to refuse, so the
  # run is also required to produce output at all — and to produce nothing but
  # findings: a package that failed to load is skipped by every analyzer, so
  # its findings leave the count, and the ceiling is only ever a `<=`.
  nilaway_pkgs=github.com/bharathvbcr/Manvi/manvi
  found="$(gate_nilaway_count manvi "$nilaway_pkgs" "$nilaway_max")" || fail "nilaway could not analyse the cgo-off build"
  (( found <= nilaway_max )) || fail "nilaway reports ${found} potential nil panics, above the recorded ceiling of ${nilaway_max}"
  printf '    covered: %s potential nil panics, ceiling %s (cgo off)\n' "$found" "$nilaway_max"
  found="$(cgo_on gate_nilaway_count manvi "$nilaway_pkgs" "$nilaway_max")" || fail "nilaway could not analyse the cgo build"
  (( found <= nilaway_max )) || fail "nilaway reports ${found} potential nil panics under cgo, above the recorded ceiling of ${nilaway_max}"
  printf '    covered: %s potential nil panics, ceiling %s (cgo on)\n' "$found" "$nilaway_max"
else
  notcovered "nilaway is not installed — cross-package nil analysis did not run"
fi


fi # end leg checks

if leg_runs rust; then
step "Rust — format"
if (( FIX )); then
  (cd crates && cargo fmt --all)
else
  (cd crates && cargo fmt --all -- --check) || fail "cargo fmt (run ./verify.sh --fix)"
fi

step "Rust — clippy"
(cd crates && cargo clippy --all-targets -- -D warnings) || fail "cargo clippy"

# native/ is its own Cargo workspace (the desktop broker), so nothing above
# reaches it: `cargo` in crates/ does not see it, and for a long time neither
# did any gate — its formatting had drifted without a red check. It builds on
# every platform (each OS's backend is cfg-gated), so the same three checks as
# the crates workspace run here, and its tests are counted for the same reason
# theirs are: a suite that stopped being compiled in exits 0.
fi # end leg rust

if leg_runs checks; then
step "Rust — native broker (format, clippy, test)"
if (( FIX )); then
  (cd native && cargo fmt --all)
else
  (cd native && cargo fmt --all -- --check) || fail "cargo fmt in native/ (run ./verify.sh --fix)"
fi
(cd native && cargo clippy --locked --workspace --all-targets -- -D warnings) || fail "cargo clippy in native/"
native_out="$( (cd native && cargo test --locked --workspace) 2>&1 )" || { printf '%s\n' "$native_out" >&2; fail "cargo test in native/"; }
native_ran="$(grep -oE '^test result: ok\. [0-9]+ passed' <<<"$native_out" | grep -oE '[0-9]+' | awk '{s+=$1} END {print s+0}')"
(( native_ran >= 30 )) || { printf '%s\n' "$native_out" >&2; fail "the native suite ran only ${native_ran} tests; a suite that stopped being compiled in reports the same exit code as one that passed"; }
printf '    covered: %s native broker tests, formatted and clippy-clean\n' "$native_ran"

# The Go plane's supply chain is the standard library and govulncheck covers it.
# The Rust plane's is not: dc-store carries rusqlite with `bundled`, which
# reaches 22 crates transitively and compiles SQLite from source. That is 22
# more things than the workspace comment claimed for a long time, and until this
# step existed nothing checked any of them against an advisory.
# native/ is a second workspace with its own Cargo.lock (tokio, atspi, zbus), so
# auditing crates/ alone left it unchecked. Unsound advisories are denied too:
# cargo audit exits 0 on them by default, and RUSTSEC-2026-0386 (tokio AsyncFd
# I/O safety) is one. Unmaintained stays a printed warning, not a failure.
fi # end leg checks

if leg_runs rust; then
step "Rust — supply chain"
if have cargo-audit; then
  (cd crates && cargo audit --quiet --deny unsound) || fail "cargo audit found a vulnerable or unsound crate in crates/"
  (cd native && cargo audit --quiet --deny unsound) || fail "cargo audit found a vulnerable or unsound crate in native/"
  printf '    covered: every crate in crates/Cargo.lock and native/Cargo.lock against the RustSec advisory database (vulnerable or unsound fails)\n'
else
  notcovered "cargo-audit is not installed — the Rust dependency tree is unaudited"
fi

# Counted, not merely run. `cargo test` prints ok for a binary that collected
# zero tests exactly as it does for one that passed hundreds, so a suite that
# stopped being compiled in — a renamed module, a #[cfg] that stopped matching,
# a moved file — would leave this step green while checking nothing. That is the
# same failure the Go cross-boundary count below exists to catch, and the Rust
# half of the gate had no equivalent: it asserted only an exit code.
# dc-verify's json contract runs the DevCouncil host. The crate is reached
# through crates/dc-verify, a symlink, so CARGO_MANIFEST_DIR's grandparent is
# this repository and the test looks for a binary that was never built here.
# DEVCOUNCIL_BIN is the override it already accepts. The host links
# devcouncil_gusset_init, which is exported by DevCouncil's umbrella
# staticlib (rust/gusset-engine), not by the gusset repository's own
# archive. A runner that just fetched the pin has not built the umbrella.
# Linking the gusset repository archive instead fails closed: undefined
# reference to devcouncil_gusset_init.
step "Rust — DevCouncil host"
# cgo-env.sh always runs the incremental build (building only when the
# archive was missing linked whatever an older checkout left) and keys Go's
# caches on the archive's hash, without which a rebuilt archive is not
# relinked and a cached "ok" is replayed against the old one.
load_engine_env
host_mod="../DevCouncil/backend/go_orchestrator"
[[ -d "$host_mod" ]] || fail "DevCouncil go_orchestrator is not at $host_mod"
# In a subshell: the exports turn cgo on, and everything after this step is
# the CGO_ENABLED=0 configuration this gate certifies.
(eval "$ENGINE_EXPORTS" && cd "$host_mod" && go build -o bin/devcouncil ./cmd/devcouncil) \
  || fail "DevCouncil host binary for the Rust json contract"

export DEVCOUNCIL_BIN="$(cd "$host_mod" && pwd)/bin/devcouncil"
[[ -x "$DEVCOUNCIL_BIN" ]] || fail "DevCouncil host binary was not produced at $DEVCOUNCIL_BIN"

# The default gate is cgo-off, so the only leg that reached gussetcheck with
# the engine linked was the opt-in race run. This is the shipped policy
# plane's engine check, the panic-firewall self-test against the archive this
# repository links, and the serve package's policy path, all with cgo on.
step "Go — gusset engine (cgo)"
# Release binaries are this configuration, so cmd/manvi runs here too. The
# command-line gate leaves Matcher nil and decides patterns with fnmatch
# (cmd/manvi/gate.go); serve's host policy gates ask the engine, and its tests
# hold them to fnmatch's answers. gusset-check proves the linked archive loads
# and contains a panic.
(eval "$ENGINE_EXPORTS" && cd manvi && go test -count=1 ./gussetcheck ./serve ./cmd/manvi \
  && go run ./cmd/manvi gusset-check) || fail "gusset engine with cgo on"

step "Rust — test"
rust_out="$( (cd crates && cargo test) 2>&1 )" || { printf '%s\n' "$rust_out" >&2; fail "cargo test"; }
rust_ran="$(grep -oE '^test result: ok\. [0-9]+ passed' <<<"$rust_out" | grep -oE '[0-9]+' | awk '{s+=$1} END {print s+0}')"
(( rust_ran >= 60 )) || { printf '%s\n' "$rust_out" >&2; fail "the Rust suite ran only ${rust_ran} tests; a suite that stopped being compiled in reports the same exit code as one that passed"; }
printf '    covered: %s Rust tests across the workspace\n' "$rust_ran"

# The parity fixtures are the contracts the ports are held to. If one is missing
# or truncated the suites would still pass while checking nothing, so assert
# their shape here rather than trusting the tests that read them.
step "Parity fixtures"
glob_cases="$(grep -cv '^#' testdata/fnmatch-parity.tsv || true)"
(( glob_cases >= 500 )) || fail "glob fixture has only ${glob_cases} cases; regenerate with scripts/gen-fnmatch-parity.py"
printf '    %s glob cases shared by Go and Rust\n' "$glob_cases"

cmd_cases="$(grep -cv '^#' testdata/command-parity.tsv || true)"
(( cmd_cases >= 200 )) || fail "command fixture has only ${cmd_cases} cases; testdata/command-parity.tsv is a frozen snapshot (Python generator retired)"
printf '    %s command cases in the frozen command-policy snapshot\n' "$cmd_cases"

# The portable half of the claim — that the schema Rust writes is the schema a
# plain sqlite3 (and a stock python3 sqlite3) reads — is checked below. The
# deleted Python `devcouncil` package is not a second writer and is not probed.
step "Cross-language — store schema"
tmpdb="$(mktemp -d)/state.sqlite"
(cd crates && cargo build -q -p dc-store --bin dcstore) || fail "building dcstore"

# `health` must not manufacture the store it is asked about. This gate used to
# run it first against a path that did not exist yet, and it passed — because
# health opened with SQLITE_OPEN_CREATE, made an empty database, and reported it
# healthy. A typo in --db was therefore indistinguishable from a working store,
# which is the same class as every other "a check that could not run answered
# like one that passed" defect in this file. The order below is now load-bearing
# rather than incidental: a writing command creates, and health only reads.
if "$RUST_DEBUG/dcstore" --db "$(mktemp -d)/absent.sqlite" health >/dev/null 2>&1; then
  fail "dcstore health reported a database that does not exist as healthy"
fi
printf '    covered: health refuses a store that does not exist rather than creating one\n'

# Since store schema 10 a lease is refused for a task that is not a workbench
# item of the repository, and the refusal is an `{"ok":false,…}` reply with exit
# status 0. So the task is seeded first, and every call is judged by its reply.
gate_seed_task "$RUST_DEBUG/dcstore" "$tmpdb" VERIFY-1 || fail "dcstore could not seed VERIFY-1"
gate_store_ok "$RUST_DEBUG/dcstore" --db "$tmpdb" acquire --task VERIFY-1 --owner gate --ttl-seconds 60 >/dev/null \
  || fail "dcstore acquire"
"$RUST_DEBUG/dcstore" --db "$tmpdb" health >/dev/null || fail "dcstore health"
if command -v sqlite3 >/dev/null; then
  held="$(sqlite3 "$tmpdb" "SELECT task_id FROM task_leases WHERE status='active';")"
  [[ "$held" == "VERIFY-1" ]] || fail "an independent reader saw '$held', not VERIFY-1"
  index="$(sqlite3 "$tmpdb" "SELECT count(*) FROM sqlite_master WHERE type='index' AND name='ux_task_leases_active';")"
  (( index == 1 )) || fail "the partial unique index is missing; mutual exclusion is not enforced by the schema"
  printf '    covered: an independent sqlite3 reader agrees, and the exclusion index exists\n'
else
  notcovered 'sqlite3 not on PATH — schema readability is unverified here'
fi

# Python interop, executed rather than inferred.
#
# This gate used to print "covered: Rust and Python drive one state.sqlite" on
# the strength of two path tests — an executable and a directory — and ran no
# transaction at all. The presence of an interpreter is not evidence that two
# languages agree about a database, which is the whole claim. What follows
# performs the claim: Rust acquires, Python reads that lease back and is refused
# a conflicting one by the schema itself, Rust releases, Python sees it gone.
step "Cross-language — Python interop"
interopdb="$(mktemp -d)/state.sqlite"
gate_seed_task "$RUST_DEBUG/dcstore" "$interopdb" INTEROP-1 || fail "dcstore could not seed INTEROP-1"
interop_acquire="$(gate_store_ok "$RUST_DEBUG/dcstore" --db "$interopdb" acquire \
  --task INTEROP-1 --owner rust --ttl-seconds 60)" \
  || fail "dcstore could not acquire the interop lease"
interop_token="$(printf '%s' "$interop_acquire" \
  | python3 -c 'import json,sys; print(json.load(sys.stdin)["lease"]["token"])')" \
  || fail "the acquire reply carried no lease token: $interop_acquire"
python3 - "$interopdb" <<'PY' || fail "Python and Rust disagree about one state.sqlite"
import sqlite3, sys

db = sys.argv[1]
conn = sqlite3.connect(db)

held = conn.execute(
    "SELECT task_id FROM task_leases WHERE status = 'active'").fetchall()
if held != [("INTEROP-1",)]:
    print(f"Python read {held!r} as the active lease, not INTEROP-1", file=sys.stderr)
    sys.exit(1)

# The exclusion has to hold against a writer that is not the Rust store, or it
# is a convention the store observes rather than a constraint the schema
# enforces. A second active lease on the same task must be refused here.
try:
    conn.execute(
        "INSERT INTO task_leases (id, task_id, owner, lease_token, status, created_at) "
        "VALUES ('interop-impostor', 'INTEROP-1', 'python', 'tok', 'active', '2020-01-01T00:00:00Z')")
except sqlite3.IntegrityError:
    pass
else:
    print("a second active lease on INTEROP-1 was accepted; mutual exclusion "
          "is not enforced by the schema", file=sys.stderr)
    sys.exit(1)
finally:
    conn.rollback()
conn.close()
PY
printf '    covered: Python reads the lease Rust wrote, and the schema refuses it a second one\n'
gate_store_ok "$RUST_DEBUG/dcstore" --db "$interopdb" release --task INTEROP-1 --token "$interop_token" >/dev/null \
  || fail "dcstore could not release the interop lease"
python3 - "$interopdb" <<'PY' || fail "Python still sees an active lease after Rust released it"
import sqlite3, sys

conn = sqlite3.connect(sys.argv[1])
held = conn.execute("SELECT task_id FROM task_leases WHERE status = 'active'").fetchall()
conn.close()
if held:
    print(f"Python still sees {held!r} active after the release", file=sys.stderr)
    sys.exit(1)
PY
printf '    covered: the release Rust performed is the release Python observes\n'

# The Python `devcouncil` package is deleted. Do not treat a sibling
# DevCouncil/.venv as a live policy engine.
printf '    covered: Python stdlib sqlite3 agrees with dcstore; the deleted Python engine is not probed\n'

# The verifier's content gates are the ones whose absence used to be reported as
# a degradation. Assert they actually fire, from the shell, against the built
# binary — a gate that is only proven by its own unit tests is a gate that can
# be disconnected from the harness without anything going red.
step "Verifier — rigor gates fire"
(cd crates && cargo build -q -p dc-verify --bin dcverify) || fail "building dcverify"
rigor_out="$(printf 'diff --git a/src/a.go b/src/a.go\n--- a/src/a.go\n+++ b/src/a.go\n@@ -1,1 +1,2 @@\n package a\n+const k = "sk-ant-api03-AAAAAAAAAAAAAAAAAAAAAAAAAAAA"\n' \
  | "$RUST_DEBUG/dcverify" check --planned 'src/a.go')"
grep -q '"gate":"secret_scan"' <<<"$rigor_out" || fail "the secret scanner did not fire on a planted credential"
grep -q '"severity":"blocking"' <<<"$rigor_out" || fail "a planted credential did not produce a blocking finding"
grep -q 'AAAAAAAAAAAAAAAAAAAAAAAAAAAA' <<<"$rigor_out" && fail "the finding reproduced the credential it found"
printf '    covered: a planted credential blocks, and the finding does not quote it\n'

# A malformed diff must be an error, never an empty clean result.
if printf 'this is not a diff\n' | "$RUST_DEBUG/dcverify" check --planned 'src/a.go' >/dev/null 2>&1; then
  fail "input that is not a diff parsed as a clean empty result"
fi
printf '    covered: unparseable input is an error, not an empty pass\n'

# The coverage gate is the one that changed meaning most recently: it used to
# report every changed file as unmeasured because nothing fed it measurements.
# Assert from the shell that a real profile changes the answer, so the wiring
# cannot rot back to "unmeasured" without going red.
step "Verifier — coverage changes the answer"
covdiff="$(printf 'diff --git a/gate/gate.go b/gate/gate.go\n--- a/gate/gate.go\n+++ b/gate/gate.go\n@@ -9,1 +9,3 @@\n context\n+a := 1\n+unreached()\n')"
tmpcov="$(mktemp)"
printf 'mode: set\nmanvi/gate/gate.go:10.1,10.10 1 1\n' > "$tmpcov"

blind="$(printf '%s' "$covdiff" | "$RUST_DEBUG/dcverify" check --planned 'gate/gate.go')"
grep -q '"coverage_unmeasured":\["gate/gate.go"\]' <<<"$blind" \
  || fail "with no profile, the changed file must be reported unmeasured: $blind"

measured="$(printf '%s' "$covdiff" | "$RUST_DEBUG/dcverify" check --planned 'gate/gate.go' --coverage "$tmpcov")"
grep -q '"coverage_unmeasured":\[\]' <<<"$measured" \
  || fail "with a profile, the file must no longer be unmeasured: $measured"
grep -q '"uncovered_lines":\[11\]' <<<"$measured" \
  || fail "the unexecuted added line must be reported as a gap: $measured"
printf '    covered: no profile reports unmeasured; a real profile distinguishes covered from uncovered\n'

# A broken profile must degrade the gate rather than report every line as
# unexercised, which would turn a pipeline fault into a wall of false gaps.
printf 'not a coverage file\n' > "$tmpcov"
if printf '%s' "$covdiff" | "$RUST_DEBUG/dcverify" check --planned 'gate/gate.go' --coverage "$tmpcov" >/dev/null 2>&1; then
  fail "an unreadable coverage file was accepted as a measurement of zero"
fi
rm -f "$tmpcov"
printf '    covered: an unreadable profile errors rather than reporting zero coverage\n'

# The searcher is the read tool an agent reaches for first, and the one whose
# failure mode is silent: every clause below distinguishes "found nothing" from
# "did not run". They are asserted from the shell against the built binary for
# the same reason the rigor gates are — a boundary proven only by its own unit
# tests is a boundary that can be disconnected from the harness without anything
# going red.
step "Searcher — ignore rules apply and a failed search never reads as empty"
(cd crates && cargo build -q -p dc-grep --bin dcgrep) || fail "building dcgrep"

grepdir="$(mktemp -d)"
mkdir -p "$grepdir/src" "$grepdir/build" "$grepdir/.git" "$grepdir/.devcouncil"
printf 'build/\n' > "$grepdir/.gitignore"
printf 'func handle() { verifyNeedle() }\n' > "$grepdir/src/handler.go"
printf 'func generated() { verifyNeedle() }\n' > "$grepdir/build/generated.go"
printf 'verifyNeedle\n' > "$grepdir/.git/config"
printf 'verifyNeedle\n' > "$grepdir/.devcouncil/log.json"

grep_run() { printf '%s' "$1" | "$RUST_DEBUG/dcgrep" search; }

default_out="$(grep_run "{\"pattern\":\"verifyNeedle\",\"root\":\"$grepdir\"}")" \
  || fail "a valid search failed: $default_out"
grep -q '"path":"src/handler.go"' <<<"$default_out" || fail "the source file was not found: $default_out"
grep -q '"build/generated.go"' <<<"$default_out" && fail "an ignored file was searched by default: $default_out"
grep -q '"ignore_rules_applied":true' <<<"$default_out" \
  || fail "the reply must say which mode it ran in: $default_out"
printf '    covered: .gitignore is honoured by default, and the reply says so\n'

ignored_out="$(grep_run "{\"pattern\":\"verifyNeedle\",\"root\":\"$grepdir\",\"include_ignored\":true}")" \
  || fail "include_ignored search failed: $ignored_out"
grep -q '"build/generated.go"' <<<"$ignored_out" \
  || fail "include_ignored did not reach the ignored tree: $ignored_out"
grep -qE '"path":"\.(git|devcouncil)/' <<<"$ignored_out" \
  && fail "the harness's own state was returned as a search result: $ignored_out"
printf '    covered: include_ignored reaches the build tree and still never reads .git or .devcouncil\n'

# The three ways a search can fail. Each must be a non-zero exit naming the
# fault — never exit 0 with an empty match list, which is the shape of a real
# negative and the exact confusion that cost a run.
if grep_run "{\"pattern\":\"unclosed(group\",\"root\":\"$grepdir\"}" >/dev/null 2>&1; then
  fail "an unparseable pattern was accepted as a search that matched nothing"
fi
if grep_run "{\"pattern\":\"verifyNeedle\",\"root\":\"$grepdir\",\"path\":\"../..\"}" >/dev/null 2>&1; then
  fail "a search root outside the repository was walked instead of refused"
fi
if printf 'not json\n' | "$RUST_DEBUG/dcgrep" search >/dev/null 2>&1; then
  fail "a malformed request was accepted"
fi
printf '    covered: a bad pattern, an uncontained root and a malformed request all error rather than return zero matches\n'

# The listing and the search must name the same files, because two tools that
# walk a repository differently hand an agent two answers and no way to tell
# which one is about the tree it is editing. That is not hypothetical: while
# only grep honoured ignore rules, find_files reported dist/generated.go and
# grep would never open it.
listed="$(printf '%s' "{\"root\":\"$grepdir\"}" | "$RUST_DEBUG/dcgrep" files)" \
  || fail "listing failed: $listed"
grep -q '"src/handler.go"' <<<"$listed" || fail "the listing must name the source file: $listed"
grep -q '"build/generated.go"' <<<"$listed" && fail "the listing must honour ignore rules: $listed"
grep -qE '"\.(git|devcouncil)/' <<<"$listed" && fail "the listing must never name harness state: $listed"
printf '    covered: the file listing and the search walk one tree, under one set of rules\n'

# Every bound on a model-supplied input. Each of these was measured doing real
# damage before it existed: an unbounded request read turned 64 MiB of stdin
# into a 75 MiB resident set, and a 300,000-branch alternation compiled to
# 416 MiB in 4.3 seconds — from a pattern a model can type in one second.
big_request="$(mktemp)"
python3 -c "import sys; sys.stdout.write('{\"pattern\":\"x\",\"root\":\"'+sys.argv[1]+'\",\"pad\":\"'+'A'*2000000+'\"}')" \
  "$grepdir" > "$big_request"
if "$RUST_DEBUG/dcgrep" search < "$big_request" >/dev/null 2>&1; then
  fail "a request over the size limit was accepted"
fi
rm -f "$big_request"

long_pattern="$(python3 -c "import json,sys; sys.stdout.write(json.dumps({'pattern':'a'*5000,'root':sys.argv[1]}))" "$grepdir")"
if printf '%s' "$long_pattern" | "$RUST_DEBUG/dcgrep" search >/dev/null 2>&1; then
  fail "a pattern over the length limit was accepted"
fi

for explode in 'a{1000}{1000}' '((((a{50}){50}){50}){50})'; do
  payload="$(python3 -c "import json,sys; sys.stdout.write(json.dumps({'pattern':sys.argv[1],'root':sys.argv[2]}))" "$explode" "$grepdir")"
  if printf '%s' "$payload" | "$RUST_DEBUG/dcgrep" search >/dev/null 2>&1; then
    fail "a pattern compiling past the size ceiling was accepted: $explode"
  fi
done
printf '    covered: request size, pattern length and compiled-regex size are all bounded and refuse loudly\n'

# A search that opened no file is the one zero that says nothing about the
# repository, and it is otherwise identical to the zero that says a great deal.
blinddir="$(mktemp -d)"
printf '*\n' > "$blinddir/.gitignore"
printf 'verifyNeedle\n' > "$blinddir/code.go"
blind="$(printf '%s' "{\"pattern\":\"verifyNeedle\",\"root\":\"$blinddir\"}" | "$RUST_DEBUG/dcgrep" search)" \
  || fail "search failed: $blind"
grep -q '"files_searched":0' <<<"$blind" \
  || fail "a search that opened nothing must report zero files searched: $blind"
reached="$(printf '%s' "{\"pattern\":\"verifyNeedle\",\"root\":\"$blinddir\",\"include_ignored\":true}" | "$RUST_DEBUG/dcgrep" search)"
grep -q '"count":1' <<<"$reached" \
  || fail "include_ignored must reach a file the rules hid: $reached"
rm -rf "$blinddir"
printf '    covered: a search that opened no files is distinguishable from one that found none\n'

rm -rf "$grepdir"

step "Cross-repo — schema parity (dc-parity)"
dc_parity_bin="${DC_PARITY_BIN:-}"
if [[ -z "$dc_parity_bin" ]] && have dc-parity; then
  dc_parity_bin="$(command -v dc-parity)"
elif [[ -z "$dc_parity_bin" && -x "../DevCouncil/rust/target/release/dc-parity" ]]; then
  dc_parity_bin="../DevCouncil/rust/target/release/dc-parity"
elif [[ -z "$dc_parity_bin" && -x "../DevCouncil/rust/target/debug/dc-parity" ]]; then
  dc_parity_bin="../DevCouncil/rust/target/debug/dc-parity"
elif [[ -z "$dc_parity_bin" && -f "../DevCouncil/rust/dc-parity/Cargo.toml" ]]; then
  (cd ../DevCouncil/rust && cargo build -q -p dc-parity --bin dc-parity) \
    || fail "building dc-parity from ../DevCouncil/rust"
  dc_parity_bin="../DevCouncil/rust/target/debug/dc-parity"
fi
if [[ -n "$dc_parity_bin" && -x "$dc_parity_bin" ]]; then
  parity_args=(--json --manvi "$PWD" --dcstore-bin "$RUST_DEBUG/dcstore" --dcverify-bin "$RUST_DEBUG/dcverify" --dcgrep-bin "$RUST_DEBUG/dcgrep")
  if [[ -d "../DevCouncil" ]]; then
    parity_args+=(--devcouncil "../DevCouncil")
  fi
  parity_out="$("$dc_parity_bin" "${parity_args[@]}")" \
    || { printf '%s\n' "$parity_out" >&2; fail "dc-parity schema parity check failed"; }
  grep -q '"ok":true' <<<"$parity_out" \
    || { printf '%s\n' "$parity_out" >&2; fail "dc-parity did not report ok:true"; }
  printf '    covered: dc-parity verified schema compatibility across DevCouncil, Manvi pin, and built binaries\n'
else
  notcovered "dc-parity not available — cross-repo schema parity was not checked"
fi

# Repo navigation. The index is optional — a machine without devmap can still
# run everything else — so its absence is reported rather than failing the gate.
#
# What this step must not do is infer the answer from the artifact's existence,
# which is what it used to do: it printed "covered" whenever the graph file was
# present. On this machine that file was present while the devmap on PATH could
# not open the index at all (`unsupported future schema version 11`), and every
# path in the graph still named the pre-rename `harness/` tree, so the neighbour
# rule resolved no area for any file it was asked about. The gate reported a
# check that had not run as one that had passed — the exact failure this
# repository exists to prevent — so both halves are executed here instead.
#
# `devmap status` is the probe rather than `manvi map status`: the latter prints
# the unavailability and returns nil, so its exit status is 0 whether the index
# opened or not, and gating on it would rebuild the same lie in a new place.
fi # end leg rust

if leg_runs checks; then
step "Repo navigation"
mapbin="${MANVI_MAP_BINARY:-devmap}"
graph="${MANVI_GRAPH:-.devcouncil/code_graph.json}"
tmp_nav_dir=""
map_status_args=(status --json)
if ! command -v "$mapbin" >/dev/null && [[ ! -x "$mapbin" ]]; then
  notcovered 'devmap not found — repo navigation is unverified here'
else
  if [[ ! -f "$graph" ]]; then
    # No prebuilt graph exists in this checkout (e.g. fresh CI runner): build a
    # temporary index and manifest outside the working tree with the pinned
    # devmap binary so status and graph freshness are verified live without
    # dirtying the repository.
    tmp_nav_dir="$(mktemp -d)"
    tmp_nav_db="$tmp_nav_dir/devmap.sqlite"
    tmp_nav_map="$tmp_nav_dir/repo_map.json"
    tmp_nav_graph="$tmp_nav_dir/code_graph.json"
    if ! buildout="$("$mapbin" --db "$tmp_nav_db" --root "$PWD" build --json 2>&1)"; then
      rm -rf "$tmp_nav_dir"
      fail "$(printf '`%s build` failed while indexing temporary repo navigation store: %s' "$mapbin" "$(printf '%s' "$buildout" | tr '\n' ' ')")"
    fi
    if ! manifestout="$("$mapbin" --db "$tmp_nav_db" --root "$PWD" manifest --output "$tmp_nav_map" --graph-output "$tmp_nav_graph" --json 2>&1)"; then
      rm -rf "$tmp_nav_dir"
      fail "$(printf '`%s manifest` failed while writing temporary code graph: %s' "$mapbin" "$(printf '%s' "$manifestout" | tr '\n' ' ')")"
    fi
    graph="$tmp_nav_graph"
    map_status_args=(--db "$tmp_nav_db" --root "$PWD" status --json)
  fi
  if ! mapout="$("$mapbin" "${map_status_args[@]}" 2>&1)"; then
    notcovered "$(printf '`%s status` failed — the navigation tools cannot read the index: %s' "$mapbin" "$(printf '%s' "$mapout" | tr '\n' ' ')")"
  elif [[ ! -f "$graph" ]]; then
    notcovered "$(printf 'no %s — run `manvi map build`; the neighbour rule will report repo_map.unavailable' "$graph")"
  else
    # A readable index is not the same question as a graph that describes this
    # tree, and only the second one is what the neighbour rule reads. A directory
    # rename leaves a perfectly parseable artifact whose every path is gone; the
    # rule then answers "unknown area" for every file, a degradation that reads
    # from the outside exactly like a clean deny. Both numbers are carried so a
    # single deleted file cannot be mistaken for a wholesale mismatch.
    indexed=0
    stale=0
    while IFS= read -r indexed_path; do
      [[ -n "$indexed_path" ]] || continue
      indexed=$(( indexed + 1 ))
      [[ -e "$indexed_path" ]] || stale=$(( stale + 1 ))
    done < <(python3 scripts/graph-file-paths.py "$graph")
    if (( indexed == 0 )); then
      notcovered "$(printf '%s names no files — rebuild it with `manvi map build`' "$graph")"
    elif (( stale > 0 )); then
      notcovered "$(printf '%d of %d paths in %s no longer exist — the graph describes an older tree and the neighbour rule cannot place current files; run `manvi map build`' "$stale" "$indexed" "$graph")"
    else
      # Every path resolving is still not the question. The graph is a separate
      # file from the index, written by a separate command, and a graph built from
      # an older generation of a tree that has only grown has every path resolve
      # perfectly — which is exactly the state this check passed through: the
      # index stood at generation 4 with 4,249 symbols while the artifact carried
      # generation 2 and 2,713, every one of its paths existed, and the scope rung
      # spent every session deciding from a graph missing 112 files.
      #
      # Both sides stamp the generation they came from, so the comparison is exact
      # rather than a heuristic over counts.
      index_gen="$(printf '%s' "$mapout" | grep -o '"generation_id":[[:space:]]*[0-9]*' | head -1 | grep -o '[0-9]*$')"
      graph_gen="$(grep -o '"generation_id":[[:space:]]*[0-9]*' "$graph" | head -1 | grep -o '[0-9]*$')"
      # And the commit the graph was built from, which is the question neither
      # check above asks. Matching generations prove the two artifacts agree with
      # each other; they say nothing about whether either describes the tree in
      # front of them, and a graph built from an older generation of a tree that
      # has only grown has every one of its paths resolve. That is not
      # hypothetical: this repository stood at generation 9 with a graph naming
      # 449 files while the tree held 517, and every signal above read healthy —
      # matching stamps, zero stale paths, `is_fresh: true`, no degraded_reason —
      # while `devmap search decodeReply` returned no results for a function that
      # had been on main since its merge. A repo map answering "no results" for
      # code that exists is the answer that authorises a deletion.
      #
      # The producer already stamps the commit it read, so this asks it rather
      # than re-deriving which files should have been indexed — that would be a
      # second opinion about devmap's own file selection, and two answers to one
      # question is the shape of every other defect in this file. What the stamp
      # cannot cover is edits made since that commit; an uncommitted change is
      # invisible to it, and the covered line below claims only the commit.
      graph_head="$(grep -o '"generated_head":[[:space:]]*"[0-9a-f]*"' "$graph" | head -1 | grep -oE '[0-9a-f]{7,}')"
      head_sha="$(git rev-parse HEAD 2>/dev/null || true)"
      if [[ -z "$graph_gen" ]]; then
        notcovered "$(printf '%s carries no generation stamp, so whether it was written from the index the navigation tools read is unverified' "$graph")"
      elif [[ -z "$index_gen" ]]; then
        notcovered "$(printf '`%s status` reported no generation, so the graph cannot be checked against it' "$mapbin")"
      elif [[ "$index_gen" != "$graph_gen" ]]; then
        notcovered "$(printf '%s was written from generation %s and the index holds %s — the scope rung and the navigation tools would answer about different trees; run `manvi map build`' "$graph" "$graph_gen" "$index_gen")"
      elif [[ -z "$graph_head" ]]; then
        notcovered "$(printf '%s carries no generated_head, so which commit it describes is unknown and it cannot be checked against this one' "$graph")"
      elif [[ -n "$head_sha" && "$graph_head" != "$head_sha" ]]; then
        notcovered "$(printf '%s was built from commit %s and the tree is at %s — every query answers about the older one; run `manvi map build`' \
          "$graph" "${graph_head:0:12}" "${head_sha:0:12}")"
      else
        printf '    covered: `%s status` opened the index; all %d paths in %s resolve, both stand at generation %s, and it was built from this commit (%s)\n' \
          "$mapbin" "$indexed" "$graph" "$index_gen" "${graph_head:0:12}"
      fi
    fi
  fi
  if [[ -n "$tmp_nav_dir" ]]; then
    rm -rf "$tmp_nav_dir"
  fi
fi

# The mark in assets/ is generated from the same grid the TUI draws. A hand-edit
# to either would give the published asset and the splash screen two different
# marks, so the asset is regenerated here and compared rather than trusted.
# The documentation is a declaration layer, and it was the one nothing checked.
# Five drifted claims were found in one audit — tool counts of 37 and 23 against
# a registry of 44, a fixture "776 cases" that held 775, and a ladder called
# 5-Tier that the README drew with six rungs. Each was true when written. The
# guard re-reads them against the artifact that decides the answer, so the class
# fails here rather than in front of a reader.
# A fuzz target is only a target if a runner can find it. `go test -fuzz=X ./pkg`
# answers "no fuzz tests to fuzz" and exits 0 when X is not in pkg — so a runner
# pointed at the wrong package reports success while executing nothing, which is
# how this repository's own fuzz sweep once recorded three passes for targets it
# never ran. Enumerate what is declared, and make each one prove it is reachable
# where it lives.
# declared_fuzz_targets prints one `<pkg>:<Fn>` line per target this repository
# declares. Both fuzz steps read it, so a target cannot be visible to the
# reachability check and invisible to the sweep that is supposed to run it —
# which is the same "two answers about one thing" shape as every other defect
# in this file, and the one most likely to reappear when a target is added.
declared_fuzz_targets() {
  local decl file fn
  while IFS= read -r decl; do
    file="${decl%%:*}"
    fn="${decl##*:}"
    printf './%s:%s\n' "$(dirname "${file#manvi/}")" "$fn"
  done < <(grep -rn '^func Fuzz' manvi --include='*_test.go' \
    | sed -E 's/^([^:]+):[0-9]+:func (Fuzz[A-Za-z0-9_]+).*/\1:\2/')
}

step "Fuzz targets — every declared target is reachable"
fuzz_declared=0
fuzz_missing=""
while IFS= read -r decl; do
  pkg="${decl%%:*}"
  fn="${decl##*:}"
  fuzz_declared=$(( fuzz_declared + 1 ))
  # Capture before matching. Piping `go test` into `grep -q` lets grep exit on
  # the first match, `go test` take SIGPIPE, and `set -o pipefail` report the
  # pipeline as failed — which would mark every reachable target unreachable.
  listing="$( (cd manvi && go test -list "^${fn}\$" "$pkg" 2>/dev/null) || true )"
  if ! printf '%s\n' "$listing" | grep -qx "$fn"; then
    fuzz_missing="${fuzz_missing} ${pkg}:${fn}"
  fi
done < <(declared_fuzz_targets)
(( fuzz_declared >= 10 )) || fail "only ${fuzz_declared} fuzz targets found; the sweep is not looking at the harness"
[[ -z "$fuzz_missing" ]] || fail "declared but not reachable in their own package:${fuzz_missing}"
printf '    covered: all %s declared fuzz targets are reachable where they are defined\n' "$fuzz_declared"

# Reachable is not the same question as run, and the step above deliberately
# only answers the first: it lists targets, it does not execute them. A target
# can be perfectly reachable and assert nothing, and the corpus committed beside
# it can stop being exercised without anything going red.
#
# This step is the second question, and it cannot be answered from an exit code.
# `go test -fuzz=X ./pkg` prints "no fuzz tests to fuzz" and exits **0** when X
# is not in pkg — measured again while writing this — so a sweep that trusted
# `go test` would report a pass per target while executing nothing, which is the
# defect recorded in HARDENING_LEDGER.md as three passes for three targets that
# never ran. The proof required here is the fuzzer's own execution count, taken
# from its output and asserted positive for every target individually.
#
# Kept out of the default run because it spends a budget rather than answering a
# fixed question: the answer depends on how long it was given, so a green
# unattended run would mean less each time the machine got busier. The corpus
# the engine writes into GOCACHE persists between runs, so successive sweeps
# resume rather than restart.
if (( FUZZ )); then
  step "Fuzz targets — every declared target actually executed"
  fuzz_base="$(fuzz_seconds "$FUZZTIME" MANVI_FUZZTIME)"
  fuzz_cap="$(fuzz_seconds "$FUZZMAX" MANVI_FUZZMAX)"
  (( fuzz_cap >= fuzz_base )) || fail "MANVI_FUZZMAX (${fuzz_cap}s) is below MANVI_FUZZTIME (${fuzz_base}s)"

  # Workers are bounded for the reason -p 1 bounds the race suite above. `go
  # test -fuzz` starts one worker per CPU, and this step runs after the whole
  # test suite and the linters have already saturated the machine. Unbounded,
  # the engine reported `context deadline exceeded` — its own coordination
  # timing out, with no failing input written — and a gate that fails for
  # reasons unrelated to the code is a gate people learn to skip.
  fuzz_workers="${MANVI_FUZZ_WORKERS:-4}"
  fuzz_ran=0
  fuzz_incomplete=0
  fuzz_execs=0

  # One round of the sweep. Sets `execs` to what the round reported. Fails the
  # gate on a real finding, and returns non-zero when the engine could not
  # complete a run at all, which is the caller's cue to report the target as
  # unexercised rather than as passed.
  fuzz_round() {
    local pkg="$1" fn="$2" seconds="$3" out corpus before after
    corpus="manvi/${pkg#./}/testdata/fuzz/${fn}"
    before="$(count_files "$corpus")"
    # -run '^$' so the seed corpus does not run twice: the engine replays the
    # seeds itself while gathering baseline coverage.
    #
    # -fuzzminimizetime because its default is 60s for each input that reaches
    # new coverage, longer than a base round, and a worker that is shrinking one
    # explores nothing. A target whose inputs are long and slow to run spent its
    # budget there: in 60s FuzzFormats ran 38,866 inputs and found 157 of
    # interest with the default, 286,749 and 1,184 with this. It bounds the
    # shrinking of a failing input too, which is still written out, only longer.
    if ! out="$( (cd manvi && go test -run '^$' -fuzz "^${fn}\$" -fuzztime "${seconds}s" \
        -fuzzminimizetime 10x -parallel "$fuzz_workers" "$pkg" 2>&1) )"; then
      # A finding writes the input that produced it. An engine error does not,
      # and the two must not report the same thing: one is a defect in this
      # repository, the other is this gate mis-scheduling itself. Neither is
      # dropped — the second is reported as not covered, which is what it is.
      after="$(count_files "$corpus")"
      if (( after > before )); then
        printf '%s\n' "$out" >&2
        fail "${pkg}:${fn} failed under the fuzzer; the input that did it was written to ${corpus}/ — commit it as a seed once the defect is fixed"
      fi
      notcovered "$(printf '%s:%s did not complete a fuzz run (%s) — no failing input was produced, so this target went unexercised' \
        "$pkg" "$fn" "$(grep -m1 -oE 'context deadline exceeded|[a-z ]*timed out|fuzzing process terminated[^:]*' <<<"$out" || echo 'see the log above')")"
      return 1
    fi
    # The fuzzer reports a running total; the last line carries the whole round.
    execs="$(grep -o 'execs: [0-9]*' <<<"$out" | tail -1 | grep -o '[0-9]*$' || true)"
    if [[ -z "$execs" ]] || (( execs == 0 )); then
      printf '%s\n' "$out" >&2
      fail "${pkg}:${fn} reported no executions, so it did not run. Either the target is not in that package (which \`go test -fuzz\` reports by exiting 0) or ${seconds}s is too short to get past baseline coverage."
    fi
    return 0
  }

  while IFS= read -r decl; do
    pkg="${decl%%:*}"
    fn="${decl##*:}"

    if ! fuzz_round "$pkg" "$fn" "$fuzz_base"; then
      # Counted, not skipped. The total below reconciles against the declared
      # count, and a target dropped silently here would make that reconciliation
      # fail for a reason unrelated to the one that actually happened.
      fuzz_incomplete=$(( fuzz_incomplete + 1 ))
      continue
    fi
    target_execs="$execs"
    target_seconds="$fuzz_base"

    # Under the floor, so this is one of the targets a flat budget starves.
    # The corpus persists in GOCACHE, so the second round resumes from
    # everything the first one found rather than starting over.
    #
    # The extension is sized from the rate the first round measured, not handed
    # the whole remaining cap. Handing over the cap looked equivalent and was
    # not: FuzzExtractFallbackToolCallsHoldsItsContract missed the floor at 20s,
    # took the full extra 100s, and finished at 4.69M — it needed about five of
    # those seconds. Repeated across most of the extended set that turned a
    # ~20-minute gate into a ~32-minute one, spent almost entirely past the
    # point the floor was reached.
    #
    # Half again as much as the estimate, because the second round is slower
    # than the first: it re-gathers baseline coverage over a corpus the first
    # round has just grown, and coverage-guided fuzzing slows as that corpus
    # fills. Estimating exactly would make a target that just missed the floor
    # report as sampled when a few more seconds would have cleared it, and a
    # false "not covered" teaches a reader to skim the one list in this gate
    # that is worth reading.
    if (( target_execs < FUZZMIN && fuzz_cap > fuzz_base )); then
      extra=$(( fuzz_cap - fuzz_base ))
      rate=$(( target_execs / fuzz_base ))
      if (( rate > 0 )); then
        needed=$(( ((FUZZMIN - target_execs) + rate - 1) / rate ))
        needed=$(( needed + needed / 2 ))
        (( needed < extra )) && extra="$needed"
      fi
      (( extra < 1 )) && extra=1
      # An extension the engine could not finish leaves the first round's count
      # standing rather than discarding a target that did run.
      if fuzz_round "$pkg" "$fn" "$extra"; then
        target_execs=$(( target_execs + execs ))
        target_seconds=$(( fuzz_base + extra ))
      fi
    fi

    fuzz_ran=$(( fuzz_ran + 1 ))
    fuzz_execs=$(( fuzz_execs + target_execs ))
    printf '    %s %s: %s executions in %ss\n' "$pkg" "$fn" "$target_execs" "$target_seconds"
    # Named, not tolerated silently. A target that cannot reach the floor even
    # with the whole budget is one this gate is sampling rather than exploring,
    # and that is a fact about the coverage it just claimed. One line per target,
    # with its count, so CI can hold each to a floor of its own: the floors live
    # in scripts/verify-expected-gaps.json beside every other accepted gap, not
    # here, and a target that gets fast shows up there as a floor it now clears.
    if (( target_execs < FUZZMIN )); then
      notcovered "fuzz target ${pkg}:${fn} was sampled, not explored: ${target_execs} of ${FUZZMIN} inputs in ${target_seconds}s"
    fi
  done < <(declared_fuzz_targets)

  # Every declared target is accounted for as either exercised or reported
  # unexercised. Reconciling against the sum rather than against fuzz_ran alone
  # is what lets an engine failure be a named degradation instead of a count
  # mismatch blamed on something else.
  (( fuzz_ran + fuzz_incomplete == fuzz_declared )) \
    || fail "accounted for ${fuzz_ran} exercised and ${fuzz_incomplete} unexercised of ${fuzz_declared} declared targets"
  printf '    covered: %s of %s declared targets executed on %s workers, %s inputs total (%ss each, then as long again as reaching %s inputs needs, to a ceiling of %ss)\n' \
    "$fuzz_ran" "$fuzz_declared" "$fuzz_workers" "$fuzz_execs" "$fuzz_base" "$FUZZMIN" "$fuzz_cap"
fi

# The command gate has two verdicts to reconcile — one about the command, one
# about the files its redirections open — and for a long time only the first was
# reliably reached. The tests that prove the second are differential: they run
# each command line under `sh -c` in a throwaway tree and compare the files that
# appeared against the gate's own verdict on those files. That makes them the
# only checks here whose expectation comes from the filesystem rather than from
# something a person wrote down, which is exactly why they found what the
# hand-written fixtures could not.
#
# They are counted rather than trusted to have run. `go test ./gate` prints "ok"
# whether these executed or were renamed out of existence, and a differential
# check that silently stopped running would leave the class it covers looking
# closed.
#
# The package left this module with the rest of the policy ladder. It lives in
# the DevCouncil checkout the replace directive builds against. Counting a
# missing ./gate here reported zero cases and stopped the gate.
step "Command gate — verdicts match what the shell actually writes"
gate_mod="../DevCouncil/backend/go_orchestrator"
[[ -d "$gate_mod/gate" ]] || fail "the command-gate tests are not at $gate_mod/gate"
diff_ran="$(gate_count_passes "$gate_mod" '^    --- PASS' ./gate/ \
  -run 'TestCommandVerdictIsNeverLooserThanTheWritesItPerforms|TestHiddenWritesAreRefusedOutrightUnderEveryPosture')" \
  || fail "the command/filesystem differential failed or did not run"
(( diff_ran >= 60 )) || fail "the command/filesystem differential ran only ${diff_ran} cases; the corpus is not being exercised"
printf '    covered: %s command lines executed under sh and reconciled against the gate\n' "$diff_ran"

# The generated half of the same differential. The corpus above covers the
# shapes someone wrote down; this assembles command lines from the shell's own
# operators and checks the same invariant against the filesystem, and it is what
# found the substituted write that escaped the repository root altogether.
#
# The count that matters is not how many lines ran but how many got far enough
# to be checked: the invariant is conditional on the gate having allowed the
# line, so a run where nothing was allowed passes while proving nothing. The
# test fails on its own if that happens; this step surfaces the numbers.
step "Command gate — generated command lines hold the same invariant"
gen_out="$( (cd "$gate_mod" && MANVI_GATE_SOAK="${MANVI_GATE_SOAK:-400}" go test -count=1 -v ./gate/ \
  -run 'TestGeneratedCommandsNeverOutrunTheirOwnWriteVerdict' 2>&1) )" \
  || { printf '%s\n' "$gen_out" >&2; fail "the generated differential failed"; }
grep -q '^--- PASS' <<<"$gen_out" || { printf '%s\n' "$gen_out" >&2; fail "the generated differential did not pass"; }
printf '    %s\n' "$(grep -o '[0-9]* generated command lines: .*' <<<"$gen_out" | head -1)"

step "Docs — every stated count is the measured count"
docs_ran="$(gate_count_passes manvi '^--- PASS' ./internal/contract/ -run 'TestParityCountsInProseMatchTheFixtures|TestMermaidDiagramsAreWellFormed|TestPolicyLadderRungCountIsConsistent|TestOutcomeStateCountIsConsistent|TestEveryRelativeDocLinkResolves|TestEveryCLISubcommandIsDocumented|TestDocumentedEventFieldsMatchTheStruct|TestDocumentedExitCodesMatchTheDispatch|TestServeHostPlaneExamplesMatchSchema|TestServeHostPlaneDocumentsHelloAndErrorCodes|TestCredentialFDDocumentedAcrossHostDocs|TestGoModReplaceTargetsDocumentedForConsumers|TestComponentsAndHarnessMatchesReleaseAndCratesTruth|TestDocsContainNoStaleGussetPolicyClaims')" \
  || fail "the documentation contract failed or did not run"
(( docs_ran == 14 )) || fail "the documentation contract ran only ${docs_ran} of 14 checks"
printf '    covered: parity counts, mermaid syntax, ladder rungs, outcome states, links, subcommands, the event wire, exit codes, host-plane serve wire examples/schemas/errors, credential fd, go.mod replace targets, architecture claims and Gusset prose truth all agree with the code\n'

step "Docs — SERVE_HOST_PLANE.md generated sections match the contract"
serve_doc_tmp="$(mktemp)"
(cd manvi && MANVI_SERVE_DOCS_OUT="$serve_doc_tmp" go test -count=1 ./serve -run '^TestServeHostPlaneDocMatchesGenerator$') \
  || { rm -f "$serve_doc_tmp"; fail "generating docs/SERVE_HOST_PLANE.md failed"; }
if ! diff -u docs/SERVE_HOST_PLANE.md "$serve_doc_tmp"; then
  rm -f "$serve_doc_tmp"
  fail "docs/SERVE_HOST_PLANE.md differs from the schema/fixture generator — regenerate with: (cd manvi && MANVI_UPDATE_SERVE_DOCS=1 go test ./serve -run '^TestServeHostPlaneDocMatchesGenerator$')"
fi
rm -f "$serve_doc_tmp"
printf '    covered: docs/SERVE_HOST_PLANE.md generated sections are byte-identical to the generator\n'

step "Docs — dependency and engine blocks match code"
if (( FIX )); then
  (cd manvi && go run ./cmd/docgen --root .. --fix) \
    || fail "regenerating dependency and engine doc blocks failed"
else
  (cd manvi && go run ./cmd/docgen --root .. --check) \
    || fail "generated dependency and engine doc blocks differ from manvi/go.mod or verify.sh — regenerate with: ./verify.sh --fix"
fi
printf '    covered: generated dependency and Gusset linking blocks in README.md, CONTRIBUTING.md, docs/ARCHITECTURE.md and docs/04-visual-architecture-guide.html match manvi/go.mod and verify.sh\n'

# The Go suite's mermaid check is structural: it knows the edge operators and
# nothing else. Two diagrams shipped broken straight past it — a participant
# named `Loop`, which Mermaid's lexer reads as its reserved `loop` keyword
# regardless of case, and a raw `;` inside a CSI escape sequence, which the
# grammar takes for a statement separator. Both rendered as GitHub parse errors
# on the project's front door while every gate stayed green. Only the real
# grammar sees that class, so every fenced block is handed to mermaid.parse
# here. The dependency tree this needs is dev-only (nothing in it reaches a
# shipped binary), pinned by bun.lock. Bun only installs it; the parser runs on
# node, the runtime mermaid and jsdom declare.
step "Docs — mermaid blocks parse with the real grammar"
if have node && have bun; then
  if [[ ! -d node_modules ]]; then
    bun install --frozen-lockfile --silent || fail "bun install could not provision the mermaid parser gate"
  fi
  node scripts/check-mermaid.mjs || fail "a mermaid diagram does not parse with the real grammar"
else
  notcovered 'node/bun not on PATH — diagrams are checked structurally only'
fi

step "Docs — HTML accessibility"
if have node && have bun; then
  if [[ ! -d node_modules ]]; then
    bun install --frozen-lockfile --silent || fail "bun install could not provision the HTML accessibility gate"
  fi
  node --test scripts/check-docs-a11y.test.mjs || fail "HTML accessibility gate unit tests failed"
  node scripts/check-docs-a11y.mjs || fail "an HTML doc failed structural accessibility checks"
else
  notcovered 'node/bun not on PATH — HTML docs accessibility was not checked'
fi

step "Demo Studio — video renderer unit tests"
if have node; then
  node --test scripts/demo/render-video.test.mjs || fail "demo video renderer unit tests failed (scripts/demo/render-video.test.mjs)"
  printf '    covered: argument, tool-lookup and player checks; no video is rendered here\n'
else
  notcovered 'node not on PATH — the demo video renderer was not tested'
fi

step "Docs — hardening ledger carries valid release tag metadata"
if have node; then
  node --test scripts/check-hardening-ledger.test.mjs || fail "hardening ledger contract unit tests failed"
  node scripts/check-hardening-ledger.mjs || fail "docs/HARDENING_LEDGER.md is missing valid Affected Tags / Fixed In semver metadata"
  printf '    covered: every docs/HARDENING_LEDGER.md row carries valid Affected Tags and Fixed In semver metadata\n'
else
  notcovered 'node not on PATH — hardening ledger tag metadata was not checked'
fi

step "Docs — gap registry matches docs/gaps.md"
if have node; then
  node --test scripts/render-gaps.test.mjs scripts/gaps-sync.test.mjs || fail "gap registry unit tests failed"
  node scripts/render-gaps.mjs --check || fail "docs/gaps.yaml or docs/gaps.md failed validation (run: node scripts/render-gaps.mjs)"
  # A last_verified past its freshness window prints a warning above and does
  # not fail: an untouched main must not turn red on a calendar date. The
  # scheduled gaps-sync workflow reports the same warnings in its summary.
  printf '    covered: docs/gaps.yaml passes schema, evidence and verify-expected-gaps coverage checks and matches docs/gaps.md (freshness is a warning)\n'
else
  notcovered 'node not on PATH — gap registry was not checked'
fi

step "Docs — benchmark blocks match committed artifacts"
if have node; then
  node --test scripts/gen-benchmark-docs.test.mjs || fail "benchmark docs generator unit tests failed"
  node scripts/gen-benchmark-docs.mjs --check || fail "benchmark documentation blocks drifted from committed artifacts — run npm run gen:benchmark-docs"
  printf '    covered: generated benchmark blocks in README.md and docs/COMPARISON.md match committed artifacts\n'
else
  notcovered 'node not on PATH — benchmark documentation drift was not checked'
fi

step "Docs — harness parity matrix matches docs/parity/harness.json"
if have node; then
  node --test scripts/check-parity-matrix.test.mjs || fail "harness parity matrix unit tests failed"
  npm run check:parity-matrix || fail "docs/parity/harness.json or docs/parity/harness.md failed validation — run npm run gen:parity-matrix"
  printf '    covered: docs/parity/harness.json passes schema and citation checks and matches docs/parity/harness.md\n'
else
  notcovered 'node not on PATH — harness parity matrix was not checked'
fi

step "Docs — research ledger and experimental flag contract"
if have node; then
  node --test scripts/check-research-ledger.test.mjs || fail "research ledger contract unit tests failed"
  node scripts/check-research-ledger.mjs || fail "docs/research/ledger.json or experimental flag contract check failed"
  printf '    covered: docs/research/ledger.json and MANVI_EXP_*/exp-* flag namespaces satisfy contracts/research-ledger.schema.json\n'
else
  notcovered 'node not on PATH — research ledger and experimental flag contract was not checked'
fi

step "Shared contracts — pinned @bharathvbcr/shared-contracts conformance"
if have node; then
  node --test scripts/check-contracts.test.mjs || fail "shared contracts unit tests failed"
  node scripts/check-contracts.mjs || fail "shared contracts conformance check failed"
  printf '    covered: packages/shared-contracts manifest SHA-256, serve.ops.schema.json, and embedded manvi serve contract metadata match\n'
else
  notcovered 'node not on PATH — shared contracts conformance was not checked'
fi

# GitHub's dependency graph does not read bun.lock, so Dependabot raises no
# alert for anything under mermaid or jsdom. bun audit reads the lockfile
# itself — no install needed — against the GitHub advisory database.
step "Docs tooling — supply chain"
if have bun; then
  bun audit || fail "bun audit found a vulnerable package in bun.lock"
  printf '    covered: every package in bun.lock against the GitHub advisory database\n'
else
  notcovered "bun is not installed — the docs tooling's dependency tree is unaudited"
fi

step "Brand — the published mark is the drawn mark"
logo_bin="$(mktemp -d)/manvi"
(cd manvi && go build -o "$logo_bin" ./cmd/manvi) || fail "building manvi"
# Init off for both harness invocations below. Every command prepares the
# repository it runs in — that is the point of it — and a verification script
# that scaffolds the tree it is checking would be reporting on a tree it just
# changed, and would start a background index build from the TUI step.
if ! diff -q <(MANVI_HARNESS_INIT_ENABLED=false "$logo_bin" logo --svg) assets/manvi-mark.svg >/dev/null; then
  fail "assets/manvi-mark.svg differs from \`manvi logo --svg\` — regenerate it"
fi
printf '    covered: assets/manvi-mark.svg is byte-identical to the generator\n'

step "Serve wire — live NDJSON smoke against compiled manvi"
if have node; then
  node --test scripts/smoke-serve-wire.test.mjs || fail "wire smoke unit tests failed (scripts/smoke-serve-wire.test.mjs)"
  smoke_dir="$(mktemp -d)"
  smoke_bin="$smoke_dir/manvi"
  if ! (cd manvi && CGO_ENABLED=0 go build -ldflags "-X main.stampedVersion=wire-smoke" -o "$smoke_bin" ./cmd/manvi); then
    rm -rf "$smoke_dir"
    fail "building manvi for live NDJSON wire smoke"
  fi
  wire_status=0
  node scripts/smoke-serve-wire.mjs "$smoke_bin" || wire_status=$?
  rm -rf "$smoke_dir"
  if (( wire_status != 0 )); then
    fail "live NDJSON wire smoke failed against compiled manvi (scripts/smoke-serve-wire.mjs)"
  fi
  printf '    covered: scripts/smoke-serve-wire.mjs verified all ops.always operations and error envelopes against compiled manvi\n'
else
  notcovered "node is not installed — live NDJSON wire smoke did not run"
fi

step "Consumers — Jarvis builds and vets against this checkout"
# workflow, workflow/catalog, computer, llm/budget and the session privacy API
# have no importer in this repository: Jarvis builds the desktop product on
# them (docs/COMPUTER_USE_FOUNDATIONS.md). deadcode and devmap dead cannot see
# a caller in another repository, so cab5166 and 995027c removed exports Jarvis
# called while every gate here stayed green. The compiler is the only check
# that sees those callers, and scripts/check-consumers.sh runs it. Its exit 2
# is a Jarvis checkout that is not there to build: a gate that did not run.
# A Jarvis too old for a live check builds and vets, so the script passes, and
# says which check it left out on a line that starts "NOT COVERED: ".
consumers_status=0
consumers_log="$(mktemp)"
scripts/check-consumers.sh | tee "$consumers_log" || consumers_status=$?
case "$consumers_status" in
  0)
    printf '    covered: Jarvis builds and vets against this manvi/ tree\n'
    while IFS= read -r consumers_gap; do
      notcovered "consumers: ${consumers_gap#NOT COVERED: }"
    done < <(grep '^NOT COVERED: ' "$consumers_log" || true)
    ;;
  2) notcovered "no Jarvis checkout beside this repository (set MANVI_CONSUMER_JARVIS) — an export Jarvis calls could be removed unnoticed" ;;
  *) fail "Jarvis no longer builds or vets against this checkout (scripts/check-consumers.sh)" ;;
esac
rm -f "$consumers_log"

# The live wire contracts. Every provider constant was transcribed from
# documentation, and documentation is a claim about an API rather than the API.
# Nothing in this script can close that, so it is reported, never assumed.
# Three of the four adapters can only be checked against the real thing by
# spending money and reaching the public internet, so they stay an operator's
# command. The local adapter is the exception and is treated as one: its
# endpoint is a process on this machine, so when it is up there is no reason to
# certify a run without having actually talked to it. That turns the one
# provider whose live contract is free to check from a claim into a result.
step "Provider wire contracts"
# Which server, and which model, are both asked of the binary rather than
# decided here.
#
# This gate used to curl a hardcoded http://127.0.0.1:8000/v1 and read
# llm.local.model out of `manvi flags --all` with awk. Both were reimplementations
# of decisions the binary makes, and both were wrong in the same way: the port is
# vLLM's, so a machine running Ollama on 11434 was certified as having no local
# server while one was answering, and the setting is only one of three places a
# model id comes from.
#
# `manvi local --resolve` is the binary's own answer to "what would a run use",
# printed as key=value for exactly this caller. It performs the endpoint scan and
# the model resolution a real turn performs, so this gate and the run it certifies
# can no longer disagree about either.
#
# The caution that shaped the old gate is kept, and is now enforced in code
# rather than in this comment: it still never picks a model off the server's
# list. A local server lists its whole weights cache, and the first entry here
# was an audio model whose probe failed the gate with a 400 that said nothing
# about this adapter. Resolution only answers when the server itself leaves
# nothing to choose — exactly one model that reports it can both generate text
# and call tools — and otherwise refuses and names the candidates.
probe_bin="$(mktemp -t manvi-probe.XXXXXX)"
(cd manvi && go build -o "$probe_bin" ./cmd/manvi) || fail "building manvi for the local probe"

# stdout is the document, stderr is the reason it could not be produced. Kept
# apart so a partial document can never be parsed as a whole one.
resolve_err="$(mktemp -t manvi-resolve-err.XXXXXX)"
if resolved="$(MANVI_HARNESS_INIT_ENABLED=false "$probe_bin" local --resolve 2>"$resolve_err")"; then
  probe_model="$(printf '%s\n' "$resolved" | awk -F= '$1 == "model" { print substr($0, index($0, "=") + 1) }')"
  probe_base="$(printf '%s\n' "$resolved" | awk -F= '$1 == "base_url" { print substr($0, index($0, "=") + 1) }')"
  model_source="$(printf '%s\n' "$resolved" | awk -F= '$1 == "model_source" { print substr($0, index($0, "=") + 1) }')"
  base_source="$(printf '%s\n' "$resolved" | awk -F= '$1 == "base_url_source" { print substr($0, index($0, "=") + 1) }')"

  # A document that parsed to nothing is not a pass. Without this a change to
  # the output shape would silently probe an empty model name.
  [[ -n "$probe_model" && -n "$probe_base" ]] || \
    fail "manvi local --resolve produced no model or address: $resolved"

  # The model is pinned for the probe so this gate reports the model it actually
  # exercised, rather than one the probe resolved a second time.
  if MANVI_HARNESS_INIT_ENABLED=false MANVI_MODEL="$probe_model" \
      "$probe_bin" probe local >/tmp/manvi-local-probe.log 2>&1; then
    printf '    covered: local — one real request to %s (%s) on %s (%s)\n' \
      "$probe_base" "$base_source" "$probe_model" "$model_source"
    printf '             satisfied the wire contract\n'
  else
    cat /tmp/manvi-local-probe.log >&2
    fail "the local adapter's live wire contract does not hold"
  fi
else
  # The binary's own diagnosis, verbatim. It already distinguishes an
  # unreachable server from an ambiguous model and says what to do about each,
  # so restating it here would be a second wording of the same fact — free to
  # drift, and drifting toward whichever one is read less often.
  notcovered 'local — this gate makes no request. The harness reports:'
  sed 's/^/                  /' "$resolve_err"
fi
rm -f "$probe_bin" "$resolve_err"
notcovered 'anthropic, gemini and xai are verified against scripted servers only.'
printf '                  Run `manvi probe anthropic|gemini|xai` with a credential to check a live endpoint.\n'

# The TUI's one non-negotiable property is that it hands the terminal back. A
# unit test cannot establish it — Start refuses anything that is not a tty — so
# this drives the real binary through a pty and asserts the teardown sequences
# are actually written. Without them an operator is left on the alternate screen
# in raw mode, where the shell shows nothing they type.
step "TUI — the terminal is handed back"
tui_pty() {
  # macOS and util-linux spell script's arguments differently.
  if script -q /dev/null true >/dev/null 2>&1; then
    script -q "$1" "${@:2}"
  elif script -q -c true /dev/null >/dev/null 2>&1; then
    script -q -c "${*:2}" "$1"
  else
    return 127
  fi
}
if command -v script >/dev/null; then
  tui_bin="$(mktemp -d)/manvi"
  (cd manvi && go build -o "$tui_bin" ./cmd/manvi) || fail "building manvi"
  tui_log="$(mktemp -d)/tui.out"
  # Ctrl+Q twice, after raw mode is established. Before it, the tty's own flow
  # control eats Ctrl+Q as XON and the keystroke never reaches the program.
  ( sleep 2; printf '\021'; sleep 0.4; printf '\021'; sleep 1 ) \
    | MANVI_HARNESS_INIT_ENABLED=false TERM=xterm-256color tui_pty "$tui_log" "$tui_bin" tui >/dev/null 2>&1 || true
  missing=""
  for seq in '?1049l' '?2004l' '?1006l' '?25h'; do
    grep -q "$(printf '\033')\[${seq}" "$tui_log" || missing="$missing $seq"
  done
  if [[ -n "$missing" ]]; then
    fail "the TUI exited without restoring the terminal (missing:$missing)"
  fi
  printf '    covered: alternate screen, mouse, bracketed paste and the cursor are all restored on exit\n'
else
  notcovered 'script(1) not available — TUI terminal restoration is unverified here'
fi

step "Sandbox — a real stdio MCP server runs under the OS sandbox"
# The sandbox unit tests replace the wrapper through package seams, so nothing
# else here shows that a declaration with a sandbox block actually starts and
# answers under Seatbelt or bubblewrap. This starts the test stub as a stdio MCP
# server under the real wrapper, lists its tools, and checks that the profile
# refused a write into .git/hooks while allowing one into the worktree.
# -sandbox-live turns "wrapper unavailable" from a skip into a failure, so a
# run that could not start the wrapper is not reported as one that passed.
case "$(uname -s)" in
  Darwin) sandbox_wrapper=/usr/bin/sandbox-exec ;;
  Linux) sandbox_wrapper=/usr/bin/bwrap ;;
  *) sandbox_wrapper="" ;;
esac
if [[ -z "$sandbox_wrapper" ]]; then
  notcovered "no local OS sandbox on $(uname -s) — a stdio MCP server under containment was not started"
elif [[ ! -x "$sandbox_wrapper" ]]; then
  notcovered "$sandbox_wrapper is not installed — a stdio MCP server under containment was not started"
else
  (cd manvi && go test -count=1 -run '^TestSandboxLiveStdioServer$' ./mcp/ -args -sandbox-live) \
    || fail "a stdio MCP server under $sandbox_wrapper"
fi

step "Go - footprint and benchmark gate"
# Guard the single-binary footprint, cold startup, peak RSS, and deterministic
# hot-path Go benchmark allocation budgets before merge.
fp_dir="$(mktemp -d)"
fp_bin="$fp_dir/manvi"
if ! (cd manvi && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.stampedVersion=verify-footprint" -o "$fp_bin" ./cmd/manvi); then
  rm -rf "$fp_dir"
  fail "building stripped manvi binary for footprint and benchmark gate"
fi
fp_status=0
scripts/check-footprint-perf.sh --binary "$fp_bin" || fp_status=$?
rm -rf "$fp_dir"
if (( fp_status == 3 )); then
  # Exit 3: nothing failed, but the budgets file holds no measured ceiling for
  # this platform, so the checks did not run. Said as a gap, never as a pass.
  notcovered 'footprint ceilings: none measured for this platform (scripts/footprint-budgets.env) — binary size, cold startup, peak RSS and benchmark allocs/op were not checked'
elif (( fp_status != 0 )); then
  fail "footprint and benchmark gate failed (scripts/check-footprint-perf.sh)"
else
  printf '    covered: binary size, cold startup (min of 5), peak RSS, and core hot-path Go benchmark allocs/op within the measured ceilings\n'
fi

# The benchmark is the instrument the paper's numbers come from, and it was
# outside every gate: `grep bench verify.sh` returned nothing. Its suites cover
# the bootstrap and the paired deltas, the seed pinning a delta depends on,
# the cell-assembly refusals that keep two protocols out of one cell, and the
# containment the verifier relies on. An instrument nothing checks is an
# instrument nobody can trust, so it is checked here with everything else.
fi # end leg checks

if leg_runs bench; then
step "Bench — instrument, statistics and cell assembly"
# The two wire suites are in this list for the same reason the rest of it is.
# A provider client that talks to no one during verification is never exercised,
# and that is exactly how a Gemini serialization defect produced a 315-episode
# arm with zero `finished` stops before anything noticed. Neither suite needs a
# network or a credential.
#
# Each of these suites already prints how many checks it ran, and this step used
# to send that to /dev/null and keep the exit code. A hand-rolled runner that
# collected nothing still exits 0 and still prints its summary line — with a
# zero in it — so the one number that distinguishes a suite that ran from one
# that did not was the number being discarded. It is read and totalled instead.
bench_ran=0
for t in test_stats.py test_pool.py test_gate.py test_external.py test_runtime.py test_compute.py test_tools.py stress_test.py \
         test_gemini_wire.py test_cerebras_wire.py test_local_openai_wire.py test_audit.py selftest.py test_adv_b25.py test_adv_b26.py test_bench_cli.py test_ci_replay_coverage.py test_tool_call_taxonomy.py test_devmap_lift.py test_cloud_study.py paper/test_supplement.py \
         test_local_peer_runner.py claim_verify/test_claim_verify_bench.py external/test_manvi_tb_agent.py \
         batching/test_batching.py batching2/test_batching2.py; do
  bench_out="$( (cd bench && python3 "$t") 2>&1 )" || { printf '%s\n' "$bench_out" >&2; fail "bench/$t"; }
  n="$(tail -1 <<<"$bench_out" | grep -oE '[0-9]+' | head -1 || true)"
  [[ -n "$n" ]] && (( n > 0 )) || { printf '%s\n' "$bench_out" >&2; fail "bench/$t reported no count on its summary line, so whether it ran anything is unknown"; }
  bench_ran=$(( bench_ran + n ))
  # A suite names a claim it could not check on this host with a line that
  # starts "NOT COVERED: " (stress_test.py's C6 fork denial under bwrap). Its
  # output is otherwise discarded on success, so the line is carried here, where
  # the gate list and scripts/verify-expected-gaps.json see it.
  while IFS= read -r bench_gap; do
    notcovered "bench/$t: ${bench_gap#NOT COVERED: }"
  done < <(grep '^NOT COVERED: ' <<<"$bench_out" || true)
done
(( bench_ran >= 600 )) || fail "the bench suites ran only ${bench_ran} checks in total"
printf '    covered: %s checks — bootstrap CIs, paired deltas, seed pinning, cell-assembly refusals,\n' "$bench_ran"
printf '             sandbox containment, provider wire shapes (Gemini, Cerebras),\n'
printf '             and 19 tasks that start broken and reject tampering\n'

# The bench and scripts/*.py are Python with no linter anywhere: a dead import
# or a shadowed name (a test redefining the function it imported, so the import
# was never what it exercised) went unseen. ruff's F and E9 rules (ruff.toml)
# are the ones whose findings are defects; a missing ruff is NOT COVERED, never
# a pass.
step "Bench — Python lint"
if command -v ruff >/dev/null 2>&1; then
  ruff check --no-cache bench scripts/*.py || fail "ruff found F-class findings in bench/ or scripts/*.py"
  printf '    covered: ruff F and E9 over bench/ (minus tasks/ fixtures) and scripts/*.py\n'
else
  notcovered 'ruff is not installed — bench/ and scripts/*.py are unlinted here'
fi

step "Bench — offline manvibench replay regression gate"
replay_tmp="$(mktemp -d "${TMPDIR:-/tmp}/manvibench-replay.XXXXXX")"
replay_root="$PWD"
replay_status=0
# The manvi arm leases its tasks through dcstore. It runs the one these sources
# build: an installed copy may be another version, and CI has none.
(cd crates && cargo build -q -p dc-store --bin dcstore) || fail "building dcstore for the replay sweep"
replay_bin="$(cd "$RUST_DEBUG" && pwd)"
(cd manvi && PATH="$replay_bin:$PATH" go run ./cmd/manvibench \
  --bench-root "$replay_root/bench" \
  --results-dir "$replay_tmp/results" \
  --work-dir "$replay_tmp/work" \
  --provider replay \
  --replay-dir "$replay_root/bench/ci/replay" \
  --model replay-ci-model \
  --config manvi \
  --tag pr-replay \
  --repeat 2 \
  --max-steps 10 \
  --timeout 2m \
  --transcripts) || replay_status=$?
if (( replay_status != 0 )); then
  rm -rf "$replay_tmp"
  fail "offline manvibench replay sweep failed (exit ${replay_status})"
fi
ergonomics_cli=""
if [[ -n "${MANVI_ERGONOMICS_CLI:-}" ]]; then
  if [[ -x "$MANVI_ERGONOMICS_CLI" ]]; then
    ergonomics_cli="$MANVI_ERGONOMICS_CLI"
  elif command -v "$MANVI_ERGONOMICS_CLI" >/dev/null 2>&1; then
    ergonomics_cli="$(command -v "$MANVI_ERGONOMICS_CLI")"
  else
    rm -rf "$replay_tmp"
    fail "MANVI_ERGONOMICS_CLI is set to '${MANVI_ERGONOMICS_CLI}' but is not executable"
  fi
elif command -v ergonomics >/dev/null 2>&1; then
  ergonomics_cli="$(command -v ergonomics)"
fi
if [[ -n "$ergonomics_cli" ]]; then
  MH_RESULTS="$replay_tmp/results" python3 bench/compare.py \
    --tag pr-replay \
    --baseline bench/ci/replay-baseline.json \
    --gate-profile replay \
    --ergonomics-cli "$ergonomics_cli" \
    --ergonomics-dir "$replay_tmp/results" \
    --ergonomics-baseline-json bench/baselines/ergonomics/manvibench-replay-baseline.json \
    --require-ergonomics \
    --max-drop 0.0 \
    --max-prompt-tokens-increase 0.05 \
    --max-output-tokens-increase 0.05 \
    --max-wall-s-increase 0.50 \
    --max-wall-s-abs 5.0 \
    --max-tool-errors-increase 0.0 \
    --max-malformed-rate-increase 0.0 \
    --max-fallback-rate-increase 0.0 \
    --max-repair-rate-increase 0.0 \
    --max-starved-fraction 0.0 \
    --fail-on-regression \
    --fail-on-ergonomics-regression \
    --no-coverage-audit \
    --json-out "$replay_tmp/pr-replay-gate.json" || replay_status=$?
else
  MH_RESULTS="$replay_tmp/results" python3 bench/compare.py \
    --tag pr-replay \
    --baseline bench/ci/replay-baseline.json \
    --gate-profile replay \
    --ergonomics-dir "$replay_tmp/results" \
    --ergonomics-baseline-json bench/baselines/ergonomics/manvibench-replay-baseline.json \
    --require-ergonomics \
    --max-drop 0.0 \
    --max-prompt-tokens-increase 0.05 \
    --max-output-tokens-increase 0.05 \
    --max-wall-s-increase 0.50 \
    --max-wall-s-abs 5.0 \
    --max-tool-errors-increase 0.0 \
    --max-malformed-rate-increase 0.0 \
    --max-fallback-rate-increase 0.0 \
    --max-repair-rate-increase 0.0 \
    --max-starved-fraction 0.0 \
    --fail-on-regression \
    --fail-on-ergonomics-regression \
    --no-coverage-audit \
    --json-out "$replay_tmp/pr-replay-gate.json" || replay_status=$?
fi
if (( replay_status != 0 )); then
  rm -rf "$replay_tmp"
  fail "offline replay multi-metric & ergonomics regression gate failed (exit ${replay_status})"
fi
# Self-contained ergonomics gate verification: confirm a regressed copy of
# bench/baselines/ergonomics/manvibench-replay-baseline.json fails closed (exit 1)
# without requiring any external binary.
erg_reg_json="$replay_tmp/ergonomics-regressed.json"
python3 - "$erg_reg_json" <<'PY'
import json, sys
with open("bench/baselines/ergonomics/manvibench-replay-baseline.json", encoding="utf-8") as f:
    doc = json.load(f)
doc["summary"]["wrong_tool_rate"]["mean"] = 0.25
doc["summary"]["wrong_tool_rate"]["ci95"] = [0.25, 0.25]
with open(sys.argv[1], "w", encoding="utf-8") as f:
    json.dump(doc, f)
PY
erg_neg_status=0
MH_RESULTS="$replay_tmp/results" python3 bench/compare.py \
  --tag pr-replay \
  --ergonomics-json "$erg_reg_json" \
  --ergonomics-baseline bench/baselines/ergonomics/manvibench-replay-baseline.json \
  --fail-on-ergonomics-regression \
  --no-coverage-audit >/dev/null 2>&1 || erg_neg_status=$?
rm -rf "$replay_tmp"
if (( erg_neg_status != 1 )); then
  fail "offline replay ergonomics gate did not fail closed on synthetic regression (exit ${erg_neg_status})"
fi
printf '    covered: 19 of 19 tasks x 2-repeat offline manvibench replay sweep + compare.py (--gate-profile replay) multi-metric, completeness, decoding & transcript ergonomics gate (pass_rate, prompt_tokens, output_tokens, wall_s, tool_errors, malformed_rate, fallback_rate, repair_rate, starved_fraction, calls_to_first_useful_answer, wrong_tool_rate, grep_fallback_rate, tool_output_tokens)\n'
fi # end leg bench

if [[ -n "$LEG" ]] && (( STEPS_RUN == 0 )); then
  fail "leg ${LEG} entered no step, so nothing ran; its region wrappers no longer select it"
fi

VERDICT_REACHED=1
# Which leg this was and how many steps it entered, before the verdict so that
# scripts/check-verify-gaps.mjs can refuse a CI job whose log names a different
# leg than the one the job was asked to run. It is not part of the verdict line,
# which that script and the node tests match by text.
printf '\nleg: %s (%d step(s) ran)\n' "${LEG:-all}" "$STEPS_RUN"
# "PASS all gates" is only true when all of them ran. Every NOT COVERED above
# is collected rather than left to scroll past, and the verdict names them,
# because a reader who sees a green PASS does not go back and re-read forty
# lines to find out which checks were absent from it.
if [[ -n "$NOT_COVERED" ]]; then
  printf '\n\033[33mPASS\033[0m with gates that did not run:%s\n' "$NOT_COVERED"
  if [[ "$NOT_COVERED" == *"is not installed"* ]]; then
    printf '\ninstall the missing analysis tools with:\n'
    printf '  go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@%s\n' "$GOLANGCI_LINT_VERSION"
    printf '  go install golang.org/x/vuln/cmd/govulncheck@%s\n' "$GOVULNCHECK_VERSION"
    printf '  go install go.uber.org/nilaway/cmd/nilaway@%s\n' "$NILAWAY_VERSION"
    printf '  cargo install cargo-audit --locked --version %s\n' "$CARGO_AUDIT_VERSION"
    printf '  uv tool install ruff==%s\n' "$RUFF_VERSION"
  fi
else
  printf '\n\033[32mPASS\033[0m all gates\n'
fi
