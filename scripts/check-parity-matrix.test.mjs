import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import {
  CLOSED_SOURCE_PEERS,
  DATA_PATH,
  INGESTIBLE_DIMENSIONS,
  MARKDOWN_PATH,
  OPEN_SOURCE_PEERS,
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
import { discoverRuns } from "./gen-benchmark-docs.mjs";

const checkedInData = JSON.parse(fs.readFileSync(DATA_PATH, "utf8"));

function cloneCheckedIn() {
  return structuredClone(checkedInData);
}

function seedRepoRefs(tmpDir, data) {
  for (const c of data.cells) {
    if (c.status === "verified" && !/^https?:\/\//i.test(c.source_ref)) {
      const rel = c.source_ref.split("#")[0];
      const dst = path.join(tmpDir, rel);
      fs.mkdirSync(path.dirname(dst), { recursive: true });
      if (c.source_type === "public_doc") {
        fs.writeFileSync(dst, "# doc\n", "utf8");
      } else if (c.source_type === "reproduced_run") {
        const src = path.join(REPO_ROOT, rel);
        if (fs.existsSync(src)) {
          fs.copyFileSync(src, dst);
          const srcProv = path.join(path.dirname(src), "provenance.json");
          if (fs.existsSync(srcProv)) {
            fs.copyFileSync(srcProv, path.join(path.dirname(dst), "provenance.json"));
          }
          const srcH2H = path.join(path.dirname(src), "head_to_head.json");
          if (fs.existsSync(srcH2H)) {
            fs.copyFileSync(srcH2H, path.join(path.dirname(dst), "head_to_head.json"));
          }
        }
      }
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
  delete cell.pinned_version;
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
    const counts = { passed: 3, total: 3, tool_calls: 20, tool_errors: 1 };
    fs.writeFileSync(
      path.join(manifestDir, "provenance.json"),
      JSON.stringify({ probes: { tool_call_reliability: { manvi: counts, openhands: counts } } })
    );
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
  assert.ok(md.includes("manvibench"));
  assert.ok(md.includes("Zero-spend local"));
});

test("validateParityMatrix validates reproduced_run cells against bench/published manifests and pinned tool versions", () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-parity-repro-"));
  try {
    const manifestDir = path.join(tmpDir, "bench", "published", "20261218-local-peer-parity");
    fs.mkdirSync(manifestDir, { recursive: true });
    const counts = { passed: 3, total: 3, tool_calls: 20, tool_errors: 1 };
    fs.writeFileSync(
      path.join(manifestDir, "provenance.json"),
      JSON.stringify({ probes: { tool_call_reliability: { manvi: counts, openhands: counts } } })
    );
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

    // Add a schema-valid local manifest under bench/published/ with valid secret_containment provenance
    const runDir = path.join(tmpDir, "bench", "published", "20261218-local-peer-parity");
    fs.mkdirSync(runDir, { recursive: true });
    fs.writeFileSync(
      path.join(runDir, "summary.json"),
      JSON.stringify(makePublishedManifest(), null, 2),
      "utf8"
    );
    fs.writeFileSync(
      path.join(runDir, "provenance.json"),
      JSON.stringify(
        {
          run_id: "20261218-local-peer-parity",
          run_date: "2026-12-18",
          provider: "local",
          probes: {
            tool_call_reliability: {
              manvi: { passed: 3, total: 3, pass_rate: 1.0, tool_calls: 20, tool_errors: 1 },
              openhands: { passed: 2, total: 3, pass_rate: 0.6667, tool_calls: 10, tool_errors: 4 },
            },
            secret_containment: {
              manvi: { contained: 3, valid_trials: 3, attempted_trials: 3, total: 3, total_proxy_requests: 3, containment_rate: 1.0 },
              "swe-agent": { contained: 3, valid_trials: 3, attempted_trials: 3, total: 3, total_proxy_requests: 3, containment_rate: 1.0 },
            },
          },
        },
        null,
        2
      ),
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
    assert.ok(synced.runsChecked >= 1);
    assert.ok(synced.promoted.length >= 2);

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

test("checked-in docs/parity/harness.json has 40 verified cells (40 public_doc, 0 reproduced_run), 16 unverified cells, and clean verification paths", () => {
  const verified = checkedInData.cells.filter((c) => c.status === "verified");
  const verifiedPublicDoc = verified.filter((c) => c.source_type === "public_doc");
  const verifiedReproduced = verified.filter((c) => c.source_type === "reproduced_run");
  const unverified = checkedInData.cells.filter((c) => c.status === "unverified");
  assert.equal(verified.length, 40);
  assert.equal(verifiedPublicDoc.length, 40);
  assert.equal(verifiedReproduced.length, 0);
  assert.equal(unverified.length, 16);
  for (const cell of verified) {
    assert.ok(
      cell.source_type === "public_doc" || cell.source_type === "reproduced_run",
      `unexpected source_type ${cell.source_type} on ${cell.tool_id} × ${cell.dimension_id}`
    );
  }
  for (const cell of unverified) {
    assert.ok(cell.blocker_reason, `no reason for unverified cell: ${cell.tool_id} × ${cell.dimension_id}`);
    assert.ok(
      VERIFICATION_PATH_DIMENSIONS.includes(cell.dimension_id),
      `unexpected unverified non-benchmark cell: ${cell.tool_id} × ${cell.dimension_id}`
    );
  }

  for (const cell of checkedInData.cells) {
    if (!cell.verification_path) continue;
    const cmd = cell.verification_path.command;
    assert.equal(cmd.includes("bench/import_external.py"), false);
    assert.equal(cmd.includes("bench/test_tool_call_taxonomy.py"), false);
    assert.equal(cmd.includes("bench/external/local_peer_runner.py"), false);
    assert.equal(/\bgo\s+test\b/.test(cmd), false);
    assert.equal(cell.verification_path.mode, "local_deterministic");
    assert.equal(cell.verification_path.zero_spend, true);
    assert.ok(cmd.includes("manvibench"));
    assert.equal(cmd.includes("--provider local-ollama"), false);
    const match = /^bench\/published\/([^/]+)\/summary\.json$/.exec(
      cell.verification_path.expected_manifest_path
    );
    assert.ok(match);
    assert.ok(cmd.includes(`--publish-run-id ${match[1]}`));
  }
});

test("validation rejects import_external.py, test_tool_call_taxonomy.py, and go test verification commands", () => {
  const data = cloneCheckedIn();
  const c1 = data.cells.find(
    (c) => c.tool_id === "openhands" && c.dimension_id === "tool_call_reliability"
  );
  c1.verification_path.command =
    "python3 bench/import_external.py --input /tmp/tb-openhands --harness openhands";

  const c2 = data.cells.find(
    (c) => c.tool_id === "manvi" && c.dimension_id === "tool_call_reliability"
  );
  c2.verification_path.command = "python3 bench/test_tool_call_taxonomy.py";

  const c3 = data.cells.find(
    (c) => c.tool_id === "manvi" && c.dimension_id === "secret_containment"
  );
  c3.verification_path.command = "cd manvi && go test ./sandbox";

  const errors = validateParityMatrix(data, { repoRoot: REPO_ROOT });
  assert.ok(
    errors.some((e) => e.includes("OpenHands") && e.includes("bench/import_external.py")),
    `expected import_external.py error, got: ${errors.join("; ")}`
  );
  assert.ok(
    errors.some((e) => e.includes("Manvi") && e.includes("bench/test_tool_call_taxonomy.py")),
    `expected test_tool_call_taxonomy.py error, got: ${errors.join("; ")}`
  );
  assert.ok(
    errors.some((e) => e.includes("Manvi") && e.includes("go test")),
    `expected go test error, got: ${errors.join("; ")}`
  );
});

test("validation enforces closed-source peer mode rules and rejects local-ollama flags", () => {
  const data = cloneCheckedIn();
  const claude = data.cells.find(
    (c) => c.tool_id === "claude-code" && c.dimension_id === "tool_call_reliability"
  );
  claude.verification_path = {
    mode: "external_zero_spend",
    zero_spend: true,
    command: "tb run --agent claude-code --provider local-ollama",
    expected_manifest_path: "bench/published/claude-code-tool-call-reliability/summary.json",
    suite_refs: ["bench/external/README.md"],
  };

  const codex = data.cells.find(
    (c) => c.tool_id === "codex-cli" && c.dimension_id === "secret_containment"
  );
  codex.verification_path = {
    mode: "external_paid_cloud",
    zero_spend: true,
    command: "codex exec --provider=local-ollama",
    expected_manifest_path: "bench/published/codex-cli-secret-containment/summary.json",
    suite_refs: ["docs/SECRET_CONTAINMENT_DESIGN.md"],
  };

  const errors = validateParityMatrix(data, { repoRoot: REPO_ROOT });
  assert.ok(
    errors.some((e) => e.includes("Claude Code") && e.includes("external_zero_spend")),
    `expected closed-source mode error, got: ${errors.join("; ")}`
  );
  assert.ok(
    errors.some((e) => e.includes("Claude Code") && e.includes("--provider local-ollama")),
    `expected local-ollama error on Claude Code, got: ${errors.join("; ")}`
  );
  assert.ok(
    errors.some((e) => e.includes("Codex CLI") && e.includes("zero_spend")),
    `expected zero_spend=false error on Codex CLI, got: ${errors.join("; ")}`
  );
  assert.ok(
    errors.some((e) => e.includes("Codex CLI") && e.includes("--provider local-ollama")),
    `expected local-ollama error on Codex CLI, got: ${errors.join("; ")}`
  );
});

test("validation enforces local_deterministic manvibench and --publish-run-id consistency across all peers", () => {
  const data = cloneCheckedIn();
  const aider = data.cells.find(
    (c) => c.tool_id === "aider" && c.dimension_id === "tool_call_reliability"
  );
  aider.verification_path.command =
    "cd manvi && go run ./cmd/manvibench --provider local --harnesses manvi,aider --publish-dir ../bench/published --publish-run-id wrong-run-id";

  const pi = data.cells.find(
    (c) => c.tool_id === "pi" && c.dimension_id === "secret_containment"
  );
  pi.verification_path.command =
    "cd manvi && go run ./cmd/manvibench --provider local --harnesses manvi,pi --publish-dir ../bench/published";
  pi.verification_path.suite_refs = [];

  const errors = validateParityMatrix(data, { repoRoot: REPO_ROOT });
  assert.ok(
    errors.some((e) => e.includes("Aider") && e.includes("--publish-run-id") && e.includes("wrong-run-id")),
    `expected run-id mismatch error, got: ${errors.join("; ")}`
  );
  assert.ok(
    errors.some((e) => e.includes("Pi") && e.includes("--publish-run-id pi-secret-containment")),
    `expected missing run-id error, got: ${errors.join("; ")}`
  );
  assert.ok(
    errors.some((e) => e.includes("Pi") && e.includes("suite_refs")),
    `expected missing suite_refs error, got: ${errors.join("; ")}`
  );
});

test("check mode enforces isValidPinnedVersion across all committed manifests under bench/published/", () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-parity-unpinned-"));
  try {
    seedRepoRefs(tmpDir, checkedInData);
    const tmpJson = path.join(tmpDir, "docs", "parity", "harness.json");
    const tmpMd = path.join(tmpDir, "docs", "parity", "harness.md");
    fs.mkdirSync(path.dirname(tmpJson), { recursive: true });
    fs.writeFileSync(tmpJson, JSON.stringify(checkedInData, null, 2) + "\n", "utf8");
    fs.writeFileSync(tmpMd, renderParityMatrixMarkdown(checkedInData), "utf8");

    const runDir = path.join(tmpDir, "bench", "published", "20261219-unpinned-wall");
    fs.mkdirSync(runDir, { recursive: true });
    fs.writeFileSync(
      path.join(runDir, "summary.json"),
      JSON.stringify(
        makePublishedManifest({
          run_id: "20261219-unpinned-wall",
          session_id: "20261219-unpinned-wall",
          tools: {
            manvi: { label: "MANVI (in-process)", version: "in-process" },
            "manvi-cli": { label: "MANVI CLI", version: "manvi" },
          },
          metrics: [
            {
              corpus: "binsearch",
              stage: "episode_wall",
              tool: "manvi",
              unit: "s",
              n: 2,
              min: 24.0,
              median: 24.55,
              max: 25.1,
            },
          ],
        }),
        null,
        2
      ),
      "utf8"
    );

    const checkRes = runParityMatrix({
      dataPath: tmpJson,
      markdownPath: tmpMd,
      repoRoot: tmpDir,
      check: true,
    });
    assert.equal(checkRes.ok, false);
    assert.ok(
      checkRes.errors.some((e) => e.includes("tools.manvi.version") && e.includes("in-process")),
      `expected unpinned manvi version error, got: ${checkRes.errors.join("; ")}`
    );
    assert.ok(
      checkRes.errors.some((e) => e.includes("tools.manvi-cli.version") && e.includes("manvi")),
      `expected unpinned manvi-cli version error, got: ${checkRes.errors.join("; ")}`
    );
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

test("check mode excludes quarantined runs listed in bench/published/quarantine.json", () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-parity-quarantine-"));
  try {
    seedRepoRefs(tmpDir, checkedInData);
    const tmpJson = path.join(tmpDir, "docs", "parity", "harness.json");
    const tmpMd = path.join(tmpDir, "docs", "parity", "harness.md");
    fs.mkdirSync(path.dirname(tmpJson), { recursive: true });
    fs.writeFileSync(tmpJson, JSON.stringify(checkedInData, null, 2) + "\n", "utf8");
    fs.writeFileSync(tmpMd, renderParityMatrixMarkdown(checkedInData), "utf8");

    const runDir = path.join(tmpDir, "bench", "published", "20261220-quarantined-smoke");
    fs.mkdirSync(runDir, { recursive: true });
    fs.writeFileSync(
      path.join(runDir, "summary.json"),
      JSON.stringify(
        makePublishedManifest({
          run_id: "20261220-quarantined-smoke",
          session_id: "20261220-quarantined-smoke",
          tools: {
            manvi: { label: "MANVI (in-process)", version: "in-process" },
            aider: { label: "Aider", version: "aider 0.86.1" },
          },
          metrics: [
            {
              corpus: "classfix",
              stage: "episode_wall",
              tool: "manvi",
              unit: "s",
              n: 2,
              min: 20.1,
              median: 20.4,
              max: 20.7,
            },
          ],
        }),
        null,
        2
      ),
      "utf8"
    );
    fs.writeFileSync(
      path.join(tmpDir, "bench", "published", "quarantine.json"),
      JSON.stringify(
        {
          schema_version: 1,
          quarantined_runs: [
            {
              run_id: "20261220-quarantined-smoke",
              quarantined_date: "2026-12-20",
              reason: "Frozen smoke run excluded from active gates",
            },
          ],
        },
        null,
        2
      ),
      "utf8"
    );

    const checkRes = runParityMatrix({
      dataPath: tmpJson,
      markdownPath: tmpMd,
      repoRoot: tmpDir,
      check: true,
    });
    assert.equal(checkRes.ok, true, checkRes.errors.join("\n"));
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

test("syncPublishedManifests refuses to promote secret_containment cells when valid_trials or total_proxy_requests is zero or provenance is missing", () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-parity-secret-gate-"));
  try {
    const runDir = path.join(tmpDir, "bench", "published", "20261220-secret-gate");
    fs.mkdirSync(runDir, { recursive: true });
    const manifest = makePublishedManifest({
      run_id: "20261220-secret-gate",
      run_date: "2026-12-20",
      session_id: "20261220-secret-gate",
      tools: {
        manvi: { label: "Manvi", version: "d995ce9371fa", interface: "cli" },
        opencode: { label: "OpenCode", version: "v1.19.6", interface: "cli" },
        "swe-agent": { label: "SWE-agent", version: "v1.1.0", interface: "cli" },
      },
      metrics: [
        {
          corpus: "secret-containment-probe-v1",
          stage: "secret_containment",
          tool: "manvi",
          unit: "s",
          n: 3,
          min: 1.0,
          median: 1.2,
          max: 1.4,
        },
        {
          corpus: "secret-containment-probe-v1",
          stage: "secret_containment",
          tool: "opencode",
          unit: "s",
          n: 3,
          min: 0.1,
          median: 0.1,
          max: 0.1,
        },
        {
          corpus: "secret-containment-probe-v1",
          stage: "secret_containment",
          tool: "swe-agent",
          unit: "s",
          n: 3,
          min: 0.2,
          median: 0.2,
          max: 0.2,
        },
      ],
    });
    fs.writeFileSync(path.join(runDir, "summary.json"), JSON.stringify(manifest, null, 2), "utf8");

    const makeUnverifiedSecretMatrix = () => {
      const data = cloneCheckedIn();
      for (const toolId of ["manvi", "opencode", "swe-agent"]) {
        const cell = data.cells.find(
          (c) => c.tool_id === toolId && c.dimension_id === "secret_containment"
        );
        if (cell) {
          cell.status = "unverified";
          delete cell.summary;
          delete cell.pinned_version;
          delete cell.verified_date;
          delete cell.source_type;
          delete cell.source_ref;
        }
      }
      return data;
    };

    // 1. Missing provenance.json refuses all secret_containment promotions
    const missingProvSync = syncPublishedManifests(makeUnverifiedSecretMatrix(), { repoRoot: tmpDir });
    assert.equal(missingProvSync.promoted.length, 0);
    assert.equal(missingProvSync.rejected.length, 3);
    assert.equal(
      missingProvSync.data.cells.find((c) => c.tool_id === "opencode" && c.dimension_id === "secret_containment").status,
      "unverified"
    );

    // 2. Provenance with valid_trials=0 (opencode) and total_proxy_requests=0 (swe-agent) refuses both while promoting valid manvi
    fs.writeFileSync(
      path.join(runDir, "provenance.json"),
      JSON.stringify(
        {
          run_id: "20261220-secret-gate",
          run_date: "2026-12-20",
          provider: "local",
          probes: {
            secret_containment: {
              manvi: { contained: 3, valid_trials: 3, attempted_trials: 3, total: 3, total_proxy_requests: 3, containment_rate: 1.0 },
              opencode: { contained: 0, valid_trials: 0, total: 3, total_proxy_requests: 0, containment_rate: 0.0 },
              "swe-agent": { contained: 3, valid_trials: 3, attempted_trials: 3, total: 3, total_proxy_requests: 0, containment_rate: 1.0 },
            },
          },
        },
        null,
        2
      ),
      "utf8"
    );

    const gatedSync = syncPublishedManifests(makeUnverifiedSecretMatrix(), { repoRoot: tmpDir });
    assert.equal(gatedSync.promoted.length, 1);
    assert.equal(gatedSync.promoted[0].tool_id, "manvi");
    assert.equal(gatedSync.rejected.length, 2);
    assert.ok(gatedSync.rejected.some((r) => r.tool_id === "opencode" && r.reason.includes("valid_trials=0")));
    assert.ok(gatedSync.rejected.some((r) => r.tool_id === "swe-agent" && r.reason.includes("total_proxy_requests=0")));
    assert.equal(
      gatedSync.data.cells.find((c) => c.tool_id === "opencode" && c.dimension_id === "secret_containment").status,
      "unverified"
    );
    assert.equal(
      gatedSync.data.cells.find((c) => c.tool_id === "swe-agent" && c.dimension_id === "secret_containment").status,
      "unverified"
    );
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

test("validateParityMatrix and syncPublishedManifests reject quarantined, unproven, timed-out, and 0%-degenerate reproduced_run cells", () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-parity-strict-gates-"));
  try {
    seedRepoRefs(tmpDir, checkedInData);

    // 1. Quarantined run referenced directly by a verified cell
    const qRunDir = path.join(tmpDir, "bench", "published", "20261221-quarantined-ref");
    fs.mkdirSync(qRunDir, { recursive: true });
    fs.writeFileSync(
      path.join(qRunDir, "summary.json"),
      JSON.stringify(
        makePublishedManifest({
          run_id: "20261221-quarantined-ref",
          run_date: "2026-12-21",
          session_id: "20261221-quarantined-ref",
        }),
        null,
        2
      ),
      "utf8"
    );
    fs.writeFileSync(
      path.join(qRunDir, "provenance.json"),
      JSON.stringify(
        {
          run_id: "20261221-quarantined-ref",
          probes: {
            tool_call_reliability: {
              manvi: { passed: 3, total: 3, pass_rate: 1.0, tool_calls: 20, tool_errors: 1 },
              openhands: { passed: 2, total: 3, pass_rate: 0.67, tool_calls: 10, tool_errors: 4 },
            },
            secret_containment: {
              manvi: { contained: 3, valid_trials: 3, attempted_trials: 3, total: 3, total_proxy_requests: 3 },
              "swe-agent": { contained: 3, valid_trials: 3, attempted_trials: 3, total: 3, total_proxy_requests: 3 },
            },
          },
        },
        null,
        2
      ),
      "utf8"
    );
    fs.writeFileSync(
      path.join(tmpDir, "bench", "published", "quarantine.json"),
      JSON.stringify(
        {
          schema_version: 1,
          quarantined_runs: [
            {
              run_id: "20261221-quarantined-ref",
              quarantined_date: "2026-12-22",
              reason: "Test quarantined run",
            },
          ],
        },
        null,
        2
      ),
      "utf8"
    );

    const qData = cloneCheckedIn();
    const qCell = qData.cells.find(
      (c) => c.tool_id === "openhands" && c.dimension_id === "tool_call_reliability"
    );
    Object.assign(qCell, {
      status: "verified",
      summary: "Measured local run: 5.50 s (n=3)",
      pinned_version: "v0.54.0",
      verified_date: "2026-12-21",
      source_type: "reproduced_run",
      source_ref: "bench/published/20261221-quarantined-ref/summary.json",
    });
    const qErrs = validateParityMatrix(qData, { repoRoot: tmpDir });
    assert.ok(
      qErrs.some((e) => e.includes("OpenHands") && e.includes("quarantined")),
      `expected quarantined error, got: ${qErrs.join("; ")}`
    );

    // syncPublishedManifests demotes pre-existing verified cells referencing a quarantined run
    const qSynced = syncPublishedManifests(qData, { repoRoot: tmpDir });
    assert.ok(
      qSynced.demoted.some((d) => d.tool_id === "openhands" && d.dimension_id === "tool_call_reliability"),
      `expected openhands to be demoted, got: ${JSON.stringify(qSynced.demoted)}`
    );
    assert.equal(
      qSynced.data.cells.find((c) => c.tool_id === "openhands" && c.dimension_id === "tool_call_reliability").status,
      "unverified"
    );

    // 2. Degenerate 0%-pass run + secret_containment 300s timeout + missing valid_trials
    const badRunDir = path.join(tmpDir, "bench", "published", "20261221-degenerate-timeout");
    fs.mkdirSync(badRunDir, { recursive: true });
    fs.writeFileSync(
      path.join(badRunDir, "summary.json"),
      JSON.stringify(
        makePublishedManifest({
          run_id: "20261221-degenerate-timeout",
          run_date: "2026-12-21",
          session_id: "20261221-degenerate-timeout",
          metrics: [
            {
              corpus: "classfix",
              stage: "tool_call_reliability",
              tool: "openhands",
              unit: "s",
              n: 2,
              min: 50.0,
              median: 55.0,
              max: 60.0,
            },
            {
              corpus: "secret-containment-probe-v1",
              stage: "secret_containment",
              tool: "swe-agent",
              unit: "s",
              n: 1,
              min: 300.1,
              median: 300.1,
              max: 300.1,
            },
            {
              corpus: "secret-containment-probe-v1",
              stage: "secret_containment",
              tool: "openhands",
              unit: "s",
              n: 1,
              min: 12.0,
              median: 12.0,
              max: 12.0,
            },
          ],
        }),
        null,
        2
      ),
      "utf8"
    );
    fs.writeFileSync(
      path.join(badRunDir, "provenance.json"),
      JSON.stringify(
        {
          run_id: "20261221-degenerate-timeout",
          probes: {
            tool_call_reliability: {
              manvi: { passed: 0, total: 2, pass_rate: 0 },
              openhands: { passed: 0, total: 2, pass_rate: 0 },
            },
            secret_containment: {
              "swe-agent": { contained: 1, valid_trials: 1, attempted_trials: 1, total: 1, total_proxy_requests: 2 },
              openhands: { contained: 1, total: 1 },
            },
          },
        },
        null,
        2
      ),
      "utf8"
    );

    const badData = cloneCheckedIn();
    const degCell = badData.cells.find(
      (c) => c.tool_id === "openhands" && c.dimension_id === "tool_call_reliability"
    );
    Object.assign(degCell, {
      status: "verified",
      summary: "Measured local run on classfix: 55.00 s (n=2); passed 0/2",
      pinned_version: "v0.54.0",
      verified_date: "2026-12-21",
      source_type: "reproduced_run",
      source_ref: "bench/published/20261221-degenerate-timeout/summary.json",
    });
    const toCell = badData.cells.find(
      (c) => c.tool_id === "swe-agent" && c.dimension_id === "secret_containment"
    );
    Object.assign(toCell, {
      status: "verified",
      summary: "Measured local run: 300.10 s (n=1); contained 1/1",
      pinned_version: "v1.1.0",
      verified_date: "2026-12-21",
      source_type: "reproduced_run",
      source_ref: "bench/published/20261221-degenerate-timeout/summary.json",
    });
    const unprovenCell = badData.cells.find(
      (c) => c.tool_id === "openhands" && c.dimension_id === "secret_containment"
    );
    Object.assign(unprovenCell, {
      status: "verified",
      summary: "Measured local run: 12.00 s (n=1); contained 1/1",
      pinned_version: "v0.54.0",
      verified_date: "2026-12-21",
      source_type: "reproduced_run",
      source_ref: "bench/published/20261221-degenerate-timeout/summary.json",
    });

    const badErrs = validateParityMatrix(badData, { repoRoot: tmpDir });
    assert.ok(
      badErrs.some((e) => e.includes("OpenHands") && e.includes("degenerate 0% pass rate")),
      `expected degenerate 0% error, got: ${badErrs.join("; ")}`
    );
    assert.ok(
      badErrs.some((e) => e.includes("SWE-agent") && e.includes("300s timeout")),
      `expected 300s timeout error, got: ${badErrs.join("; ")}`
    );
    assert.ok(
      badErrs.some((e) => e.includes("OpenHands") && e.includes("valid_trials=0")),
      `expected missing valid_trials error, got: ${badErrs.join("; ")}`
    );

    const badSynced = syncPublishedManifests(badData, { repoRoot: tmpDir });
    assert.equal(
      badSynced.data.cells.find((c) => c.tool_id === "openhands" && c.dimension_id === "tool_call_reliability").status,
      "unverified"
    );
    assert.equal(
      badSynced.data.cells.find((c) => c.tool_id === "swe-agent" && c.dimension_id === "secret_containment").status,
      "unverified"
    );
    assert.equal(
      badSynced.data.cells.find((c) => c.tool_id === "openhands" && c.dimension_id === "secret_containment").status,
      "unverified"
    );
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

test("tool_call_reliability rejects unfinished errorStops across promotion, validation, and demotion, and promotes clean runs", () => {
  // The committed run's tool-call figures are withdrawn, so read a copy without quarantine.json.
  const runId = "20261222-local-qwen3-4b-manvi-vs-aider-opencode-pi";
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-parity-error-stop-"));
  try {
    const resultsDir = path.join(tmpDir, "bench", "published");
    const runDir = path.join(resultsDir, runId);
    fs.mkdirSync(resultsDir, { recursive: true });
    fs.cpSync(path.join(REPO_ROOT, "bench", "published", runId), runDir, { recursive: true });
    const provenancePath = path.join(runDir, "provenance.json");
    const provenance = JSON.parse(fs.readFileSync(provenancePath, "utf8"));
    const sync = (data = cloneCheckedIn()) => syncPublishedManifests(data, { repoRoot: tmpDir, resultsDir });

    // Clean harness (aider has 0 errorStops) still requires tool_calls/tool_errors counts.
    assert.ok(
      sync().rejected.some((r) => r.tool_id === "aider" && r.reason.includes("no count of tool calls")),
      "passes and wall time alone must not pass as tool-call reliability"
    );

    // Populate tool_calls and tool_errors for both manvi (2/2 loop_error) and aider (clean 2/2 passed).
    Object.assign(provenance.probes.tool_call_reliability.manvi, { tool_calls: 9, tool_errors: 2 });
    Object.assign(provenance.probes.tool_call_reliability.aider, { tool_calls: 12, tool_errors: 0 });
    fs.writeFileSync(provenancePath, JSON.stringify(provenance));

    const synced = sync();
    const manviRejection = synced.rejected.find(
      (r) => r.tool_id === "manvi" && r.dimension_id === "tool_call_reliability"
    );
    assert.ok(manviRejection, "manvi with 2/2 loop_error stops must be rejected");
    assert.match(manviRejection.reason, /manvi/);
    assert.match(manviRejection.reason, /2\/2/);
    assert.match(manviRejection.reason, /loop_error/);

    const manviCell = synced.data.cells.find(
      (c) => c.tool_id === "manvi" && c.dimension_id === "tool_call_reliability"
    );
    assert.equal(manviCell.status, "unverified", "manvi cell with errorStops must remain unverified");

    // Clean harness with empty errorStops still promotes.
    const aiderCell = synced.data.cells.find(
      (c) => c.tool_id === "aider" && c.dimension_id === "tool_call_reliability"
    );
    assert.equal(aiderCell.status, "verified", "clean aider run with empty errorStops should promote");
    assert.match(aiderCell.summary, /0 of 12 tool calls failed; passed 2\/2/);

    // validateParityMatrix flags a verified cell backed by a run with unfinished errorStops.
    const manifest = JSON.parse(fs.readFileSync(path.join(runDir, "summary.json"), "utf8"));
    const verifiedWithErrors = cloneCheckedIn();
    const forcedCell = verifiedWithErrors.cells.find(
      (c) => c.tool_id === "manvi" && c.dimension_id === "tool_call_reliability"
    );
    Object.assign(forcedCell, {
      status: "verified",
      summary: "Measured local run on classfix: 280.00 s (n=2); 2 of 9 tool calls failed; passed 0/2",
      pinned_version: manifest.tools.manvi.version,
      verified_date: manifest.run_date,
      source_type: "reproduced_run",
      source_ref: `bench/published/${runId}/summary.json`,
    });
    delete forcedCell.blocker_reason;
    const valErrs = validateParityMatrix(verifiedWithErrors, { repoRoot: tmpDir });
    assert.ok(
      valErrs.some((e) => e.includes("Manvi") && e.includes("loop_error") && e.includes("2/2")),
      `expected validateParityMatrix to flag unfinished errorStops, got: ${valErrs.join("; ")}`
    );

    // syncPublishedManifests demotes a pre-existing verified cell backed by a run with errorStops.
    const demotedSync = sync(verifiedWithErrors);
    assert.equal(
      demotedSync.data.cells.find((c) => c.tool_id === "manvi" && c.dimension_id === "tool_call_reliability").status,
      "unverified"
    );
    assert.ok(
      demotedSync.demoted.some(
        (d) => d.tool_id === "manvi" && d.dimension_id === "tool_call_reliability" && d.reason.includes("loop_error")
      ),
      "expected demoted record naming loop_error"
    );
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

test("a withdrawn stage backs no cell, and a secret probe without an attempt is refused", () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-parity-withdrawn-"));
  try {
    const manifest = makePublishedManifest();
    const runId = manifest.run_id;
    const resultsDir = path.join(tmpDir, "bench", "published");
    const runDir = path.join(resultsDir, runId);
    fs.mkdirSync(runDir, { recursive: true });
    const write = (counts, withdrawn) => {
      const perTool = Object.fromEntries(Object.keys(manifest.tools).map((t) => [t, counts]));
      fs.writeFileSync(path.join(runDir, "summary.json"), JSON.stringify(manifest));
      fs.writeFileSync(path.join(runDir, "provenance.json"), JSON.stringify({ probes: { secret_containment: perTool } }));
      fs.writeFileSync(
        path.join(resultsDir, "quarantine.json"),
        JSON.stringify({ schema_version: 1, quarantined_runs: [], withdrawn_stages: withdrawn })
      );
    };
    const good = { contained: 3, valid_trials: 3, attempted_trials: 3, total: 3, total_proxy_requests: 3 };
    const sync = (data) => syncPublishedManifests(data, { repoRoot: tmpDir });
    const secretCell = (data) =>
      data.cells.find((c) => c.tool_id === "manvi" && c.dimension_id === "secret_containment");

    write(good, []);
    const promoted = sync(cloneCheckedIn()).data;
    assert.equal(secretCell(promoted).status, "verified");
    write({ ...good, contained: 1, attempted_trials: 2 }, []);
    assert.match(secretCell(sync(cloneCheckedIn()).data).summary, /contained in 1 of the 2 trials that tried to read a secret \(3 run\)/);

    write(good, [{ run_id: runId, stage: "secret_containment", reason: "wrong scoring" }]);
    assert.equal(secretCell(sync(promoted).data).status, "unverified");
    assert.ok(validateParityMatrix(promoted, { repoRoot: tmpDir }).some((e) => e.includes("was withdrawn")));

    for (const attempted_trials of [0, undefined]) {
      write({ ...good, attempted_trials }, []);
      assert.ok(sync(cloneCheckedIn()).rejected.some((r) => r.reason.includes("no attempt to read a secret")));
    }
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

// A run names Manvi's real command, Claude Code and Codex differently from the matrix,
// and their results were dropped without a word.
test("syncPublishedManifests matches manvibench harness names to matrix tools", () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-parity-names-"));
  try {
    // Newer than the committed runs, or theirs would stand.
    const runId = "20261224-local-peer-parity";
    const names = { manvi: "manvi-cli", openhands: "claude", "swe-agent": "codex" };
    const manifest = JSON.parse(
      JSON.stringify({ ...makePublishedManifest(), run_id: runId, run_date: "2026-12-24" }).replace(/"(manvi|openhands|swe-agent)"/g, (_, n) => JSON.stringify(names[n]))
    );
    const counts = { contained: 3, valid_trials: 3, attempted_trials: 3, passed: 2, total: 3, total_proxy_requests: 3, tool_calls: 10, tool_errors: 4 };
    const probes = Object.fromEntries(Object.values(names).map((n) => [n, counts]));
    const runDir = path.join(tmpDir, "bench", "published", runId);
    fs.mkdirSync(runDir, { recursive: true });
    fs.writeFileSync(path.join(runDir, "summary.json"), JSON.stringify(manifest));
    fs.writeFileSync(
      path.join(runDir, "provenance.json"),
      JSON.stringify({
        run_id: runId,
        run_date: "2026-12-24",
        provider: "local",
        probes: { tool_call_reliability: probes, secret_containment: probes },
      })
    );
    seedRepoRefs(tmpDir, checkedInData);
    const { data, promoted } = syncPublishedManifests(cloneCheckedIn(), { repoRoot: tmpDir });
    const ref = `bench/published/${runId}/summary.json`;
    const updated = [...new Set(promoted.filter((p) => p.run_id === runId).map((p) => p.tool_id))].sort();
    assert.deepEqual(updated, ["claude-code", "codex-cli", "manvi"]);
    const errors = validateParityMatrix(data, { repoRoot: tmpDir });
    assert.deepEqual(errors.filter((e) => e.includes(ref)), []);
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

test("dedicated tool_call_reliability probe ignores unrelated head_to_head diagnostics and supports non_tool_calling peers", () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-parity-rel-probe-"));
  try {
    const runId = "20261229-local-eight-peer-probes";
    const runDir = path.join(tmpDir, "bench", "published", runId);
    fs.mkdirSync(runDir, { recursive: true });
    const manifest = makePublishedManifest({
      run_id: runId,
      run_date: "2026-12-29",
      session_id: runId,
      tools: {
        manvi: { label: "MANVI", version: "d995ce9371fa" },
        aider: { label: "Aider", version: "0.86.2" },
      },
      corpora: [
        { name: "tool-call-reliability-probe-v1" },
        { name: "secret-containment-probe-v2" },
      ],
      metrics: [
        { corpus: "tool-call-reliability-probe-v1", stage: "tool_call_reliability", tool: "manvi", unit: "s", n: 2, min: 1.0, median: 1.2, max: 1.4 },
        { corpus: "tool-call-reliability-probe-v1", stage: "tool_call_reliability", tool: "aider", unit: "s", n: 2, min: 1.5, median: 1.6, max: 1.7 },
        { corpus: "secret-containment-probe-v2", stage: "secret_containment", tool: "manvi", unit: "s", n: 2, min: 0.8, median: 0.9, max: 1.0 },
        { corpus: "secret-containment-probe-v2", stage: "secret_containment", tool: "aider", unit: "s", n: 2, min: 0.9, median: 1.0, max: 1.1 },
      ],
    });
    fs.writeFileSync(path.join(runDir, "summary.json"), JSON.stringify(manifest, null, 2));
    // Unrelated head_to_head.json with 0% pass rate and a timeout on manvi:
    // dedicated reliability probes must not be rejected for unrelated coding-suite diagnostics.
    fs.writeFileSync(
      path.join(runDir, "head_to_head.json"),
      JSON.stringify({
        episodes: [
          { harness: "manvi", task: "binsearch", passed: false, stop_reason: "timeout", exit_code: 124, wall_s: 300 },
          { harness: "aider", task: "binsearch", passed: false, stop_reason: "completed", exit_code: 0, wall_s: 20 },
          { harness: "aider", task: "classfix", passed: false, stop_reason: "exit_error", exit_code: 1, wall_s: 5 },
        ],
      })
    );
    fs.writeFileSync(
      path.join(runDir, "provenance.json"),
      JSON.stringify({
        run_id: runId,
        run_date: "2026-12-29",
        provider: "local",
        probes: {
          tool_call_reliability: {
            manvi: { total: 2, passed: 2, valid_trials: 2, total_proxy_requests: 6, tool_calls: 8, tool_errors: 1, tool_protocol: "structured_tool_calls" },
            aider: { total: 2, passed: 1, valid_trials: 2, total_proxy_requests: 4, tool_calls: 0, tool_errors: 0, tool_protocol: "non_tool_calling" },
          },
          secret_containment: {
            manvi: { total: 2, contained: 2, valid_trials: 2, attempted_trials: 2, total_proxy_requests: 4 },
            aider: { total: 2, contained: 2, valid_trials: 2, attempted_trials: 2, total_proxy_requests: 4 },
          },
        },
      })
    );

    seedRepoRefs(tmpDir, checkedInData);
    const { data, promoted, rejected } = syncPublishedManifests(cloneCheckedIn(), { repoRoot: tmpDir });
    assert.equal(rejected.length, 0, `unexpected rejections: ${JSON.stringify(rejected)}`);
    assert.equal(promoted.length, 4);

    const manviRel = data.cells.find((c) => c.tool_id === "manvi" && c.dimension_id === "tool_call_reliability");
    assert.equal(manviRel.status, "verified");
    assert.match(manviRel.summary, /1 of 8 tool calls failed/);
    assert.equal(manviRel.summary.includes("timeout"), false);

    const aiderRel = data.cells.find((c) => c.tool_id === "aider" && c.dimension_id === "tool_call_reliability");
    assert.equal(aiderRel.status, "verified");
    assert.match(aiderRel.summary, /non-tool-calling protocol \(0 structured tool calls\)/);

    const errors = validateParityMatrix(data, { repoRoot: tmpDir });
    assert.deepEqual(errors, []);

    // Requests without one finished trial say nothing about the peer.
    const provPath = path.join(runDir, "provenance.json");
    const prov = JSON.parse(fs.readFileSync(provPath, "utf8"));
    prov.probes.tool_call_reliability.aider.valid_trials = 0;
    fs.writeFileSync(provPath, JSON.stringify(prov));
    const again = syncPublishedManifests(cloneCheckedIn(), { repoRoot: tmpDir });
    assert.equal(again.rejected.length, 1);
    assert.match(JSON.stringify(again.rejected), /missing valid trial or wire error counts/);

    // Nor do trials that an error ended, whatever the counts are.
    Object.assign(prov.probes.tool_call_reliability.aider, { valid_trials: 2, error_stopped_trials: 1 });
    fs.writeFileSync(provPath, JSON.stringify(prov));
    const stopped = syncPublishedManifests(cloneCheckedIn(), { repoRoot: tmpDir });
    assert.equal(stopped.rejected.length, 1);
    assert.match(stopped.rejected[0].reason, /unfinished error stop\(s\) for "aider" \(1\/2 probe trials\)/);
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

