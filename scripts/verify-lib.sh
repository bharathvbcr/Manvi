# Gate helpers that verify.sh sources. They live here, and not inline, so that
# scripts/verify-lib.test.mjs can run each one against a stub `go`,
# `golangci-lint` or `nilaway` and watch it refuse the outputs a real tool
# produces when it could not do its job.
#
# The shape every helper shares: a tool that failed, produced nothing, or
# produced a report of its own failure is an error (status 2, reason on stderr),
# never a clean count. A count read off a pipeline whose producer's exit status
# was masked with `|| true` is how this gate once passed a failing differential,
# a failing `go list`, and a lint run that never loaded a package. Do not write
# that pipeline over a command that can fail: run the command to a file, check
# its status, then count the file. scripts/verify-lib.test.mjs scans for it.
#
# Callers define `fail`. The helpers return rather than exit so a caller's
# `|| fail "…"` decides the message, and so a `$(…)` capture cannot swallow an
# exit.

# gate_release_check [check-release args…]
#
# Runs scripts/check-release.mjs and keeps its stderr visible. With
# --allow-unpinned (or MANVI_ALLOW_UNPINNED_MODULES=1) a sibling that is off its
# pin is not an error there: it is a `check-release: NOT COVERED: <line>` on
# stderr and exit 0. Left at that, the line scrolls past mid-run and the run
# ends in a plain PASS, so each such line is also handed to the caller's
# `notcovered`, which reprints it beside the verdict. check-release's own exit
# status is the function's status, so a real failure still fails, and under
# --require-pins the drift is an error there and never reaches this routing.
# The stderr goes to a file and is read back by a redirect rather than a pipe, so
# `notcovered` runs in this shell and its NOT_COVERED survives the loop.
gate_release_check() {
  local err line status=0 prefix='check-release: NOT COVERED: '
  err="$(mktemp)" || { printf 'gate_release_check: mktemp failed; check-release did not run\n' >&2; return 1; }
  node scripts/check-release.mjs "$@" 2>"$err" || status=$?
  cat "$err" >&2
  while IFS= read -r line || [[ -n "$line" ]]; do
    [[ "$line" == "$prefix"* ]] || continue
    notcovered "${line#"$prefix"}"
  done <"$err"
  rm -f "$err"
  return "$status"
}

# gate_store_ok <dcstore> [dcstore args…]
#
# Runs the dcstore binary and prints its reply, but only when the reply is a JSON
# object with `"ok": true`. dcstore reports a refusal it chose to make (a task
# that is not a workbench item, a lease that is held) as `{"ok":false,…}` with
# exit status 0, so a caller that judges the exit status alone treats a store
# that did nothing as a store that did it, and the gate then fails several
# steps later on a symptom that no longer names the cause. The reply is parsed
# rather than searched for a substring so that a refusal whose text happens to
# contain `"ok":true` is still a refusal. On refusal the reply goes to stderr,
# so the caller's `|| fail "…"` carries the store's own words, and nothing goes
# to stdout. A non-zero exit from the binary is that status, 1 if it was 0.
gate_store_ok() {
  local reply status=0
  reply="$(mktemp)" || { printf 'gate_store_ok: mktemp failed; dcstore did not run\n' >&2; return 1; }
  "$@" >"$reply" || status=$?
  if (( status == 0 )) && ! python3 -c '
import json, sys
d = json.load(open(sys.argv[1]))
sys.exit(0 if isinstance(d, dict) and d.get("ok") is True else 1)' "$reply" 2>/dev/null; then
    status=2
  fi
  if (( status != 0 )); then
    printf 'dcstore did not answer ok (status %d): ' "$status" >&2
    cat "$reply" >&2
    rm -f "$reply"
    return "$status"
  fi
  cat "$reply"
  rm -f "$reply"
}

# gate_seed_task <dcstore> <db> <task-id>
#
# Makes <task-id> a ready workbench item of the local repository in <db>, the
# way DevCouncil's own testsupport.SeedTask does, so it can be leased. Since
# store schema 10 a task that is not a workbench item of the repository is
# refused at acquire, so a gate that acquires a lease on a made-up id has to
# seed it first. Every call goes through gate_store_ok: a seed the store
# declined must not look like a seed.
gate_seed_task() {
  local bin="$1" db="$2" id="$3"
  gate_store_ok "$bin" --db "$db" local-repository >/dev/null || return $?
  gate_store_ok "$bin" --db "$db" work --method items.put --input \
    "{\"request_id\":\"seed-${id}\",\"id\":\"${id}\",\"expected_revision\":0,\"title\":\"${id}\",\"status\":\"ready\",\"repository_ids\":[\"this-repo\"],\"primary_repository_id\":\"this-repo\",\"scope\":{}}" \
    >/dev/null
}

