import assert from "node:assert/strict";
import { cpSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";
import { checkContracts } from "./check-contracts.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

describe("check-contracts (Manvi)", () => {
  it("passes on the live Manvi repository without sibling checkouts", () => {
    const res = checkContracts(REPO_ROOT);
    assert.equal(res.ok, true, `unexpected errors: ${res.errors.join("; ")}`);
    assert.match(res.version, /^\d+\.\d+\.\d+/);
    assert.match(res.digest, /^[0-9a-f]{64}$/);
  });

  it("fails when embedded contract_manifest.json drifts from packages/shared-contracts/manifest.json", () => {
    const tmp = mkdtempSync(path.join(tmpdir(), "manvi-contracts-test-"));
    try {
      cpSync(path.join(REPO_ROOT, "packages", "shared-contracts"), path.join(tmp, "packages", "shared-contracts"), { recursive: true });
      cpSync(path.join(REPO_ROOT, "contracts", "serve.ops.schema.json"), path.join(tmp, "contracts", "serve.ops.schema.json"));
      cpSync(path.join(REPO_ROOT, "manvi", "serve", "contract_manifest.json"), path.join(tmp, "manvi", "serve", "contract_manifest.json"));
      cpSync(path.join(REPO_ROOT, "manvi", "serve", "protocol.go"), path.join(tmp, "manvi", "serve", "protocol.go"));
      cpSync(path.join(REPO_ROOT, "manvi", "serve", "server.go"), path.join(tmp, "manvi", "serve", "server.go"));

      const drifted = readFileSync(path.join(tmp, "manvi", "serve", "contract_manifest.json"), "utf8").replace(/"version":\s*"[^"]+"/, '"version": "0.9.9"');
      writeFileSync(path.join(tmp, "manvi", "serve", "contract_manifest.json"), drifted, "utf8");

      const res = checkContracts(tmp);
      assert.equal(res.ok, false);
      assert.ok(res.errors.some((e) => e.includes("contract_manifest.json differs")));
    } finally {
      rmSync(tmp, { recursive: true, force: true });
    }
  });
});
