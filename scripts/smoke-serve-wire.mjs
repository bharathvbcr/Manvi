#!/usr/bin/env node
// Standalone black-box NDJSON wire smoke harness for `manvi serve`.
//
// Starts the compiled `manvi` binary in `serve` mode over stdio, sends
// protocol 1 NDJSON requests for `hello` and every `always` operation
// (including negative/error-code cases and malformed-line resilience), and
// asserts the response envelope structure and error codes.
//
// Usage:
//   node scripts/smoke-serve-wire.mjs <path-to-manvi-binary>
//   MANVI_SMOKE_BIN=/path/to/manvi node scripts/smoke-serve-wire.mjs
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import readline from "node:readline";

const ALWAYS_OPS = [
  "capability.probe",
  "chat.forget",
  "chat.prepare",
  "chat.settle",
  "hello",
  "local.scan",
  "policy.check.command",
  "policy.check.file",
];

const REQUEST_TIMEOUT_MS = Number(process.env.MANVI_SMOKE_TIMEOUT_MS || "15000");

function assertEnvelope(rawLine, expectedId) {
  let resp;
  try {
    resp = JSON.parse(rawLine);
  } catch (err) {
    throw new Error(`malformed JSON response line: ${JSON.stringify(rawLine)} (${err.message})`);
  }
  assert.ok(resp !== null && typeof resp === "object" && !Array.isArray(resp), `response must be a JSON object: ${rawLine}`);
  assert.equal(typeof resp.id, "string", `response.id must be a string: ${rawLine}`);
  if (expectedId !== null) {
    assert.equal(resp.id, expectedId, `response.id mismatch: got ${JSON.stringify(resp.id)}, want ${JSON.stringify(expectedId)}`);
  }
  assert.equal(typeof resp.ok, "boolean", `response.ok must be a boolean: ${rawLine}`);
  if (resp.ok) {
    assert.equal(resp.error, undefined, `ok:true response must not include error: ${rawLine}`);
    assert.notEqual(resp.result, undefined, `ok:true response must include result: ${rawLine}`);
  } else {
    assert.equal(resp.result, undefined, `ok:false response must not include result: ${rawLine}`);
    assert.ok(resp.error !== null && typeof resp.error === "object" && !Array.isArray(resp.error), `ok:false response must include error object: ${rawLine}`);
    assert.ok(typeof resp.error.code === "string" && resp.error.code.length > 0, `error.code must be a non-empty string: ${rawLine}`);
    assert.ok(typeof resp.error.message === "string" && resp.error.message.length > 0, `error.message must be a non-empty string: ${rawLine}`);
    if (resp.error.retryable !== undefined) {
      assert.equal(typeof resp.error.retryable, "boolean", `error.retryable must be a boolean: ${rawLine}`);
    }
  }
  return resp;
}

