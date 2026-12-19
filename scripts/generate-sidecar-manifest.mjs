#!/usr/bin/env node
/**
 * Generate and Ed25519-sign `waylode-sidecar-manifest.json` for a MANVI
 * (`manvi`) release.
 *
 * Canonical payload format matches Waylode's
 * `src-tauri/src/tool_install/release.rs::canonical_sidecar_manifest_payload`:
 *
 *   waylode-sidecar-manifest-v1
 *   tool=manvi
 *   version=<tag>
 *   devmap_store_schema=<int>
 *   dc_store_schema=<int>
 *   workbench_schema=<int>
 *   asset=<target>|<asset_name>|<format>|<asset_url>|<sha256>
 *   ...
 *
 * Publishes `manvi`, `manvi-desktop`, and `anthropic-account` across all five
 * release targets (macOS arm64/x86_64, Linux musl x86_64/arm64, and Windows
 * x86_64). On Windows, `manvi` is built with `CGO_ENABLED=0` (no Gusset
 * engine) while `manvi-desktop` and `anthropic-account` ship natively.
 *
 * Private signing keys are supplied strictly via the CI secret
 * `WAYLODE_RELEASE_MANIFEST_SIGNING_KEY` (PKCS8 PEM, base64 32-byte seed, or
 * 64-char hex seed) and never stored in any repository.
 */
