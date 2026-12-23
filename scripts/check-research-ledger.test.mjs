import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { describe, it } from "node:test";
import {
  checkResearchLedger,
  expectedStudyPathForFlag,
  parseCargoFeatures,
  validateStudyDocument,
} from "./check-research-ledger.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const REAL_SCHEMA = readFileSync(path.join(REPO_ROOT, "contracts", "research-ledger.schema.json"), "utf8");

function validStudyMarkdown(title = "Sample Study") {
  return [
    `# ${title}`,
    "",
    "## Pre-stated hypothesis",
    "Prototype improves turn latency by 10%.",
    "",
    "## Refuting result",
    "Parity fixtures fail or latency regresses.",
    "",
    "## Baseline comparison",
    "Compared against default Manvi agent loop.",
    "",
    "## Decision",
    "Active evaluation.",
    "",
    "## Owning-loop handover spec",
    "Owned by manvi-agent-loop.",
    "",
  ].join("\n");
}

function makeFixture(entries = []) {
  const dir = mkdtempSync(path.join(tmpdir(), "manvi-research-ledger-"));
  mkdirSync(path.join(dir, "contracts"), { recursive: true });
  mkdirSync(path.join(dir, "docs", "research"), { recursive: true });
  writeFileSync(path.join(dir, "contracts", "research-ledger.schema.json"), REAL_SCHEMA);
  writeFileSync(
    path.join(dir, "docs", "research", "ledger.json"),
    JSON.stringify({ schema_version: 1, repository: "Manvi", entries }, null, 2),
  );
  return dir;
}

