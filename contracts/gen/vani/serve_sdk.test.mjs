import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import {
  ALWAYS_OPS,
  ERROR_CODES,
  OPS,
  OPTIONAL_OPS,
  PROTOCOL_VERSION,
  classifyManagedAdapter,
  decodeResponse,
  encodeRequest,
  parseVersionCapabilities,
  supportsSocketServe,
} from "./serve_sdk.ts";

const DIR = path.dirname(fileURLToPath(import.meta.url));
const FIXTURES_PATH = path.resolve(DIR, "..", "..", "serve.conformance.ndjson");

test("Vani SDK declares protocol v1, all 91 ops, and all 21 E_* error codes", () => {
  assert.equal(PROTOCOL_VERSION, 1);
  assert.equal(ALWAYS_OPS.length, 8);
  assert.equal(OPTIONAL_OPS.length, 83);
  assert.equal(Object.keys(OPS).length, 91);
  assert.equal(Object.keys(ERROR_CODES).length, 21);
});

test("Vani SDK passes all black-box NDJSON wire conformance fixtures", () => {
  const lines = readFileSync(FIXTURES_PATH, "utf8")
    .split("\n")
    .map((l) => l.trim())
    .filter(Boolean);
  assert.ok(lines.length >= 30, `expected >= 30 fixtures, got ${lines.length}`);

  const seenErrors = new Set();
  for (const line of lines) {
    const fx = JSON.parse(line);
    if (fx.kind === "live_roundtrip") {
      const encoded = encodeRequest(fx.request);
      assert.equal(JSON.parse(encoded).op, fx.request.op);
    } else if (fx.kind === "response_decode") {
      const resp = decodeResponse(JSON.stringify(fx.response));
      assert.equal(resp.ok, true, fx.name);
      if (fx.name === "decode_hello_tristate_absent" || fx.name === "decode_hello_tristate_null") {
        assert.equal(classifyManagedAdapter(resp.result, "codex").status, "unknown", fx.name);
      } else if (fx.name === "decode_hello_tristate_present_and_unknown_field") {
        assert.equal(classifyManagedAdapter(resp.result, "codex").status, "present");
        assert.equal(classifyManagedAdapter(resp.result, "grok").status, "absent");
      }
    } else if (fx.kind === "error_code") {
      const resp = decodeResponse(JSON.stringify(fx.response));
      assert.equal(resp.ok, false, fx.name);
      assert.equal(resp.error?.code, fx.error_code, fx.name);
      seenErrors.add(resp.error?.code);
    } else if (fx.kind === "version_caps") {
      const caps = parseVersionCapabilities(JSON.stringify(fx.payload));
      if (fx.name === "version_caps_socket_supported") {
        assert.equal(supportsSocketServe(caps), true);
      } else if (fx.name === "version_caps_socket_absent") {
        assert.equal(supportsSocketServe(caps), false);
      }
    }
  }
  assert.equal(seenErrors.size, 21, "all 21 E_* error codes must be covered");
});