# gate_count_passes <module-dir> <grep-pattern> <go test args…>
#
# Runs `go test -count=1 -v <args>` in the module, and prints how many output
# lines match the pattern. A failing run is status 2 with its output on stderr:
# a failed subtest must never be one fewer PASS line in a count that is still
# over its floor.
gate_count_passes() {
  local dir="$1" pattern="$2" out status=0 n
  shift 2
  out="$(mktemp)"
  (cd "$dir" && go test -count=1 -v "$@") >"$out" 2>&1 || status=$?
  if (( status != 0 )); then
    printf 'go test %s exited %d:\n' "$*" "$status" >&2
    tail -n 200 "$out" >&2
    rm -f "$out"
    return 2
  fi
  n="$(grep -c "$pattern" "$out")" || n=0
  rm -f "$out"
  printf '%s' "$n"
}

# gate_go_test_json <module-dir> <out.json> <go test args…>
#
# One instrumented run of the whole suite, as JSON events, so the pass verdict,
# the skip report and the cross-boundary counts all read the same execution.
# A failing run prints the output of every failed package, bounded, and is
# status 2.
gate_go_test_json() {
  local dir="$1" json="$2" status=0 err
  shift 2
  err="$(mktemp)"
  (cd "$dir" && go test -json "$@") >"$json" 2>"$err" || status=$?
  if (( status != 0 )); then
    python3 - "$json" <<'PY' >&2
import json, re, sys
failed, tests, out, by_test = set(), [], [], {}
# go test kills a package binary that outlives -timeout with "panic: test timed
# out after 20m0s" and lists what was running. That is a different finding from
# an assertion failure (a hang, or a host too loaded to finish), so it is named
# as one rather than left as the tail of an unlabelled FAIL.
timed_out, running = {}, {}
TIMEOUT = re.compile(r"^panic: test timed out after (\S+)")
RUNNING = re.compile(r"^\t\t(\S+) \(")
for line in open(sys.argv[1], errors="replace"):
    line = line.strip()
    if not line.startswith("{"):
        continue
    try:
        e = json.loads(line)
    except ValueError:
        continue
    pkg, test, action = e.get("Package"), e.get("Test"), e.get("Action")
    if action == "fail" and not test:
        failed.add(pkg)
    if action == "fail" and test:
        tests.append((pkg, test))
    if action == "output":
        text = e.get("Output", "")
        m = TIMEOUT.search(text)
        if m:
            timed_out[pkg] = m.group(1)
        m = RUNNING.match(text)
        if m and pkg in timed_out:
            running.setdefault(pkg, [])
            if m.group(1) not in running[pkg]:
                running[pkg].append(m.group(1))
        out.append((pkg, e.get("Output", "")))
        if test:
            by_test.setdefault((pkg, test), []).append(e.get("Output", ""))
# A package's own output is dominated by whatever test ran last, so a failure
# is read from the failing test's output. Packages that failed without a
# failing test (build error, panic, timeout) fall back to their tail.
for pkg, after in timed_out.items():
    names = ", ".join(running.get(pkg, [])) or "none named"
    print("TIMED OUT, not an assertion failure: %s was killed by go test -timeout after %s; running when it fired: %s" % (pkg, after, names))
    failed.add(pkg)
with_tests = {pkg for pkg, _ in tests}
shown = [text for pkg, text in out if pkg in failed and pkg not in with_tests]
print("".join(shown[-400:]), end="")
for pkg, test in tests[:20]:
    print("--- failed %s.%s (last 60 output lines):" % (pkg, test))
    print("".join(by_test.get((pkg, test), [])[-60:]), end="")
if len(tests) > 20:
    print("... %d more failed tests not shown" % (len(tests) - 20))
if tests:
    print("failed tests:")
    print("\n".join("  " + pkg + "." + test for pkg, test in tests[:50]))
if timed_out:
    print("%d package(s) timed out; %d test(s) failed an assertion" % (len(timed_out), len(tests)))
PY
    tail -n 50 "$err" >&2
    printf 'go test -json exited %d\n' "$status" >&2
    rm -f "$err"
    return 2
  fi
  rm -f "$err"
}

