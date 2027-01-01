import { test } from "node:test";
import assert from "node:assert/strict";
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { spawnSync } from "node:child_process";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const HERE = path.dirname(fileURLToPath(import.meta.url));
const ROOT = path.join(HERE, "..");
const ACTION_PATH = path.join(ROOT, "action.yml");
const ACTION_YAML = readFileSync(ACTION_PATH, "utf8");

/**
 * Extract the dedented `run: |` shell script for a named step in `action.yml`.
 */
function extractStepRun(yaml, stepName) {
  const lines = yaml.split("\n");
  const headerIdx = lines.findIndex((line) => line.trim() === `- name: ${stepName}`);
  assert.ok(headerIdx >= 0, `step "${stepName}" not found in action.yml`);

  let runIdx = -1;
  for (let i = headerIdx + 1; i < lines.length; i++) {
    if (/^\s*-\s+name:\s/.test(lines[i])) break;
    if (/^\s*run:\s*\|\s*$/.test(lines[i])) {
      runIdx = i;
      break;
    }
  }
  assert.ok(runIdx >= 0, `step "${stepName}" has no run: | block in action.yml`);

  const runIndent = lines[runIdx].match(/^(\s*)/)[1].length;
  const bodyLines = [];
  let blockIndent = null;
  for (let i = runIdx + 1; i < lines.length; i++) {
    const line = lines[i];
    if (line.trim() === "") {
      bodyLines.push("");
      continue;
    }
    const indent = line.match(/^(\s*)/)[1].length;
    if (indent <= runIndent) break;
    if (blockIndent === null) blockIndent = indent;
    bodyLines.push(line.slice(Math.min(blockIndent, indent)));
  }
  return bodyLines.join("\n") + "\n";
}

function parseGithubOutput(content) {
  const out = {};
  for (const line of content.split("\n")) {
    if (!line) continue;
    const eq = line.indexOf("=");
    if (eq === -1) continue;
    out[line.slice(0, eq)] = line.slice(eq + 1);
  }
  return out;
}

const REVIEW_SCRIPT = extractStepRun(ACTION_YAML, "Run Manvi PR review and publish same-repo inline comments");
const ENFORCE_SCRIPT = extractStepRun(ACTION_YAML, "Enforce Manvi review exit code");

function writeExecutable(filePath, content) {
  writeFileSync(filePath, content, "utf8");
  chmodSync(filePath, 0o755);
}

/**
 * Execute the extracted `review` and `Enforce Manvi review exit code` steps
 * with fake `manvi`, `dcredact`, and `curl` binaries.
 */
