// The invariant every gate in verify.sh owes: a gate that could not run is never
// reported the way a gate that ran and passed is. For each gate this file makes
// the tool unable to run (missing from PATH, exiting 127, a `go list` that
// fails, a package that does not load, a run that produced nothing) and checks
// that verify.sh either FAILS or names the gate under "did not run".
//
// It runs the real step bodies, not a copy of them: each segment is cut out of
// verify.sh between two `step` markers and executed in a scratch tree against
// stub tools on a restricted PATH. A segment boundary that moved is a failure
// here, so the test cannot silently stop covering a step.
import { test } from "node:test";
import assert from "node:assert/strict";
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, symlinkSync, writeFileSync } from "node:fs";
import { spawnSync } from "node:child_process";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { compare, parseVerdict } from "./check-verify-gaps.mjs";

const HERE = path.dirname(fileURLToPath(import.meta.url));
const VERIFY = readFileSync(path.join(HERE, "..", "verify.sh"), "utf8").split("\n");
// The nilaway stub's "over" case must report more findings than verify.sh's
// real ceiling, so the ceiling is read from verify.sh rather than restated
// here. A literal 99 was "over" only while the ceiling was 70: when the
// ceiling was raised to the measured 226 the case stopped exercising the
// refusal it is named for.
const NILAWAY_CEILING = (() => {
  const m = VERIFY.join("\n").match(/^\s*nilaway_max=(\d+)\s*$/m);
  if (!m) throw new Error("verify.sh no longer sets nilaway_max; the nilaway ceiling case has nothing to exceed");
  return Number(m[1]);
})();
const SCRIPTS = HERE;

