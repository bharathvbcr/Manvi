import { test } from "node:test";
import assert from "node:assert/strict";
import { existsSync, mkdtempSync, readdirSync, readFileSync, writeFileSync } from "node:fs";
import { spawnSync } from "node:child_process";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { LEGS, compare, parseLeg, parseVerdict } from "./check-verify-gaps.mjs";

const EXPECTED = JSON.parse(readFileSync(new URL("./verify-expected-gaps.json", import.meta.url), "utf8"));

// The verdict verify.sh printed on ubuntu-latest at d6c956f, colour codes and all,
// with its skip list taken from the expected file, so an entry added since (the
// approve-fd re-exec helper) is in it as CI now prints it.
const UBUNTU_SKIPS = EXPECTED.skips.filter((s) => s.os.includes("ubuntu-latest")).map((s) => s.test);
const UBUNTU = [
  "    covered: 874 checks",
  "",
  "\x1b[33mPASS\x1b[0m with gates that did not run:",
  `    - ${UBUNTU_SKIPS.length} of 3005 test(s) skipped, so their assertions did not run: ` + UBUNTU_SKIPS.join(", "),
  // No local line: the checks jobs start a pinned llama.cpp server
  // (scripts/local-model-server.sh), so the local provider's live gate runs.
  "    - anthropic, gemini and xai are verified against scripted servers only.",
  // No footprint line: scripts/footprint-budgets.env holds measured linux/amd64
  // ceilings (a8af90e6), so the checks leg's footprint gate runs on ubuntu.
  // The bench leg's C6 fork denial, which bwrap cannot give (since 2026-11-19).
  "    - bench/stress_test.py: C6 fork denial — the bwrap profile has no seccomp filter, so a Linux worker can fork (the macOS sandbox-exec profile denies it)",
  "",
].join("\n");

test("the ubuntu verdict CI produced is fully expected", () => {
  const found = parseVerdict(UBUNTU);
  assert.equal(found.skips.length, UBUNTU_SKIPS.length);
  assert.equal(found.gaps.length, 2);
  assert.deepEqual(compare(found, EXPECTED, "ubuntu-latest"), { unexpectedGaps: [], unexpectedSkips: [], stale: [] });
});

test("a new NOT COVERED line fails", () => {
  const found = parseVerdict(UBUNTU.replace("    - anthropic,", "    - sqlite3 not on PATH — schema readability is unverified here\n    - anthropic,"));
  assert.deepEqual(compare(found, EXPECTED, "ubuntu-latest").unexpectedGaps, [
    "sqlite3 not on PATH — schema readability is unverified here",
  ]);
});

// The local provider's live gate used to be excused on every runner because no
// local model server listened there. The checks jobs now start one, so a run in
// which the gate made no request is a failure, on either runner.
test("the local provider gate not running fails the checks leg", () => {
  const local = "local — this gate makes no request. The harness reports:";
  const found = parseVerdict(UBUNTU.replace("    - anthropic,", `    - ${local}\n    - anthropic,`));
  for (const os of ["ubuntu-latest", "macos-latest"]) {
    assert.deepEqual(compare(found, EXPECTED, os, "default", "checks").unexpectedGaps.filter((g) => g.startsWith("local")), [local], os);
  }
});

test("a new skipped test fails, and an OS-specific skip is not expected elsewhere", () => {
  const found = parseVerdict(UBUNTU.replace("did not run: ", "did not run: example.com/pkg.TestNew, "));
  assert.deepEqual(compare(found, EXPECTED, "ubuntu-latest").unexpectedSkips, ["example.com/pkg.TestNew"]);
  const mac = compare(parseVerdict(UBUNTU), EXPECTED, "macos-latest");
  assert.ok(mac.unexpectedSkips.some((s) => s.endsWith("TestSpellingVariantOfACreatedDirectoryCannotEscape")));
});

test("a clean PASS has no gaps, and a log with no verdict is not a pass", () => {
  assert.deepEqual(parseVerdict("\x1b[32mPASS\x1b[0m all gates\n"), { verdict: true, gaps: [], skips: [] });
  assert.equal(parseVerdict("FAIL go test\n").verdict, false);
});

test("every expected entry says why", () => {
  for (const entry of [...EXPECTED.gaps, ...EXPECTED.skips]) {
    assert.ok(entry.why && entry.why.length > 10, JSON.stringify(entry));
    assert.ok(entry.os.length > 0, JSON.stringify(entry));
  }
});

