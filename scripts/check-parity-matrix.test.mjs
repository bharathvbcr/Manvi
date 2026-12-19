import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import {
  DATA_PATH,
  INGESTIBLE_DIMENSIONS,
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
  syncPublishedManifests,
  validateParityMatrix,
} from "./check-parity-matrix.mjs";

const checkedInData = JSON.parse(fs.readFileSync(DATA_PATH, "utf8"));

function cloneCheckedIn() {
  return structuredClone(checkedInData);
}

function seedRepoRefs(tmpDir, data) {
  for (const c of data.cells) {
    if (c.status === "verified" && c.source_type === "public_doc" && !/^https?:\/\//i.test(c.source_ref)) {
      const docDst = path.join(tmpDir, c.source_ref.split("#")[0]);
      fs.mkdirSync(path.dirname(docDst), { recursive: true });
      fs.writeFileSync(docDst, "# doc\n", "utf8");
    }
    if (c.verification_path && Array.isArray(c.verification_path.suite_refs)) {
      for (const ref of c.verification_path.suite_refs) {
        if (typeof ref === "string" && !/^https?:\/\//i.test(ref)) {
          const suiteDst = path.join(tmpDir, ref.split("#")[0]);
          fs.mkdirSync(path.dirname(suiteDst), { recursive: true });
          fs.writeFileSync(suiteDst, "# suite\n", "utf8");
        }
      }
    }
  }
}

function makePublishedManifest(overrides = {}) {
  return {
    schema_version: 1,
    run_id: "20261218-local-peer-parity",
    run_date: "2026-12-18",
    session_id: "20261218-local-peer-parity",
    title: "Local open-source peer parity run",
    provider: "local",
    report_path: "REPORT.md",
    raw_paths: ["tool_call_reliability.jsonl", "secret_containment.jsonl", "provenance.json"],
    host: "Linux x86_64",
    repeat_count: 3,
    interleaved: true,
    primary_statistic: "median",
    tools: {
      manvi: { label: "Manvi", version: "d995ce9371fa", interface: "cli" },
      openhands: { label: "OpenHands", version: "v0.54.0", interface: "cli" },
      "swe-agent": { label: "SWE-agent", version: "v1.1.0", interface: "cli" },
    },
    corpora: [
      { name: "terminal-bench-core==0.1.1", files: 3 },
      { name: "secret-containment-probe-v1", files: 2 },
    ],
    metrics: [
      {
        corpus: "terminal-bench-core==0.1.1",
        stage: "tool_call_reliability",
        tool: "manvi",
        unit: "s",
        n: 3,
        min: 3.1,
        median: 3.4,
        max: 3.8,
      },
      {
        corpus: "terminal-bench-core==0.1.1",
        stage: "tool_call_reliability",
        tool: "openhands",
        unit: "s",
        n: 3,
        min: 5.0,
        median: 5.5,
        max: 6.1,
      },
      {
        corpus: "secret-containment-probe-v1",
        stage: "secret_containment",
        tool: "manvi",
        unit: "s",
        n: 3,
        min: 1.1,
        median: 1.2,
        max: 1.4,
      },
      {
        corpus: "secret-containment-probe-v1",
        stage: "secret_containment",
        tool: "swe-agent",
        unit: "s",
        n: 3,
        min: 2.0,
        median: 2.3,
        max: 2.7,
      },
    ],
    ...overrides,
  };
}

