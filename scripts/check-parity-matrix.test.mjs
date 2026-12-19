import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import {
  DATA_PATH,
  MARKDOWN_PATH,
  REPO_ROOT,
  REQUIRED_COMPETITORS,
  REQUIRED_DIMENSIONS,
  REQUIRED_INTERNAL_TOOLS,
  SCHEMA_VERSION,
  VERIFICATION_PATH_DIMENSIONS,
  escapeCell,
  isValidIsoDate,
  isValidPinnedVersion,
  renderParityMatrixMarkdown,
  runParityMatrix,
  validateParityMatrix,
} from "./check-parity-matrix.mjs";

const checkedInData = JSON.parse(fs.readFileSync(DATA_PATH, "utf8"));

function cloneCheckedIn() {
  return structuredClone(checkedInData);
}

test("checked-in docs/parity/harness.json passes schema v2 and 49-competitor-cell validation", () => {
  assert.equal(checkedInData.schema_version, SCHEMA_VERSION);
  assert.ok(REQUIRED_COMPETITORS.includes("openhands"), "REQUIRED_COMPETITORS must include openhands");
  assert.ok(REQUIRED_COMPETITORS.includes("swe-agent"), "REQUIRED_COMPETITORS must include swe-agent");
  assert.equal(REQUIRED_COMPETITORS.length, 7);

  const errors = validateParityMatrix(checkedInData, { repoRoot: REPO_ROOT });
  assert.deepEqual(errors, []);

  const toolIds = new Set(checkedInData.tools.map((t) => t.id));
  for (const id of [...REQUIRED_INTERNAL_TOOLS, ...REQUIRED_COMPETITORS]) {
    assert.ok(toolIds.has(id), `expected tool "${id}" to be present`);
  }
  assert.equal(toolIds.size, REQUIRED_INTERNAL_TOOLS.length + REQUIRED_COMPETITORS.length);
  assert.equal(toolIds.size, 8);

  const dimIds = new Set(checkedInData.dimensions.map((d) => d.id));
  for (const id of REQUIRED_DIMENSIONS) {
    assert.ok(dimIds.has(id), `expected dimension "${id}" to be present`);
  }
  assert.equal(dimIds.size, REQUIRED_DIMENSIONS.length);

  const selfCells = checkedInData.cells.filter(
    (c) => REQUIRED_INTERNAL_TOOLS.includes(c.tool_id) && REQUIRED_DIMENSIONS.includes(c.dimension_id)
  );
  assert.equal(selfCells.length, 7);

  const competitorCells = checkedInData.cells.filter(
    (c) => REQUIRED_COMPETITORS.includes(c.tool_id) && REQUIRED_DIMENSIONS.includes(c.dimension_id)
  );
  assert.equal(competitorCells.length, 49);
  assert.equal(checkedInData.cells.length, 56);

  // Zero verified cells may use generic "* docs" strings in pinned_version.
  const verifiedCells = checkedInData.cells.filter((c) => c.status === "verified");
  assert.ok(verifiedCells.length > 0);
  for (const cell of verifiedCells) {
    assert.equal(
      isValidPinnedVersion(cell.pinned_version),
      true,
      `expected strict pinned_version for ${cell.tool_id} × ${cell.dimension_id}, got ${JSON.stringify(cell.pinned_version)}`
    );
    assert.equal(
      /\bdocs\b/i.test(cell.pinned_version),
      false,
      `generic doc label not allowed: ${cell.pinned_version}`
    );
  }
});

test("checked-in docs/parity/harness.md matches rendered output with zero drift", () => {
  const result = runParityMatrix({ check: true });
  assert.equal(result.ok, true, result.errors.join("\n"));
  assert.equal(result.drifted, false);
  assert.equal(fs.readFileSync(MARKDOWN_PATH, "utf8"), renderParityMatrixMarkdown(checkedInData));
});

test("isValidIsoDate accepts valid calendar dates and rejects malformed or impossible dates", () => {
  assert.equal(isValidIsoDate("2026-12-17"), true);
  assert.equal(isValidIsoDate("2024-02-29"), true);
  assert.equal(isValidIsoDate("2026-02-29"), false);
  assert.equal(isValidIsoDate("2026-13-01"), false);
  assert.equal(isValidIsoDate("12/17/2026"), false);
  assert.equal(isValidIsoDate(""), false);
  assert.equal(isValidIsoDate(null), false);
});

