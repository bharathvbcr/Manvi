#!/usr/bin/env node
/**
 * Sync Manvi's patch-level Go pin (`manvi/go.mod`) when DevCouncil bumps its
 * Go patch version.
 *
 * Usage:
 *   node scripts/sync-go-pin.mjs --go-version 1.27.6 [--root DIR] [--dry-run]
 */
import { readFileSync, writeFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const DEFAULT_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const PATCH_VERSION_RE = /^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/;

/**
 * Validate Go patch version string (X.Y.Z).
 *
 * @param {string} version
 */
export function validateGoVersion(version) {
  if (typeof version !== "string" || !PATCH_VERSION_RE.test(version)) {
    throw new Error(`invalid Go patch version ${JSON.stringify(version)} (expected X.Y.Z)`);
  }
}

/**
 * Apply Go patch version update to manvi/go.mod.
 *
 * @param {object} opts
 * @param {string} [opts.root]
 * @param {string} opts.goVersion
 * @param {boolean} [opts.dryRun]
 * @returns {{ goVersion: string, updated: string[] }}
 */
export function applyGoPinSync({ root = DEFAULT_ROOT, goVersion, dryRun = false }) {
  validateGoVersion(goVersion);
  const rel = "manvi/go.mod";
  const filePath = path.join(root, rel);
  const text = readFileSync(filePath, "utf8");
  const re = /^(go\s+)(\S+)(\s*)$/m;
  if (!re.test(text)) {
    throw new Error(`could not locate go directive in ${rel}`);
  }
  const next = text.replace(re, `$1${goVersion}$3`);
  const updated = [];
  if (next !== text) {
    if (!dryRun) writeFileSync(filePath, next, "utf8");
    updated.push(rel);
  }
  return { goVersion, updated };
}

function main(argv) {
  let goVersion = "";
  let root = DEFAULT_ROOT;
  let dryRun = false;

  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg === "--go-version") {
      goVersion = argv[++i] ?? "";
    } else if (arg === "--root") {
      root = path.resolve(argv[++i] ?? "");
    } else if (arg === "--dry-run") {
      dryRun = true;
    } else {
      console.error(`sync-go-pin: unknown argument: ${arg}`);
      return 1;
    }
  }

  const summary = applyGoPinSync({ root, goVersion, dryRun });
  console.log(JSON.stringify(summary));
  return 0;
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  try {
    process.exit(main(process.argv.slice(2)));
  } catch (err) {
    console.error(`ERROR: ${err instanceof Error ? err.message : String(err)}`);
    process.exit(1);
  }
}
