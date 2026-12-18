#!/usr/bin/env node
/**
 * Sync Manvi's DevCouncil pins from a published DevCouncil release's
 * `release-compat.json` manifest.
 *
 * Updates:
 *   - scripts/module-pins.txt (DevCouncil commit SHA)
 *   - scripts/install.sh (DEVCOUNCIL_RELEASE_TAG and the expected dc_store,
 *     workbench and devmap schema numbers)
 *
 * Usage:
 *   node scripts/sync-devcouncil-pin.mjs --tag v0.3.0 [--dry-run]
 *   node scripts/sync-devcouncil-pin.mjs --manifest /path/to/release-compat.json [--root DIR] [--dry-run]
 */
import { createHash } from "node:crypto";
import { existsSync, readFileSync, writeFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const DEFAULT_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const DEVCOUNCIL_REPO = "https://github.com/bharathvbcr/DevCouncil";
const TAG_RE = /^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-[0-9A-Za-z.-]+)?$/;
const STABLE_TAG_RE = /^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/;
const SHA40_RE = /^[0-9a-f]{40}$/;
const SHA64_RE = /^[0-9a-f]{64}$/;
export const REQUIRED_ANALYSIS_BINARIES = Object.freeze([
  "devmap",
  "dcstore",
  "dcverify",
  "dcgrep",
  "dcredact",
]);
export const REQUIRED_COMPANION_BINARIES = Object.freeze([
  "dcstore",
  "dcverify",
  "dcgrep",
  "dcredact",
]);

/**
 * Validate release-compat.json structure and archive/installer digests.
 * @param {any} manifest
 * @param {string} [expectedTag]
 */
export function validateCompatManifest(manifest, expectedTag) {
  if (!manifest || typeof manifest !== "object") {
    throw new Error("release-compat.json must be a JSON object");
  }
  if (manifest.schema_version !== 1) {
    throw new Error(`unsupported release-compat.json schema_version: ${manifest.schema_version}`);
  }
  if (typeof manifest.tag !== "string" || !TAG_RE.test(manifest.tag)) {
    throw new Error(`invalid release tag in manifest: ${JSON.stringify(manifest.tag)}`);
  }
  if (expectedTag && manifest.tag !== expectedTag) {
    throw new Error(`manifest tag ${manifest.tag} does not match requested tag ${expectedTag}`);
  }
  if (typeof manifest.commit !== "string" || !SHA40_RE.test(manifest.commit)) {
    throw new Error(`invalid 40-char commit SHA in manifest: ${JSON.stringify(manifest.commit)}`);
  }
  if (
    !manifest.schemas?.dc_store ||
    typeof manifest.schemas.dc_store.schema_version !== "number" ||
    typeof manifest.schemas.dc_store.workbench_schema !== "number"
  ) {
    throw new Error("manifest is missing schemas.dc_store version numbers");
  }
  if (
    !manifest.schemas.devmap_store ||
    !Number.isInteger(manifest.schemas.devmap_store.current_schema_version)
  ) {
    throw new Error("manifest is missing schemas.devmap_store.current_schema_version");
  }
  if (manifest.schemas.research_ledger !== undefined) {
    const rl = manifest.schemas.research_ledger;
    if (!rl || typeof rl !== "object" || !Number.isInteger(rl.schema_version) || rl.schema_version < 1) {
      throw new Error("manifest schemas.research_ledger.schema_version must be a positive integer");
    }
    if (rl.sha256 !== undefined && (typeof rl.sha256 !== "string" || !SHA64_RE.test(rl.sha256))) {
      throw new Error(`malformed schemas.research_ledger.sha256 in manifest: ${JSON.stringify(rl.sha256)}`);
    }
  }
  if (!Array.isArray(manifest.analysis_binaries)) {
    throw new Error("manifest is missing analysis_binaries array");
  }
  for (const bin of REQUIRED_ANALYSIS_BINARIES) {
    if (!manifest.analysis_binaries.includes(bin)) {
      throw new Error(`manifest analysis_binaries is missing required binary: ${bin}`);
    }
  }
  if (!Array.isArray(manifest.companion_binaries)) {
    throw new Error("manifest is missing companion_binaries array");
  }
  for (const bin of REQUIRED_COMPANION_BINARIES) {
    if (!manifest.companion_binaries.includes(bin)) {
      throw new Error(`manifest companion_binaries is missing required binary: ${bin}`);
    }
  }
  const isStableRelease = STABLE_TAG_RE.test(manifest.tag);
  if (!Array.isArray(manifest.installers)) {
    throw new Error("manifest is missing installers array");
  }
  if (isStableRelease && !manifest.installers.some((i) => i?.name === "devmap-cli-installer.sh")) {
    throw new Error("manifest does not list devmap-cli-installer.sh");
  }
  for (const inst of manifest.installers) {
    if (!inst || typeof inst.name !== "string" || !SHA64_RE.test(inst.sha256)) {
      throw new Error(`malformed installer entry in manifest: ${JSON.stringify(inst)}`);
    }
  }
  if (!Array.isArray(manifest.archives) || (isStableRelease && manifest.archives.length === 0)) {
    throw new Error("manifest lists no archives");
  }
  for (const arch of manifest.archives) {
    if (!arch || typeof arch.name !== "string" || !SHA64_RE.test(arch.sha256)) {
      throw new Error(`malformed archive entry in manifest: ${JSON.stringify(arch)}`);
    }
  }
}

