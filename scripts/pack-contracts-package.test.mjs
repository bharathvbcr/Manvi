import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { existsSync, mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";
import { packContracts } from "./pack-contracts-package.mjs";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

describe("pack-contracts-package", () => {
  it("packs serve.ops.schema.json into a versioned @bharathvbcr/manvi-contracts tarball", () => {
    const outDir = mkdtempSync(path.join(tmpdir(), "manvi-contracts-test-"));
    try {
      const res = packContracts({ root: ROOT, version: "0.0.6-rc.1", outDir });
      assert.equal(res.name, "@bharathvbcr/manvi-contracts");
      assert.equal(res.version, "0.0.6-rc.1");
      assert.equal(res.tarballName, "manvi-contracts-0.0.6-rc.1.tgz");
      assert.ok(existsSync(res.tarballPath));
      assert.match(res.tarballSha256, /^[0-9a-f]{64}$/);
      assert.match(res.schemaSha256, /^[0-9a-f]{64}$/);

      const entries = execFileSync("tar", ["-tzf", res.tarballPath], { encoding: "utf8" })
        .trim()
        .split("\n")
        .sort();
      assert.ok(entries.includes("package/package.json"));
      assert.ok(entries.includes("package/index.mjs"));
      assert.ok(entries.includes("package/serve.ops.schema.json"));
      assert.ok(entries.includes("package/CHECKSUMS"));
    } finally {
      rmSync(outDir, { recursive: true, force: true });
    }
  });
});
