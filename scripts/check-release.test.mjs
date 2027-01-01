import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { execFileSync, spawnSync } from "node:child_process";
import { cpSync, lstatSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, readlinkSync, realpathSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { after, describe, it } from "node:test";
import {
  NOTES_LIMIT,
  actionTagProblems,
  assetProblems,
  changelogProblems,
  contractDiffProblems,
  contractMirrorProblems,
  binaryName,
  expectedBinaries,
  expectedContractAssets,
  expectedSboms,
  goModPinProblems,
  inTreeModuleProblems,
  localChecksumsProblems,
  notesProblems,
  main,
  parsePins,
  pinProblems,
  parseTag,
  releaseNotesParityProblems,
  tagNamesHead,
  workflowProblems,
  writeChecksums,
} from "./check-release.mjs";
import {
  loadFragments,
  renderChangelog,
  renderReleaseNotes,
  validateFragment,
} from "./render-changelog.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
/** @type {string[]} */
const tempDirs = [];

after(() => {
  for (const dir of tempDirs) rmSync(dir, { recursive: true, force: true });
});

const OLD_RELEASE_YAML = `
concurrency:
  cancel-in-progress: true
    run: |
      if [ "\${{ github.event_name }}" = "workflow_dispatch" ]; then
        VERSION="\${{ inputs.tag }}"
      fi
      generate_release_notes: true
`;

describe("parseTag", () => {
  it("accepts a plain release tag and a manvi/ submodule tag", () => {
    assert.deepEqual(parseTag("v0.0.5"), { ok: true, tag: "v0.0.5", submoduleTag: "manvi/v0.0.5", version: "0.0.5" });
    assert.deepEqual(parseTag("manvi/v0.0.5"), { ok: true, tag: "v0.0.5", submoduleTag: "manvi/v0.0.5", version: "0.0.5" });
  });

  it("rejects a suffix, a missing v, an unknown prefix, and an empty string", () => {
    for (const tag of ["v0.0.5-rc.1", "0.0.5", "", "v0.0", "vv0.0.5", "v0.0.5 ", "other/v0.0.5", "manvi/0.0.5"]) {
      const parsed = parseTag(tag);
      assert.equal(parsed.ok, false, tag);
    }
  });
});

describe("tagNamesHead", () => {
  it("fails when the tag names an older commit", () => {
    const result = tagNamesHead({
      tag: "v0.0.5",
      tagSha: "aaaaaaaaaaaa111111111111",
      headSha: "bbbbbbbbbbbb222222222222",
    });
    assert.equal(result.ok, false);
    if (!result.ok) assert.match(result.reason, /aaaaaaaaaaaa/);
  });

  it("fails when the tag does not exist", () => {
    const result = tagNamesHead({ tag: "v0.0.5", tagSha: null, headSha: "abc" });
    assert.equal(result.ok, false);
  });

  it("passes when the tag is HEAD", () => {
    assert.deepEqual(
      tagNamesHead({ tag: "v0.0.5", tagSha: "abc", headSha: "abc" }),
      { ok: true },
    );
  });

  it("validates that manvi/vX.Y.Z exists and points to the same commit as vX.Y.Z", () => {
    const missing = tagNamesHead({
      tag: "v0.1.0",
      tagSha: "aaaaaaaaaaaa111111111111",
      headSha: "aaaaaaaaaaaa111111111111",
      submoduleTag: "manvi/v0.1.0",
      submoduleTagSha: null,
    });
    assert.equal(missing.ok, false);
    if (!missing.ok) assert.match(missing.reason, /manvi\/v0\.1\.0 does not exist/);

    const drifted = tagNamesHead({
      tag: "v0.1.0",
      tagSha: "aaaaaaaaaaaa111111111111",
      headSha: "aaaaaaaaaaaa111111111111",
      submoduleTag: "manvi/v0.1.0",
      submoduleTagSha: "bbbbbbbbbbbb222222222222",
    });
    assert.equal(drifted.ok, false);
    if (!drifted.ok) assert.match(drifted.reason, /same commit/);

    assert.deepEqual(
      tagNamesHead({
        tag: "v0.1.0",
        tagSha: "aaaaaaaaaaaa111111111111",
        headSha: "aaaaaaaaaaaa111111111111",
        submoduleTag: "manvi/v0.1.0",
        submoduleTagSha: "aaaaaaaaaaaa111111111111",
      }),
      { ok: true },
    );
  });
});

describe("notes", () => {
  it("rejects empty notes, a missing version, and a body over the cap", () => {
    assert.match(notesProblems("   ", "v0.0.5", "notes")[0], /empty/);
    assert.match(notesProblems("# hello", "v0.0.5", "notes")[0], /do not mention/);
    const huge = `v0.0.5 ${"x".repeat(NOTES_LIMIT)}`;
    assert.match(notesProblems(huge, "v0.0.5", "notes")[0], /100000/);
  });

  it("accepts the curated v0.0.5 notes", () => {
    const notes = readFileSync(path.join(REPO_ROOT, "docs", "releases", "v0.0.5.md"), "utf8");
    assert.deepEqual(notesProblems(notes, "v0.0.5", "v0.0.5.md"), []);
    assert.ok(notes.length < NOTES_LIMIT);
  });
});

/** A CycloneDX stub that names the binary's digest, as sbomgen writes it. */
function writeAsset(dir, name, content = name) {
  writeFileSync(path.join(dir, name), content);
}
function writeSbomFor(dir, binary, sbomFile) {
  const content = createHash("sha256").update(readFileSync(path.join(dir, binary))).digest("hex");
  writeFileSync(
    path.join(dir, sbomFile),
    JSON.stringify({ bomFormat: "CycloneDX", metadata: { component: { hashes: [{ alg: "SHA-256", content }] } } }),
  );
}
function writeCompleteSet(dir, tag, opts) {
  const sboms = expectedSboms(tag, opts);
  expectedBinaries(tag, opts).forEach((name, i) => {
    writeAsset(dir, name);
    writeSbomFor(dir, name, sboms[i]);
  });
  for (const name of expectedContractAssets(tag)) {
    writeAsset(dir, name, name.endsWith(".json") ? '{"$schema":"https://json-schema.org/draft/2020-12/schema"}\n' : name);
  }
}

describe("assets", () => {
  it("names the Windows binary with .exe, unsigned darwin binary UNSIGNED, and contract assets", () => {
    assert.ok(expectedBinaries("v0.0.5").includes("manvi-v0.0.5-windows-amd64.exe"));
    assert.ok(expectedBinaries("v0.0.5").includes("manvi-desktop-v0.0.5-windows-amd64.exe"));
    assert.ok(expectedBinaries("v0.0.5").includes("anthropic-account-v0.0.5-windows-amd64.exe"));
    assert.equal(binaryName("v0.0.5", "darwin-arm64", { unsigned: true }), "manvi-v0.0.5-darwin-arm64-UNSIGNED");
    assert.equal(binaryName("v0.0.5", "darwin-arm64", { unsigned: true, name: "manvi-desktop" }), "manvi-desktop-v0.0.5-darwin-arm64-UNSIGNED");
    assert.equal(binaryName("v0.0.5", "darwin-arm64", { unsigned: true, name: "anthropic-account" }), "anthropic-account-v0.0.5-darwin-arm64-UNSIGNED");
    assert.equal(binaryName("v0.0.5", "linux-arm64", { unsigned: true }), "manvi-v0.0.5-linux-arm64");
    assert.equal(binaryName("v0.0.5", "windows-amd64", { unsigned: true }), "manvi-v0.0.5-windows-amd64.exe");
    assert.equal(expectedBinaries("v0.0.5").length, 17);
    assert.equal(expectedSboms("v0.0.5").length, 17);
    assert.ok(expectedBinaries("v0.0.5").includes("manvi-proxy-bridge-v0.0.5-linux-amd64"));
    assert.ok(expectedBinaries("v0.0.5").includes("manvi-proxy-bridge-v0.0.5-linux-arm64"));
    assert.ok(!expectedBinaries("v0.0.5").some((name) => name.startsWith("manvi-proxy-bridge-") && !name.includes("-linux-")));
    assert.equal(expectedSboms("v0.0.5")[0], "manvi-v0.0.5-darwin-amd64.sbom.cdx.json");
    assert.ok(expectedSboms("v0.0.5").includes("manvi-desktop-v0.0.5-darwin-amd64.sbom.cdx.json"));
    assert.ok(expectedSboms("v0.0.5").includes("anthropic-account-v0.0.5-darwin-amd64.sbom.cdx.json"));
    assert.ok(expectedSboms("v0.0.5").includes("manvi-proxy-bridge-v0.0.5-linux-amd64.sbom.cdx.json"));
    assert.ok(expectedSboms("v0.0.5").includes("manvi-proxy-bridge-v0.0.5-linux-arm64.sbom.cdx.json"));
    assert.deepEqual(expectedContractAssets("v0.0.5"), ["manvi-contracts-0.0.5.tgz", "serve.ops.schema.json"]);
    assert.deepEqual(expectedContractAssets("manvi/v0.0.5"), ["manvi-contracts-0.0.5.tgz", "serve.ops.schema.json"]);
    assert.throws(() => expectedContractAssets("0.0.5"), /must be v<major>/);
  });

  it("rejects a missing binary, missing contract asset, an empty file, a zip, and an extra name", () => {
    const dir = mkdtempSync(path.join(tmpdir(), "manvi-rel-"));
    tempDirs.push(dir);
    const names = expectedBinaries("v0.0.5");
    assert.deepEqual(assetProblems(dir, "v0.0.5"), [
      ...names.map((name) => `missing binary: ${name}`),
      ...expectedSboms("v0.0.5").map((name) => `missing sbom: ${name}`),
      ...expectedContractAssets("v0.0.5").map((name) => `missing contract asset: ${name}`),
    ]);

    for (const name of names) writeAsset(dir, name, "binary");
    writeFileSync(path.join(dir, names[0]), Buffer.from([0x50, 0x4b, 0x03, 0x04, 0x00]));
    writeFileSync(path.join(dir, names[1]), Buffer.alloc(0));
    writeAsset(dir, "manvi-v0.0.5-windows-arm64", "nope");
    writeAsset(dir, "anthropic-account-v0.0.5-windows-arm64", "nope");
    writeAsset(dir, "manvi-contracts-9.9.9.tgz", "wrong-version");
    const problems = assetProblems(dir, "v0.0.5");
    assert.ok(problems.some((line) => line.includes("zip")));
    assert.ok(problems.some((line) => line.includes("empty")));
    assert.ok(problems.some((line) => line.includes("missing contract asset: manvi-contracts-0.0.5.tgz")));
    assert.ok(problems.some((line) => line.includes("missing contract asset: serve.ops.schema.json")));
    assert.ok(problems.some((line) => line.includes("unexpected release file: manvi-v0.0.5-windows-arm64")));
    assert.ok(problems.some((line) => line.includes("unexpected release file: anthropic-account-v0.0.5-windows-arm64")));
    assert.ok(problems.some((line) => line.includes("unexpected release file: manvi-contracts-9.9.9.tgz")));
  });

  it("rejects missing, empty, invalid JSON, and wrong-version contract assets", () => {
    const dir = mkdtempSync(path.join(tmpdir(), "manvi-rel-contracts-"));
    tempDirs.push(dir);
    writeCompleteSet(dir, "v0.0.5");
    assert.deepEqual(assetProblems(dir, "v0.0.5"), []);

    rmSync(path.join(dir, "manvi-contracts-0.0.5.tgz"));
    writeFileSync(path.join(dir, "serve.ops.schema.json"), Buffer.alloc(0));
    writeAsset(dir, "manvi-contracts-0.0.4.tgz", "stale tarball");
    const problems = assetProblems(dir, "v0.0.5");
    assert.ok(problems.includes("missing contract asset: manvi-contracts-0.0.5.tgz"), problems.join("\n"));
    assert.ok(problems.includes("empty contract asset: serve.ops.schema.json"), problems.join("\n"));
    assert.ok(problems.includes("unexpected release file: manvi-contracts-0.0.4.tgz"), problems.join("\n"));

    writeAsset(dir, "serve.ops.schema.json", "not json");
    assert.ok(assetProblems(dir, "v0.0.5").some((line) => line.startsWith("contract asset is not JSON: serve.ops.schema.json")));
  });

  it("rejects an SBOM that is not CycloneDX, is not JSON, or names another binary's digest", () => {
    const dir = mkdtempSync(path.join(tmpdir(), "manvi-rel-sbom-"));
    tempDirs.push(dir);
    writeCompleteSet(dir, "v0.0.5");
    assert.deepEqual(assetProblems(dir, "v0.0.5"), []);
    const sboms = expectedSboms("v0.0.5");
    writeFileSync(path.join(dir, sboms[0]), "not json");
    writeFileSync(path.join(dir, sboms[1]), JSON.stringify({ bomFormat: "SPDX" }));
    writeSbomFor(dir, expectedBinaries("v0.0.5")[0], sboms[2]);
    const problems = assetProblems(dir, "v0.0.5");
    assert.ok(problems.some((line) => line.startsWith("sbom is not JSON")));
    assert.ok(problems.some((line) => line.startsWith("sbom is not CycloneDX")));
    assert.ok(problems.some((line) => line.includes("does not carry the SHA-256")));
  });

  it("writes shasum-compatible checksums over binaries, SBOMs, and contract assets", () => {
    const dir = mkdtempSync(path.join(tmpdir(), "manvi-rel-ok-"));
    tempDirs.push(dir);
    writeCompleteSet(dir, "v0.0.5");
    assert.deepEqual(assetProblems(dir, "v0.0.5"), []);
    const body = writeChecksums(dir, "v0.0.5");
    assert.match(body, /^[0-9a-f]{64} {2}manvi-v0\.0\.5-darwin-amd64\n/);
    assert.equal(body.trim().split("\n").length, 36);
    assert.match(body, / {2}manvi-v0\.0\.5-windows-amd64\.exe\.sbom\.cdx\.json\n/);
    assert.match(body, / {2}manvi-desktop-v0\.0\.5-windows-amd64\.exe\.sbom\.cdx\.json\n/);
    assert.match(body, / {2}anthropic-account-v0\.0\.5-windows-amd64\.exe\.sbom\.cdx\.json\n/);
    assert.match(body, / {2}manvi-proxy-bridge-v0\.0\.5-linux-amd64\.sbom\.cdx\.json\n/);
    assert.match(body, / {2}manvi-proxy-bridge-v0\.0\.5-linux-arm64\.sbom\.cdx\.json\n/);
    assert.match(body, /^[0-9a-f]{64} {2}manvi-contracts-0\.0\.5\.tgz$/m);
    assert.match(body, /^[0-9a-f]{64} {2}serve\.ops\.schema\.json$/m);
  });

  it("with unsigned set, accepts the -UNSIGNED darwin names and refuses the signed ones", () => {
    const dir = mkdtempSync(path.join(tmpdir(), "manvi-rel-unsigned-"));
    tempDirs.push(dir);
    writeCompleteSet(dir, "v0.0.5", { unsigned: true });
    assert.deepEqual(assetProblems(dir, "v0.0.5", { unsigned: true }), []);
    const signedView = assetProblems(dir, "v0.0.5");
    assert.ok(signedView.some((line) => line === "missing binary: manvi-v0.0.5-darwin-arm64"));
    assert.ok(signedView.some((line) => line === "unexpected release file: manvi-v0.0.5-darwin-arm64-UNSIGNED"));
  });
});

describe("workflow", () => {
  it("rejects the pre-fix release workflow", () => {
    const problems = workflowProblems({
      releaseYaml: OLD_RELEASE_YAML,
      verifyYaml: "run: ./verify.sh\n",
      publishScript: "echo notes",
      buildScript: "go build",
    });
    assert.ok(problems.some((line) => line.includes("--notes-file")));
    assert.ok(problems.some((line) => line.includes("generates notes")));
    assert.ok(problems.some((line) => line.includes("interpolates")));
    assert.ok(problems.some((line) => line.includes("cancels")));
    assert.ok(problems.some((line) => line.includes("module replacements")));
    assert.ok(problems.some((line) => line.includes("verify.sh")));
    assert.ok(problems.some((line) => line.includes("verify gate")));
    assert.ok(problems.some((line) => line.includes("consumer gate")));
    assert.ok(problems.some((line) => line.includes("waylode_run")));
    assert.ok(problems.some((line) => line.includes("persist-credentials")));
    assert.ok(problems.some((line) => line.includes("Rust toolchain")));
    assert.ok(problems.some((line) => line.includes("both the build and the publish job")));
  });

  it("rejects a release workflow that pipes rustup.rs into a shell, or has no signing or SBOM step", () => {
    const current = {
      releaseYaml: readFileSync(path.join(REPO_ROOT, ".github", "workflows", "release.yml"), "utf8"),
      verifyYaml: readFileSync(path.join(REPO_ROOT, ".github", "workflows", "verify.yml"), "utf8"),
      publishScript: readFileSync(path.join(REPO_ROOT, "scripts", "release-publish.sh"), "utf8"),
      buildScript: readFileSync(path.join(REPO_ROOT, "scripts", "release-build.sh"), "utf8"),
    };
    const piped = workflowProblems({
      ...current,
      releaseYaml: `${current.releaseYaml}\n        run: curl -sSf https://sh.rustup.rs | sh -s -- -y\n`,
    });
    assert.ok(piped.some((line) => line.includes("pipes a download into a shell")));
    const bare = workflowProblems({
      ...current,
      releaseYaml: current.releaseYaml.replaceAll("scripts/release-sign-macos.sh", "x").replaceAll("scripts/release-sbom.sh", "y"),
    });
    assert.ok(bare.some((line) => line.includes("does not sign")));
    const dup = workflowProblems({
      ...current,
      releaseYaml: current.releaseYaml.replace('      - "v*"', '      - "v*"\n      - "manvi/v*"'),
    });
    assert.ok(dup.some((line) => line.includes("duplicate builds")));
  });

  it("accepts the workflows in this tree and rejects tool-versions.env and dispatch-secret drift", () => {
    const current = {
      releaseYaml: readFileSync(path.join(REPO_ROOT, ".github", "workflows", "release.yml"), "utf8"),
      verifyYaml: readFileSync(path.join(REPO_ROOT, ".github", "workflows", "verify.yml"), "utf8"),
      nightlyVerifyYaml: readFileSync(path.join(REPO_ROOT, ".github", "workflows", "nightly-verify.yml"), "utf8"),
      rollbackYaml: readFileSync(path.join(REPO_ROOT, ".github", "workflows", "rollback-release.yml"), "utf8"),
      pinParityYaml: readFileSync(path.join(REPO_ROOT, ".github", "workflows", "pin-parity.yml"), "utf8"),
      scorecardYaml: readFileSync(path.join(REPO_ROOT, ".github", "workflows", "scorecard.yml"), "utf8"),
      publishScript: readFileSync(path.join(REPO_ROOT, "scripts", "release-publish.sh"), "utf8"),
      buildScript: readFileSync(path.join(REPO_ROOT, "scripts", "release-build.sh"), "utf8"),
      toolVersionsEnv: readFileSync(path.join(REPO_ROOT, "scripts", "tool-versions.env"), "utf8"),
    };
    assert.deepEqual(workflowProblems(current), []);
    for (const [field, label] of [
      ["verifyYaml", "verify.yml"],
      ["pinParityYaml", "pin-parity.yml"],
      ["scorecardYaml", "scorecard.yml"],
    ]) {
      const cancelsAll = workflowProblems({
        ...current,
        [field]: current[field].replace(/cancel-in-progress:\s*.+/, "cancel-in-progress: true"),
      });
      assert.ok(
        cancelsAll.some((line) => line.includes(label) && line.includes("cancel-in-progress: true")),
        `${label}: ${cancelsAll.join("\n")}`,
      );
    }
    const scorecardNoCancelFalse = workflowProblems({
      ...current,
      scorecardYaml: current.scorecardYaml.replace(/cancel-in-progress:\s*false/, ""),
    });
    assert.ok(
      scorecardNoCancelFalse.some((line) => line.includes("scorecard.yml") && line.includes("cancel-in-progress: false")),
      scorecardNoCancelFalse.join("\n"),
    );
    const rustDrift = workflowProblems({
      ...current,
      releaseYaml: current.releaseYaml.replace(/RUST_TOOLCHAIN:\s*"[^"]+"/, 'RUST_TOOLCHAIN: "1.99.0"'),
    });
    assert.ok(rustDrift.some((line) => line.includes("RUST_TOOLCHAIN") && line.includes("tool-versions.env")));
    const nodeDrift = workflowProblems({
      ...current,
      releaseYaml: current.releaseYaml.replace(/node-version:\s*\S+/, "node-version: 20.0.0"),
    });
    assert.ok(nodeDrift.some((line) => line.includes("node-version") && line.includes("tool-versions.env")));
    for (const [field, label] of [
      ["releaseYaml", "release.yml"],
      ["nightlyVerifyYaml", "nightly-verify.yml"],
      ["rollbackYaml", "rollback-release.yml"],
    ]) {
      const splitSecret = workflowProblems({
        ...current,
        [field]: current[field].replace("secrets.CONSUMER_DISPATCH_TOKEN", "secrets.MANVI_CONSUMER_DISPATCH_TOKEN"),
      });
      assert.ok(
        splitSecret.some((line) => line.includes(label) && line.includes("MANVI_CONSUMER_DISPATCH_TOKEN")),
        `${label}: ${splitSecret.join("\n")}`,
      );
    }
    const missingNightlyCreds = workflowProblems({
      ...current,
      nightlyVerifyYaml: current.nightlyVerifyYaml.replace("persist-credentials: false", ""),
    });
    assert.ok(
      missingNightlyCreds.some((line) => line.includes("nightly-verify.yml") && line.includes("persist-credentials")),
      missingNightlyCreds.join("\n"),
    );

    const topIdToken = workflowProblems({
      ...current,
      releaseYaml: current.releaseYaml.replace("permissions:\n  contents: read", "permissions:\n  contents: read\n  id-token: write"),
    });
    assert.ok(topIdToken.some((line) => line.includes("id-token: write at the top level")), topIdToken.join("\n"));

    const noPublishIdToken = workflowProblems({
      ...current,
      releaseYaml: current.releaseYaml.replace(/\n\s+id-token:\s*write\b/, ""),
    });
    assert.ok(noPublishIdToken.some((line) => line.includes("publish job does not grant id-token: write")), noPublishIdToken.join("\n"));

    const unpinnedCosign = workflowProblems({
      ...current,
      releaseYaml: current.releaseYaml.replace(/sigstore\/cosign-installer@[0-9a-f]{40}/, "sigstore/cosign-installer@v4.1.4"),
    });
    assert.ok(unpinnedCosign.some((line) => line.includes("SHA-pinned sigstore/cosign-installer")), unpinnedCosign.join("\n"));

    const noSignBlob = workflowProblems({
      ...current,
      publishScript: current.publishScript.replaceAll("cosign sign-blob --yes --bundle", "echo skipped"),
    });
    assert.ok(noSignBlob.some((line) => line.includes("cosign sign-blob --yes --bundle")), noSignBlob.join("\n"));
  });
});

describe("pins", () => {
  it("rejects a short sha", () => {
    assert.throws(
      () => parsePins("DevCouncil\thttps://github.com/bharathvbcr/DevCouncil.git\tabc\n"),
      /sha/,
    );
  });

  it("reads the committed pins", () => {
    const rows = parsePins(readFileSync(path.join(REPO_ROOT, "scripts", "module-pins.txt"), "utf8"));
    assert.deepEqual(rows.map((row) => row.name), ["DevCouncil", "gusset"]);
    for (const row of rows) assert.match(row.sha, /^[0-9a-f]{40}$/);
  });
});

describe("go.mod pins", () => {
  function fixture(goModBody, pinsBody) {
    const root = mkdtempSync(path.join(tmpdir(), "manvi-gomod-"));
    tempDirs.push(root);
    mkdirSync(path.join(root, "scripts"), { recursive: true });
    mkdirSync(path.join(root, "manvi"), { recursive: true });
    writeFileSync(
      path.join(root, "scripts", "module-pins.txt"),
      pinsBody ??
        "DevCouncil\thttps://github.com/bharathvbcr/DevCouncil.git\t50c59247868fa3ffa0a9958ffefe97ce8e29e918\n" +
          "gusset\thttps://github.com/bharathvbcr/gusset.git\tcce5c673455b3be0869fe3bb42a81cad36df98c1\n",
    );
    writeFileSync(path.join(root, "manvi", "go.mod"), goModBody);
    return root;
  }

  it("accepts this repository's manvi/go.mod against scripts/module-pins.txt", () => {
    assert.deepEqual(goModPinProblems(REPO_ROOT), []);
  });

  it("fails when manvi/go.mod drifts from scripts/module-pins.txt", () => {
    const root = fixture(
      "module github.com/bharathvbcr/Manvi/manvi\n\ngo 1.27.5\n\nrequire (\n" +
        "\tgithub.com/bharathvbcr/DevCouncil/backend/go_orchestrator v0.0.0-20261203184526-deadbeef1234\n" +
        "\tgithub.com/bharathvbcr/gusset v0.0.4-0.20261128170635-cce5c673455b\n)\n",
    );
    const problems = goModPinProblems(root);
    assert.equal(problems.length, 1, problems.join("\n"));
    assert.match(problems[0], /deadbeef1234.*50c59247868f/);
  });

  it("fails when manvi/go.mod carries a replace directive or bare v0.0.0", () => {
    const root = fixture(
      "module github.com/bharathvbcr/Manvi/manvi\n\ngo 1.27.5\n\nrequire (\n" +
        "\tgithub.com/bharathvbcr/DevCouncil/backend/go_orchestrator v0.0.0\n" +
        "\tgithub.com/bharathvbcr/gusset v0.0.4-0.20261128170635-cce5c673455b\n)\n\n" +
        "replace github.com/bharathvbcr/DevCouncil/backend/go_orchestrator => ../../DevCouncil/backend/go_orchestrator\n",
    );
    const problems = goModPinProblems(root);
    assert.ok(problems.some((p) => p.includes("replace directive")), problems.join("\n"));
    assert.ok(problems.some((p) => p.includes("bare v0.0.0")), problems.join("\n"));
  });
});

describe("in-tree Go modules", () => {
  const MOD = "github.com/bharathvbcr/Manvi/hosttelemetry";

  /** A copy of this repository's manvi/go.mod, go.sum, LICENSE and hosttelemetry/, in git. */
  function copyFixture() {
    const root = mkdtempSync(path.join(tmpdir(), "manvi-intree-"));
    tempDirs.push(root);
    mkdirSync(path.join(root, "manvi"), { recursive: true });
    for (const f of ["go.mod", "go.sum"]) {
      writeFileSync(path.join(root, "manvi", f), readFileSync(path.join(REPO_ROOT, "manvi", f)));
    }
    writeFileSync(path.join(root, "LICENSE"), readFileSync(path.join(REPO_ROOT, "LICENSE")));
    const src = path.join(REPO_ROOT, "hosttelemetry");
    cpSync(src, path.join(root, "hosttelemetry"), { recursive: true });
    return root;
  }

  it("accepts this repository's hosttelemetry/ against the pin in manvi/go.mod", () => {
    const { errors } = inTreeModuleProblems(REPO_ROOT);
    assert.deepEqual(errors, []);
  });

  it("fails when hosttelemetry/ differs from the pinned module by one byte", () => {
    const root = copyFixture();
    const file = path.join(root, "hosttelemetry", "policy.go");
    writeFileSync(file, readFileSync(file, "utf8") + "\n");
    const { errors } = inTreeModuleProblems(root);
    assert.equal(errors.length, 1, errors.join("\n"));
    assert.match(errors[0], /hosttelemetry\/ is not byte-identical/);
  });

  it("fails when hosttelemetry/ gains a file the pinned module does not have", () => {
    const root = copyFixture();
    writeFileSync(path.join(root, "hosttelemetry", "extra.go"), "package hosttelemetry\n");
    const { errors } = inTreeModuleProblems(root);
    assert.ok(errors.some((e) => /not byte-identical/.test(e)), errors.join("\n"));
  });

  it("fails when manvi/go.sum has no hash for the pinned in-tree module", () => {
    const root = copyFixture();
    const sum = path.join(root, "manvi", "go.sum");
    writeFileSync(sum, readFileSync(sum, "utf8").split("\n").filter((l) => !l.startsWith(MOD + " ")).join("\n"));
    const { errors } = inTreeModuleProblems(root);
    assert.ok(errors.some((e) => /has no h1 hash/.test(e)), errors.join("\n"));
  });

  it("reports the ancestry half NOT COVERED, not passed, in a clone without the pinned commit", () => {
    const root = copyFixture();
    execFileSync("git", ["-C", root, "init", "-q"]);
    const { errors, notCovered } = inTreeModuleProblems(root);
    assert.deepEqual(errors, []);
    assert.equal(notCovered.length, 1, notCovered.join("\n"));
    assert.match(notCovered[0], /does not have/);
  });
});

describe("sibling pins", () => {
  const git = (cwd, ...args) =>
    execFileSync("git", ["-C", cwd, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", ...args], { encoding: "utf8" }).trim();
  /** A Manvi root with sibling DevCouncil and gusset repositories at their pins. */
  function siblings() {
    const top = mkdtempSync(path.join(tmpdir(), "manvi-pins-"));
    tempDirs.push(top);
    const rows = [];
    for (const name of ["DevCouncil", "gusset"]) {
      const dir = path.join(top, name);
      mkdirSync(dir);
      git(dir, "init", "--quiet");
      writeFileSync(path.join(dir, "f"), "1\n");
      git(dir, "add", "-A");
      git(dir, "commit", "--quiet", "-m", "pin");
      rows.push(`${name}\thttps://github.com/x/${name}.git\t${git(dir, "rev-parse", "HEAD")}`);
    }
    const root = path.join(top, "Manvi");
    mkdirSync(path.join(root, "scripts"), { recursive: true });
    writeFileSync(path.join(root, "scripts", "module-pins.txt"), `${rows.join("\n")}\n`);
    return { top, root };
  }
  const advance = (dir) => {
    writeFileSync(path.join(dir, "f"), "2\n");
    git(dir, "commit", "--quiet", "-am", "later");
  };

  it("is silent when both siblings are exactly at their pins", () => {
    assert.deepEqual(pinProblems(siblings().root), { errors: [], notCovered: [] });
  });

  it("fails by default on a sibling past its pin, naming HEAD, pin and distance", () => {
    const { top, root } = siblings();
    advance(path.join(top, "DevCouncil"));
    const { errors, notCovered } = pinProblems(root);
    assert.equal(errors.length, 1, errors.join("\n"));
    assert.match(errors[0], /^DevCouncil is at [0-9a-f]{12}, pinned [0-9a-f]{12} \(1 ahead, 0 behind\), clean\./);
    assert.deepEqual(notCovered, []);
  });

  it("reports uncommitted edits in a sibling that is at the pin", () => {
    const { top, root } = siblings();
    writeFileSync(path.join(top, "gusset", "f"), "edited\n");
    const { errors } = pinProblems(root);
    assert.match(errors[0], /^gusset is at the pin, pinned [0-9a-f]{12} \(0 ahead, 0 behind\), with uncommitted changes/);
  });

  it("moves a mismatch to NOT COVERED only when the opt-out is given", () => {
    const { top, root } = siblings();
    advance(path.join(top, "gusset"));
    const out = pinProblems(root, { allowUnpinned: true });
    assert.deepEqual(out.errors, []);
    assert.equal(out.notCovered.length, 1);
    assert.match(out.notCovered[0], /^gusset is at /);
  });

  it("names the bootstrap when a sibling is absent", () => {
    const { top, root } = siblings();
    rmSync(path.join(top, "DevCouncil"), { recursive: true });
    assert.match(pinProblems(root).errors[0], /module DevCouncil is not checked out at .*run scripts\/fetch-modules\.sh/);
  });

  it("main fails closed with no sibling checkout, as the publish job would see it, and prints what to run", () => {
    const { top, root } = siblings();
    rmSync(path.join(top, "DevCouncil"), { recursive: true });
    const lines = [];
    const original = console.error;
    console.error = (line) => lines.push(String(line));
    try {
      assert.equal(main(["--root", root]), 1);
    } finally {
      console.error = original;
    }
    assert.ok(lines.some((l) => l.includes("fetch-modules.sh")), lines.join("\n"));
  });

  it("main honours the opt-out locally and never for a tag run", () => {
    const { top, root } = siblings();
    advance(path.join(top, "DevCouncil"));
    const lines = [];
    const original = console.error;
    console.error = (line) => lines.push(String(line));
    const saved = process.env.GITHUB_ACTIONS;
    delete process.env.GITHUB_ACTIONS;
    try {
      main(["--root", root, "--allow-unpinned"]);
      assert.ok(lines.some((l) => l.startsWith("check-release: NOT COVERED: DevCouncil is at")), lines.join("\n"));
      lines.length = 0;
      main(["--root", root, "--allow-unpinned", "--tag", "v1.2.3"]);
      assert.equal(lines.some((l) => l.includes("NOT COVERED")), false, lines.join("\n"));
      assert.ok(lines.some((l) => l.startsWith("check-release: DevCouncil is at")), lines.join("\n"));
    } finally {
      console.error = original;
      if (saved !== undefined) process.env.GITHUB_ACTIONS = saved;
    }
  });
});

describe("fetch-modules --link-main", () => {
  const git = (cwd, ...args) =>
    execFileSync("git", ["-C", cwd, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", ...args], { encoding: "utf8" }).trim();
  /**
   * top/Manvi is the main worktree with the scripts committed and sibling
   * checkouts top/DevCouncil and top/gusset at the pins; top/Manvi/.wt/x is a
   * linked worktree nested inside it, where ../DevCouncil does not exist.
   */
  function nested() {
    const top = realpathSync(mkdtempSync(path.join(tmpdir(), "manvi-link-")));
    tempDirs.push(top);
    const rows = [];
    for (const name of ["DevCouncil", "gusset"]) {
      const dir = path.join(top, name);
      mkdirSync(dir);
      git(dir, "init", "--quiet");
      writeFileSync(path.join(dir, "f"), "1\n");
      git(dir, "add", "-A");
      git(dir, "commit", "--quiet", "-m", "pin");
      rows.push(`${name}\thttps://github.com/x/${name}.git\t${git(dir, "rev-parse", "HEAD")}`);
    }
    const main = path.join(top, "Manvi");
    mkdirSync(path.join(main, "scripts"), { recursive: true });
    writeFileSync(path.join(main, "scripts", "module-pins.txt"), `${rows.join("\n")}\n`);
    writeFileSync(path.join(main, "scripts", "fetch-modules.sh"), readFileSync(path.join(REPO_ROOT, "scripts", "fetch-modules.sh")));
    git(main, "init", "--quiet");
    git(main, "add", "-A");
    git(main, "commit", "--quiet", "-m", "init");
    const wt = path.join(main, ".wt", "x");
    git(main, "worktree", "add", "--quiet", "--detach", wt);
    return { top, main, wt };
  }
  const run = (cwd, ...args) => spawnSync("bash", [path.join(cwd, "scripts", "fetch-modules.sh"), ...args], { encoding: "utf8" });

  it("links both siblings from the main worktree and is idempotent", () => {
    const { top, wt } = nested();
    const first = run(wt, "--link-main");
    assert.equal(first.status, 0, first.stderr);
    for (const name of ["DevCouncil", "gusset"]) {
      assert.equal(lstatSync(path.join(wt, "..", name)).isSymbolicLink(), true);
      assert.equal(readlinkSync(path.join(wt, "..", name)), path.join(top, name));
    }
    const again = run(wt, "--link-main");
    assert.equal(again.status, 0, again.stderr);
    assert.match(again.stdout, /already resolves/);
  });

  it("refuses to replace an existing directory", () => {
    const { wt } = nested();
    mkdirSync(path.join(wt, "..", "DevCouncil"));
    const out = run(wt, "--link-main");
    assert.notEqual(out.status, 0);
    assert.match(out.stderr, /refusing to replace .*DevCouncil/);
  });

  it("refuses a main-worktree sibling that is not at the pin", () => {
    const { top, wt } = nested();
    writeFileSync(path.join(top, "gusset", "f"), "2\n");
    git(path.join(top, "gusset"), "commit", "--quiet", "-am", "later");
    const out = run(wt, "--link-main");
    assert.notEqual(out.status, 0);
    assert.match(out.stderr, /refusing to link .*gusset: it is at/);
  });

  it("refuses --link-main in the main worktree and an unknown argument", () => {
    const { main, wt } = nested();
    const inMain = run(main, "--link-main");
    assert.notEqual(inMain.status, 0);
    assert.match(inMain.stderr, /is the main worktree/);
    assert.equal(run(wt, "--bogus").status, 2);
  });

  it("accepts CRLF pins, which is what a Windows checkout writes", () => {
    const { main } = nested();
    const pins = path.join(main, "scripts", "module-pins.txt");
    writeFileSync(pins, readFileSync(pins, "utf8").replace(/\n/g, "\r\n"));
    const out = run(main);
    assert.equal(out.status, 0, out.stderr);
    assert.match(out.stdout, /DevCouncil already at/);
    assert.match(out.stdout, /gusset already at/);
  });
});

describe("verify gate", () => {
  const SHA = "a".repeat(40);
  const run = (id, conclusion, more = {}) => ({
    databaseId: id, headSha: SHA, event: "push", status: "completed", conclusion, url: `u/${id}`, ...more,
  });
  /**
   * Runs release-verify-gate.sh with a fake `gh` that lists `runs`, or fails. The
   * fake answers the script's own --json and --jq: it prints the fields the filter
   * names, in its order, and refuses one --json did not ask for, as gh does.
   */
  function gate(runs, { ghFails = false, commit = SHA } = {}) {
    const dir = mkdtempSync(path.join(tmpdir(), "manvi-gate-"));
    tempDirs.push(dir);
    writeFileSync(path.join(dir, "runs.json"), JSON.stringify(runs));
    writeFileSync(
      path.join(dir, "gh.cjs"),
      String.raw`const arg = (name) => process.argv[process.argv.indexOf(name) + 1];
const asked = arg("--json").split(",");
const filter = /^\.\[\] \| \[(.*)\] \| @tsv$/.exec(arg("--jq"));
if (!filter) { console.error("fake gh cannot read this filter: " + arg("--jq")); process.exit(1); }
const fields = filter[1].split(", ").map((f) => f.slice(1));
const missing = fields.find((f) => !asked.includes(f));
if (missing) { console.error("not requested with --json: " + missing); process.exit(1); }
for (const r of require("./runs.json")) console.log(fields.map((f) => r[f]).join("\t"));
`,
    );
    writeFileSync(
      path.join(dir, "gh"),
      `#!/bin/sh\n${ghFails ? "exit 1" : `exec "${process.execPath}" "${dir}/gh.cjs" "$@"`}\n`,
      { mode: 0o755 },
    );
    return spawnSync("bash", [path.join(REPO_ROOT, "scripts", "release-verify-gate.sh")], {
      encoding: "utf8",
      env: { ...process.env, PATH: `${dir}:${process.env.PATH}`, RELEASE_COMMIT: commit, GH_REPO: "o/r" },
    });
  }

  it("passes on a completed successful verify run at the commit and prints its url", () => {
    for (const event of ["push", "workflow_dispatch"]) {
      const out = gate([run("11", "failure"), run("12", "success", { event })]);
      assert.equal(out.status, 0, out.stderr);
      assert.equal(out.stdout.trim().split("\n").pop(), "u/12");
    }
  });

  it("refuses a failed, unfinished, other-commit or absent run", () => {
    for (const runs of [
      [run("1", "failure")],
      [run("1", "", { status: "in_progress" })],
      [run("1", "success", { headSha: "b".repeat(40) })],
      [],
    ]) {
      const out = gate(runs);
      assert.equal(out.status, 1, JSON.stringify(runs));
      assert.match(out.stderr, /no successful verify run/);
    }
  });

  // A pull request that changes prose only leaves out macOS, Windows and the
  // DevCouncil-main check (scripts/ci-route.sh) and its run still succeeds.
  it("refuses a commit whose only green run is a pull request's, and says why", () => {
    const green = run("2", "success", { event: "pull_request" });
    for (const runs of [[green], [green, run("1", "failure")], [run("3", "", { status: "in_progress" }), green]]) {
      const out = gate(runs);
      assert.equal(out.status, 1, JSON.stringify(runs));
      assert.match(out.stderr, /no successful verify run/);
      assert.match(out.stderr, /pull request run/);
    }
    const both = gate([green, run("1", "success")]);
    assert.equal(both.status, 0, both.stderr);
    assert.equal(both.stdout.trim().split("\n").pop(), "u/1");
  });

  it("refuses when gh itself fails, and a commit that is not a full id", () => {
    assert.equal(gate([], { ghFails: true }).status, 1);
    assert.equal(gate([run("1", "success")], { commit: "main" }).status, 1);
  });
});

describe("contract mirror", () => {
  const CONTRACTS = {
    "README.md": "# contracts\n",
    "event.schema.json": '{"type":"object"}\n',
    "lease.schema.md": "# lease\n",
  };
  const sha256 = (body) => createHash("sha256").update(body).digest("hex");
  const checksumsFor = (files) =>
    Object.entries(files)
      .map(([name, body]) => `${sha256(body)}  ${name}\n`)
      .join("");
  /**
   * A Manvi root whose contracts/ holds `files`, plus CHECKSUMS (recorded
   * from `recorded`, which defaults to `files`) and the noise a real copy
   * carries: a tools/ subdirectory and a hidden file.
   */
  function manvi(files = CONTRACTS, { recorded = files, checksums } = {}) {
    const root = mkdtempSync(path.join(tmpdir(), "manvi-contracts-"));
    tempDirs.push(root);
    const dir = path.join(root, "contracts");
    mkdirSync(path.join(dir, "tools"), { recursive: true });
    for (const [name, body] of Object.entries(files)) writeFileSync(path.join(dir, name), body);
    writeFileSync(path.join(dir, "CHECKSUMS"), checksums ?? checksumsFor(recorded));
    writeFileSync(path.join(dir, "tools", "checksums.py"), "machinery, not contract\n");
    writeFileSync(path.join(dir, ".DS_Store"), "finder noise\n");
    return root;
  }
  /** DevCouncil backend/contracts at the pin, as git ls-tree and git show see it. */
  function upstream(files = CONTRACTS, { unreadable = [], extraEntries = [] } = {}) {
    /** @type {Record<string, string>} */
    const all = { ...files, CHECKSUMS: checksumsFor(files) };
    return {
      list: (/** @type {string} */ dir) => {
        assert.equal(dir, "backend/contracts");
        return [
          ...Object.keys(all).map((name) => ({ mode: "100644", type: "blob", name })),
          { mode: "040000", type: "tree", name: "tools" },
          ...extraEntries,
        ];
      },
      read: (/** @type {string} */ relative) => {
        const name = relative.replace(/^backend\/contracts\//, "");
        if (unreadable.includes(name) || !(name in all)) {
          throw new Error(`fatal: path '${relative}' does not exist in the pin`);
        }
        return Buffer.from(all[name]);
      },
    };
  }

  it("holds when every contract file matches DevCouncil's at the pin", () => {
    // tools/, .DS_Store and an upstream symlink are not contract files.
    const pinned = upstream(CONTRACTS, { extraEntries: [{ mode: "120000", type: "blob", name: "link.md" }] });
    assert.deepEqual(contractMirrorProblems(manvi(), pinned), []);
  });

  it("names a contract file edited here", () => {
    const edited = { ...CONTRACTS, "event.schema.json": '{"type":"array"}\n' };
    const problems = contractMirrorProblems(manvi(edited), upstream());
    assert.ok(
      problems.includes("contracts/event.schema.json differs from DevCouncil backend/contracts/event.schema.json at the pinned commit"),
      problems.join("\n"),
    );
  });

  it("names a contract file missing here", () => {
    /** @type {Record<string, string>} */
    const files = { ...CONTRACTS };
    delete files["lease.schema.md"];
    const problems = contractMirrorProblems(manvi(files, { recorded: CONTRACTS }), upstream());
    assert.ok(
      problems.includes("contracts/lease.schema.md is missing; DevCouncil has backend/contracts/lease.schema.md at the pinned commit"),
      problems.join("\n"),
    );
  });

  it("names a contract file here that DevCouncil does not have", () => {
    const problems = contractMirrorProblems(manvi({ ...CONTRACTS, "extra.json": "[]\n" }), upstream());
    assert.ok(
      problems.includes("contracts/extra.json is not in DevCouncil backend/contracts at the pinned commit"),
      problems.join("\n"),
    );
  });

  it("names an upstream contract file it cannot read", () => {
    const problems = contractMirrorProblems(manvi(), upstream(CONTRACTS, { unreadable: ["README.md"] }));
    assert.ok(
      problems.some((p) => p.startsWith("contracts/README.md: cannot read DevCouncil backend/contracts/README.md at the pinned commit")),
      problems.join("\n"),
    );
  });

  it("reports that the comparison could not run, rather than returning nothing", () => {
    const unlistable = {
      list: () => {
        throw new Error("fatal: not a git repository: ../DevCouncil\nmore");
      },
      read: () => {
        throw new Error("unreachable");
      },
    };
    const problems = contractMirrorProblems(manvi(), unlistable);
    assert.equal(problems.length, 1, problems.join("\n"));
    assert.match(
      problems[0],
      /^contract mirror could not run: cannot list DevCouncil backend\/contracts at the pinned commit \(fatal: not a git repository/,
    );

    const empty = { list: () => [], read: unlistable.read };
    const none = contractMirrorProblems(manvi(), empty);
    assert.equal(none.length, 1, none.join("\n"));
    assert.match(none[0], /^contract mirror could not run: DevCouncil backend\/contracts has no contract files at the pinned commit/);
  });

  it("reports that the comparison could not run when no DevCouncil checkout is beside Manvi", () => {
    // The default reader, not an injected one: a pin with nothing to read it from.
    const root = manvi();
    mkdirSync(path.join(root, "scripts"));
    writeFileSync(
      path.join(root, "scripts", "module-pins.txt"),
      `DevCouncil\thttps://github.com/bharathvbcr/DevCouncil.git\t${"a".repeat(40)}\n`,
    );
    const problems = contractMirrorProblems(root);
    assert.equal(problems.length, 1, problems.join("\n"));
    assert.match(problems[0], /^contract mirror could not run: /);
  });

  it("lets a contract Manvi owns sit beside the vendored ones, and still records its checksum", () => {
    // The serve seam is Manvi's own wire protocol: DevCouncil never has it.
    const owned = { ...CONTRACTS, "serve.ops.schema.json": "{}\n" };
    assert.deepEqual(contractMirrorProblems(manvi(owned), upstream()), []);

    const unrecorded = contractMirrorProblems(manvi(owned, { recorded: CONTRACTS }), upstream());
    assert.ok(
      unrecorded.some((p) => p.startsWith("contracts/CHECKSUMS: serve.ops.schema.json: not recorded")),
      unrecorded.join("\n"),
    );
  });

  it("checks that this copy's CHECKSUMS describes its own files", () => {
    // Every file matches upstream byte for byte; only the manifest is stale.
    const stale = { ...CONTRACTS, "README.md": "# old readme\n" };
    const problems = contractMirrorProblems(manvi(CONTRACTS, { recorded: stale }), upstream());
    assert.deepEqual(problems, [
      `contracts/CHECKSUMS: README.md: recorded ${sha256("# old readme\n")}, actual ${sha256("# contracts\n")}`,
    ]);

    const added = { ...CONTRACTS, "new.json": "{}\n" };
    const unrecorded = contractMirrorProblems(manvi(added, { recorded: CONTRACTS }), upstream(added));
    assert.ok(unrecorded.some((p) => p.startsWith("contracts/CHECKSUMS: new.json: not recorded")), unrecorded.join("\n"));

    const malformed = contractMirrorProblems(manvi(CONTRACTS, { checksums: "not a checksum line\n" }), upstream());
    assert.ok(malformed.some((p) => p.startsWith("contracts/CHECKSUMS line 1 is not")), malformed.join("\n"));
  });

  it("verifies local contracts/CHECKSUMS completeness on the real repository and fails on unlisted files", () => {
    assert.deepEqual(localChecksumsProblems(REPO_ROOT), []);

    const withUnlisted = manvi({ ...CONTRACTS, "untracked.schema.json": "{}\n" }, { recorded: CONTRACTS });
    const problems = localChecksumsProblems(withUnlisted);
    assert.ok(
      problems.some((p) => p.startsWith("contracts/CHECKSUMS: untracked.schema.json: not recorded")),
      problems.join("\n"),
    );
  });
});

describe("changelog fragments and renderer", () => {
  it("validates fragment schema rules and rejects lane IDs, unknown fields, and bad enums", () => {
    assert.deepEqual(
      validateFragment(
        {
          kind: "breaking",
          consumers: ["waylode", "cli"],
          summary: "Budget ledger schema version bumped to 3.",
          migration_steps: ["Upgrade all hosts sharing the ledger together."],
        },
        "ok.json",
      ),
      [],
    );

    const badKind = validateFragment({ kind: "deprecated", consumers: ["cli"], summary: "x" }, "bad-kind.json");
    assert.ok(badKind.some((e) => e.includes("kind must be one of")), badKind.join("\n"));

    const badConsumer = validateFragment({ kind: "fixed", consumers: ["unknown"], summary: "x" }, "bad-consumer.json");
    assert.ok(badConsumer.some((e) => e.includes("consumer")), badConsumer.join("\n"));

    const dupConsumer = validateFragment({ kind: "fixed", consumers: ["cli", "cli"], summary: "x" }, "dup.json");
    assert.ok(dupConsumer.some((e) => e.includes("duplicate consumer")), dupConsumer.join("\n"));

    const unknownField = validateFragment(
      { kind: "fixed", consumers: ["cli"], summary: "x", extra: true },
      "extra.json",
    );
    assert.ok(unknownField.some((e) => e.includes("unknown property")), unknownField.join("\n"));

    const laneId = validateFragment(
      { kind: "fixed", consumers: ["cli"], summary: "b31-llmops: internal lane leak" },
      "lane.json",
    );
    assert.ok(laneId.some((e) => e.includes("internal lane identifier")), laneId.join("\n"));
  });

  it("renders CHANGELOG.md and docs/releases/vX.Y.Z.md deterministically without duplicate headings", () => {
    const baseChangelog = `# Changelog\n\n---\n\n## [Unreleased]\n\n### Fixed\n\n- old manual line\n\n---\n\n## [0.1.0] — 2026-10-17\n\n### Added\n\n- frozen archive\n`;
    const fragments = [
      {
        file: "002-fixed.json",
        kind: /** @type {const} */ ("fixed"),
        consumers: ["cli"],
        summary: "Fixed a crash.",
      },
      {
        file: "001-breaking.json",
        kind: /** @type {const} */ ("breaking"),
        consumers: ["waylode", "cli"],
        summary: "Bumped ledger schema to 3.",
        migration_steps: ["Back up v2 ledger before upgrading."],
      },
      {
        file: "003-migration.json",
        kind: /** @type {const} */ ("migration"),
        consumers: ["serve"],
        summary: "Workbench schema 17 is one-way.",
      },
    ];

    const first = renderChangelog(baseChangelog, fragments);
    const second = renderChangelog(first, fragments);
    assert.equal(first, second, "rendering must be idempotent");
    assert.match(first, /### Breaking Changes/);
    assert.match(first, /### Migration/);
    assert.match(first, /### Fixed/);
    assert.match(first, /## \[0\.1\.0\] — 2026-10-17[\s\S]*frozen archive/);
    assert.equal((first.match(/^### Fixed$/gm) ?? []).length, 1);

    const notes = renderReleaseNotes("v0.2.0", fragments, { date: "2026-12-14" });
    assert.match(notes, /^<!-- generated by scripts\/render-changelog\.mjs -->/);
    assert.match(notes, /^# MANVI v0\.2\.0$/m);
    assert.match(notes, /^## Breaking Changes$/m);
    assert.match(notes, /^### waylode$/m);
    assert.match(notes, /^### cli$/m);
    assert.match(notes, /^## Migration$/m);
    assert.match(notes, /Back up v2 ledger before upgrading\./);
    assert.match(notes, /^## Fixed$/m);
  });

  it("enforces parity on CHANGELOG.md, docs/releases/vX.Y.Z.md, and detects missing release sections", () => {
    assert.deepEqual(changelogProblems(REPO_ROOT), []);

    const root = mkdtempSync(path.join(tmpdir(), "manvi-changelog-"));
    tempDirs.push(root);
    mkdirSync(path.join(root, "changelog.d"), { recursive: true });
    mkdirSync(path.join(root, "docs", "releases"), { recursive: true });
    writeFileSync(
      path.join(root, "changelog.d", "001-fix.json"),
      JSON.stringify({ kind: "fixed", consumers: ["cli"], summary: "Fixed issue." }),
    );
    const { fragments, errors } = loadFragments(root);
    assert.deepEqual(errors, []);

    const base = `# Changelog\n\n---\n\n## [Unreleased]\n\n---\n\n## [0.0.5] — 2026-09-14\n\n- ok\n`;
    const rendered = renderChangelog(base, fragments);
    writeFileSync(path.join(root, "CHANGELOG.md"), rendered);
    writeFileSync(path.join(root, "docs", "releases", "v0.0.5.md"), "# MANVI v0.0.5\n");
    assert.deepEqual(changelogProblems(root), []);

    // Missing CHANGELOG section for docs/releases/v0.0.4.md fails.
    writeFileSync(path.join(root, "docs", "releases", "v0.0.4.md"), "# MANVI v0.0.4\n");
    const missingRelease = changelogProblems(root);
    assert.ok(missingRelease.some((e) => e.includes("missing release section [0.0.4]")), missingRelease.join("\n"));
    rmSync(path.join(root, "docs", "releases", "v0.0.4.md"));

    // Manual drift in CHANGELOG.md [Unreleased] fails parity check.
    writeFileSync(path.join(root, "CHANGELOG.md"), rendered.replace("Fixed issue.", "Manually edited."));
    const drifted = changelogProblems(root);
    assert.ok(drifted.some((e) => e.includes("does not match rendered changelog.d/")), drifted.join("\n"));

    // Release notes parity check passes when rendered and fails on drift.
    const releaseNotes = renderReleaseNotes("v0.2.0", fragments, { date: "2026-12-14" });
    writeFileSync(path.join(root, "docs", "releases", "v0.2.0.md"), releaseNotes);
    assert.deepEqual(releaseNotesParityProblems(root, "v0.2.0", fragments, { date: "2026-12-14" }), []);
    writeFileSync(path.join(root, "docs", "releases", "v0.2.0.md"), `${releaseNotes}extra\n`);
    const notesDrift = releaseNotesParityProblems(root, "v0.2.0", fragments, { date: "2026-12-14" });
    assert.ok(notesDrift.some((e) => e.includes("does not match rendered changelog.d/")), notesDrift.join("\n"));
  });

  it("gates changes to contracts/upgrade-surface.json and serve.ops.schema.json on a breaking or migration fragment in changed files", () => {
    const fixedOnly = [{ file: "001.json", kind: /** @type {const} */ ("fixed"), consumers: ["cli"], summary: "fix" }];
    const withBreaking = [
      ...fixedOnly,
      { file: "002.json", kind: /** @type {const} */ ("breaking"), consumers: ["cli"], summary: "bump" },
    ];
    const withMigration = [
      ...fixedOnly,
      { file: "003.json", kind: /** @type {const} */ ("migration"), consumers: ["serve"], summary: "migrate" },
    ];

    // No contract files changed -> passes even with only fixed fragments.
    assert.deepEqual(contractDiffProblems(REPO_ROOT, { changedFiles: ["manvi/cmd/manvi/main.go"], fragments: fixedOnly }), []);

    // upgrade-surface.json changed without breaking/migration -> fails.
    const upgradeFail = contractDiffProblems(REPO_ROOT, {
      changedFiles: ["contracts/upgrade-surface.json"],
      fragments: fixedOnly,
    });
    assert.equal(upgradeFail.length, 1);
    assert.match(upgradeFail[0], /contracts\/upgrade-surface\.json/);

    // serve.ops.schema.json changed without breaking/migration -> fails.
    const serveFail = contractDiffProblems(REPO_ROOT, {
      changedFiles: ["contracts/serve.ops.schema.json"],
      fragments: fixedOnly,
    });
    assert.equal(serveFail.length, 1);
    assert.match(serveFail[0], /contracts\/serve\.ops\.schema\.json/);

    // Pre-existing unedited breaking/migration fragments in changelog.d/ do NOT satisfy the gate.
    const preexistingBreakingFail = contractDiffProblems(REPO_ROOT, {
      changedFiles: ["contracts/upgrade-surface.json"],
      fragments: withBreaking,
    });
    assert.equal(preexistingBreakingFail.length, 1);
    assert.match(preexistingBreakingFail[0], /contracts\/upgrade-surface\.json/);

    const preexistingMigrationFail = contractDiffProblems(REPO_ROOT, {
      changedFiles: ["contracts/serve.ops.schema.json"],
      fragments: withMigration,
    });
    assert.equal(preexistingMigrationFail.length, 1);
    assert.match(preexistingMigrationFail[0], /contracts\/serve\.ops\.schema\.json/);

    // A non-upgrade (fixed) fragment in changedFiles does NOT satisfy the gate even with a pre-existing breaking fragment.
    const nonUpgradeChangedFail = contractDiffProblems(REPO_ROOT, {
      changedFiles: ["contracts/upgrade-surface.json", "changelog.d/001.json"],
      fragments: withBreaking,
    });
    assert.equal(nonUpgradeChangedFail.length, 1);
    assert.match(nonUpgradeChangedFail[0], /contracts\/upgrade-surface\.json/);

    // A deleted breaking fragment (present in changedFiles, absent from loaded fragments) does NOT satisfy the gate.
    const deletedFragmentFail = contractDiffProblems(REPO_ROOT, {
      changedFiles: ["contracts/upgrade-surface.json", "changelog.d/999-deleted.json"],
      fragments: fixedOnly,
    });
    assert.equal(deletedFragmentFail.length, 1);
    assert.match(deletedFragmentFail[0], /contracts\/upgrade-surface\.json/);

    // Passes when a breaking or migration fragment is in changedFiles.
    assert.deepEqual(
      contractDiffProblems(REPO_ROOT, {
        changedFiles: ["contracts/upgrade-surface.json", "changelog.d/002.json"],
        fragments: withBreaking,
      }),
      [],
    );
    assert.deepEqual(
      contractDiffProblems(REPO_ROOT, {
        changedFiles: ["contracts/serve.ops.schema.json", "changelog.d/003.json"],
        fragments: withMigration,
      }),
      [],
    );

    // Normalizes Windows path separators when matching changedFiles against changelog.d/<file>.
    assert.deepEqual(
      contractDiffProblems(REPO_ROOT, {
        changedFiles: ["contracts\\upgrade-surface.json", "changelog.d\\002.json"],
        fragments: withBreaking,
      }),
      [],
    );
  });

  it("fails closed on unresolved baseRef and respects local/diffed git history", () => {
    const repo = mkdtempSync(path.join(tmpdir(), "manvi-contract-diff-"));
    tempDirs.push(repo);
    const git = (/** @type {string[]} */ args) =>
      execFileSync("git", ["-C", repo, ...args], {
        encoding: "utf8",
        stdio: ["ignore", "pipe", "pipe"],
        env: {
          ...process.env,
          GIT_AUTHOR_NAME: "Test",
          GIT_AUTHOR_EMAIL: "test@example.com",
          GIT_COMMITTER_NAME: "Test",
          GIT_COMMITTER_EMAIL: "test@example.com",
        },
      });

    git(["init", "-b", "main"]);
    mkdirSync(path.join(repo, "contracts"), { recursive: true });
    mkdirSync(path.join(repo, "changelog.d"), { recursive: true });
    writeFileSync(path.join(repo, "contracts", "upgrade-surface.json"), '{"version":1}\n');
    writeFileSync(
      path.join(repo, "changelog.d", "001-existing-breaking.json"),
      JSON.stringify({ kind: "breaking", consumers: ["cli"], summary: "Pre-existing breaking change." }, null, 2) + "\n",
    );
    git(["add", "."]);
    git(["commit", "-m", "base"]);

    // Unresolved baseRef must fail closed instead of returning [].
    const unresolved = contractDiffProblems(repo, { baseRef: "does-not-exist" });
    assert.equal(unresolved.length, 1);
    assert.match(unresolved[0], /cannot diff against base ref/);
    assert.match(unresolved[0], /does-not-exist/);

    // Empty baseRef with GITHUB_BASE_REF unset checks working tree without failing on missing base ref.
    const prevBaseRef = process.env.GITHUB_BASE_REF;
    delete process.env.GITHUB_BASE_REF;
    try {
      assert.deepEqual(contractDiffProblems(repo), []);

      // Uncommitted contract edit without a changed fragment fails even with pre-existing breaking fragment.
      writeFileSync(path.join(repo, "contracts", "upgrade-surface.json"), '{"version":2}\n');
      const dirtyFail = contractDiffProblems(repo);
      assert.equal(dirtyFail.length, 1);
      assert.match(dirtyFail[0], /contracts\/upgrade-surface\.json/);
    } finally {
      if (prevBaseRef === undefined) delete process.env.GITHUB_BASE_REF;
      else process.env.GITHUB_BASE_REF = prevBaseRef;
    }

    // Commit contract edit on a feature branch without adding a new fragment -> fails against baseRef main.
    git(["checkout", "-b", "feature"]);
    git(["add", "contracts/upgrade-surface.json"]);
    git(["commit", "-m", "update contract without fragment"]);
    const branchFail = contractDiffProblems(repo, { baseRef: "main" });
    assert.equal(branchFail.length, 1);
    assert.match(branchFail[0], /contracts\/upgrade-surface\.json/);

    // Adding a migration fragment in the same branch satisfies the gate against baseRef main.
    writeFileSync(
      path.join(repo, "changelog.d", "002-migration.json"),
      JSON.stringify({ kind: "migration", consumers: ["serve"], summary: "Migrate upgrade surface." }, null, 2) + "\n",
    );
    git(["add", "changelog.d/002-migration.json"]);
    git(["commit", "-m", "add migration fragment"]);
    assert.deepEqual(contractDiffProblems(repo, { baseRef: "main" }), []);
  });
});

describe("action.yml devcouncil-version default", () => {
  it("matches DevCouncil published_tag in protocols/release-train/v1.json on this repository", () => {
    assert.deepEqual(actionTagProblems(REPO_ROOT), []);
  });

  it("fails when action.yml diverges from published_tag in protocols/release-train/v1.json", () => {
    const dir = mkdtempSync(path.join(tmpdir(), "manvi-action-tag-"));
    tempDirs.push(dir);
    mkdirSync(path.join(dir, "protocols", "release-train"), { recursive: true });
    writeFileSync(
      path.join(dir, "protocols", "release-train", "v1.json"),
      JSON.stringify({ repositories: { DevCouncil: { published_tag: "v0.2.3", target_tag: "v0.2.5" } } }, null, 2) + "\n",
    );
    writeFileSync(
      path.join(dir, "action.yml"),
      'inputs:\n  devcouncil-version:\n    description: "Pinned DevCouncil release tag"\n    required: false\n    default: "v0.2.5"\n',
    );
    const problems = actionTagProblems(dir);
    assert.equal(problems.length, 1, problems.join("\n"));
    assert.match(problems[0], /v0\.2\.5.*v0\.2\.3/);

    writeFileSync(
      path.join(dir, "action.yml"),
      'inputs:\n  devcouncil-version:\n    description: "Pinned DevCouncil release tag"\n    required: false\n    default: "v0.2.3"\n',
    );
    assert.deepEqual(actionTagProblems(dir), []);
  });
});
