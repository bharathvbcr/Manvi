import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

import { computeManifestDigest, sha256Hex } from "../packages/shared-contracts/index.mjs";
import { syncSharedContracts } from "./sync-release-train-contracts.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

test("syncSharedContracts propagates bumped @bharathvbcr/shared-contracts across all Manvi files", () => {
  const upstream = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-upstream-contracts-"));
  const consumer = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-consumer-contracts-"));
  try {
    fs.cpSync(path.join(REPO_ROOT, "packages/shared-contracts"), path.join(upstream, "packages/shared-contracts"), {
      recursive: true,
    });
    fs.cpSync(path.join(REPO_ROOT, "protocols/schema-versions"), path.join(upstream, "protocols/schema-versions"), {
      recursive: true,
    });
    fs.cpSync(path.join(REPO_ROOT, "packages/shared-contracts"), path.join(consumer, "packages/shared-contracts"), {
      recursive: true,
    });
    fs.cpSync(path.join(REPO_ROOT, "protocols/schema-versions"), path.join(consumer, "protocols/schema-versions"), {
      recursive: true,
    });
    fs.mkdirSync(path.join(consumer, "manvi/serve"), { recursive: true });
    fs.copyFileSync(
      path.join(REPO_ROOT, "manvi/serve/contract_manifest.json"),
      path.join(consumer, "manvi/serve/contract_manifest.json"),
    );
    fs.copyFileSync(
      path.join(REPO_ROOT, "manvi/serve/schema_versions_v1.json"),
      path.join(consumer, "manvi/serve/schema_versions_v1.json"),
    );

    // Bump upstream version and recompute manifest digest.
    const upPkgPath = path.join(upstream, "packages/shared-contracts/package.json");
    const upPkg = JSON.parse(fs.readFileSync(upPkgPath, "utf8"));
    upPkg.version = "1.0.1";
    fs.writeFileSync(upPkgPath, `${JSON.stringify(upPkg, null, 2)}\n`);

    const upManPath = path.join(upstream, "packages/shared-contracts/manifest.json");
    const upMan = JSON.parse(fs.readFileSync(upManPath, "utf8"));
    upMan.version = "1.0.1";
    upMan.digest = computeManifestDigest(upMan);
    fs.writeFileSync(upManPath, `${JSON.stringify(upMan, null, 2)}\n`);

    const res = syncSharedContracts({
      root: consumer,
      upstreamDir: upstream,
      expectedVersion: "1.0.1",
      expectedManifestDigest: upMan.digest,
      expectedSchemaVersionsDigest: upMan.files["schema-versions/v1.json"],
      expectedReleaseTrainDigest: upMan.files["release-train/v1.json"],
    });

    assert.equal(res.ok, true);
    assert.equal(res.version, "1.0.1");
    assert.equal(res.digest, upMan.digest);
    assert.equal(res.release_train_digest, upMan.files["release-train/v1.json"]);
    assert.ok(res.updated.includes("packages/shared-contracts/manifest.json"));
    assert.ok(res.updated.includes("manvi/serve/contract_manifest.json"));
    assert.ok(res.updated.includes("protocols/release-train/v1.json"));

    assert.equal(
      fs.readFileSync(path.join(consumer, "manvi/serve/contract_manifest.json"), "utf8"),
      fs.readFileSync(path.join(consumer, "packages/shared-contracts/manifest.json"), "utf8"),
    );
    assert.equal(
      sha256Hex(fs.readFileSync(path.join(consumer, "manvi/serve/schema_versions_v1.json"))),
      upMan.files["schema-versions/v1.json"],
    );
    assert.equal(
      sha256Hex(fs.readFileSync(path.join(consumer, "protocols/release-train/v1.json"))),
      upMan.files["release-train/v1.json"],
    );

    // Verify fail-closed on digest mismatch.
    assert.throws(
      () =>
        syncSharedContracts({
          root: consumer,
          upstreamDir: upstream,
          expectedManifestDigest: "0".repeat(64),
        }),
      /expected contracts_manifest_digest/,
    );

    // Verify fail-closed, with nothing written, when the golden vectors are
    // missing upstream or package.json disagrees with the manifest.
    const before = fs.readFileSync(path.join(consumer, "manvi/serve/contract_manifest.json"));
    const goldenPath = path.join(upstream, "protocols/schema-versions/compat-golden-vectors.json");
    const golden = fs.readFileSync(goldenPath);
    fs.rmSync(goldenPath);
    assert.throws(() => syncSharedContracts({ root: consumer, upstreamDir: upstream }), /missing protocols\/schema-versions\/compat-golden-vectors\.json/);
    fs.writeFileSync(goldenPath, golden);
    upPkg.version = "1.0.2";
    fs.writeFileSync(upPkgPath, `${JSON.stringify(upPkg, null, 2)}\n`);
    assert.throws(() => syncSharedContracts({ root: consumer, upstreamDir: upstream }), /package\.json version 1\.0\.2 differs/);
    assert.deepEqual(fs.readFileSync(path.join(consumer, "manvi/serve/contract_manifest.json")), before);
  } finally {
    fs.rmSync(upstream, { recursive: true, force: true });
    fs.rmSync(consumer, { recursive: true, force: true });
  }
});
