#!/usr/bin/env node
/**
 * Reconciles docs/gaps.yaml entries against GitHub issue states.
 *
 * Read-only by default; with --comment, posts a deduplicated reminder comment
 * on drifted issues, at most MAX_COMMENTS_PER_RUN per run, and NEVER closes,
 * edits or labels issues. A gap whose last_verified has aged past its freshness
 * window is reported in the summary as a warning.
 *
 * Usage:
 *   node scripts/gaps-sync.mjs [--root dir] [--issues-file path] [--json] [--comment] [--fail-on-drift]
 */
import { appendFileSync, existsSync, readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { parseGapsYaml, validateFreshness, validateGapsData } from "./render-gaps.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

export const DRIFT_COMMENT_MARKER = "<!-- gaps-sync:drift:v1 -->";

/** The most reminder comments one run may post, across all issues. */
export const MAX_COMMENTS_PER_RUN = 10;

/** Pages of an issue's comments read before dedupe gives up (100 per page). */
export const MAX_COMMENT_PAGES = 50;

/**
 * The dedupe key a reminder carries: marker + gap id + drift kind. A reminder
 * for the same gap and the same kind of drift is not posted twice, however its
 * wording or the issue state text changes between runs.
 *
 * @param {{ gap_id: string, kind: string }} finding
 * @returns {string}
 */
export function driftKey(finding) {
  return `<!-- gaps-sync:key gap=${finding.gap_id} kind=${finding.kind} -->`;
}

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
export function formatDriftReport(repository, findings, linkedCount, staleWarnings = []) {
  const lines = [
    `## Gap Registry Issue Sync — \`${repository}\``,
    "",
    `Checked **${linkedCount}** gap(s) linked to GitHub issues.`,
  ];
  if (staleWarnings.length > 0) {
    lines.push("", `**Warning:** ${staleWarnings.length} gap(s) are past their freshness window and need re-verifying:`, "");
    for (const w of staleWarnings) lines.push(`- ${w}`);
  }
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
    driftKey(finding),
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
  const key = driftKey(finding);
  return comments.some(
    (c) => typeof c.body === "string" && c.body.includes(DRIFT_COMMENT_MARKER) && c.body.includes(key),
  );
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
 * Read every comment on an issue, page by page. It fails rather than return a
 * partial list: dedupe that saw only the first pages would post again.
 *
 * @param {string} repository
 * @param {number} issueNumber
 * @param {Record<string, string>} headers
 * @param {typeof fetch} fetchImpl
 * @returns {Promise<Array<{ body?: string }>>}
 */
export async function listAllIssueComments(repository, issueNumber, headers, fetchImpl = fetch) {
  /** @type {Array<{ body?: string }>} */
  const all = [];
  for (let page = 1; page <= MAX_COMMENT_PAGES; page += 1) {
    const url = `https://api.github.com/repos/${repository}/issues/${issueNumber}/comments?per_page=100&page=${page}`;
    const res = await fetchImpl(url, { headers });
    if (!res.ok) {
      throw new Error(`GitHub API GET ${url} failed with HTTP ${res.status}`);
    }
    const batch = await res.json();
    if (!Array.isArray(batch)) {
      throw new Error(`GitHub API GET ${url} did not return a list`);
    }
    all.push(...batch);
    if (batch.length < 100) return all;
  }
  throw new Error(
    `issue #${issueNumber} has more than ${MAX_COMMENT_PAGES * 100} comments; not commenting, because dedupe could not read them all`,
  );
}

/**
 * Post a deduplicated reminder comment on a drifted GitHub issue. It only ever
 * lists and creates comments: it never closes, edits or labels an issue.
 * @param {string} repository
 * @param {DriftFinding} finding
 * @param {string} token
 * @param {typeof fetch} [fetchImpl]
 * @returns {Promise<"posted" | "skipped_duplicate">}
 */
export async function postReminderComment(repository, finding, token, fetchImpl = fetch) {
  const baseHeaders = {
    Accept: "application/vnd.github+json",
    Authorization: `Bearer ${token}`,
    "User-Agent": "gaps-sync",
    "X-GitHub-Api-Version": "2022-11-28",
  };
  const comments = await listAllIssueComments(repository, finding.github_issue, baseHeaders, fetchImpl);
  if (hasMatchingDriftComment(comments, finding)) {
    return "skipped_duplicate";
  }

  const postUrl = `https://api.github.com/repos/${repository}/issues/${finding.github_issue}/comments`;
  const postRes = await fetchImpl(postUrl, {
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
 * Post reminders for drifted issues, deduplicated, at most maxComments per run.
 *
 * @param {string} repository
 * @param {DriftFinding[]} findings
 * @param {string} token
 * @param {{ fetchImpl?: typeof fetch, maxComments?: number, log?: (line: string) => void }} [opts]
 * @returns {Promise<{ posted: number, skipped: number, capped: number }>}
 */
export async function postDriftComments(repository, findings, token, opts = {}) {
  const fetchImpl = opts.fetchImpl ?? fetch;
  const maxComments = Math.min(opts.maxComments ?? MAX_COMMENTS_PER_RUN, MAX_COMMENTS_PER_RUN);
  const log = opts.log ?? ((line) => console.error(line));
  let posted = 0;
  let skipped = 0;
  let capped = 0;
  for (const f of findings) {
    if (f.kind === "issue_not_found") continue;
    if (posted >= maxComments) {
      capped += 1;
      log(`gaps-sync: issue #${f.github_issue} (${f.gap_id}): not posted, the ${maxComments}-comment cap for this run is reached`);
      continue;
    }
    const result = await postReminderComment(repository, f, token, fetchImpl);
    if (result === "posted") posted += 1;
    else skipped += 1;
    log(`gaps-sync: issue #${f.github_issue} (${f.gap_id}): ${result}`);
  }
  return { posted, skipped, capped };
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
    await postDriftComments(repository, findings, token);
  }

  const staleWarnings = validateFreshness(data);
  const report = formatDriftReport(repository, findings, linked.length, staleWarnings);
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