/**
 * Verify that Manvi's contracts/research-ledger.schema.json matches the digest
 * declared in a DevCouncil release-compat manifest and/or a sibling DevCouncil
 * checkout's protocols/research-ledger/v1.schema.json.
 * @param {object} opts
 * @param {string} [opts.root]
 * @param {any} [opts.manifest]
 * @param {string} [opts.devcouncilRoot]
 */
export function verifyResearchLedgerSchemaParity({
  root = DEFAULT_ROOT,
  manifest = undefined,
  devcouncilRoot = undefined,
} = {}) {
  const localRel = "contracts/research-ledger.schema.json";
  const localPath = path.join(root, localRel);
  if (!existsSync(localPath)) {
    throw new Error(`missing ${localRel}; cannot verify research ledger schema parity`);
  }
  const localBytes = readFileSync(localPath);
  const localSha = createHash("sha256").update(localBytes).digest("hex");

  const expectedSha = manifest?.schemas?.research_ledger?.sha256;
  if (expectedSha && localSha !== expectedSha) {
    throw new Error(
      `${localRel} sha256 ${localSha} differs from DevCouncil release-compat manifest sha256 ${expectedSha}`,
    );
  }
  if (devcouncilRoot) {
    const mirrorRel = "protocols/research-ledger/v1.schema.json";
    const mirrorPath = path.join(devcouncilRoot, mirrorRel);
    if (!existsSync(mirrorPath)) {
      throw new Error(`missing ${mirrorRel} in ${devcouncilRoot}`);
    }
    const mirrorBytes = readFileSync(mirrorPath);
    if (!localBytes.equals(mirrorBytes)) {
      throw new Error(`${localRel} differs from DevCouncil ${mirrorRel}`);
    }
  }
  return { localSha };
}

/**
 * Apply DevCouncil pin updates to Manvi's scripts/module-pins.txt and scripts/install.sh.
 * @param {object} opts
 * @param {string} opts.root
 * @param {any} opts.manifest
 * @param {boolean} [opts.dryRun]
 */
