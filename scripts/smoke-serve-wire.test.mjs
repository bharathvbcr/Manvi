import assert from "node:assert/strict";
import { chmodSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { test } from "node:test";

import { ALWAYS_OPS, runSmoke } from "./smoke-serve-wire.mjs";

function makeFakeServeBinary(jsBody) {
  const dir = mkdtempSync(path.join(tmpdir(), "fake-manvi-serve-"));
  const bin = path.join(dir, "manvi");
  writeFileSync(
    bin,
    `#!/usr/bin/env node\nimport readline from "node:readline";\nconst rl = readline.createInterface({ input: process.stdin });\n${jsBody}\n`,
  );
  chmodSync(bin, 0o755);
  return { dir, bin };
}

test("smoke-serve-wire fails on malformed JSON envelope", async () => {
  const { dir, bin } = makeFakeServeBinary(`
    rl.on("line", () => {
      process.stdout.write("not-json-at-all\\n");
    });
  `);
  try {
    await assert.rejects(() => runSmoke(bin), /malformed JSON response line/);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("smoke-serve-wire fails on envelope missing required fields", async () => {
  const { dir, bin } = makeFakeServeBinary(`
    rl.on("line", () => {
      process.stdout.write(JSON.stringify({ ok: true, result: {} }) + "\\n");
    });
  `);
  try {
    await assert.rejects(() => runSmoke(bin), /response\.id must be a string/);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("smoke-serve-wire fails when an always op returns an unexpected error code", async () => {
  const { dir, bin } = makeFakeServeBinary(`
    rl.on("line", (line) => {
      const req = JSON.parse(line);
      if (req.op === "hello" && req.params && req.params.protocol === 1) {
        process.stdout.write(JSON.stringify({
          id: req.id,
          ok: true,
          result: {
            protocol: 1,
            ops: ${JSON.stringify(ALWAYS_OPS)},
            posture: "host",
            op_limits: {},
          },
        }) + "\\n");
        return;
      }
      process.stdout.write(JSON.stringify({
        id: req.id,
        ok: false,
        error: { code: "E_INTERNAL", message: "unexpected failure" },
      }) + "\\n");
    });
  `);
  try {
    await assert.rejects(() => runSmoke(bin), /unexpected hello mismatch error code: E_INTERNAL/);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("smoke-serve-wire fails if non-hello request succeeds while protocol mismatch should be latched", async () => {
  const { dir, bin } = makeFakeServeBinary(`
    rl.on("line", (line) => {
      const req = JSON.parse(line);
      if (req.op === "hello" && req.params && req.params.protocol === 1) {
        process.stdout.write(JSON.stringify({
          id: req.id,
          ok: true,
          result: {
            protocol: 1,
            ops: ${JSON.stringify(ALWAYS_OPS)},
            posture: "host",
            op_limits: {},
          },
        }) + "\\n");
        return;
      }
      if (req.op === "hello") {
        process.stdout.write(JSON.stringify({
          id: req.id,
          ok: false,
          error: { code: "E_BAD_REQUEST", message: "protocol mismatch" },
        }) + "\\n");
        return;
      }
      process.stdout.write(JSON.stringify({
        id: req.id,
        ok: true,
        result: { action: "allow", rule: "none", severity: "none" },
      }) + "\\n");
    });
  `);
  try {
    await assert.rejects(() => runSmoke(bin), /non-hello request must fail while protocol mismatch is latched/);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});
