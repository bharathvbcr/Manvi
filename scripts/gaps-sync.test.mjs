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
  MAX_COMMENTS_PER_RUN,
  driftKey,
  hasMatchingDriftComment,
  main,
  postDriftComments,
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

/** A fake GitHub API: comments per issue, served 100 per page; records POSTs. */
function fakeGitHub(commentsByIssue) {
  const posts = [];
  const methods = [];
  const fetchImpl = async (url, init = {}) => {
    const method = init.method ?? "GET";
    methods.push(method);
    const m = /\/issues\/(\d+)\/comments(?:\?per_page=100&page=(\d+))?$/.exec(url);
    if (!m) return { ok: false, status: 404, json: async () => ({}) };
    const issue = Number(m[1]);
    if (method === "POST") {
      posts.push({ issue, body: JSON.parse(init.body).body });
      return { ok: true, status: 201, json: async () => ({}) };
    }
    const page = Number(m[2] ?? 1);
    const all = commentsByIssue.get(issue) ?? [];
    return { ok: true, status: 200, json: async () => all.slice((page - 1) * 100, page * 100) };
  };
  return { fetchImpl, posts, methods };
}

const finding = (n, kind = "issue_closed_but_gap_active") => ({
  gap_id: `G-${n}`,
  title: "t",
  gap_status: "open",
  github_issue: n,
  issue_state: "closed",
  kind,
  message: `Issue #${n} drifted (${Date.now()})`,
});

test("dedupe reads every comment page and keys on marker + gap id + kind, not wording", async () => {
  const f = finding(7);
  // The earlier reminder is on page 3, and its wording differs from today's.
  const filler = Array.from({ length: 250 }, (_, i) => ({ body: `comment ${i}` }));
  const earlier = { body: `${buildReminderComment({ ...f, message: "older wording" })}` };
  const gh = fakeGitHub(new Map([[7, [...filler, earlier]]]));
  const r = await postDriftComments("o/r", [f], "t", { fetchImpl: gh.fetchImpl, log: () => {} });
  assert.deepEqual(r, { posted: 0, skipped: 1, capped: 0 });
  assert.equal(gh.posts.length, 0);

  // A different kind of drift on the same gap is a different reminder.
  assert.equal(hasMatchingDriftComment([earlier], { ...f, kind: "gap_closed_but_issue_open" }), false);
  assert.ok(buildReminderComment(f).includes(driftKey(f)));
});

test("a run posts at most MAX_COMMENTS_PER_RUN reminders and only ever lists and creates comments", async () => {
  assert.equal(MAX_COMMENTS_PER_RUN, 10);
  const findings = Array.from({ length: 13 }, (_, i) => finding(i + 1));
  const gh = fakeGitHub(new Map());
  const r = await postDriftComments("o/r", findings, "t", { fetchImpl: gh.fetchImpl, log: () => {} });
  assert.deepEqual(r, { posted: 10, skipped: 0, capped: 3 });
  assert.equal(gh.posts.length, 10);
  assert.deepEqual([...new Set(gh.methods)].sort(), ["GET", "POST"]);
  // A caller cannot raise the cap.
  const gh2 = fakeGitHub(new Map());
  const r2 = await postDriftComments("o/r", findings, "t", { fetchImpl: gh2.fetchImpl, maxComments: 50, log: () => {} });
  assert.equal(r2.posted, 10);
});

test("the summary reports stale entries as a warning", () => {
  const report = formatDriftReport("o/r", [], 0, ["G-1: last_verified (2026-01-01) is 400 days old, exceeding freshness window of 90 days"]);
  assert.match(report, /\*\*Warning:\*\* 1 gap\(s\) are past their freshness window/);
  assert.match(report, /G-1: last_verified/);
});
