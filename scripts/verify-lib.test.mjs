import { test } from "node:test";
import assert from "node:assert/strict";
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, writeFileSync } from "node:fs";
import { spawnSync } from "node:child_process";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { LEGS, compare, parseVerdict } from "./check-verify-gaps.mjs";

const HERE = path.dirname(fileURLToPath(import.meta.url));
const ROOT = path.join(HERE, "..");
const LIB = path.join(HERE, "verify-lib.sh");

/**
 * Runs a snippet with the gate helpers sourced and `stubs` first on PATH. A stub
 * is the body of an executable shell script: the point of these tests is what a
 * helper does when the real tool misbehaves in the ways it has.
 * @param {string} snippet
 * @param {Record<string, string>} stubs
 */
function gate(snippet, stubs = {}) {
  const bin = mkdtempSync(path.join(tmpdir(), "gate-bin-"));
  for (const [name, body] of Object.entries(stubs)) {
    const file = path.join(bin, name);
    writeFileSync(file, `#!/usr/bin/env bash\n${body}\n`);
    chmodSync(file, 0o755);
  }
  const work = mkdtempSync(path.join(tmpdir(), "gate-work-"));
  const run = spawnSync("bash", ["-c", `set -euo pipefail\ncd "$1"\nsource "$2"\n${snippet}`, "gate", work, LIB], {
    encoding: "utf8",
    env: { ...process.env, PATH: `${bin}:${process.env.PATH}` },
  });
  return { status: run.status, out: run.stdout, err: run.stderr, work };
}

/** `status=$?` after a helper, so a nonzero return is data rather than an abort. */
const capture = (call) => `set +e\nout="$(${call})"\nstatus=$?\nset -e\nprintf 'status=%s\\n' "$status"\nprintf '%s\\n' "$out"`;

// ---------------------------------------------------------------- go test counts

const GO_WITH_ONE_FAILURE = [
  ...Array.from({ length: 70 }, (_, i) => `echo '    --- PASS: Case/c${i} (0.00s)'`),
  `echo '    --- FAIL: Case/broken (0.00s)'`,
  `echo FAIL`,
  `exit 1`,
].join("\n");

test("a go test that exited 1 is not a count, however many cases passed first", () => {
  const r = gate(capture(`gate_count_passes . '^    --- PASS' ./gate/`), { go: GO_WITH_ONE_FAILURE });
  assert.match(r.out, /^status=2$/m, r.out + r.err);
  assert.match(r.err, /--- FAIL: Case\/broken/);
});

test("a passing go test is counted from its output", () => {
  const body = Array.from({ length: 12 }, (_, i) => `echo '    --- PASS: Case/c${i} (0.00s)'`).join("\n");
  const r = gate(capture(`gate_count_passes . '^    --- PASS' ./gate/`), { go: body });
  assert.match(r.out, /^status=0$/m, r.out + r.err);
  assert.match(r.out, /^12$/m);
});

test("a passing go test that printed no matching line counts zero rather than failing the shell", () => {
  const r = gate(capture(`gate_count_passes . '^--- PASS' ./x/`), { go: "echo ok" });
  assert.match(r.out, /^status=0$/m, r.out + r.err);
  assert.match(r.out, /^0$/m);
});

test("the suite run reports its failing packages and returns 2", () => {
  const events = [
    `{"Action":"output","Package":"p/bad","Output":"--- FAIL: TestX (0.00s)\\n"}`,
    `{"Action":"fail","Package":"p/bad"}`,
    `{"Action":"output","Package":"p/good","Output":"ok  p/good\\n"}`,
    `{"Action":"pass","Package":"p/good"}`,
  ];
  const r = gate(capture(`gate_go_test_json . "$PWD/events.json" ./...`), {
    go: `${events.map((e) => `echo '${e}'`).join("\n")}\nexit 1`,
  });
  assert.match(r.out, /^status=2$/m, r.out + r.err);
  assert.match(r.err, /--- FAIL: TestX/);
  assert.doesNotMatch(r.err, /ok {2}p\/good/);
});

test("a package killed at -timeout is named as a timeout, apart from assertion failures", () => {
  const events = [
    // The shape go 1.27.4 emits: the panic and the running-tests list carry the
    // innermost running test, and only the package gets a fail event.
    { Action: "run", Package: "p/slow", Test: "TestHang" },
    { Action: "run", Package: "p/slow", Test: "TestHang/sub" },
    { Action: "output", Package: "p/slow", Test: "TestHang/sub", Output: "panic: test timed out after 20m0s\n" },
    { Action: "output", Package: "p/slow", Test: "TestHang/sub", Output: "\trunning tests:\n" },
    { Action: "output", Package: "p/slow", Test: "TestHang/sub", Output: "\t\tTestHang (20m0s)\n" },
    { Action: "output", Package: "p/slow", Test: "TestHang/sub", Output: "\t\tTestHang/sub (20m0s)\n" },
    { Action: "fail", Package: "p/slow" },
    { Action: "output", Package: "p/bad", Test: "TestX", Output: "    x_test.go:9: attempts = 1, want 2\n" },
    { Action: "fail", Package: "p/bad", Test: "TestX" },
    { Action: "fail", Package: "p/bad" },
  ].map((e) => JSON.stringify(e));
  const r = gate(capture(`gate_go_test_json . "$PWD/events.json" ./...`), {
    go: `${events.map((e) => `echo '${e}'`).join("\n")}\nexit 1`,
  });
  assert.match(r.out, /^status=2$/m, r.out + r.err);
  assert.match(r.err, /TIMED OUT, not an assertion failure: p\/slow was killed by go test -timeout after 20m0s; running when it fired: TestHang, TestHang\/sub/);
  assert.match(r.err, /1 package\(s\) timed out; 1 test\(s\) failed an assertion/);
  assert.match(r.err, /failed tests:\n {2}p\/bad\.TestX/);
  assert.doesNotMatch(r.err, /TIMED OUT.*p\/bad/);
});

test("a failed test's own output survives a later test that floods the package output", () => {
  const events = [
    { Action: "output", Package: "p/bad", Test: "TestX", Output: "    x_test.go:9: the real reason\n" },
    { Action: "fail", Package: "p/bad", Test: "TestX" },
    ...Array.from({ length: 500 }, (_, i) => ({ Action: "output", Package: "p/bad", Test: "TestLater", Output: `noise ${i}\n` })),
    { Action: "pass", Package: "p/bad", Test: "TestLater" },
    { Action: "fail", Package: "p/bad" },
  ].map((e) => JSON.stringify(e));
  const r = gate(capture(`gate_go_test_json . "$PWD/events.json" ./...`), {
    go: `${events.map((e) => `echo '${e}'`).join("\n")}\nexit 1`,
  });
  assert.match(r.out, /^status=2$/m, r.out + r.err);
  assert.match(r.err, /the real reason/);
  assert.match(r.err, /failed tests:\n {2}p\/bad\.TestX/);
  assert.doesNotMatch(r.err, /noise 499/);
});

test("failed-test output is bounded to 60 lines per test and 20 tests", () => {
  const events = [];
  for (let t = 0; t < 25; t++) {
    for (let i = 0; i < 100; i++) events.push({ Action: "output", Package: "p/bad", Test: `T${t}`, Output: `T${t} line ${i}\n` });
    events.push({ Action: "fail", Package: "p/bad", Test: `T${t}` });
  }
  events.push({ Action: "fail", Package: "p/bad" });
  const lines = events.map((e) => JSON.stringify(e));
  const r = gate(capture(`gate_go_test_json . "$PWD/events.json" ./...`), {
    go: `${lines.map((e) => `echo '${e}'`).join("\n")}\nexit 1`,
  });
  assert.match(r.err, /T0 line 99/);
  assert.doesNotMatch(r.err, /T0 line 39\b/);
  assert.match(r.err, /T0 line 40\b/);
  assert.match(r.err, /5 more failed tests not shown/);
  assert.doesNotMatch(r.err, /T20 line 99/);
});

test("the event report counts top-level passes per package, skips and observed results", () => {
  const ev = [
    ["pass", "m/manvi/devcouncil", "TestA"],
    ["pass", "m/manvi/devcouncil", "TestA/sub"],
    ["pass", "m/manvi/devcouncil", "TestB"],
    ["skip", "m/manvi/serve", "TestS"],
    ["pass", "m/manvi/serve", "TestT"],
    ["fail", "m/manvi/other", "TestF"],
  ].map(([Action, Package, Test]) => JSON.stringify({ Action, Package, Test }));
  const r = gate(
    `printf '%s\\n' '${ev.join("\n")}' 'not json' > events.json\ngate_go_json_report events.json /manvi/devcouncil /manvi/serve`,
  );
  assert.equal(r.status, 0, r.err);
  assert.deepEqual(r.out.trim().split("\n"), [
    "observed 6",
    "ran /manvi/devcouncil 2",
    "ran /manvi/serve 1",
    "skip m/manvi/serve.TestS",
  ]);
});

// ---------------------------------------------------------------- dependency surface

test("a failing go list is not an empty, passing dependency surface", () => {
  const r = gate(capture(`gate_deps_list . "$PWD/deps.txt"`), { go: `echo 'go: cannot find main module' >&2\nexit 1` });
  assert.match(r.out, /^status=2$/m, r.out + r.err);
  assert.match(r.err, /cannot find main module/);
});

test("a go list that lists nothing is not a passing dependency surface", () => {
  const r = gate(capture(`gate_deps_list . "$PWD/deps.txt"`), { go: "exit 0" });
  assert.match(r.out, /^status=2$/m, r.out + r.err);
});

test("the allowlist names what is outside it and nothing else", () => {
  const list = [
    "fmt",
    "github.com/bharathvbcr/Manvi/manvi/agent",
    "github.com/awnumar/memguard",
    "github.com/bharathvbcr/gusset",
    "github.com/bharathvbcr/gusset/internal/ffi",
    "github.com/evil/pkg",
    "crypto/internal/boring",
  ].join("\n");
  const base = String.raw`github\.com/awnumar/(memguard|memcall)`;
  const r = gate(
    `printf '%s\\n' '${list}' > deps.txt\n` +
      `echo cgo-off; gate_deps_unexpected deps.txt '^(${base})(/|$)'\n` +
      `echo cgo; gate_deps_unexpected deps.txt '^(${base}|github\\.com/bharathvbcr/gusset|github\\.com/evil)(/|$)'`,
  );
  assert.equal(r.status, 0, r.err);
  assert.deepEqual(r.out.trim().split("\n"), [
    "cgo-off",
    "github.com/bharathvbcr/gusset",
    "github.com/bharathvbcr/gusset/internal/ffi",
    "github.com/evil/pkg",
    "cgo",
  ]);
});

