import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { describe, it } from "node:test";
import { applyPinSync, validateCompatManifest, verifyResearchLedgerSchemaParity } from "./sync-devcouncil-pin.mjs";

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
    analysis_binaries: ["devmap", "dcstore", "dcverify", "dcgrep", "dcredact"],
    companion_binaries: ["dcstore", "dcverify", "dcgrep", "dcredact"],
    ...overrides,
  };
}

describe("Manvi sync-devcouncil-pin", () => {
  it("rejects a manifest with no devmap store schema, which would leave the installer's devmap gate stale", () => {
    const m = sampleManifest();
    delete m.schemas.devmap_store;
    assert.throws(() => validateCompatManifest(m), /schemas\.devmap_store\.current_schema_version/);
  });

  it("rejects manifests without devmap-cli-installer.sh, without dcredact, or with bad digests", () => {
    assert.throws(
      () => validateCompatManifest(sampleManifest({ installers: [] })),
      /does not list devmap-cli-installer\.sh/,
    );
    assert.throws(
      () =>
        validateCompatManifest(
          sampleManifest({
            analysis_binaries: ["devmap", "dcstore", "dcverify", "dcgrep"],
          }),
        ),
      /missing required binary: dcredact/,
    );
    assert.throws(
      () =>
        validateCompatManifest(
          sampleManifest({
            companion_binaries: ["dcstore", "dcverify", "dcgrep"],
          }),
        ),
      /missing required binary: dcredact/,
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

      // A commit that is never the committed pin, so the sync always has a
      // line to move whatever scripts/module-pins.txt currently pins.
      const manifest = sampleManifest({ commit: "0123456789abcdef0123456789abcdef01234567" });
      const res = applyPinSync({ root: dir, manifest });
      assert.deepEqual(res.updated, ["scripts/module-pins.txt", "scripts/install.sh"]);

      const pins = readFileSync(path.join(dir, "scripts", "module-pins.txt"), "utf8");
      assert.ok(pins.includes(`DevCouncil\thttps://github.com/bharathvbcr/DevCouncil.git\t${manifest.commit}`));
      assert.ok(pins.includes("gusset\thttps://github.com/bharathvbcr/gusset.git\t"));

      const installSh = readFileSync(path.join(dir, "scripts", "install.sh"), "utf8");
      assert.ok(installSh.includes('DEVCOUNCIL_RELEASE_TAG="v0.3.0"'));
      assert.ok(installSh.includes('DEVCOUNCIL_EXPECTED_DC_STORE_SCHEMA="11"'));
      assert.ok(installSh.includes('DEVCOUNCIL_EXPECTED_WORKBENCH_SCHEMA="18"'));
      assert.ok(installSh.includes('DEVCOUNCIL_EXPECTED_DEVMAP_SCHEMA="34"'));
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

  it("accepts rolling pre-release manifests without binary archives while keeping stable tags strict", () => {
    const rolling = sampleManifest({
      tag: "v0.2.5-rolling.20261216",
      installers: [],
      archives: [],
    });
    assert.doesNotThrow(() => validateCompatManifest(rolling, "v0.2.5-rolling.20261216"));
  });

  it("keeps manvi/go.mod on the synced commit in the pin-sync workflow", () => {
    // manvi/go.mod requires DevCouncil at a pseudo-version naming the pinned
    // commit (check-release.mjs goModPinProblems). A sync that moved only
    // scripts/module-pins.txt would open a PR that fails the release gate, so
    // the workflow must move the Go requirement with it and check the pair.
    const wf = readFileSync(path.join(REPO_ROOT, ".github", "workflows", "sync-devcouncil-pin.yml"), "utf8");
    assert.match(wf, /actions\/setup-go@[0-9a-f]{40}/, "workflow must set up Go from a pinned action");
    assert.match(
      wf,
      /go -C manvi get "github\.com\/bharathvbcr\/DevCouncil\/backend\/go_orchestrator@\$\{?commit\}?"/,
      "workflow must move the DevCouncil Go requirement to the synced commit",
    );
    assert.match(wf, /go -C manvi mod tidy/, "workflow must tidy manvi/go.mod after the move");
    assert.match(wf, /goModPinProblems/, "workflow must check manvi/go.mod against scripts/module-pins.txt");
    const goTestIdx = wf.indexOf("go -C manvi test ./serve/... ./internal/contract/...");
    const openPrIdx = wf.indexOf("Open or update pin-sync pull request");
    assert.ok(goTestIdx > 0, "workflow must run Manvi Go serve and contract tests");
    assert.ok(openPrIdx > goTestIdx, "workflow must run Manvi Go tests before opening or updating the PR");
    assert.match(wf, /git add scripts\/module-pins\.txt scripts\/install\.sh manvi\/go\.mod manvi\/go\.sum/);
  });

  it("verifies crates/Cargo.toml loads against the synced DevCouncil commit before opening a PR", () => {
    const wf = readFileSync(path.join(REPO_ROOT, ".github", "workflows", "sync-devcouncil-pin.yml"), "utf8");
    const fetchIdx = wf.indexOf("git -C \"$devcouncil_dir\" fetch --depth 1 origin \"$commit\"");
    const metadataIdx = wf.indexOf("cargo metadata --manifest-path crates/Cargo.toml --no-deps --offline");
    const prIdx = wf.indexOf("Open or update pin-sync pull request");
    assert.ok(fetchIdx >= 0, "workflow must fetch DevCouncil at the synced commit");
    assert.ok(metadataIdx > fetchIdx, "workflow must run cargo metadata after checking out DevCouncil");
    assert.ok(prIdx > metadataIdx, "workflow must verify cargo metadata before opening the pin-sync PR");
  });

  it("validates optional schemas.research_ledger metadata and enforces sha256 parity", () => {
    assert.throws(
      () =>
        validateCompatManifest(
          sampleManifest({
            schemas: {
              devmap_store: { current_schema_version: 34, min_reader_schema_version: 30 },
              dc_store: { schema_version: 11, workbench_schema: 18 },
              research_ledger: { schema_version: 1, sha256: "bad" },
            },
          }),
        ),
      /malformed schemas\.research_ledger\.sha256/,
    );

    const { localSha } = verifyResearchLedgerSchemaParity({ root: REPO_ROOT });
    assert.match(localSha, /^[0-9a-f]{64}$/);

    assert.doesNotThrow(() =>
      verifyResearchLedgerSchemaParity({
        root: REPO_ROOT,
        manifest: sampleManifest({
          schemas: {
            devmap_store: { current_schema_version: 34, min_reader_schema_version: 30 },
            dc_store: { schema_version: 11, workbench_schema: 18 },
            research_ledger: { schema_version: 1, sha256: localSha },
          },
        }),
      }),
    );

    assert.throws(
      () =>
        verifyResearchLedgerSchemaParity({
          root: REPO_ROOT,
          manifest: sampleManifest({
            schemas: {
              devmap_store: { current_schema_version: 34, min_reader_schema_version: 30 },
              dc_store: { schema_version: 11, workbench_schema: 18 },
              research_ledger: { schema_version: 1, sha256: "0".repeat(64) },
            },
          }),
        }),
      /differs from DevCouncil release-compat manifest sha256/,
    );
  });
});
