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
}) {
  const dir = mkdtempSync(path.join(tmpdir(), "manvi-action-scrub-test-"));
  try {
    const workspaceDir = path.join(dir, "workspace");
    const binDir = path.join(dir, "bin");
    const runnerTemp = path.join(dir, "runner-temp");
    const shimDir = path.join(dir, "shims");
    const githubOutput = path.join(dir, "github-output.txt");
    const curlMarker = path.join(dir, "curl-called.txt");

    mkdirSync(workspaceDir, { recursive: true });
    mkdirSync(binDir, { recursive: true });
    mkdirSync(runnerTemp, { recursive: true });
    mkdirSync(shimDir, { recursive: true });
    writeFileSync(githubOutput, "", "utf8");

    const manviPayloadPath = path.join(dir, "manvi-payload.txt");
    writeFileSync(manviPayloadPath, manviOutput, "utf8");
    writeExecutable(
      path.join(binDir, "manvi"),
      `#!/usr/bin/env bash\ncat ${JSON.stringify(manviPayloadPath)}\nexit ${manviExit}\n`,
    );
    writeExecutable(path.join(binDir, "devmap"), "#!/usr/bin/env bash\nexit 0\n");
    writeExecutable(path.join(binDir, "dcverify"), "#!/usr/bin/env bash\nexit 0\n");
    writeExecutable(path.join(binDir, "dcredact"), dcredactScript);

    // Intercept curl so tests never touch the network and can assert no API call occurred.
    writeExecutable(
      path.join(shimDir, "curl"),
      `#!/usr/bin/env bash\nprintf '%s\\n' "$*" >> ${JSON.stringify(curlMarker)}\nexit 0\n`,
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
      },
      encoding: "utf8",
    });

    const artifactPath = outputs.review_artifact || "";
    const artifactExists = artifactPath !== "" && existsSync(artifactPath);
    const artifactContent = artifactExists ? readFileSync(artifactPath, "utf8") : "";
    const curlCalled = existsSync(curlMarker);

    return {
      reviewRes,
      enforceRes,
      outputs,
      artifactExists,
      artifactContent,
      curlCalled,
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
