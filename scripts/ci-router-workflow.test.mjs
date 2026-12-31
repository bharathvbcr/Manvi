import { test } from "node:test";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { existsSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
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

test("ci-router.yml exists and is the single build/test pull_request router for Manvi", () => {
  const routerPath = path.join(WORKFLOW_DIR, "ci-router.yml");
  assert.ok(existsSync(routerPath), "missing .github/workflows/ci-router.yml");
  const raw = readFileSync(routerPath, "utf8");
  const code = stripComments(raw);

  assert.equal(hasEvent(raw, "pull_request"), true, "ci-router.yml must trigger on pull_request");
  const head = stripComments(workflowHeader(raw));
  assert.doesNotMatch(head, /^\s+paths:/m, "ci-router.yml pull_request trigger must be unfiltered (no paths:)");
  assert.match(head, /^permissions:\n {2}contents: read$/m, "ci-router.yml must use read-only contents: read");
  assert.doesNotMatch(code, /:\s*write\b/, "ci-router.yml must not request write permissions");
  assert.match(code, /^ {2}detect-changes:/m, "ci-router.yml must define detect-changes job");
  assert.match(code, /\bdocs_only\b/, "detect-changes must classify docs_only");
  assert.match(code, /\bpin_only\b/, "detect-changes must classify pin_only");
  assert.match(code, /uses:\s*\.\/\.github\/workflows\/verify\.yml\b/, "ci-router.yml must invoke verify.yml via workflow_call");
  assert.match(code, /uses:\s*\.\/\.github\/workflows\/pin-parity\.yml\b/, "ci-router.yml must invoke pin-parity.yml via workflow_call");
  assert.match(code, /^ {2}gate:/m, "ci-router.yml must define a final gate aggregation job");
  assert.match(code.slice(code.indexOf("\n  gate:\n")), /^\s+if:.*always\(\)/m, "gate job must use if: always()");
});

test("verify.yml and pin-parity.yml use workflow_call instead of direct pull_request triggers", () => {
  for (const name of ["verify.yml", "pin-parity.yml"]) {
    const yaml = readFileSync(path.join(WORKFLOW_DIR, name), "utf8");
    assert.equal(hasEvent(yaml, "pull_request"), false, `${name} must not trigger directly on pull_request; route via ci-router.yml`);
    assert.equal(hasEvent(yaml, "workflow_call"), true, `${name} must declare workflow_call`);
    assert.equal(hasEvent(yaml, "push"), true, `${name} must retain its push trigger`);
    assert.equal(hasEvent(yaml, "workflow_dispatch"), true, `${name} must retain its workflow_dispatch trigger`);
  }
});

test("Manvi has at most 3 pull_request/pull_request_target workflows and no duplicate PR cargo/go builds", () => {
  const workflows = readWorkflows();
  const prWorkflows = Object.entries(workflows)
    .filter(([, yaml]) => hasEvent(yaml, "pull_request") || hasEvent(yaml, "pull_request_target"))
    .map(([name]) => name)
    .sort();
  assert.deepEqual(
    prWorkflows,
    ["ci-router.yml", "dependency-review.yml", "labeler.yml"],
    `expected exactly 3 PR workflows (ci-router.yml, dependency-review.yml, labeler.yml), got: ${prWorkflows.join(", ")}`,
  );
});

test("ci-router.yml and pin-parity.yml pin every external GitHub Action by 40-char commit SHA", () => {
  for (const name of ["ci-router.yml", "pin-parity.yml"]) {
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

function extractRunBlock(yaml, marker) {
  const lines = yaml.split(/\r?\n/);
  for (let i = 0; i < lines.length; i++) {
    const m = /^(\s*)(?:-\s+)?run:\s*\|\s*$/.exec(lines[i]);
    if (!m) continue;
    const indent = m[1].length;
    const body = [];
    for (let j = i + 1; j < lines.length; j++) {
      if (lines[j].trim() === "") {
        body.push("");
        continue;
      }
      const nextIndent = /^ */.exec(lines[j])?.[0].length ?? 0;
      if (nextIndent <= indent) break;
      body.push(lines[j]);
    }
    const text = body.join("\n");
    if (text.includes(marker)) return text;
  }
  return null;
}

test("ci-router.yml skips heavy verify legs on docs-only and pin-only PRs and enables them on code changes", () => {
  const router = readFileSync(path.join(WORKFLOW_DIR, "ci-router.yml"), "utf8");
  const classifyBody = extractRunBlock(router, "CHANGED_FILES_OVERRIDE");
  assert.ok(classifyBody, "classify run block not found in ci-router.yml");

  const runClassify = (files) => {
    const tmp = mkdtempSync(path.join(os.tmpdir(), "manvi-router-"));
    try {
      const outFile = path.join(tmp, "out");
      writeFileSync(outFile, "");
      const res = spawnSync("bash", ["-e", "-c", classifyBody], {
        encoding: "utf8",
        env: {
          ...process.env,
          GITHUB_OUTPUT: outFile,
          CHANGED_FILES_OVERRIDE: files.join("\n"),
          BASE_SHA: "0".repeat(40),
          HEAD_SHA: "1".repeat(40),
        },
      });
      assert.equal(res.status, 0, res.stdout + res.stderr);
      return Object.fromEntries(
        readFileSync(outFile, "utf8")
          .trim()
          .split("\n")
          .filter(Boolean)
          .map((line) => line.split("=")),
      );
    } finally {
      rmSync(tmp, { recursive: true, force: true });
    }
  };

  assert.deepEqual(runClassify(["README.md", "docs/guide.md"]), {
    docs_only: "true",
    pin_only: "false",
    run_verify_full: "false",
    run_source_parity: "false",
    run_pin_parity: "false",
  });

  assert.deepEqual(runClassify(["scripts/module-pins.txt"]), {
    docs_only: "false",
    pin_only: "true",
    run_verify_full: "false",
    run_source_parity: "true",
    run_pin_parity: "true",
  });

  assert.deepEqual(runClassify(["manvi/agent/loop.go"]), {
    docs_only: "false",
    pin_only: "false",
    run_verify_full: "true",
    run_source_parity: "true",
    run_pin_parity: "true",
  });
});

test("ci-router.yml gate job passes with skipped jobs and fails on failure or cancellation", () => {
  const router = readFileSync(path.join(WORKFLOW_DIR, "ci-router.yml"), "utf8");
  const gateBody = extractRunBlock(router, "RESULT_DETECT_CHANGES");
  assert.ok(gateBody, "gate run block not found in ci-router.yml");

  const runGate = (overrides = {}) =>
    spawnSync("bash", ["-e", "-c", gateBody], {
      encoding: "utf8",
      env: {
        ...process.env,
        RESULT_DETECT_CHANGES: "success",
        RESULT_DOCS_CHECKS: "skipped",
        RESULT_PIN_PARITY: "success",
        RESULT_VERIFY: "success",
        ...overrides,
      },
    });

  assert.equal(runGate().status, 0);
  assert.equal(
    runGate({ RESULT_DOCS_CHECKS: "success", RESULT_PIN_PARITY: "skipped", RESULT_VERIFY: "skipped" }).status,
    0,
    "docs-only PR must pass gate",
  );
  assert.equal(runGate({ RESULT_VERIFY: "failure" }).status, 1, "failed verify must fail gate");
  assert.equal(runGate({ RESULT_PIN_PARITY: "cancelled" }).status, 1, "cancelled pin-parity must fail gate");
  assert.equal(runGate({ RESULT_DETECT_CHANGES: "failure" }).status, 1, "failed detect-changes must fail gate");
});