test("the macos verdict CI produced is fully expected", () => {
  // verify.sh (macos-latest) at d6c956f, attempt 2: APFS runs the three
  // spelling tests, so four skips rather than seven; plus the approve-fd re-exec
  // helper, which skips on both runners since it was added, as do the TUI pty
  // and killed-save re-exec helpers. Since 2026-11-09 (ft-7a1354a5) it also
  // skips the ESC-[ boundary test (every platform) and the XDG-in-repo test
  // (darwin's user config dir ignores XDG), both measured on macOS. The w23 MCP
  // and containment lane adds four more that fire on every platform: three
  // re-exec helpers and the RegisterServer test that has no production caller
  // (the two legacy timeout tests under ft-efcc471a now run). The
  // two case-fold defect records (ft-8b005379) are gone: the aliasing is refused
  // and their tests run; the one skip that remains is the treefile test that needs
  // a case-sensitive volume, which APFS is not. Five Linux-only tests join them,
  // from run 51601266035, the first macOS go-test leg to reach this check since
  // they were added. The live Jarvis test and four bubblewrap tests were added
  // from their skip conditions, before a macOS run had reached them.
  const skips = [
    "github.com/bharathvbcr/Manvi/manvi/mcp.TestJarvisMCPRuntimeSmoke",
    "github.com/bharathvbcr/Manvi/manvi/serve.TestAffectedTestsThatRanNothingAreNotRun/private_copy",
    "github.com/bharathvbcr/Manvi/manvi/serve.TestRequiredChecksSeeIgnoredBuildOutputs",
    "github.com/bharathvbcr/Manvi/manvi/serve.TestRequiredCargoCheckBuildsBesideAReadOnlyTarget",
    "github.com/bharathvbcr/Manvi/manvi/serve.TestBaselineComparesWholeRunsOfRealTools",
    "github.com/bharathvbcr/Manvi/manvi/agent.TestSpendBreakerLinuxXDGSplitAndLegacyFallback",
    "github.com/bharathvbcr/Manvi/manvi/sandbox.TestBwrapWorkspaceIsolationLive",
    "github.com/bharathvbcr/Manvi/manvi/sandbox.TestBwrapAbsentGitAdminPathsLive",
    "github.com/bharathvbcr/Manvi/manvi/sandbox.TestLinuxBwrapNetnsProxyBridgeLive",
    "github.com/bharathvbcr/Manvi/manvi/ui/tui.TestClipboardHeadlessLinuxSkipsX11AndWayland",
    "github.com/bharathvbcr/Manvi/manvi/ui/input.TestAdvReadBoundaryInsideStartMarkerWithGapPastEscapeDelay",
    "github.com/bharathvbcr/Manvi/manvi/cmd/manvi.TestZAdvUserConfigViaXDGInsideRepo",
    "github.com/bharathvbcr/Manvi/manvi/codingagent.TestInstalledCodexHandshakeWithoutModelTurn",
    "github.com/bharathvbcr/Manvi/manvi/codingagent.TestInstalledCodexReadOnlyTurn",
    "github.com/bharathvbcr/Manvi/manvi/cmd/manvi.TestApproveFDBareApproverHelper",
    "github.com/bharathvbcr/Manvi/manvi/cmd/manvi.TestTUIPtyHelper",
    "github.com/bharathvbcr/Manvi/manvi/session.TestSaveKillChild",
    "github.com/bharathvbcr/Manvi/manvi/session.TestAdvFirstSaveKillChild",
    "github.com/bharathvbcr/Manvi/manvi/ui/tui.TestEveryUntrustedEventFieldIsCleanedOnTheWayIntoTheFrame/agent",
    "github.com/bharathvbcr/Manvi/manvi/ui/tui.TestEveryUntrustedEventFieldIsCleanedOnTheWayIntoTheFrame/path",
    // Since 2026-11-19: two tests that need an installed agy or Claude Code
    // binary, which no runner has, measured on macOS.
    "github.com/bharathvbcr/Manvi/manvi/codingagent.TestAgyRealBinaryACPHandshakeAndCrossProcessResume",
    "github.com/bharathvbcr/Manvi/manvi/codingagent.TestRealClaudeBinaryStreamJSONHandshake",
    "github.com/bharathvbcr/Manvi/manvi/internal/treefile.TestCheckAliasLeavesBothSpellingsOfAnExistingPairReachable",
    "github.com/bharathvbcr/Manvi/manvi/cmd/geminiproxy.TestAdvB31OpsTransportErrorsOfEveryKindOmitTheKey/tls_handshake_to_http",
    "github.com/bharathvbcr/Manvi/manvi/devcouncil.TestCloneHelperProcess",
    "github.com/bharathvbcr/Manvi/manvi/artifacts.TestZadvHelperProcess",
    "github.com/bharathvbcr/Manvi/manvi/bootstrap.TestZadvHelperProcess",
    "github.com/bharathvbcr/Manvi/manvi/internal/treefile.TestZadvHelperProcess",
    "github.com/bharathvbcr/Manvi/manvi/mcp.TestZadvW23AProgramRegistrationIsNotRefusedBecauseTheTreeDeclaredTheNameFirst",
    // Since the 2026-11-25 consolidation: APFS refuses the non-UTF-8 directory
    // name this b31 adversarial test needs (mkdir: illegal byte sequence).
    "github.com/bharathvbcr/Manvi/manvi/devcouncil.TestAdvB31StreamedListingNonUTF8Name",
    // Since 2026-12-02 (credential fd v1, bca2a7db and 100aba95): the two
    // re-exec helpers skip when the suite reaches them directly.
    "github.com/bharathvbcr/Manvi/manvi/cmd/manvi.TestCredentialFDMainHelper",
    "github.com/bharathvbcr/Manvi/manvi/anthropicaccount.TestExecCredentialFDRealExecHelper",
    // Since 2026-12-19: the opt-in verification-gate ablation reproduction,
    // which skips on every runner unless MANVIBENCH_REPRODUCE_ABLATION=1.
    "github.com/bharathvbcr/Manvi/manvi/cmd/manvibench.TestReproduceVerificationGateAblation",
    // Since 2026-12-27: the opt-in check against a real dcredact, which skips
    // on every runner unless MANVI_TEST_DCREDACT names one.
    "github.com/bharathvbcr/Manvi/manvi/llm/redact.TestScrubTextLooksBehindJSONEscapesWithDcredact",
  ];
  const log = [
    "PASS with gates that did not run:",
    `    - ${skips.length} of 3005 test(s) skipped, so their assertions did not run: ${skips.join(", ")}`,
      "    - anthropic, gemini and xai are verified against scripted servers only.",
  ].join("\n");
  assert.deepEqual(compare(parseVerdict(log), EXPECTED, "macos-latest"), { unexpectedGaps: [], unexpectedSkips: [], stale: [] });
});

