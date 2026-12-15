import { test } from "node:test";
import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import {
  GENERATED_MARKER,
  extractEvidenceFilePath,
  loadAndValidateGaps,
  main,
  parseGapsYaml,
  parseIsoDate,
  renderGapsMarkdown,
  validateEvidencePaths,
  validateFreshness,
  validateGapsData,
  validateVerifyExpectedGaps,
} from "./render-gaps.mjs";

function makeTempRepo(yamlText, files = {}) {
  const root = mkdtempSync(path.join(tmpdir(), "render-gaps-test-"));
  mkdirSync(path.join(root, "docs"), { recursive: true });
  writeFileSync(
    path.join(root, "docs", "gaps.schema.json"),
    JSON.stringify({ $schema: "https://json-schema.org/draft/2020-12/schema", type: "object" }),
  );
  writeFileSync(path.join(root, "docs", "gaps.yaml"), yamlText);
  for (const [rel, content] of Object.entries(files)) {
    const full = path.join(root, rel);
    mkdirSync(path.dirname(full), { recursive: true });
    writeFileSync(full, content);
  }
  return root;
}

const VALID_YAML = `# Sample registry
schema_version: 1
repository: bharathvbcr/Example
freshness_days: 90
gaps:
  - id: EX-GAP-002
    title: "Second gap: with colon"
    status: open
    owning_loop: autonomous-loop
    evidence:
      - src/alpha.go:L10-L25
      - TestAlphaBehavior
    last_verified: "2026-12-01"
    github_issue: 42
    notes: "Needs follow-up."
  - id: EX-GAP-001
    title: First closed gap
    status: verified_closed
    owning_loop: verifier-loop
    evidence:
      - src/beta.rs::check_beta
    last_verified: "2026-01-15"
    github_issue: 7
`;

test("parseGapsYaml parses structured YAML with comments, colons, and lists", () => {
  const parsed = parseGapsYaml(VALID_YAML);
  assert.equal(parsed.schema_version, 1);
  assert.equal(parsed.repository, "bharathvbcr/Example");
  assert.equal(parsed.freshness_days, 90);
  assert.equal(Array.isArray(parsed.gaps), true);
  assert.equal(parsed.gaps.length, 2);
  assert.equal(parsed.gaps[0].id, "EX-GAP-002");
  assert.equal(parsed.gaps[0].title, "Second gap: with colon");
  assert.deepEqual(parsed.gaps[0].evidence, ["src/alpha.go:L10-L25", "TestAlphaBehavior"]);
  assert.equal(parsed.gaps[0].github_issue, 42);
  assert.equal(parsed.gaps[1].last_verified, "2026-01-15");
});

test("parseGapsYaml rejects tabs and malformed syntax", () => {
  assert.throws(() => parseGapsYaml("schema_version: 1\n\trepository: a/b\n"), /tabs are not allowed/);
  assert.throws(() => parseGapsYaml("schema_version: 1\nrepository: \"unterminated\n"), /unterminated double-quoted/);
  assert.throws(() => parseGapsYaml("schema_version: 1\nnot-a-mapping\n"), /expected 'key: value'/);
});

test("validateGapsData accepts valid data and catches schema violations", () => {
  const parsed = parseGapsYaml(VALID_YAML);
  assert.deepEqual(validateGapsData(parsed), []);

  const bad = parseGapsYaml(`schema_version: 2
repository: invalid-repo
gaps:
  - id: bad id
    title: ""
    status: unknown_state
    owning_loop: ""
    evidence: []
    last_verified: "2026-02-30"
    github_issue: 0
    extra_key: nope
`);
  const errs = validateGapsData(bad);
  assert.ok(errs.some((e) => e.includes("schema_version")));
  assert.ok(errs.some((e) => e.includes("repository")));
  assert.ok(errs.some((e) => e.includes("id must match")));
  assert.ok(errs.some((e) => e.includes("title must be a non-empty")));
  assert.ok(errs.some((e) => e.includes("status must be one of")));
  assert.ok(errs.some((e) => e.includes("owning_loop")));
  assert.ok(errs.some((e) => e.includes("evidence must be a non-empty")));
  assert.ok(errs.some((e) => e.includes("last_verified")));
  assert.ok(errs.some((e) => e.includes("github_issue")));
  assert.ok(errs.some((e) => e.includes("unknown property")));
});

test("validateGapsData rejects duplicate gap IDs", () => {
  const dup = parseGapsYaml(`schema_version: 1
repository: bharathvbcr/Example
gaps:
  - id: DUP-1
    title: One
    status: open
    owning_loop: loop
    evidence:
      - a.go
    last_verified: "2026-12-01"
  - id: DUP-1
    title: Two
    status: parked
    owning_loop: loop
    evidence:
      - b.go
    last_verified: "2026-12-01"
`);
  const errs = validateGapsData(dup);
  assert.ok(errs.some((e) => e.includes("duplicate gap id")));
});

test("parseIsoDate validates real calendar dates", () => {
  assert.notEqual(parseIsoDate("2026-12-15"), null);
  assert.equal(parseIsoDate("2026-02-29"), null);
  assert.equal(parseIsoDate("2024-02-29") !== null, true);
  assert.equal(parseIsoDate("2026-13-01"), null);
});

test("extractEvidenceFilePath distinguishes file paths from test names", () => {
  assert.equal(extractEvidenceFilePath("src/alpha.go:L10-L25"), "src/alpha.go");
  assert.equal(extractEvidenceFilePath("rust/foo/src/lib.rs::MySymbol"), "rust/foo/src/lib.rs");
  assert.equal(extractEvidenceFilePath("verify.sh"), "verify.sh");
  assert.equal(extractEvidenceFilePath("TestOpenB31Settle*"), null);
  assert.equal(
    extractEvidenceFilePath("github.com/bharathvbcr/Manvi/manvi/agent.TestOpenB31SettleMergeDecodingKeepsUnknownKinds"),
    null,
  );
});

