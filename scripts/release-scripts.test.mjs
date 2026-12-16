// Tests for the release signing preflight and the rollback script. Neither
// workflow can run here, so the scripts are exercised directly: signing
// through its refusal paths (the codesign path needs macOS secrets), rollback
// against a fake `gh` that records every call.
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { after, describe, it } from "node:test";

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
  writeFileSync(log, "");
  const gh = path.join(bin, "gh");
  writeFileSync(
    gh,
    `#!/usr/bin/env bash
set -euo pipefail
echo "$*" >> "$GH_LOG"
if [[ " $* " == *" --method POST "* ]]; then
  cat >/dev/null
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
  return { dir, bin, log };
}

function runConsumerGate(extra = {}) {
  const { dir, bin, log } = fakeConsumerGh();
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
  };
}

describe("release-consumer-gate.sh", () => {
  it("fails closed without dispatching when CONSUMER_DISPATCH_TOKEN is missing", () => {
    const { result, calls } = runConsumerGate({ CONSUMER_DISPATCH_TOKEN: "" });
    assert.equal(result.status, 1);
    assert.match(result.stderr, /MANVI_CONSUMER_DISPATCH_TOKEN/);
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
});

describe("release-bench-gate.sh and bench-live.yml release gating", () => {
  const HOSTED_BASELINE = path.join(REPO_ROOT, "bench", "ci", "live-baselines", "hosted-anthropic.json");
  const LOCAL_BASELINE = path.join(REPO_ROOT, "bench", "ci", "live-baselines", "local-ollama.json");

  function writeCandidateResults({ baselinePath, tag, mutateRow }) {
    const dir = temp("manvi-bench-gate-");
    const base = JSON.parse(readFileSync(baselinePath, "utf8"));
    const cellKey = Object.keys(base.cells)[0];
    const [model, configName] = cellKey.split("|");
    const proto = base.provenance[cellKey].protocol;
    const tasks = Object.keys(base.per_task[cellKey]).sort();
    const cellDir = path.join(dir, `${model}__${configName}__${tag}`);
    mkdirSync(cellDir, { recursive: true });

    const rows = [];
    for (let rep = 0; rep < 3; rep += 1) {
      for (let i = 0; i < tasks.length; i += 1) {
        const row = {
          task: tasks[i],
          rep,
          harness: "manvi",
          seed: rep,
          passed: true,
          finished: true,
          stop_reason: "end_turn",
          steps: 5,
          tool_calls: 8,
          wall_s: 15.0,
          prompt_tokens: 12000,
          output_tokens: 1400,
          tool_errors: 0,
          tool_call_telemetry: {
            malformed_calls: 0,
            fallback_parses: 0,
            arguments_repaired: 0,
          },
        };
        if (mutateRow) mutateRow(row, i, rep);
        rows.push(row);
      }
    }
    const summary = {
      model,
      config: { name: configName, runner: "manvibench" },
      protocol: proto,
      repeat: 3,
      rep_offset: 0,
      seed_base: 0,
      n: rows.length,
      passed: rows.filter((r) => r.passed).length,
      pass_rate: (100 * rows.filter((r) => r.passed).length) / rows.length,
      wall_s: rows.reduce((a, r) => a + r.wall_s, 0),
      prompt_tokens: rows.reduce((a, r) => a + r.prompt_tokens, 0),
      output_tokens: rows.reduce((a, r) => a + r.output_tokens, 0),
      tool_calls: rows.reduce((a, r) => a + r.tool_calls, 0),
      tool_errors: rows.reduce((a, r) => a + r.tool_errors, 0),
      rows,
    };
    writeFileSync(path.join(cellDir, "summary.json"), JSON.stringify(summary, null, 2));
    return { dir, gateOut: path.join(dir, "gate.json"), auditOut: path.join(dir, "audit.json") };
  }

  function runBenchGate(env) {
    return spawnSync("bash", [path.join(REPO_ROOT, "scripts", "release-bench-gate.sh")], {
      encoding: "utf8",
      env: { ...process.env, ...env },
    });
  }

  it("passes cleanly when hosted and local candidate sweeps match baselines", () => {
    const { dir, gateOut } = writeCandidateResults({ baselinePath: HOSTED_BASELINE, tag: "rc-pass" });
    const res = runBenchGate({
      RESULTS_DIR: dir,
      BENCH_TAG: "rc-pass",
      BASELINE_PATH: HOSTED_BASELINE,
      GATE_JSON_OUT: gateOut,
      REQUIRE_SEEDED: "1",
    });
    assert.equal(res.status, 0, res.stderr + res.stdout);
    const report = JSON.parse(readFileSync(gateOut, "utf8"));
    assert.equal(report.regression_gate.passed, true);
    assert.equal(report.regression_gate.strict_gate, true);
  });

  it("blocks release publication on an injected pass-rate drop", () => {
    const { dir, gateOut } = writeCandidateResults({
      baselinePath: HOSTED_BASELINE,
      tag: "rc-drop",
      mutateRow: (row, i) => {
        if (i < 10) row.passed = false;
      },
    });
    const res = runBenchGate({
      RESULTS_DIR: dir,
      BENCH_TAG: "rc-drop",
      BASELINE_PATH: HOSTED_BASELINE,
      GATE_JSON_OUT: gateOut,
    });
    assert.equal(res.status, 1, res.stdout);
    const report = JSON.parse(readFileSync(gateOut, "utf8"));
    assert.equal(report.regression_gate.passed, false);
    assert.ok(report.regression_gate.failure_reasons.includes("regression"));
  });

  it("blocks release publication on an injected decoding-rate spike", () => {
    const { dir, gateOut } = writeCandidateResults({
      baselinePath: LOCAL_BASELINE,
      tag: "rc-dec",
      mutateRow: (row) => {
        row.tool_call_telemetry.malformed_calls = 2;
      },
    });
    const res = runBenchGate({
      RESULTS_DIR: dir,
      BENCH_TAG: "rc-dec",
      BASELINE_PATH: LOCAL_BASELINE,
      GATE_JSON_OUT: gateOut,
      REQUIRE_SEEDED: "1",
    });
    assert.equal(res.status, 1, res.stdout);
    const report = JSON.parse(readFileSync(gateOut, "utf8"));
    assert.ok(report.regression_gate.failure_reasons.includes("tool_call_decoding_regression"));
  });

  it("blocks local GPU release gate when rows are unseeded (REQUIRE_SEEDED=1)", () => {
    const { dir, gateOut } = writeCandidateResults({
      baselinePath: LOCAL_BASELINE,
      tag: "rc-unseeded",
      mutateRow: (row) => {
        row.seed = null;
      },
    });
    const res = runBenchGate({
      RESULTS_DIR: dir,
      BENCH_TAG: "rc-unseeded",
      BASELINE_PATH: LOCAL_BASELINE,
      GATE_JSON_OUT: gateOut,
      REQUIRE_SEEDED: "1",
    });
    assert.equal(res.status, 1);
    assert.match(res.stderr, /unseeded rows/);
  });

  it("enforces auditable break-glass override strictly for unserved_episodes with required justification", () => {
    const { dir, gateOut, auditOut } = writeCandidateResults({
      baselinePath: HOSTED_BASELINE,
      tag: "rc-unserved",
      mutateRow: (row, i, rep) => {
        if (i === 0 && rep === 0) {
          row.passed = false;
          row.stop_reason = "error:AccountRefused";
          row.error = "HTTP 402 provider account refusal";
          row.steps = 0;
          row.tool_calls = 0;
          row.prompt_tokens = 0;
          row.output_tokens = 0;
        }
      },
    });
    // Without break-glass: fails closed.
    const blocked = runBenchGate({
      RESULTS_DIR: dir,
      BENCH_TAG: "rc-unserved",
      BASELINE_PATH: HOSTED_BASELINE,
      GATE_JSON_OUT: gateOut,
    });
    assert.equal(blocked.status, 1);

    // Break-glass without reason: refused.
    const noReason = runBenchGate({
      RESULTS_DIR: dir,
      BENCH_TAG: "rc-unserved",
      BASELINE_PATH: HOSTED_BASELINE,
      GATE_JSON_OUT: gateOut,
      BREAK_GLASS_UNSERVED_OVERRIDE: "true",
      BREAK_GLASS_REASON: "   ",
    });
    assert.equal(noReason.status, 1);
    assert.match(noReason.stderr, /BREAK_GLASS_REASON/);

    // Break-glass with reason when ONLY unserved_episodes failed: succeeds and writes audit record.
    const waived = runBenchGate({
      RESULTS_DIR: dir,
      BENCH_TAG: "rc-unserved",
      BASELINE_PATH: HOSTED_BASELINE,
      GATE_JSON_OUT: gateOut,
      BREAK_GLASS_UNSERVED_OVERRIDE: "true",
      BREAK_GLASS_REASON: "Anthropic 402/outage incident #42; local GPU cell green",
      BREAK_GLASS_AUDIT_OUT: auditOut,
    });
    assert.equal(waived.status, 0, waived.stderr + waived.stdout);
    const audit = JSON.parse(readFileSync(auditOut, "utf8"));
    assert.equal(audit.override, "break_glass_unserved_episodes");
    assert.match(audit.reason, /Anthropic 402\/outage/);

    // Break-glass MUST NOT waive a co-occurring pass-rate drop.
    const both = writeCandidateResults({
      baselinePath: HOSTED_BASELINE,
      tag: "rc-both",
      mutateRow: (row, i, rep) => {
        if (i === 0 && rep === 0) {
          row.passed = false;
          row.stop_reason = "error:AccountRefused";
          row.steps = 0;
          row.tool_calls = 0;
          row.prompt_tokens = 0;
          row.output_tokens = 0;
        } else if (i < 10) {
          row.passed = false;
        }
      },
    });
    const refusedBoth = runBenchGate({
      RESULTS_DIR: both.dir,
      BENCH_TAG: "rc-both",
      BASELINE_PATH: HOSTED_BASELINE,
      GATE_JSON_OUT: both.gateOut,
      BREAK_GLASS_UNSERVED_OVERRIDE: "true",
      BREAK_GLASS_REASON: "Trying to waive real regression",
    });
    assert.equal(refusedBoth.status, 1);
    assert.match(refusedBoth.stderr, /break-glass override refused/);
  });

  it("bench-live.yml never triggers on pull_request and release.yml blocks publish on bench-gate", () => {
    const benchLive = readFileSync(path.join(REPO_ROOT, ".github/workflows/bench-live.yml"), "utf8");
    const benchLiveNoComments = benchLive.split("\n").filter((l) => !/^\s*#/.test(l)).join("\n");
    const releaseYml = readFileSync(path.join(REPO_ROOT, ".github/workflows/release.yml"), "utf8");
    assert.doesNotMatch(benchLiveNoComments, /^\s*pull_request(_target)?:/m, "self-hosted GPU workflow must never trigger on pull_request");
    assert.match(benchLiveNoComments, /workflow_call:/);
    assert.match(benchLiveNoComments, /schedule:/);
    assert.match(benchLiveNoComments, /workflow_dispatch:/);
    assert.match(benchLiveNoComments, /runs-on:\s*\[self-hosted,\s*linux,\s*gpu\]/);
    assert.doesNotMatch(benchLiveNoComments, /--allow-uncontained/);
    assert.doesNotMatch(benchLiveNoComments, /--share-gpu/);
    assert.match(releaseYml, /uses:\s*\.\/\.github\/workflows\/bench-live\.yml/);
    assert.match(releaseYml, /needs:\s*\[gate,\s*build,\s*consumer-gate,\s*bench-gate\]/);
  });
});

