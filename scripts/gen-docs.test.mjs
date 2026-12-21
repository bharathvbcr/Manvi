import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

import { loadStackManifest, renderStackDocsForRoot, runStackDocsCli } from "./gen-docs.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

test("committed Manvi docs match vendored stack manifest deterministically", () => {
  const manifest = loadStackManifest(REPO_ROOT);
  assert.equal(manifest.schemas.workbench_schema, 19);
  assert.equal(manifest.schemas.min_reader_schema_version, 30);
  assert.equal(manifest.schemas.host_contract_version, 4);

  const res = renderStackDocsForRoot({ root: REPO_ROOT, repoName: "Manvi" });
  assert.deepEqual(res.missingMarkers, []);
  assert.deepEqual(res.claimIssues, []);
  for (const item of res.results) {
    assert.equal(item.changed, false, `${item.relPath} drifted from vendored stack manifest`);
  }
});

test("Manvi --check fails when host contract v2 or workbench_schema 17 is reintroduced", () => {
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-stack-docs-"));
  try {
    for (const rel of [
      "protocols/release-train/v1.json",
      "protocols/schema-versions/v1.json",
      "README.md",
      "docs/WORKBENCH.md",
      "contracts/lease.schema.md",
      "scripts/install.sh",
      "docs/releases/v0.1.0.md",
    ]) {
      const dst = path.join(tmp, rel);
      fs.mkdirSync(path.dirname(dst), { recursive: true });
      fs.copyFileSync(path.join(REPO_ROOT, rel), dst);
    }
    const readmePath = path.join(tmp, "README.md");
    fs.writeFileSync(
      readmePath,
      fs.readFileSync(readmePath, "utf8").replace("host contract v4", "host contract v2"),
      "utf8",
    );
    assert.equal(runStackDocsCli(["--check", "--repo", "Manvi", "--root", tmp]), 1);
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});
