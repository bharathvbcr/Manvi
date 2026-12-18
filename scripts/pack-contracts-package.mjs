#!/usr/bin/env node
/**
 * Build a versioned `@bharathvbcr/manvi-contracts` npm/bun tarball containing
 * Manvi's `contracts/serve.ops.schema.json` and `contracts/CHECKSUMS`.
 *
 * Downstream consumers (Waylode/GitPulse) install this versioned package
 * instead of manually copying `serve.ops.schema.json` into their repo.
 *
 * Usage:
 *   node scripts/pack-contracts-package.mjs --version 0.0.5 [--commit <sha40>] [--out-dir dist]
 */
import { createHash } from "node:crypto";
import { execFileSync } from "node:child_process";
import { copyFileSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const DEFAULT_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const SEMVER_RE = /^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$/;

export function packageManifest({ version, commit, schemaSha256 }) {
  if (!SEMVER_RE.test(version)) {
    throw new Error(`invalid package version: ${JSON.stringify(version)}`);
  }
  return {
    name: "@bharathvbcr/manvi-contracts",
    version,
    description: "Versioned Manvi JSON-RPC serve contract schemas (serve.ops.schema.json)",
    license: "MIT OR Apache-2.0",
    type: "module",
    repository: {
      type: "git",
      url: "https://github.com/bharathvbcr/Manvi.git",
      directory: "contracts",
    },
    exports: {
      ".": "./index.mjs",
      "./serve.ops.schema.json": "./serve.ops.schema.json",
      "./CHECKSUMS": "./CHECKSUMS",
    },
    files: ["index.mjs", "serve.ops.schema.json", "CHECKSUMS"],
    manvi: {
      commit: commit || null,
      serve_ops_schema_sha256: schemaSha256,
    },
  };
}

export function packContracts({ root = DEFAULT_ROOT, version, commit = "", outDir }) {
  const schemaPath = path.join(root, "contracts", "serve.ops.schema.json");
  const checksumsPath = path.join(root, "contracts", "CHECKSUMS");
  const schemaBytes = readFileSync(schemaPath);
  const schemaSha256 = createHash("sha256").update(schemaBytes).digest("hex");

  const resolvedCommit =
    commit ||
    execFileSync("git", ["-C", root, "rev-parse", "HEAD"], { encoding: "utf8" }).trim();

  const stageParent = mkdtempSync(path.join(tmpdir(), "manvi-contracts-pack-"));
  try {
    const pkgDir = path.join(stageParent, "package");
    mkdirSync(pkgDir, { recursive: true });
    writeFileSync(
      path.join(pkgDir, "package.json"),
      `${JSON.stringify(packageManifest({ version, commit: resolvedCommit, schemaSha256 }), null, 2)}\n`,
      "utf8",
    );
    writeFileSync(
      path.join(pkgDir, "index.mjs"),
      [
        'import { readFileSync } from "node:fs";',
        'import path from "node:path";',
        'import { fileURLToPath } from "node:url";',
        "",
        "const DIR = path.dirname(fileURLToPath(import.meta.url));",
        'export const SERVE_OPS_SCHEMA_PATH = path.join(DIR, "serve.ops.schema.json");',
        "export function readServeOpsSchemaText() {",
        '  return readFileSync(SERVE_OPS_SCHEMA_PATH, "utf8");',
        "}",
        "export function readServeOpsSchema() {",
        "  return JSON.parse(readServeOpsSchemaText());",
        "}",
        "",
      ].join("\n"),
      "utf8",
    );
    copyFileSync(schemaPath, path.join(pkgDir, "serve.ops.schema.json"));
    copyFileSync(checksumsPath, path.join(pkgDir, "CHECKSUMS"));

    mkdirSync(outDir, { recursive: true });
    const tarballName = `manvi-contracts-${version}.tgz`;
    const tarballPath = path.join(outDir, tarballName);
    execFileSync("tar", ["-czf", tarballPath, "-C", stageParent, "package"]);
    const tarballSha256 = createHash("sha256").update(readFileSync(tarballPath)).digest("hex");
    return {
      name: "@bharathvbcr/manvi-contracts",
      version,
      commit: resolvedCommit,
      tarballPath,
      tarballName,
      tarballSha256,
      schemaSha256,
    };
  } finally {
    rmSync(stageParent, { recursive: true, force: true });
  }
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

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  try {
    const result = packContracts(parseArgs(process.argv.slice(2)));
    process.stdout.write(`${JSON.stringify(result, null, 2)}\n`);
  } catch (err) {
    process.stderr.write(`pack-contracts-package: ${err instanceof Error ? err.message : String(err)}\n`);
    process.exit(1);
  }
}