# gate_go_json_report <events.json> <package-path-suffix…>
#
# Reads a `go test -json` stream and prints:
#   observed <n>        test results seen (pass, fail or skip)
#   ran <suffix> <n>    top-level tests that passed in the package ending so
#   skip <pkg>.<test>   one line per skipped test
gate_go_json_report() {
  python3 - "$@" <<'PY'
import json, sys
path, suffixes = sys.argv[1], sys.argv[2:]
observed = 0
skips = []
ran = {s: 0 for s in suffixes}
for line in open(path, errors="replace"):
    line = line.strip()
    if not line.startswith("{"):
        continue
    try:
        e = json.loads(line)
    except ValueError:
        continue
    test, action, pkg = e.get("Test"), e.get("Action"), e.get("Package", "")
    if not test:
        continue
    if action in ("pass", "fail", "skip"):
        observed += 1
    if action == "skip":
        skips.append(pkg + "." + test)
    if action == "pass" and "/" not in test:
        for s in suffixes:
            if pkg.endswith(s):
                ran[s] += 1
print("observed", observed)
for s in suffixes:
    print("ran", s, ran[s])
for name in skips:
    print("skip", name)
PY
}

# gate_deps_list <module-dir> <outfile>
#
# `go list -deps ./...` for the environment the caller has set. Status 2 when
# it fails or lists nothing: an empty list passes every allowlist.
gate_deps_list() {
  local dir="$1" out="$2" err status=0
  err="$(mktemp)"
  (cd "$dir" && go list -deps ./...) >"$out" 2>"$err" || status=$?
  if (( status != 0 )); then
    printf 'go list -deps exited %d:\n' "$status" >&2
    tail -n 50 "$err" >&2
    rm -f "$err"
    return 2
  fi
  rm -f "$err"
  if [[ ! -s "$out" ]]; then
    printf 'go list -deps listed no packages\n' >&2
    return 2
  fi
}

# gate_deps_unexpected <deps-file> <allowed-regex>
#
# The external packages in a `go list -deps` listing that the allowlist does
# not name. The module itself is a dotted path, so it is excluded explicitly;
# the allowlist is for external packages. `grep` exits 1 for "nothing left",
# which here is the good answer, and is the only status it is allowed to hide.
gate_deps_unexpected() {
  local file="$1" allowed="$2"
  grep -E '^[a-z0-9-]+\.[a-z]+/' "$file" \
    | grep -v '^crypto/internal' \
    | grep -v '^github\.com/bharathvbcr/Manvi/manvi\(/\|$\)' \
    | grep -Ev "$allowed" || true
}

# gate_debt_ratchet <module-dir> <golangci config> <counts-file>
#
# Runs the debt lint set and compares its per-linter counts to the recorded
# ones. Prints `REGRESSED <linter: a -> b …>` and `IMPROVED <…>` lines. Status 2
# when the run could not be trusted: golangci-lint exits 0 (clean) or 1
# (findings) and anything else is a failure to run, and a `typecheck` finding
# is the linter reporting that it could not load a package, in which case every
# real linter's count is zero by omission and reads as debt paid off.
gate_debt_ratchet() {
  local dir="$1" config="$2" counts="$3" json err status=0 totals linter recorded now regressed="" improved=""
  json="$(mktemp)"
  err="$(mktemp)"
  (cd "$dir" && golangci-lint run --config "$config" \
      --output.json.path="$json" --output.text.path= ./...) >/dev/null 2>"$err" || status=$?
  if (( status > 1 )); then
    printf 'golangci-lint exited %d, which is a failure to run rather than a finding:\n' "$status" >&2
    tail -n 30 "$err" >&2
    rm -f "$json" "$err"
    return 2
  fi
  rm -f "$err"
  if [[ ! -s "$json" ]]; then
    printf 'the debt lint run produced no report; the ratchet has nothing to compare\n' >&2
    rm -f "$json"
    return 2
  fi
  totals="$(python3 - "$json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
rep_err = (d.get("Report") or {}).get("Error")
if rep_err:
    print("error", rep_err)
counts = {}
for i in d.get("Issues") or []:
    counts[i["FromLinter"]] = counts.get(i["FromLinter"], 0) + 1
for k, v in sorted(counts.items()):
    print(k, v)
PY
)" || { rm -f "$json"; printf 'the debt lint report is not parseable JSON\n' >&2; return 2; }
  rm -f "$json"
  if grep -qE '^(typecheck|error) ' <<<"$totals"; then
    printf 'the debt lint run could not load the packages it was asked about, so its counts mean nothing:\n' >&2
    grep -E '^(typecheck|error) ' <<<"$totals" >&2
    return 2
  fi
  while read -r linter recorded; do
    [[ -n "$linter" ]] || continue
    now="$(awk -v l="$linter" '$1 == l { print $2 }' <<<"$totals")"
    now="${now:-0}"
    if (( now > recorded )); then
      regressed="${regressed} ${linter}: ${recorded} -> ${now}"
    elif (( now < recorded )); then
      improved="${improved} ${linter}: ${recorded} -> ${now}"
    fi
  done < <(grep -E '^[a-z]+ [0-9]+$' "$counts")
  [[ -z "$regressed" ]] || printf 'REGRESSED%s\n' "$regressed"
  [[ -z "$improved" ]] || printf 'IMPROVED%s\n' "$improved"
}

