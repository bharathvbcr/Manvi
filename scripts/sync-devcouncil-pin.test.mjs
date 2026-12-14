import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { describe, it } from "node:test";
import { applyPinSync, validateCompatManifest } from "./sync-devcouncil-pin.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

function sampleManifest(overrides = {}) {
  return {
    schema_version: 1,
    tag: "v0.3.0",
    version: "0.3.0",
    commit: "1d82b1cf63bbdeef76866bcbe1dace41d69eba58",
    generated_at: "2026-12-14T00:00:00Z",
    schemas: {
      devmap_store: { current_schema_version: 34, min_reader_schema_version: 30 },
      dc_store: { schema_version: 11, workbench_schema: 18 },
    },
    installers: [
      { name: "devmap-cli-installer.sh", sha256: "a".repeat(64) },
      { name: "devmap-cli-installer.ps1", sha256: "b".repeat(64) },
    ],
    archives: [
      {
        name: "devmap-cli-x86_64-unknown-linux-gnu.tar.xz",
        target: "x86_64-unknown-linux-gnu",
        format: "tar.xz",
        binaries: ["devmap"],
        sha256: "1".repeat(64),
      },
    ],
    companion_binaries: ["dcstore", "dcverify", "dcgrep"],
    ...overrides,
  };
}

describe("Manvi sync-devcouncil-pin", () => {
  it("rejects manifests without devmap-cli-installer.sh or with bad digests", () => {
    assert.throws(
      () => validateCompatManifest(sampleManifest({ installers: [] })),
      /does not list devmap-cli-installer\.sh/,
    );
    assert.throws(
      () =>
        validateCompatManifest(
          sampleManifest({
            archives: [{ name: "devmap-cli-x86_64-unknown-linux-gnu.tar.xz", sha256: "not-a-sha" }],
          }),
        ),
      /malformed archive entry/,
    );
  });

  it("updates scripts/module-pins.txt and scripts/install.sh without touching gusset pin", () => {
    const dir = mkdtempSync(path.join(tmpdir(), "manvi-pin-sync-"));
    try {
      mkdirSync(path.join(dir, "scripts"), { recursive: true });
      writeFileSync(
        path.join(dir, "scripts", "module-pins.txt"),
        readFileSync(path.join(REPO_ROOT, "scripts", "module-pins.txt"), "utf8"),
      );
      writeFileSync(
        path.join(dir, "scripts", "install.sh"),
        readFileSync(path.join(REPO_ROOT, "scripts", "install.sh"), "utf8"),
      );

      const manifest = sampleManifest();
      const res = applyPinSync({ root: dir, manifest });
      assert.deepEqual(res.updated, ["scripts/module-pins.txt", "scripts/install.sh"]);

      const pins = readFileSync(path.join(dir, "scripts", "module-pins.txt"), "utf8");
      assert.ok(pins.includes(`DevCouncil\thttps://github.com/bharathvbcr/DevCouncil.git\t${manifest.commit}`));
      assert.ok(pins.includes("gusset\thttps://github.com/bharathvbcr/gusset.git\t"));

      const installSh = readFileSync(path.join(dir, "scripts", "install.sh"), "utf8");
      assert.ok(installSh.includes('DEVCOUNCIL_RELEASE_TAG="v0.3.0"'));
      // Verify there are no unpinned cargo install commands against main.
      for (const line of installSh.split("\n")) {
        if (line.includes("cargo install --git https://github.com/bharathvbcr/DevCouncil.git")) {
          assert.ok(
            line.includes("--tag ") || line.includes("--rev "),
            `unpinned cargo install line in scripts/install.sh: ${line}`,
          );
        }
      }
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });
});