test("every expected skip names a Go test that still exists", () => {
  // verify.sh only reports a skip that happened, so an entry whose test was
  // deleted (TestEvidenceRustCompatibility, in cab5166) is never contradicted
  // by a run and would sit here certifying nothing. Entries are
  // <import path>.<Test>[/<subtest>]; the test must be declared in that package.
  const module = "github.com/bharathvbcr/Manvi/manvi/";
  for (const { test: name } of EXPECTED.skips) {
    assert.ok(name.startsWith(module), `${name} is outside ${module}`);
    const parsed = /^(.*?)\.(Test\w+)(\/.*)?$/.exec(name.slice(module.length));
    assert.ok(parsed, `${name} is not <package>.<Test>[/<subtest>]`);
    const [, pkg, top] = parsed;
    const dir = new URL(`../manvi/${pkg}/`, import.meta.url);
    assert.ok(existsSync(dir), `${name}: package directory ${pkg} does not exist`);
    const declared = readdirSync(dir)
      .filter((file) => file.endsWith("_test.go"))
      .some((file) => new RegExp(`^func ${top}\\(`, "m").test(readFileSync(new URL(file, dir), "utf8")));
    assert.ok(declared, `${name}: no func ${top} in ${pkg}; delete the stale entry`);
  }
});

// ---------------------------------------------------------------- fuzz floors
//
// A --fuzz target that cannot reach MANVI_FUZZMIN inputs is named on a line of
// its own with its count. A listed target is accepted only at or above its own
// floor; an unlisted one, or one that fell under its floor, still fails.
const STARVED_LINE = (target, n) => `    - fuzz target ${target} was sampled, not explored: ${n} of 1000000 inputs in 120s`;
const fuzzLog = (...lines) => ["PASS with gates that did not run:", ...lines, ""].join("\n");
const SLOWEST = EXPECTED.fuzz_floors[0];

test("fuzz floors: a listed target at or above its floor is expected", () => {
  const found = parseVerdict(fuzzLog(STARVED_LINE(SLOWEST.target, SLOWEST.floor)));
  assert.deepEqual(compare(found, EXPECTED, "ubuntu-latest", "fuzz", "checks").unexpectedGaps, []);
});

test("fuzz floors: a listed target under its floor fails, and says which floor", () => {
  const found = parseVerdict(fuzzLog(STARVED_LINE(SLOWEST.target, SLOWEST.floor - 1)));
  const [gap] = compare(found, EXPECTED, "ubuntu-latest", "fuzz", "checks").unexpectedGaps;
  assert.match(gap, new RegExp(`below its floor of ${SLOWEST.floor}$`));
});

