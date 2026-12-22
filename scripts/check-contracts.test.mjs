import assert from "node:assert/strict";
import { cpSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";
import { checkContracts } from "./check-contracts.mjs";
import * as sharedContracts from "../packages/shared-contracts/index.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

function copyManviFixture(tmp) {
  cpSync(path.join(REPO_ROOT, "packages", "shared-contracts"), path.join(tmp, "packages", "shared-contracts"), { recursive: true });
  cpSync(path.join(REPO_ROOT, "contracts", "serve.ops.schema.json"), path.join(tmp, "contracts", "serve.ops.schema.json"));
  cpSync(path.join(REPO_ROOT, "protocols", "schema-versions", "v1.json"), path.join(tmp, "protocols", "schema-versions", "v1.json"));
  cpSync(path.join(REPO_ROOT, "protocols", "release-train", "v1.json"), path.join(tmp, "protocols", "release-train", "v1.json"));
  cpSync(path.join(REPO_ROOT, "manvi", "serve", "contract_manifest.json"), path.join(tmp, "manvi", "serve", "contract_manifest.json"));
  cpSync(path.join(REPO_ROOT, "manvi", "serve", "schema_versions_v1.json"), path.join(tmp, "manvi", "serve", "schema_versions_v1.json"));
  cpSync(path.join(REPO_ROOT, "manvi", "serve", "protocol.go"), path.join(tmp, "manvi", "serve", "protocol.go"));
  cpSync(path.join(REPO_ROOT, "manvi", "serve", "server.go"), path.join(tmp, "manvi", "serve", "server.go"));
  cpSync(path.join(REPO_ROOT, "manvi", "cmd", "manvi", "compat.go"), path.join(tmp, "manvi", "cmd", "manvi", "compat.go"));
}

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
      copyManviFixture(tmp);

      const manifestPath = path.join(tmp, "manvi", "serve", "contract_manifest.json");
      const parsed = JSON.parse(readFileSync(manifestPath, "utf8"));
      parsed.version = "0.9.9";
      writeFileSync(manifestPath, `${JSON.stringify(parsed, null, 2)}\n`, "utf8");

      const res = checkContracts(tmp);
      assert.equal(res.ok, false);
      assert.ok(res.errors.some((e) => e.includes("contract_manifest.json differs")));
    } finally {
      rmSync(tmp, { recursive: true, force: true });
    }
  });

  it("fails when manvi/cmd/manvi/compat.go hardcodes a hex compatManifestDigest literal", () => {
    const tmp = mkdtempSync(path.join(tmpdir(), "manvi-contracts-compat-test-"));
    try {
      copyManviFixture(tmp);

      const compatPath = path.join(tmp, "manvi", "cmd", "manvi", "compat.go");
      const bad = readFileSync(compatPath, "utf8").replace(
        "var compatManifestDigest = serve.CompatManifestDigest",
        `const compatManifestDigest = "${"a".repeat(64)}"`,
      );
      writeFileSync(compatPath, bad, "utf8");

      const res = checkContracts(tmp);
      assert.equal(res.ok, false);
      assert.ok(res.errors.some((e) => e.includes("serve.CompatManifestDigest")));
    } finally {
      rmSync(tmp, { recursive: true, force: true });
    }
  });

  it("fails when protocols/release-train/v1.json drifts, uses unknown schema keys, or manifest digest is tampered", () => {
    assert.equal(typeof sharedContracts.verifyReleaseTrainManifest, "function", "verifyReleaseTrainManifest must be exported");
    const tmp = mkdtempSync(path.join(tmpdir(), "manvi-contracts-rt-test-"));
    try {
      copyManviFixture(tmp);

      // Stale mirror copy of protocols/release-train/v1.json
      const rtPath = path.join(tmp, "protocols", "release-train", "v1.json");
      const rtDoc = JSON.parse(readFileSync(rtPath, "utf8"));
      rtDoc.repositories.Manvi.required_schema_keys.push("unknown_key");
      writeFileSync(rtPath, `${JSON.stringify(rtDoc, null, 2)}\n`, "utf8");

      const resMirror = checkContracts(tmp);
      assert.equal(resMirror.ok, false);
      assert.ok(resMirror.errors.some((e) => e.includes("release-train/v1.json")));

      // Unknown key in verifyReleaseTrainManifest directly
      const keyRes = sharedContracts.verifyReleaseTrainManifest({
        train: rtDoc,
        schemaVersions: sharedContracts.readSchemaVersions(path.join(tmp, "packages", "shared-contracts")),
      });
      assert.equal(keyRes.ok, false);
      assert.ok(keyRes.errors.some((e) => e.includes("unknown_key")));

      // Tampered bundle digest
      const manPath = path.join(tmp, "packages", "shared-contracts", "manifest.json");
      const manDoc = JSON.parse(readFileSync(manPath, "utf8"));
      manDoc.digest = "0".repeat(64);
      writeFileSync(manPath, `${JSON.stringify(manDoc, null, 2)}\n`, "utf8");
      const resTampered = checkContracts(tmp);
      assert.equal(resTampered.ok, false);
      assert.ok(resTampered.errors.some((e) => e.includes("manifest digest mismatch")));
    } finally {
      rmSync(tmp, { recursive: true, force: true });
    }
  });
});