// The leg region wrappers verify.sh puts around groups of steps. They select
// which leg a step belongs to and carry no behaviour of their own, and a segment
// that spans a region boundary would otherwise contain half a wrapper — an `fi`
// for an `if` it never saw. Only these exact lines are dropped, so the step
// bodies this test exists to run are executed as written; scripts/verify-lib.test.mjs
// is what checks the wrappers themselves.
const REGION_WRAPPER = /^(if leg_runs [a-z-]+; then|fi # end leg [a-z-]+)$/;

/** Lines from the `step` titled `from` up to (not including) the one titled `to`. */
function segment(from, to) {
  const find = (title) => {
    const i = VERIFY.findIndex((l) => l.startsWith(`step "${title}`));
    assert.ok(i >= 0, `verify.sh no longer has a step titled "${title}"; update this test's segments`);
    return i;
  };
  return VERIFY.slice(find(from), find(to)).filter((l) => !REGION_WRAPPER.test(l)).join("\n");
}
const PRELUDE_END = VERIFY.findIndex((l) => l.startsWith("in_manvi()"));
assert.ok(PRELUDE_END > 0, "verify.sh no longer defines in_manvi()");
const PRELUDE = VERIFY.slice(0, PRELUDE_END + 1).join("\n");
const VERDICT = VERIFY.slice(VERIFY.findIndex((l) => l.startsWith("VERDICT_REACHED=1"))).join("\n");

const SEGMENTS = {
  test: segment("Go — test", "Go — host-plane black-box fault harness"),
  faultharness: segment("Go — host-plane black-box fault harness", "Go — module files are tidy"),
  surface: segment("Go — module files are tidy", "Rust — format"),
  rust: segment("Rust — format", "Rust — DevCouncil host"),
  commandgate: segment("Command gate — verdicts match what the shell actually writes", "Docs — mermaid blocks parse with the real grammar"),
  bunaudit: segment("Docs tooling — supply chain", "Brand — the published mark is the drawn mark"),
  consumers: segment("Consumers — Jarvis builds and vets against this checkout", "Provider wire contracts"),
  bench: segment("Bench — instrument, statistics and cell assembly", "Bench — Python lint"),
};

// ---------------------------------------------------------------- stubs

const STUBS = {
  // Behaviour is chosen per scenario by environment variables, so one stub
  // serves the healthy control and every way of failing.
  go: String.raw`
# hosttelemetry/ is a module of its own that verify.sh enters with cd; a fault
# injected there applies only to go run inside that directory.
if [ "\${PWD##*/}" = hosttelemetry ]; then
  [ "\${GO_HOSTTELEMETRY:-ok}" = 127 ] && exit 127
  [ "\${GO_HOSTTELEMETRY:-ok}" = testfail ] && [ "$1" = test ] && { echo "--- FAIL: TestSampler" >&2; exit 1; }
fi
case "$1" in
  list)
    [ "\${GO_LIST:-ok}" = 127 ] && exit 127
    [ "\${GO_LIST:-ok}" = fail ] && { echo "go: updates to go.mod needed" >&2; exit 1; }
    [ "\${GO_LIST:-ok}" = empty ] && exit 0
    printf '%s\n' fmt github.com/bharathvbcr/Manvi/manvi/llm github.com/awnumar/memguard golang.org/x/sys/unix github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gate
    [ "\${CGO_ENABLED:-0}" = 1 ] && [ "\${GO_LIST_NO_GUSSET:-}" != 1 ] && echo github.com/bharathvbcr/gusset
    exit 0 ;;
  mod)
    [ "\${GO_TIDY:-ok}" = 127 ] && exit 127
    [ "\${GO_TIDY:-ok}" = diff ] && { echo "-	golang.org/x/sys v0.1.0"; exit 1; }
    exit 0 ;;
  tool) echo "total:	(statements)	91.0%"; exit \${GO_COVER_STATUS:-0} ;;
  build|vet)
    [ "\${GO_BUILD:-ok}" = fail ] && { echo "undefined: workflow.Removed" >&2; exit 1; }
    # check-consumers.sh runs what it builds, so a binary it asks for by name
    # has to exist: one that listens on a socket, and one that refuses the
    # module until it is trusted and then answers four requests.
    while [ $# -gt 1 ]; do [ "$1" = -o ] && break; shift; done
    case "\${2##*/}" in
      jarvis) cat >"$2" <<'JARVIS'
#!/usr/bin/env bash
if [ "$2" = -h ]; then [ "\${JARVIS_LIVE:-ok}" = none ] || echo "  -idle-exit duration"; exit 0; fi
[ "\${JARVIS_LIVE:-ok}" = fail ] && { echo "listen: refused" >&2; exit 1; }
exec python3 -c 'import signal, socket, sys
s = socket.socket(socket.AF_UNIX); s.bind(sys.argv[1]); s.listen(); signal.pause()' "$3"
JARVIS
      ;;
      manvi) cat >"$2" <<'MANVI'
#!/usr/bin/env bash
if [ -z "\${MANVI_MCP_TRUST:-}" ] && [ "\${MANVI_LIVE:-ok}" != trusting ]; then
  printf 'untrusted module sha256:%064d\n' 0 >&2; exit 1
fi
refusal=E_AGENT_REFUSED; [ "\${MANVI_LIVE:-ok}" = admits ] && refusal=E_BAD_PARAMS
cat >/dev/null
echo '{"id":"1","ok":true,"result":{"ops":["jarvis.catalog.list","jarvis.doctor"]}}'
echo '{"id":"2","ok":true,"result":{"entries":[]}}'
echo '{"id":"3","ok":true,"result":{"job_id":"j"}}'
echo '{"id":"4","ok":false,"error":{"code":"'$refusal'"}}'
MANVI
      ;;
      *) exit 0 ;;
    esac
    chmod +x "$2"
    exit 0 ;;
  run)
    [ "\${GO_DOCGEN:-ok}" = 127 ] && exit 127
    [ "\${GO_DOCGEN:-ok}" = differ ] && { echo "docgen: 1 file(s) out of date" >&2; exit 1; }
    echo "docgen: ok"
    exit 0 ;;
  test)
    all="$*"
    if [[ "$all" == *-json* ]]; then
      [ "\${GO_TEST:-ok}" = 127 ] && exit 127
      [ "\${GO_TEST:-ok}" = fail ] && { echo '{"Action":"fail","Package":"x/manvi/llm","Test":"TestA"}'; echo '{"Action":"fail","Package":"x/manvi/llm"}'; exit 1; }
      [ "\${GO_TEST:-ok}" = silent ] && exit 0
      for a in "$@"; do case "$a" in -coverprofile=*) printf 'mode: set\nx.go:1.1,2.2 1 1\n' > "\${a#-coverprofile=}" ;; esac; done
      for p in devcouncil serve; do for i in 1 2 3 4 5 6; do echo '{"Action":"pass","Package":"x/manvi/'$p'","Test":"T'$i'"}'; done; done
      exit 0
    fi
    case "$all" in
      *TestGeneratedCommands*)
        [ "\${GO_GATE:-ok}" = 127 ] && exit 127
        [ "\${GO_GATE:-ok}" = fail ] && { echo "--- FAIL: TestGenerated"; exit 1; }
        echo "--- PASS: TestGeneratedCommandsNeverOutrunTheirOwnWriteVerdict"; echo "400 generated command lines: 0 refused"; exit 0 ;;
      *TestCommandVerdict*)
        [ "\${GO_GATE:-ok}" = 127 ] && exit 127
        for i in $(seq 1 70); do echo "    --- PASS: Case/c$i"; done
        [ "\${GO_GATE:-ok}" = fail ] && { echo "    --- FAIL: Case/broken"; exit 1; }
        [ "\${GO_GATE:-ok}" = few ] && { :; }
        exit 0 ;;
      *TestParityCounts*)
        [ "\${GO_DOCS:-ok}" = 127 ] && exit 127
        n=14; [ "\${GO_DOCS:-ok}" = few ] && n=3
        for i in $(seq 1 $n); do echo "--- PASS: TestDoc$i"; done
        [ "\${GO_DOCS:-ok}" = fail ] && { echo "--- FAIL: TestDocX"; exit 1; }
        exit 0 ;;
      *TestServeHostPlaneDocMatchesGenerator*)
        [ "\${GO_SERVE_DOC:-ok}" = 127 ] && exit 127
        [ "\${GO_SERVE_DOC:-ok}" = fail ] && { echo "--- FAIL: TestServeHostPlaneDocMatchesGenerator"; exit 1; }
        body="# Serve host plane (generated)"; [ "\${GO_SERVE_DOC:-ok}" = differ ] && body="# Serve host plane (drifted)"
        printf '%s\n' "$body" > "$MANVI_SERVE_DOCS_OUT"
        exit 0 ;;
    esac
    exit 0 ;;
esac
exit 0
`,
  golangci: String.raw`
debt=0; for a in "$@"; do [[ "$a" == *golangci-debt.yml ]] && debt=1; done
mode="\${LINT_ENFORCED:-ok}"; [ $debt = 1 ] && mode="\${LINT_DEBT:-ok}"
out=""; for a in "$@"; do case "$a" in --output.json.path=*) out="\${a#--output.json.path=}" ;; esac; done
case "$mode" in
  127) exit 127 ;;
  1) echo "findings" >&2; exit 1 ;;
  typecheck)
    [ -n "$out" ] && echo '{"Issues":[{"FromLinter":"typecheck","Text":"could not import cmp (export data version 5)"}],"Report":{}}' > "$out"
    exit 3 ;;
  typecheck-exit1)
    [ -n "$out" ] && echo '{"Issues":[{"FromLinter":"typecheck","Text":"could not import cmp"}],"Report":{}}' > "$out"
    exit 1 ;;
  empty) exit 0 ;;
  regress)
    [ -n "$out" ] && python3 -c 'import json,sys; print(json.dumps({"Issues":[{"FromLinter":"gosec"}]*9999,"Report":{}}))' > "$out"
    exit 1 ;;
  ok) [ -n "$out" ] && echo '{"Issues":[],"Report":{}}' > "$out"; exit 0 ;;
esac
`,
  govulncheck: String.raw`
[ "\${VULN:-ok}" = 127 ] && exit 127
[ "\${VULN:-ok}" = fail ] && { echo "Vulnerability #1" >&2; exit 3; }
exit 0
`,
  nilaway: String.raw`
case "\${NILAWAY:-ok}" in
  127) exit 127 ;;
  empty) exit 0 ;;
  crash) echo "fatal error" >&2; exit 2 ;;
  partial)
    printf 'a.go:3:4: \033[31merror:\033[0m Potential nil panic detected. Observed nil flow\n\tfrom x\n'
    echo 'b/b.go:1:1: analysis skipped due to errors in package' ; exit 3 ;;
  over)
    for i in $(seq 1 ${NILAWAY_CEILING + 1}); do printf 'a.go:%s:4: \033[31merror:\033[0m Potential nil panic detected. Observed nil flow\n\t- src.go:%s:1: read from field x\n' $i $i; done; exit 3 ;;
  ok) for i in 1 2 3; do printf 'a.go:%s:4: \033[31merror:\033[0m Potential nil panic detected. Observed nil flow\n\tfrom x\n' $i; done; exit 3 ;;
esac
`,
  cargo: String.raw`
[ "\${CARGO:-ok}" = 127 ] && exit 127
case "$1" in
  fmt) [ "\${CARGO:-ok}" = fmt ] && { echo "Diff in platform.rs"; exit 1; }; exit 0 ;;
  clippy) [ "\${CARGO:-ok}" = clippy ] && exit 101; exit 0 ;;
  test)
    n=40; [ "\${CARGO:-ok}" = zero ] && n=0
    echo "test result: ok. $n passed; 0 failed; 0 ignored"; [ "\${CARGO:-ok}" = testfail ] && exit 101; exit 0 ;;
  audit)
    [ "\${AUDIT:-ok}" = fail ] && exit 1
    [ "\${AUDIT:-ok}" = native ] && [ "\${PWD##*/}" = native ] && exit 1
    [ "\${AUDIT:-ok}" = unsound ] && [[ " $* " == *" --deny unsound "* ]] && { echo "Warning: unsound" >&2; exit 1; }
    exit 0 ;;
esac
exit 0
`,
  "cargo-audit": String.raw`exit 0`,
  node: String.raw`exit 0`,
  bun: String.raw`[ "\${BUN:-ok}" = fail ] && exit 1; exit 0`,
  // Every bench suite: a summary line with its count, and, when asked, the line
  // a suite prints for a claim it could not check on this host. Also handles
  // the host-plane fault harness invocation in SEGMENTS.faultharness.
  python3: String.raw`
if [[ "$1" == *host_plane_fault_harness.py ]]; then
  [ "\${FAULT_HARNESS:-ok}" = 127 ] && exit 127
  [ "\${FAULT_HARNESS:-ok}" = fail ] && { echo "fault-harness [kill]: FAIL" >&2; exit 1; }
  echo "fault-harness [stdio_smoke]: PASS in 1.0ms"
  exit 0
fi
[ "\${BENCH_GAP:-}" = 1 ] && [ "$1" = stress_test.py ] && echo "NOT COVERED: C6 fork denial — no filter here"
echo "100 passed, 0 failed"
exit 0
`,
};

const ENGINE_STUB = "#!/usr/bin/env bash\necho 'export CGO_ENABLED=1'\n";

/**
 * Runs `segments` of the real verify.sh, then its verdict block, in a scratch
 * tree, with `tools` (names from STUBS) on a PATH that otherwise holds only
 * system utilities. Returns the exit status and combined output.
 * `omit` names top-level directories of the real tree to leave out of the
 * scratch tree, to show that a step whose target is missing does not pass.
 */
function runGate(segments, tools, env = {}, { omit = [] } = {}) {
  const base = mkdtempSync(path.join(tmpdir(), "gate-e2e-"));
  const root = path.join(base, "Manvi");
  mkdirSync(path.join(root, "manvi"), { recursive: true });
  mkdirSync(path.join(root, "crates"), { recursive: true });
  mkdirSync(path.join(root, "native"), { recursive: true });
  mkdirSync(path.join(root, "bench", "paper"), { recursive: true });
  // The standalone Go module verify.sh vets and tests from inside its own
  // directory; the go stub stands in for the toolchain there.
  if (!omit.includes("hosttelemetry")) mkdirSync(path.join(root, "hosttelemetry"), { recursive: true });
  mkdirSync(path.join(base, "DevCouncil", "backend", "go_orchestrator", "gate"), { recursive: true });
  symlinkSync(SCRIPTS, path.join(root, "scripts"));
  writeFileSync(path.join(root, "manvi", ".golangci-debt.counts"), "gosec 255\nnoctx 21\n");
  writeFileSync(
    path.join(root, "manvi", "go.mod"),
    `module github.com/bharathvbcr/Manvi/manvi\n\ngo ${MANVI_GO_VERSION}\n`,
  );
  mkdirSync(path.join(root, "docs"), { recursive: true });
  writeFileSync(path.join(root, "docs", "SERVE_HOST_PLANE.md"), "# Serve host plane (generated)\n");
  mkdirSync(path.join(base, "DevCouncil", "rust", "gusset-engine"), { recursive: true });
  const engine = path.join(base, "DevCouncil", "rust", "gusset-engine", "cgo-env.sh");
  writeFileSync(engine, ENGINE_STUB);
  chmodSync(engine, 0o755);

  const bin = path.join(base, "bin");
  mkdirSync(bin);
  const names = { go: "go", golangci: "golangci-lint", govulncheck: "govulncheck", nilaway: "nilaway", cargo: "cargo", "cargo-audit": "cargo-audit", bun: "bun", python3: "python3", node: "node" };
  for (const tool of tools) {
    const file = path.join(bin, names[tool]);
    writeFileSync(file, `#!/usr/bin/env bash\n${STUBS[tool].replaceAll("\\${", "${")}\n`);
    chmodSync(file, 0o755);
  }
  const script = [PRELUDE, ...segments, VERDICT].join("\n");
  writeFileSync(path.join(root, "verify.sh"), script);
  const run = spawnSync("bash", [path.join(root, "verify.sh")], {
    encoding: "utf8",
    cwd: root,
    env: { PATH: `${bin}:/usr/bin:/bin`, HOME: base, TMPDIR: base, ...env },
    timeout: 60000,
  });
  const out = `${run.stdout}${run.stderr}`.replace(/\x1b\[[0-9;]*m/g, "");
  return { status: run.status, out };
}

/** A gate that could not run is a failure, or it is named under "did not run". */
function assertNotAPass(run, why, { named } = {}) {
  // GATE_E2E_SHOW=1 prints the reason each injected fault was refused, so a
  // failure that is the harness's own fault cannot pass for the gate's.
  if (process.env.GATE_E2E_SHOW === "1") {
    const lines = run.out.split("\n").filter((l) => /FAIL|NOT COVERED|INCOMPLETE|could not|exited|did not/.test(l));
    console.log(`### ${why}\n${lines.slice(0, 4).join("\n")}`);
  }
  assert.doesNotMatch(run.out, /PASS all gates/, `${why}: reported a clean pass\n${run.out}`);
  if (run.status === 0) {
    assert.match(run.out, /PASS with gates that did not run:/, `${why}: exited 0 without naming a gap\n${run.out}`);
    if (named) assert.match(run.out, named, `${why}: the gap is not named\n${run.out}`);
  } else {
    assert.match(run.out, /FAIL|INCOMPLETE/, `${why}: nonzero exit with no explanation\n${run.out}`);
  }
}

const ALL = ["go", "golangci", "govulncheck", "nilaway", "node"];

// ---------------------------------------------------------------- controls

test("control: with every tool healthy the surface steps pass, so a failure below is the injected fault", () => {
  const run = runGate([SEGMENTS.surface], ALL);
  assert.equal(run.status, 0, run.out);
  assert.match(run.out, /PASS all gates/);
});

test("control: the test and command-gate segments pass against a healthy stub", () => {
  const tested = runGate([SEGMENTS.test], ["go"]);
  assert.equal(tested.status, 0, tested.out);
  assert.match(tested.out, /covered: hosttelemetry vet/);
  const run = runGate([SEGMENTS.commandgate], ["go"]);
  assert.equal(run.status, 0, run.out);
});

test("control: the rust segment passes against a healthy cargo", () => {
  const run = runGate([SEGMENTS.rust], ["cargo", "cargo-audit"]);
  assert.equal(run.status, 0, run.out);
});

// ---------------------------------------------------------------- go list, tidy

for (const [mode, desc] of [
  ["fail", "go list exits 1"],
  ["127", "go list exits 127"],
  ["empty", "go list exits 0 and lists nothing"],
]) {
  test(`dependency surface: ${desc}`, () => {
    assertNotAPass(runGate([SEGMENTS.surface], ALL, { GO_LIST: mode }), desc);
    assert.notEqual(runGate([SEGMENTS.surface], ALL, { GO_LIST: mode }).status, 0);
  });
}

test("dependency surface: a cgo graph without the gusset engine is not the shipped configuration", () => {
  const run = runGate([SEGMENTS.surface], ALL, { GO_LIST_NO_GUSSET: "1" });
  assert.notEqual(run.status, 0, run.out);
});

for (const mode of ["diff", "127"]) {
  test(`go mod tidy -diff: ${mode}`, () => {
    const run = runGate([SEGMENTS.surface], ALL, { GO_TIDY: mode });
    assert.notEqual(run.status, 0, run.out);
    assertNotAPass(run, `go mod tidy ${mode}`);
  });
}

// ---------------------------------------------------------------- lint, vuln, nilaway

for (const [env, desc] of [
  [{ LINT_ENFORCED: "127" }, "golangci-lint (enforced set) exits 127"],
  [{ LINT_ENFORCED: "1" }, "golangci-lint (enforced set) reports findings"],
  [{ LINT_DEBT: "127" }, "golangci-lint (debt) exits 127"],
  [{ LINT_DEBT: "typecheck" }, "golangci-lint (debt) can load no package and exits 3 with a typecheck report"],
  [{ LINT_DEBT: "typecheck-exit1" }, "golangci-lint (debt) exits 1 with only a typecheck report"],
  [{ LINT_DEBT: "empty" }, "golangci-lint (debt) writes no report"],
  [{ LINT_DEBT: "regress" }, "golangci-lint (debt) regressed"],
  [{ VULN: "127" }, "govulncheck exits 127"],
  [{ VULN: "fail" }, "govulncheck finds a vulnerability"],
  [{ NILAWAY: "127" }, "nilaway exits 127"],
  [{ NILAWAY: "empty" }, "nilaway prints nothing"],
  [{ NILAWAY: "crash" }, "nilaway crashes"],
  [{ NILAWAY: "partial" }, "nilaway loses a package beside a real finding"],
  [{ NILAWAY: "over" }, "nilaway is above its ceiling"],
]) {
  test(`analysis: ${desc}`, () => {
    const run = runGate([SEGMENTS.surface], ALL, env);
    assert.notEqual(run.status, 0, `${desc}\n${run.out}`);
    assertNotAPass(run, desc);
  });
}

test("analysis: a nilaway refusal says where every finding is", () => {
  const over = NILAWAY_CEILING + 1;
  const run = runGate([SEGMENTS.surface], ALL, { NILAWAY: "over" });
  assert.notEqual(run.status, 0, run.out);
  const listed = [...run.out.matchAll(/^ {6}a\.go:(\d+) {2}src\.go:(\d+):1: read from field x$/gm)];
  assert.deepEqual(
    listed.map((m) => [Number(m[1]), Number(m[2])]),
    Array.from({ length: over }, (_, i) => [i + 1, i + 1]),
    run.out,
  );
  assert.doesNotMatch(run.out, /shown \d+ of/);
});

test("analysis: a nilaway list that is cut says how much of it was shown", () => {
  const run = runGate([SEGMENTS.surface], ALL, { NILAWAY: "over", NILAWAY_LIST_MAX: "3" });
  assert.equal([...run.out.matchAll(/^ {6}a\.go:\d+ /gm)].length, 3, run.out);
  assert.match(run.out, new RegExp(`shown 3 of ${NILAWAY_CEILING + 1} findings`));
});

for (const [tool, gate, named] of [
  ["golangci", "lint", /golangci-lint is not installed/],
  ["govulncheck", "vulnerabilities", /govulncheck is not installed/],
  ["nilaway", "nil analysis", /nilaway is not installed/],
]) {
  test(`analysis: ${tool} missing from PATH is named, never a clean pass`, () => {
    const run = runGate([SEGMENTS.surface], ALL.filter((t) => t !== tool));
    assertNotAPass(run, `${tool} missing`, { named });
    assert.match(run.out, named);
    // And CI's guard refuses that log outright.
    const log = path.join(mkdtempSync(path.join(tmpdir(), "gate-log-")), "verify.log");
    writeFileSync(log, run.out);
    const guard = spawnSync(path.join(HERE, "check-verify-log.sh"), [log, "ubuntu-latest", "default"], { encoding: "utf8" });
    assert.equal(guard.status, 1, `${gate}: the CI guard accepted a log whose gate did not run\n${guard.stdout}${guard.stderr}`);
  });
}

// ---------------------------------------------------------------- go test

for (const [mode, desc] of [
  ["127", "go test exits 127"],
  ["fail", "a test fails"],
  ["silent", "go test exits 0 having written no events and no coverage profile"],
]) {
  test(`go test: ${desc}`, () => {
    const run = runGate([SEGMENTS.test], ["go"], { GO_TEST: mode });
    assert.notEqual(run.status, 0, run.out);
    assertNotAPass(run, desc);
  });
}

for (const [setup, desc] of [
  [{ env: { GO_HOSTTELEMETRY: "127" } }, "the hosttelemetry module's go exits 127"],
  [{ env: { GO_HOSTTELEMETRY: "testfail" } }, "a hosttelemetry test fails under the race detector"],
  [{ opts: { omit: ["hosttelemetry"] } }, "the hosttelemetry module is missing from the tree"],
]) {
  test(`hosttelemetry: ${desc}`, () => {
    const run = runGate([SEGMENTS.test], ["go"], setup.env ?? {}, setup.opts ?? {});
    assert.notEqual(run.status, 0, run.out);
    assertNotAPass(run, desc);
    assert.doesNotMatch(run.out, /covered: hosttelemetry/, `${desc}: reported hosttelemetry as covered\n${run.out}`);
  });
}

test("go tool cover failing is not a coverage figure", () => {
  const run = runGate([SEGMENTS.test], ["go"], { GO_COVER_STATUS: "2" });
  assert.notEqual(run.status, 0, run.out);
});

// ---------------------------------------------------------------- fault harness

test("fault harness: control — healthy build and harness pass and report coverage", () => {
  const run = runGate([SEGMENTS.faultharness], ["go", "python3"]);
  assert.equal(run.status, 0, run.out);
  assert.match(run.out, /covered: host-plane black-box fault harness/);
  assert.match(run.out, /PASS all gates/);
});

for (const [env, desc] of [
  [{ GO_BUILD: "fail" }, "building manvi for the fault harness fails"],
  [{ FAULT_HARNESS: "fail" }, "the fault harness exits 1"],
  [{ FAULT_HARNESS: "127" }, "the fault harness exits 127"],
]) {
  test(`fault harness: ${desc}`, () => {
    const run = runGate([SEGMENTS.faultharness], ["go", "python3"], env);
    assert.notEqual(run.status, 0, run.out);
    assertNotAPass(run, desc);
    assert.doesNotMatch(run.out, /covered: host-plane black-box fault harness/, `${desc}: reported fault harness as covered\n${run.out}`);
  });
}

// ---------------------------------------------------------------- command gate and docs counts

for (const [env, desc] of [
  [{ GO_GATE: "127" }, "the command-gate differential cannot run (go exits 127)"],
  [{ GO_GATE: "fail" }, "a command-gate subtest fails after 70 others passed"],
  [{ GO_DOCS: "127" }, "the documentation contract cannot run"],
  [{ GO_DOCS: "fail" }, "a documentation contract test fails"],
  [{ GO_DOCS: "few" }, "the documentation contract runs fewer checks than it declares"],
  [{ GO_SERVE_DOC: "127" }, "the SERVE_HOST_PLANE.md generator cannot run"],
  [{ GO_SERVE_DOC: "fail" }, "the SERVE_HOST_PLANE.md generator fails"],
  [{ GO_SERVE_DOC: "differ" }, "docs/SERVE_HOST_PLANE.md differs from the generator"],
  [{ GO_DOCGEN: "127" }, "the dependency/engine doc generator cannot run"],
  [{ GO_DOCGEN: "differ" }, "generated dependency/engine doc blocks differ from the generator"],
]) {
  test(`counted gate: ${desc}`, () => {
    const run = runGate([SEGMENTS.commandgate], ["go"], env);
    assert.notEqual(run.status, 0, run.out);
    assertNotAPass(run, desc);
  });
}

// ---------------------------------------------------------------- rust, bun

for (const [env, desc] of [
  [{ CARGO: "127" }, "cargo exits 127"],
  [{ CARGO: "fmt" }, "native/ is unformatted"],
  [{ CARGO: "clippy" }, "clippy fails"],
  [{ CARGO: "zero" }, "the suites compile in and run zero tests"],
  [{ CARGO: "testfail" }, "cargo test fails"],
  [{ AUDIT: "fail" }, "cargo audit finds a vulnerable crate"],
  // native/ is its own workspace with its own Cargo.lock; auditing crates/ alone
  // left the desktop broker's tree unchecked.
  [{ AUDIT: "native" }, "cargo audit finds a vulnerable crate in native/ only"],
  // cargo audit exits 0 on an unsound advisory unless asked to deny it.
  [{ AUDIT: "unsound" }, "cargo audit finds an unsound crate"],
]) {
  test(`rust: ${desc}`, () => {
    const run = runGate([SEGMENTS.rust], ["cargo", "cargo-audit"], env);
    assert.notEqual(run.status, 0, run.out);
    assertNotAPass(run, desc);
  });
}

test("rust: cargo missing from PATH stops the gate", () => {
  const run = runGate([SEGMENTS.rust], []);
  assert.notEqual(run.status, 0, run.out);
});

test("rust: cargo-audit missing is named", () => {
  const run = runGate([SEGMENTS.rust], ["cargo"]);
  assertNotAPass(run, "cargo-audit missing", { named: /cargo-audit is not installed/ });
});

// An ignore in audit.toml covers every version of a crate, so one that outlived
// its reason would hide a version an update fixes.
test("rust: cargo audit has no exceptions", () => {
  for (const workspace of ["crates", "native"]) {
    assert.equal(existsSync(path.join(HERE, "..", workspace, ".cargo/audit.toml")), false, `${workspace}/ has an exception`);
  }
});

test("bun audit: a failing audit fails and a missing bun is named", () => {
  assert.notEqual(runGate([SEGMENTS.bunaudit], ["bun"], { BUN: "fail" }).status, 0);
  assertNotAPass(runGate([SEGMENTS.bunaudit], []), "bun missing", { named: /bun is not installed/ });
});

// ---------------------------------------------------------------- consumers

// The step runs the real scripts/check-consumers.sh (runGate links scripts/),
// so these exercise its exit statuses rather than a stand-in for them.
const MANVI_GO_VERSION = readFileSync(path.join(HERE, "..", "manvi", "go.mod"), "utf8").match(/^go\s+(\S+)/m)[1];

function fakeJarvis(goVersion = MANVI_GO_VERSION) {
  const dir = mkdtempSync(path.join(tmpdir(), "gate-jarvis-"));
  writeFileSync(path.join(dir, "go.mod"), `module github.com/bharathvbcr/Jarvis\n\ngo ${goVersion}\n`);
  return dir;
}

test("consumers: no Jarvis checkout is a gate that did not run, named, never a pass", () => {
  assertNotAPass(runGate([SEGMENTS.consumers], ["go"]), "Jarvis missing", { named: /no Jarvis checkout beside this repository/ });
});

test("consumers: a Jarvis that no longer builds against this checkout fails the gate", () => {
  const run = runGate([SEGMENTS.consumers], ["go"], { MANVI_CONSUMER_JARVIS: fakeJarvis(), GO_BUILD: "fail" });
  assert.notEqual(run.status, 0, run.out);
  assert.match(run.out, /Jarvis no longer builds or vets against this checkout/);
});

test("consumers: a Jarvis below Manvi's Go language floor fails the gate", () => {
  const run = runGate([SEGMENTS.consumers], ["go"], { MANVI_CONSUMER_JARVIS: fakeJarvis("1.26.9") });
  assert.notEqual(run.status, 0, run.out);
  assert.match(run.out, /below the go \S+ manvi\/go\.mod requires/);
});

test("consumers: a Jarvis on a newer Go patch than Manvi's floor passes", () => {
  const run = runGate([SEGMENTS.consumers], ["go"], { MANVI_CONSUMER_JARVIS: fakeJarvis("1.27.99") });
  assert.equal(run.status, 0, run.out);
});

// manvi requires DevCouncil, so its floor may be below manvi's and not above it.
test("consumers: DevCouncil, which manvi requires, may declare a lower Go and not a higher one", () => {
  for (const [goVersion, ok] of [["1.26.9", true], [MANVI_GO_VERSION, true], ["1.27.99", false]]) {
    const dir = mkdtempSync(path.join(tmpdir(), "gate-devcouncil-"));
    mkdirSync(path.join(dir, "backend", "go_orchestrator"), { recursive: true });
    writeFileSync(path.join(dir, "backend", "go_orchestrator", "go.mod"), `module example.com/dc\n\ngo ${goVersion}\n`);
    const run = runGate([SEGMENTS.consumers], ["go"], { MANVI_CONSUMER_JARVIS: fakeJarvis(), MANVI_CONSUMER_DEVCOUNCIL: dir });
    assert.equal(run.status === 0, ok, run.out);
    if (!ok) assert.match(run.out, /above the go \S+ of manvi\/go\.mod/);
  }
});

test("consumers: control — a Jarvis that builds and vets passes and says what it covered", () => {
  const jarvis = fakeJarvis();
  mkdirSync(path.join(jarvis, "plugins", "jarvis"), { recursive: true });
  writeFileSync(path.join(jarvis, "plugins", "jarvis", "mcp.json"), "{}\n");
  const run = runGate([SEGMENTS.consumers], ["go"], { MANVI_CONSUMER_JARVIS: jarvis });
  assert.equal(run.status, 0, run.out);
  assert.match(run.out, /covered: Jarvis builds and vets/);
  assert.match(run.out, /PASS all gates/);
});

// Building and vetting still pass, so the step is not a failure; the two live
// checks it left out are gates that did not run, and CI excuses neither.
test("consumers: a Jarvis with nothing to run live names both live checks as gates that did not run", () => {
  const run = runGate([SEGMENTS.consumers], ["go"], { MANVI_CONSUMER_JARVIS: fakeJarvis(), JARVIS_LIVE: "none" });
  assert.equal(run.status, 0, run.out);
  assert.match(run.out, /covered: Jarvis builds and vets/);
  assertNotAPass(run, "no live Jarvis check");
  const { gaps } = parseVerdict(run.out);
  assert.equal(gaps.length, 2, run.out);
  assert.match(gaps[0], /plugins\/jarvis\/mcp\.json.*live MCP smoke test did not run/);
  assert.match(gaps[1], /serve --listen.*live proxy check did not run/);
  const expected = JSON.parse(readFileSync(path.join(HERE, "verify-expected-gaps.json"), "utf8"));
  for (const os of ["ubuntu-latest", "macos-latest"]) {
    assert.deepEqual(compare({ gaps, skips: [] }, expected, os, "default", "checks").unexpectedGaps, gaps, os);
  }
});

for (const [env, named, desc] of [
  [{ JARVIS_LIVE: "fail" }, /jarvis serve --listen exited early/, "a Jarvis that does not start"],
  [{ MANVI_LIVE: "trusting" }, /expected untrusted external module declaration to be refused/, "a module accepted without trust"],
  [{ MANVI_LIVE: "admits" }, /jarvis\.inputs\.get not refused/, "an operation agents may not call, not refused as one"],
]) {
  test(`consumers: ${desc} fails the gate`, () => {
    const run = runGate([SEGMENTS.consumers], ["go"], { MANVI_CONSUMER_JARVIS: fakeJarvis(), ...env });
    assert.notEqual(run.status, 0, run.out);
    assert.match(run.out, named);
  });
}

// verify.sh discards a bench suite's output when it passes, so a claim the suite
// could not check (stress_test.py's C6 fork denial under bwrap) would vanish
// unless the step carries the suite's NOT COVERED line into the gate list.
test("bench: a suite's NOT COVERED line is named as a gate that did not run, never a pass", () => {
  assertNotAPass(runGate([SEGMENTS.bench], ["python3"], { BENCH_GAP: "1" }), "bench suite gap",
    { named: /bench\/stress_test\.py: C6 fork denial — no filter here/ });
});

test("bench: control — suites that name no gap pass", () => {
  const run = runGate([SEGMENTS.bench], ["python3"]);
  assert.equal(run.status, 0, run.out);
  // The fake python3 reports 100 per suite, and the bench step runs every suite
  // in verify.sh's loop; the count is read from there so adding a suite does not
  // leave this pinned to the old number.
  const loop = VERIFY.join("\n").match(/bench_ran=0\nfor t in ([\s\S]*?); do/);
  assert.ok(loop, "verify.sh no longer has the bench suite loop this test counts");
  const suites = loop[1].replace(/\\\n/g, " ").split(/\s+/).filter(Boolean).length;
  assert.ok(suites >= 5, `read only ${suites} bench suites`);
  assert.match(run.out, new RegExp(`covered: ${suites * 100} checks`));
  assert.match(run.out, /PASS all gates/);
});

// ---------------------------------------------------------------- legs

// The zero-step guard sits between the last step and the verdict, so no segment
// above runs it. It is cut out of verify.sh by its own `if` line and run here
// with a leg selected: a leg that entered no step must fail, not print PASS.
const ZERO_STEP_START = VERIFY.findIndex((l) => l.startsWith('if [[ -n "$LEG" ]] && (( STEPS_RUN == 0 ))'));
assert.ok(ZERO_STEP_START > 0, "verify.sh no longer has the zero-step guard before its verdict");
const ZERO_STEP_GUARD = VERIFY.slice(ZERO_STEP_START, ZERO_STEP_START + VERIFY.slice(ZERO_STEP_START).findIndex((l) => l === "fi") + 1).join("\n");

test("legs: a selected leg that entered no step fails and never prints a pass", () => {
  const run = runGate(["LEG=bench", ZERO_STEP_GUARD], []);
  assert.notEqual(run.status, 0, run.out);
  assert.match(run.out, /leg bench entered no step/);
  assert.match(run.out, /INCOMPLETE/);
  assert.doesNotMatch(run.out, /PASS/, "a leg that ran nothing must not print a verdict");
});

test("legs: control — the same leg with one step entered passes and says which leg and how many steps", () => {
  const run = runGate(["LEG=bench", 'step "a step"', ZERO_STEP_GUARD], []);
  assert.equal(run.status, 0, run.out);
  assert.match(run.out, /leg: bench \(1 step\(s\) ran\)/);
  assert.match(run.out, /PASS all gates/);
});

test("legs: the guard applies to a selected leg only, not to a whole-script run", () => {
  const run = runGate([ZERO_STEP_GUARD], []);
  assert.equal(run.status, 0, run.out);
  assert.match(run.out, /leg: all \(0 step\(s\) ran\)/);
});