test("fuzz floors: an unlisted starved target fails, and floors hold only in the fuzz job", () => {
  const unlisted = parseVerdict(fuzzLog(STARVED_LINE("./nowhere:FuzzNew", 5)));
  assert.equal(compare(unlisted, EXPECTED, "ubuntu-latest", "fuzz", "checks").unexpectedGaps.length, 1);
  const listed = parseVerdict(fuzzLog(STARVED_LINE(SLOWEST.target, SLOWEST.floor)));
  assert.equal(compare(listed, EXPECTED, "ubuntu-latest", "default", "checks").unexpectedGaps.length, 1);
  assert.equal(compare(listed, EXPECTED, "macos-latest", "fuzz", "checks").unexpectedGaps.length, 1);
});

test("fuzz floors: a listed target that now clears the input floor is reported, not failed", () => {
  const found = parseVerdict(fuzzLog());
  const result = compare(found, EXPECTED, "ubuntu-latest", "fuzz", "checks");
  assert.deepEqual(result.unexpectedGaps, []);
  assert.ok(result.stale.includes(`fuzz target ${SLOWEST.target} reached the input floor`));
});

test("fuzz floors: every entry is a declared target with a positive floor and a reason", () => {
  for (const f of EXPECTED.fuzz_floors) {
    assert.ok(Number.isInteger(f.floor) && f.floor > 0, JSON.stringify(f));
    assert.ok(f.why && f.why.length > 10, JSON.stringify(f));
    assert.deepEqual(f.modes, ["fuzz"], f.target);
    assert.deepEqual(f.legs, ["checks"], f.target);
    const [, pkg, fn] = /^\.\/(.+):(Fuzz\w+)$/.exec(f.target) ?? [];
    assert.ok(pkg, `${f.target} is not ./<package>:<FuzzTarget>`);
    const dir = new URL(`../manvi/${pkg}/`, import.meta.url);
    const declared = existsSync(dir) && readdirSync(dir).filter((file) => file.endsWith("_test.go"))
      .some((file) => new RegExp(`^func ${fn}\\(`, "m").test(readFileSync(new URL(file, dir), "utf8")));
    assert.ok(declared, `${f.target}: no such fuzz target; delete the stale floor`);
  }
});

// A gap whose message wraps onto deeper-indented lines used to end the parse, so
// every gap printed after it went unchecked.
test("a gap that runs over several lines does not hide the gaps after it", () => {
  const found = parseVerdict([
    "PASS with gates that did not run:",
    "    - a long message that wraps:",
    "                  and carries on here",
    "    - sqlite3 not on PATH — schema readability is unverified here",
    "",
  ].join("\n"));
  assert.deepEqual(found.gaps, ["a long message that wraps: and carries on here", "sqlite3 not on PATH — schema readability is unverified here"]);
});

// ---------------------------------------------------------------- legs
//
// CI runs one verify.sh leg per job. What is checked for a leg is that leg's
// gaps and skips, and a log that does not say it was that leg is refused.

const GUARD = fileURLToPath(new URL("./check-verify-gaps.mjs", import.meta.url));

test("every expected entry names known legs, and gaps and skips sit where verify.sh produces them", () => {
  for (const entry of [...EXPECTED.gaps, ...EXPECTED.skips]) {
    const name = entry.text ?? entry.test;
    assert.ok(Array.isArray(entry.legs) && entry.legs.length > 0, `${name} names no leg`);
    for (const leg of entry.legs) assert.ok(LEGS.includes(leg), `${name} names an unknown leg: ${leg}`);
  }
  // A skip is a Go test that skipped, which only the go-test leg runs; the
  // gaps come from the wire and navigation steps (checks), the dc-parity step
  // (rust), or a bench suite (bench, prefixed with `bench/`).
  for (const s of EXPECTED.skips) assert.deepEqual(s.legs, ["go-test"], s.test);
  for (const g of EXPECTED.gaps) {
    const expectedLeg = g.text.startsWith("bench/")
      ? ["bench"]
      : g.text.startsWith("dc-parity ")
        ? ["rust"]
        : ["checks"];
    assert.deepEqual(g.legs, expectedLeg, g.text);
  }
});

