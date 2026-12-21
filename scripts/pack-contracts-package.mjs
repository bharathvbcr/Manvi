#!/usr/bin/env node
/**
 * Build a deterministic, versioned `@bharathvbcr/manvi-contracts` npm/bun tarball
 * containing Manvi-owned contracts (including `serve.ops.schema.json`) and a
 * scoped, verified SHA-256 `CHECKSUMS` manifest.
 *
 * Only contracts owned by Manvi are included, preserving a single canonical
 * owner per contract. Downstream consumers (Waylode/GitPulse) pin and verify
 * this package by SHA-256 digest instead of manually copying `serve.ops.schema.json`.
 *
 * Usage:
 *   node scripts/pack-contracts-package.mjs --version 0.0.6 [--commit <sha40>] [--out-dir dist]
 */
import { createHash } from "node:crypto";
import { execFileSync } from "node:child_process";
import { existsSync, mkdirSync, readFileSync, realpathSync, writeFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { gzipSync } from "node:zlib";

const DEFAULT_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const SEMVER_RE = /^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$/;

/**
 * Contracts canonically owned by Manvi. Foreign-owned contracts (such as
 * DevCouncil's `devmap.mcp.schema.json` or `verdict.schema.json`) are never
 * bundled into `@bharathvbcr/manvi-contracts`.
 */
export const MANVI_OWNED_CONTRACTS = Object.freeze([
  "approval.safety.schema.json",
  "changelog-fragment.schema.json",
  "cli.use.schema.json",
  "cli.version.schema.json",
  "serve.ops.schema.json",
  "upgrade-surface.json",
]);

function sha256Hex(bytes) {
  return createHash("sha256").update(bytes).digest("hex");
}

/**
 * Encode a deterministic USTAR tar archive from sorted `{ name, data }` entries
 * with zeroed mtime, uid=0, gid=0, mode=0644, and compress with a deterministic
 * gzip header (mtime=0, OS=Unix).
 */
export function buildDeterministicTgz(entries) {
  const sorted = [...entries].sort((a, b) => (a.name < b.name ? -1 : a.name > b.name ? 1 : 0));
  const chunks = [];

  for (const entry of sorted) {
    const data = Buffer.isBuffer(entry.data) ? entry.data : Buffer.from(entry.data, "utf8");
    const nameBytes = Buffer.from(entry.name, "utf8");
    let headerName = entry.name;
    let headerPrefix = "";
    if (nameBytes.length > 100) {
      const slash = entry.name.lastIndexOf("/");
      if (slash <= 0 || Buffer.byteLength(entry.name.slice(0, slash)) > 155 || Buffer.byteLength(entry.name.slice(slash + 1)) > 100) {
        throw new Error(`tar entry path exceeds USTAR limit: ${entry.name}`);
      }
      headerPrefix = entry.name.slice(0, slash);
      headerName = entry.name.slice(slash + 1);
    }

    const header = Buffer.alloc(512, 0);
    header.write(headerName, 0, 100, "utf8");
    header.write("0000644\0", 100, 8, "ascii");
    header.write("0000000\0", 108, 8, "ascii");
    header.write("0000000\0", 116, 8, "ascii");
    header.write(`${data.length.toString(8).padStart(11, "0")}\0`, 124, 12, "ascii");
    header.write("00000000000\0", 136, 12, "ascii");
    header.fill(0x20, 148, 156);
    header.write("0", 156, 1, "ascii");
    header.write("ustar\0", 257, 6, "ascii");
    header.write("00", 263, 2, "ascii");
    if (headerPrefix) {
      header.write(headerPrefix, 345, 155, "utf8");
    }

    let sum = 0;
    for (let i = 0; i < 512; i++) sum += header[i];
    header.write(`${sum.toString(8).padStart(6, "0")}\0 `, 148, 8, "ascii");

    chunks.push(header);
    if (data.length > 0) {
      chunks.push(data);
      const rem = data.length % 512;
      if (rem !== 0) {
        chunks.push(Buffer.alloc(512 - rem, 0));
      }
    }
  }

  chunks.push(Buffer.alloc(1024, 0));
  const gz = gzipSync(Buffer.concat(chunks), { level: 9 });
  gz[4] = 0;
  gz[5] = 0;
  gz[6] = 0;
  gz[7] = 0;
  gz[9] = 3;
  return gz;
}

export function packageManifest({ version, commit, schemaSha256, files = {}, checksumsSha256 = null }) {
  if (!SEMVER_RE.test(version)) {
    throw new Error(`invalid package version: ${JSON.stringify(version)}`);
  }
  const sortedNames = Object.keys(files).length > 0 ? Object.keys(files).sort() : ["serve.ops.schema.json"];
  const exportsMap = {
    ".": "./index.mjs",
    "./CHECKSUMS": "./CHECKSUMS",
  };
  for (const name of sortedNames) {
    exportsMap[`./${name}`] = `./${name}`;
  }
  return {
    name: "@bharathvbcr/manvi-contracts",
    version,
    description: "Versioned Manvi JSON-RPC serve and CLI contract schemas",
    license: "MIT OR Apache-2.0",
    type: "module",
    repository: {
      type: "git",
      url: "https://github.com/bharathvbcr/Manvi.git",
      directory: "contracts",
    },
    exports: exportsMap,
    files: ["index.mjs", "CHECKSUMS", ...sortedNames],
    manvi: {
      commit: commit || null,
      serve_ops_schema_sha256: schemaSha256,
      ...(checksumsSha256 ? { checksums_sha256: checksumsSha256 } : {}),
      ...(Object.keys(files).length > 0
        ? { files: Object.fromEntries(sortedNames.map((name) => [name, files[name]])) }
        : {}),
    },
  };
}

function renderIndexMjs(sortedNames) {
  return [
    'import { createHash } from "node:crypto";',
    'import { readFileSync } from "node:fs";',
    'import path from "node:path";',
    'import { fileURLToPath } from "node:url";',
    "",
    "const DIR = path.dirname(fileURLToPath(import.meta.url));",
    'export const CHECKSUMS_PATH = path.join(DIR, "CHECKSUMS");',
    'export const SERVE_OPS_SCHEMA_PATH = path.join(DIR, "serve.ops.schema.json");',
    `export const CONTRACT_FILES = Object.freeze(${JSON.stringify(sortedNames, null, 2)});`,
    "",
    "export function contractPath(name) {",
    "  if (!CONTRACT_FILES.includes(name)) {",
    "    throw new Error(`unknown Manvi contract: ${name}`);",
    "  }",
    "  return path.join(DIR, name);",
    "}",
    "",
    "export function readContractText(name) {",
    '  return readFileSync(contractPath(name), "utf8");',
    "}",
    "",
    "export function readContractJson(name) {",
    "  return JSON.parse(readContractText(name));",
    "}",
    "",
    "export function readServeOpsSchemaText() {",
    '  return readFileSync(SERVE_OPS_SCHEMA_PATH, "utf8");',
    "}",
    "",
    "export function readServeOpsSchema() {",
    "  return JSON.parse(readServeOpsSchemaText());",
    "}",
    "",
    "export function verifyChecksums() {",
    '  const lines = readFileSync(CHECKSUMS_PATH, "utf8").trim().split(/\\r?\\n/).filter(Boolean);',
    "  for (const line of lines) {",
    '    const idx = line.indexOf("  ");',
    "    if (idx !== 64) throw new Error(`malformed CHECKSUMS line: ${line}`);",
    "    const expected = line.slice(0, 64);",
    "    const name = line.slice(66);",
    '    const actual = createHash("sha256").update(readFileSync(path.join(DIR, name))).digest("hex");',
    "    if (actual !== expected) {",
    "      throw new Error(`checksum mismatch for ${name}: expected ${expected}, got ${actual}`);",
    "    }",
    "  }",
    "  return true;",
    "}",
    "",
  ].join("\n");
}

export function packContracts({ root = DEFAULT_ROOT, version, commit = "", outDir }) {
  const contractsDir = path.join(root, "contracts");
  const resolvedCommit =
    commit ||
    execFileSync("git", ["-C", root, "rev-parse", "HEAD"], { encoding: "utf8" }).trim();

  const files = {};
  const archiveEntries = [];
  for (const name of MANVI_OWNED_CONTRACTS) {
    const abs = path.join(contractsDir, name);
    if (!existsSync(abs)) {
      throw new Error(`missing canonical Manvi contract: contracts/${name}`);
    }
    const bytes = readFileSync(abs);
    files[name] = sha256Hex(bytes);
    archiveEntries.push({ name: `package/${name}`, data: bytes });
  }

  const sortedNames = Object.keys(files).sort();
  const schemaSha256 = files["serve.ops.schema.json"];
  const checksumsText = `${sortedNames.map((name) => `${files[name]}  ${name}`).join("\n")}\n`;
  const checksumsBytes = Buffer.from(checksumsText, "utf8");
  const checksumsSha256 = sha256Hex(checksumsBytes);

  const manifest = packageManifest({
    version,
    commit: resolvedCommit,
    schemaSha256,
    files,
    checksumsSha256,
  });

  archiveEntries.push({
    name: "package/package.json",
    data: Buffer.from(`${JSON.stringify(manifest, null, 2)}\n`, "utf8"),
  });
  archiveEntries.push({
    name: "package/index.mjs",
    data: Buffer.from(renderIndexMjs(sortedNames), "utf8"),
  });
  archiveEntries.push({
    name: "package/CHECKSUMS",
    data: checksumsBytes,
  });

  mkdirSync(outDir, { recursive: true });
  const tarballName = `manvi-contracts-${version}.tgz`;
  const tarballPath = path.join(outDir, tarballName);
  const tgzBytes = buildDeterministicTgz(archiveEntries);
  writeFileSync(tarballPath, tgzBytes);
  const tarballSha256 = sha256Hex(tgzBytes);

  return {
    name: "@bharathvbcr/manvi-contracts",
    version,
    commit: resolvedCommit,
    tarballPath,
    tarballName,
    tarballSha256,
    schemaSha256,
    checksumsSha256,
    files: manifest.manvi.files,
  };
}

function parseArgs(argv) {
  const opts = {
    root: DEFAULT_ROOT,
    version: "",
    commit: "",
    outDir: path.join(DEFAULT_ROOT, "dist"),
  };
  for (let i = 0; i < argv.length; i++) {
    switch (argv[i]) {
      case "--root":
        opts.root = path.resolve(argv[++i] ?? "");
        break;
      case "--version":
        opts.version = (argv[++i] ?? "").replace(/^v/, "");
        break;
      case "--commit":
        opts.commit = argv[++i] ?? "";
        break;
      case "--out-dir":
        opts.outDir = path.resolve(argv[++i] ?? "");
        break;
      default:
        throw new Error(`unknown argument: ${argv[i]}`);
    }
  }
  if (!opts.version) {
    throw new Error("missing required --version argument");
  }
  return opts;
}

if (process.argv[1] && existsSync(process.argv[1]) && realpathSync(process.argv[1]) === realpathSync(fileURLToPath(import.meta.url))) {
  try {
    const result = packContracts(parseArgs(process.argv.slice(2)));
    process.stdout.write(`${JSON.stringify(result, null, 2)}\n`);
  } catch (err) {
    process.stderr.write(`pack-contracts-package: ${err instanceof Error ? err.message : String(err)}\n`);
    process.exit(1);
  }
}