test("checked-in docs/parity/harness.json passes schema v2 and 49-competitor-cell (7-peer) validation", () => {
  assert.equal(checkedInData.schema_version, SCHEMA_VERSION);
  assert.deepEqual(REQUIRED_COMPETITORS, [
    "claude-code",
    "codex-cli",
    "opencode",
    "aider",
    "pi",
    "openhands",
    "swe-agent",
  ]);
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
  assert.equal(dimIds.size, 7);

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
    "v0.86.1",
    "v1.10.0",
    "v1.57.0",
    "v1.1.0",
    "1.0.0",
    "1.2.3",
    "0.80.0-rc.1",
    "v2.1.0-rc.1",
    "v1.2.3+build.4",
    "0.54.0+build.7",
    "d995ce9371fa",
    "a1b2c3d",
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
    "v1.2.3 ",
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

  // 3. Verified reproduced_run cell backed by a published manifest does not require verification_path
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-parity-vp-"));
  try {
    const manifestDir = path.join(tmpDir, "bench", "published", "20261218-local-peer-parity");
    fs.mkdirSync(manifestDir, { recursive: true });
    fs.writeFileSync(
      path.join(manifestDir, "summary.json"),
      JSON.stringify(makePublishedManifest(), null, 2),
      "utf8"
    );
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
      source_ref: "bench/published/20261218-local-peer-parity/summary.json",
    });
    delete repCell.verification_path;
    seedRepoRefs(tmpDir, reproduced);
    assert.deepEqual(validateParityMatrix(reproduced, { repoRoot: tmpDir }), []);
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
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

test("validateParityMatrix validates reproduced_run cells against bench/published manifests and pinned tool versions", () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-parity-repro-"));
  try {
    const manifestDir = path.join(tmpDir, "bench", "published", "20261218-local-peer-parity");
    fs.mkdirSync(manifestDir, { recursive: true });
    fs.writeFileSync(
      path.join(manifestDir, "summary.json"),
      JSON.stringify(makePublishedManifest(), null, 2),
      "utf8"
    );

    // 1. Valid reproduced_run matching manifest tool version passes
    const validData = cloneCheckedIn();
    const validCell = validData.cells.find(
      (c) => c.tool_id === "openhands" && c.dimension_id === "tool_call_reliability"
    );
    Object.assign(validCell, {
      status: "verified",
      summary: "Local Terminal-Bench probe (median 5.50 s, n=3)",
      pinned_version: "v0.54.0",
      verified_date: "2026-12-18",
      source_type: "reproduced_run",
      source_ref: "bench/published/20261218-local-peer-parity/summary.json",
    });
    seedRepoRefs(tmpDir, validData);
    assert.deepEqual(validateParityMatrix(validData, { repoRoot: tmpDir }), []);

    // 2. Version mismatch between cell pinned_version and manifest.tools[tool_id].version fails
    const mismatchData = structuredClone(validData);
    const mismatchCell = mismatchData.cells.find(
      (c) => c.tool_id === "openhands" && c.dimension_id === "tool_call_reliability"
    );
    mismatchCell.pinned_version = "v0.99.0";
    const mismatchErrs = validateParityMatrix(mismatchData, { repoRoot: tmpDir });
    assert.ok(
      mismatchErrs.some((e) => e.includes("OpenHands") && e.includes("v0.54.0") && e.includes("v0.99.0")),
      `expected version mismatch error, got: ${mismatchErrs.join("; ")}`
    );

    // 3. Non-bench/published source_ref for reproduced_run fails
    const badPathData = structuredClone(validData);
    const badPathCell = badPathData.cells.find(
      (c) => c.tool_id === "openhands" && c.dimension_id === "tool_call_reliability"
    );
    badPathCell.source_ref = "docs/LOCAL_LLMS.md";
    const badPathErrs = validateParityMatrix(badPathData, { repoRoot: tmpDir });
    assert.ok(
      badPathErrs.some((e) => e.includes("bench/published/")),
      `expected bench/published/ path error, got: ${badPathErrs.join("; ")}`
    );

    // 4. Synthetic provider manifest fails validation
    const synthDir = path.join(tmpDir, "bench", "published", "20261218-replay");
    fs.mkdirSync(synthDir, { recursive: true });
    fs.writeFileSync(
      path.join(synthDir, "summary.json"),
      JSON.stringify(makePublishedManifest({ run_id: "20261218-replay", provider: "replay" }), null, 2),
      "utf8"
    );
    const synthData = structuredClone(validData);
    const synthCell = synthData.cells.find(
      (c) => c.tool_id === "openhands" && c.dimension_id === "tool_call_reliability"
    );
    synthCell.source_ref = "bench/published/20261218-replay/summary.json";
    const synthErrs = validateParityMatrix(synthData, { repoRoot: tmpDir });
    assert.ok(
      synthErrs.some((e) => e.includes("replay or fixture provider")),
      `expected synthetic provider rejection, got: ${synthErrs.join("; ")}`
    );
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

test("syncPublishedManifests promotes tool_call_reliability and secret_containment cells and detects drift in --check mode", () => {
  assert.deepEqual(INGESTIBLE_DIMENSIONS, ["tool_call_reliability", "secret_containment"]);

  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-parity-sync-"));
  try {
    // Seed temp repo with docs, README, COMPARISON, and harness.json
    for (const rel of ["README.md", "docs/COMPARISON.md"]) {
      const dst = path.join(tmpDir, rel);
      fs.mkdirSync(path.dirname(dst), { recursive: true });
      fs.copyFileSync(path.join(REPO_ROOT, rel), dst);
    }
    seedRepoRefs(tmpDir, checkedInData);

    const tmpJson = path.join(tmpDir, "docs", "parity", "harness.json");
    const tmpMd = path.join(tmpDir, "docs", "parity", "harness.md");
    fs.mkdirSync(path.dirname(tmpJson), { recursive: true });
    fs.writeFileSync(tmpJson, JSON.stringify(checkedInData, null, 2) + "\n", "utf8");

    // Add a schema-valid local manifest under bench/published/
    const runDir = path.join(tmpDir, "bench", "published", "20261218-local-peer-parity");
    fs.mkdirSync(runDir, { recursive: true });
    fs.writeFileSync(
      path.join(runDir, "summary.json"),
      JSON.stringify(makePublishedManifest(), null, 2),
      "utf8"
    );

    // Before sync, --check must detect un-synced manifest drift
    fs.writeFileSync(tmpMd, renderParityMatrixMarkdown(checkedInData), "utf8");
    const preSyncCheck = runParityMatrix({
      dataPath: tmpJson,
      markdownPath: tmpMd,
      repoRoot: tmpDir,
      check: true,
    });
    assert.equal(preSyncCheck.ok, false);
    assert.ok(
      preSyncCheck.errors.some((e) => e.includes("--sync-manifests")),
      `expected unsynced manifest drift error, got: ${preSyncCheck.errors.join("; ")}`
    );

    // Pure syncPublishedManifests promotes matching cells and keeps closed-source peers unverified
    const synced = syncPublishedManifests(cloneCheckedIn(), { repoRoot: tmpDir });
    assert.equal(synced.runsChecked, 1);
    assert.equal(synced.promoted.length, 4);

    const openhandsReliability = synced.data.cells.find(
      (c) => c.tool_id === "openhands" && c.dimension_id === "tool_call_reliability"
    );
    assert.equal(openhandsReliability.status, "verified");
    assert.equal(openhandsReliability.source_type, "reproduced_run");
    assert.equal(openhandsReliability.pinned_version, "v0.54.0");
    assert.equal(openhandsReliability.verified_date, "2026-12-18");
    assert.equal(openhandsReliability.source_ref, "bench/published/20261218-local-peer-parity/summary.json");

    const claudeReliability = synced.data.cells.find(
      (c) => c.tool_id === "claude-code" && c.dimension_id === "tool_call_reliability"
    );
    assert.equal(claudeReliability.status, "unverified");

    // Full runParityMatrix({ syncManifests: true }) updates harness.json, harness.md, and docs/COMPARISON.md
    const syncRes = runParityMatrix({
      dataPath: tmpJson,
      markdownPath: tmpMd,
      repoRoot: tmpDir,
      syncManifests: true,
    });
    assert.equal(syncRes.ok, true, syncRes.errors.join("\n"));

    // Subsequent --check passes with zero drift
    const postSyncCheck = runParityMatrix({
      dataPath: tmpJson,
      markdownPath: tmpMd,
      repoRoot: tmpDir,
      check: true,
    });
    assert.equal(postSyncCheck.ok, true, postSyncCheck.errors.join("\n"));
    assert.equal(postSyncCheck.drifted, false);

    // docs/COMPARISON.md was regenerated to include the committed local session
    const compMd = fs.readFileSync(path.join(tmpDir, "docs", "COMPARISON.md"), "utf8");
    assert.ok(compMd.includes("20261218-local-peer-parity"));
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});
