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
  escapeCell,
  isValidIsoDate,
  renderParityMatrixMarkdown,
  runParityMatrix,
  validateParityMatrix,
} from "./check-parity-matrix.mjs";

const checkedInData = JSON.parse(fs.readFileSync(DATA_PATH, "utf8"));

function cloneCheckedIn() {
  return structuredClone(checkedInData);
}

test("checked-in docs/parity/harness.json passes schema v2 and 35-competitor-cell validation", () => {
  assert.equal(checkedInData.schema_version, SCHEMA_VERSION);
  const errors = validateParityMatrix(checkedInData, { repoRoot: REPO_ROOT });
  assert.deepEqual(errors, []);

  const toolIds = new Set(checkedInData.tools.map((t) => t.id));
  for (const id of [...REQUIRED_INTERNAL_TOOLS, ...REQUIRED_COMPETITORS]) {
    assert.ok(toolIds.has(id), `expected tool "${id}" to be present`);
  }
  assert.equal(toolIds.size, REQUIRED_INTERNAL_TOOLS.length + REQUIRED_COMPETITORS.length);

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
  assert.equal(competitorCells.length, 35);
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