test("a leg is compared only against its own entries", () => {
  const found = parseVerdict(UBUNTU);
  // The whole-script verdict holds every leg's gaps, so judged as one leg the
  // other legs' gaps are unexpected there.
  const asGoTest = compare(found, EXPECTED, "ubuntu-latest", "default", "go-test");
  assert.equal(asGoTest.unexpectedGaps.length, 2, "checks- and bench-leg gaps must not be excused in the go-test leg");
  assert.equal(asGoTest.unexpectedSkips.length, 0);
  const asChecks = compare(found, EXPECTED, "ubuntu-latest", "default", "checks");
  assert.deepEqual(
    asChecks.unexpectedGaps.map((g) => g.split(":")[0]),
    ["bench/stress_test.py"],
    "the bench leg's gap must not be excused in checks",
  );
  const asRust = compare(found, EXPECTED, "ubuntu-latest", "default", "rust");
  assert.equal(asRust.unexpectedGaps.length, 2, "checks- and bench-leg gaps must not be excused in the rust leg");
  const asBench = compare(found, EXPECTED, "ubuntu-latest", "default", "bench");
  assert.equal(asBench.unexpectedGaps.length, 1, "checks-leg gaps must not be excused in the bench leg");
  assert.equal(asChecks.unexpectedSkips.length, UBUNTU_SKIPS.length, "go-test-leg skips must not be excused in the checks leg");
});

test("dc-parity not available fails the rust leg on ubuntu-latest and macos-latest", () => {
  const dcParityGap = "dc-parity not available — cross-repo schema parity was not checked";
  const found = parseVerdict([
    "PASS with gates that did not run:",
    `    - ${dcParityGap}`,
    "",
  ].join("\n"));
  for (const os of ["ubuntu-latest", "macos-latest"]) {
    assert.deepEqual(
      compare(found, EXPECTED, os, "default", "rust").unexpectedGaps,
      [dcParityGap],
      `dc-parity gap must be unexpected on ${os} rust leg`,
    );
  }
});

test("an entry that names no leg excuses nothing in a leg run, and everything in a whole run", () => {
  const found = { gaps: ["g"], skips: [] };
  const expected = { gaps: [{ text: "g", os: ["ubuntu-latest"] }], skips: [] };
  assert.deepEqual(compare(found, expected, "ubuntu-latest", "default", "checks").unexpectedGaps, ["g"]);
  assert.deepEqual(compare(found, expected, "ubuntu-latest", "default", "all").unexpectedGaps, []);
  assert.deepEqual(compare(found, expected, "ubuntu-latest").unexpectedGaps, []);
});

test("the leg line is read, and anything that is not that line is not", () => {
  assert.deepEqual(parseLeg("noise\n\x1b[0mleg: go-test (9 step(s) ran)\nPASS\n"), { leg: "go-test", steps: 9 });
  assert.deepEqual(parseLeg("leg: all (39 step(s) ran)"), { leg: "all", steps: 39 });
  assert.equal(parseLeg("PASS all gates"), null);
  assert.equal(parseLeg("  leg: rust (2 step(s) ran)"), null, "only the line verify.sh prints, at the start of a line");
});

/** Runs the guard CLI on a log. */
function guard(log, ...args) {
  const file = path.join(mkdtempSync(path.join(tmpdir(), "leg-log-")), "verify.log");
  writeFileSync(file, log);
  const run = spawnSync(process.execPath, [GUARD, file, ...args], { encoding: "utf8" });
  return { status: run.status, out: `${run.stdout}${run.stderr}` };
}
const PASS = "\x1b[32mPASS\x1b[0m all gates\n";

test("the guard CLI accepts a leg log that names its leg, and refuses the three ways a leg log can be wrong", () => {
  const ok = guard(`leg: bench (2 step(s) ran)\n${PASS}`, "ubuntu-latest", "default", "bench");
  assert.equal(ok.status, 0, ok.out);

  const wrong = guard(`leg: rust (7 step(s) ran)\n${PASS}`, "ubuntu-latest", "default", "bench");
  assert.equal(wrong.status, 2);
  assert.match(wrong.out, /asked to run the bench leg and its log is the rust leg's/);

  const empty = guard(`leg: bench (0 step(s) ran)\n${PASS}`, "ubuntu-latest", "default", "bench");
  assert.equal(empty.status, 2);
  assert.match(empty.out, /ran no step/);

  const unsaid = guard(PASS, "ubuntu-latest", "default", "bench");
  assert.equal(unsaid.status, 2);
  assert.match(unsaid.out, /does not say which leg it ran/);
});

test("the guard CLI keeps judging a whole-script log with no leg, and refuses an unknown leg", () => {
  assert.equal(guard(PASS, "ubuntu-latest", "default").status, 0);
  assert.equal(guard(PASS, "ubuntu-latest", "default", "all").status, 0);
  const unknown = guard(PASS, "ubuntu-latest", "default", "nonsense");
  assert.equal(unknown.status, 2);
  assert.match(unknown.out, /usage:/);
});