// ---------------------------------------------------------------- lint debt ratchet

const COUNTS = "gosec 3\nnoctx 1\n";
const reportStub = (json, exit) =>
  `for a in "$@"; do case "$a" in --output.json.path=*) out="\${a#*=}" ;; esac; done\ncat > "$out" <<'JSON'\n${json}\nJSON\nexit ${exit}`;

test("a typecheck-only report is not debt paid off, even when golangci-lint exits 1", () => {
  const json = JSON.stringify({
    Issues: [{ FromLinter: "typecheck", Text: "could not import cmp (export data version 5 is greater than maximum supported version 4)" }],
  });
  for (const exit of [1, 3]) {
    const r = gate(`printf 'gosec 3\\nnoctx 1\\n' > counts\n${capture(`gate_debt_ratchet . .golangci-debt.yml "$PWD/counts"`)}`, {
      "golangci-lint": reportStub(json, exit),
    });
    assert.match(r.out, /^status=2$/m, `exit ${exit}: ${r.out}${r.err}`);
    assert.doesNotMatch(r.out, /IMPROVED/);
    assert.match(r.err, /typecheck|failure to run/);
  }
});

test("a golangci-lint that failed to run is an error even with a plausible report", () => {
  const json = JSON.stringify({ Issues: [{ FromLinter: "gosec" }] });
  const r = gate(`printf '${COUNTS}' > counts\n${capture(`gate_debt_ratchet . .golangci-debt.yml "$PWD/counts"`)}`, {
    "golangci-lint": reportStub(json, 7),
  });
  assert.match(r.out, /^status=2$/m, r.out + r.err);
});

test("a Report.Error is an error", () => {
  const json = JSON.stringify({ Issues: [], Report: { Error: "context loading failed" } });
  const r = gate(`printf '${COUNTS}' > counts\n${capture(`gate_debt_ratchet . .golangci-debt.yml "$PWD/counts"`)}`, {
    "golangci-lint": reportStub(json, 0),
  });
  assert.match(r.out, /^status=2$/m, r.out + r.err);
});

test("regressions and improvements are reported against the recorded counts", () => {
  const issues = [...Array(5).fill({ FromLinter: "gosec" })];
  const r = gate(`printf '${COUNTS}' > counts\n${capture(`gate_debt_ratchet . .golangci-debt.yml "$PWD/counts"`)}`, {
    "golangci-lint": reportStub(JSON.stringify({ Issues: issues }), 1),
  });
  assert.match(r.out, /^status=0$/m, r.out + r.err);
  assert.match(r.out, /^REGRESSED gosec: 3 -> 5$/m);
  assert.match(r.out, /^IMPROVED noctx: 1 -> 0$/m);
});

// ---------------------------------------------------------------- nilaway

const FINDING =
  "/x/a/a.go:6:9: \x1b[31merror: \x1b[0mPotential nil panic detected. Observed nil flow from source to dereference point:\n\t- a/a.go:6:9: deep read from parameter `m`\n";
const nilaway = (text, exit) => `printf '%s' '${text.replace(/'/g, "'\\''")}'\nexit ${exit}`;

test("nilaway counts findings, tolerating colour codes and its shared-source summary lines", () => {
  const shared = "(Same nil source could also cause potential nil panic(s) at 1 other place(s): anthropic/adapter.go:671:11.)\n";
  const r = gate(capture(`gate_nilaway_count . example.com/n`), { nilaway: nilaway(FINDING + shared + "\n" + FINDING, 3) });
  assert.match(r.out, /^status=0$/m, r.out + r.err);
  assert.match(r.out, /^2$/m);
});

test("one package that failed to load beside real findings is an error, not a lower count", () => {
  const output =
    "/x/b/b.go:3:23: undefined: undefinedThing\n" +
    "nilaway_config: analysis skipped due to errors in package\n" +
    "nilaway_struct_field_analyzer: failed prerequisites: nilaway_config@example.com/n/b\n" +
    FINDING;
  const r = gate(capture(`gate_nilaway_count . example.com/n`), { nilaway: nilaway(output, 1) });
  assert.match(r.out, /^status=2$/m, r.out + r.err);
  assert.match(r.err, /analysis skipped|failed prerequisites|undefined/);
});

test("nilaway producing nothing, or exiting abnormally, is an error", () => {
  const empty = gate(capture(`gate_nilaway_count . example.com/n`), { nilaway: "exit 0" });
  assert.match(empty.out, /^status=2$/m, empty.out + empty.err);
  const crashed = gate(capture(`gate_nilaway_count . example.com/n`), { nilaway: nilaway(FINDING, 2) });
  assert.match(crashed.out, /^status=2$/m, crashed.out + crashed.err);
});

// ---------------------------------------------------------------- repo-level rules

/**
 * Statements in a shell file that count lines of a test or analysis command's
 * output with `grep -c` and then discard that command's exit status with
 * `|| true`. That is the shape that passed a failing differential.
 * @param {string} text
 */
export function maskedCounts(text) {
  const lines = text.split("\n");
  const found = [];
  lines.forEach((line, i) => {
    if (!/\|\s*grep -[a-zA-Z]*c/.test(line)) return;
    const window = lines.slice(Math.max(0, i - 3), i + 2).join("\n");
    if (/\bgo (test|list|vet)\b|\bcargo\b|nilaway|golangci-lint|govulncheck/.test(window) && /\|\|\s*true/.test(window)) {
      found.push(`${i + 1}: ${line.trim()}`);
    }
  });
  return found;
}

test("the masked-count scanner finds the shapes this gate once passed on", () => {
  const old = [
    `diff_ran="$( (cd "$gate_mod" && go test -count=1 -v ./gate/ \\`,
    `  -run 'TestX' 2>/dev/null) \\`,
    `  | grep -c '^    --- PASS' || true )"`,
  ].join("\n");
  assert.equal(maskedCounts(old).length, 1);
  assert.equal(maskedCounts(`ran="$( (cd manvi && go test -count=1 -v "$pkg" 2>/dev/null) | grep -c '^--- PASS' || true )"`).length, 1);
  assert.equal(maskedCounts(`direct="$( (cd manvi && go list -deps ./... 2>/dev/null) | grep -cE '^x' || true )"`).length, 1);
  // A count over a file the status of whose producer was already checked is fine.
  assert.equal(maskedCounts(`n="$(grep -c "$pattern" "$out")" || n=0`).length, 0);
});

test("verify.sh and its helpers carry no masked count over a test or analysis command", () => {
  for (const file of ["../verify.sh", "verify-lib.sh"]) {
    const found = maskedCounts(readFileSync(path.join(HERE, file), "utf8"));
    assert.deepEqual(found, [], `${file}: capture the command's status, then count`);
  }
});

// ---------------------------------------------------------------- legs
//
// verify.sh runs as one script locally and as one leg per job in CI. The split is
// only safe if no step can fall between legs, so these tests read verify.sh's
// region wrappers (`if leg_runs <name>; then … fi # end leg <name>`) and hold
// them to the list of legs the guard, the script and the workflow all name.

const VERIFY_LINES = readFileSync(path.join(ROOT, "verify.sh"), "utf8").split("\n");

/** Every leg region in verify.sh: its leg, and the steps inside it. Throws on a malformed region. */
function legRegions() {
  const regions = [];
  let open = null;
  VERIFY_LINES.forEach((line, i) => {
    const opens = /^if leg_runs ([a-z-]+); then$/.exec(line);
    const closes = /^fi # end leg ([a-z-]+)$/.exec(line);
    if (opens) {
      assert.equal(open, null, `verify.sh:${i + 1}: region ${opens[1]} opens inside ${open?.leg}`);
      open = { leg: opens[1], line: i + 1, steps: [] };
    } else if (closes) {
      assert.ok(open, `verify.sh:${i + 1}: \`fi # end leg ${closes[1]}\` closes nothing`);
      assert.equal(closes[1], open.leg, `verify.sh:${i + 1}: closes ${closes[1]} but ${open.leg} is open`);
      regions.push(open);
      open = null;
    } else if (/^\s*step "/.test(line)) {
      assert.ok(open, `verify.sh:${i + 1}: step outside every leg region: ${line.trim()}`);
      open.steps.push(line.trim());
    }
  });
  assert.equal(open, null, `verify.sh: region ${open?.leg} is never closed`);
  return regions;
}

/** verify.sh's own answer to which legs exist. */
function listLegs(shell = "bash") {
  const run = spawnSync(shell, [path.join(ROOT, "verify.sh"), "--list-legs"], { encoding: "utf8" });
  assert.equal(run.status, 0, run.stderr);
  return run.stdout.split("\n").filter(Boolean);
}

