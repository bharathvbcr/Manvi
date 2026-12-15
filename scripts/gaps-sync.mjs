#!/usr/bin/env node
/**
 * Reconciles docs/gaps.yaml entries against GitHub issue states.
 *
 * Read-only by default; with --comment, posts a deduplicated reminder comment
 * on drifted issues and NEVER closes or edits issues automatically.
 *
 * Usage:
 *   node scripts/gaps-sync.mjs [--root dir] [--issues-file path] [--json] [--comment] [--fail-on-drift]
 */
import { appendFileSync, existsSync, readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { parseGapsYaml, validateGapsData } from "./render-gaps.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

export const DRIFT_COMMENT_MARKER = "<!-- gaps-sync:drift:v1 -->";

/**
 * @typedef {{
 *   gap_id: string,
 *   title: string,
 *   gap_status: string,
 *   github_issue: number,
 *   issue_state: string,
 *   kind: "issue_closed_but_gap_active" | "gap_closed_but_issue_open" | "issue_not_found",
 *   message: string,
 * }} DriftFinding
 */

/**
 * Compare gaps with `github_issue` against a map of issue number -> `{ state, title?, html_url? }`.
 *
 * @param {Array<{ id: string, title: string, status: string, github_issue?: number, last_verified: string }>} gaps
 * @param {Map<number, { state: string, title?: string, html_url?: string }>} issuesByNumber
 * @returns {DriftFinding[]}
 */
export function detectIssueDrift(gaps, issuesByNumber) {
  /** @type {DriftFinding[]} */
  const findings = [];
  const linked = gaps
    .filter((g) => typeof g.github_issue === "number")
    .sort((a, b) => a.id.localeCompare(b.id, "en"));

  for (const gap of linked) {
    const issueNum = /** @type {number} */ (gap.github_issue);
    const issue = issuesByNumber.get(issueNum);
    if (!issue) {
      findings.push({
        gap_id: gap.id,
        title: gap.title,
        gap_status: gap.status,
        github_issue: issueNum,
        issue_state: "missing",
        kind: "issue_not_found",
        message: `Gap \`${gap.id}\` (${gap.status}) references issue #${issueNum}, which was not found.`,
      });
      continue;
    }

    const issueState = String(issue.state || "").toLowerCase();
    const gapClosed = gap.status === "verified_closed";

    if (!gapClosed && issueState === "closed") {
      findings.push({
        gap_id: gap.id,
        title: gap.title,
        gap_status: gap.status,
        github_issue: issueNum,
        issue_state: issueState,
        kind: "issue_closed_but_gap_active",
        message: `Issue #${issueNum} is \`closed\` on GitHub, but \`docs/gaps.yaml\` entry \`${gap.id}\` is still \`${gap.status}\`.`,
      });
    } else if (gapClosed && issueState === "open") {
      findings.push({
        gap_id: gap.id,
        title: gap.title,
        gap_status: gap.status,
        github_issue: issueNum,
        issue_state: issueState,
        kind: "gap_closed_but_issue_open",
        message: `\`docs/gaps.yaml\` marks \`${gap.id}\` as \`verified_closed\` (verified ${gap.last_verified}), but issue #${issueNum} is still \`open\`.`,
      });
    }
  }

  return findings;
}

/**
 * Format a human-readable Markdown drift report.
 *
 * @param {string} repository
 * @param {DriftFinding[]} findings
 * @param {number} linkedCount
 * @returns {string}
 */
export function formatDriftReport(repository, findings, linkedCount) {
  const lines = [
    `## Gap Registry Issue Sync — \`${repository}\``,
    "",
    `Checked **${linkedCount}** gap(s) linked to GitHub issues.`,
  ];
  if (findings.length === 0) {
    lines.push("", "No drift detected between `docs/gaps.yaml` and linked GitHub issues.");
    return `${lines.join("\n")}\n`;
  }

  lines.push(
    "",
    `Found **${findings.length}** status mismatch(es):`,
    "",
    "| Gap ID | `docs/gaps.yaml` | GitHub Issue | Issue State | Detail |",
    "|---|---|---|---|---|",
  );
  for (const f of findings) {
    lines.push(
      `| \`${f.gap_id}\` | \`${f.gap_status}\` | [#${f.github_issue}](https://github.com/${repository}/issues/${f.github_issue}) | \`${f.issue_state}\` | ${f.message} |`,
    );
  }
  lines.push(
    "",
    "_This check is read-only / comment-only and never auto-closes issues without maintainer confirmation._",
  );
  return `${lines.join("\n")}\n`;
}

/**
 * Build the deduplicated reminder comment body for a single drift finding.
 *
 * @param {DriftFinding} finding
 * @returns {string}
 */
export function buildReminderComment(finding) {
  const action =
    finding.kind === "gap_closed_but_issue_open"
      ? "If the fix is confirmed on `main`, please close this issue or update `docs/gaps.yaml` if follow-up work remains."
      : "Please update `docs/gaps.yaml` (and re-run `node scripts/render-gaps.mjs`) or reopen this issue if the gap is still active.";
  return [
    DRIFT_COMMENT_MARKER,
    `**Gap registry sync notice (\`${finding.gap_id}\`)**`,
    "",
    finding.message,
    "",
    action,
    "",
    "_Posted automatically by `gaps-sync.yml` (comment-only; never auto-closes issues)._",
  ].join("\n");
}

/**
 * Check whether an issue already has an identical drift reminder comment.
 *
 * @param {Array<{ body?: string }>} comments
 * @param {DriftFinding} finding
 * @returns {boolean}
 */
export function hasMatchingDriftComment(comments, finding) {
  const expected = buildReminderComment(finding);
  return comments.some((c) => typeof c.body === "string" && c.body.trim() === expected.trim());
}

/**
 * Fetch a single GitHub issue via the REST API.
 * @param {string} repository
 * @param {number} issueNumber
 * @param {string} token
 * @returns {Promise<{ state: string, title?: string, html_url?: string } | null>}
 */
async function fetchGitHubIssue(repository, issueNumber, token) {
  const url = `https://api.github.com/repos/${repository}/issues/${issueNumber}`;
  const res = await fetch(url, {
    headers: {
      Accept: "application/vnd.github+json",
      Authorization: `Bearer ${token}`,
      "User-Agent": "gaps-sync",
      "X-GitHub-Api-Version": "2022-11-28",
    },
  });
  if (res.status === 404) return null;
  if (!res.ok) {
    throw new Error(`GitHub API GET ${url} failed with HTTP ${res.status}`);
  }
  const body = await res.json();
  return { state: body.state, title: body.title, html_url: body.html_url };
}

/**
 * Post a deduplicated reminder comment on a drifted GitHub issue (never closes).
 * @param {string} repository
 * @param {DriftFinding} finding
 * @param {string} token
 * @returns {Promise<"posted" | "skipped_duplicate">}
 */
async function postReminderComment(repository, finding, token) {
  const baseHeaders = {
    Accept: "application/vnd.github+json",
    Authorization: `Bearer ${token}`,
    "User-Agent": "gaps-sync",
    "X-GitHub-Api-Version": "2022-11-28",
  };
  const listUrl = `https://api.github.com/repos/${repository}/issues/${finding.github_issue}/comments?per_page=100`;
  const listRes = await fetch(listUrl, { headers: baseHeaders });
  if (!listRes.ok) {
    throw new Error(`GitHub API GET ${listUrl} failed with HTTP ${listRes.status}`);
  }
  const comments = await listRes.json();
  if (Array.isArray(comments) && hasMatchingDriftComment(comments, finding)) {
    return "skipped_duplicate";
  }

  const postUrl = `https://api.github.com/repos/${repository}/issues/${finding.github_issue}/comments`;
  const postRes = await fetch(postUrl, {
    method: "POST",
    headers: { ...baseHeaders, "Content-Type": "application/json" },
    body: JSON.stringify({ body: buildReminderComment(finding) }),
  });
  if (!postRes.ok) {
    throw new Error(`GitHub API POST ${postUrl} failed with HTTP ${postRes.status}`);
  }
  return "posted";
}

/**
 * @param {string[]} argv
 */
function parseArgs(argv) {
  const out = {
    root: REPO_ROOT,
    issuesFile: "",
    json: false,
    comment: false,
    failOnDrift: false,
    help: false,
  };
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg === "--help" || arg === "-h") out.help = true;
    else if (arg === "--root") out.root = path.resolve(argv[++i] || "");
    else if (arg === "--issues-file") out.issuesFile = path.resolve(argv[++i] || "");
    else if (arg === "--json") out.json = true;
    else if (arg === "--comment") out.comment = true;
    else if (arg === "--fail-on-drift") out.failOnDrift = true;
    else throw new Error(`unknown argument: ${arg}`);
  }
  return out;
}