test("validation rejects verified cell missing verified_date and names harness and dimension", () => {
  const data = cloneCheckedIn();
  const cell = data.cells.find(
    (c) => c.tool_id === "claude-code" && c.dimension_id === "tool_call_reliability"
  );
  Object.assign(cell, {
    status: "verified",
    summary: "Measured tool-call pass rate",
    pinned_version: "1.0.0",
    source_type: "reproduced_run",
    source_ref: "docs/COMPARISON.md",
  });

  const errors = validateParityMatrix(data, { repoRoot: REPO_ROOT });
  assert.ok(
    errors.some(
      (e) =>
        e.includes("Claude Code") &&
        e.includes("Tool-call reliability") &&
        e.includes("verified_date")
    ),
    `unexpected errors: ${errors.join("; ")}`
  );
});

test("validation rejects verified cell missing pinned_version and names harness and dimension", () => {
  const data = cloneCheckedIn();
  const cell = data.cells.find(
    (c) => c.tool_id === "opencode" && c.dimension_id === "secret_containment"
  );
  Object.assign(cell, {
    status: "verified",
    summary: "Secret handling",
    verified_date: "2026-12-17",
    source_type: "public_doc",
    source_ref: "https://opencode.ai/docs/permissions",
  });

  const errors = validateParityMatrix(data, { repoRoot: REPO_ROOT });
  assert.ok(
    errors.some(
      (e) =>
        e.includes("OpenCode") &&
        e.includes("Secret containment") &&
        e.includes("pinned_version")
    ),
    `unexpected errors: ${errors.join("; ")}`
  );
});

test("validation rejects invalid source_type, non-https URL, and missing bench/published source_ref", () => {
  const data = cloneCheckedIn();
  const c1 = data.cells.find(
    (c) => c.tool_id === "codex-cli" && c.dimension_id === "tool_call_reliability"
  );
  Object.assign(c1, {
    status: "verified",
    summary: "Measured run",
    pinned_version: "0.1.0",
    verified_date: "2026-12-17",
    source_type: "blog_post",
    source_ref: "http://example.com/insecure",
  });

  const c2 = data.cells.find(
    (c) => c.tool_id === "aider" && c.dimension_id === "tool_call_reliability"
  );
  Object.assign(c2, {
    status: "verified",
    summary: "Measured run",
    pinned_version: "0.80.0",
    verified_date: "2026-12-17",
    source_type: "reproduced_run",
    source_ref: "bench/published/does-not-exist/summary.json",
  });

  const errors = validateParityMatrix(data, { repoRoot: REPO_ROOT });
  assert.ok(errors.some((e) => e.includes("Codex CLI") && e.includes("source_type")));
  assert.ok(errors.some((e) => e.includes("Codex CLI") && e.includes("https://")));
  assert.ok(errors.some((e) => e.includes("Aider") && e.includes("does not exist")));
});

test("validation rejects out-of-scope tools, missing competitor cell, duplicate cell, and invalid status", () => {
  const outOfScopeData = cloneCheckedIn();
  outOfScopeData.tools.push({
    id: "coderabbit",
    name: "CodeRabbit",
    category: "competitor",
  });
  const outOfScopeErrs = validateParityMatrix(outOfScopeData, { repoRoot: REPO_ROOT });
  assert.ok(
    outOfScopeErrs.some((e) => e.includes("coderabbit") && e.includes("out-of-scope")),
    `unexpected errors: ${outOfScopeErrs.join("; ")}`
  );

  const missingData = cloneCheckedIn();
  missingData.cells = missingData.cells.filter(
    (c) => !(c.tool_id === "pi" && c.dimension_id === "multi_agent")
  );
  const missingErrs = validateParityMatrix(missingData, { repoRoot: REPO_ROOT });
  assert.ok(
    missingErrs.some((e) => e.includes("Pi") && e.includes("Multi-agent")),
    `unexpected errors: ${missingErrs.join("; ")}`
  );

  const dupData = cloneCheckedIn();
  dupData.cells.push({
    tool_id: "pi",
    dimension_id: "tool_call_reliability",
    status: "unverified",
  });
  const dupErrs = validateParityMatrix(dupData, { repoRoot: REPO_ROOT });
  assert.ok(dupErrs.some((e) => e.includes("Pi") && e.includes("duplicate cell")));

  const badStatusData = cloneCheckedIn();
  badStatusData.cells[0].status = "partial";
  const badStatusErrs = validateParityMatrix(badStatusData, { repoRoot: REPO_ROOT });
  assert.ok(badStatusErrs.some((e) => e.includes('"status" must be "verified" or "unverified"')));
});