export async function runSmoke(binaryPath) {
  const workDir = mkdtempSync(path.join(tmpdir(), "manvi-wire-smoke-"));
  let stderr = "";
  const child = spawn(binaryPath, ["serve"], {
    cwd: workDir,
    env: { ...process.env, MANVI_HARNESS_INIT_ENABLED: "false" },
    stdio: ["pipe", "pipe", "pipe"],
  });
  child.stderr.on("data", (chunk) => {
    stderr += chunk.toString("utf8");
  });

  const rl = readline.createInterface({ input: child.stdout, crlfDelay: Infinity });
  const pendingLines = [];
  const waiters = [];
  let closed = false;

  rl.on("line", (line) => {
    if (waiters.length > 0) {
      waiters.shift().resolve(line);
    } else {
      pendingLines.push(line);
    }
  });
  rl.on("close", () => {
    closed = true;
    while (waiters.length > 0) {
      waiters.shift().reject(new Error(`manvi serve stdout closed unexpectedly (stderr: ${stderr.trim()})`));
    }
  });

  const exitPromise = new Promise((resolve, reject) => {
    child.on("error", reject);
    child.on("exit", (code, signal) => resolve({ code, signal }));
  });

  function readLine(label) {
    if (pendingLines.length > 0) {
      return Promise.resolve(pendingLines.shift());
    }
    if (closed) {
      return Promise.reject(new Error(`manvi serve stdout already closed before ${label} (stderr: ${stderr.trim()})`));
    }
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        const idx = waiters.findIndex((w) => w.resolve === wrappedResolve);
        if (idx >= 0) waiters.splice(idx, 1);
        reject(new Error(`timed out waiting for response to ${label} after ${REQUEST_TIMEOUT_MS}ms (stderr: ${stderr.trim()})`));
      }, REQUEST_TIMEOUT_MS);
      const wrappedResolve = (line) => {
        clearTimeout(timer);
        resolve(line);
      };
      const wrappedReject = (err) => {
        clearTimeout(timer);
        reject(err);
      };
      waiters.push({ resolve: wrappedResolve, reject: wrappedReject });
    });
  }

  async function call(id, op, params) {
    const req = params === undefined ? { id, op } : { id, op, params };
    child.stdin.write(`${JSON.stringify(req)}\n`);
    const raw = await readLine(`${op} (${id})`);
    return assertEnvelope(raw, id);
  }

  async function sendRaw(rawLine, expectedId, label) {
    child.stdin.write(`${rawLine}\n`);
    const raw = await readLine(label);
    return assertEnvelope(raw, expectedId);
  }

  try {
    // 1. hello (happy path + protocol mismatch error)
    const hello = await call("smoke-hello", "hello", { protocol: 1, host: "smoke-serve-wire" });
    assert.equal(hello.ok, true, `hello failed: ${JSON.stringify(hello.error)}`);
    assert.equal(hello.result.protocol, 1, "hello.protocol must be 1");
    assert.ok(Array.isArray(hello.result.ops), "hello.ops must be an array");
    for (const op of ALWAYS_OPS) {
      assert.ok(hello.result.ops.includes(op), `hello.ops missing always op ${op}`);
    }
    assert.ok(["host", "devcouncil"].includes(hello.result.posture), `unexpected posture: ${hello.result.posture}`);
    assert.ok(hello.result.op_limits && typeof hello.result.op_limits === "object", "hello.op_limits must be an object");

    const badHello = await call("smoke-hello-bad", "hello", { protocol: 999 });
    assert.equal(badHello.ok, false, "mismatched protocol must fail");
    assert.equal(badHello.error.code, "E_BAD_REQUEST", `unexpected hello mismatch error code: ${badHello.error.code}`);

    // 2. policy.check.file (allow, hard-deny secret, bad request)
    const fileOk = await call("smoke-file-ok", "policy.check.file", { root: workDir, path: "hello.txt", op: "write" });
    assert.equal(fileOk.ok, true, `policy.check.file failed: ${JSON.stringify(fileOk.error)}`);
    assert.ok(["allow", "warn", "deny"].includes(fileOk.result.action), `unexpected file action: ${fileOk.result.action}`);
    assert.equal(typeof fileOk.result.rule, "string", "policy.check.file rule must be string");
    assert.ok(["hard", "soft", "warn", "none"].includes(fileOk.result.severity), `unexpected severity: ${fileOk.result.severity}`);

    const fileSecret = await call("smoke-file-secret", "policy.check.file", { root: workDir, path: ".env", op: "write" });
    assert.equal(fileSecret.ok, true, `policy.check.file (.env) failed: ${JSON.stringify(fileSecret.error)}`);
    assert.equal(fileSecret.result.action, "deny", ".env write must be denied");
    assert.equal(fileSecret.result.severity, "hard", ".env write denial must be hard");

    const fileBad = await call("smoke-file-bad", "policy.check.file", { path: "hello.txt" });
    assert.equal(fileBad.ok, false, "policy.check.file without root must fail");
    assert.equal(fileBad.error.code, "E_BAD_REQUEST", `unexpected policy.check.file error code: ${fileBad.error.code}`);

    // 3. policy.check.command (safe, hard-deny force push, bad request on redirect without root)
    const cmdOk = await call("smoke-cmd-ok", "policy.check.command", { command: "echo hello" });
    assert.equal(cmdOk.ok, true, `policy.check.command failed: ${JSON.stringify(cmdOk.error)}`);
    assert.ok(["allow", "warn", "deny"].includes(cmdOk.result.action), `unexpected command action: ${cmdOk.result.action}`);
    assert.equal(typeof cmdOk.result.rule, "string", "policy.check.command rule must be string");

    const cmdDeny = await call("smoke-cmd-deny", "policy.check.command", { command: "git push --force origin main" });
    assert.equal(cmdDeny.ok, true, `policy.check.command (force push) failed: ${JSON.stringify(cmdDeny.error)}`);
    assert.equal(cmdDeny.result.action, "deny", "force push must be denied");
    assert.equal(cmdDeny.result.severity, "hard", "force push denial must be hard");

    const cmdBad = await call("smoke-cmd-bad", "policy.check.command", { command: "echo x > out.txt" });
    assert.equal(cmdBad.ok, false, "redirect command without root must fail");
    assert.equal(cmdBad.error.code, "E_BAD_REQUEST", `unexpected policy.check.command error code: ${cmdBad.error.code}`);

    // 4. capability.probe (trust_declared + assume_model_served happy path, E_UNREACHABLE, missing model)
    const probeOk = await call("smoke-probe-ok", "capability.probe", {
      model: "smoke-model",
      declared_context_window: 8192,
      trust_declared: true,
      assume_model_served: true,
    });
    assert.equal(probeOk.ok, true, `capability.probe failed: ${JSON.stringify(probeOk.error)}`);
    assert.equal(probeOk.result.model, "smoke-model");
    assert.equal(probeOk.result.context_window, 8192);
    assert.equal(probeOk.result.source, "declared");
    assert.equal(probeOk.result.discovered, false);

    const probeUnreachable = await call("smoke-probe-unreachable", "capability.probe", {
      base_url: "http://127.0.0.1:1/v1",
      model: "smoke-model",
      timeout_ms: 200,
    });
    assert.equal(probeUnreachable.ok, false, "capability.probe against closed port must fail");
    assert.equal(probeUnreachable.error.code, "E_UNREACHABLE", `unexpected unreachable error code: ${probeUnreachable.error.code}`);
    assert.equal(probeUnreachable.error.retryable, true, "E_UNREACHABLE must be retryable");

    const probeBad = await call("smoke-probe-bad", "capability.probe", {});
    assert.equal(probeBad.ok, false, "capability.probe without model must fail");
    assert.equal(probeBad.error.code, "E_BAD_REQUEST", `unexpected capability.probe error code: ${probeBad.error.code}`);

    // 5. local.scan (bounded loopback scan + negative timeout error)
    const scanOk = await call("smoke-scan-ok", "local.scan", {
      endpoints: ["http://127.0.0.1:1"],
      timeout_ms: 200,
    });
    assert.equal(scanOk.ok, true, `local.scan failed: ${JSON.stringify(scanOk.error)}`);
    assert.ok(Array.isArray(scanOk.result.servers) || scanOk.result.servers === null, "local.scan servers must be array or null");
    assert.equal(scanOk.result.scanned, 1, "local.scan scanned count must match endpoints");
    assert.equal(typeof scanOk.result.capabilities, "boolean");

    const scanBad = await call("smoke-scan-bad", "local.scan", { timeout_ms: -1 });
    assert.equal(scanBad.ok, false, "local.scan with negative timeout_ms must fail");
    assert.equal(scanBad.error.code, "E_BAD_REQUEST", `unexpected local.scan error code: ${scanBad.error.code}`);

    // 6. chat.prepare (happy path + missing session_id error)
    const prepOk = await call("smoke-prepare-ok", "chat.prepare", {
      session_id: "smoke-session",
      context_window: 8192,
      messages: [{ role: "user", text: "hello" }],
    });
    assert.equal(prepOk.ok, true, `chat.prepare failed: ${JSON.stringify(prepOk.error)}`);
    assert.equal(typeof prepOk.result.before_tokens, "number");
    assert.equal(typeof prepOk.result.after_tokens, "number");
    assert.equal(typeof prepOk.result.threshold_tokens, "number");
    assert.equal(typeof prepOk.result.target_tokens, "number");

    const prepBad = await call("smoke-prepare-bad", "chat.prepare", { context_window: 8192, messages: [] });
    assert.equal(prepBad.ok, false, "chat.prepare without session_id must fail");
    assert.equal(prepBad.error.code, "E_BAD_REQUEST", `unexpected chat.prepare error code: ${prepBad.error.code}`);

    // 7. chat.settle (happy path + malformed params error)
    const settleOk = await call("smoke-settle-ok", "chat.settle", {
      content: "<think>plan</think>answer",
    });
    assert.equal(settleOk.ok, true, `chat.settle failed: ${JSON.stringify(settleOk.error)}`);
    assert.equal(settleOk.result.text, "answer");
    assert.equal(settleOk.result.reasoning, "plan");

    const settleBad = await call("smoke-settle-bad", "chat.settle", "not-an-object");
    assert.equal(settleBad.ok, false, "chat.settle with non-object params must fail");
    assert.equal(settleBad.error.code, "E_BAD_REQUEST", `unexpected chat.settle error code: ${settleBad.error.code}`);

    // 8. chat.forget (happy path + missing session_id error)
    const forgetOk = await call("smoke-forget-ok", "chat.forget", { session_id: "smoke-session" });
    assert.equal(forgetOk.ok, true, `chat.forget failed: ${JSON.stringify(forgetOk.error)}`);
    assert.equal(forgetOk.result.forgotten, true);

    const forgetBad = await call("smoke-forget-bad", "chat.forget", {});
    assert.equal(forgetBad.ok, false, "chat.forget without session_id must fail");
    assert.equal(forgetBad.error.code, "E_BAD_REQUEST", `unexpected chat.forget error code: ${forgetBad.error.code}`);

    // 9. Unknown op + malformed NDJSON line resilience (errors do not terminate connection)
    const unknownOp = await call("smoke-unknown", "no.such.op", {});
    assert.equal(unknownOp.ok, false, "unknown op must fail");
    assert.equal(unknownOp.error.code, "E_BAD_REQUEST", `unexpected unknown op error code: ${unknownOp.error.code}`);

    const malformed = await sendRaw("{not valid json", null, "malformed JSON line");
    assert.equal(malformed.ok, false, "malformed JSON line must return ok:false");
    assert.equal(malformed.error.code, "E_BAD_REQUEST", `unexpected malformed line error code: ${malformed.error.code}`);

    const alive = await call("smoke-after-malformed", "hello", { protocol: 1 });
    assert.equal(alive.ok, true, "server must stay alive after malformed JSON line");

    child.stdin.end();
    const { code, signal } = await exitPromise;
    assert.equal(signal, null, `manvi serve exited via signal ${signal} (stderr: ${stderr.trim()})`);
    assert.equal(code, 0, `manvi serve exited with code ${code} (stderr: ${stderr.trim()})`);
  } finally {
    rl.close();
    if (!child.killed) {
      child.kill();
    }
    rmSync(workDir, { recursive: true, force: true });
  }
}

if (import.meta.url === `file://${process.argv[1]}`) {
  const bin = process.argv[2] || process.env.MANVI_SMOKE_BIN;
  if (!bin) {
    console.error("usage: node scripts/smoke-serve-wire.mjs <path-to-manvi-binary>");
    process.exit(2);
  }
  runSmoke(bin)
    .then(() => {
      console.log(`smoke-serve-wire: PASS (${ALWAYS_OPS.length} always ops + error envelopes verified)`);
    })
    .catch((err) => {
      console.error(`smoke-serve-wire: FAIL: ${err.message}`);
      process.exit(1);
    });
}
