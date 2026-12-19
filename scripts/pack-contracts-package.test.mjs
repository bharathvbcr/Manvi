import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { execFileSync, spawnSync } from "node:child_process";
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath, pathToFileURL } from "node:url";
import {
  assetProblems,
  expectedBinaries,
  expectedSboms,
  writeChecksums,
} from "./check-release.mjs";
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

  it("integrates packed contracts with assetProblems, writeChecksums, and release-publish.sh dry run", () => {
    const stageRoot = mkdtempSync(path.join(tmpdir(), "manvi-publish-contracts-"));
    try {
      const tag = "v0.0.6";
      const distDir = path.join(stageRoot, "dist");
      mkdirSync(distDir, { recursive: true });
      mkdirSync(path.join(stageRoot, "scripts"), { recursive: true });
      mkdirSync(path.join(stageRoot, "docs", "releases"), { recursive: true });
      mkdirSync(path.join(stageRoot, "manvi"), { recursive: true });

      const binaries = expectedBinaries(tag);
      const sboms = expectedSboms(tag);
      binaries.forEach((name, i) => {
        const binPath = path.join(distDir, name);
        writeFileSync(binPath, `binary:${name}\n`);
        const digest = createHash("sha256").update(readFileSync(binPath)).digest("hex");
        writeFileSync(
          path.join(distDir, sboms[i]),
          JSON.stringify({
            bomFormat: "CycloneDX",
            metadata: { component: { hashes: [{ alg: "SHA-256", content: digest }] } },
          }),
        );
      });

      const packed = packContracts({ root: ROOT, version: "0.0.6", outDir: distDir });
      copyFileSync(
        path.join(ROOT, "contracts", "serve.ops.schema.json"),
        path.join(distDir, "serve.ops.schema.json"),
      );

      assert.deepEqual(assetProblems(distDir, tag), []);

      // A stale tarball for another version must still be rejected.
      const stalePath = path.join(distDir, "manvi-contracts-0.0.5.tgz");
      writeFileSync(stalePath, "stale");
      assert.ok(
        assetProblems(distDir, tag).includes("unexpected release file: manvi-contracts-0.0.5.tgz"),
      );
      rmSync(stalePath);

      const sums = writeChecksums(distDir, tag);
      const sumLines = sums.trim().split("\n");
      assert.equal(sumLines.length, 32);
      assert.ok(sumLines.includes(`${packed.tarballSha256}  ${packed.tarballName}`));
      assert.ok(sumLines.includes(`${packed.schemaSha256}  serve.ops.schema.json`));

      // Stage the minimal repo files so the real scripts/release-publish.sh can
      // run end-to-end in dry-run mode without sibling DevCouncil/gusset checkouts.
      copyFileSync(
        path.join(ROOT, "scripts", "release-publish.sh"),
        path.join(stageRoot, "scripts", "release-publish.sh"),
      );
      copyFileSync(
        path.join(ROOT, "docs", "releases", `${tag}.md`),
        path.join(stageRoot, "docs", "releases", `${tag}.md`),
      );
      copyFileSync(
        path.join(ROOT, "manvi", "go.mod"),
        path.join(stageRoot, "manvi", "go.mod"),
      );
      copyFileSync(
        path.join(ROOT, "scripts", "module-pins.txt"),
        path.join(stageRoot, "scripts", "module-pins.txt"),
      );
      const checkReleaseUrl = pathToFileURL(path.join(ROOT, "scripts", "check-release.mjs")).href;
      writeFileSync(
        path.join(stageRoot, "scripts", "check-release.mjs"),
        [
          `import { assetProblems, parseTag, writeChecksums } from ${JSON.stringify(checkReleaseUrl)};`,
          "const args = process.argv.slice(2);",
          'const tag = args[args.indexOf("--tag") + 1];',
          'const assets = args[args.indexOf("--assets") + 1];',
          'const unsigned = args.includes("--unsigned");',
          "const parsed = parseTag(tag);",
          "if (!parsed.ok) { console.error(parsed.reason); process.exit(1); }",
          "const errs = assetProblems(assets, parsed.tag, { unsigned });",
          "if (errs.length) { for (const e of errs) console.error(e); process.exit(1); }",
          "writeChecksums(assets, parsed.tag, { unsigned });",
          "",
        ].join("\n"),
      );

      const res = spawnSync("bash", [path.join(stageRoot, "scripts", "release-publish.sh")], {
        encoding: "utf8",
        env: {
          ...process.env,
          RELEASE_TAG: tag,
          RELEASE_COMMIT: "a".repeat(40),
          RELEASE_DRY_RUN: "1",
          RELEASE_UNSIGNED: "0",
          RUST_TOOLCHAIN: "1.94.0",
          WAYLODE_RELEASE_MANIFEST_SIGNING_KEY: "",
        },
      });
      assert.equal(res.status, 0, res.stderr || res.stdout);
      assert.match(res.stdout, /dry run, would run: gh release create v0\.0\.6/);
      assert.ok(res.stdout.includes(`dist/${packed.tarballName}`), res.stdout);
      assert.ok(res.stdout.includes("dist/serve.ops.schema.json"), res.stdout);
      assert.ok(res.stdout.includes("dist/SHA256SUMS"), res.stdout);
      assert.ok(res.stdout.includes("dist/PROVENANCE.json"), res.stdout);

      const provenance = JSON.parse(readFileSync(path.join(distDir, "PROVENANCE.json"), "utf8"));
      assert.equal(provenance.sha256[packed.tarballName], packed.tarballSha256);
      assert.equal(provenance.sha256["serve.ops.schema.json"], packed.schemaSha256);
      assert.equal(Object.keys(provenance.sha256).length, 32);

      const notes = readFileSync(path.join(distDir, "RELEASE_NOTES.md"), "utf8");
      assert.match(notes, /SHA256SUMS.*binaries, SBOMs, and contract assets/);
    } finally {
      rmSync(stageRoot, { recursive: true, force: true });
    }
  });
});