# nilaway_list <findings-file> <module-dir>
#
# One line per finding: where it is dereferenced, then where the nil comes from
# and why. Sorted by file and line, and bounded to NILAWAY_LIST_MAX lines (400),
# saying how many of how many it showed when it cut.
nilaway_list() {
  awk -v root="$(cd "$2" && pwd -P)/" '
    function short(path) { return index(path, root) == 1 ? substr(path, length(root) + 1) : path }
    function flush() { if (loc != "") print substr(loc "  " why, 1, 240); loc = ""; why = ""; n = 0 }
    /^[^\t ].*Potential nil panic detected/ {
      flush(); loc = $0; sub(/: [^:]*Potential nil panic detected.*/, "", loc); sub(/: error$/, "", loc)
      sub(/:[0-9]+$/, "", loc); loc = short(loc); next
    }
    /^\t- / { if (++n == 1) { why = $0; sub(/^\t- /, "", why) } next }
    /^\t\t/ { if (n == 1) { rest = $0; sub(/^[\t ]+(- )?/, "", rest); why = why " " rest } next }
    END { flush() }
  ' "$1" | LC_ALL=C sort -t: -k1,1 -k2,2n -k3 | awk -v max="${NILAWAY_LIST_MAX:-400}" '
    NR <= max { print "      " $0 }
    END { if (NR > max) printf "      shown %d of %d findings\n", max, NR }'
}

# gate_nilaway_count <module-dir> <include-pkgs> [<ceiling>]
#
# Prints how many potential nil panics nilaway found. Status 2 when its output
# says it did not analyse everything. nilaway exits non-zero for findings and
# for load failures alike, so the status cannot tell them apart; the output can.
# A finding is one column-0 line naming "Potential nil panic detected" with
# tab-indented detail under it, and a finding that shares its nil source with
# others is followed by a "(Same nil source could also cause …)" summary line.
# Any other column-0 line is a compiler error, an
# "analysis skipped due to errors in package", or a "failed prerequisites" —
# a package that dropped out of the run, whose findings are then missing from a
# count that is only ever compared with `<=`.
# Above a given ceiling it also lists the findings on stderr, so that a refused
# run says where they are.
gate_nilaway_count() {
  local dir="$1" include="$2" ceiling="${3:-}" raw out status=0 stray found tab=$'\t'
  raw="$(mktemp)"
  out="$(mktemp)"
  (cd "$dir" && nilaway -include-pkgs="$include" ./...) >"$raw" 2>&1 || status=$?
  # 0 is clean, 1 and 3 are findings or load failures; the output below tells
  # those apart. Anything else is nilaway not running.
  if (( status != 0 && status != 1 && status != 3 )); then
    printf 'nilaway exited %d, which is a failure to run:\n' "$status" >&2
    tail -n 20 "$raw" >&2
    rm -f "$raw" "$out"
    return 2
  fi
  sed -E 's/\x1b\[[0-9;]*m//g' "$raw" >"$out"
  rm -f "$raw"
  if [[ ! -s "$out" ]]; then
    printf 'nilaway produced no output at all; the ceiling has nothing to compare\n' >&2
    rm -f "$out"
    return 2
  fi
  stray="$(grep -vE "^(${tab}| *\$)|Potential nil panic detected|^\(Same nil source could also cause" "$out" | head -n 5 || true)"
  if [[ -n "$stray" ]]; then
    printf 'nilaway did not analyse everything; the count would be a lower bound:\n%s\n' "$stray" >&2
    rm -f "$out"
    return 2
  fi
  found="$(grep -c 'Potential nil panic detected' "$out")" || found=0
  if [[ -n "$ceiling" ]] && (( found > ceiling )); then
    nilaway_list "$out" "$dir" >&2
  fi
  rm -f "$out"
  if (( found == 0 )); then
    printf 'nilaway output matched no known shape; the count would be meaningless\n' >&2
    return 2
  fi
  printf '%s' "$found"
}

# crates_target_dir
#
# Prints where cargo puts what it builds in crates/: CARGO_TARGET_DIR when set,
# resolved against crates/ when relative (cargo runs there and resolves a
# relative value against its working directory), and crates/target otherwise.
# A lane exports its own CARGO_TARGET_DIR (one target directory per lane); a gate
# that assumed crates/target then found no dcstore after a build that had
# succeeded, and failed with "No such file or directory".
crates_target_dir() {
  local dir="${CARGO_TARGET_DIR:-}"
  if [[ -z "$dir" ]]; then
    printf 'crates/target\n'
  elif [[ "$dir" == /* ]]; then
    printf '%s\n' "$dir"
  else
    printf 'crates/%s\n' "$dir"
  fi
}
