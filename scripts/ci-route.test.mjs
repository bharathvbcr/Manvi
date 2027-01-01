import { test } from "node:test";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, renameSync, rmSync, writeFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const HERE = path.dirname(fileURLToPath(import.meta.url));
const ROOT = path.join(HERE, "..");
const WORKFLOW_DIR = path.join(ROOT, ".github/workflows");

function readWorkflows(dir = WORKFLOW_DIR) {
  return Object.fromEntries(
    readdirSync(dir)
      .filter((f) => f.endsWith(".yml") || f.endsWith(".yaml"))
      .sort()
      .map((f) => [f, readFileSync(path.join(dir, f), "utf8")]),
  );
}

function stripComments(yaml) {
  return yaml
    .split(/\r?\n/)
    .filter((l) => !/^\s*#/.test(l))
    .join("\n");
}

function workflowHeader(yaml) {
  const jobsAt = yaml.search(/^jobs\s*:/m);
  return jobsAt === -1 ? yaml : yaml.slice(0, jobsAt);
}

function hasEvent(yaml, eventName) {
  const head = stripComments(workflowHeader(yaml));
  let inOn = false;
  for (const line of head.split(/\r?\n/)) {
    const top = /^(on|permissions|env|concurrency|name|jobs|defaults)\s*:/.exec(line);
    if (top) {
      inOn = top[1] === "on";
      const inline = /^on\s*:\s*\[(.*)\]/.exec(line);
      if (inline && inline[1].split(",").some((p) => p.trim() === eventName)) return true;
      continue;
    }
    if (!inOn) continue;
    if (new RegExp(`^\\s*-\\s*${eventName}\\s*$`).test(line)) return true;
    if (new RegExp(`^\\s*${eventName}\\s*:`).test(line)) return true;
  }
  return false;
}

const REQUIRED = ["checks (ubuntu-latest)", "checks (macos-latest)", "bench (ubuntu-latest)", "bench (macos-latest)"];

function job(yaml, id) {
  const code = stripComments(yaml);
  const at = code.indexOf(`\n  ${id}:\n`);
  assert.notEqual(at, -1, `verify.yml has no job ${id}`);
  const rest = code.slice(at + 1);
  const end = rest.slice(1).search(/^ {2}[a-z][a-z-]*:$/m);
  return end === -1 ? rest : rest.slice(0, end + 1);
}

// Branch protection waits for these four names. They are reported only while
// verify.yml itself starts on every pull request (a called workflow reports
// "caller / name") and its matrix always holds all four.
test("the required checks are reported under their own names on every pull request", () => {
  const yaml = readFileSync(path.join(WORKFLOW_DIR, "verify.yml"), "utf8");
  assert.equal(hasEvent(yaml, "pull_request"), true, "verify.yml must start on pull_request itself");
  assert.doesNotMatch(stripComments(workflowHeader(yaml)), /^\s+(paths|paths-ignore|types):/m, "the trigger must be unfiltered");
  const gate = job(yaml, "gate");
  assert.match(gate, /^ {4}name: \$\{\{ matrix\.leg \}\} \(\$\{\{ matrix\.os \}\}\)$/m);
  assert.match(gate, /^ {4}if: \$\{\{ !cancelled\(\) \}\}$/m, "a job skipped by `if` reports under its unexpanded name");
  const os = /^ {8}os: \[(.*)\]$/m.exec(gate)[1].split(",").map((x) => x.trim());
  const leg = /^ {8}leg: \[(.*)\]$/m.exec(gate)[1].split(",").map((x) => x.trim());
  const excluded = JSON.parse(/^ {8}exclude: .*docs_only == 'true' && '(\[.*?\])' \|\| '\[\]'/m.exec(gate)[1]);
  const kept = os.flatMap((o) => leg.filter((l) => !excluded.some((x) => x.os === o && x.leg === l)).map((l) => `${l} (${o})`));
  for (const name of REQUIRED) assert.ok(kept.includes(name), `a prose-only pull request would never report ${name}`);
  for (const l of leg) assert.ok(kept.some((k) => k.startsWith(`${l} (`)), `every platform of ${l} is excluded, so its include entry becomes a job without one`);
});

test("a route job that fails or is skipped leaves nothing out", () => {
  const yaml = readFileSync(path.join(WORKFLOW_DIR, "verify.yml"), "utf8");
  for (const id of ["windows", "devcouncil-main-compat"]) {
    assert.match(job(yaml, id), /^ {4}if: \$\{\{ !cancelled\(\) && needs\.route\.outputs\.docs_only != 'true' \}\}$/m, id);
  }
  assert.doesNotMatch(job(yaml, "source-parity"), /^ {4}(if|needs):/m);
  assert.doesNotMatch(stripComments(yaml), /docs_only == 'false'/);
});

test("pull requests start only the known workflows", () => {
  const started = Object.entries(readWorkflows())
    .filter(([, yaml]) => hasEvent(yaml, "pull_request") || hasEvent(yaml, "pull_request_target"))
    .map(([name]) => name);
  assert.deepEqual(started, ["auto-merge.yml", "dependency-review.yml", "labeler.yml", "pin-parity.yml", "verify.yml"]);
});

test("verify.yml and pin-parity.yml pin every external GitHub Action by 40-char commit SHA", () => {
  for (const name of ["verify.yml", "pin-parity.yml"]) {
    const filePath = path.join(WORKFLOW_DIR, name);
    assert.ok(existsSync(filePath), `missing ${name}`);
    const code = stripComments(readFileSync(filePath, "utf8"));
    for (const m of code.matchAll(/(?:^|\s)uses:\s*['"]?([^'"\s#]+)/gm)) {
      const ref = m[1];
      if (ref.startsWith("./")) continue;
      assert.match(ref, /^[^@]+@[0-9a-f]{40}$/, `${name}: action must be pinned by 40-char commit SHA: ${ref}`);
    }
  }
});

const SCRIPT = path.join(HERE, "ci-route.sh");

const route = (args, input = "", cwd = ROOT) => {
  const res = spawnSync("bash", [SCRIPT, ...args], { encoding: "utf8", input, cwd });
  assert.equal(res.status, 0, res.stdout + res.stderr);
  return res.stdout.trim();
};

test("only a list of nothing but prose is docs_only", () => {
  const files = (...f) => route(["--files"], f.join("\n") + "\n");
  assert.equal(files("README.md", "docs/guide.md"), "docs_only=true");
  assert.equal(files("docs/a/b.html", "LICENSE-MIT", ".github/ISSUE_TEMPLATE/bug.yml"), "docs_only=true");
  for (const f of [
    "manvi/agent/loop.go",
    "manvi/README.md",
    "scripts/module-pins.txt",
    ".github/workflows/verify.yml",
    "docs/gen.mjs",
    "changelog.d/1-x.json",
    '"docs/caf\\303\\251.md"',
  ]) {
    assert.equal(files("docs/guide.md", f), "docs_only=false", f);
  }
  assert.equal(files(""), "docs_only=false", "an empty list says nothing");
});

test("commits that cannot be compared, and source moved into docs/, run everything", () => {
  assert.equal(route(["0".repeat(40), "1".repeat(40)]), "docs_only=false");
  const dir = mkdtempSync(path.join(os.tmpdir(), "ci-route-"));
  try {
    const git = (...args) => {
      const res = spawnSync("git", ["-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", ...args], { cwd: dir, encoding: "utf8" });
      assert.equal(res.status, 0, res.stderr);
      return res.stdout.trim();
    };
    git("init", "-q");
    mkdirSync(path.join(dir, "docs"));
    writeFileSync(path.join(dir, "main.md.go"), "package main\n// enough text to be seen as one file\n");
    writeFileSync(path.join(dir, "docs/a.md"), "a\n");
    git("add", "-A");
    git("commit", "-qm", "one");
    const base = git("rev-parse", "HEAD");
    writeFileSync(path.join(dir, "docs/a.md"), "b\n");
    git("commit", "-qam", "two");
    const prose = git("rev-parse", "HEAD");
    assert.equal(route([base, prose], "", dir), "docs_only=true");
    renameSync(path.join(dir, "main.md.go"), path.join(dir, "docs/main.md"));
    git("add", "-A");
    git("commit", "-qm", "three");
    assert.equal(route([prose, git("rev-parse", "HEAD")], "", dir), "docs_only=false");
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});
