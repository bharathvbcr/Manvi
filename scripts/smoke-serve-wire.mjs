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
import { createHash, generateKeyPairSync, sign } from "node:crypto";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import readline from "node:readline";
import { fileURLToPath } from "node:url";

const SCHEMA_PATH = path.resolve(
  path.dirname(fileURLToPath(import.meta.url)),
  "..",
  "contracts",
  "serve.ops.schema.json",
);
const SERVE_CONTRACT = JSON.parse(readFileSync(SCHEMA_PATH, "utf8"));
export const ALWAYS_OPS = SERVE_CONTRACT.ops.always;
assert.ok(
  Array.isArray(ALWAYS_OPS) && ALWAYS_OPS.length > 0,
  `contracts/serve.ops.schema.json must declare a non-empty ops.always list`,
);

const POLICY_BUNDLE_SIGNING_PREFIX = "gitpulse-policy-bundle/v1\0";

function makeSignedPolicyBundleParams(spaceId, version) {
  const { publicKey, privateKey } = generateKeyPairSync("ed25519");
  // Raw 32-byte Ed25519 public key is the last 32 bytes of SPKI DER encoding.
  const spkiDer = publicKey.export({ format: "der", type: "spki" });
  const rawPub = spkiDer.subarray(spkiDer.length - 32);
  const bundleJson = JSON.stringify({
    id: `bundle-${spaceId}-v${version}`,
    name: "Wire Smoke Bundle",
    version: `${version}.0.0`,
    allowed_commands: ["echo *"],
  });
  const sha256Hex = createHash("sha256").update(bundleJson, "utf8").digest("hex");
  const signingMsg = Buffer.from(`${POLICY_BUNDLE_SIGNING_PREFIX}${spaceId}\0${version}\0${sha256Hex}`, "utf8");
  const sig = sign(null, signingMsg, privateKey);
  return {
    space_id: spaceId,
    version,
    signer_device_id: "smoke-device",
    sha256: sha256Hex,
    bundle_json: bundleJson,
    signature_b64: sig.toString("base64"),
    pinned_public_key_b64: rawPub.toString("base64"),
  };
}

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

  const exercisedOps = new Set();

  async function call(id, op, params) {
    exercisedOps.add(op);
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

    // While protocolMismatch is latched, any non-hello request must be refused.
    const latched = await call("smoke-hello-latched", "policy.check.file", { root: workDir, path: "hello.txt", op: "write" });
    assert.equal(latched.ok, false, "non-hello request must fail while protocol mismatch is latched");
    assert.equal(latched.error.code, "E_BAD_REQUEST", `unexpected latched error code: ${latched.error.code}`);
    assert.match(latched.error.message, /protocol mismatch latched/i, `unexpected latched error message: ${latched.error.message}`);

    // A subsequent valid hello (protocol: 1) clears the protocol mismatch latch.
    const recoveredHello = await call("smoke-hello-recover", "hello", { protocol: 1, host: "smoke-serve-wire" });
    assert.equal(recoveredHello.ok, true, `hello recovery after mismatch failed: ${JSON.stringify(recoveredHello.error)}`);
    assert.equal(recoveredHello.result.protocol, 1, "recovered hello.protocol must be 1");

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

    // 9. governance.status (happy path + malformed params error)
    const govOk = await call("smoke-gov-ok", "governance.status", {});
    assert.equal(govOk.ok, true, `governance.status failed: ${JSON.stringify(govOk.error)}`);
    assert.equal(typeof govOk.result.posture_tier, "string", "governance.status posture_tier must be string");
    assert.equal(typeof govOk.result.serve_posture, "string", "governance.status serve_posture must be string");
    assert.equal(typeof govOk.result.strict_run, "boolean", "governance.status strict_run must be boolean");

    const govBad = await call("smoke-gov-bad", "governance.status", "not-an-object");
    assert.equal(govBad.ok, false, "governance.status with non-object params must fail");
    assert.equal(govBad.error.code, "E_BAD_REQUEST", `unexpected governance.status error code: ${govBad.error.code}`);

    // 10. host.resources.status (happy path + malformed params error)
    const resStatusOk = await call("smoke-res-status-ok", "host.resources.status", {});
    assert.equal(resStatusOk.ok, true, `host.resources.status failed: ${JSON.stringify(resStatusOk.error)}`);
    assert.equal(typeof resStatusOk.result.tier, "string", "host.resources.status tier must be string");

    const resStatusBad = await call("smoke-res-status-bad", "host.resources.status", "not-an-object");
    assert.equal(resStatusBad.ok, false, "host.resources.status with non-object params must fail");
    assert.equal(resStatusBad.error.code, "E_BAD_REQUEST", `unexpected host.resources.status error code: ${resStatusBad.error.code}`);

    // 11. host.resources.directives (happy path + malformed params error)
    const resDirOk = await call("smoke-res-dir-ok", "host.resources.directives", {});
    assert.equal(resDirOk.ok, true, `host.resources.directives failed: ${JSON.stringify(resDirOk.error)}`);
    assert.equal(typeof resDirOk.result.tier, "string", "host.resources.directives tier must be string");
    assert.equal(typeof resDirOk.result.pause_new_launches, "boolean", "host.resources.directives pause_new_launches must be boolean");

    const resDirBad = await call("smoke-res-dir-bad", "host.resources.directives", "not-an-object");
    assert.equal(resDirBad.ok, false, "host.resources.directives with non-object params must fail");
    assert.equal(resDirBad.error.code, "E_BAD_REQUEST", `unexpected host.resources.directives error code: ${resDirBad.error.code}`);

    // 12. policy.bundle.verify_and_apply (valid Ed25519 signed bundle, E_SIGNATURE_INVALID, E_BAD_REQUEST)
    const bundleParams = makeSignedPolicyBundleParams("smoke-space", 1);
    const bundleOk = await call("smoke-bundle-ok", "policy.bundle.verify_and_apply", bundleParams);
    assert.equal(bundleOk.ok, true, `policy.bundle.verify_and_apply failed: ${JSON.stringify(bundleOk.error)}`);
    assert.equal(bundleOk.result.applied, true, "policy.bundle.verify_and_apply must report applied:true");
    assert.equal(bundleOk.result.space_id, "smoke-space");
    assert.equal(bundleOk.result.version, 1);

    const bundleBadSig = await call("smoke-bundle-badsig", "policy.bundle.verify_and_apply", {
      ...bundleParams,
      signature_b64: Buffer.alloc(64, 1).toString("base64"),
    });
    assert.equal(bundleBadSig.ok, false, "policy.bundle.verify_and_apply with bad signature must fail");
    assert.equal(bundleBadSig.error.code, "E_SIGNATURE_INVALID", `unexpected bad signature error code: ${bundleBadSig.error.code}`);

    const bundleBadParams = await call("smoke-bundle-bad", "policy.bundle.verify_and_apply", {});
    assert.equal(bundleBadParams.ok, false, "policy.bundle.verify_and_apply with empty params must fail");
    assert.equal(bundleBadParams.error.code, "E_BAD_REQUEST", `unexpected policy.bundle.verify_and_apply error code: ${bundleBadParams.error.code}`);

    // 13. serve.cancel (happy path for unknown id + missing id error)
    const cancelOk = await call("smoke-cancel-ok", "serve.cancel", { id: "nonexistent-wire-id" });
    assert.equal(cancelOk.ok, true, `serve.cancel failed: ${JSON.stringify(cancelOk.error)}`);
    assert.equal(cancelOk.result.id, "nonexistent-wire-id");
    assert.equal(cancelOk.result.cancelled, false);

    const cancelBad = await call("smoke-cancel-bad", "serve.cancel", {});
    assert.equal(cancelBad.ok, false, "serve.cancel without id must fail");
    assert.equal(cancelBad.error.code, "E_BAD_REQUEST", `unexpected serve.cancel error code: ${cancelBad.error.code}`);

    // 14. Unknown op + malformed NDJSON line resilience (errors do not terminate connection)
    const unknownOp = await call("smoke-unknown", "no.such.op", {});
    assert.equal(unknownOp.ok, false, "unknown op must fail");
    assert.equal(unknownOp.error.code, "E_BAD_REQUEST", `unexpected unknown op error code: ${unknownOp.error.code}`);

    const malformed = await sendRaw("{not valid json", null, "malformed JSON line");
    assert.equal(malformed.ok, false, "malformed JSON line must return ok:false");
    assert.equal(malformed.error.code, "E_BAD_REQUEST", `unexpected malformed line error code: ${malformed.error.code}`);

    const alive = await call("smoke-after-malformed", "hello", { protocol: 1 });
    assert.equal(alive.ok, true, "server must stay alive after malformed JSON line");

    // Verify every op declared in contracts/serve.ops.schema.json ops.always was exercised.
    for (const op of ALWAYS_OPS) {
      assert.ok(exercisedOps.has(op), `smoke-serve-wire did not exercise ops.always entry ${op}`);
    }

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
