import { test } from "node:test";
import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import {
  DRIFT_COMMENT_MARKER,
  buildReminderComment,
  detectIssueDrift,
  formatDriftReport,
  hasMatchingDriftComment,
  main,
} from "./gaps-sync.mjs";

test("detectIssueDrift catches open/closed mismatches in both directions and missing issues", () => {
  const gaps = [
    { id: "G-1", title: "Active but closed on GH", status: "open", github_issue: 10, last_verified: "2026-12-15" },
    { id: "G-2", title: "Closed in YAML but open on GH", status: "verified_closed", github_issue: 11, last_verified: "2026-12-15" },
    { id: "G-3", title: "In sync open", status: "in_progress", github_issue: 12, last_verified: "2026-12-15" },
    { id: "G-4", title: "In sync closed", status: "verified_closed", github_issue: 13, last_verified: "2026-12-15" },
    { id: "G-5", title: "Missing issue", status: "parked", github_issue: 99, last_verified: "2026-12-15" },
    { id: "G-6", title: "Unlinked gap", status: "open", last_verified: "2026-12-15" },
  ];
  const issues = new Map([
    [10, { state: "closed" }],
    [11, { state: "open" }],
    [12, { state: "open" }],
    [13, { state: "closed" }],
  ]);

  const findings = detectIssueDrift(gaps, issues);
  assert.equal(findings.length, 3);
  assert.equal(findings[0].gap_id, "G-1");
  assert.equal(findings[0].kind, "issue_closed_but_gap_active");
  assert.equal(findings[1].gap_id, "G-2");
  assert.equal(findings[1].kind, "gap_closed_but_issue_open");
  assert.equal(findings[2].gap_id, "G-5");
  assert.equal(findings[2].kind, "issue_not_found");
});

test("buildReminderComment and hasMatchingDriftComment deduplicate reminder comments", () => {
  const finding = {
    gap_id: "DC-GAP-001",
    title: "Verifier fail-open",
    gap_status: "verified_closed",
    github_issue: 15,
    issue_state: "open",
    kind: /** @type {const} */ ("gap_closed_but_issue_open"),
    message: "`docs/gaps.yaml` marks `DC-GAP-001` as `verified_closed` (verified 2026-12-15), but issue #15 is still `open`.",
  };
  const body = buildReminderComment(finding);
  assert.ok(body.startsWith(DRIFT_COMMENT_MARKER));
  assert.match(body, /never auto-closes issues/);
  assert.equal(hasMatchingDriftComment([{ body: "unrelated" }], finding), false);
  assert.equal(hasMatchingDriftComment([{ body }], finding), true);
});

test("formatDriftReport renders clean and drifted summaries", () => {
  const clean = formatDriftReport("bharathvbcr/DevCouncil", [], 5);
  assert.match(clean, /No drift detected/);

  const drifted = formatDriftReport(
    "bharathvbcr/DevCouncil",
    [
      {
        gap_id: "DC-GAP-001",
        title: "Example",
        gap_status: "verified_closed",
        github_issue: 15,
        issue_state: "open",
        kind: "gap_closed_but_issue_open",
        message: "mismatch",
      },
    ],
    5,
  );
  assert.match(drifted, /Found \*\*1\*\* status mismatch/);
  assert.match(drifted, /\[#15\]\(https:\/\/github\.com\/bharathvbcr\/DevCouncil\/issues\/15\)/);
});

test("main runs offline with --issues-file and honors --fail-on-drift", async () => {
  const root = mkdtempSync(path.join(tmpdir(), "gaps-sync-test-"));
  try {
    mkdirSync(path.join(root, "docs"), { recursive: true });
    writeFileSync(
      path.join(root, "docs", "gaps.yaml"),
      `schema_version: 1
repository: bharathvbcr/Example
gaps:
  - id: EX-1
    title: Already fixed
    status: verified_closed
    owning_loop: loop
    evidence:
      - a.go
    last_verified: "2026-12-15"
    github_issue: 15
`,
    );
    const issuesPath = path.join(root, "issues.json");
    writeFileSync(issuesPath, JSON.stringify([{ number: 15, state: "open" }]));

    // Default read-only run reports drift and exits 0.
    assert.equal(await main(["--root", root, "--issues-file", issuesPath]), 0);
    // --fail-on-drift exits 1 on mismatch.
    assert.equal(await main(["--root", root, "--issues-file", issuesPath, "--fail-on-drift"]), 1);

    // When issue is closed, --fail-on-drift exits 0.
    writeFileSync(issuesPath, JSON.stringify([{ number: 15, state: "closed" }]));
    assert.equal(await main(["--root", root, "--issues-file", issuesPath, "--fail-on-drift"]), 0);
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});
