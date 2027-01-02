#!/usr/bin/env node
/**
 * Release gate for the manvi tag workflow.
 *
 * Notes ship from docs/releases/<tag>.md via --notes-file. A body stuffed
 * into an environment variable dies at GitHub's 48 KB cap after the matrix
 * has already built. The curated file also has to stay under 100000
 * characters, inside the 125000-character release-body limit.
 *
 * Sibling DevCouncil and gusset checkouts are still fetched at the commits in
 * scripts/module-pins.txt for the Rust crates/* symlinks, gusset-engine, and
 * contracts/ mirror checks, while manvi/go.mod must pin the same commits as
 * versioned Go modules (no relative replace directives).
 *
 * Sibling DevCouncil and gusset checkouts must be exactly at their pins. A
 * mismatch fails by default; --allow-unpinned (or MANVI_ALLOW_UNPINNED_MODULES=1)
 * turns it into a NOT COVERED line for a developer machine, and is ignored in
 * CI, under --require-pins and for a --tag run.
 *
 * Exit codes: 0 holds · 1 a check failed · 2 the check could not run.
 */
import { createHash } from "node:crypto";
import { execFileSync } from "node:child_process";
import {
  closeSync,
  existsSync,
  openSync,
  readdirSync,
  readFileSync,
  readSync,
  statSync,
  writeFileSync,
} from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import {
  GENERATED_RELEASE_MARKER,
  loadFragments,
  renderChangelog,
  renderReleaseNotes,
} from "./render-changelog.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

export const NOTES_LIMIT = 100_000;

export const BINARIES = Object.freeze(["manvi", "manvi-desktop", "anthropic-account"]);

export const LINUX_ONLY_BINARIES = Object.freeze(["manvi-proxy-bridge"]);

export const TARGETS = Object.freeze([
  "darwin-amd64",
  "darwin-arm64",
  "linux-amd64",
  "linux-arm64",
  "windows-amd64",
]);

export const LINUX_TARGETS = Object.freeze([
  "linux-amd64",
  "linux-arm64",
]);

const ZIP_LOCAL = Buffer.from([0x50, 0x4b, 0x03, 0x04]);

/**
 * @param {string} tag
 * @returns {{ ok: true, tag: string, submoduleTag: string, version: string } | { ok: false, reason: string }}
 */
export function parseTag(tag) {
  const match = /^(?:manvi\/)?v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/.exec(tag);
  if (!match) {
    return {
      ok: false,
      reason: `tag ${JSON.stringify(tag)} must be v<major>.<minor>.<patch> or manvi/v<major>.<minor>.<patch> with no suffix`,
    };
  }
  const version = `${match[1]}.${match[2]}.${match[3]}`;
  const rootTag = `v${version}`;
  return { ok: true, tag: rootTag, submoduleTag: `manvi/${rootTag}`, version };
}

/**
 * The published name of one target's binary. A darwin binary that was not
 * signed and notarized says so in its name (workflow_dispatch with
 * allow_unsigned only; a tag push refuses to build it). Windows carries .exe.
 *
 * @param {string} tag
 * @param {string} target
 * @param {{ unsigned?: boolean, name?: string }} [opts]
 * @returns {string}
 */
export function binaryName(tag, target, opts = {}) {
  const os = target.split("-")[0];
  const prefix = opts.name ?? "manvi";
  let name = `${prefix}-${tag}-${target}`;
  if (opts.unsigned && os === "darwin") name += "-UNSIGNED";
  if (os === "windows") name += ".exe";
  return name;
}

/**
 * @param {string} binary
 * @returns {string}
 */
export function sbomName(binary) {
  return `${binary}.sbom.cdx.json`;
}

/**
 * @param {string} tag
 * @param {{ unsigned?: boolean }} [opts]
 * @returns {string[]}
 */
export function expectedBinaries(tag, opts = {}) {
  return [
    ...BINARIES.flatMap((name) => TARGETS.map((target) => binaryName(tag, target, { ...opts, name }))),
    ...LINUX_ONLY_BINARIES.flatMap((name) => LINUX_TARGETS.map((target) => binaryName(tag, target, { ...opts, name }))),
  ];
}

/**
 * @param {string} tag
 * @param {{ unsigned?: boolean }} [opts]
 * @returns {string[]}
 */
export function expectedSboms(tag, opts = {}) {
  return expectedBinaries(tag, opts).map(sbomName);
}

/**
 * Contract artifacts packed into dist/ before scripts/release-publish.sh runs:
 * the versioned `@bharathvbcr/manvi-contracts` tarball and the raw serve schema.
 *
 * @param {string} tag
 * @returns {string[]}
 */
export function expectedContractAssets(tag) {
  const parsed = parseTag(tag);
  if (!parsed.ok) {
    throw new Error(parsed.reason);
  }
  return [`manvi-contracts-${parsed.version}.tgz`, "serve.ops.schema.json"];
}

/**
 * @param {string} file
 * @returns {string}
 */
function sha256File(file) {
  return createHash("sha256").update(readFileSync(file)).digest("hex");
}

/**
 * Both the root release tag (vX.Y.Z) and the Go submodule tag (manvi/vX.Y.Z)
 * have to name this commit. CI checks out the tag, so at that commit the notes
 * are internally consistent and the discrepancy is invisible. Measured on the
 * sibling DevCouncil release: v0.2.2 named a commit whose notes were 277 lines
 * against 653 at HEAD.
 *
 * @param {{
 *   tag: string,
 *   tagSha: string | null,
 *   headSha: string,
 *   submoduleTag?: string,
 *   submoduleTagSha?: string | null,
 * }} input
 * @returns {{ ok: true } | { ok: false, reason: string }}
 */
export function tagNamesHead({ tag, tagSha, headSha, submoduleTag, submoduleTagSha }) {
  if (!tagSha) {
    return { ok: false, reason: `tag ${tag} does not exist; the release would not publish this commit` };
  }
  const short = (/** @type {string} */ sha) => sha.slice(0, 12);
  if (tagSha !== headSha) {
    return {
      ok: false,
      reason:
        `tag ${tag} names ${short(tagSha)} but HEAD is ${short(headSha)}; ` +
        `the release would publish docs/releases/${tag}.md as it was at ${short(tagSha)}`,
    };
  }
  if (submoduleTag !== undefined) {
    if (!submoduleTagSha) {
      return {
        ok: false,
        reason: `submodule tag ${submoduleTag} does not exist; tag ${submoduleTag} on the same commit as ${tag}`,
      };
    }
    if (submoduleTagSha !== tagSha) {
      return {
        ok: false,
        reason:
          `submodule tag ${submoduleTag} names ${short(submoduleTagSha)} but ${tag} names ${short(tagSha)}; ` +
          `both tags must point to the same commit`,
      };
    }
  }
  return { ok: true };
}

/**
 * @param {string} notes
 * @param {string} tag
 * @param {string} label
 * @returns {string[]}
 */
export function notesProblems(notes, tag, label) {
  /** @type {string[]} */
  const errors = [];
  if (!notes.trim()) {
    errors.push(`release notes are empty: ${label}`);
    return errors;
  }
  if (!notes.includes(tag)) {
    errors.push(`release notes do not mention ${tag}: ${label}`);
  }
  if (notes.length > NOTES_LIMIT) {
    errors.push(
      `release notes are ${notes.length} characters; the cap is ${NOTES_LIMIT} so the body stays inside GitHub's 125000-character limit: ${label}`,
    );
  }
  return errors;
}

/**
 * @param {string} dir
 * @param {string} tag
 * @param {{ unsigned?: boolean }} [opts]
 * @returns {string[]}
 */