test("every step is inside exactly one leg region, and every leg has steps", () => {
  const regions = legRegions();
  const stepLines = VERIFY_LINES.filter((l) => /^\s*step "/.test(l)).length;
  assert.equal(regions.reduce((n, r) => n + r.steps.length, 0), stepLines, "a step is counted twice or not at all");
  for (const leg of listLegs()) {
    const steps = regions.filter((r) => r.leg === leg).flatMap((r) => r.steps);
    assert.ok(steps.length > 0, `leg ${leg} has no step: a job running it would run nothing`);
  }
  for (const r of regions) assert.ok(listLegs().includes(r.leg), `verify.sh:${r.line}: region names an unknown leg ${r.leg}`);
});

test("step titles are unique, so a leg's log can be told from another's by what ran", () => {
  const titles = VERIFY_LINES.filter((l) => /^\s*step "/.test(l)).map((l) => /step "([^"]*)"/.exec(l)[1]);
  assert.equal(new Set(titles).size, titles.length);
});

test("the legs are one list: verify.sh, the guard, and the workflow matrix", () => {
  assert.deepEqual(listLegs(), LEGS, "verify.sh --list-legs and LEGS in check-verify-gaps.mjs differ");
  const matrix = /^\s+leg: \[([^\]]+)\]$/m.exec(readFileSync(path.join(ROOT, ".github/workflows/verify.yml"), "utf8"));
  assert.ok(matrix, "the gate job's matrix names no legs");
  assert.deepEqual(matrix[1].split(",").map((s) => s.trim()), LEGS, "the gate matrix and verify.sh --list-legs differ");
});

test("verify.sh refuses an unknown leg and an option its leg does not run, and --list-legs starts nothing", () => {
  const run = (...args) => spawnSync("bash", [path.join(ROOT, "verify.sh"), ...args], { encoding: "utf8", timeout: 20000 });
  const unknown = run("--leg", "nonsense");
  assert.equal(unknown.status, 2);
  assert.match(unknown.stderr, /unknown leg: nonsense/);
  assert.doesNotMatch(unknown.stdout + unknown.stderr, /==>/, "an unknown leg must not start any step");
  for (const [args, why] of [
    [["--leg", "bench", "--race"], /--race is a step of the go-test leg/],
    [["--leg", "go-test", "--fuzz"], /--fuzz is a step of the checks leg/],
    [["--race", "--fuzz"], /usage:/],
    [["--leg"], /usage:/],
  ]) {
    const r = run(...args);
    assert.equal(r.status, 2, args.join(" "));
    assert.match(r.stderr, why, args.join(" "));
    assert.doesNotMatch(r.stdout + r.stderr, /==>/, `${args.join(" ")} must not start any step`);
  }
});

test("verify.sh parses its arguments under the bash macOS ships", { skip: !existsSync("/bin/bash") }, () => {
  // /bin/bash is 3.2 on macOS, where an empty array under `set -u` is an unbound
  // variable; the parsing is plain words and must keep working there.
  assert.deepEqual(listLegs("/bin/bash"), LEGS);
  const r = spawnSync("/bin/bash", [path.join(ROOT, "verify.sh"), "--leg", "nonsense"], { encoding: "utf8" });
  assert.equal(r.status, 2);
});

// ---------------------------------------------------------------- workflow

const WORKFLOW_FILE = readFileSync(path.join(ROOT, ".github/workflows/verify.yml"), "utf8");
// Comments explain the pins; only what a runner executes is checked.
const WORKFLOW = WORKFLOW_FILE.split("\n").filter((l) => !/^\s*#/.test(l)).join("\n");
const NIGHTLY_WORKFLOW_FILE = readFileSync(path.join(ROOT, ".github/workflows/nightly-verify.yml"), "utf8");
const NIGHTLY_WORKFLOW = NIGHTLY_WORKFLOW_FILE.split("\n").filter((l) => !/^\s*#/.test(l)).join("\n");
const RELEASE_WORKFLOW_FILE = readFileSync(path.join(ROOT, ".github/workflows/release.yml"), "utf8");
const RELEASE_WORKFLOW = RELEASE_WORKFLOW_FILE.split("\n").filter((l) => !/^\s*#/.test(l)).join("\n");
const VERSIONS = Object.fromEntries(
  readFileSync(path.join(HERE, "tool-versions.env"), "utf8")
    .split("\n")
    .filter((l) => /^[A-Z_]+=/.test(l))
    .map((l) => l.split("=")),
);

test("the workflow installs no tool from a floating reference", () => {
  for (const wf of [WORKFLOW, NIGHTLY_WORKFLOW, RELEASE_WORKFLOW]) {
    assert.doesNotMatch(wf, /@latest\b/);
    assert.doesNotMatch(wf, /toolchain install stable|default stable/);
  }
  for (const wf of [WORKFLOW, NIGHTLY_WORKFLOW]) {
    for (const tool of ["golangci-lint", "govulncheck", "nilaway"]) {
      for (const m of wf.matchAll(new RegExp(`go install [^\\n]*${tool}@(\\S+)`, "g"))) {
        assert.match(m[1], /^"?\$[A-Z_]+_VERSION"?$/, `${tool} must install the pinned version: ${m[0]}`);
      }
    }
    for (const m of wf.matchAll(/cargo install cargo-audit[^\n]*/g)) {
      assert.match(m[0], /--version "\$CARGO_AUDIT_VERSION"/, m[0]);
    }
  }
});

test("the job that runs the bench leg installs ruff at the pinned version", () => {
  // verify.sh's Python lint is a step of the bench leg and reports "ruff is not
  // installed" without it; check-verify-log.sh rejects that as a provisioning
  // failure, so a bench leg without ruff cannot pass. No other leg runs ruff, so
  // the one install is gated to the leg that does, and the nightly jobs, which
  // run race shards and checks --fuzz, install none.
  assert.equal([...WORKFLOW.matchAll(/pipx install "ruff==\$RUFF_VERSION"/g)].length, 1);
  assert.match(WORKFLOW, /name: Python lint tool\n\s+if: matrix\.leg == 'bench'/);
  assert.doesNotMatch(WORKFLOW, /ruff(==|@)(?!\$RUFF_VERSION)/, "ruff must be installed from the pin, not a literal or a float");
  assert.match(VERSIONS.RUFF_VERSION, /^\d+\.\d+\.\d+$/);
});

test("every job that runs the checks leg checks out the whole history", () => {
  // check-release asks git whether HEAD keeps the commit manvi/go.mod pins
  // hosttelemetry to. A shallow clone does not have that commit, so the question
  // degrades to NOT COVERED and the log guard fails the job: the nightly fuzz
  // job did, while the gate job, which clones in full, passed.
  const jobs = WORKFLOW.slice(WORKFLOW.indexOf("\njobs:\n")).split(/^  (?=[a-z-]+:\n)/m).filter((j) => /^[a-z-]+:\n/.test(j));
  const checksJobs = jobs.filter((j) => /leg: checks|leg: \[[^\]]*\bchecks\b/.test(j));
  assert.ok(checksJobs.length > 0, "no job runs the checks leg");
  for (const job of checksJobs) {
    const checkout = job.split(/^ {6}- /m).find((step) => step.startsWith("uses: actions/checkout@"));
    assert.ok(checkout, `${job.split(":")[0]} checks nothing out`);
    assert.match(checkout, /fetch-depth: 0$/m, `${job.split(":")[0]} clones without history`);
  }
});

test("every job that runs the checks leg starts the pinned local model server before verify.sh", () => {
  // verify.sh's local provider gate makes its one real tool-calling round trip
  // only when a local server answers; with none it reports NOT COVERED, and that
  // gap is no longer excused (it is not in verify-expected-gaps.json). So the
  // server must be up before verify.sh in every job that runs checks (gate in
  // verify.yml, fuzz in nightly-verify.yml), and it is pinned, by version and
  // digest, like every other tool CI installs.
  const splitJobs = (wf) =>
    wf.slice(wf.indexOf("\njobs:\n")).split(/^  (?=[a-z-]+:\n)/m).filter((j) => /^[a-z-]+:\n/.test(j));
  const verifyChecksJobs = splitJobs(WORKFLOW).filter((j) => /leg: checks|leg: \[[^\]]*\bchecks\b/.test(j));
  const nightlyChecksJobs = splitJobs(NIGHTLY_WORKFLOW).filter((j) => /--leg checks\b/.test(j));
  assert.deepEqual(verifyChecksJobs.map((j) => j.split(":")[0]).sort(), ["gate"]);
  assert.deepEqual(nightlyChecksJobs.map((j) => j.split(":")[0]).sort(), ["fuzz"]);
  for (const job of [...verifyChecksJobs, ...nightlyChecksJobs]) {
    const start = job.indexOf('bash scripts/local-model-server.sh start "$HOME/.cache/manvi-local-model"');
    const verify = job.search(/run: \.\/verify\.sh --leg/);
    assert.ok(start > 0, `${job.split(":")[0]} must start the local model server`);
    assert.ok(verify > start, `${job.split(":")[0]} must start the server before verify.sh`);
    if (job.startsWith("gate:")) {
      assert.match(job.slice(job.lastIndexOf("- name:", start), start), /if: matrix\.leg == 'checks'/);
    }
    // The repository config names a model this server does not serve; the
    // job has to name the one it does, or the gate refuses to probe.
    assert.match(job.slice(start, verify), /echo "MANVI_LLM_LOCAL_MODEL=\$LOCAL_PROBE_MODEL_ALIAS" >> "\$GITHUB_ENV"/);
  }
  const gaps = JSON.parse(readFileSync(path.join(HERE, "verify-expected-gaps.json"), "utf8")).gaps;
  assert.ok(!gaps.some((g) => g.text.startsWith("local — ")), "the local provider gate must not be an expected gap");
  const LOCAL = Object.fromEntries(
    readFileSync(path.join(HERE, "local-model.env"), "utf8")
      .split("\n")
      .filter((l) => /^[A-Z][A-Z0-9_]*=/.test(l))
      .map((l) => [l.slice(0, l.indexOf("=")), l.slice(l.indexOf("=") + 1)]),
  );
  assert.match(LOCAL.LLAMA_CPP_VERSION, /^b\d+$/);
  for (const k of ["LLAMA_CPP_SHA256_UBUNTU_X64", "LLAMA_CPP_SHA256_MACOS_ARM64", "LOCAL_PROBE_MODEL_SHA256"]) {
    assert.match(LOCAL[k] ?? "", /^[0-9a-f]{64}$/, k);
  }
  assert.match(LOCAL.LOCAL_PROBE_MODEL_REVISION ?? "", /^[0-9a-f]{40}$/, "the model is pinned to a commit, not a branch");
  assert.match(LOCAL.LOCAL_PROBE_MODEL_ALIAS ?? "", /^[a-z0-9.-]+$/);
});

test("the pinned values are real versions, and node and rust match verify.yml, nightly-verify.yml and release.yml", () => {
  assert.match(VERSIONS.GOLANGCI_LINT_VERSION, /^v\d+\.\d+\.\d+$/);
  assert.match(VERSIONS.GOVULNCHECK_VERSION, /^v\d+\.\d+\.\d+$/);
  assert.match(VERSIONS.NILAWAY_VERSION, /^v\d+\.\d+\.\d+-\d{14}-[0-9a-f]{12}$|^v\d+\.\d+\.\d+$/);
  assert.match(VERSIONS.CARGO_AUDIT_VERSION, /^\d+\.\d+\.\d+$/);
  assert.match(VERSIONS.RUST_TOOLCHAIN, /^\d+\.\d+\.\d+$/);
  const nodes = [...WORKFLOW.matchAll(/node-version: (\S+)/g)].map((m) => m[1]);
  assert.ok(nodes.length >= 2);
  for (const n of nodes) assert.equal(n, VERSIONS.NODE_VERSION);
  const nightlyNodes = [...NIGHTLY_WORKFLOW.matchAll(/node-version: (\S+)/g)].map((m) => m[1]);
  assert.ok(nightlyNodes.length >= 2, "nightly-verify.yml must pin node-version in race and fuzz jobs");
  for (const n of nightlyNodes) assert.equal(n, VERSIONS.NODE_VERSION, "nightly-verify.yml node-version must match tool-versions.env");
  const releaseNodes = [...RELEASE_WORKFLOW.matchAll(/node-version:\s*"?([^"\s]+)"?/g)].map((m) => m[1]);
  assert.ok(releaseNodes.length >= 2, "release.yml must pin node-version in build and publish jobs");
  for (const n of releaseNodes) assert.equal(n, VERSIONS.NODE_VERSION, "release.yml node-version must match tool-versions.env");
  const releaseRust = /^\s*RUST_TOOLCHAIN:\s*"?([^"\s]+)"?/m.exec(RELEASE_WORKFLOW)?.[1];
  assert.equal(releaseRust, VERSIONS.RUST_TOOLCHAIN, "release.yml RUST_TOOLCHAIN must match tool-versions.env");
});

test("every job that runs verify.sh runs the log guards, and the long jobs are bounded", () => {
  const splitJobs = (wf) =>
    wf.slice(wf.indexOf("\njobs:\n")).split(/^  (?=[a-z-]+:\n)/m).filter((j) => /^[a-z-]+:\n/.test(j));
  const verifyJobs = splitJobs(WORKFLOW);
  assert.deepEqual(verifyJobs.map((j) => j.split(":")[0]).sort(), ["devcouncil-main-compat", "gate", "route", "source-parity", "windows"]);
  assert.doesNotMatch(WORKFLOW, /^\s*schedule:/m, "schedule trigger belongs in nightly-verify.yml, not verify.yml");

  const nightlyJobs = splitJobs(NIGHTLY_WORKFLOW);
  assert.deepEqual(nightlyJobs.map((j) => j.split(":")[0]).sort(), ["consumer-compat", "fault-soak", "fuzz", "race"]);
  assert.match(NIGHTLY_WORKFLOW, /^\s*schedule:/m, "nightly-verify.yml must have a schedule trigger");
  assert.match(NIGHTLY_WORKFLOW, /^\s*workflow_dispatch:/m, "nightly-verify.yml must allow workflow_dispatch");
  assert.match(NIGHTLY_WORKFLOW, /^permissions:\n  contents: read$/m, "nightly-verify.yml must preserve workflow-level permissions: contents: read");

  for (const job of [...verifyJobs, ...nightlyJobs]) {
    const name = job.split(":")[0];
    if (/\.\/verify\.sh/.test(job)) {
      assert.match(job, /tee verify\.log/, `${name} keeps no log`);
      assert.match(job, /scripts\/check-verify-log\.sh verify\.log/, `${name} runs no guard`);
    }
    assert.match(job, /timeout-minutes: \d+/, `${name} has no timeout`);
  }
});

test("every job hands its leg to verify.sh and to the guard, and nightly fuzz uses fetch-depth: 0", () => {
  // The gate runs one leg per job. If the matrix leg reached verify.sh but not the
  // guard, the guard would judge a leg's log against the whole script's entries.
  assert.match(WORKFLOW, /\.\/verify\.sh --leg \$\{\{ matrix\.leg \}\} 2>&1/);
  assert.match(WORKFLOW, /check-verify-log\.sh verify\.log \$\{\{ matrix\.os \}\} default \$\{\{ matrix\.leg \}\}/);
  assert.match(NIGHTLY_WORKFLOW, /\.\/verify\.sh --leg checks --fuzz 2>&1/);
  assert.match(NIGHTLY_WORKFLOW, /check-verify-log\.sh verify\.log ubuntu-latest fuzz checks/);

  // The fuzz job runs scripts/check-release.mjs (via the checks leg), which
  // checks hosttelemetry commit ancestry and degrades to NOT COVERED on a
  // shallow checkout.
  const fuzzJob = NIGHTLY_WORKFLOW.slice(NIGHTLY_WORKFLOW.indexOf("\n  fuzz:\n"), NIGHTLY_WORKFLOW.indexOf("\n  consumer-compat:\n"));
  assert.match(fuzzJob, /actions\/checkout@[\s\S]*?fetch-depth: 0/, "fuzz job must set fetch-depth: 0 on actions/checkout");
});

test("go-race-shard.sh partitions every manvi/ package into exactly one shard and matches nightly-verify.yml", () => {
  const shardScript = path.join(HERE, "go-race-shard.sh");
  const listRun = spawnSync("bash", [shardScript, "--list-shards"], { encoding: "utf8" });
  assert.equal(listRun.status, 0, listRun.stderr);
  const shards = listRun.stdout.split("\n").filter(Boolean);
  assert.ok(shards.length >= 4, `expected at least 4 race shards, got ${shards.join(", ")}`);

  // The nightly-verify.yml race matrix must match go-race-shard.sh --list-shards.
  const raceMatrix = /^\s+shard: \[([^\]]+)\]$/m.exec(NIGHTLY_WORKFLOW);
  assert.ok(raceMatrix, "nightly-verify.yml race job names no shard matrix");
  assert.deepEqual(
    raceMatrix[1].split(",").map((s) => s.trim()),
    shards,
    "nightly-verify.yml race shard matrix and scripts/go-race-shard.sh --list-shards differ",
  );
  assert.match(NIGHTLY_WORKFLOW, /bash scripts\/go-race-shard\.sh "\$\{\{ matrix\.shard \}\}"/);
  assert.match(NIGHTLY_WORKFLOW, /node scripts\/go-test-report\.mjs report/);

  // Build the real package list from manvi/ directories that contain .go files
  // so this test runs offline without needing sibling checkouts.
  const findRun = spawnSync("find", [path.join(ROOT, "manvi"), "-name", "*.go"], { encoding: "utf8" });
  assert.equal(findRun.status, 0, findRun.stderr);
  const allPkgs = [
    ...new Set(
      findRun.stdout
        .split("\n")
        .filter(Boolean)
        .map((f) => "github.com/bharathvbcr/Manvi/" + path.relative(ROOT, path.dirname(f)).split(path.sep).join("/")),
    ),
  ].sort();
  assert.ok(allPkgs.length > 20, `expected >20 packages in manvi/, got ${allPkgs.length}`);

  const dir = mkdtempSync(path.join(tmpdir(), "race-shards-"));
  const pkgFile = path.join(dir, "pkgs.txt");
  writeFileSync(pkgFile, `${allPkgs.join("\n")}\n`);

  const seen = new Map();
  for (const shard of shards) {
    const r = spawnSync("bash", [shardScript, "--list-packages", shard], {
      encoding: "utf8",
      env: { ...process.env, MANVI_RACE_PACKAGES_FILE: pkgFile },
    });
    assert.equal(r.status, 0, `${shard}: ${r.stderr}`);
    const pkgs = r.stdout.split("\n").filter(Boolean);
    assert.ok(pkgs.length > 0, `shard ${shard} is empty`);
    for (const p of pkgs) {
      assert.equal(seen.has(p), false, `package ${p} assigned to both ${seen.get(p)} and ${shard}`);
      seen.set(p, shard);
    }
  }
  assert.deepEqual([...seen.keys()].sort(), allPkgs, "union of race shards must equal every Go package in manvi/");

  // Fail closed when an explicitly named package disappears or a shard name is unknown.
  const missingFile = path.join(dir, "missing.txt");
  writeFileSync(missingFile, `${allPkgs.filter((p) => !p.endsWith("/devcouncil")).join("\n")}\n`);
  const missing = spawnSync("bash", [shardScript, "--list-packages", "devcouncil"], {
    encoding: "utf8",
    env: { ...process.env, MANVI_RACE_PACKAGES_FILE: missingFile },
  });
  assert.notEqual(missing.status, 0, "missing explicit package must fail closed");
  const unknown = spawnSync("bash", [shardScript, "--list-packages", "nonexistent"], {
    encoding: "utf8",
    env: { ...process.env, MANVI_RACE_PACKAGES_FILE: pkgFile },
  });
  assert.equal(unknown.status, 2, "unknown shard must exit 2");
});

// `go test` exits 0 when every test in a package skips, so a shard's exit status
// cannot say that its live tests ran. The step is run as the workflow has it.
test("a nightly race shard fails on a skipped test nothing expects, and on an event stream with no results", () => {
  const job = NIGHTLY_WORKFLOW.slice(NIGHTLY_WORKFLOW.indexOf("\n  race:\n"), NIGHTLY_WORKFLOW.indexOf("\n  fuzz:\n"));
  const step = /- name: Every skipped test is named\n {8}if: always\(\)\n {8}run: (.*)\n/.exec(job);
  assert.ok(step, "the race job does not check which tests its shard skipped");
  assert.ok(job.indexOf("scripts/go-race-shard.sh") < step.index, "the check must follow the race run");

  const listed = JSON.parse(readFileSync(path.join(HERE, "verify-expected-gaps.json"), "utf8")).skips
    .filter((s) => s.os.includes("ubuntu-latest") && s.legs.includes("go-test"))
    .map((s) => s.test);
  assert.ok(listed.length > 0);
  const event = (Action, name) => {
    const [, Package, Test] = /^(.*?)\.(Test.*)$/.exec(name);
    return JSON.stringify({ Action, Package, Test });
  };
  /** Runs the step over these event streams, one file for each. */
  const check = (...streams) => {
    const temp = mkdtempSync(path.join(tmpdir(), "race-json-"));
    mkdirSync(path.join(temp, "race-json"));
    streams.forEach((lines, i) => writeFileSync(path.join(temp, "race-json", `go-test-race-x-${i + 1}.json`), `${lines.join("\n")}\n`));
    const run = spawnSync("bash", ["-e", "-c", step[1]], { cwd: ROOT, encoding: "utf8", env: { ...process.env, RUNNER_TEMP: temp } });
    return { status: run.status, out: `${run.stdout}${run.stderr}` };
  };
  const ran = event("pass", "example.com/m/p.TestRan");
  // The wholly unparsed and package-level lines a real stream carries.
  const noise = ["# example.com/m/q", '{"Action":"skip","Package":"example.com/m/none"}'];

  const ok = check([ran, ...noise], [ran, event("skip", listed[0])]);
  assert.equal(ok.status, 0, ok.out);
  assert.doesNotMatch(ok.out, /did not occur/, "a shard runs some of the tests, so an unused entry says nothing");

  const surprise = check([ran], [ran, event("skip", "example.com/m/p.TestLiveDevmap")]);
  assert.equal(surprise.status, 1, surprise.out);
  assert.match(surprise.out, /::error title=[^\n]*race[^\n]*::skipped: example\.com\/m\/p\.TestLiveDevmap/);

  for (const [streams, why] of [[[[ran], noise], "one half ran nothing"], [[[ran], []], "an empty stream"], [[], "no stream"]]) {
    const r = check(...streams);
    assert.notEqual(r.status, 0, `${why}: ${r.out}`);
  }
});

test("the deep jobs are guarded with their own mode, and an unlisted gap there fails", () => {
  assert.match(NIGHTLY_WORKFLOW, /check-verify-log\.sh verify\.log ubuntu-latest fuzz checks/);
  const expected = JSON.parse(readFileSync(path.join(HERE, "verify-expected-gaps.json"), "utf8"));
  const fuzzLog = [
    "\x1b[33mPASS\x1b[0m with gates that did not run:",
    // verify.sh names each starved target on its own line; one that has no
    // floor in fuzz_floors is an unexpected gap in every mode.
    "    - fuzz target ./nowhere:FuzzUnlisted was sampled, not explored: 12 of 1000000 inputs in 120s",
    "",
  ].join("\n");
  for (const mode of ["race", "fuzz"]) {
    const result = compare(parseVerdict(fuzzLog), expected, "ubuntu-latest", mode);
    assert.equal(result.unexpectedGaps.length, 1, mode);
  }
});

test("an entry restricted to one mode holds only there", () => {
  const expected = {
    gaps: [{ text: "x", os: ["ubuntu-latest"], modes: ["fuzz"] }],
    skips: [],
  };
  const found = { gaps: ["x"], skips: [] };
  assert.deepEqual(compare(found, expected, "ubuntu-latest", "fuzz").unexpectedGaps, []);
  assert.deepEqual(compare(found, expected, "ubuntu-latest", "race").unexpectedGaps, ["x"]);
  assert.deepEqual(compare(found, expected, "ubuntu-latest", "default").unexpectedGaps, ["x"]);
  // No `modes` means all of them.
  const anywhere = { gaps: [{ text: "x", os: ["ubuntu-latest"] }], skips: [] };
  for (const mode of ["default", "race", "fuzz"]) assert.deepEqual(compare(found, anywhere, "ubuntu-latest", mode).unexpectedGaps, []);
});

test("the guard script fails a deep-mode log with an unlisted NOT COVERED line", () => {
  const dir = mkdtempSync(path.join(tmpdir(), "gate-log-"));
  const log = path.join(dir, "verify.log");
  writeFileSync(log, "\x1b[33mPASS\x1b[0m with gates that did not run:\n    - bwrap not found — containment is unverified here\n\n");
  for (const mode of ["race", "fuzz"]) {
    const run = spawnSync(path.join(HERE, "check-verify-log.sh"), [log, "ubuntu-latest", mode], { encoding: "utf8" });
    assert.equal(run.status, 1, `${mode}: ${run.stdout}${run.stderr}`);
    assert.match(run.stdout, /unexpected NOT COVERED on ubuntu-latest \(\w+\)::bwrap not found/);
  }
  writeFileSync(log, "    - golangci-lint is not installed — the enforced lint set did not run\n");
  const missing = spawnSync(path.join(HERE, "check-verify-log.sh"), [log, "ubuntu-latest", "race"], { encoding: "utf8" });
  assert.equal(missing.status, 1);
});

test("check-verify-log.sh requires the host-plane fault harness to run on supported go-test legs", () => {
  const dir = mkdtempSync(path.join(tmpdir(), "gate-fault-log-"));
  const log = path.join(dir, "verify.log");

  // A go-test log that passed without running the fault harness fails closed on ubuntu-latest and macos-latest.
  writeFileSync(log, "leg: go-test (1 step(s) ran)\nPASS\n");
  for (const os of ["ubuntu-latest", "macos-latest"]) {
    const missing = spawnSync(path.join(HERE, "check-verify-log.sh"), [log, os, "default", "go-test"], { encoding: "utf8" });
    assert.equal(missing.status, 1, `${os}: ${missing.stdout}${missing.stderr}`);
    assert.match(missing.stderr, /Host-plane black-box fault harness did not report coverage/);
  }

  // Once the fault harness reports coverage, the same go-test log passes.
  writeFileSync(
    log,
    [
      "==> Go — host-plane black-box fault harness",
      "    covered: host-plane black-box fault harness (stdio + 7 Unix socket fault classes + sustained load)",
      "leg: go-test (2 step(s) ran)",
      "PASS",
      "",
    ].join("\n"),
  );
  for (const os of ["ubuntu-latest", "macos-latest"]) {
    const ok = spawnSync(path.join(HERE, "check-verify-log.sh"), [log, os, "default", "go-test"], { encoding: "utf8" });
    assert.equal(ok.status, 0, `${os}: ${ok.stdout}${ok.stderr}`);
  }
});

// ---------------------------------------------------------------- release pins

const NOTCOVERED_DEF = `NOT_COVERED=""\nnotcovered() { NOT_COVERED="\${NOT_COVERED}\n    - $1"; }`;
const DRIFT = "DevCouncil is at 0123456789ab, pinned fedcba987654 (3 ahead, 0 behind), clean. The release builds the pin.";

test("a sibling off its pin is carried into NOT_COVERED, not left in mid-run stderr", () => {
  const r = gate(`${NOTCOVERED_DEF}\ngate_release_check\nprintf 'NC=[%s]\\n' "$NOT_COVERED"`, {
    node: `echo 'check-release: NOT COVERED: ${DRIFT}' >&2\nexit 0`,
  });
  assert.equal(r.status, 0, r.err);
  assert.match(r.out, /NC=\[\n {4}- DevCouncil is at 0123456789ab, pinned fedcba987654 \(3 ahead, 0 behind\), clean\./, r.out);
  // The line is still shown where it happened.
  assert.match(r.err, /check-release: NOT COVERED: DevCouncil is at/);
});

test("siblings at their pins leave NOT_COVERED empty", () => {
  const r = gate(`${NOTCOVERED_DEF}\ngate_release_check\nprintf 'NC=[%s]\\n' "$NOT_COVERED"`, {
    node: `echo 'check-release: ok' >&2\nexit 0`,
  });
  assert.equal(r.status, 0, r.err);
  assert.match(r.out, /^NC=\[\]$/m, r.out);
});

test("a check-release failure still fails, and its NOT COVERED lines are still recorded", () => {
  const r = gate(
    `${NOTCOVERED_DEF}\nset +e\ngate_release_check --require-pins\nst=$?\nset -e\nprintf 'st=%s NC=[%s]\\n' "$st" "$NOT_COVERED"`,
    { node: `echo 'check-release: NOT COVERED: ${DRIFT}' >&2\necho 'check-release: release notes missing' >&2\nexit 1` },
  );
  assert.match(r.out, /^st=1 NC=\[\n {4}- DevCouncil is at/m, r.out);
  assert.match(r.err, /release notes missing/);
});

test("arguments reach check-release unchanged", () => {
  const r = gate(`${NOTCOVERED_DEF}\ngate_release_check --require-pins`, { node: `printf 'args=%s\\n' "$*" >&2` });
  assert.match(r.err, /args=scripts\/check-release\.mjs --require-pins/);
});

// ---------------------------------------------------------------- store replies

const REFUSED = `{"ok":false,"code":"no_such_task","task_id":"VERIFY-1","error":"task VERIFY-1 is not a workbench item of this repository"}`;
const storeStub = (reply, exit = 0) => `printf '%s\\n' '${reply}'\nexit ${exit}`;

test("a store reply of ok:false is a refusal even when the binary exited 0", () => {
  const r = gate(capture(`gate_store_ok dcstore --db x acquire --task VERIFY-1`), { dcstore: storeStub(REFUSED) });
  assert.match(r.out, /^status=2$/m, r.out + r.err);
  assert.doesNotMatch(r.out, /no_such_task/, "a refused reply is not output the caller can mistake for a lease");
  assert.match(r.err, /is not a workbench item of this repository/);
});

test("a store reply that is not a JSON object with ok:true is a refusal", () => {
  for (const reply of ["not json at all", "[1,2]", `"ok"`, `{"ok":"true"}`, `{"lease":{}}`]) {
    const r = gate(capture(`gate_store_ok dcstore acquire`), { dcstore: storeStub(reply) });
    assert.match(r.out, /^status=2$/m, `${reply}: ${r.out}${r.err}`);
  }
  const empty = gate(capture(`gate_store_ok dcstore acquire`), { dcstore: "exit 0" });
  assert.match(empty.out, /^status=2$/m, empty.out + empty.err);
});

test("a store that exited non-zero is a refusal even if its reply says ok", () => {
  const r = gate(capture(`gate_store_ok dcstore acquire`), { dcstore: storeStub(`{"ok":true}`, 3) });
  assert.match(r.out, /^status=[1-9]/m, r.out + r.err);
  assert.doesNotMatch(r.out, /^status=0$/m);
});

test("an ok:true store reply is passed through unchanged", () => {
  const reply = `{"ok":true,"lease":{"token":"abc"}}`;
  const r = gate(capture(`gate_store_ok dcstore acquire`), { dcstore: storeStub(reply) });
  assert.match(r.out, /^status=0$/m, r.out + r.err);
  assert.match(r.out, /^\{"ok":true,"lease":\{"token":"abc"\}\}$/m);
});

test("a seeded task is the local repository, then a ready workbench item of it", () => {
  const r = gate(`gate_seed_task dcstore "$PWD/s.sqlite" VERIFY-1 >/dev/null\ncat calls.log`, {
    dcstore: `printf '%s\\n' "$*" >> calls.log\nprintf '%s\\n' '{"ok":true}'`,
  });
  assert.equal(r.status, 0, r.err);
  const [first, second, ...rest] = r.out.trim().split("\n");
  assert.deepEqual(rest, []);
  assert.match(first, /^--db \S+\/s\.sqlite local-repository$/);
  assert.match(second, /^--db \S+\/s\.sqlite work --method items\.put --input /);
  const input = JSON.parse(second.slice(second.indexOf("--input ") + "--input ".length));
  assert.deepEqual(input, {
    request_id: "seed-VERIFY-1",
    id: "VERIFY-1",
    expected_revision: 0,
    title: "VERIFY-1",
    status: "ready",
    repository_ids: ["this-repo"],
    primary_repository_id: "this-repo",
    scope: {},
  });
});

test("seeding a task the store refuses is an error", () => {
  const r = gate(capture(`gate_seed_task dcstore "$PWD/s.sqlite" VERIFY-1`), {
    dcstore: `if [ "$3" = work ]; then printf '%s\\n' '${REFUSED}'; else printf '%s\\n' '{"ok":true}'; fi`,
  });
  assert.match(r.out, /^status=2$/m, r.out + r.err);
});

// ---------------------------------------------------------------- on_exit

/**
 * Runs verify.sh's real on_exit and its trap line in a scratch script, with the
 * variables the trap reads and `body` as the script's remaining work. The trap
 * is cut out of verify.sh rather than copied here, so a change to it is what
 * this runs.
 * @param {string} body
 * @param {string} shell
 */
function runOnExit(body, shell) {
  const lines = readFileSync(path.join(ROOT, "verify.sh"), "utf8").split("\n");
  const start = lines.findIndex((l) => l.startsWith("on_exit() {"));
  assert.ok(start >= 0, "verify.sh no longer defines on_exit()");
  const end = lines.findIndex((l, i) => i > start && l === "}");
  const trap = lines.findIndex((l, i) => i > end && l === "trap on_exit EXIT");
  assert.ok(end > start && trap > end, "on_exit() or its trap line moved; update this test");
  const script = [
    "set -euo pipefail",
    "VERDICT_REACHED=0",
    "STEP_NAME=''",
    "step_mark() { :; }",
    ...lines.slice(start, trap + 1),
    body,
  ].join("\n");
  const dir = mkdtempSync(path.join(tmpdir(), "on-exit-"));
  const file = path.join(dir, "fixture.sh");
  writeFileSync(file, script);
  const run = spawnSync(shell, [file], { encoding: "utf8" });
  return { status: run.status, err: run.stderr };
}

for (const shell of ["/bin/bash", "bash"]) {
  test(`on_exit never exits 0 before a verdict: an unbound variable in arithmetic (${shell})`, () => {
    const run = runOnExit('echo before\nx=$(( not_a_variable + 1 ))\necho after', shell);
    assert.notEqual(run.status, 0, `the script aborted and exited 0:\n${run.err}`);
    assert.match(run.err, /INCOMPLETE/);
  });

  test(`on_exit turns a plain exit 0 before the verdict into a failure (${shell})`, () => {
    assert.equal(runOnExit("exit 0", shell).status, 1);
  });

  test(`on_exit keeps a non-zero status it was handed (${shell})`, () => {
    assert.equal(runOnExit("exit 7", shell).status, 7);
  });

  test(`on_exit leaves a reached verdict's success alone (${shell})`, () => {
    assert.equal(runOnExit("VERDICT_REACHED=1\nexit 0", shell).status, 0);
  });
}

// ---------------------------------------------------------------- cargo target

/** Runs crates_target_dir with CARGO_TARGET_DIR set to value (undefined: unset). */
function targetDir(value) {
  const env = { ...process.env };
  delete env.CARGO_TARGET_DIR;
  if (value !== undefined) env.CARGO_TARGET_DIR = value;
  const run = spawnSync("bash", ["-c", 'set -euo pipefail\nsource "$1"\ncrates_target_dir', "gate", LIB], { encoding: "utf8", env });
  return { status: run.status, out: run.stdout.trim(), err: run.stderr };
}

// A lane exports its own CARGO_TARGET_DIR, and cargo (run in crates/) builds
// there. The gate read crates/target/debug/dcstore regardless and failed with
// "No such file or directory" after a build that had succeeded.
test("the crates target directory follows CARGO_TARGET_DIR the way cargo does", () => {
  assert.deepEqual(targetDir(undefined), { status: 0, out: "crates/target", err: "" });
  assert.deepEqual(targetDir(""), { status: 0, out: "crates/target", err: "" });
  assert.deepEqual(targetDir("/lane/target-pin"), { status: 0, out: "/lane/target-pin", err: "" });
  // cargo resolves a relative value against its working directory, crates/.
  assert.deepEqual(targetDir("out/t"), { status: 0, out: "crates/out/t", err: "" });
});

test("verify.sh names no Rust binary under a hard-coded crates/target", () => {
  const body = readFileSync(path.join(ROOT, "verify.sh"), "utf8");
  const hard = body.split("\n").map((l, i) => [i + 1, l]).filter(([, l]) => /crates\/target\/(debug|release)\//.test(l) && !/^\s*#/.test(l));
  assert.deepEqual(hard, [], "resolve it through crates_target_dir");
});

// ---------------------------------------------------------------- footprint & benchmark gate

const FOOTPRINT_SCRIPT = path.join(HERE, "check-footprint-perf.sh");

function footprintBudgets(overrides = {}) {
  const cfg = {
    STARTUP_RUNS: 5,
    MANVI_MAX_BYTES_LINUX_AMD64: 1024,
    MANVI_DESKTOP_MAX_BYTES_LINUX_AMD64: 512,
    ANTHROPIC_ACCOUNT_MAX_BYTES_LINUX_AMD64: 256,
    MANVI_MAX_BYTES_WINDOWS_AMD64: 1024,
    MANVI_MAX_STARTUP_MS_LINUX_AMD64: 5000,
    MANVI_MAX_STARTUP_MS_WINDOWS_AMD64: 5000,
    MANVI_MAX_RSS_KIB_LINUX_AMD64: 524288,
    BENCH_BUDGETS_LINUX_AMD64: "./tools ^BenchmarkSchemas$ BenchmarkSchemas 8",
    ...overrides,
  };
  return [
    `STARTUP_RUNS=${cfg.STARTUP_RUNS}`,
    `MANVI_MAX_BYTES_LINUX_AMD64=${cfg.MANVI_MAX_BYTES_LINUX_AMD64}`,
    `MANVI_DESKTOP_MAX_BYTES_LINUX_AMD64=${cfg.MANVI_DESKTOP_MAX_BYTES_LINUX_AMD64}`,
    `ANTHROPIC_ACCOUNT_MAX_BYTES_LINUX_AMD64=${cfg.ANTHROPIC_ACCOUNT_MAX_BYTES_LINUX_AMD64}`,
    `MANVI_MAX_BYTES_WINDOWS_AMD64=${cfg.MANVI_MAX_BYTES_WINDOWS_AMD64}`,
    `MANVI_MAX_STARTUP_MS_LINUX_AMD64=${cfg.MANVI_MAX_STARTUP_MS_LINUX_AMD64}`,
    `MANVI_MAX_STARTUP_MS_WINDOWS_AMD64=${cfg.MANVI_MAX_STARTUP_MS_WINDOWS_AMD64}`,
    `MANVI_MAX_RSS_KIB_LINUX_AMD64=${cfg.MANVI_MAX_RSS_KIB_LINUX_AMD64}`,
    `BENCH_BUDGETS_LINUX_AMD64='\n${cfg.BENCH_BUDGETS_LINUX_AMD64}\n'`,
  ].join("\n");
}

test("footprint gate rejects oversized manvi, desktop, and account binaries", () => {
  const budgets = footprintBudgets({
    MANVI_MAX_BYTES_LINUX_AMD64: 32,
    MANVI_DESKTOP_MAX_BYTES_LINUX_AMD64: 32,
    ANTHROPIC_ACCOUNT_MAX_BYTES_LINUX_AMD64: 32,
  });
  for (const kind of ["manvi", "desktop", "account"]) {
    const r = gate(
      [
        `cat > budgets.env <<'ENV'\n${budgets}\nENV`,
        `python3 -c 'open("fakebin", "wb").write(b"x" * 128)'`,
        `chmod +x fakebin`,
        capture(`bash "${FOOTPRINT_SCRIPT}" --binary "$PWD/fakebin" --kind ${kind} --os linux --arch amd64 --budgets "$PWD/budgets.env" --skip-startup --skip-bench`),
      ].join("\n"),
    );
    assert.match(r.out, /^status=1$/m, `${kind}: ${r.out}${r.err}`);
    assert.match(r.err, new RegExp(`FAIL: ${kind} binary size 128 B .* exceeds linux/amd64 ceiling 32 B`));
  }
});

test("footprint gate rejects slow cold startups exceeding min-of-5 ceiling", () => {
  const budgets = footprintBudgets({
    STARTUP_RUNS: 5,
    MANVI_MAX_BYTES_LINUX_AMD64: 4096,
    MANVI_MAX_STARTUP_MS_LINUX_AMD64: 5,
  });
  const r = gate(
    [
      `cat > budgets.env <<'ENV'\n${budgets}\nENV`,
      `cat > fakebin <<'SH'\n#!/usr/bin/env bash\nsleep 0.03\necho manvi\nSH`,
      `chmod +x fakebin`,
      capture(`bash "${FOOTPRINT_SCRIPT}" --binary "$PWD/fakebin" --os linux --arch amd64 --budgets "$PWD/budgets.env" --skip-bench`),
    ].join("\n"),
  );
  assert.match(r.out, /^status=1$/m, r.out + r.err);
  assert.match(r.err, /FAIL: manvi cold startup min-of-5 .* exceeds linux\/amd64 ceiling 5 ms/);
});

test("footprint gate rejects peak RSS regressions on Unix and skips RSS on windows/amd64", () => {
  const unixBudgets = footprintBudgets({
    STARTUP_RUNS: 2,
    MANVI_MAX_BYTES_LINUX_AMD64: 4096,
    MANVI_MAX_RSS_KIB_LINUX_AMD64: 1,
  });
  const unixRun = gate(
    [
      `cat > budgets.env <<'ENV'\n${unixBudgets}\nENV`,
      `cat > fakebin <<'SH'\n#!/usr/bin/env bash\necho manvi\nSH`,
      `chmod +x fakebin`,
      capture(`bash "${FOOTPRINT_SCRIPT}" --binary "$PWD/fakebin" --os linux --arch amd64 --budgets "$PWD/budgets.env" --skip-bench`),
    ].join("\n"),
  );
  assert.match(unixRun.out, /^status=1$/m, unixRun.out + unixRun.err);
  assert.match(unixRun.err, /FAIL: manvi peak RSS .* exceeds linux\/amd64 ceiling 1 KiB/);

  const winBudgets = footprintBudgets({
    STARTUP_RUNS: 2,
    MANVI_MAX_BYTES_WINDOWS_AMD64: 4096,
    MANVI_MAX_STARTUP_MS_WINDOWS_AMD64: 5000,
  });
  const winRun = gate(
    [
      `cat > budgets.env <<'ENV'\n${winBudgets}\nENV`,
      `cat > fakebin <<'SH'\n#!/usr/bin/env bash\necho manvi\nSH`,
      `chmod +x fakebin`,
      capture(`bash "${FOOTPRINT_SCRIPT}" --binary "$PWD/fakebin" --os windows --arch amd64 --budgets "$PWD/budgets.env" --skip-bench`),
    ].join("\n"),
  );
  assert.match(winRun.out, /^status=0$/m, winRun.out + winRun.err);
  assert.doesNotMatch(winRun.out, /peak RSS/);
});

test("footprint gate rejects failing Go benchmarks", () => {
  const budgets = footprintBudgets();
  const r = gate(
    [
      `cat > budgets.env <<'ENV'\n${budgets}\nENV`,
      `mkdir -p mod`,
      capture(`bash "${FOOTPRINT_SCRIPT}" --bench-only --os linux --arch amd64 --module-dir "$PWD/mod" --budgets "$PWD/budgets.env"`),
    ].join("\n"),
    {
      go: `echo 'FAIL\tgithub.com/bharathvbcr/Manvi/manvi/tools [build failed]'\nexit 1`,
    },
  );
  assert.match(r.out, /^status=1$/m, r.out + r.err);
  assert.match(r.err, /FAIL: go benchmark \.\/tools .* exited 1/);
});

test("footprint gate rejects benchmark allocs/op regressions and writes summary table on pass", () => {
  const budgets = footprintBudgets({
    BENCH_BUDGETS_LINUX_AMD64: "./tools ^BenchmarkSchemas$ BenchmarkSchemas 8",
  });
  const regressed = gate(
    [
      `cat > budgets.env <<'ENV'\n${budgets}\nENV`,
      `mkdir -p mod`,
      capture(`bash "${FOOTPRINT_SCRIPT}" --bench-only --os linux --arch amd64 --module-dir "$PWD/mod" --budgets "$PWD/budgets.env"`),
    ].join("\n"),
    {
      go: `echo 'BenchmarkSchemas-4   1   25000 ns/op   8000 B/op   42 allocs/op'\necho PASS`,
    },
  );
  assert.match(regressed.out, /^status=1$/m, regressed.out + regressed.err);
  assert.match(regressed.err, /FAIL: benchmark BenchmarkSchemas allocated 42 allocs\/op \(ceiling 8/);

  const passing = gate(
    [
      `cat > budgets.env <<'ENV'\n${footprintBudgets({ STARTUP_RUNS: 2, MANVI_MAX_BYTES_LINUX_AMD64: 4096 })}\nENV`,
      `cat > fakebin <<'SH'\n#!/usr/bin/env bash\necho manvi\nSH`,
      `chmod +x fakebin`,
      `mkdir -p mod`,
      `bash "${FOOTPRINT_SCRIPT}" --binary "$PWD/fakebin" --os linux --arch amd64 --module-dir "$PWD/mod" --budgets "$PWD/budgets.env" --summary-file "$PWD/summary.md"`,
      `cat "$PWD/summary.md"`,
    ].join("\n"),
    {
      go: `echo 'BenchmarkSchemas-4   1   25000 ns/op   5000 B/op   4 allocs/op'\necho PASS`,
    },
  );
  assert.equal(passing.status, 0, passing.out + passing.err);
  assert.match(passing.out, /### Footprint and benchmark gate \(linux\/amd64\)/);
  assert.match(passing.out, /\| manvi binary size \|.*\| PASS \|/);
  assert.match(passing.out, /\| `BenchmarkSchemas` \| 4 allocs\/op \(5000 B\/op\) \| <= 8 allocs\/op \| PASS \|/);
});

// One iteration also counts whatever the Go runtime allocates meanwhile, so a
// zero ceiling failed at random: 32 of 300 runs of unchanged code read 1.
test("footprint gate: a stray allocation in one run passes, a regression in every run still fails", () => {
  const run = (go) =>
    gate(
      [
        `cat > budgets.env <<'ENV'\n${footprintBudgets({ BENCH_BUDGETS_LINUX_AMD64: "./agent ^BenchmarkPlan$ BenchmarkPlan/under 0" })}\nENV`,
        `mkdir -p mod`,
        capture(`bash "${FOOTPRINT_SCRIPT}" --bench-only --os linux --arch amd64 --module-dir "$PWD/mod" --budgets "$PWD/budgets.env"`),
        `wc -l < mod/runs | tr -d ' ' | sed 's/^/runs=/'`,
      ].join("\n"),
      { go },
    );
  const line = (allocs) => `echo 'BenchmarkPlan/under-4   1   25000 ns/op   ${allocs * 16} B/op   ${allocs} allocs/op'`;

  const stray = run(`echo x >> runs\nif [ "$(wc -l < runs)" -eq 1 ]; then ${line(1)}; else ${line(0)}; fi`);
  assert.match(stray.out, /^status=0$/m, stray.out + stray.err);
  assert.match(stray.out, /BenchmarkPlan\/under = 0 allocs\/op <= 0 .*lowest of 2 runs: 1, 0\) \[OK\]/);
  assert.match(stray.out, /^runs=2$/m, "it stops at the first run within the ceiling");

  const regressed = run(`echo x >> runs\n${line(1)}`);
  assert.match(regressed.out, /^status=1$/m, regressed.out + regressed.err);
  assert.match(regressed.err, /FAIL: benchmark BenchmarkPlan\/under allocated 1 allocs\/op \(ceiling 0, .*lowest of 5 runs: 1, 1, 1, 1, 1\)/);
  assert.match(regressed.out, /^runs=5$/m);

  const clean = run(`echo x >> runs\n${line(0)}`);
  assert.match(clean.out, /^status=0$/m, clean.out + clean.err);
  assert.match(clean.out, /^runs=1$/m, "a benchmark within its ceiling is not repeated");

  const crashed = run(`echo x >> runs\nif [ "$(wc -l < runs)" -eq 1 ]; then ${line(1)}; else echo panic; exit 2; fi`);
  assert.match(crashed.out, /^status=1$/m, "a repeat that crashes is a failure, not a pass");
  assert.match(crashed.err, /FAIL: go benchmark \.\/agent .* exited 2/);
});

test("footprint gate reports NOT COVERED, exit 3, for a platform with no measured ceiling, never a pass", () => {
  // The budgets file defines linux/amd64 only; the target is darwin/arm64.
  const r = gate(
    [
      `cat > budgets.env <<'ENV'\n${footprintBudgets()}\nENV`,
      `cat > fakebin <<'SH'\n#!/usr/bin/env bash\necho manvi\nSH`,
      `chmod +x fakebin`,
      `mkdir -p mod`,
      capture(`bash "${FOOTPRINT_SCRIPT}" --binary "$PWD/fakebin" --os darwin --arch arm64 --module-dir "$PWD/mod" --budgets "$PWD/budgets.env" --summary-file "$PWD/summary.md"`),
      `cat "$PWD/summary.md"`,
    ].join("\n"),
    { go: `echo 'BenchmarkSchemas-4   1   25000 ns/op   5000 B/op   4 allocs/op'\necho PASS` },
  );
  assert.match(r.out, /^status=3$/m, r.out + r.err);
  assert.match(r.out, /NOT COVERED: manvi binary size has no measured ceiling for darwin\/arm64/);
  assert.match(r.out, /NOT COVERED: manvi cold startup has no measured ceiling/);
  assert.match(r.out, /NOT COVERED: manvi peak RSS has no measured ceiling/);
  assert.match(r.out, /NOT COVERED: Go hot-path benchmarks \(allocs\/op\) has no measured ceiling/);
  assert.doesNotMatch(r.out, /\[OK\]/, "no check ran, so none may print OK");
  assert.match(r.out, /\| manvi binary size \| not measured \| none \(MANVI_MAX_BYTES_DARWIN_ARM64\) \| NOT COVERED \|/);
});

test("footprint gate: a failure outranks NOT COVERED, and a release kind has its own ceilings", () => {
  const budgets = footprintBudgets({ MANVI_MAX_BYTES_LINUX_AMD64: 32 });
  const failing = gate(
    [
      `cat > budgets.env <<'ENV'\n${budgets}\nENV`,
      `python3 -c 'open("fakebin", "wb").write(b"x" * 128)'`,
      capture(`bash "${FOOTPRINT_SCRIPT}" --binary "$PWD/fakebin" --os linux --arch amd64 --budgets "$PWD/budgets.env" --skip-startup --skip-bench`),
    ].join("\n"),
  );
  assert.match(failing.out, /^status=1$/m, failing.out + failing.err);
  // manvi-release reads MANVI_RELEASE_* names, which the budgets file does not define.
  const release = gate(
    [
      `cat > budgets.env <<'ENV'\n${footprintBudgets()}\nENV`,
      `python3 -c 'open("fakebin", "wb").write(b"x" * 128)'`,
      capture(`bash "${FOOTPRINT_SCRIPT}" --binary "$PWD/fakebin" --kind manvi-release --os linux --arch amd64 --budgets "$PWD/budgets.env" --skip-startup --skip-bench`),
    ].join("\n"),
  );
  assert.match(release.out, /^status=3$/m, release.out + release.err);
  assert.match(release.out, /NOT COVERED: manvi-release binary size has no measured ceiling for linux\/amd64 \(MANVI_RELEASE_MAX_BYTES_LINUX_AMD64\)/);
});

test("the committed budgets file enforces only measured platforms and records a measurement date beside each", () => {
  const body = readFileSync(path.join(HERE, "footprint-budgets.env"), "utf8");
  const defined = body.split("\n").filter((l) => /^[A-Z0-9_]+=/.test(l) && !/^STARTUP_RUNS=/.test(l)).map((l) => l.split("=")[0]);
  assert.ok(defined.length > 0);
  // darwin/arm64 (2026-12-15) and linux/amd64 (a8af90e6) are the platforms with a
  // recorded measurement; nothing else may carry a ceiling.
  const measured = {
    DARWIN_ARM64: /Measured \d{4}-\d{2}-\d{2} on a darwin\/arm64/,
    LINUX_AMD64: /Measured \d{4}-\d{2}-\d{2} on linux\/amd64/,
  };
  for (const name of defined) {
    const key = Object.keys(measured).find((k) => name.endsWith("_" + k));
    assert.ok(key, `${name} is defined for a platform with no recorded measurement`);
    assert.match(body, measured[key], `${name}: no dated measurement is recorded for ${key}`);
  }
});

test("footprint and benchmark gate step lives in the checks leg and keeps ALL_LEGS unchanged", () => {
  assert.deepEqual(listLegs(), ["go-test", "rust", "checks", "bench"]);
  const checksSteps = legRegions()
    .filter((r) => r.leg === "checks")
    .flatMap((r) => r.steps);
  assert.ok(
    checksSteps.some((s) => s === 'step "Go - footprint and benchmark gate"'),
    `expected footprint gate step inside checks leg, got: ${checksSteps.join(", ")}`,
  );
});

// ---------------------------------------------------------------- pre-commit & AGENTS.md

test(".pre-commit-config.yaml is valid YAML, uses repo: local (or SHA-pinned repos), excludes bench fixtures, and references existing scripts", () => {
  const cfgPath = path.join(ROOT, ".pre-commit-config.yaml");
  assert.ok(existsSync(cfgPath), ".pre-commit-config.yaml must exist at repo root");
  const raw = readFileSync(cfgPath, "utf8");
  const nonComments = raw
    .split("\n")
    .filter((l) => !/^\s*#/.test(l))
    .join("\n");

  // Validate YAML syntax via the hygiene script itself.
  const yamlCheck = spawnSync("python3", [path.join(HERE, "pre-commit-hygiene.py"), "yaml", cfgPath], {
    encoding: "utf8",
  });
  assert.equal(yamlCheck.status, 0, `.pre-commit-config.yaml failed YAML validation:\n${yamlCheck.stderr}`);

  // Every repo entry must be `local`, or if external, pinned by a 40-char commit SHA.
  const repoLines = [...nonComments.matchAll(/^\s*-\s*repo:\s*(\S+)/gm)].map((m) => m[1]);
  assert.ok(repoLines.length >= 1, ".pre-commit-config.yaml must declare at least one repo");
  assert.ok(repoLines.includes("local"), ".pre-commit-config.yaml must include a repo: local section");
  for (const repo of repoLines) {
    if (repo === "local") continue;
    const block = nonComments.slice(nonComments.indexOf(`repo: ${repo}`));
    const rev = /^\s*rev:\s*["']?([^"'\s#]+)["']?/m.exec(block)?.[1] ?? "";
    assert.match(rev, /^[0-9a-f]{40}$/, `external pre-commit repo ${repo} must be pinned to a 40-char commit SHA, got '${rev}'`);
  }

  // Global exclusion must protect bench/tasks/ and bench/results/.
  assert.match(nonComments, /^exclude:\s*.*bench\/tasks\/.*bench\/results\//m, "must exclude bench/tasks/ and bench/results/");

  // Required hook IDs across Go, Rust, Python, docs/contracts, and hygiene.
  const hookIds = [...nonComments.matchAll(/^\s*-\s*id:\s*([a-z0-9-]+)\s*$/gm)].map((m) => m[1]);
  const expectedIds = [
    "go-fmt",
    "golangci-lint",
    "rust-fmt-crates",
    "rust-fmt-native",
    "ruff-check",
    "check-stack-docs",
    "check-parity-matrix",
    "check-benchmark-docs",
    "check-contracts",
    "check-merge-conflict",
    "check-json",
    "check-yaml",
    "trailing-whitespace",
  ];
  for (const id of expectedIds) {
    assert.ok(hookIds.includes(id), `.pre-commit-config.yaml is missing required hook '${id}'`);
  }

  // Every scripts/... path referenced in entry lines must exist on disk.
  const entries = [...nonComments.matchAll(/^\s*entry:\s*(.+)$/gm)].map((m) => m[1].trim());
  assert.equal(entries.length, hookIds.length, "every hook must declare an entry");
  const pkg = JSON.parse(readFileSync(path.join(ROOT, "package.json"), "utf8"));
  for (const entry of entries) {
    for (const m of entry.matchAll(/\b(scripts\/[A-Za-z0-9_./-]+)/g)) {
      assert.ok(existsSync(path.join(ROOT, m[1])), `pre-commit entry references missing file: ${m[1]}`);
    }
    const npmRun = /\bnpm run ([A-Za-z0-9:_-]+)/.exec(entry);
    if (npmRun) {
      assert.ok(
        Object.prototype.hasOwnProperty.call(pkg.scripts ?? {}, npmRun[1]),
        `pre-commit entry references unknown package.json script: ${npmRun[1]}`,
      );
    }
  }
});

test("pre-commit-hygiene.py fails closed on conflict markers, invalid JSON/YAML, and trailing whitespace", () => {
  const hygiene = path.join(HERE, "pre-commit-hygiene.py");
  const dir = mkdtempSync(path.join(tmpdir(), "pre-commit-hygiene-"));

  const cleanGo = path.join(dir, "clean.go");
  writeFileSync(cleanGo, 'package p\nvar s = "answer \u2028 ok"\n');
  assert.equal(spawnSync("python3", [hygiene, "trailing-whitespace", cleanGo], { encoding: "utf8" }).status, 0);
  assert.equal(spawnSync("python3", [hygiene, "merge-conflict", cleanGo], { encoding: "utf8" }).status, 0);

  const conflictFile = path.join(dir, "conflict.txt");
  writeFileSync(conflictFile, "a\n<<<<<<< HEAD\nb\n=======\nc\n>>>>>>> branch\n");
  const mc = spawnSync("python3", [hygiene, "merge-conflict", conflictFile], { encoding: "utf8" });
  assert.equal(mc.status, 1);
  assert.match(mc.stderr, /merge conflict marker/);

  const badJson = path.join(dir, "bad.json");
  writeFileSync(badJson, '{"a": 1,}\n');
  const bj = spawnSync("python3", [hygiene, "json", badJson], { encoding: "utf8" });
  assert.equal(bj.status, 1);
  assert.match(bj.stderr, /invalid JSON/);

  const badYaml = path.join(dir, "bad.yaml");
  writeFileSync(badYaml, "repos:\n\t- repo: local\n");
  const by = spawnSync("python3", [hygiene, "yaml", badYaml], { encoding: "utf8" });
  assert.equal(by.status, 1);

  const wsFile = path.join(dir, "ws.go");
  writeFileSync(wsFile, "package p   \n");
  const tw = spawnSync("python3", [hygiene, "trailing-whitespace", wsFile], { encoding: "utf8" });
  assert.equal(tw.status, 1);
  assert.match(tw.stderr, /trailing whitespace/);
});

test("pre-commit-run.sh fails closed when gofmt finds unformatted files or a pinned tool is missing", () => {
  const runner = path.join(HERE, "pre-commit-run.sh");
  const dir = mkdtempSync(path.join(tmpdir(), "pre-commit-run-"));
  const badGo = path.join(dir, "bad.go");
  writeFileSync(badGo, "package p\nfunc f(){}\n");

  const fmtRun = spawnSync("bash", [runner, "go-fmt", badGo], { encoding: "utf8" });
  assert.equal(fmtRun.status, 1, "go-fmt must fail closed on unformatted Go files");
  assert.match(fmtRun.stderr, /gofmt required/);

  // With an empty PATH containing only standard utilities (no golangci-lint), it must fail closed with the pinned version.
  const emptyBin = mkdtempSync(path.join(tmpdir(), "pre-commit-emptybin-"));
  const missingLint = spawnSync("/bin/bash", [runner, "golangci-lint"], {
    encoding: "utf8",
    env: { PATH: emptyBin, HOME: process.env.HOME ?? tmpdir() },
  });
  assert.equal(missingLint.status, 1, "golangci-lint hook must fail closed when binary is absent");
  assert.match(missingLint.stderr, new RegExp(VERSIONS.GOLANGCI_LINT_VERSION.replace(/\./g, "\\.")));
});

test("root AGENTS.md documents verify.sh legs, sibling setup, check scripts, and pre-commit", () => {
  const agentsPath = path.join(ROOT, "AGENTS.md");
  assert.ok(existsSync(agentsPath), "AGENTS.md must exist at repo root");
  const body = readFileSync(agentsPath, "utf8");
  for (const leg of LEGS) {
    assert.match(body, new RegExp(`--leg ${leg}`), `AGENTS.md must document ./verify.sh --leg ${leg}`);
  }
  for (const required of [
    "./verify.sh",
    "scripts/fetch-modules.sh",
    "pre-commit install",
    "pre-commit run --all-files",
    "node scripts/gen-docs.mjs --check",
    "npm run check:parity-matrix",
    "npm run check:benchmark-docs",
    "npm run check:contracts",
    "scripts/tool-versions.env",
  ]) {
    assert.ok(body.includes(required), `AGENTS.md must document '${required}'`);
  }
});



test("the local model server gives each request slot the whole LOCAL_PROBE_CTX", { skip: process.platform === "win32" }, () => {
  const dir = mkdtempSync(path.join(tmpdir(), "local-server-"));
  const cache = path.join(dir, "cache");
  const env = Object.fromEntries([...readFileSync(path.join(HERE, "local-model.env"), "utf8").matchAll(/^([A-Z0-9_]+)=(.*)$/gm)].map((m) => [m[1], m[2]]));
  // Stand-ins for the downloads, so that only the server's arguments are real.
  const stub = (name, body) => {
    writeFileSync(path.join(dir, name), `#!/bin/bash\n${body}\n`);
    chmodSync(path.join(dir, name), 0o755);
  };
  stub("uname", 'if [[ "$1" == -s ]]; then echo Linux; else echo x86_64; fi');
  stub("curl", 'while (($#)); do if [[ "$1" == -o ]]; then : >"$2"; fi; shift; done');
  stub("sha256sum", `case "$1" in *.tar.gz.part) echo ${env.LLAMA_CPP_SHA256_UBUNTU_X64} ;; *) echo ${env.LOCAL_PROBE_MODEL_SHA256} ;; esac`);
  stub("tar", 'while [[ "$1" != -C ]]; do shift; done; cp "$SERVER_STUB" "$2/llama-server"');
  stub("server", 'printf "%s\\n" "$@" >"$ARGS_FILE.part"; mv "$ARGS_FILE.part" "$ARGS_FILE"; exec sleep 30');
  const args = path.join(dir, "args");
  const run = (action, extra = {}) =>
    spawnSync("bash", [path.join(HERE, "local-model-server.sh"), action, cache], {
      encoding: "utf8",
      timeout: 60_000,
      env: { PATH: `${dir}:${process.env.PATH}`, HOME: dir, SERVER_STUB: path.join(dir, "server"), ARGS_FILE: args, ...extra },
    });
  try {
    const started = run("start", { LOCAL_PROBE_CTX: "8192", LOCAL_PROBE_SLOTS: "3" });
    assert.equal(started.status, 0, started.stderr);
    for (let i = 0; i < 500 && !existsSync(args); i++) spawnSync("sleep", ["0.01"]);
    const got = readFileSync(args, "utf8").split("\n");
    assert.equal(got[got.indexOf("-np") + 1], "3");
    assert.equal(got[got.indexOf("-c") + 1], String(8192 * 3));
    assert.equal(run("start", { LOCAL_PROBE_SLOTS: "0" }).status, 2);
  } finally {
    run("stop");
  }
});