/**
 * @param {string[]} argv
 * @returns {Promise<number>}
 */
export async function main(argv = process.argv.slice(2)) {
  let args;
  try {
    args = parseArgs(argv);
  } catch (err) {
    console.error(`gaps-sync: ${err instanceof Error ? err.message : String(err)}`);
    return 2;
  }
  if (args.help) {
    console.log(
      "usage: gaps-sync.mjs [--root dir] [--issues-file path] [--json] [--comment] [--fail-on-drift]",
    );
    return 0;
  }

  const yamlPath = path.join(args.root, "docs", "gaps.yaml");
  if (!existsSync(yamlPath)) {
    console.error(`gaps-sync: missing ${yamlPath}`);
    return 1;
  }
  let parsed;
  try {
    parsed = parseGapsYaml(readFileSync(yamlPath, "utf8"));
  } catch (err) {
    console.error(`gaps-sync: ${err instanceof Error ? err.message : String(err)}`);
    return 1;
  }
  const schemaErrors = validateGapsData(parsed);
  if (schemaErrors.length > 0) {
    for (const e of schemaErrors) console.error(`gaps-sync: ${e}`);
    return 1;
  }

  const data = /** @type {any} */ (parsed);
  const repository = process.env.GITHUB_REPOSITORY || data.repository;
  const linked = data.gaps.filter((/** @type {any} */ g) => typeof g.github_issue === "number");
  /** @type {Map<number, { state: string, title?: string, html_url?: string }>} */
  const issuesByNumber = new Map();

  if (args.issuesFile) {
    const raw = JSON.parse(readFileSync(args.issuesFile, "utf8"));
    const list = Array.isArray(raw) ? raw : [];
    for (const item of list) {
      if (typeof item?.number === "number") {
        issuesByNumber.set(item.number, {
          state: item.state,
          title: item.title,
          html_url: item.html_url,
        });
      }
    }
  } else {
    const token = process.env.GITHUB_TOKEN || "";
    if (!token && linked.length > 0) {
      console.error("gaps-sync: GITHUB_TOKEN is required when --issues-file is not provided");
      return 2;
    }
    const uniqueNumbers = [...new Set(linked.map((/** @type {any} */ g) => g.github_issue))];
    for (const num of uniqueNumbers) {
      const issue = await fetchGitHubIssue(repository, num, token);
      if (issue) issuesByNumber.set(num, issue);
    }
  }

  const findings = detectIssueDrift(data.gaps, issuesByNumber);

  if (args.comment && !args.issuesFile) {
    const token = process.env.GITHUB_TOKEN || "";
    for (const f of findings) {
      if (f.kind === "issue_not_found") continue;
      const result = await postReminderComment(repository, f, token);
      console.error(`gaps-sync: issue #${f.github_issue} (${f.gap_id}): ${result}`);
    }
  }

  const report = formatDriftReport(repository, findings, linked.length);
  if (process.env.GITHUB_STEP_SUMMARY) {
    appendFileSync(process.env.GITHUB_STEP_SUMMARY, `${report}\n`);
  }
  if (args.json) {
    console.log(JSON.stringify({ repository, linked: linked.length, findings }, null, 2));
  } else {
    process.stdout.write(report);
  }

  if (args.failOnDrift && findings.length > 0) return 1;
  return 0;
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  main().then((code) => process.exit(code));
}