export function assetProblems(dir, tag, opts = {}) {
  /** @type {string[]} */
  const errors = [];
  const expected = expectedBinaries(tag, opts);
  const sboms = expectedSboms(tag, opts);
  const contracts = expectedContractAssets(tag);
  if (!existsSync(dir)) {
    return [
      ...expected.map((name) => `missing binary: ${name}`),
      ...sboms.map((name) => `missing sbom: ${name}`),
      ...contracts.map((name) => `missing contract asset: ${name}`),
    ];
  }
  for (const name of expected) {
    const full = path.join(dir, name);
    if (!existsSync(full)) {
      errors.push(`missing binary: ${name}`);
      continue;
    }
    const info = statSync(full);
    if (!info.isFile()) {
      errors.push(`not a file: ${name}`);
      continue;
    }
    if (info.size === 0) {
      errors.push(`empty binary: ${name}`);
      continue;
    }
    const handle = openSync(full, "r");
    try {
      const magic = Buffer.alloc(4);
      const n = readSync(handle, magic, 0, 4, 0);
      if (n >= 4 && magic.subarray(0, 4).equals(ZIP_LOCAL)) {
        errors.push(`${name} is still a zip archive; download-artifact did not unpack it`);
      }
    } finally {
      closeSync(handle);
    }
  }
  expected.forEach((binary, i) => errors.push(...sbomProblems(dir, binary, sboms[i])));
  for (const name of contracts) {
    const full = path.join(dir, name);
    if (!existsSync(full)) {
      errors.push(`missing contract asset: ${name}`);
      continue;
    }
    const info = statSync(full);
    if (!info.isFile()) {
      errors.push(`not a file: ${name}`);
      continue;
    }
    if (info.size === 0) {
      errors.push(`empty contract asset: ${name}`);
      continue;
    }
    if (name.endsWith(".json")) {
      try {
        JSON.parse(readFileSync(full, "utf8"));
      } catch (err) {
        errors.push(`contract asset is not JSON: ${name}: ${err instanceof Error ? err.message : String(err)}`);
      }
    }
  }
  const allPrefixes = [...BINARIES, ...LINUX_ONLY_BINARIES];
  for (const entry of readdirSync(dir)) {
    if (
      allPrefixes.some((name) => entry.startsWith(`${name}-`)) &&
      !expected.includes(entry) &&
      !sboms.includes(entry) &&
      !contracts.includes(entry)
    ) {
      errors.push(`unexpected release file: ${entry}`);
    }
  }
  return errors;
}

/**
 * An SBOM is only evidence for the binary it names: it has to be CycloneDX
 * and carry the SHA-256 of the file next to it.
 *
 * @param {string} dir
 * @param {string} binary
 * @param {string} sbom
 * @returns {string[]}
 */
function sbomProblems(dir, binary, sbom) {
  const full = path.join(dir, sbom);
  if (!existsSync(full)) return [`missing sbom: ${sbom}`];
  if (!existsSync(path.join(dir, binary))) return [];
  let doc;
  try {
    doc = JSON.parse(readFileSync(full, "utf8"));
  } catch (err) {
    return [`sbom is not JSON: ${sbom}: ${err instanceof Error ? err.message : String(err)}`];
  }
  if (doc?.bomFormat !== "CycloneDX") return [`sbom is not CycloneDX: ${sbom}`];
  const hashes = doc?.metadata?.component?.hashes;
  const want = sha256File(path.join(dir, binary));
  const named = Array.isArray(hashes) && hashes.some((h) => h?.alg === "SHA-256" && h?.content === want);
  return named ? [] : [`sbom ${sbom} does not carry the SHA-256 of ${binary} (${want})`];
}

/**
 * shasum -a 256 format: hex, two spaces, basename. `shasum -c` reads it
 * from the asset directory.
 *
 * @param {string} dir
 * @param {string} tag
 * @param {{ unsigned?: boolean }} [opts]
 */
export function writeChecksums(dir, tag, opts = {}) {
  const lines = [
    ...expectedBinaries(tag, opts),
    ...expectedSboms(tag, opts),
    ...expectedContractAssets(tag),
  ].map((name) => `${sha256File(path.join(dir, name))}  ${name}`);
  const body = `${lines.join("\n")}\n`;
  writeFileSync(path.join(dir, "SHA256SUMS"), body);
  return body;
}

/**
 * @param {string} pins
 * @returns {{ name: string, url: string, sha: string }[]}
 */
export function parsePins(pins) {
  /** @type {{ name: string, url: string, sha: string }[]} */
  const rows = [];
  for (const raw of pins.split(/\r?\n/)) {
    const line = raw.trim();
    if (!line || line.startsWith("#")) continue;
    const parts = raw.split("\t");
    if (parts.length < 3) {
      throw new Error(`module pin line is missing columns: ${line}`);
    }
    const [name, url, sha] = parts;
    if (!/^[A-Za-z0-9._-]+$/.test(name)) throw new Error(`bad module name: ${name}`);
    if (!/^https:\/\/github\.com\/[A-Za-z0-9._-]+\/[A-Za-z0-9._-]+\.git$/.test(url)) {
      throw new Error(`bad module url: ${url}`);
    }
    if (!/^[0-9a-f]{40}$/.test(sha)) throw new Error(`bad module sha for ${name}: ${sha}`);
    rows.push({ name, url, sha });
  }
  if (rows.length === 0) throw new Error("module pin file listed nothing");
  return rows;
}

/**
 * @param {string} text
 * @returns {Record<string, string>}
 */
function parseToolVersions(text) {
  /** @type {Record<string, string>} */
  const out = {};
  for (const raw of text.split(/\r?\n/)) {
    const line = raw.trim();
    if (!line || line.startsWith("#")) continue;
    const eq = line.indexOf("=");
    if (eq > 0) out[line.slice(0, eq).trim()] = line.slice(eq + 1).trim();
  }
  return out;
}

/**
 * @param {{
 *   releaseYaml: string,
 *   verifyYaml: string,
 *   nightlyVerifyYaml?: string,
 *   rollbackYaml?: string,
 *   pinParityYaml?: string,
 *   scorecardYaml?: string,
 *   publishScript: string,
 *   buildScript: string,
 *   toolVersionsEnv?: string,
 * }} sources
 * @returns {string[]}
 */