test("validateEvidencePaths catches missing files and accepts existing files", () => {
  const root = makeTempRepo(VALID_YAML, {
    "src/alpha.go": "package src\n",
  });
  try {
    const parsed = /** @type {any} */ (parseGapsYaml(VALID_YAML));
    const errs = validateEvidencePaths(parsed.gaps, root);
    assert.equal(errs.length, 1);
    assert.match(errs[0], /src\/beta\.rs/);
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});

test("validateFreshness enforces expiry on active gaps but not verified_closed", () => {
  const parsed = /** @type {any} */ (parseGapsYaml(VALID_YAML));
  // 2026-12-15: EX-GAP-002 (2026-12-01) is 14 days old (ok); EX-GAP-001 (2026-01-15) is verified_closed (exempt).
  assert.deepEqual(validateFreshness(parsed, { today: "2026-12-15" }), []);

  // 2027-04-01: EX-GAP-002 (2026-12-01) is 121 days old (> 90) -> fails!
  const expired = validateFreshness(parsed, { today: "2027-04-01" });
  assert.equal(expired.length, 1);
  assert.match(expired[0], /EX-GAP-002.*exceeding freshness window/);

  // Future date fails.
  const future = validateFreshness(parsed, { today: "2026-11-01" });
  assert.equal(future.length, 1);
  assert.match(future[0], /in the future/);
});

test("validateVerifyExpectedGaps catches uncovered CI gate gaps and tracked skips", () => {
  const root = makeTempRepo(VALID_YAML, {
    "src/alpha.go": "package src\n",
    "src/beta.rs": "fn check_beta() {}\n",
    "scripts/verify-expected-gaps.json": JSON.stringify({
      gaps: [{ text: "dc-parity not available" }],
      skips: [
        {
          test: "github.com/bharathvbcr/Manvi/manvi/agent.TestOpenB31SettleX",
          why: "Known-open (card ft-efcfd01a)",
        },
        {
          test: "github.com/bharathvbcr/Manvi/manvi/session.TestSaveKillChild",
          why: "A re-exec helper, not a test of its own",
        },
      ],
    }),
  });
  try {
    const parsed = /** @type {any} */ (parseGapsYaml(VALID_YAML));
    const errs = validateVerifyExpectedGaps(parsed.gaps, root);
    assert.equal(errs.length, 2);
    assert.ok(errs.some((e) => e.includes("dc-parity not available")));
    assert.ok(errs.some((e) => e.includes("TestOpenB31SettleX")));

    // Cover both via verify_gaps and re-check.
    parsed.gaps[0].verify_gaps = [
      "dc-parity not available",
      "github.com/bharathvbcr/Manvi/manvi/agent.TestOpenB31SettleX",
    ];
    assert.deepEqual(validateVerifyExpectedGaps(parsed.gaps, root), []);
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});

test("renderGapsMarkdown is deterministic and main --check detects drift", () => {
  const root = makeTempRepo(VALID_YAML, {
    "src/alpha.go": "package src\n",
    "src/beta.rs": "fn check_beta() {}\n",
  });
  try {
    const { data, errors } = loadAndValidateGaps(root, { today: "2026-12-15" });
    assert.deepEqual(errors, []);
    const first = renderGapsMarkdown(data);
    const second = renderGapsMarkdown(data);
    assert.equal(first, second);
    assert.ok(first.startsWith(GENERATED_MARKER));
    assert.match(first, /## Open \(1\)/);
    assert.match(first, /## Verified Closed \(1\)/);
    assert.match(first, /\[#42\]\(https:\/\/github\.com\/bharathvbcr\/Example\/issues\/42\)/);

    // Missing docs/gaps.md fails --check.
    assert.equal(main(["--check", "--root", root, "--today", "2026-12-15"]), 1);

    // Render writes docs/gaps.md and --check passes.
    assert.equal(main(["--root", root, "--today", "2026-12-15"]), 0);
    assert.equal(readFileSync(path.join(root, "docs", "gaps.md"), "utf8"), first);
    assert.equal(main(["--check", "--root", root, "--today", "2026-12-15"]), 0);

    // Hand-editing docs/gaps.md fails --check.
    writeFileSync(path.join(root, "docs", "gaps.md"), `${first}\nmanual edit\n`);
    assert.equal(main(["--check", "--root", root, "--today", "2026-12-15"]), 1);
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});

test("an aged last_verified is a warning: --check still passes on an untouched tree", () => {
  const root = makeTempRepo(VALID_YAML, {
    "src/alpha.go": "package src\n",
    "src/beta.rs": "fn check_beta() {}\n",
  });
  try {
    assert.equal(main(["--root", root, "--today", "2026-12-15"]), 0);
    // Long past every 90-day window: the registry asks to be re-checked, and
    // the gate does not turn red on a calendar date.
    const { errors, warnings } = loadAndValidateGaps(root, { today: "2027-06-01" });
    assert.deepEqual(errors, []);
    assert.ok(warnings.some((w) => /exceeding freshness window/.test(w)), JSON.stringify(warnings));
    assert.equal(main(["--check", "--root", root, "--today", "2027-06-01"]), 0);
    // A malformed --today is still an error.
    assert.equal(main(["--check", "--root", root, "--today", "not-a-date"]), 1);
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});