export function applyPinSync({ root = DEFAULT_ROOT, manifest, dryRun = false }) {
  validateCompatManifest(manifest);
  if (manifest.schemas?.research_ledger?.sha256) {
    verifyResearchLedgerSchemaParity({ root, manifest });
  }
  const updated = [];

  // 1. scripts/module-pins.txt
  const pinsRel = "scripts/module-pins.txt";
  const pinsPath = path.join(root, pinsRel);
  const pinsText = readFileSync(pinsPath, "utf8");
  const pinLineRe = /^(DevCouncil\thttps:\/\/github\.com\/bharathvbcr\/DevCouncil\.git\t)([0-9a-f]{40})$/m;
  if (!pinLineRe.test(pinsText)) {
    throw new Error(`could not locate DevCouncil pin line in ${pinsRel}`);
  }
  const nextPinsText = pinsText.replace(pinLineRe, `$1${manifest.commit}`);
  if (nextPinsText !== pinsText) {
    if (!dryRun) writeFileSync(pinsPath, nextPinsText, "utf8");
    updated.push(pinsRel);
  }

  // 2. scripts/install.sh
  const installRel = "scripts/install.sh";
  const installPath = path.join(root, installRel);
  const installText = readFileSync(installPath, "utf8");
  const tagVarRe = /^(DEVCOUNCIL_RELEASE_TAG=")([^"]*)(")$/m;
  if (!tagVarRe.test(installText)) {
    throw new Error(`could not locate DEVCOUNCIL_RELEASE_TAG in ${installRel}`);
  }
  const dcStoreVarRe = /^(DEVCOUNCIL_EXPECTED_DC_STORE_SCHEMA=")([^"]*)(")$/m;
  if (!dcStoreVarRe.test(installText)) {
    throw new Error(`could not locate DEVCOUNCIL_EXPECTED_DC_STORE_SCHEMA in ${installRel}`);
  }
  const workbenchVarRe = /^(DEVCOUNCIL_EXPECTED_WORKBENCH_SCHEMA=")([^"]*)(")$/m;
  if (!workbenchVarRe.test(installText)) {
    throw new Error(`could not locate DEVCOUNCIL_EXPECTED_WORKBENCH_SCHEMA in ${installRel}`);
  }
  const devmapVarRe = /^(DEVCOUNCIL_EXPECTED_DEVMAP_SCHEMA=")([^"]*)(")$/m;
  if (!devmapVarRe.test(installText)) {
    throw new Error(`could not locate DEVCOUNCIL_EXPECTED_DEVMAP_SCHEMA in ${installRel}`);
  }
  let nextInstallText = installText.replace(tagVarRe, `$1${manifest.tag}$3`);
  nextInstallText = nextInstallText.replace(
    dcStoreVarRe,
    `$1${manifest.schemas.dc_store.schema_version}$3`,
  );
  nextInstallText = nextInstallText.replace(
    workbenchVarRe,
    `$1${manifest.schemas.dc_store.workbench_schema}$3`,
  );
  nextInstallText = nextInstallText.replace(
    devmapVarRe,
    `$1${manifest.schemas.devmap_store.current_schema_version}$3`,
  );
  if (nextInstallText !== installText) {
    if (!dryRun) writeFileSync(installPath, nextInstallText, "utf8");
    updated.push(installRel);
  }

  return {
    tag: manifest.tag,
    commit: manifest.commit,
    dcStoreSchema: manifest.schemas.dc_store,
    dryRun,
    updated,
  };
}

/**
 * Fetch release-compat.json for a specific DevCouncil tag over HTTPS (never releases/latest).
 * @param {string} tag
 */
export async function fetchCompatManifest(tag) {
  if (!TAG_RE.test(tag)) {
    throw new Error(`refusing invalid DevCouncil release tag: ${JSON.stringify(tag)}`);
  }
  const url = `${DEVCOUNCIL_REPO}/releases/download/${tag}/release-compat.json`;
  const res = await fetch(url, { redirect: "follow" });
  if (!res.ok) {
    throw new Error(`failed to fetch ${url}: HTTP ${res.status}`);
  }
  return await res.json();
}

function parseCliArgs(argv) {
  const opts = {
    root: DEFAULT_ROOT,
    tag: "",
    manifestPath: "",
    dryRun: false,
  };
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i];
    switch (arg) {
      case "--tag":
        opts.tag = argv[++i] ?? "";
        break;
      case "--manifest":
        opts.manifestPath = argv[++i] ?? "";
        break;
      case "--root":
        opts.root = path.resolve(argv[++i] ?? "");
        break;
      case "--dry-run":
        opts.dryRun = true;
        break;
      default:
        throw new Error(`unknown argument: ${arg}`);
    }
  }
  if (!opts.tag && !opts.manifestPath) {
    throw new Error("pass either --tag vX.Y.Z or --manifest /path/to/release-compat.json");
  }
  return opts;
}

async function main() {
  const opts = parseCliArgs(process.argv.slice(2));
  const manifest = opts.manifestPath
    ? JSON.parse(readFileSync(opts.manifestPath, "utf8"))
    : await fetchCompatManifest(opts.tag);
  if (opts.tag) {
    validateCompatManifest(manifest, opts.tag);
  }
  const summary = applyPinSync({
    root: opts.root,
    manifest,
    dryRun: opts.dryRun,
  });
  process.stdout.write(`${JSON.stringify(summary, null, 2)}\n`);
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  main().catch((err) => {
    process.stderr.write(`sync-devcouncil-pin: ${err.message}\n`);
    process.exit(1);
  });
}