describe("Manvi check-research-ledger", () => {
  it("passes on the real Manvi repository with zero unlinked experimental flags", () => {
    const res = checkResearchLedger(REPO_ROOT);
    assert.deepEqual(res.errors, []);
  });

  it("reports zero scanned flags on an empty fixture", () => {
    const dir = makeFixture([]);
    try {
      const res = checkResearchLedger(dir);
      assert.deepEqual(res.errors, []);
      assert.equal(res.scannedFlags, 0);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("fails with the missing docs/research/<topic>.md path when an unregistered MANVI_EXP_* env var is added to Go", () => {
    const dir = makeFixture([]);
    try {
      mkdirSync(path.join(dir, "manvi", "agent"), { recursive: true });
      writeFileSync(
        path.join(dir, "manvi", "agent", "policy.go"),
        'package agent\nimport "os"\nfunc f() bool { return os.Getenv("MANVI_EXP_ADAPTIVE_COMPACT") == "1" }\n',
      );
      const res = checkResearchLedger(dir);
      const joined = res.errors.join("\n");
      assert.match(joined, /MANVI_EXP_ADAPTIVE_COMPACT/);
      assert.match(joined, /docs\/research\/adaptive-compact\.md/);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("fails with the missing docs/research/<topic>.md path when an unregistered Cargo exp-* feature is declared", () => {
    const dir = makeFixture([]);
    try {
      mkdirSync(path.join(dir, "native", "crates", "manvi-desktop"), { recursive: true });
      writeFileSync(
        path.join(dir, "native", "crates", "manvi-desktop", "Cargo.toml"),
        '[package]\nname = "manvi-desktop"\n\n[features]\ndefault = []\nexp-vision-cache = []\n',
      );
      const res = checkResearchLedger(dir);
      const joined = res.errors.join("\n");
      assert.match(joined, /exp-vision-cache/);
      assert.match(joined, /docs\/research\/vision-cache\.md/);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("rejects enabling any exp-* feature in Cargo default features", () => {
    const parsed = parseCargoFeatures('[features]\ndefault = ["exp-vision-cache"]\nexp-vision-cache = []\n');
    assert.deepEqual(parsed.defaultExpFeatures, ["exp-vision-cache"]);

    const dir = makeFixture([
      {
        study_id: "vision-cache",
        repository: "Manvi",
        flag_name: "exp-vision-cache",
        flag_kind: "cargo_feature",
        status: "active",
        hypothesis_summary: "Cache vision embeddings.",
        owning_loop: "manvi-desktop",
        study_path: "docs/research/vision-cache.md",
      },
    ]);
    try {
      writeFileSync(path.join(dir, "docs", "research", "vision-cache.md"), validStudyMarkdown());
      mkdirSync(path.join(dir, "native", "crates", "manvi-desktop"), { recursive: true });
      writeFileSync(
        path.join(dir, "native", "crates", "manvi-desktop", "Cargo.toml"),
        '[package]\nname = "manvi-desktop"\n\n[features]\ndefault = ["exp-vision-cache"]\nexp-vision-cache = []\n',
      );
      const res = checkResearchLedger(dir);
      assert.ok(res.errors.some((e) => e.includes("default features must not enable") && e.includes("exp-vision-cache")));
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("passes when an active MANVI_EXP_* flag has a valid study and fails if dangling after adopt", () => {
    const entries = [
      {
        study_id: "adaptive-compact",
        repository: "Manvi",
        flag_name: "MANVI_EXP_ADAPTIVE_COMPACT",
        flag_kind: "env",
        status: "active",
        hypothesis_summary: "Adaptive context compaction.",
        owning_loop: "manvi-agent-loop",
        study_path: "docs/research/adaptive-compact.md",
      },
    ];
    const dir = makeFixture(entries);
    try {
      writeFileSync(path.join(dir, "docs", "research", "adaptive-compact.md"), validStudyMarkdown());
      mkdirSync(path.join(dir, "manvi", "agent"), { recursive: true });
      writeFileSync(
        path.join(dir, "manvi", "agent", "policy.go"),
        'package agent\nimport "os"\nfunc f() bool { return os.Getenv("MANVI_EXP_ADAPTIVE_COMPACT") == "1" }\n',
      );
      assert.deepEqual(checkResearchLedger(dir).errors, []);

      entries[0].status = "adopt";
      writeFileSync(
        path.join(dir, "docs", "research", "ledger.json"),
        JSON.stringify({ schema_version: 1, repository: "Manvi", entries }, null, 2),
      );
      const adopted = checkResearchLedger(dir);
      assert.ok(adopted.errors.some((e) => e.includes("dangling experimental") && e.includes("MANVI_EXP_ADAPTIVE_COMPACT")));

      writeFileSync(path.join(dir, "manvi", "agent", "policy.go"), "package agent\nfunc f() bool { return true }\n");
      assert.deepEqual(checkResearchLedger(dir).errors, []);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("rejects study documents missing required sections", () => {
    const errs = validateStudyDocument("# Incomplete\n\n## Pre-stated hypothesis\nOnly one.\n", "docs/research/x.md");
    assert.ok(errs.some((e) => e.includes("Refuting result")));
    assert.equal(expectedStudyPathForFlag("MANVI_EXP_TURN_POLICY"), "docs/research/turn-policy.md");
  });

  it("recognizes single-quoted TOML keys and values in Cargo features", () => {
    const parsed = parseCargoFeatures("[features]\ndefault = ['exp-cache']\n'exp-cache' = []\n");
    assert.deepEqual(parsed.expFeatures, ["exp-cache"]);
    assert.deepEqual(parsed.defaultExpFeatures, ["exp-cache"]);
  });

  it("rejects transitive default-feature activation of exp-* features", () => {
    const parsed = parseCargoFeatures(
      [
        "[features]",
        'default = ["stable"]',
        'stable = ["intermediate"]',
        "intermediate = ['exp-cache']",
        "'exp-cache' = []",
      ].join("\n"),
    );
    assert.deepEqual(parsed.expFeatures, ["exp-cache"]);
    assert.deepEqual(parsed.defaultExpFeatures, ["exp-cache"]);

    const dir = makeFixture([
      {
        study_id: "cache",
        repository: "Manvi",
        flag_name: "exp-cache",
        flag_kind: "cargo_feature",
        status: "active",
        hypothesis_summary: "Cache results.",
        owning_loop: "manvi-desktop",
        study_path: "docs/research/cache.md",
      },
    ]);
    try {
      writeFileSync(path.join(dir, "docs", "research", "cache.md"), validStudyMarkdown());
      mkdirSync(path.join(dir, "native", "crates", "manvi-desktop"), { recursive: true });
      writeFileSync(
        path.join(dir, "native", "crates", "manvi-desktop", "Cargo.toml"),
        '[package]\nname = "manvi-desktop"\n\n[features]\ndefault = ["stable"]\nstable = ["exp-cache"]\nexp-cache = []\n',
      );
      const res = checkResearchLedger(dir);
      assert.ok(res.errors.some((e) => e.includes("default features must not enable") && e.includes("exp-cache")));
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("scans hosttelemetry Go sources for unregistered MANVI_EXP_* flags", () => {
    const dir = makeFixture([]);
    try {
      mkdirSync(path.join(dir, "hosttelemetry"), { recursive: true });
      writeFileSync(
        path.join(dir, "hosttelemetry", "trace.go"),
        'package hosttelemetry\nimport "os"\nfunc trace() bool { return os.Getenv("MANVI_EXP_TRACE") == "1" }\n',
      );
      const res = checkResearchLedger(dir);
      const joined = res.errors.join("\n");
      assert.match(joined, /MANVI_EXP_TRACE/);
      assert.match(joined, /docs\/research\/trace\.md/);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("returns a validation error without throwing when ledger.json is null", () => {
    const dir = makeFixture([]);
    try {
      writeFileSync(path.join(dir, "docs", "research", "ledger.json"), "null\n");
      const res = checkResearchLedger(dir);
      assert.ok(res.errors.some((e) => e.includes("must be a JSON object")));
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("fails when an unregistered //go:build research_* tag is added to Go", () => {
    const dir = makeFixture([]);
    try {
      mkdirSync(path.join(dir, "manvi", "agents"), { recursive: true });
      writeFileSync(
        path.join(dir, "manvi", "agents", "exp.go"),
        "//go:build research_speculative_plan\n\npackage agents\n",
      );
      const res = checkResearchLedger(dir);
      const joined = res.errors.join("\n");
      assert.match(joined, /research_speculative_plan/);
      assert.match(joined, /docs\/research\/speculative-plan\.md/);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("fails when an unregistered *_RESEARCH_* env var is added to Go or Rust", () => {
    const dir = makeFixture([]);
    try {
      mkdirSync(path.join(dir, "manvi", "agents"), { recursive: true });
      writeFileSync(
        path.join(dir, "manvi", "agents", "exp.go"),
        'package agents\nimport "os"\nfunc f() bool { return os.Getenv("MANVI_RESEARCH_FOO_BAR") == "1" }\n',
      );
      const res = checkResearchLedger(dir);
      const joined = res.errors.join("\n");
      assert.match(joined, /MANVI_RESEARCH_FOO_BAR/);
      assert.match(joined, /docs\/research\/foo-bar\.md/);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("accepts a registered //go:build research_* alias and flags it as dangling after drop", () => {
    const entries = [
      {
        study_id: "speculative-plan",
        repository: "Manvi",
        flag_name: "MANVI_EXP_SPECULATIVE_PLAN",
        flag_kind: "env",
        status: "iterate",
        hypothesis_summary: "Speculative planning.",
        owning_loop: "manvi-agent-routing",
        study_path: "docs/research/speculative-plan.md",
        aliases: ["research_speculative_plan"],
      },
    ];
    const dir = makeFixture(entries);
    try {
      writeFileSync(path.join(dir, "docs", "research", "speculative-plan.md"), validStudyMarkdown());
      mkdirSync(path.join(dir, "manvi", "agents"), { recursive: true });
      writeFileSync(
        path.join(dir, "manvi", "agents", "exp.go"),
        '//go:build research_speculative_plan\n\npackage agents\nimport "os"\nfunc f() bool { return os.Getenv("MANVI_EXP_SPECULATIVE_PLAN") == "1" }\n',
      );
      assert.deepEqual(checkResearchLedger(dir).errors, []);

      entries[0].status = "drop";
      writeFileSync(
        path.join(dir, "docs", "research", "ledger.json"),
        JSON.stringify({ schema_version: 1, repository: "Manvi", entries }, null, 2),
      );
      const dropped = checkResearchLedger(dir);
      assert.ok(dropped.errors.some((e) => e.includes("dangling experimental go_build_tag") && e.includes("research_speculative_plan")));
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("fails when an iterate or active env flag has zero references in non-test production sources", () => {
    const entries = [
      {
        study_id: "claim-verification",
        repository: "Manvi",
        flag_name: "MANVI_EXP_CLAIM_VERIFY",
        flag_kind: "env",
        status: "iterate",
        hypothesis_summary: "Verify agent claims against signed receipts.",
        owning_loop: "manvi-verify",
        study_path: "docs/research/claim-verification.md",
      },
    ];
    const dir = makeFixture(entries);
    try {
      writeFileSync(path.join(dir, "docs", "research", "claim-verification.md"), validStudyMarkdown());
      mkdirSync(path.join(dir, "manvi", "tools"), { recursive: true });
      // Reference only in a _test.go file must still fail.
      writeFileSync(
        path.join(dir, "manvi", "tools", "claim_verify_test.go"),
        'package tools\nimport "os"\nfunc f() bool { return os.Getenv("MANVI_EXP_CLAIM_VERIFY") == "1" }\n',
      );
      const missingIterate = checkResearchLedger(dir);
      assert.ok(
        missingIterate.errors.some(
          (e) => e.includes("MANVI_EXP_CLAIM_VERIFY") && e.includes("zero references in non-test production source files"),
        ),
      );

      // Same for status: "active".
      entries[0].status = "active";
      writeFileSync(
        path.join(dir, "docs", "research", "ledger.json"),
        JSON.stringify({ schema_version: 1, repository: "Manvi", entries }, null, 2),
      );
      const missingActive = checkResearchLedger(dir);
      assert.ok(
        missingActive.errors.some(
          (e) => e.includes("MANVI_EXP_CLAIM_VERIFY") && e.includes("zero references in non-test production source files"),
        ),
      );

      // Adding a non-test production Go reference makes it pass.
      writeFileSync(
        path.join(dir, "manvi", "tools", "claim_verify.go"),
        'package tools\nimport "os"\nfunc ClaimVerifyEnabled() bool { return os.Getenv("MANVI_EXP_CLAIM_VERIFY") == "1" }\n',
      );
      assert.deepEqual(checkResearchLedger(dir).errors, []);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });
});