export function workflowProblems(sources) {
  /** @type {string[]} */
  const errors = [];
  const {
    releaseYaml,
    verifyYaml,
    nightlyVerifyYaml,
    rollbackYaml,
    pinParityYaml,
    scorecardYaml,
    publishScript,
    buildScript,
    toolVersionsEnv,
  } = sources;
  if (!publishScript.includes("--notes-file") || !publishScript.includes("docs/releases/")) {
    errors.push("release publish does not read docs/releases/ via --notes-file");
  }
  for (const cmd of ["gh release view", "gh release edit", "gh release upload", "gh release create"]) {
    if (!publishScript.includes(cmd)) errors.push(`release publish is missing ${cmd}`);
  }
  if (publishScript.includes("GITHUB_ENV") || publishScript.includes("ANNOUNCEMENT_BODY")) {
    errors.push("release publish puts notes into an environment value; GitHub caps those at 48 KB");
  }
  if (/generate_release_notes:\s*true/.test(releaseYaml)) {
    errors.push("release.yml generates notes; the curated file would not be the release body");
  }
  if (!releaseYaml.includes("scripts/fetch-modules.sh")) {
    errors.push("release.yml does not fetch module replacements before the build");
  }
  if (!releaseYaml.includes("scripts/release-build.sh")) {
    errors.push("release.yml does not build through scripts/release-build.sh");
  }
  if (!releaseYaml.includes("scripts/release-publish.sh")) {
    errors.push("release.yml does not publish through scripts/release-publish.sh");
  }
  if (!releaseYaml.includes("cancel-in-progress: false")) {
    errors.push("release.yml cancels an in-progress publish");
  }
  const stripYamlComments = (/** @type {string} */ text) =>
    text.split("\n").filter((l) => !/^\s*#/.test(l)).join("\n");
  if (/^\s*cancel-in-progress:\s*true\b/m.test(stripYamlComments(verifyYaml))) {
    errors.push("verify.yml sets unconditional cancel-in-progress: true; restrict cancellation to pull_request runs");
  }
  if (pinParityYaml !== undefined && /^\s*cancel-in-progress:\s*true\b/m.test(stripYamlComments(pinParityYaml))) {
    errors.push("pin-parity.yml sets unconditional cancel-in-progress: true; restrict cancellation to pull_request runs");
  }
  if (scorecardYaml !== undefined) {
    const scorecardNoComments = stripYamlComments(scorecardYaml);
    if (
      /^\s*cancel-in-progress:\s*true\b/m.test(scorecardNoComments) ||
      !/^\s*cancel-in-progress:\s*false\b/m.test(scorecardNoComments)
    ) {
      errors.push("scorecard.yml sets cancel-in-progress: true or omits cancel-in-progress: false");
    }
  }
  if (!releaseYaml.includes("scripts/release-verify-gate.sh") || !/needs:\s*\[[^\]]*\bgate\b/.test(releaseYaml)) {
    errors.push("release.yml does not make publish depend on the verify gate (scripts/release-verify-gate.sh)");
  }
  if (!releaseYaml.includes("scripts/release-consumer-gate.sh") || !/needs:\s*\[[^\]]*\bconsumer-gate\b/.test(releaseYaml)) {
    errors.push("release.yml does not make publish depend on the consumer gate (scripts/release-consumer-gate.sh)");
  }
  if (!publishScript.includes("waylode_run") || !publishScript.includes("vani_run")) {
    errors.push("release publish does not record waylode_run and vani_run in PROVENANCE.json");
  }
  const checkouts = (releaseYaml.match(/uses:\s*actions\/checkout@/g) ?? []).length;
  const keptCredentials = (releaseYaml.match(/persist-credentials:\s*false/g) ?? []).length;
  if (checkouts === 0 || keptCredentials < checkouts) {
    errors.push("release.yml has a checkout that keeps its credentials; set persist-credentials: false on every one");
  }
  if ((releaseYaml.match(/scripts\/fetch-modules\.sh/g) ?? []).length < 2) {
    errors.push("release.yml does not fetch module replacements in both the build and the publish job");
  }
  const rustMatch = /^\s*RUST_TOOLCHAIN:\s*"?([^"\s#]+)"?/m.exec(releaseYaml);
  if (!rustMatch || !/^\d+\.\d+/.test(rustMatch[1]) || /(--default-toolchain|default|install)\s+stable\b/.test(releaseYaml)) {
    errors.push("release.yml does not pin the Rust toolchain to an exact version");
  }
  if (toolVersionsEnv !== undefined) {
    const tv = parseToolVersions(toolVersionsEnv);
    if (!tv.RUST_TOOLCHAIN) {
      errors.push("scripts/tool-versions.env is missing RUST_TOOLCHAIN");
    } else if (rustMatch && rustMatch[1] !== tv.RUST_TOOLCHAIN) {
      errors.push(`release.yml RUST_TOOLCHAIN (${rustMatch[1]}) does not match scripts/tool-versions.env (${tv.RUST_TOOLCHAIN})`);
    }
    const releaseNoComments = releaseYaml.split("\n").filter((l) => !/^\s*#/.test(l)).join("\n");
    const nodeVersions = [...releaseNoComments.matchAll(/node-version:\s*"?([^"\s#]+)"?/g)].map((m) => m[1]);
    if (!tv.NODE_VERSION) {
      errors.push("scripts/tool-versions.env is missing NODE_VERSION");
    } else if (nodeVersions.length === 0) {
      errors.push("release.yml does not pin node-version");
    } else {
      for (const nv of nodeVersions) {
        if (nv !== tv.NODE_VERSION) {
          errors.push(`release.yml node-version (${nv}) does not match scripts/tool-versions.env (${tv.NODE_VERSION})`);
        }
      }
    }
  }
  // A run script is its own line plus the lines indented deeper than it.
  const lines = releaseYaml.split("\n");
  for (let i = 0; i < lines.length; i += 1) {
    const match = /^([ \t]*)(?:- )?run:(.*)$/.exec(lines[i]);
    if (!match) continue;
    const indent = match[1].length;
    let body = match[2];
    for (let j = i + 1; j < lines.length; j += 1) {
      const next = lines[j];
      if (next.trim() !== "" && next.length - next.trimStart().length <= indent) break;
      body += `\n${next}`;
    }
    if (body.includes("${{")) {
      errors.push("release.yml interpolates an expression into a run script");
      break;
    }
  }
  if (/sh\.rustup\.rs/.test(releaseYaml) || /curl[^\n]*\|\s*(ba)?sh/.test(releaseYaml)) {
    errors.push("release.yml pipes a download into a shell (rustup.rs); use the runner's rustup and fail when it is missing");
  }
  if (!releaseYaml.includes("scripts/release-sign-macos.sh") || !releaseYaml.includes("scripts/release-sbom.sh")) {
    errors.push("release.yml does not sign (scripts/release-sign-macos.sh) and write an SBOM (scripts/release-sbom.sh) for each artifact");
  }
  const releaseClean = releaseYaml.split("\n").filter((l) => !/^\s*#/.test(l)).join("\n");
  const jobsIdx = releaseClean.indexOf("\njobs:");
  const topSection = jobsIdx >= 0 ? releaseClean.slice(0, jobsIdx) : releaseClean;
  if (/^\s*id-token:\s*write\b/m.test(topSection)) {
    errors.push("release.yml grants id-token: write at the top level; scope it strictly to the publish job");
  }
  const publishIdx = releaseClean.search(/^  publish:\s*$/m);
  const publishSection = publishIdx >= 0 ? releaseClean.slice(publishIdx) : "";
  if (!/^\s*id-token:\s*write\b/m.test(publishSection)) {
    errors.push("release.yml publish job does not grant id-token: write for keyless Cosign signing");
  }
  if (!/uses:\s*sigstore\/cosign-installer@[0-9a-f]{40}\b/.test(publishSection)) {
    errors.push("release.yml publish job does not install Cosign with a SHA-pinned sigstore/cosign-installer action");
  }
  if (
    !publishScript.includes("cosign sign-blob --yes --bundle dist/SHA256SUMS.bundle dist/SHA256SUMS") ||
    !publishScript.includes("cosign sign-blob --yes --bundle dist/PROVENANCE.json.bundle dist/PROVENANCE.json")
  ) {
    errors.push("release publish does not sign dist/SHA256SUMS and dist/PROVENANCE.json with cosign sign-blob --yes --bundle");
  }
  if (/^\s*-\s*["']?manvi\/v/m.test(releaseYaml)) {
    errors.push("release.yml triggers on manvi/v* tags; only root v* tags may trigger releases to avoid duplicate builds");
  }
  if (!releaseYaml.includes("scripts/release-notify-consumers.sh")) {
    errors.push("release.yml does not dispatch downstream consumer notifications (scripts/release-notify-consumers.sh)");
  }
  const dispatchWorkflows = [
    ["release.yml", releaseYaml],
    ...(nightlyVerifyYaml !== undefined ? [["nightly-verify.yml", nightlyVerifyYaml]] : []),
    ...(rollbackYaml !== undefined ? [["rollback-release.yml", rollbackYaml]] : []),
  ];
  for (const [name, yaml] of dispatchWorkflows) {
    if (yaml.includes("secrets.MANVI_CONSUMER_DISPATCH_TOKEN")) {
      errors.push(`${name} references deprecated secrets.MANVI_CONSUMER_DISPATCH_TOKEN; use secrets.CONSUMER_DISPATCH_TOKEN`);
    }
    if (!yaml.includes("secrets.CONSUMER_DISPATCH_TOKEN")) {
      errors.push(`${name} does not use secrets.CONSUMER_DISPATCH_TOKEN for consumer dispatch`);
    }
  }
  if (verifyYaml.includes("secrets.MANVI_CONSUMER_DISPATCH_TOKEN")) {
    errors.push("verify.yml references deprecated secrets.MANVI_CONSUMER_DISPATCH_TOKEN; use secrets.CONSUMER_DISPATCH_TOKEN");
  }
  if (nightlyVerifyYaml !== undefined) {
    const nightlyCheckouts = (nightlyVerifyYaml.match(/uses:\s*actions\/checkout@/g) ?? []).length;
    const nightlyKeptCredentials = (nightlyVerifyYaml.match(/persist-credentials:\s*false/g) ?? []).length;
    if (nightlyCheckouts === 0 || nightlyKeptCredentials < nightlyCheckouts) {
      errors.push("nightly-verify.yml has a checkout that keeps its credentials; set persist-credentials: false on every one");
    }
    const nightlyVerifyParts = nightlyVerifyYaml.split("./verify.sh");
    if (nightlyVerifyParts.length < 2) {
      errors.push("nightly-verify.yml does not run verify.sh");
    } else if (!nightlyVerifyParts.slice(0, -1).every((part) => part.includes("scripts/fetch-modules.sh"))) {
      errors.push("nightly-verify.yml runs verify.sh without fetching module replacements first");
    }
  }
  if (!/release\/v\*/.test(verifyYaml)) {
    errors.push("verify.yml does not run on release/v* branches");
  }
  const verifyParts = verifyYaml.split("./verify.sh");
  if (verifyParts.length < 2) {
    errors.push("verify.yml does not run verify.sh");
  } else if (!verifyParts.slice(0, -1).every((part) => part.includes("scripts/fetch-modules.sh"))) {
    errors.push("verify.yml runs verify.sh without fetching module replacements first");
  }
  if (!buildScript.includes("stampedVersion")) {
    errors.push("release build does not stamp main.stampedVersion");
  }
  if (!buildScript.includes("manvi-desktop")) {
    errors.push("release build does not build manvi-desktop");
  }
  if (!buildScript.includes("anthropic-account")) {
    errors.push("release build does not build anthropic-account");
  }
  if (!buildScript.includes("manvi-proxy-bridge")) {
    errors.push("release build does not build manvi-proxy-bridge");
  }
  return errors;
}

/**
 * @param {string} root
 * @returns {string[]}
 */
export function notesFileProblems(root) {
  /** @type {string[]} */
  const errors = [];
  const dir = path.join(root, "docs", "releases");
  if (!existsSync(dir)) {
    return ["missing docs/releases"];
  }
  const files = readdirSync(dir).filter((name) => /^v\d+\.\d+\.\d+\.md$/.test(name)).sort();
  if (files.length === 0) errors.push("docs/releases has no vX.Y.Z notes");
  for (const name of files) {
    const tag = name.replace(/\.md$/, "");
    const parsed = parseTag(tag);
    if (!parsed.ok) {
      errors.push(parsed.reason);
      continue;
    }
    const full = path.join(dir, name);
    errors.push(...notesProblems(readFileSync(full, "utf8"), tag, full));
  }
  return errors;
}

/**
 * Where a sibling checkout stands against its pin, in words an operator can
 * act on: its HEAD, the pin, how many commits apart, and whether the working
 * tree carries edits the pin does not. Returns null when it is exactly the pin.
 *
 * @param {string} dest
 * @param {{ name: string, sha: string }} row
 * @returns {string | null}
 */
function siblingDrift(dest, row) {
  const git = (/** @type {string[]} */ ...args) => execFileSync("git", ["-C", dest, ...args], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] }).trim();
  const have = git("rev-parse", "HEAD");
  let dirty = false;
  try {
    dirty = git("status", "--porcelain").length > 0;
  } catch {
    dirty = true;
  }
  if (have === row.sha && !dirty) return null;
  let distance = "unknown";
  try {
    const ahead = git("rev-list", "--count", `${row.sha}..${have}`);
    const behind = git("rev-list", "--count", `${have}..${row.sha}`);
    distance = `${ahead} ahead, ${behind} behind`;
  } catch {
    distance = "the pin is not in this checkout";
  }
  const state = have === row.sha ? "at the pin" : `at ${have.slice(0, 12)}`;
  return `${row.name} is ${state}, pinned ${row.sha.slice(0, 12)} (${distance}), ${dirty ? "with uncommitted changes" : "clean"}. The release builds the pin.`;
}

/**
 * Every sibling module has to be exactly at scripts/module-pins.txt: a local
 * run against a newer DevCouncil or gusset would report a product the tag
 * does not build. A mismatch is an error. With allowUnpinned it is returned
 * as a notCovered line instead, for a developer who means to test against
 * unpinned siblings; the caller prints it and the run does not count as
 * covering the pins.
 *
 * @param {string} root
 * @param {{ allowUnpinned?: boolean }} [options]
 * @returns {{ errors: string[], notCovered: string[] }}
 */
export function pinProblems(root, { allowUnpinned = false } = {}) {
  /** @type {string[]} */
  const errors = [];
  /** @type {string[]} */
  const notCovered = [];
  const file = path.join(root, "scripts", "module-pins.txt");
  if (!existsSync(file)) return { errors: ["missing scripts/module-pins.txt"], notCovered };
  let rows;
  try {
    rows = parsePins(readFileSync(file, "utf8"));
  } catch (err) {
    return { errors: [err instanceof Error ? err.message : String(err)], notCovered };
  }
  const names = new Set(rows.map((row) => row.name));
  for (const required of ["DevCouncil", "gusset"]) {
    if (!names.has(required)) errors.push(`module pins do not name ${required}`);
  }
  for (const row of rows) {
    const dest = path.join(root, "..", row.name);
    /** @type {string | null} */
    let problem;
    if (!existsSync(path.join(dest, ".git"))) {
      problem = `module ${row.name} is not checked out at ${dest}; run scripts/fetch-modules.sh (or scripts/fetch-modules.sh --link-main in a nested worktree)`;
    } else {
      try {
        problem = siblingDrift(dest, row);
      } catch (err) {
        problem = `module ${row.name} at ${dest} could not be read: ${err instanceof Error ? err.message.split("\n")[0] : String(err)}`;
      }
    }
    if (problem) (allowUnpinned ? notCovered : errors).push(problem);
  }
  return { errors, notCovered };
}

/**
 * @typedef {{ mode: string, type: string, name: string }} TreeEntry
 * @typedef {{
 *   read: (relativePath: string) => Buffer | string,
 *   list: (relativeDir: string) => TreeEntry[],
 * }} PinnedTree
 */

/**
 * DevCouncil as scripts/module-pins.txt pins it, read through git in the
 * sibling checkout rather than from its working tree: the release builds the
 * pin, so a check against whatever the checkout has open would pass on one
 * machine and fail in CI, or the reverse. Nothing runs git until `read` or
 * `list` is called, and each throws when the pin cannot be read.
 * @param {string} root
 * @returns {PinnedTree | { problem: string }}
 */
export function pinnedDevCouncil(root) {
  let pin;
  try {
    pin = parsePins(readFileSync(path.join(root, "scripts", "module-pins.txt"), "utf8")).find(
      (row) => row.name === "DevCouncil",
    );
  } catch (err) {
    return { problem: `scripts/module-pins.txt: ${err instanceof Error ? err.message : String(err)}` };
  }
  if (!pin) return { problem: "scripts/module-pins.txt does not pin DevCouncil, so there is nothing to compare against" };
  const { sha } = pin;
  const checkout = path.join(root, "..", "DevCouncil");
  /** @param {string[]} args */
  const git = (args) => execFileSync("git", ["-C", checkout, ...args], { stdio: ["ignore", "pipe", "pipe"] });
  return {
    read: (relative) => git(["show", `${sha}:${relative}`]),
    list: (relativeDir) => {
      // `<sha>:<dir>` names the tree itself: entries come back as basenames,
      // and a directory absent at the pin is a git error, not empty output.
      const out = git(["ls-tree", "-z", `${sha}:${relativeDir}`]).toString("utf8");
      return out
        .split("\0")
        .filter((record) => record !== "")
        .map((record) => {
          const tab = record.indexOf("\t");
          const [mode, type] = record.slice(0, tab).split(" ");
          if (tab < 0 || !mode || !type) throw new Error(`git ls-tree printed an entry it cannot read: ${JSON.stringify(record)}`);
          return { mode, type, name: record.slice(tab + 1) };
        });
    },
  };
}

const firstLine = (/** @type {unknown} */ err) => (err instanceof Error ? err.message.split("\n")[0] : String(err));

/**
 * Contracts Manvi itself owns and DevCouncil never carries: the serve seam is
 * Manvi's wire protocol. They sit beside the vendored files, are recorded in
 * CHECKSUMS like any other, and are held to the Go types by a test in
 * manvi/serve rather than to an upstream copy.
 */
const MANVI_OWNED_CONTRACTS = new Set([
  "serve.ops.schema.json",
  "approval.safety.schema.json",
  "cli.version.schema.json",
  "cli.use.schema.json",
  "changelog-fragment.schema.json",
  "research-ledger.schema.json",
  "upgrade-surface.json",
]);

export const CONTRACT_GATED_PATHS = Object.freeze([
  "contracts/upgrade-surface.json",
  "contracts/serve.ops.schema.json",
]);

/**
 * Verify byte-for-byte parity between `renderReleaseNotes(tag, fragments, opts)`
 * and `docs/releases/<tag>.md`.
 *
 * @param {string} root
 * @param {string} tag
 * @param {import("./render-changelog.mjs").ChangelogFragment[]} fragments
 * @param {{ date?: string }} [opts]
 * @returns {string[]}
 */
export function releaseNotesParityProblems(root, tag, fragments, opts = {}) {
  const normalizedTag = tag.startsWith("v") ? tag : `v${tag}`;
  const notesPath = path.join(root, "docs", "releases", `${normalizedTag}.md`);
  if (!existsSync(notesPath)) {
    return [`missing release notes: docs/releases/${normalizedTag}.md`];
  }
  const actual = readFileSync(notesPath, "utf8");
  const expected = renderReleaseNotes(normalizedTag, fragments, opts);
  if (actual !== expected) {
    return [
      `docs/releases/${normalizedTag}.md does not match rendered changelog.d/ fragments; run \`node scripts/render-changelog.mjs --release ${normalizedTag}\``,
    ];
  }
  return [];
}

/**
 * Validate all `changelog.d/` fragments, verify byte-for-byte parity between
 * generated output and `CHANGELOG.md`, verify every `docs/releases/vX.Y.Z.md`
 * has a matching heading in `CHANGELOG.md`, and verify generated release notes
 * parity when `releaseTag` is specified.
 *
 * @param {string} root
 * @param {{ releaseTag?: string, releaseDate?: string }} [opts]
 * @returns {string[]}
 */
export function changelogProblems(root, opts = {}) {
  /** @type {string[]} */
  const errors = [];
  const { fragments, errors: fragmentErrors } = loadFragments(root);
  errors.push(...fragmentErrors);

  const changelogPath = path.join(root, "CHANGELOG.md");
  if (!existsSync(changelogPath)) {
    errors.push("missing CHANGELOG.md");
    return errors;
  }
  const actual = readFileSync(changelogPath, "utf8");

  if (fragmentErrors.length === 0) {
    try {
      const expected = renderChangelog(actual, fragments);
      if (actual !== expected) {
        errors.push(
          "CHANGELOG.md does not match rendered changelog.d/ fragments; run `node scripts/render-changelog.mjs`",
        );
      }
    } catch (err) {
      errors.push(`CHANGELOG.md: ${err instanceof Error ? err.message : String(err)}`);
    }
  }

  // Every docs/releases/vX.Y.Z.md file must have a matching `## [X.Y.Z]` section
  // in CHANGELOG.md so release notes and CHANGELOG.md cannot silently diverge.
  const releasesDir = path.join(root, "docs", "releases");
  if (existsSync(releasesDir)) {
    const releaseFiles = readdirSync(releasesDir)
      .filter((name) => /^v\d+\.\d+\.\d+\.md$/.test(name))
      .sort();
    for (const name of releaseFiles) {
      const version = name.slice(1, -3);
      const headingPattern = new RegExp(`^## \\[${version.replace(/\./g, "\\.")}\\]`, "m");
      if (!headingPattern.test(actual)) {
        errors.push(`CHANGELOG.md is missing release section [${version}] for docs/releases/${name}`);
      }
    }
  }

  if (opts.releaseTag && fragmentErrors.length === 0) {
    const notesPath = path.join(root, "docs", "releases", `${opts.releaseTag}.md`);
    if (existsSync(notesPath)) {
      const content = readFileSync(notesPath, "utf8");
      if (content.startsWith(GENERATED_RELEASE_MARKER)) {
        errors.push(...releaseNotesParityProblems(root, opts.releaseTag, fragments, { date: opts.releaseDate }));
      }
    }
  }

  return errors;
}

/**
 * Collect repository-relative paths changed relative to `baseRef` (if set)
 * and/or in the working tree. When `baseRef` (or `GITHUB_BASE_REF`) is set
 * and cannot be diffed, returns a non-null `error` so callers fail closed
 * instead of silently treating the diff as empty.
 *
 * @param {string} root
 * @param {string} [baseRef]
 * @returns {{ files: string[], error: string | null }}
 */
function gitChangedFiles(root, baseRef) {
  const effectiveBase = baseRef || process.env.GITHUB_BASE_REF || "";
  if (!existsSync(path.join(root, ".git"))) {
    if (effectiveBase) {
      return {
        files: [],
        error: `cannot diff against base ref ${JSON.stringify(effectiveBase)}: ${root} is not a git checkout`,
      };
    }
    return { files: [], error: null };
  }
  /** @type {Set<string>} */
  const files = new Set();
  const git = (/** @type {string[]} */ args) =>
    execFileSync("git", ["-C", root, ...args], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });

  // Uncommitted working-tree and staged edits.
  try {
    for (const line of git(["status", "--porcelain"]).split(/\r?\n/)) {
      if (line.length < 4) continue;
      let file = line.slice(3).trim();
      const arrow = file.indexOf(" -> ");
      if (arrow >= 0) file = file.slice(arrow + 4);
      if (file) files.add(file.replace(/\\/g, "/"));
    }
  } catch {
    // Ignore non-git or unreadable status.
  }

  if (effectiveBase) {
    const candidates = [`origin/${effectiveBase}`, effectiveBase];
    let resolved = false;
    /** @type {unknown} */
    let lastErr = null;
    for (const candidate of candidates) {
      try {
        const out = git(["diff", "--name-only", `${candidate}...HEAD`]);
        for (const line of out.split(/\r?\n/)) {
          const trimmed = line.trim();
          if (trimmed) files.add(trimmed.replace(/\\/g, "/"));
        }
        resolved = true;
        break;
      } catch (err) {
        lastErr = err;
        // Try next candidate ref.
      }
    }
    if (!resolved) {
      return {
        files: [...files].sort(),
        error: `cannot diff against base ref ${JSON.stringify(effectiveBase)} (tried ${candidates.join(", ")}): ${firstLine(lastErr)}; ensure full git history is fetched (fetch-depth: 0)`,
      };
    }
  }

  return { files: [...files].sort(), error: null };
}

/**
 * Fail when any tracked contract surface (`contracts/upgrade-surface.json` or
 * `contracts/serve.ops.schema.json`) changed without a corresponding `breaking`
 * or `migration` fragment in the changed files under `changelog.d/`.
 *
 * @param {string} root
 * @param {{
 *   baseRef?: string,
 *   changedFiles?: string[],
 *   fragments?: import("./render-changelog.mjs").ChangelogFragment[],
 * }} [opts]
 * @returns {string[]}
 */
export function contractDiffProblems(root, opts = {}) {
  /** @type {string[]} */
  let changed;
  if (Array.isArray(opts.changedFiles)) {
    changed = opts.changedFiles.map((f) => f.replace(/\\/g, "/"));
  } else {
    const diff = gitChangedFiles(root, opts.baseRef);
    if (diff.error) {
      return [`contract diff check could not run: ${diff.error}`];
    }
    changed = diff.files;
  }

  const changedSet = new Set(changed);
  const touchedContracts = CONTRACT_GATED_PATHS.filter((p) => changedSet.has(p));
  if (touchedContracts.length === 0) return [];

  const fragments = Array.isArray(opts.fragments) ? opts.fragments : loadFragments(root).fragments;
  const hasUpgradeNotice = fragments.some(
    (f) => changedSet.has(`changelog.d/${f.file.replace(/\\/g, "/")}`) && (f.kind === "breaking" || f.kind === "migration"),
  );
  if (hasUpgradeNotice) return [];

  return [
    `contract surface changed (${touchedContracts.join(", ")}) without a \`breaking\` or \`migration\` fragment in changed files under changelog.d/`,
  ];
}

/**
 * Manvi vendors DevCouncil's `backend/contracts/` as `contracts/`. The
 * vendored copy must be DevCouncil's at the pin byte for byte, and its
 * CHECKSUMS must describe its own files, or a contract edited here instead
 * of upstream ships unnoticed.
 *
 * The contract set follows DevCouncil's producer-side rule
 * (backend/go_orchestrator/policy/contract_checksums_test.go): every
 * regular, non-hidden file in the directory. Subdirectories such as tools/
 * are machinery, not contract. CHECKSUMS is not compared with upstream
 * byte for byte; it is checked against this copy's own files instead.
 *
 * When the pinned DevCouncil cannot be listed this returns a problem saying
 * the comparison could not run, never an empty list.
 * @param {string} root
 * @param {PinnedTree} [pinnedTree] DevCouncil at the pinned commit; the
 *   default asks git in the sibling checkout.
 * @returns {string[]}
 */
export function contractMirrorProblems(root, pinnedTree) {
  const UPSTREAM_DIR = "backend/contracts";
  /** @type {PinnedTree} */
  let pinned;
  if (pinnedTree) pinned = pinnedTree;
  else {
    const found = pinnedDevCouncil(root);
    if ("problem" in found) return [`contract mirror could not run: ${found.problem}`];
    pinned = found;
  }
  let upstreamNames;
  try {
    upstreamNames = pinned
      .list(UPSTREAM_DIR)
      .filter((entry) => entry.type === "blob" && (entry.mode === "100644" || entry.mode === "100755"))
      .map((entry) => entry.name)
      .filter((name) => !name.startsWith(".") && name !== "CHECKSUMS");
  } catch (err) {
    return [
      `contract mirror could not run: cannot list DevCouncil ${UPSTREAM_DIR} at the pinned commit (${firstLine(err)}); run scripts/fetch-modules.sh`,
    ];
  }
  if (upstreamNames.length === 0) {
    return [`contract mirror could not run: DevCouncil ${UPSTREAM_DIR} has no contract files at the pinned commit`];
  }

  const dir = path.join(root, "contracts");
  let localNames;
  try {
    localNames = readdirSync(dir, { withFileTypes: true })
      .filter((entry) => entry.isFile() && !entry.name.startsWith(".") && entry.name !== "CHECKSUMS")
      .map((entry) => entry.name);
  } catch (err) {
    return [`contract mirror could not run: cannot read contracts/ (${firstLine(err)})`];
  }

  /** @type {string[]} */
  const errors = [];
  const local = new Set(localNames);
  for (const name of [...upstreamNames].sort()) {
    let theirs;
    try {
      theirs = Buffer.from(pinned.read(`${UPSTREAM_DIR}/${name}`));
    } catch (err) {
      errors.push(`contracts/${name}: cannot read DevCouncil ${UPSTREAM_DIR}/${name} at the pinned commit (${firstLine(err)})`);
      continue;
    }
    if (!local.has(name)) {
      errors.push(`contracts/${name} is missing; DevCouncil has ${UPSTREAM_DIR}/${name} at the pinned commit`);
      continue;
    }
    if (!theirs.equals(readFileSync(path.join(dir, name)))) {
      errors.push(`contracts/${name} differs from DevCouncil ${UPSTREAM_DIR}/${name} at the pinned commit`);
    }
  }
  const upstream = new Set(upstreamNames);
  for (const name of [...localNames].sort()) {
    if (!upstream.has(name) && !MANVI_OWNED_CONTRACTS.has(name)) errors.push(`contracts/${name} is not in DevCouncil ${UPSTREAM_DIR} at the pinned commit`);
  }
  errors.push(...checksumsProblems(dir, localNames));
  return errors;
}

/**
 * Verifies that `root/contracts/CHECKSUMS` exists, parses cleanly, and lists
 * every regular non-hidden file in `root/contracts/` at its current SHA-256.
 * Fails if any file in `contracts/` is unlisted or modified.
 * @param {string} root
 * @returns {string[]}
 */
export function localChecksumsProblems(root) {
  const dir = path.join(root, "contracts");
  let localNames;
  try {
    localNames = readdirSync(dir, { withFileTypes: true })
      .filter((entry) => entry.isFile() && !entry.name.startsWith(".") && entry.name !== "CHECKSUMS")
      .map((entry) => entry.name);
  } catch (err) {
    return [`contracts/CHECKSUMS: cannot read contracts/ (${firstLine(err)})`];
  }
  return checksumsProblems(dir, localNames);
}

/**
 * Whether contracts/CHECKSUMS records exactly `names` at their current
 * digests, in the "<sha256>  <name>" form DevCouncil writes. A line it cannot
 * read is refused rather than skipped.
 * @param {string} dir
 * @param {string[]} names
 * @returns {string[]}
 */
export function checksumsProblems(dir, names) {
  let body;
  try {
    body = readFileSync(path.join(dir, "CHECKSUMS"), "utf8");
  } catch (err) {
    return [`contracts/CHECKSUMS: cannot read (${firstLine(err)})`];
  }
  /** @type {Map<string, string>} */
  const recorded = new Map();
  const lines = body.replace(/\n+$/, "").split("\n");
  for (const [i, line] of lines.entries()) {
    const at = line.indexOf("  ");
    const digest = at < 0 ? "" : line.slice(0, at);
    const name = at < 0 ? "" : line.slice(at + 2);
    if (!/^[0-9a-f]{64}$/.test(digest) || name === "") {
      return [`contracts/CHECKSUMS line ${i + 1} is not "<sha256>  <name>": ${JSON.stringify(line)}`];
    }
    if (recorded.has(name)) return [`contracts/CHECKSUMS names ${name} twice`];
    recorded.set(name, digest);
  }
  /** @type {string[]} */
  const drift = [];
  for (const name of names) {
    const actual = createHash("sha256").update(readFileSync(path.join(dir, name))).digest("hex");
    const got = recorded.get(name);
    if (got === undefined) drift.push(`contracts/CHECKSUMS: ${name}: not recorded (actual ${actual})`);
    else if (got !== actual) drift.push(`contracts/CHECKSUMS: ${name}: recorded ${got}, actual ${actual}`);
  }
  for (const name of recorded.keys()) {
    if (!names.includes(name)) drift.push(`contracts/CHECKSUMS: ${name}: recorded but no such contract file`);
  }
  return drift.sort();
}

/**
 * Maps pinned repository names in scripts/module-pins.txt to their Go module
 * paths in manvi/go.mod (and optional submodule tag prefix).
 */
const PINNED_GO_MODULES = Object.freeze({
  DevCouncil: {
    modulePath: "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator",
    tagPrefix: "backend/go_orchestrator/",
  },
  gusset: {
    modulePath: "github.com/bharathvbcr/gusset",
    tagPrefix: "",
  },
});

/**
 * Parses `require` versions and `replace` targets from a go.mod file.
 *
 * @param {string} text
 * @returns {{ requires: Map<string, string>, replaces: Set<string> }}
 */
export function parseGoMod(text) {
  /** @type {Map<string, string>} */
  const requires = new Map();
  /** @type {Set<string>} */
  const replaces = new Set();
  /** @type {"" | "require" | "replace"} */
  let block = "";
  for (const raw of text.split(/\r?\n/)) {
    const line = raw.replace(/\/\/.*$/, "").trim();
    if (!line) continue;
    if (block) {
      if (line === ")") {
        block = "";
        continue;
      }
      if (block === "require") {
        const parts = line.split(/\s+/);
        if (parts.length >= 2) requires.set(parts[0], parts[1]);
      } else if (block === "replace") {
        const parts = line.split(/\s+/);
        if (parts.length >= 1) replaces.add(parts[0]);
      }
      continue;
    }
    if (/^require\s*\($/.test(line)) {
      block = "require";
      continue;
    }
    if (/^replace\s*\($/.test(line)) {
      block = "replace";
      continue;
    }
    const req = /^require\s+(\S+)\s+(\S+)$/.exec(line);
    if (req) {
      requires.set(req[1], req[2]);
      continue;
    }
    const rep = /^replace\s+(\S+)\b/.exec(line);
    if (rep) {
      replaces.add(rep[1]);
    }
  }
  return { requires, replaces };
}

/**
 * Extracts the 12-char commit prefix from a Go pseudo-version, or null if not
 * a pseudo-version.
 *
 * @param {string} version
 * @returns {string | null}
 */
function pseudoVersionCommit(version) {
  const match = /[-.]\d{14}-([0-9a-f]{12})(?:\+incompatible)?$/.exec(version);
  return match ? match[1] : null;
}

/**
 * Go modules that live in this repository's own tree and that manvi/go.mod
 * requires by pseudo-version through the module proxy, keyed by module path,
 * with the directory each one is in.
 */
export const IN_TREE_GO_MODULES = Object.freeze({
  "github.com/bharathvbcr/Manvi/hosttelemetry": "hosttelemetry",
});

/**
 * Go's h1 directory hash (golang.org/x/mod/sumdb/dirhash Hash1) over
 * name→bytes entries, each named under "<module>@<version>/".
 *
 * @param {string} prefix
 * @param {Array<[string, Buffer]>} entries
 * @returns {string}
 */
export function goDirHash1(prefix, entries) {
  const lines = entries
    .map(([name, bytes]) => [prefix + name, createHash("sha256").update(bytes).digest("hex")])
    .sort((a, b) => (a[0] < b[0] ? -1 : a[0] > b[0] ? 1 : 0));
  const summary = lines.map(([name, hash]) => `${hash}  ${name}\n`).join("");
  return `h1:${createHash("sha256").update(summary).digest("base64")}`;
}

/**
 * The files Go's module zip holds for a module in a subdirectory of this
 * repository: every regular file under dir, plus the repository's root
 * LICENSE when the module has none of its own (cmd/go adds it).
 *
 * @param {string} root
 * @param {string} dir
 * @returns {Array<[string, Buffer]>}
 */
function inTreeModuleFiles(root, dir) {
  /** @type {Array<[string, Buffer]>} */
  const entries = [];
  const walk = (/** @type {string} */ abs, /** @type {string} */ rel) => {
    for (const entry of readdirSync(abs, { withFileTypes: true })) {
      const name = rel ? `${rel}/${entry.name}` : entry.name;
      if (entry.isDirectory()) walk(path.join(abs, entry.name), name);
      else if (entry.isFile()) entries.push([name, readFileSync(path.join(abs, entry.name))]);
    }
  };
  walk(path.join(root, dir), "");
  if (!entries.some(([name]) => name === "LICENSE") && existsSync(path.join(root, "LICENSE"))) {
    entries.push(["LICENSE", readFileSync(path.join(root, "LICENSE"))]);
  }
  return entries;
}

/**
 * An in-tree module that manvi/go.mod requires by pseudo-version is built
 * from the proxy's copy of the pinned commit, not from the tree beside it. So
 * the tree must be byte-identical to that commit, or an edit to it would ship
 * nowhere while looking reviewed. Checked against manvi/go.sum's h1 hash,
 * which is the pinned commit's module zip and needs no git history (CI checks
 * out one commit). When the pinned commit is in this clone, it must also be
 * an ancestor of HEAD: a squash or rebase merge would leave go.mod pinning a
 * commit no branch keeps. A clone without it reports that half NOT COVERED.
 *
 * @param {string} root
 * @returns {{ errors: string[], notCovered: string[] }}
 */
export function inTreeModuleProblems(root) {
  /** @type {string[]} */
  const errors = [];
  /** @type {string[]} */
  const notCovered = [];
  const goModFile = path.join(root, "manvi", "go.mod");
  const goSumFile = path.join(root, "manvi", "go.sum");
  if (!existsSync(goModFile)) return { errors: ["missing manvi/go.mod"], notCovered };
  const { requires } = parseGoMod(readFileSync(goModFile, "utf8"));
  const goSum = existsSync(goSumFile) ? readFileSync(goSumFile, "utf8") : "";
  for (const [modPath, dir] of Object.entries(IN_TREE_GO_MODULES)) {
    const ver = requires.get(modPath);
    if (!ver) continue;
    if (!existsSync(path.join(root, dir, "go.mod"))) {
      errors.push(`manvi/go.mod requires ${modPath} ${ver}, but ${dir}/go.mod is not in this tree`);
      continue;
    }
    const want = goSum
      .split(/\r?\n/)
      .map((l) => l.trim().split(/\s+/))
      .find((parts) => parts.length === 3 && parts[0] === modPath && parts[1] === ver && parts[2].startsWith("h1:"));
    if (!want) {
      errors.push(`manvi/go.sum has no h1 hash for ${modPath} ${ver}, so ${dir}/ cannot be compared with the pinned module`);
      continue;
    }
    const got = goDirHash1(`${modPath}@${ver}/`, inTreeModuleFiles(root, dir));
    if (got !== want[2]) {
      errors.push(
        `${dir}/ is not byte-identical to ${modPath} ${ver} (go.sum ${want[2]}, tree ${got}); ` +
          `manvi builds the pinned commit, so commit the change to ${dir}/ and re-pin manvi/go.mod to that commit`,
      );
    }
    const rev12 = pseudoVersionCommit(ver);
    if (!rev12) {
      errors.push(`manvi/go.mod requires in-tree module ${modPath} at ${ver}, which is not a pseudo-version naming a commit of this repository`);
      continue;
    }
    const git = (/** @type {string[]} */ ...args) =>
      execFileSync("git", ["-C", root, ...args], { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] }).trim();
    let sha = "";
    try {
      sha = git("rev-parse", "--verify", "--quiet", `${rev12}^{commit}`);
    } catch {
      sha = "";
    }
    if (!sha) {
      notCovered.push(`${modPath} pins commit ${rev12}, which this clone does not have, so whether HEAD keeps it was not checked`);
      continue;
    }
    try {
      git("merge-base", "--is-ancestor", sha, "HEAD");
    } catch {
      errors.push(`${modPath} pins commit ${rev12}, which is not an ancestor of HEAD; land it with a merge commit, not a squash or rebase`);
    }
  }
  return { errors, notCovered };
}

/**
 * Verifies that manvi/go.mod pins DevCouncil and gusset to the exact commits
 * recorded in scripts/module-pins.txt, with no replace directives and no bare
 * v0.0.0 requirements.
 *
 * @param {string} root
 * @returns {string[]}
 */
export function goModPinProblems(root) {
  /** @type {string[]} */
  const errors = [];
  const pinsFile = path.join(root, "scripts", "module-pins.txt");
  const goModFile = path.join(root, "manvi", "go.mod");
  if (!existsSync(pinsFile)) return ["missing scripts/module-pins.txt"];
  if (!existsSync(goModFile)) return ["missing manvi/go.mod"];
  let rows;
  try {
    rows = parsePins(readFileSync(pinsFile, "utf8"));
  } catch (err) {
    return [err instanceof Error ? err.message : String(err)];
  }
  const { requires, replaces } = parseGoMod(readFileSync(goModFile, "utf8"));
  for (const modPath of replaces) {
    errors.push(`manvi/go.mod contains a replace directive for ${modPath}; published modules must not use replace`);
  }
  for (const [modPath, ver] of requires) {
    if (ver === "v0.0.0") {
      errors.push(`manvi/go.mod requires ${modPath} at bare v0.0.0; use a tagged version or Go pseudo-version`);
    }
  }
  for (const row of rows) {
    const meta = PINNED_GO_MODULES[/** @type {keyof typeof PINNED_GO_MODULES} */ (row.name)];
    if (!meta) continue;
    const ver = requires.get(meta.modulePath);
    if (!ver) {
      errors.push(`manvi/go.mod does not require ${meta.modulePath} (pinned in scripts/module-pins.txt as ${row.sha.slice(0, 12)})`);
      continue;
    }
    if (ver === "v0.0.0") continue;
    const rev12 = pseudoVersionCommit(ver);
    if (rev12) {
      if (!row.sha.startsWith(rev12)) {
        errors.push(
          `manvi/go.mod requires ${meta.modulePath} ${ver} (commit ${rev12}), ` +
            `but scripts/module-pins.txt pins ${row.name} at ${row.sha.slice(0, 12)}`,
        );
      }
      continue;
    }
    // Non-pseudo-version (e.g. semver tag): resolve the tag in the sibling checkout.
    const dest = path.join(root, "..", row.name);
    const gitTag = `${meta.tagPrefix}${ver}`;
    try {
      const resolved = execFileSync("git", ["-C", dest, "rev-parse", `${gitTag}^{}`], {
        encoding: "utf8",
        stdio: ["ignore", "pipe", "pipe"],
      }).trim();
      if (resolved !== row.sha) {
        errors.push(
          `manvi/go.mod requires ${meta.modulePath} ${ver} (${gitTag} -> ${resolved.slice(0, 12)}), ` +
            `but scripts/module-pins.txt pins ${row.name} at ${row.sha.slice(0, 12)}`,
        );
      }
    } catch {
      errors.push(
        `manvi/go.mod requires ${meta.modulePath} ${ver}, which could not be verified against scripts/module-pins.txt (${row.sha.slice(0, 12)})`,
      );
    }
  }
  return errors;
}

/**
 * Verifies that `action.yml` defaults `inputs.devcouncil-version` to the
 * published DevCouncil release tag recorded in `protocols/release-train/v1.json`
 * (`repositories.DevCouncil.published_tag`), so default GitHub Action runs do
 * not try to download an unpublished release tag.
 *
 * @param {string} root
 * @returns {string[]}
 */
export function actionTagProblems(root) {
  const actionPath = path.join(root, "action.yml");
  const manifestPath = path.join(root, "protocols", "release-train", "v1.json");
  if (!existsSync(actionPath)) return ["missing action.yml"];
  if (!existsSync(manifestPath)) return ["missing protocols/release-train/v1.json"];

  let manifest;
  try {
    manifest = JSON.parse(readFileSync(manifestPath, "utf8"));
  } catch (err) {
    return [`protocols/release-train/v1.json is not valid JSON: ${firstLine(err)}`];
  }
  const publishedTag = manifest?.repositories?.DevCouncil?.published_tag;
  if (typeof publishedTag !== "string" || !publishedTag.trim()) {
    return ["protocols/release-train/v1.json is missing repositories.DevCouncil.published_tag"];
  }

  const actionText = readFileSync(actionPath, "utf8");
  const blockMatch = /^[ \t]*devcouncil-version:\s*\r?\n((?:[ \t]+[^\r\n]*\r?\n)*)/m.exec(actionText);
  if (!blockMatch) {
    return ["action.yml is missing inputs.devcouncil-version"];
  }
  const defaultMatch = /^[ \t]+default:\s*["']?([^"'\s#]+)["']?/m.exec(blockMatch[1]);
  if (!defaultMatch) {
    return ["action.yml inputs.devcouncil-version is missing a default value"];
  }
  const actionDefault = defaultMatch[1];
  if (actionDefault !== publishedTag) {
    return [
      `action.yml defaults devcouncil-version to ${JSON.stringify(actionDefault)}, ` +
        `which diverges from DevCouncil published_tag ${JSON.stringify(publishedTag)} in protocols/release-train/v1.json`,
    ];
  }
  return [];
}

/**
 * @param {string} root
 * @param {string} tag
 * @param {string} [submoduleTag]
 * @returns {{ tagSha: string | null, submoduleTagSha: string | null, headSha: string }}
 */
export function gitTagAndHead(root, tag, submoduleTag = `manvi/${tag}`) {
  const headSha = execFileSync("git", ["-C", root, "rev-parse", "HEAD"], { encoding: "utf8" }).trim();
  const resolveTag = (/** @type {string} */ ref) => {
    try {
      return execFileSync("git", ["-C", root, "rev-parse", `${ref}^{}`], {
        encoding: "utf8",
        stdio: ["ignore", "pipe", "pipe"],
      }).trim();
    } catch {
      return null;
    }
  };
  return { tagSha: resolveTag(tag), submoduleTagSha: resolveTag(submoduleTag), headSha };
}

function parseArgs(argv) {
  const out = {
    tag: "",
    assets: "",
    requireHead: false,
    requirePins: false,
    allowUnpinned: false,
    unsigned: false,
    baseRef: "",
    root: REPO_ROOT,
    help: false,
  };
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg === "--help" || arg === "-h") out.help = true;
    else if (arg === "--tag") out.tag = argv[++i] || "";
    else if (arg === "--assets") out.assets = argv[++i] || "";
    else if (arg === "--require-head") out.requireHead = true;
    else if (arg === "--require-pins") out.requirePins = true;
    else if (arg === "--allow-unpinned") out.allowUnpinned = true;
    else if (arg === "--unsigned") out.unsigned = true;
    else if (arg === "--base-ref") out.baseRef = argv[++i] || "";
    else if (arg === "--root") out.root = argv[++i] || out.root;
    else throw new Error(`unknown argument: ${arg}`);
  }
  return out;
}

/**
 * @param {string[]} argv
 * @returns {number}
 */
export function main(argv = process.argv.slice(2)) {
  let args;
  try {
    args = parseArgs(argv);
  } catch (err) {
    console.error(`check-release: ${err instanceof Error ? err.message : String(err)}`);
    return 2;
  }
  if (args.help) {
    console.log("usage: check-release.mjs [--tag vX.Y.Z] [--require-head] [--require-pins] [--allow-unpinned] [--unsigned] [--assets dir]");
    return 0;
  }
  /** @type {string[]} */
  const errors = [];
  const root = args.root;
  try {
    errors.push(
      ...workflowProblems({
        releaseYaml: readFileSync(path.join(root, ".github", "workflows", "release.yml"), "utf8"),
        verifyYaml: readFileSync(path.join(root, ".github", "workflows", "verify.yml"), "utf8"),
        nightlyVerifyYaml: readFileSync(path.join(root, ".github", "workflows", "nightly-verify.yml"), "utf8"),
        rollbackYaml: readFileSync(path.join(root, ".github", "workflows", "rollback-release.yml"), "utf8"),
        pinParityYaml: readFileSync(path.join(root, ".github", "workflows", "pin-parity.yml"), "utf8"),
        scorecardYaml: readFileSync(path.join(root, ".github", "workflows", "scorecard.yml"), "utf8"),
        publishScript: readFileSync(path.join(root, "scripts", "release-publish.sh"), "utf8"),
        buildScript: readFileSync(path.join(root, "scripts", "release-build.sh"), "utf8"),
        toolVersionsEnv: readFileSync(path.join(root, "scripts", "tool-versions.env"), "utf8"),
      }),
    );
  } catch (err) {
    errors.push(err instanceof Error ? err.message : String(err));
  }
  errors.push(...notesFileProblems(root));
  errors.push(...changelogProblems(root, args.tag ? { releaseTag: args.tag } : {}));
  errors.push(...contractDiffProblems(root, { baseRef: args.baseRef }));
  // The opt-out is for a developer's machine only: CI, an explicit
  // --require-pins, or a tag run (--tag) never honours it.
  const allowUnpinned =
    (args.allowUnpinned || process.env.MANVI_ALLOW_UNPINNED_MODULES === "1") &&
    !args.requirePins &&
    !args.tag &&
    !process.env.GITHUB_ACTIONS;
  const pins = pinProblems(root, { allowUnpinned });
  errors.push(...pins.errors);
  for (const line of pins.notCovered) console.error(`check-release: NOT COVERED: ${line}`);
  errors.push(...goModPinProblems(root));
  errors.push(...actionTagProblems(root));
  const inTree = inTreeModuleProblems(root);
  errors.push(...inTree.errors);
  for (const line of inTree.notCovered) console.error(`check-release: NOT COVERED: ${line}`);
  errors.push(...contractMirrorProblems(root));

  if (args.tag) {
    const parsed = parseTag(args.tag);
    if (!parsed.ok) {
      errors.push(parsed.reason);
    } else {
      const notesPath = path.join(root, "docs", "releases", `${parsed.tag}.md`);
      if (!existsSync(notesPath)) errors.push(`missing release notes: ${notesPath}`);
      if (args.requireHead) {
        const found = gitTagAndHead(root, parsed.tag, parsed.submoduleTag);
        const named = tagNamesHead({ tag: parsed.tag, submoduleTag: parsed.submoduleTag, ...found });
        if (!named.ok) errors.push(named.reason);
      }
      if (args.assets) {
        const assetErrors = assetProblems(args.assets, parsed.tag, { unsigned: args.unsigned });
        errors.push(...assetErrors);
        if (assetErrors.length === 0) writeChecksums(args.assets, parsed.tag, { unsigned: args.unsigned });
      }
    }
  } else if (args.assets || args.requireHead) {
    errors.push("--assets and --require-head need --tag");
  }

  if (errors.length > 0) {
    for (const error of errors) console.error(`check-release: ${error}`);
    return 1;
  }
  return 0;
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  process.exit(main());
}