function runActionReview({
  manviExit = 0,
  manviOutput = JSON.stringify({
    verdict: { recommendation: "no_concerns_found" },
    summary: "Looks good.",
    comments: [],
  }),
  dcredactScript,
  isFork = false,
  postReview = "true",
  // Overrides for the step's environment, and what the enforce step is given.
  env: envOverrides = {},
  failOn = "needs_review",
  withDcgrep = false,
}) {
  const dir = mkdtempSync(path.join(tmpdir(), "manvi-action-scrub-test-"));
  try {
    const workspaceDir = path.join(dir, "workspace");
    const binDir = path.join(dir, "bin");
    const runnerTemp = path.join(dir, "runner-temp");
    const shimDir = path.join(dir, "shims");
    const githubOutput = path.join(dir, "github-output.txt");
    const curlMarker = path.join(dir, "curl-called.txt");
    const curlPayloadCopy = path.join(dir, "curl-payload.json");
    const stepSummary = path.join(dir, "step-summary.md");
    const manviCall = path.join(dir, "manvi-call.txt");

    mkdirSync(workspaceDir, { recursive: true });
    mkdirSync(binDir, { recursive: true });
    mkdirSync(runnerTemp, { recursive: true });
    mkdirSync(shimDir, { recursive: true });
    writeFileSync(githubOutput, "", "utf8");

    const manviPayloadPath = path.join(dir, "manvi-payload.txt");
    writeFileSync(manviPayloadPath, manviOutput, "utf8");
    writeExecutable(
      path.join(binDir, "manvi"),
      `#!/usr/bin/env bash
{ printf 'arg=%s\\n' "$@"; printf 'provider=%s\\n' "\${MANVI_PR_REVIEW_PROVIDER-unset}"; printf 'grep=%s\\n' "\${MANVI_GREP_BINARY-unset}"; } > ${JSON.stringify(manviCall)}
cat ${JSON.stringify(manviPayloadPath)}\nexit ${manviExit}\n`,
    );
    writeExecutable(path.join(binDir, "devmap"), "#!/usr/bin/env bash\nexit 0\n");
    writeExecutable(path.join(binDir, "dcverify"), "#!/usr/bin/env bash\nexit 0\n");
    writeExecutable(path.join(binDir, "dcredact"), dcredactScript);
    if (withDcgrep) writeExecutable(path.join(binDir, "dcgrep"), "#!/usr/bin/env bash\nexit 0\n");

    // Intercept curl so tests never touch the network and can assert no API call occurred.
    writeExecutable(
      path.join(shimDir, "curl"),
      `#!/usr/bin/env bash
printf '%s\\n' "$*" >> ${JSON.stringify(curlMarker)}
prev=""
for arg in "$@"; do
  if [ "$prev" = "--data-binary" ] || [ "$prev" = "-d" ]; then
    case "$arg" in
      @*) cp "\${arg#@}" ${JSON.stringify(curlPayloadCopy)} ;;
      *) printf '%s' "$arg" > ${JSON.stringify(curlPayloadCopy)} ;;
    esac
  fi
  prev="$arg"
done
exit 0
`,
    );

    const baseSha = "a".repeat(40);
    const headSha = "b".repeat(40);
    const env = {
      ...process.env,
      PATH: `${shimDir}:${process.env.PATH || "/usr/bin:/bin"}`,
      GITHUB_WORKSPACE: workspaceDir,
      RUNNER_TEMP: runnerTemp,
      GITHUB_OUTPUT: githubOutput,
      BIN_DIR: binDir,
      REPO_DIR: workspaceDir,
      BASE_SHA: baseSha,
      HEAD_SHA: headSha,
      REFRESH_DEVMAP_INDEX: "false",
      ALLOW_EGRESS: "",
      MAX_SPEND_USD: "2.0",
      TIMEOUT: "10m",
      COVERAGE_IN: "",
      LAPPI_MODE_IN: "enforce",
      LAPPI_TIMEOUT_IN: "",
      LAPPI_SOCKET_IN: "",
      POST_REVIEW: postReview,
      GITHUB_TOKEN: "ghs_test_token_unused",
      GITHUB_API_URL: "https://api.github.example",
      GITHUB_REPOSITORY: "bharathvbcr/Manvi",
      GITHUB_REPO_ID: "12345",
      PR_HEAD_REPO_ID: isFork ? "99999" : "12345",
      PR_NUMBER: "42",
      PR_TITLE: "Test PR",
      GOTOOLCHAIN: "local",
      GITHUB_STEP_SUMMARY: stepSummary,
      // The runner's own settings must not decide what a test sees.
      MANVI_PR_REVIEW_ALLOW_EGRESS: "",
      MANVI_PR_REVIEW_PROVIDER: "",
      MANVI_LLM_PROVIDER_DEFAULT: "",
      ...envOverrides,
    };

    const reviewRes = spawnSync("bash", ["-c", REVIEW_SCRIPT], {
      env,
      encoding: "utf8",
    });
    const outputs = parseGithubOutput(readFileSync(githubOutput, "utf8"));

    const enforceRes = spawnSync("bash", ["-c", ENFORCE_SCRIPT], {
      env: {
        ...process.env,
        REVIEW_EXIT_CODE: outputs.exit_code ?? "",
        REVIEW_VERDICT: outputs.verdict ?? "",
        REVIEW_FINISHED: outputs.finished ?? "",
        FAIL_ON: failOn,
      },
      encoding: "utf8",
    });

    const artifactPath = outputs.review_artifact || "";
    const artifactExists = artifactPath !== "" && existsSync(artifactPath);
    const artifactContent = artifactExists ? readFileSync(artifactPath, "utf8") : "";
    const metaPath = outputs.review_meta || "";
    const metaContent = metaPath !== "" && existsSync(metaPath) ? readFileSync(metaPath, "utf8") : "";
    const curlCalled = existsSync(curlMarker);
    const curlArgs = curlCalled ? readFileSync(curlMarker, "utf8") : "";
    const curlPayload = existsSync(curlPayloadCopy) ? readFileSync(curlPayloadCopy, "utf8") : "";
    const summary = existsSync(stepSummary) ? readFileSync(stepSummary, "utf8") : "";
    const call = existsSync(manviCall) ? readFileSync(manviCall, "utf8").split("\n") : [];
    const modeAt = call.indexOf("arg=--lappi-mode");

    return {
      reviewRes,
      enforceRes,
      outputs,
      artifactExists,
      artifactContent,
      metaContent,
      curlCalled,
      curlArgs,
      curlPayload,
      summary,
      manviCall: call,
      lappiMode: modeAt === -1 ? "" : call[modeAt + 1].slice("arg=".length),
    };
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

const PASSING_DCREDACT = `#!/usr/bin/env python3
import json, sys
req = json.loads(sys.stdin.read())
text = req.get("text", "")
out = text.replace("SECRET_TOKEN", "[REDACTED]")
resp = {
    "ok": True,
    "redaction_ran": True,
    "id": "dcredact",
    "component": "dc-redact",
    "schema_version": 1,
    "text": out,
    "input_bytes": len(text.encode("utf-8")),
    "output_bytes": len(out.encode("utf-8")),
}
sys.stdout.write(json.dumps(resp))
`;

const FAILING_DCREDACT = `#!/usr/bin/env bash
echo "simulated dcredact crash" >&2
exit 1
`;

test("action.yml fails closed (verdict=error, exit_code=1, enforce exit 1) when dcredact fails on no_concerns_found", () => {
  const res = runActionReview({
    manviExit: 0,
    dcredactScript: FAILING_DCREDACT,
    isFork: false,
    postReview: "true",
  });

  assert.equal(res.reviewRes.status, 0, `review step should exit 0 so outputs propagate; stderr=${res.reviewRes.stderr}`);
  assert.equal(res.outputs.verdict, "error");
  assert.equal(res.outputs.exit_code, "1");
  assert.match(res.reviewRes.stdout, /::error::manvi review action: dcredact egress scrubbing failed/);
  assert.equal(res.artifactExists, false, "partial or unredacted review artifact must be removed");
  assert.equal(res.curlCalled, false, "GitHub review API must not be called when scrubbing fails");
  assert.equal(res.enforceRes.status, 1, "Enforce Manvi review exit code step must fail with exit code 1");
});

test("action.yml fails closed on fork PRs when dcredact fails on no_concerns_found", () => {
  const res = runActionReview({
    manviExit: 0,
    dcredactScript: FAILING_DCREDACT,
    isFork: true,
    postReview: "true",
  });

  assert.equal(res.reviewRes.status, 0);
  assert.equal(res.outputs.is_fork, "true");
  assert.equal(res.outputs.verdict, "error");
  assert.equal(res.outputs.exit_code, "1");
  assert.match(res.reviewRes.stdout, /::error::manvi review action: dcredact egress scrubbing failed/);
  assert.equal(res.curlCalled, false, "fork PRs must never call GitHub write APIs");
  assert.equal(res.enforceRes.status, 1);
});

test("action.yml fails closed when post-review is false and dcredact fails", () => {
  const res = runActionReview({
    manviExit: 0,
    dcredactScript: FAILING_DCREDACT,
    isFork: false,
    postReview: "false",
  });

  assert.equal(res.reviewRes.status, 0);
  assert.equal(res.outputs.verdict, "error");
  assert.equal(res.outputs.exit_code, "1");
  assert.match(res.reviewRes.stdout, /::error::manvi review action: dcredact egress scrubbing failed/);
  assert.equal(res.curlCalled, false);
  assert.equal(res.enforceRes.status, 1);
});

test("action.yml fails closed when manvi emits malformed JSON with exit 0 (missing REVIEW_ARTIFACT)", () => {
  const res = runActionReview({
    manviExit: 0,
    manviOutput: "{not-valid-json",
    dcredactScript: PASSING_DCREDACT,
    isFork: false,
    postReview: "true",
  });

  assert.equal(res.reviewRes.status, 0);
  assert.equal(res.outputs.verdict, "error");
  assert.equal(res.outputs.exit_code, "1");
  assert.equal(res.artifactExists, false);
  assert.equal(res.curlCalled, false);
  assert.equal(res.enforceRes.status, 1);
});

test("action.yml preserves no_concerns_found and exit 0 when dcredact succeeds", () => {
  const res = runActionReview({
    manviExit: 0,
    manviOutput: JSON.stringify({
      verdict: { recommendation: "no_concerns_found" },
      summary: "Checked SECRET_TOKEN cleanly.",
      comments: [],
    }),
    dcredactScript: PASSING_DCREDACT,
    isFork: false,
    postReview: "true",
  });

  assert.equal(res.reviewRes.status, 0, `review step failed: ${res.reviewRes.stderr}`);
  assert.equal(res.outputs.verdict, "no_concerns_found");
  assert.equal(res.outputs.exit_code, "0");
  assert.equal(res.artifactExists, true);
  assert.ok(res.artifactContent.includes("[REDACTED]"), "scrubbed artifact must contain redacted output");
  assert.ok(!res.artifactContent.includes("SECRET_TOKEN"), "scrubbed artifact must not contain raw secret");
  assert.equal(res.curlCalled, true, "same-repo review with post-review=true should post scrubbed review");
  assert.equal(res.enforceRes.status, 0);
});

test("action.yml preserves changes_required and exit 10 when dcredact succeeds", () => {
  const res = runActionReview({
    manviExit: 10,
    manviOutput: JSON.stringify({
      verdict: { recommendation: "changes_required" },
      summary: "Please fix issue.",
      comments: [],
    }),
    dcredactScript: PASSING_DCREDACT,
    isFork: true,
    postReview: "true",
  });

  assert.equal(res.reviewRes.status, 0);
  assert.equal(res.outputs.verdict, "changes_required");
  assert.equal(res.outputs.exit_code, "10");
  assert.equal(res.artifactExists, true);
  assert.equal(res.curlCalled, false, "fork PR must skip GitHub write API calls");
  assert.equal(res.enforceRes.status, 10);
});

const reviewOf = (recommendation, summary = "Read it.", over = {}) =>
  JSON.stringify({ ok: true, pr_gate: { outcome: "success" }, verdict: { recommendation }, summary, comments: [], ...over });

test("action.yml runs without a model when nothing consents to one, and an explicit enforce is kept", () => {
  const cases = [
    { name: "nothing set", env: { LAPPI_MODE_IN: "" }, mode: "local-only", notice: true },
    { name: "consent input", env: { LAPPI_MODE_IN: "", ALLOW_EGRESS: "anthropic_api" }, mode: "enforce" },
    { name: "consent in the environment", env: { LAPPI_MODE_IN: "", MANVI_PR_REVIEW_ALLOW_EGRESS: "aws_bedrock" }, mode: "enforce" },
    { name: "local provider input", env: { LAPPI_MODE_IN: "", REVIEW_PROVIDER_IN: "local" }, mode: "enforce" },
    { name: "local provider in the environment", env: { LAPPI_MODE_IN: "", MANVI_PR_REVIEW_PROVIDER: " Local " }, mode: "enforce" },
    { name: "local default provider", env: { LAPPI_MODE_IN: "", MANVI_LLM_PROVIDER_DEFAULT: "local" }, mode: "enforce" },
    { name: "a hosted review provider over a local default", env: { LAPPI_MODE_IN: "", MANVI_PR_REVIEW_PROVIDER: "bedrock", MANVI_LLM_PROVIDER_DEFAULT: "local" }, mode: "local-only", notice: true },
    { name: "a hosted provider is not consent", env: { LAPPI_MODE_IN: "", REVIEW_PROVIDER_IN: "bedrock" }, mode: "local-only", notice: true },
    { name: "explicit enforce", env: { LAPPI_MODE_IN: "enforce" }, mode: "enforce" },
    { name: "explicit off", env: { LAPPI_MODE_IN: "off" }, mode: "off" },
  ];
  for (const c of cases) {
    const res = runActionReview({ dcredactScript: PASSING_DCREDACT, isFork: true, env: c.env });
    assert.equal(res.reviewRes.status, 0, `${c.name}: ${res.reviewRes.stderr}`);
    assert.equal(res.lappiMode, c.mode, c.name);
    assert.equal(res.reviewRes.stdout.includes("::notice::"), Boolean(c.notice), `${c.name}: notice`);
  }
});

test("action.yml still fails an explicit enforce that manvi refuses for want of consent", () => {
  const res = runActionReview({
    manviExit: 1,
    manviOutput: "",
    dcredactScript: PASSING_DCREDACT,
    env: { LAPPI_MODE_IN: "enforce" },
    failOn: "changes_required",
  });
  assert.equal(res.lappiMode, "enforce");
  assert.equal(res.outputs.verdict, "error");
  assert.equal(res.enforceRes.status, 1);
});

test("action.yml passes on only a review-provider it knows, and dcgrep only when it is there", () => {
  const local = runActionReview({ dcredactScript: PASSING_DCREDACT, isFork: true, withDcgrep: true, env: { REVIEW_PROVIDER_IN: "local" } });
  assert.ok(local.manviCall.includes("provider=local"));
  assert.ok(local.manviCall.some((l) => l.startsWith("grep=") && l.endsWith("/dcgrep")));

  const unset = runActionReview({ dcredactScript: PASSING_DCREDACT, isFork: true, env: { REVIEW_PROVIDER_IN: "", MANVI_PR_REVIEW_PROVIDER: "anthropic" } });
  assert.ok(unset.manviCall.includes("provider=anthropic"), "an empty input must not replace the environment's provider");
  assert.ok(unset.manviCall.includes("grep=unset"));

  const bad = runActionReview({ dcredactScript: PASSING_DCREDACT, isFork: true, env: { REVIEW_PROVIDER_IN: "somewhere" }, failOn: "changes_required" });
  assert.equal(bad.outputs.verdict, "error");
  assert.deepEqual(bad.manviCall, [], "manvi must not run");
  assert.equal(bad.enforceRes.status, 1);
});

test("action.yml passes an earlier review on only when it is given one", () => {
  const without = runActionReview({ dcredactScript: PASSING_DCREDACT });
  assert.ok(!without.manviCall.includes("arg=--prior-review"));
  // A first run has no file yet. manvi says so and reviews everything.
  const given = runActionReview({ dcredactScript: PASSING_DCREDACT, env: { PRIOR_REVIEW_IN: "/no/such dir/prior.json" } });
  assert.equal(given.manviCall[given.manviCall.indexOf("arg=--prior-review") + 1], "arg=/no/such dir/prior.json");
  assert.equal(given.outputs.verdict, "no_concerns_found");
});

test("fail-on lets through needs_review alone, and leaves the verdict as it is", () => {
  const run = (manviExit, verdict, failOn, dcredactScript = PASSING_DCREDACT) =>
    runActionReview({ manviExit, manviOutput: reviewOf(verdict), dcredactScript, isFork: true, failOn });

  const passed = run(11, "needs_review", "changes_required");
  assert.equal(passed.enforceRes.status, 0);
  assert.match(passed.enforceRes.stdout, /::warning::/);
  assert.equal(passed.outputs.verdict, "needs_review");
  assert.equal(passed.outputs.exit_code, "11");

  assert.equal(run(11, "needs_review", "needs_review").enforceRes.status, 11);
  assert.equal(run(11, "needs_review", "").enforceRes.status, 11);
  assert.equal(run(10, "changes_required", "changes_required").enforceRes.status, 10);
  assert.equal(run(1, "needs_review", "changes_required").enforceRes.status, 1);
  assert.equal(run(11, "changes_required", "changes_required").enforceRes.status, 11, "code and verdict disagree");
  assert.equal(run(11, "needs_review", "changes_required", FAILING_DCREDACT).enforceRes.status, 1, "a failed scrub is an error");
  assert.equal(run(0, "no_concerns_found", "never").enforceRes.status, 1, "an unknown fail-on is refused");
  assert.equal(run(0, "no_concerns_found", "changes_required").enforceRes.status, 0);
});

test("fail-on never lets through a review that did not finish", () => {
  const run = (over, failOn = "changes_required") =>
    runActionReview({ manviExit: 11, manviOutput: reviewOf("needs_review", "Read it.", over), dcredactScript: PASSING_DCREDACT, isFork: true, failOn });

  assert.equal(run({}).enforceRes.status, 0);
  for (const [name, over] of Object.entries({
    "a reviewer that did not finish": { ok: false },
    "a gate that could not run": { pr_gate: { outcome: "error", error_code: "dcverify_failed" } },
    "a gate that was skipped": { pr_gate: { outcome: "skipped" } },
    "no gate report": { pr_gate: undefined },
    "a gate report that is not one": { pr_gate: "success" },
    "no ok": { ok: undefined },
    "an ok that is not true": { ok: "true" },
  })) {
    const res = run(over);
    assert.equal(res.outputs.verdict, "needs_review", name);
    assert.equal(res.enforceRes.status, 11, name);
    assert.match(res.enforceRes.stdout, /::error::.*did not finish/, name);
    assert.equal(run(over, "needs_review").enforceRes.status, 11, name);
  }
});

test("action.yml says how many comments its limit left out", () => {
  const comments = (n) => Array.from({ length: n }, (_, i) => ({ path: "a.go", line: i + 1, side: "RIGHT", body: `finding ${i + 1}` }));
  const run = (list, summary = "Read it.") => {
    const res = runActionReview({ manviOutput: reviewOf("no_concerns_found", summary, { comments: list }), dcredactScript: PASSING_DCREDACT });
    assert.equal(res.outputs.verdict, "no_concerns_found", res.reviewRes.stderr);
    return JSON.parse(res.artifactContent);
  };

  const all = run(comments(50));
  assert.equal(all.comments.length, 50);
  assert.equal(all.body, "Read it.");

  // One with no line could never be posted, so it is not one the limit took.
  const art = run([...comments(53), { path: "a.go", line: 0, body: "nowhere" }]);
  assert.equal(art.comments.length, 50);
  assert.equal(art.comments[49].body, "finding 50");
  assert.match(art.body, /^Read it\.\n\n.*\b3 more comment\(s\)/);

  const long = run(comments(51), "x".repeat(70000));
  assert.ok(long.body.length <= 60200, String(long.body.length));
  assert.match(long.body, /\b1 more comment\(s\)/);
});

test("the job summary carries the scrubbed review for a fork, and nothing when the scrub failed", () => {
  const manviOutput = reviewOf("needs_review", "Deterministic checks only. SECRET_TOKEN");
  const ok = runActionReview({ manviExit: 11, manviOutput, dcredactScript: PASSING_DCREDACT, isFork: true });
  assert.match(ok.summary, /^## Manvi review: needs_review\n\nDeterministic checks only\. \[REDACTED\]\n$/);
  assert.equal(ok.curlCalled, false);

  const failed = runActionReview({ manviExit: 11, manviOutput, dcredactScript: FAILING_DCREDACT, isFork: true });
  assert.equal(failed.summary, "");

  const odd = runActionReview({ manviOutput: reviewOf("fine\n# injected"), dcredactScript: PASSING_DCREDACT, isFork: true });
  assert.match(odd.summary, /^## Manvi review: unknown\n/);

  const unwritable = runActionReview({ manviExit: 11, manviOutput, dcredactScript: PASSING_DCREDACT, isFork: true, env: { GITHUB_STEP_SUMMARY: "/nonexistent/summary.md" } });
  assert.equal(unwritable.reviewRes.status, 0, unwritable.reviewRes.stderr);
  assert.equal(unwritable.outputs.verdict, "needs_review");
  assert.match(unwritable.reviewRes.stdout, /::warning::.*job summary/);

  const unset = runActionReview({ manviExit: 11, manviOutput, dcredactScript: PASSING_DCREDACT, isFork: true, env: { GITHUB_STEP_SUMMARY: "" } });
  assert.equal(unset.reviewRes.status, 0, unset.reviewRes.stderr);
});

test("action.yml streams >128 KiB review payloads to curl via file without hitting E2BIG, and skips empty reviews", () => {
  const comments = Array.from({ length: 50 }, (_, i) => ({
    path: `pkg/file_${i}.go`,
    line: i + 1,
    side: "RIGHT",
    body: `Comment ${i + 1}: ` + "a".repeat(3500),
  }));
  const res = runActionReview({
    manviExit: 0,
    manviOutput: reviewOf("no_concerns_found", "Large review summary.", { comments }),
    dcredactScript: PASSING_DCREDACT,
    isFork: false,
    postReview: "true",
  });

  assert.equal(res.reviewRes.status, 0, `review step must not fail with E2BIG; stderr=${res.reviewRes.stderr}`);
  assert.equal(res.curlCalled, true, "same-repo large review must invoke curl");
  assert.match(res.curlArgs, /--data-binary @[^\s]+pr-review-payload\.json/, `expected --data-binary @file; got: ${res.curlArgs}`);
  assert.ok(Buffer.byteLength(res.curlPayload, "utf8") > 131072, "payload should exceed Linux MAX_ARG_STRLEN (128 KiB)");
  const posted = JSON.parse(res.curlPayload);
  assert.equal(posted.comments.length, 50);
  assert.equal(posted.body, "Large review summary.");

  const empty = runActionReview({
    manviExit: 0,
    manviOutput: reviewOf("no_concerns_found", "", { comments: [] }),
    dcredactScript: PASSING_DCREDACT,
    isFork: false,
    postReview: "true",
  });
  assert.equal(empty.reviewRes.status, 0, empty.reviewRes.stderr);
  assert.equal(empty.curlCalled, false, "empty summary with no comments must skip curl");
});

test("action.yml caps summary and comments by UTF-8 bytes without splitting multi-byte chars or [REDACTED markers", () => {
  // 25,000 3-byte UTF-8 chars = 75,000 bytes (fewer than 60,000 chars, so char slicing misses it).
  const multiByteSummary = "é".repeat(30000) + "中".repeat(10000);
  const resMulti = runActionReview({
    manviOutput: reviewOf("no_concerns_found", multiByteSummary),
    dcredactScript: PASSING_DCREDACT,
    isFork: true,
  });
  assert.equal(resMulti.reviewRes.status, 0, resMulti.reviewRes.stderr);
  const artMulti = JSON.parse(resMulti.artifactContent);
  assert.ok(Buffer.byteLength(artMulti.body, "utf8") <= 60000, `summary bytes=${Buffer.byteLength(artMulti.body, "utf8")}`);
  assert.ok(!artMulti.body.includes("\uFFFD"), "truncated UTF-8 must not contain replacement characters");

  // Place [REDACTED] straddling the 60,000-byte summary boundary and the 16,000-byte comment boundary.
  const summaryWithToken = "x".repeat(59996) + "SECRET_TOKEN" + " tail";
  const commentWithToken = "y".repeat(15996) + "SECRET_TOKEN" + " tail";
  const resToken = runActionReview({
    manviOutput: reviewOf("no_concerns_found", summaryWithToken, {
      comments: [{ path: "a.go", line: 10, side: "RIGHT", body: commentWithToken }],
    }),
    dcredactScript: PASSING_DCREDACT,
    isFork: true,
  });
  assert.equal(resToken.reviewRes.status, 0, resToken.reviewRes.stderr);
  const artToken = JSON.parse(resToken.artifactContent);
  assert.equal(artToken.body, "x".repeat(59996), "summary must step back before partial [REDACTED marker");
  assert.equal(artToken.comments.length, 1);
  assert.equal(artToken.comments[0].body, "y".repeat(15996), "comment must cap at 16000 UTF-8 bytes and step back before partial [REDACTED marker");
});

test("action.yml preserves comma-joined and space-separated escalation_reason values and normalizes control chars", () => {
  const cases = [
    {
      name: "comma-joined preconditions",
      input: "diff_too_large,secret_paths_withheld",
      expected: "diff_too_large,secret_paths_withheld",
    },
    {
      name: "space-separated with parens",
      input: "disabled by caller (--no-lappi)",
      expected: "disabled by caller (--no-lappi)",
    },
    {
      name: "redaction error with colon and spaces",
      input: "redaction_error: egress scrubber unavailable",
      expected: "redaction_error: egress scrubber unavailable",
    },
    {
      name: "control chars and newlines normalize to spaces",
      input: "precondition_a,\nprecondition_b\t(retry)",
      expected: "precondition_a, precondition_b (retry)",
    },
    {
      name: "reasons up to 256 chars preserved",
      input: "r".repeat(200),
      expected: "r".repeat(200),
    },
  ];

  for (const c of cases) {
    const res = runActionReview({
      manviOutput: reviewOf("needs_review", "Check meta.", {
        lappi_first_pass: {
          status: "escalated",
          decision: "escalate",
          reading: "not_asked",
          escalated: true,
          escalation_reason: c.input,
        },
      }),
      dcredactScript: PASSING_DCREDACT,
      isFork: true,
    });
    assert.equal(res.reviewRes.status, 0, `${c.name}: ${res.reviewRes.stderr}`);
    const meta = JSON.parse(res.metaContent);
    assert.equal(meta.lappi?.escalation_reason, c.expected, c.name);
    assert.ok(!res.outputs.lappi_first_pass.includes("\n"), `${c.name}: GITHUB_OUTPUT must stay single-line`);
  }
});

test("action.yml scrubs lappi_first_pass through dcredact and fails closed on dcredact error", () => {
  const lappiWithSecret = {
    status: "escalated",
    decision: "escalate",
    reading: "model_answered",
    escalated: true,
    backend: "http://user:SECRET_TOKEN@lappi.internal",
    escalation_reason: "lappi client not configured",
    nested: { note: "leaked SECRET_TOKEN here", items: ["ok", "SECRET_TOKEN"] },
  };

  const ok = runActionReview({
    manviOutput: reviewOf("needs_review", "Summary.", { lappi_first_pass: lappiWithSecret }),
    dcredactScript: PASSING_DCREDACT,
    isFork: true,
  });
  assert.equal(ok.reviewRes.status, 0, ok.reviewRes.stderr);
  assert.ok(!ok.outputs.lappi_first_pass.includes("SECRET_TOKEN"), "raw secret must not leak in lappi_first_pass output");
  const parsedFp = JSON.parse(ok.outputs.lappi_first_pass);
  assert.equal(parsedFp.backend, "http://user:[REDACTED]@lappi.internal");
  assert.equal(parsedFp.nested.note, "leaked [REDACTED] here");
  assert.deepEqual(parsedFp.nested.items, ["ok", "[REDACTED]"]);

  const failed = runActionReview({
    manviOutput: reviewOf("no_concerns_found", "Summary.", { lappi_first_pass: lappiWithSecret }),
    dcredactScript: FAILING_DCREDACT,
    isFork: true,
  });
  assert.equal(failed.reviewRes.status, 0, failed.reviewRes.stderr);
  assert.equal(failed.outputs.verdict, "error");
  assert.equal(failed.outputs.exit_code, "1");
  assert.equal(failed.outputs.lappi_first_pass, "{}", "lappi_first_pass must reset to {} on dcredact failure");
  assert.equal(failed.outputs.lappi_status, "unknown", "lappi_status must reset to unknown on dcredact failure");
  assert.ok(!failed.outputs.lappi_first_pass.includes("SECRET_TOKEN"), "no secret may leak on dcredact failure");
  const failedMeta = JSON.parse(failed.metaContent);
  assert.equal(failedMeta.lappi, undefined, "pr-gate-meta.json must not carry unredacted lappi telemetry on dcredact failure");
});
