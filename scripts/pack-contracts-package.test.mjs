import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { execFileSync } from "node:child_process";
import { existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath, pathToFileURL } from "node:url";
import { MANVI_OWNED_CONTRACTS, packContracts } from "./pack-contracts-package.mjs";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

function sha256File(filePath) {
  return createHash("sha256").update(readFileSync(filePath)).digest("hex");
}

describe("pack-contracts-package", () => {
  it("packs Manvi-owned contracts deterministically into @bharathvbcr/manvi-contracts", async () => {
    const outA = mkdtempSync(path.join(tmpdir(), "manvi-contracts-a-"));
    const outB = mkdtempSync(path.join(tmpdir(), "manvi-contracts-b-"));
    const extractDir = mkdtempSync(path.join(tmpdir(), "manvi-contracts-extract-"));
    try {
      const resA = packContracts({ root: ROOT, version: "0.0.6-rc.1", outDir: outA });
      const resB = packContracts({ root: ROOT, version: "0.0.6-rc.1", outDir: outB });

      assert.equal(resA.name, "@bharathvbcr/manvi-contracts");
      assert.equal(resA.version, "0.0.6-rc.1");
      assert.equal(resA.tarballName, "manvi-contracts-0.0.6-rc.1.tgz");
      assert.ok(existsSync(resA.tarballPath));
      assert.match(resA.tarballSha256, /^[0-9a-f]{64}$/);
      assert.match(resA.schemaSha256, /^[0-9a-f]{64}$/);
      assert.equal(resA.tarballSha256, resB.tarballSha256, "tarball must be deterministic");

      const entries = execFileSync("tar", ["-tzf", resA.tarballPath], { encoding: "utf8" })
        .trim()
        .split("\n")
        .sort();
      assert.ok(entries.includes("package/package.json"));
      assert.ok(entries.includes("package/index.mjs"));
      assert.ok(entries.includes("package/serve.ops.schema.json"));
      assert.ok(entries.includes("package/CHECKSUMS"));

      // Must only include Manvi-owned contracts (never DevCouncil-owned contracts).
      assert.ok(!entries.includes("package/devmap.mcp.schema.json"));
      assert.ok(!entries.includes("package/verdict.schema.json"));
      assert.ok(!entries.includes("package/event.schema.json"));

      execFileSync("tar", ["-xzf", resA.tarballPath, "-C", extractDir]);
      const pkgDir = path.join(extractDir, "package");

      // Embedded CHECKSUMS must verify cleanly inside the extracted package.
      execFileSync("sha256sum", ["-c", "CHECKSUMS"], { cwd: pkgDir });

      for (const name of MANVI_OWNED_CONTRACTS) {
        const expected = sha256File(path.join(ROOT, "contracts", name));
        assert.equal(resA.files[name], expected, `manifest digest mismatch for ${name}`);
        assert.equal(sha256File(path.join(pkgDir, name)), expected, `extracted mismatch for ${name}`);
      }

      const mod = await import(pathToFileURL(path.join(pkgDir, "index.mjs")).href);
      assert.equal(mod.verifyChecksums(), true);
      assert.ok(mod.readServeOpsSchemaText().includes("completeness_envelope"));

      // Tampering with an extracted file must fail verifyChecksums().
      writeFileSync(path.join(pkgDir, "serve.ops.schema.json"), "{}\n");
      assert.throws(() => mod.verifyChecksums(), /checksum mismatch/);
    } finally {
      rmSync(outA, { recursive: true, force: true });
      rmSync(outB, { recursive: true, force: true });
      rmSync(extractDir, { recursive: true, force: true });
    }
  });
});