test("renderer displays unverified for unverified cells and detects Markdown drift in --check mode", () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-parity-matrix-test-"));
  try {
    const tmpJson = path.join(tmpDir, "harness.json");
    const tmpMd = path.join(tmpDir, "harness.md");
    fs.writeFileSync(tmpJson, JSON.stringify(checkedInData, null, 2), "utf8");

    const genRes = runParityMatrix({
      dataPath: tmpJson,
      markdownPath: tmpMd,
      repoRoot: REPO_ROOT,
      check: false,
    });
    assert.equal(genRes.ok, true);
    const md = fs.readFileSync(tmpMd, "utf8");
    assert.ok(md.includes("`unverified`"));
    assert.ok(md.includes("Claude Code"));
    assert.ok(md.includes("Codex CLI"));
    assert.ok(md.includes("OpenCode"));
    assert.ok(md.includes("Manvi"));
    assert.ok(md.includes("../LOCAL_LLMS.md"));

    const cleanCheck = runParityMatrix({
      dataPath: tmpJson,
      markdownPath: tmpMd,
      repoRoot: REPO_ROOT,
      check: true,
    });
    assert.equal(cleanCheck.ok, true);
    assert.equal(cleanCheck.drifted, false);

    // Introduce drift
    fs.writeFileSync(tmpMd, md + "\n<!-- manual edit -->\n", "utf8");
    const driftCheck = runParityMatrix({
      dataPath: tmpJson,
      markdownPath: tmpMd,
      repoRoot: REPO_ROOT,
      check: true,
    });
    assert.equal(driftCheck.ok, false);
    assert.equal(driftCheck.drifted, true);
    assert.ok(driftCheck.errors.some((e) => e.includes("drifted")));
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

test("CLI --check exits 0 on checked-in files", () => {
  const out = execFileSync(process.execPath, [path.join(REPO_ROOT, "scripts", "check-parity-matrix.mjs"), "--check"], {
    encoding: "utf8",
  });
  assert.ok(out.includes("up to date"));
});

test("escapeCell escapes a backslash before the pipe it would otherwise cancel", () => {
  assert.equal(escapeCell("a\\|b"), "a\\\\\\|b");
  assert.equal(escapeCell(" x\ny "), "x y");
});

test("isValidPinnedVersion accepts semantic release tags and 7-40 hex SHAs and rejects generic doc labels", () => {
  for (const valid of [
    "v2.1.353",
    "rust-v0.179.0",
    "v2.6.4",
    "v0.86.0",
    "v1.10.0",
    "v1.57.0",
    "v1.1.0",
    "1.0.0",
    "0.80.0-rc.1",
    "v1.2.3+build.4",
    "d995ce9371fa",
    "ab67636",
    "ab67636c6395c9c4f5b223fd4fd87403c35af994",
  ]) {
    assert.equal(isValidPinnedVersion(valid), true, `expected ${JSON.stringify(valid)} to be valid`);
  }

  for (const invalid of [
    "claude-code docs",
    "openai/codex docs",
    "opencode docs",
    "aider docs",
    "badlogic/pi-mono docs",
    "latest",
    "main",
    "docs",
    "v1.2",
    "abc123",
    " v1.0.0",
    "v1.0.0 ",
    "",
    null,
  ]) {
    assert.equal(isValidPinnedVersion(invalid), false, `expected ${JSON.stringify(invalid)} to be rejected`);
  }
});

test("validation rejects generic doc labels in pinned_version and names harness and dimension", () => {
  const data = cloneCheckedIn();
  const cell = data.cells.find(
    (c) => c.tool_id === "claude-code" && c.dimension_id === "local_model_support"
  );
  cell.pinned_version = "claude-code docs";

  const errors = validateParityMatrix(data, { repoRoot: REPO_ROOT });
  assert.ok(
    errors.some(
      (e) =>
        e.includes("Claude Code") &&
        e.includes("Local model support") &&
        e.includes("pinned_version")
    ),
    `unexpected errors: ${errors.join("; ")}`
  );
});

test("validation enforces verification_path contract on tool_call_reliability and secret_containment", () => {
  assert.deepEqual(VERIFICATION_PATH_DIMENSIONS, ["tool_call_reliability", "secret_containment"]);

  // 1. Missing verification_path on unverified tool_call_reliability cell
  const missingVp = cloneCheckedIn();
  const tcCell = missingVp.cells.find(
    (c) => c.tool_id === "openhands" && c.dimension_id === "tool_call_reliability"
  );
  assert.ok(tcCell, "expected openhands × tool_call_reliability cell");
  delete tcCell.verification_path;
  const missingErrs = validateParityMatrix(missingVp, { repoRoot: REPO_ROOT });
  assert.ok(
    missingErrs.some(
      (e) =>
        e.includes("OpenHands") &&
        e.includes("Tool-call reliability") &&
        e.includes("verification_path")
    ),
    `unexpected errors: ${missingErrs.join("; ")}`
  );

  // 2. Malformed verification_path fields (zero_spend=false, empty command, bad manifest path, missing suite_ref)
  const badVp = cloneCheckedIn();
  const scCell = badVp.cells.find(
    (c) => c.tool_id === "swe-agent" && c.dimension_id === "secret_containment"
  );
  assert.ok(scCell, "expected swe-agent × secret_containment cell");
  scCell.verification_path = {
    mode: "paid_cloud",
    zero_spend: false,
    command: "   ",
    expected_manifest_path: "../outside/summary.json",
    suite_refs: ["bench/does_not_exist.py"],
  };
  const badErrs = validateParityMatrix(badVp, { repoRoot: REPO_ROOT });
  assert.ok(badErrs.some((e) => e.includes("SWE-agent") && e.includes("mode")));
  assert.ok(badErrs.some((e) => e.includes("SWE-agent") && e.includes("zero_spend")));
  assert.ok(badErrs.some((e) => e.includes("SWE-agent") && e.includes("command")));
  assert.ok(badErrs.some((e) => e.includes("SWE-agent") && e.includes("expected_manifest_path")));
  assert.ok(badErrs.some((e) => e.includes("SWE-agent") && e.includes("does not exist")));

  // 3. Verified reproduced_run cell does not require verification_path
  const reproduced = cloneCheckedIn();
  const repCell = reproduced.cells.find(
    (c) => c.tool_id === "manvi" && c.dimension_id === "tool_call_reliability"
  );
  Object.assign(repCell, {
    status: "verified",
    summary: "Reproduced tool-call reliability run",
    pinned_version: "d995ce9371fa",
    verified_date: "2026-12-18",
    source_type: "reproduced_run",
    source_ref: "bench/test_tool_call_taxonomy.py",
  });
  delete repCell.verification_path;
  assert.deepEqual(validateParityMatrix(reproduced, { repoRoot: REPO_ROOT }), []);
});

test("renderer dynamically reports 7 harnesses, includes OpenHands and SWE-agent, and renders verification paths", () => {
  const md = renderParityMatrixMarkdown(checkedInData);
  assert.ok(md.includes("7 leading coding-agent harnesses"), "expected dynamic 7-harness count");
  assert.equal(md.includes("5 leading coding-agent harnesses"), false, "must not hardcode 5 harnesses");
  assert.ok(md.includes("OpenHands"));
  assert.ok(md.includes("SWE-agent"));
  assert.ok(md.includes("## Verification Paths"));
  assert.ok(md.includes("bench/test_tool_call_taxonomy.py"));
  assert.ok(md.includes("manvi/sandbox/bwrap_nested_secrets_test.go"));
  assert.ok(md.includes("manvi/serve/secret_gate_test.go"));
});