import crypto from "node:crypto";
import { existsSync, readFileSync, writeFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const DEFAULT_REPO_URL = "https://github.com/bharathvbcr/Manvi";

/** PKCS8 DER prefix for a raw 32-byte Ed25519 private seed (RFC 8410). */
const ED25519_PKCS8_PREFIX = Buffer.from("302e020100300506032b657004220420", "hex");

/**
 * Binaries published for every target in a MANVI release.
 */
export const MANVI_BINARIES = Object.freeze([
  "manvi",
  "manvi-desktop",
  "anthropic-account",
]);

/**
 * Targets supported as Waylode prebuilt MANVI sidecars (Unix + Windows x86_64).
 */
export const MANVI_TARGETS = Object.freeze([
  { target: "aarch64-apple-darwin", suffix: "darwin-arm64", ext: "", format: "raw" },
  { target: "x86_64-apple-darwin", suffix: "darwin-amd64", ext: "", format: "raw" },
  { target: "x86_64-unknown-linux-musl", suffix: "linux-amd64", ext: "", format: "raw" },
  { target: "aarch64-unknown-linux-musl", suffix: "linux-arm64", ext: "", format: "raw" },
  { target: "x86_64-pc-windows-msvc", suffix: "windows-amd64", ext: ".exe", format: "raw" },
]);

/**
 * Parse an Ed25519 private key from PKCS8 PEM, base64 32-byte seed, or 64-hex seed.
 * @param {string} raw
 * @returns {crypto.KeyObject}
 */
export function parseSigningKey(raw) {
  const trimmed = raw.trim();
  if (!trimmed) throw new Error("WAYLODE_RELEASE_MANIFEST_SIGNING_KEY is empty");
  if (trimmed.includes("BEGIN PRIVATE KEY")) {
    return crypto.createPrivateKey({ key: trimmed, format: "pem", type: "pkcs8" });
  }
  const seed = /^[0-9a-fA-F]{64}$/.test(trimmed)
    ? Buffer.from(trimmed, "hex")
    : Buffer.from(trimmed, "base64");
  if (seed.length !== 32) {
    throw new Error(`Ed25519 private key seed must be 32 bytes (got ${seed.length})`);
  }
  return crypto.createPrivateKey({
    key: Buffer.concat([ED25519_PKCS8_PREFIX, seed]),
    format: "der",
    type: "pkcs8",
  });
}

/**
 * Byte-for-byte identical to Waylode's `canonical_sidecar_manifest_payload`.
 * @param {{
 *   schema_version: number,
 *   tool: string,
 *   version: string,
 *   devmap_store_schema?: number | null,
 *   dc_store_schema?: number | null,
 *   workbench_schema?: number | null,
 *   assets: Array<{ target: string, asset_name: string, format: string, asset_url: string, sha256: string }>
 * }} manifest
 * @returns {Buffer}
 */
export function canonicalSidecarManifestPayload(manifest) {
  const cmpStr = (/** @type {string} */ a, /** @type {string} */ b) => (a < b ? -1 : a > b ? 1 : 0);
  const sorted = [...manifest.assets].sort(
    (a, b) => cmpStr(a.target, b.target) || cmpStr(a.asset_name, b.asset_name),
  );
  const opt = (/** @type {number | null | undefined} */ v) =>
    v === null || v === undefined ? "" : String(v);
  let out =
    `waylode-sidecar-manifest-v${manifest.schema_version}\n` +
    `tool=${manifest.tool.trim()}\n` +
    `version=${manifest.version.trim()}\n` +
    `devmap_store_schema=${opt(manifest.devmap_store_schema)}\n` +
    `dc_store_schema=${opt(manifest.dc_store_schema)}\n` +
    `workbench_schema=${opt(manifest.workbench_schema)}\n`;
  for (const entry of sorted) {
    out += `asset=${entry.target.trim()}|${entry.asset_name.trim()}|${entry.format.trim().toLowerCase()}|${entry.asset_url.trim()}|${entry.sha256.trim().toLowerCase()}\n`;
  }
  return Buffer.from(out, "utf8");
}

/**
 * Read expected schema versions from sibling DevCouncil `protocols/schema-versions/v1.json`
 * (checked out by `scripts/fetch-modules.sh` in CI), falling back to `scripts/install.sh`.
 * @param {{ schemaFile?: string, installScript?: string }} [opts]
 */
export function readSchemaVersions(opts = {}) {
  const schemaFile =
    opts.schemaFile ??
    path.resolve(REPO_ROOT, "..", "DevCouncil", "protocols", "schema-versions", "v1.json");
  if (existsSync(schemaFile)) {
    const doc = JSON.parse(readFileSync(schemaFile, "utf8"));
    const devmap_store_schema = doc?.devmap_store?.current_schema_version;
    const dc_store_schema = doc?.dc_store?.schema_version;
    const workbench_schema = doc?.dc_store?.workbench_schema;
    for (const [k, v] of Object.entries({ devmap_store_schema, dc_store_schema, workbench_schema })) {
      if (!Number.isSafeInteger(v) || v <= 0) {
        throw new Error(`invalid ${k} in ${schemaFile}: ${JSON.stringify(v)}`);
      }
    }
    return { devmap_store_schema, dc_store_schema, workbench_schema };
  }

  const installScript = opts.installScript ?? path.join(REPO_ROOT, "scripts", "install.sh");
  const text = readFileSync(installScript, "utf8");
  const readInt = (name) => {
    const m = text.match(new RegExp(`^${name}="(\\d+)"`, "m"));
    if (!m) throw new Error(`missing ${name} in ${installScript}`);
    return Number(m[1]);
  };
  return {
    devmap_store_schema: readInt("DEVCOUNCIL_EXPECTED_DEVMAP_SCHEMA"),
    dc_store_schema: readInt("DEVCOUNCIL_EXPECTED_DC_STORE_SCHEMA"),
    workbench_schema: readInt("DEVCOUNCIL_EXPECTED_WORKBENCH_SCHEMA"),
  };
}

/**
 * Build and sign a `SignedReleaseManifest` for MANVI's `manvi` release.
 * @param {{
 *   tag: string,
 *   artifactsDir: string,
 *   signingKeyRaw: string,
 *   repoUrl?: string,
 *   schemaFile?: string,
 *   installScript?: string,
 * }} opts
 */
export function buildSignedManviManifest(opts) {
  const { tag, artifactsDir, signingKeyRaw, repoUrl = DEFAULT_REPO_URL, schemaFile, installScript } = opts;
  if (!/^v\d+\.\d+\.\d+$/.test(tag)) {
    throw new Error(`release tag must be vMAJOR.MINOR.PATCH, got ${JSON.stringify(tag)}`);
  }
  const schemas = readSchemaVersions({ schemaFile, installScript });
  const baseUrl = repoUrl.replace(/\/+$/, "");

  const assets = [];
  for (const { target, suffix, ext, format } of MANVI_TARGETS) {
    for (const binary of MANVI_BINARIES) {
      const assetName = `${binary}-${tag}-${suffix}${ext}`;
      const filePath = path.join(artifactsDir, assetName);
      if (!existsSync(filePath)) {
        throw new Error(`missing required manvi release artifact: ${filePath}`);
      }
      const sha256 = crypto.createHash("sha256").update(readFileSync(filePath)).digest("hex");
      assets.push({
        target,
        asset_name: assetName,
        asset_url: `${baseUrl}/releases/download/${tag}/${assetName}`,
        sha256,
        format,
      });
    }
  }

  const manifest = {
    schema_version: 1,
    tool: "manvi",
    version: tag,
    devmap_store_schema: schemas.devmap_store_schema,
    dc_store_schema: schemas.dc_store_schema,
    workbench_schema: schemas.workbench_schema,
    signature: "",
    assets,
  };

  const privateKey = parseSigningKey(signingKeyRaw);
  const publicKey = crypto.createPublicKey(privateKey);
  const payload = canonicalSidecarManifestPayload(manifest);
  const sig = crypto.sign(null, payload, privateKey);
  if (!crypto.verify(null, payload, publicKey, sig)) {
    throw new Error("internal error: generated Ed25519 signature failed self-verification");
  }
  manifest.signature = sig.toString("base64");
  return manifest;
}

function parseCliArgs(argv) {
  let tag = "";
  let artifactsDir = "";
  let outPath = "";
  let repoUrl = DEFAULT_REPO_URL;
  let schemaFile = undefined;
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i];
    if (arg === "--tag" && argv[i + 1]) tag = argv[++i];
    else if (arg === "--artifacts" && argv[i + 1]) artifactsDir = argv[++i];
    else if (arg === "--out" && argv[i + 1]) outPath = argv[++i];
    else if (arg === "--repo-url" && argv[i + 1]) repoUrl = argv[++i];
    else if (arg === "--schema-file" && argv[i + 1]) schemaFile = argv[++i];
    else throw new Error(`unknown argument: ${arg}`);
  }
  if (!tag || !artifactsDir || !outPath) {
    throw new Error("usage: generate-sidecar-manifest.mjs --tag vX.Y.Z --artifacts DIR --out FILE");
  }
  return { tag, artifactsDir, outPath, repoUrl, schemaFile };
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const { tag, artifactsDir, outPath, repoUrl, schemaFile } = parseCliArgs(process.argv.slice(2));
  const signingKeyRaw = process.env.WAYLODE_RELEASE_MANIFEST_SIGNING_KEY ?? "";
  const manifest = buildSignedManviManifest({ tag, artifactsDir, signingKeyRaw, repoUrl, schemaFile });
  writeFileSync(outPath, `${JSON.stringify(manifest, null, 2)}\n`, "utf8");
  console.log(`Wrote signed manvi sidecar manifest (${manifest.assets.length} targets) to ${outPath}`);
}
