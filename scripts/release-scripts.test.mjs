// Tests for the release signing preflight and the rollback script. Neither
// workflow can run here, so the scripts are exercised directly: signing
// through its refusal paths (the codesign path needs macOS secrets), rollback
// against a fake `gh` that records every call.
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { execFileSync, spawnSync } from "node:child_process";
import { chmodSync, copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { after, describe, it } from "node:test";
import { expectedBinaries, expectedSboms } from "./check-release.mjs";
import { renderChangelog } from "./render-changelog.mjs";
import { MANVI_OWNED_CONTRACTS } from "./pack-contracts-package.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
/** @type {string[]} */
const tempDirs = [];
after(() => {
  for (const dir of tempDirs) rmSync(dir, { recursive: true, force: true });
});
function temp(prefix) {
  const dir = mkdtempSync(path.join(tmpdir(), prefix));
  tempDirs.push(dir);
  return dir;
}

const SECRETS = [
  "APPLE_CERTIFICATE_P12_BASE64",
  "APPLE_CERTIFICATE_PASSWORD",
  "APPLE_SIGNING_IDENTITY",
  "APPLE_ID",
  "APPLE_TEAM_ID",
  "APPLE_APP_PASSWORD",
];

/** A clean environment: nothing from the developer's own APPLE_* leaks in. */
function cleanEnv(extra = {}) {
  const env = { ...process.env };
  for (const name of [...SECRETS, "ALLOW_UNSIGNED", "GITHUB_OUTPUT", "GITHUB_ENV"]) delete env[name];
  return { ...env, ...extra };
}

function sign(args, extra) {
  return spawnSync("bash", [path.join(REPO_ROOT, "scripts", "release-sign-macos.sh"), ...args], {
    encoding: "utf8",
    env: cleanEnv(extra),
  });
}

describe("release-sign-macos.sh notarization", () => {
  it("bounds every notarytool submit that waits with --timeout", () => {
    // The codesign and notarytool path needs macOS secrets, so it is read, not run.
    const script = readFileSync(path.join(REPO_ROOT, "scripts", "release-sign-macos.sh"), "utf8");
    const joined = script.replace(/\\\n/g, " ");
    const submits = joined.split("\n").filter((line) => /notarytool\s+submit\b/.test(line));
    assert.ok(submits.length >= 1, "no notarytool submit found; this check is examining nothing");
    for (const line of submits) {
      assert.match(line, /--wait\b/, "a submit that does not wait needs no timeout, but this script waits");
      assert.match(line, /--timeout\s+("\$notary_timeout"|\d+[smh]?)/, `notarytool submit waits without --timeout: ${line.trim()}`);
    }
    assert.match(script, /^\s*notary_timeout="\d+[smh]?"$/m, "notary_timeout is not a literal duration");
  });
});

describe("release-sign-macos.sh", () => {
  it("fails loudly, naming the missing secrets and no values, when none are set", () => {
    const result = sign(["preflight"]);
    assert.equal(result.status, 1);
    for (const name of SECRETS) assert.ok(result.stderr.includes(name), name);
    assert.match(result.stderr, /allow_unsigned/);
  });

  it("fails when only some secrets are set, and does not print the one that is", () => {
    const result = sign(["preflight"], { APPLE_ID: "owner@example.com", APPLE_TEAM_ID: "TEAM123456" });
    assert.equal(result.status, 1);
    assert.ok(!result.stderr.includes("owner@example.com"));
    assert.ok(!result.stderr.includes("APPLE_ID,") && !/missing:[^.]*\bAPPLE_ID\b/.test(result.stderr));
    assert.ok(result.stderr.includes("APPLE_APP_PASSWORD"));
  });

  it("with allow_unsigned continues, warns, and records signing=unsigned", () => {
    const out = path.join(temp("manvi-sign-"), "output");
    const result = sign(["preflight"], { ALLOW_UNSIGNED: "true", GITHUB_OUTPUT: out });
    assert.equal(result.status, 0, result.stderr);
    assert.match(result.stderr, /UNSIGNED/);
    assert.equal(readFileSync(out, "utf8"), "signing=unsigned\n");
  });

  it("treats allow_unsigned=false as unset", () => {
    assert.equal(sign(["preflight"], { ALLOW_UNSIGNED: "false" }).status, 1);
  });

  it("records signing=signed when every secret is present", () => {
    const out = path.join(temp("manvi-sign-"), "output");
    const secrets = Object.fromEntries(SECRETS.map((name) => [name, "x"]));
    const result = sign(["preflight"], { ...secrets, GITHUB_OUTPUT: out });
    assert.equal(result.status, 0, result.stderr);
    assert.equal(readFileSync(out, "utf8"), "signing=signed\n");
  });

  it("sign refuses without secrets and leaves the binary alone", () => {
    const dir = temp("manvi-sign-");
    const file = path.join(dir, "manvi-v0.0.1-darwin-arm64");
    writeFileSync(file, "binary");
    const result = sign(["sign", file]);
    assert.equal(result.status, 1);
    assert.ok(existsSync(file));
    assert.ok(!existsSync(`${file}-UNSIGNED`));
  });

  it("sign with allow_unsigned renames the file -UNSIGNED and updates the artifact name", () => {
    const dir = temp("manvi-sign-");
    const file = path.join(dir, "manvi-v0.0.1-darwin-arm64");
    const envFile = path.join(dir, "env");
    writeFileSync(file, "binary");
    const result = sign(["sign", file], { ALLOW_UNSIGNED: "true", GITHUB_ENV: envFile });
    assert.equal(result.status, 0, result.stderr);
    assert.ok(!existsSync(file));
    assert.ok(existsSync(`${file}-UNSIGNED`));
    assert.equal(readFileSync(envFile, "utf8"), "artifact=manvi-v0.0.1-darwin-arm64-UNSIGNED\n");
  });

  it("sign with allow_unsigned updates desktop_artifact when named as the env var", () => {
    const dir = temp("manvi-sign-desktop-");
    const file = path.join(dir, "manvi-desktop-v0.0.1-darwin-arm64");
    const envFile = path.join(dir, "env");
    writeFileSync(file, "binary");
    const result = sign(["sign", file, "desktop_artifact"], { ALLOW_UNSIGNED: "true", GITHUB_ENV: envFile });
    assert.equal(result.status, 0, result.stderr);
    assert.ok(!existsSync(file));
    assert.ok(existsSync(`${file}-UNSIGNED`));
    assert.equal(readFileSync(envFile, "utf8"), "desktop_artifact=manvi-desktop-v0.0.1-darwin-arm64-UNSIGNED\n");
  });

  it("sign with allow_unsigned updates account_artifact when named as the env var", () => {
    const dir = temp("manvi-sign-account-");
    const file = path.join(dir, "anthropic-account-v0.0.1-darwin-arm64");
    const envFile = path.join(dir, "env");
    writeFileSync(file, "binary");
    const result = sign(["sign", file, "account_artifact"], { ALLOW_UNSIGNED: "true", GITHUB_ENV: envFile });
    assert.equal(result.status, 0, result.stderr);
    assert.ok(!existsSync(file));
    assert.ok(existsSync(`${file}-UNSIGNED`));
    assert.equal(readFileSync(envFile, "utf8"), "account_artifact=anthropic-account-v0.0.1-darwin-arm64-UNSIGNED\n");
  });

  it("rejects an unknown subcommand", () => {
    assert.equal(sign(["frobnicate"]).status, 2);
  });
});

/** A fake gh on PATH that logs each call and answers the few reads the script makes. */
function fakeGh() {
  const dir = temp("manvi-rollback-");
  const bin = path.join(dir, "bin");
  mkdirSync(bin);
  const log = path.join(dir, "gh.log");
  const capturedNotes = path.join(dir, "captured-notes.md");
  const capturedIssue = path.join(dir, "captured-issue.md");
  writeFileSync(log, "");
  const gh = path.join(bin, "gh");
  writeFileSync(
    gh,
    `#!/usr/bin/env bash
echo "$*" >> "$GH_LOG"
prev=""
for arg in "$@"; do
  if [[ "$prev" == "--notes-file" && -f "$arg" ]]; then cp "$arg" "$GH_CAPTURED_NOTES"; fi
  if [[ "$prev" == "--body-file" && -f "$arg" ]]; then cp "$arg" "$GH_CAPTURED_ISSUE"; fi
  prev="$arg"
done
case "$1 $2" in
  "release view")
    if [[ " $* " == *" --json assets "* ]]; then printf 'manvi-a\\nmanvi-b\\n'; exit 0; fi
    if [[ " $* " == *" --json body "* ]]; then printf 'Original release notes\\n'; exit 0; fi
    if [[ " $* " == *isDraft* ]]; then if [[ -n "\${GH_STATE:-}" ]]; then echo "$GH_STATE"; else echo '{"isDraft":false,"isPrerelease":false}'; fi; exit 0; fi
    [[ "$3" == "\${GH_MISSING:-}" ]] && exit 1
    exit 0 ;;
  "release list") echo "$GH_LIST" ;;
  "issue create") echo "https://github.com/owner/repo/issues/999" ;;
esac
exit 0
`,
  );
  chmodSync(gh, 0o755);
  return { dir, bin, log, capturedNotes, capturedIssue };
}

const LIST = JSON.stringify([
  { tagName: "v0.2.0", publishedAt: "2026-11-01T00:00:00Z" },
  { tagName: "v0.1.0", publishedAt: "2026-10-01T00:00:00Z" },
  { tagName: "v0.0.9", publishedAt: "2026-09-01T00:00:00Z" },
]);

function rollback(extra = {}) {
  const { dir, bin, log, capturedNotes, capturedIssue } = fakeGh();
  const changelog = path.join(dir, "CHANGELOG.md");
  writeFileSync(changelog, "# Changelog\n\n## [Unreleased]\n\n## [0.2.0] - 2026-11-01\n\n- Shipped v0.2.0.\n\n## [0.1.0] - 2026-10-01\n\n- Shipped v0.1.0.\n");
  const env = {
    ...process.env,
    PATH: `${bin}:${process.env.PATH}`,
    GH_LOG: log,
    GH_CAPTURED_NOTES: capturedNotes,
    GH_CAPTURED_ISSUE: capturedIssue,
    GH_LIST: LIST,
    GH_REPO: "owner/repo",
    ROLLBACK_TAG: "v0.2.0",
    CONFIRM_TAG: "v0.2.0",
    ROLLBACK_REASON: "Critical regression in policy gate",
    CHANGELOG_FILE: changelog,
    ...extra,
  };
  delete env.GITHUB_ACTIONS;
  if ("GITHUB_ACTIONS" in extra) env.GITHUB_ACTIONS = extra.GITHUB_ACTIONS;
  const result = spawnSync("bash", [path.join(REPO_ROOT, "scripts", "release-rollback.sh")], {
    encoding: "utf8",
    env,
  });
  return {
    result,
    calls: readFileSync(log, "utf8").split("\n").filter(Boolean),
    changelog,
    notes: existsSync(capturedNotes) ? readFileSync(capturedNotes, "utf8") : "",
    issueBody: existsSync(capturedIssue) ? readFileSync(capturedIssue, "utf8") : "",
  };
}
const mutating = (calls) => calls.filter((c) => /^(release (edit|delete-asset)|api |issue (create|pin))/.test(c));

describe("release-rollback.sh", () => {
  it("does nothing unless the confirmation equals the tag", () => {
    for (const confirm of ["", "v0.2.1", "v0.2.0 ", "0.2.0"]) {
      const { result, calls } = rollback({ CONFIRM_TAG: confirm });
      assert.equal(result.status, 1, confirm);
      assert.match(result.stderr, /confirmation/);
      assert.deepEqual(calls, [], confirm);
    }
  });

  it("requires a non-empty ROLLBACK_REASON before any gh call", () => {
    for (const reason of ["", "   ", "\t\n"]) {
      const { result, calls } = rollback({ ROLLBACK_REASON: reason });
      assert.equal(result.status, 1, JSON.stringify(reason));
      assert.match(result.stderr, /ROLLBACK_REASON/);
      assert.deepEqual(calls, [], JSON.stringify(reason));
    }
  });

  it("rejects a malformed tag, a bad mode and a bad boolean before any gh call", () => {
    for (const extra of [
      { ROLLBACK_TAG: "v0.2", CONFIRM_TAG: "v0.2" },
      { ROLLBACK_TAG: "latest", CONFIRM_TAG: "latest" },
      { MODE: "delete" },
      { DELETE_TAG: "yes" },
      { DELETE_ASSETS: "1" },
      { PREVIOUS_TAG: "v0.2.0" },
    ]) {
      const { result, calls } = rollback(extra);
      assert.equal(result.status, 1, JSON.stringify(extra));
      assert.deepEqual(calls, [], JSON.stringify(extra));
    }
  });

  it("by default marks the release [YANKED] pre-release, annotates CHANGELOG, restores latest, pins notice issue, and dispatches consumers", () => {
    const { result, calls, changelog, notes, issueBody } = rollback({});
    assert.equal(result.status, 0, result.stderr);
    const m = mutating(calls);
    assert.match(m[0], /^release edit v0\.2\.0 --prerelease --latest=false --title \[YANKED\] MANVI v0\.2\.0 --notes-file /);
    assert.equal(m[1], "release edit v0.1.0 --latest");
    assert.match(m[2], /^issue create --title \[YANKED\] Release v0\.2\.0 withdrawn --body-file .* --label pinned,regression$/);
    assert.equal(m[3], "issue pin https://github.com/owner/repo/issues/999");
    const dispatches = m.filter((c) => c.startsWith("api --method POST repos/"));
    assert.equal(dispatches.length, 3, JSON.stringify(dispatches));
    for (const repo of ["bharathvbcr/GitPulse", "bharathvbcr/Jarvis", "bharathvbcr/Vani"]) {
      const match = dispatches.find((d) => d.includes(`repos/${repo}/dispatches`));
      assert.ok(match, `missing dispatch for ${repo}: ${JSON.stringify(dispatches)}`);
      assert.match(match, /event_type=manvi_release_rollback/);
      assert.match(match, /client_payload\[tag\]=v0\.2\.0/);
      assert.match(match, /client_payload\[reason\]=Critical regression in policy gate/);
      assert.match(match, /client_payload\[replacement_tag\]=v0\.1\.0/);
    }
    assert.match(notes, /\[YANKED\]/);
    assert.match(notes, /Critical regression in policy gate/);
    assert.match(notes, /v0\.1\.0/);
    assert.match(notes, /Original release notes/);
    assert.match(issueBody, /v0\.2\.0/);
    assert.match(issueBody, /Critical regression in policy gate/);
    assert.match(issueBody, /v0\.1\.0/);
    const updatedChangelog = readFileSync(changelog, "utf8");
    assert.match(updatedChangelog, /^## \[0\.2\.0\] - 2026-11-01 \[YANKED\]$/m);
    assert.match(updatedChangelog, /> \*\*\[YANKED\]\*\* Withdrawn \(Critical regression in policy gate\)\. Replacement: v0\.1\.0\./);
    assert.match(result.stdout, /Git tag v0\.2\.0 left in place/);
  });

  it("draft mode drafts the release", () => {
    const { result, calls } = rollback({ MODE: "draft" });
    assert.equal(result.status, 0, result.stderr);
    assert.match(mutating(calls)[0], /^release edit v0\.2\.0 --draft --latest=false --title \[YANKED\] MANVI v0\.2\.0 --notes-file /);
  });

  it("deletes assets only when asked, marking first", () => {
    const { result, calls } = rollback({ DELETE_ASSETS: "true" });
    assert.equal(result.status, 0, result.stderr);
    const m = mutating(calls);
    assert.match(m[0], /^release edit v0\.2\.0 --prerelease --latest=false/);
    assert.equal(m[1], "release delete-asset v0.2.0 manvi-a --yes");
    assert.equal(m[2], "release delete-asset v0.2.0 manvi-b --yes");
    assert.equal(m[3], "release edit v0.1.0 --latest");
  });

  it("deletes the git tag only through delete_tag, after restoring latest", () => {
    const { result, calls } = rollback({ DELETE_TAG: "true" });
    assert.equal(result.status, 0, result.stderr);
    const m = mutating(calls);
    const deleteIdx = m.indexOf("api --method DELETE repos/owner/repo/git/refs/tags/v0.2.0");
    const restoreIdx = m.indexOf("release edit v0.1.0 --latest");
    assert.ok(deleteIdx > restoreIdx && restoreIdx >= 0, JSON.stringify(m));
    assert.ok(!m.some((c) => c.startsWith("release delete-asset")));
  });

  it("picks the previous release by semver, not by publish date, and skips odd tags", () => {
    const list = JSON.stringify([
      { tagName: "v0.9.0", publishedAt: "2026-11-05T00:00:00Z" },
      { tagName: "v0.10.0", publishedAt: "2026-10-01T00:00:00Z" },
      { tagName: "v0.2.0", publishedAt: "2026-11-01T00:00:00Z" },
      { tagName: "v1.0.0-rc.1", publishedAt: "2026-11-06T00:00:00Z" },
      { tagName: "nightly", publishedAt: "2026-11-07T00:00:00Z" },
      { tagName: "v0.99.0", publishedAt: "2026-11-04T00:00:00Z" },
    ]);
    const { result, calls } = rollback({ GH_LIST: list });
    assert.equal(result.status, 0, result.stderr);
    assert.ok(mutating(calls).includes("release edit v0.99.0 --latest"), JSON.stringify(mutating(calls)));
  });

  it("uses PREVIOUS_TAG when given, and refuses one that is itself a pre-release", () => {
    const ok = rollback({ PREVIOUS_TAG: "v0.0.9" });
    assert.equal(ok.result.status, 0, ok.result.stderr);
    assert.ok(mutating(ok.calls).includes("release edit v0.0.9 --latest"));
    const bad = rollback({ PREVIOUS_TAG: "v0.0.9", GH_STATE: '{"isDraft":false,"isPrerelease":true}' });
    assert.equal(bad.result.status, 1);
    assert.deepEqual(mutating(bad.calls), []);
  });

  it("fails before changing anything when the release does not exist", () => {
    const { result, calls } = rollback({ GH_MISSING: "v0.2.0" });
    assert.equal(result.status, 1);
    assert.match(result.stderr, /does not exist/);
    assert.deepEqual(mutating(calls), []);
  });

  it("warns, and still withdraws, when there is no earlier release to restore", () => {
    const { result, calls } = rollback({ GH_LIST: JSON.stringify([{ tagName: "v0.2.0", publishedAt: "2026-11-01T00:00:00Z" }]) });
    assert.equal(result.status, 0, result.stderr);
    assert.match(result.stderr, /no earlier published release/);
    assert.match(mutating(calls)[0], /^release edit v0\.2\.0 --prerelease --latest=false/);
    assert.ok(!mutating(calls).some((c) => c.endsWith("--latest")));
  });

  it("dry run prints the changes and makes none, leaving CHANGELOG untouched", () => {
    const { result, calls, changelog } = rollback({ ROLLBACK_DRY_RUN: "1", DELETE_ASSETS: "true", DELETE_TAG: "true" });
    assert.equal(result.status, 0, result.stderr);
    assert.deepEqual(mutating(calls), []);
    assert.match(result.stdout, /dry run, would run: gh release edit v0\.2\.0/);
    assert.match(result.stdout, /dry run, would mark v0\.2\.0 \[YANKED\]/);
    assert.match(result.stdout, /git\/refs\/tags\/v0\.2\.0/);
    assert.match(result.stdout, /gh issue create/);
    assert.match(result.stdout, /repos\/bharathvbcr\/GitPulse\/dispatches/);
    assert.doesNotMatch(readFileSync(changelog, "utf8"), /\[YANKED\]/);
  });
});

describe("release-notify-consumers.sh", () => {
  function notify(extra = {}) {
    const { bin, log } = fakeGh();
    const env = {
      ...process.env,
      PATH: `${bin}:${process.env.PATH}`,
      GH_LOG: log,
      GH_REPO: "bharathvbcr/Manvi",
      NOTIFY_EVENT_TYPE: "manvi_release_published",
      RELEASE_TAG: "v0.2.1",
      NOTIFY_REASON: "Published MANVI release",
      REPLACEMENT_TAG: "",
      ...extra,
    };
    delete env.GITHUB_ACTIONS;
    if ("GITHUB_ACTIONS" in extra) env.GITHUB_ACTIONS = extra.GITHUB_ACTIONS;
    const result = spawnSync("bash", [path.join(REPO_ROOT, "scripts", "release-notify-consumers.sh")], {
      encoding: "utf8",
      env,
    });
    return { result, calls: readFileSync(log, "utf8").split("\n").filter(Boolean) };
  }

  it("dispatches publish events to all default consumer repos", () => {
    const { result, calls } = notify();
    assert.equal(result.status, 0, result.stderr);
    assert.equal(calls.length, 3);
    assert.ok(calls.some((c) => c.includes("repos/bharathvbcr/GitPulse/dispatches") && c.includes("manvi_release_published")));
    assert.ok(calls.some((c) => c.includes("repos/bharathvbcr/Jarvis/dispatches") && c.includes("v0.2.1")));
    assert.ok(calls.some((c) => c.includes("repos/bharathvbcr/Vani/dispatches") && c.includes("v0.2.1")));
  });

  it("rejects invalid event types, bad tags, missing rollback reason, and malformed repos", () => {
    for (const extra of [
      { NOTIFY_EVENT_TYPE: "invalid_event" },
      { RELEASE_TAG: "0.2.1" },
      { NOTIFY_EVENT_TYPE: "manvi_release_rollback", NOTIFY_REASON: "   " },
      { CONSUMER_REPOS: "not-a-repo" },
    ]) {
      const { result, calls } = notify(extra);
      assert.equal(result.status, 1, JSON.stringify(extra));
      assert.deepEqual(calls, [], JSON.stringify(extra));
    }
  });

  it("warns and skips cross-repo dispatch in GitHub Actions when CONSUMER_DISPATCH_TOKEN is unset", () => {
    const { result, calls } = notify({ GITHUB_ACTIONS: "true", CONSUMER_DISPATCH_TOKEN: "" });
    assert.equal(result.status, 0, result.stderr);
    assert.match(result.stderr, /CONSUMER_DISPATCH_TOKEN is not set/);
    assert.deepEqual(calls, []);
  });
});

// The rollback workflow is destructive, so its `dry_run` input defaults to true
// and `reason` is required alongside `issues: write` for the notice issue.
describe("rollback-release.yml defaults", () => {
  it("defaults dry_run to true, requires reason, and grants issues: write", () => {
    const yml = readFileSync(path.join(REPO_ROOT, ".github/workflows/rollback-release.yml"), "utf8");
    const dryRunBlock = /dry_run:\n([\s\S]*?)\n\n/.exec(yml)?.[1] ?? "";
    assert.match(dryRunBlock, /default:\s*true/);
    const reasonBlock = /reason:\n([\s\S]*?)\n      mode:/.exec(yml)?.[1] ?? "";
    assert.match(reasonBlock, /required:\s*true/);
    assert.match(yml, /issues:\s*write/);
    assert.match(yml, /ROLLBACK_REASON:/);
    assert.match(yml, /CONSUMER_DISPATCH_TOKEN:/);
  });
});

/** A fake `gh` CLI for testing scripts/release-consumer-gate.sh. */
function fakeConsumerGh() {
  const dir = temp("manvi-consumer-gate-");
  const bin = path.join(dir, "bin");
  mkdirSync(bin);
  const log = path.join(dir, "gh.log");
  const payloads = path.join(dir, "payloads.jsonl");
  writeFileSync(log, "");
  writeFileSync(payloads, "");
  const gh = path.join(bin, "gh");
  writeFileSync(
    gh,
    `#!/usr/bin/env bash
set -euo pipefail
echo "$*" >> "$GH_LOG"
if [[ " $* " == *" --method POST "* ]]; then
  body="$(cat)"
  printf '%s\\t%s\\n' "$*" "$(printf '%s' "$body" | tr -d '\\n')" >> "$GH_PAYLOADS"
  if [[ "\${GH_FAIL_DISPATCH:-0}" == "1" ]]; then
    echo "HTTP 403: Resource not accessible by integration" >&2
    exit 1
  fi
  exit 0
fi
if [[ "\${GH_FAIL_POLL:-0}" == "1" ]]; then
  echo "HTTP 502: Bad Gateway" >&2
  exit 1
fi
empty='{"workflow_runs":[]}'
if [[ "$*" == *"bharathvbcr/GitPulse"* ]]; then
  printf '%s\n' "\${GH_WAYLODE_RUNS:-\$empty}"
  exit 0
fi
if [[ "$*" == *"bharathvbcr/Vani"* ]]; then
  printf '%s\n' "\${GH_VANI_RUNS:-\$empty}"
  exit 0
fi
printf '%s\n' "\$empty"
`,
  );
  chmodSync(gh, 0o755);
  return { dir, bin, log, payloads };
}

function runConsumerGate(extra = {}) {
  const { dir, bin, log, payloads } = fakeConsumerGh();
  const out = path.join(dir, "github_output");
  const summary = path.join(dir, "github_summary");
  writeFileSync(out, "");
  writeFileSync(summary, "");
  const corrPrefix = "test-corr-1";
  const defaultWaylode = JSON.stringify({
    workflow_runs: [
      {
        id: 101,
        display_title: `Manvi Compatibility (${corrPrefix}-waylode)`,
        status: "completed",
        conclusion: "success",
        html_url: "https://github.com/bharathvbcr/GitPulse/actions/runs/101",
      },
    ],
  });
  const defaultVani = JSON.stringify({
    workflow_runs: [
      {
        id: 202,
        display_title: `Manvi Compatibility (${corrPrefix}-vani)`,
        status: "completed",
        conclusion: "success",
        html_url: "https://github.com/bharathvbcr/Vani/actions/runs/202",
      },
    ],
  });
  const env = {
    ...process.env,
    PATH: `${bin}:${process.env.PATH}`,
    GH_LOG: log,
    GH_PAYLOADS: payloads,
    GH_WAYLODE_RUNS: defaultWaylode,
    GH_VANI_RUNS: defaultVani,
    CONSUMER_DISPATCH_TOKEN: "ghp_super_secret_token_never_logged",
    RELEASE_COMMIT: "a".repeat(40),
    GH_REPO: "bharathvbcr/Manvi",
    MANVI_RUN_ID: "999",
    MANVI_ARTIFACT_NAME: "manvi-v0.1.0-linux-amd64",
    MANVI_BINARY_SHA256: "b".repeat(64),
    CONSUMER_GATE_CORRELATION_PREFIX: corrPrefix,
    CONSUMER_GATE_TIMEOUT_SECONDS: "5",
    CONSUMER_GATE_POLL_INTERVAL: "0",
    GITHUB_OUTPUT: out,
    GITHUB_STEP_SUMMARY: summary,
    ...extra,
  };
  const result = spawnSync("bash", [path.join(REPO_ROOT, "scripts", "release-consumer-gate.sh")], {
    encoding: "utf8",
    env,
  });
  return {
    result,
    output: readFileSync(out, "utf8"),
    summary: readFileSync(summary, "utf8"),
    calls: readFileSync(log, "utf8").split("\n").filter(Boolean),
    payloads: readFileSync(payloads, "utf8")
      .split("\n")
      .filter(Boolean)
      .map((line) => {
        const [args, json] = line.split("\t");
        return { args, body: JSON.parse(json) };
      }),
  };
}

describe("release-consumer-gate.sh", () => {
  it("fails closed without dispatching when CONSUMER_DISPATCH_TOKEN is missing", () => {
    const { result, calls } = runConsumerGate({ CONSUMER_DISPATCH_TOKEN: "" });
    assert.equal(result.status, 1);
    assert.match(result.stderr, /missing secret CONSUMER_DISPATCH_TOKEN/);
    assert.doesNotMatch(result.stderr, /MANVI_CONSUMER_DISPATCH_TOKEN/);
    assert.match(result.stderr, /actions:write/);
    assert.match(result.stderr, /contents:write/);
    assert.deepEqual(calls, []);
  });

  it("dispatches both Waylode and Vani, records run URLs, writes step summary, and never prints the token", () => {
    const { result, output, summary, calls } = runConsumerGate();
    assert.equal(result.status, 0, result.stderr);
    assert.match(output, /waylode_run_url=https:\/\/github\.com\/bharathvbcr\/GitPulse\/actions\/runs\/101/);
    assert.match(output, /vani_run_url=https:\/\/github\.com\/bharathvbcr\/Vani\/actions\/runs\/202/);
    assert.match(summary, /Waylode/);
    assert.match(summary, /Vani/);
    assert.ok(calls.some((c) => c.includes("bharathvbcr/GitPulse/actions/workflows/manvi-compat.yml/dispatches")));
    assert.ok(calls.some((c) => c.includes("bharathvbcr/Vani/actions/workflows/manvi-compat.yml/dispatches")));
    assert.ok(!result.stdout.includes("ghp_super_secret_token_never_logged"));
    assert.ok(!result.stderr.includes("ghp_super_secret_token_never_logged"));
    assert.ok(!summary.includes("ghp_super_secret_token_never_logged"));
  });

  it("fails closed when Waylode fails", () => {
    const { result, output } = runConsumerGate({
      GH_WAYLODE_RUNS: JSON.stringify({
        workflow_runs: [
          {
            id: 101,
            display_title: "Manvi Compatibility (test-corr-1-waylode)",
            status: "completed",
            conclusion: "failure",
            html_url: "https://github.com/bharathvbcr/GitPulse/actions/runs/101",
          },
        ],
      }),
    });
    assert.equal(result.status, 1);
    assert.match(result.stderr, /Waylode compatibility check did not succeed/);
    assert.equal(output, "");
  });

  it("fails closed when Vani is cancelled or fails", () => {
    const { result, output } = runConsumerGate({
      GH_VANI_RUNS: JSON.stringify({
        workflow_runs: [
          {
            id: 202,
            display_title: "Manvi Compatibility (test-corr-1-vani)",
            status: "completed",
            conclusion: "cancelled",
            html_url: "https://github.com/bharathvbcr/Vani/actions/runs/202",
          },
        ],
      }),
    });
    assert.equal(result.status, 1);
    assert.match(result.stderr, /Vani compatibility check did not succeed/);
    assert.equal(output, "");
  });

  it("fails closed on dispatch or poll API errors", () => {
    const dispatchErr = runConsumerGate({ GH_FAIL_DISPATCH: "1" });
    assert.equal(dispatchErr.result.status, 1);
    assert.match(dispatchErr.result.stderr, /failed to dispatch/);

    const pollErr = runConsumerGate({ GH_FAIL_POLL: "1" });
    assert.equal(pollErr.result.status, 1);
    assert.match(pollErr.result.stderr, /GitHub API error polling/);
  });

  it("fails closed when polling times out", () => {
    const { result, summary } = runConsumerGate({
      GH_VANI_RUNS: JSON.stringify({ workflow_runs: [] }),
      CONSUMER_GATE_TIMEOUT_SECONDS: "1",
      CONSUMER_GATE_POLL_INTERVAL: "1",
    });
    assert.equal(result.status, 1);
    assert.match(result.stderr, /timed out/);
    assert.match(summary, /timed_out/);
  });

  it("refuses malformed commit SHA or missing binary SHA-256 when artifact is set", () => {
    const badCommit = runConsumerGate({ RELEASE_COMMIT: "not-a-sha" });
    assert.equal(badCommit.result.status, 1);
    assert.deepEqual(badCommit.calls, []);

    const missingSha = runConsumerGate({ MANVI_BINARY_SHA256: "" });
    assert.equal(missingSha.result.status, 1);
    assert.match(missingSha.result.stderr, /MANVI_BINARY_SHA256 is required/);
    assert.deepEqual(missingSha.calls, []);
  });

  it("dispatches per-OS Linux and macOS candidate inputs to Waylode without leaking them to Vani", () => {
    const macSha = "d".repeat(64);
    const { result, payloads } = runConsumerGate({
      MANVI_MACOS_ARTIFACT_NAME: "manvi-v0.1.0-darwin-arm64",
      MANVI_MACOS_BINARY_SHA256: macSha.toUpperCase(),
    });
    assert.equal(result.status, 0, result.stderr);
    const waylode = payloads.find((p) => p.args.includes("bharathvbcr/GitPulse"));
    const vani = payloads.find((p) => p.args.includes("bharathvbcr/Vani"));
    assert.ok(waylode, "expected Waylode dispatch payload");
    assert.ok(vani, "expected Vani dispatch payload");
    assert.equal(waylode.body.inputs.manvi_linux_artifact_name, "manvi-v0.1.0-linux-amd64");
    assert.equal(waylode.body.inputs.manvi_linux_binary_sha256, "b".repeat(64));
    assert.equal(waylode.body.inputs.manvi_macos_artifact_name, "manvi-v0.1.0-darwin-arm64");
    assert.equal(waylode.body.inputs.manvi_macos_binary_sha256, macSha);
    assert.equal(vani.body.inputs.manvi_macos_artifact_name, undefined);
  });

  it("fails closed when macOS candidate SHA-256 is missing or malformed", () => {
    const missingMacSha = runConsumerGate({
      MANVI_MACOS_ARTIFACT_NAME: "manvi-v0.1.0-darwin-arm64",
      MANVI_MACOS_BINARY_SHA256: "",
    });
    assert.equal(missingMacSha.result.status, 1);
    assert.match(missingMacSha.result.stderr, /MANVI_MACOS_BINARY_SHA256 is required/);
    assert.deepEqual(missingMacSha.calls, []);

    const badMacUrl = runConsumerGate({
      MANVI_MACOS_BINARY_URL: "http://insecure.example/manvi",
      MANVI_MACOS_BINARY_SHA256: "e".repeat(64),
    });
    assert.equal(badMacUrl.result.status, 1);
    assert.match(badMacUrl.result.stderr, /MANVI_MACOS_BINARY_URL must start with https:\/\//);
    assert.deepEqual(badMacUrl.calls, []);
  });
});

describe("release-publish.sh dry run and Cosign keyless signing", () => {
  const git = (cwd, ...args) =>
    execFileSync(
      "git",
      ["-C", cwd, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", ...args],
      { encoding: "utf8" },
    ).trim();

  function setupPublishFixture({ unsigned = false, withGitTags = false, withSidecarGenerator = false } = {}) {
    const tag = "v0.0.5";
    const version = "0.0.5";
    const top = temp("manvi-publish-");

    // Minimal pinned sibling checkouts so check-release.mjs runs end to end.
    const devCouncilDir = path.join(top, "DevCouncil");
    mkdirSync(path.join(devCouncilDir, "backend", "contracts"), { recursive: true });
    writeFileSync(path.join(devCouncilDir, "backend", "contracts", "README.md"), "# contracts\n");
    if (withSidecarGenerator) {
      mkdirSync(path.join(devCouncilDir, "scripts"), { recursive: true });
      writeFileSync(
        path.join(devCouncilDir, "scripts", "generate-sidecar-manifest.mjs"),
        `import { writeFileSync } from "node:fs";
const idx = process.argv.indexOf("--out");
if (idx < 0 || !process.argv[idx + 1]) process.exit(2);
writeFileSync(process.argv[idx + 1], JSON.stringify({ signed: true }) + "\\n");
`,
      );
    }
    git(devCouncilDir, "init", "--quiet");
    git(devCouncilDir, "add", "-A");
    git(devCouncilDir, "commit", "--quiet", "-m", "pin");
    const devCouncilSha = git(devCouncilDir, "rev-parse", "HEAD");

    const gussetDir = path.join(top, "gusset");
    mkdirSync(gussetDir, { recursive: true });
    writeFileSync(path.join(gussetDir, "README.md"), "# gusset\n");
    git(gussetDir, "init", "--quiet");
    git(gussetDir, "add", "-A");
    git(gussetDir, "commit", "--quiet", "-m", "pin");
    const gussetSha = git(gussetDir, "rev-parse", "HEAD");

    const root = path.join(top, "Manvi");
    mkdirSync(path.join(root, ".github", "workflows"), { recursive: true });
    mkdirSync(path.join(root, "scripts"), { recursive: true });
    mkdirSync(path.join(root, "docs", "releases"), { recursive: true });
    mkdirSync(path.join(root, "changelog.d"), { recursive: true });
    mkdirSync(path.join(root, "contracts"), { recursive: true });
    mkdirSync(path.join(root, "manvi"), { recursive: true });
    mkdirSync(path.join(root, "dist"), { recursive: true });

    for (const wf of [
      "release.yml",
      "verify.yml",
      "nightly-verify.yml",
      "rollback-release.yml",
      "pin-parity.yml",
      "scorecard.yml",
    ]) {
      copyFileSync(path.join(REPO_ROOT, ".github", "workflows", wf), path.join(root, ".github", "workflows", wf));
    }
    for (const script of [
      "check-release.mjs",
      "render-changelog.mjs",
      "pack-contracts-package.mjs",
      "release-publish.sh",
      "release-build.sh",
      "tool-versions.env",
    ]) {
      copyFileSync(path.join(REPO_ROOT, "scripts", script), path.join(root, "scripts", script));
    }
    writeFileSync(
      path.join(root, "scripts", "module-pins.txt"),
      `DevCouncil\thttps://github.com/bharathvbcr/DevCouncil.git\t${devCouncilSha}\n` +
        `gusset\thttps://github.com/bharathvbcr/gusset.git\t${gussetSha}\n`,
    );
    writeFileSync(
      path.join(root, "manvi", "go.mod"),
      "module github.com/bharathvbcr/Manvi/manvi\n\ngo 1.24.0\n\nrequire (\n" +
        `\tgithub.com/bharathvbcr/DevCouncil/backend/go_orchestrator v0.0.0-20261203184526-${devCouncilSha.slice(0, 12)}\n` +
        `\tgithub.com/bharathvbcr/gusset v0.0.4-0.20261128170635-${gussetSha.slice(0, 12)}\n)\n`,
    );

    const sha = (buf) => createHash("sha256").update(buf).digest("hex");
    const readmeBytes = Buffer.from("# contracts\n");
    writeFileSync(path.join(root, "contracts", "README.md"), readmeBytes);
    const checksumLines = [`${sha(readmeBytes)}  README.md`];
    for (const rel of MANVI_OWNED_CONTRACTS) {
      const dst = path.join(root, "contracts", rel);
      mkdirSync(path.dirname(dst), { recursive: true });
      const buf = readFileSync(path.join(REPO_ROOT, "contracts", rel));
      writeFileSync(dst, buf);
      checksumLines.push(`${sha(buf)}  ${rel}`);
    }
    const schemaBytes = readFileSync(path.join(REPO_ROOT, "contracts", "serve.ops.schema.json"));
    writeFileSync(path.join(root, "contracts", "CHECKSUMS"), checksumLines.join("\n") + "\n");

    mkdirSync(path.join(root, "protocols", "release-train"), { recursive: true });
    copyFileSync(path.join(REPO_ROOT, "action.yml"), path.join(root, "action.yml"));
    copyFileSync(path.join(REPO_ROOT, "protocols", "release-train", "v1.json"), path.join(root, "protocols", "release-train", "v1.json"));
    writeFileSync(path.join(root, "docs", "releases", `${tag}.md`), `# MANVI ${tag}\n\nCurated notes for ${tag}.\n`);
    const baseChangelog =
      "# Changelog\n\n## [Unreleased]\n\n" +
      `## [${version}] - 2026-12-19\n\n- Shipped ${tag}.\n`;
    writeFileSync(path.join(root, "CHANGELOG.md"), renderChangelog(baseChangelog, []));

    let commit = "c".repeat(40);
    if (withGitTags) {
      git(root, "init", "--quiet");
      git(root, "add", "-A");
      git(root, "commit", "--quiet", "-m", "release");
      commit = git(root, "rev-parse", "HEAD");
      git(root, "tag", tag);
      git(root, "tag", `manvi/${tag}`);
    }

    // Stage all expected binaries and their CycloneDX SBOMs.
    const dist = path.join(root, "dist");
    const binaries = expectedBinaries(tag, { unsigned });
    const sboms = expectedSboms(tag, { unsigned });
    binaries.forEach((name, i) => {
      const body = Buffer.from(`binary-payload:${name}\n`);
      writeFileSync(path.join(dist, name), body);
      writeFileSync(
        path.join(dist, sboms[i]),
        JSON.stringify({
          bomFormat: "CycloneDX",
          metadata: { component: { hashes: [{ alg: "SHA-256", content: sha(body) }] } },
        }),
      );
    });

    // Mirror release.yml's "Pack versioned contract package" step.
    const pack = spawnSync(
      "node",
      [path.join(root, "scripts", "pack-contracts-package.mjs"), "--root", root, "--version", tag, "--commit", commit, "--out-dir", dist],
      { encoding: "utf8" },
    );
    assert.equal(pack.status, 0, pack.stderr);
    copyFileSync(path.join(root, "contracts", "serve.ops.schema.json"), path.join(dist, "serve.ops.schema.json"));

    const tarballName = `manvi-contracts-${version}.tgz`;
    const tarballSha = sha(readFileSync(path.join(dist, tarballName)));
    const schemaSha = sha(schemaBytes);

    return { top, root, dist, tag, version, commit, binaries, sboms, tarballName, tarballSha, schemaSha };
  }

  function makeFakeBin(dir, { cosignBehavior = "sign", ghViewExists = false } = {}) {
    const bin = path.join(dir, "fake-bin");
    mkdirSync(bin, { recursive: true });
    const cosignLog = path.join(dir, "cosign.log");
    const ghLog = path.join(dir, "gh.log");
    writeFileSync(cosignLog, "");
    writeFileSync(ghLog, "");

    if (cosignBehavior !== "absent") {
      const cosignScript =
        cosignBehavior === "fail"
          ? `#!/usr/bin/env bash
echo "$*" >> "$COSIGN_LOG"
echo "cosign failed unexpectedly" >&2
exit 1
`
          : `#!/usr/bin/env bash
set -euo pipefail
echo "$*" >> "$COSIGN_LOG"
bundle=""
prev=""
for arg in "$@"; do
  if [[ "$prev" == "--bundle" ]]; then bundle="$arg"; fi
  prev="$arg"
done
if [[ -n "$bundle" ]]; then
  printf '{"mediaType":"application/vnd.dev.sigstore.bundle.v0.3+json","target":"%s"}\\n' "\${!#}" > "$bundle"
fi
`;
      const cosignPath = path.join(bin, "cosign");
      writeFileSync(cosignPath, cosignScript);
      chmodSync(cosignPath, 0o755);
    }

    const ghPath = path.join(bin, "gh");
    writeFileSync(
      ghPath,
      `#!/usr/bin/env bash
set -euo pipefail
echo "$*" >> "$GH_LOG"
if [[ "$1" == "release" && "$2" == "view" ]]; then
  exit ${ghViewExists ? 0 : 1}
fi
exit 0
`,
    );
    chmodSync(ghPath, 0o755);

    return { bin, cosignLog, ghLog };
  }

  it("validates, checksums, records in provenance, skips Cosign signing on dry run, and passes contract assets to gh release create", () => {
    const { top, root, dist, tag, commit, binaries, sboms, tarballName, tarballSha, schemaSha } = setupPublishFixture();
    // Place a failing cosign on PATH to prove dry runs never invoke cosign.
    const { bin, cosignLog } = makeFakeBin(top, { cosignBehavior: "fail" });

    const publish = spawnSync("bash", [path.join(root, "scripts", "release-publish.sh")], {
      encoding: "utf8",
      env: {
        ...process.env,
        PATH: `${bin}:${process.env.PATH}`,
        COSIGN_LOG: cosignLog,
        // Set on pull_request runs. The fixture is not a checkout, so there is no
        // base to diff, and a release is not published from a pull request.
        GITHUB_BASE_REF: "",
        GH_REPO: "bharathvbcr/Manvi",
        RELEASE_TAG: tag,
        RELEASE_COMMIT: commit,
        RELEASE_DRY_RUN: "1",
        GITHUB_REPOSITORY: "bharathvbcr/Manvi",
        GITHUB_WORKFLOW_REF: "bharathvbcr/Manvi/.github/workflows/release.yml@refs/tags/v0.0.5",
        GITHUB_RUN_ID: "42",
        GITHUB_RUN_ATTEMPT: "1",
        RUST_TOOLCHAIN: "1.100.0",
        VERIFY_RUN_URL: "https://github.com/bharathvbcr/Manvi/actions/runs/10",
        WAYLODE_RUN_URL: "https://github.com/bharathvbcr/GitPulse/actions/runs/20",
        VANI_RUN_URL: "https://github.com/bharathvbcr/Vani/actions/runs/30",
      },
    });
    assert.equal(publish.status, 0, `stdout:\n${publish.stdout}\nstderr:\n${publish.stderr}`);

    const sums = readFileSync(path.join(dist, "SHA256SUMS"), "utf8");
    assert.equal(sums.trim().split("\n").length, binaries.length + sboms.length + 2);
    assert.ok(sums.includes(`${tarballSha}  ${tarballName}\n`), sums);
    assert.ok(sums.includes(`${schemaSha}  serve.ops.schema.json\n`), sums);

    const provenance = JSON.parse(readFileSync(path.join(dist, "PROVENANCE.json"), "utf8"));
    assert.equal(provenance.sha256[tarballName], tarballSha);
    assert.equal(provenance.sha256["serve.ops.schema.json"], schemaSha);

    const notes = readFileSync(path.join(dist, "RELEASE_NOTES.md"), "utf8");
    assert.match(notes, /manvi-contracts-0\.0\.5\.tgz/);
    assert.match(notes, /serve\.ops\.schema\.json/);
    assert.match(notes, /cosign verify-blob --bundle SHA256SUMS\.bundle/);
    assert.match(notes, /cosign verify-blob --bundle PROVENANCE\.json\.bundle/);
    assert.match(notes, /--certificate-identity "https:\/\/github\.com\/bharathvbcr\/Manvi\/\.github\/workflows\/release\.yml@refs\/tags\/v0\.0\.5"/);
    assert.match(notes, /--certificate-oidc-issuer "https:\/\/token\.actions\.githubusercontent\.com"/);

    assert.equal(readFileSync(cosignLog, "utf8").trim(), "", "cosign must not run during RELEASE_DRY_RUN=1");
    assert.equal(existsSync(path.join(dist, "SHA256SUMS.bundle")), false);
    assert.equal(existsSync(path.join(dist, "PROVENANCE.json.bundle")), false);
    assert.match(publish.stdout, /dry run: skipping Cosign keyless signing/);
    assert.match(publish.stdout, /dry run, would run: gh release create v0\.0\.5/);
    assert.ok(publish.stdout.includes(`dist/${tarballName}`), publish.stdout);
    assert.ok(publish.stdout.includes("dist/serve.ops.schema.json"), publish.stdout);
    assert.ok(!publish.stdout.includes("SHA256SUMS.bundle"), publish.stdout);
    assert.ok(!publish.stdout.includes("PROVENANCE.json.bundle"), publish.stdout);
  });

  it("skips Cosign keyless signing when RELEASE_UNSIGNED=1", () => {
    const { top, root, dist, tag, commit } = setupPublishFixture({ unsigned: true });
    const { bin, cosignLog } = makeFakeBin(top, { cosignBehavior: "fail" });

    const publish = spawnSync("bash", [path.join(root, "scripts", "release-publish.sh")], {
      encoding: "utf8",
      env: {
        ...process.env,
        PATH: `${bin}:${process.env.PATH}`,
        COSIGN_LOG: cosignLog,
        GITHUB_BASE_REF: "",
        GH_REPO: "bharathvbcr/Manvi",
        RELEASE_TAG: tag,
        RELEASE_COMMIT: commit,
        RELEASE_DRY_RUN: "0",
        RELEASE_UNSIGNED: "1",
        GITHUB_REPOSITORY: "bharathvbcr/Manvi",
        GITHUB_WORKFLOW_REF: "bharathvbcr/Manvi/.github/workflows/release.yml@refs/tags/v0.0.5",
        GITHUB_RUN_ID: "42",
        GITHUB_RUN_ATTEMPT: "1",
        RUST_TOOLCHAIN: "1.100.0",
      },
    });
    // Non-dry-run without git tags stops at check-release --require-head; re-test with git tags and fake gh.
    assert.equal(publish.status, 1);

    const tagged = setupPublishFixture({ unsigned: true, withGitTags: true });
    const taggedBin = makeFakeBin(tagged.top, { cosignBehavior: "fail" });
    const unsignedRun = spawnSync("bash", [path.join(tagged.root, "scripts", "release-publish.sh")], {
      encoding: "utf8",
      env: {
        ...process.env,
        PATH: `${taggedBin.bin}:${process.env.PATH}`,
        COSIGN_LOG: taggedBin.cosignLog,
        GH_LOG: taggedBin.ghLog,
        GITHUB_BASE_REF: "",
        GH_REPO: "bharathvbcr/Manvi",
        RELEASE_TAG: tagged.tag,
        RELEASE_COMMIT: tagged.commit,
        RELEASE_DRY_RUN: "0",
        RELEASE_UNSIGNED: "1",
        GITHUB_REPOSITORY: "bharathvbcr/Manvi",
        GITHUB_WORKFLOW_REF: "bharathvbcr/Manvi/.github/workflows/release.yml@refs/tags/v0.0.5",
        GITHUB_RUN_ID: "42",
        GITHUB_RUN_ATTEMPT: "1",
        RUST_TOOLCHAIN: "1.100.0",
      },
    });
    assert.equal(unsignedRun.status, 0, `stdout:\n${unsignedRun.stdout}\nstderr:\n${unsignedRun.stderr}`);
    assert.equal(readFileSync(taggedBin.cosignLog, "utf8").trim(), "", "cosign must not run when RELEASE_UNSIGNED=1");
    assert.equal(existsSync(path.join(tagged.dist, "SHA256SUMS.bundle")), false);
    assert.equal(existsSync(path.join(tagged.dist, "PROVENANCE.json.bundle")), false);
    assert.match(unsignedRun.stdout, /unsigned release: skipping Cosign keyless signing/);
    const notes = readFileSync(path.join(tagged.dist, "RELEASE_NOTES.md"), "utf8");
    assert.match(notes, /Cosign keyless signature bundles.*skipped for unsigned runs/);
  });

  it("signs SHA256SUMS and PROVENANCE.json with Cosign keyless bundles and uploads them on non-dry-run publish", () => {
    for (const ghViewExists of [false, true]) {
      const { top, root, dist, tag, commit } = setupPublishFixture({
        withGitTags: true,
        withSidecarGenerator: true,
      });
      const { bin, cosignLog, ghLog } = makeFakeBin(top, { cosignBehavior: "sign", ghViewExists });

      const publish = spawnSync("bash", [path.join(root, "scripts", "release-publish.sh")], {
        encoding: "utf8",
        env: {
          ...process.env,
          PATH: `${bin}:${process.env.PATH}`,
          COSIGN_LOG: cosignLog,
          GH_LOG: ghLog,
          GITHUB_BASE_REF: "",
          GH_REPO: "bharathvbcr/Manvi",
          RELEASE_TAG: tag,
          RELEASE_COMMIT: commit,
          RELEASE_DRY_RUN: "0",
          RELEASE_UNSIGNED: "0",
          WAYLODE_RELEASE_MANIFEST_SIGNING_KEY: "test-key",
          GITHUB_REPOSITORY: "bharathvbcr/Manvi",
          GITHUB_WORKFLOW_REF: "bharathvbcr/Manvi/.github/workflows/release.yml@refs/tags/v0.0.5",
          GITHUB_RUN_ID: "42",
          GITHUB_RUN_ATTEMPT: "1",
          RUST_TOOLCHAIN: "1.100.0",
          VERIFY_RUN_URL: "https://github.com/bharathvbcr/Manvi/actions/runs/10",
          WAYLODE_RUN_URL: "https://github.com/bharathvbcr/GitPulse/actions/runs/20",
          VANI_RUN_URL: "https://github.com/bharathvbcr/Vani/actions/runs/30",
        },
      });
      assert.equal(publish.status, 0, `ghViewExists=${ghViewExists}\nstdout:\n${publish.stdout}\nstderr:\n${publish.stderr}`);

      const cosignCalls = readFileSync(cosignLog, "utf8").trim().split("\n").filter(Boolean);
      assert.deepEqual(cosignCalls, [
        "sign-blob --yes --bundle dist/SHA256SUMS.bundle dist/SHA256SUMS",
        "sign-blob --yes --bundle dist/PROVENANCE.json.bundle dist/PROVENANCE.json",
      ]);
      assert.equal(existsSync(path.join(dist, "SHA256SUMS.bundle")), true);
      assert.equal(existsSync(path.join(dist, "PROVENANCE.json.bundle")), true);
      assert.equal(existsSync(path.join(dist, "waylode-sidecar-manifest.json")), true);

      const ghCalls = readFileSync(ghLog, "utf8").trim().split("\n").filter(Boolean);
      const uploadCmd = ghViewExists
        ? ghCalls.find((c) => c.startsWith(`release upload ${tag} `))
        : ghCalls.find((c) => c.startsWith(`release create ${tag} `));
      assert.ok(uploadCmd, `expected gh release ${ghViewExists ? "upload" : "create"} call, got:\n${ghCalls.join("\n")}`);
      assert.ok(uploadCmd.includes("dist/SHA256SUMS.bundle"), uploadCmd);
      assert.ok(uploadCmd.includes("dist/PROVENANCE.json.bundle"), uploadCmd);
      assert.ok(uploadCmd.includes("dist/waylode-sidecar-manifest.json"), uploadCmd);
    }
  });

  it("fails before publishing when cosign fails on a non-dry-run publish", () => {
    const { top, root, tag, commit } = setupPublishFixture({
      withGitTags: true,
      withSidecarGenerator: true,
    });
    const { bin, cosignLog, ghLog } = makeFakeBin(top, { cosignBehavior: "fail" });

    const publish = spawnSync("bash", [path.join(root, "scripts", "release-publish.sh")], {
      encoding: "utf8",
      env: {
        ...process.env,
        PATH: `${bin}:${process.env.PATH}`,
        COSIGN_LOG: cosignLog,
        GH_LOG: ghLog,
        GITHUB_BASE_REF: "",
        GH_REPO: "bharathvbcr/Manvi",
        RELEASE_TAG: tag,
        RELEASE_COMMIT: commit,
        RELEASE_DRY_RUN: "0",
        RELEASE_UNSIGNED: "0",
        WAYLODE_RELEASE_MANIFEST_SIGNING_KEY: "test-key",
        GITHUB_REPOSITORY: "bharathvbcr/Manvi",
        GITHUB_WORKFLOW_REF: "bharathvbcr/Manvi/.github/workflows/release.yml@refs/tags/v0.0.5",
        GITHUB_RUN_ID: "42",
        GITHUB_RUN_ATTEMPT: "1",
        RUST_TOOLCHAIN: "1.100.0",
      },
    });
    assert.notEqual(publish.status, 0);
    assert.equal(readFileSync(ghLog, "utf8").trim(), "", "gh must not be invoked when cosign fails");
  });
});
