#!/usr/bin/env node
/**
 * Digest-verified loader and integrity verifier for pinned contract packages
 * under `contracts/packages/contracts.lock.json` in Manvi.
 */
import { createHash } from "node:crypto";
import { execFileSync } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, renameSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const SHA256_RE = /^[0-9a-f]{64}$/;

export const PACKAGES_DIR_REL = path.join("contracts", "packages");
export const LOCKFILE_REL = path.join(PACKAGES_DIR_REL, "contracts.lock.json");

export function sha256Hex(bytes) {
  return createHash("sha256").update(bytes).digest("hex");
}

export function sha256File(filePath) {
  return sha256Hex(readFileSync(filePath));
}

export function parseChecksumsText(text) {
  const map = new Map();
  const lines = text.replace(/\r?\n$/, "").split(/\r?\n/).filter((line) => line.length > 0);
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];
    const idx = line.indexOf("  ");
    const digest = idx === 64 ? line.slice(0, 64) : "";
    const name = idx === 64 ? line.slice(66) : "";
    if (!SHA256_RE.test(digest) || !name) {
      throw new Error(`CHECKSUMS line ${i + 1} is malformed: ${JSON.stringify(line)}`);
    }
    if (map.has(name)) {
      throw new Error(`CHECKSUMS lists ${name} more than once`);
    }
    map.set(name, digest);
  }
  return map;
}

export function readContractLock(repoRoot = REPO_ROOT) {
  const lockPath = path.join(repoRoot, LOCKFILE_REL);
  if (!existsSync(lockPath)) {
    throw new Error(`missing contract lockfile: ${LOCKFILE_REL}`);
  }
  const parsed = JSON.parse(readFileSync(lockPath, "utf8"));
  if (!parsed || parsed.version !== 1 || !parsed.packages || typeof parsed.packages !== "object") {
    throw new Error(`invalid contract lockfile schema: ${LOCKFILE_REL}`);
  }
  return parsed;
}

export function ensureExtractedPackage(pkgName, repoRoot = REPO_ROOT, opts = {}) {
  const lock = readContractLock(repoRoot);
  const entry = lock.packages[pkgName];
  if (!entry) {
    throw new Error(`package ${pkgName} is not pinned in ${LOCKFILE_REL}`);
  }
  if (!SHA256_RE.test(entry.tarball_sha256) || !SHA256_RE.test(entry.checksums_sha256)) {
    throw new Error(`invalid digest in ${LOCKFILE_REL} for ${pkgName}`);
  }

  const tarballPath = path.join(repoRoot, PACKAGES_DIR_REL, entry.tarball);
  if (!existsSync(tarballPath)) {
    throw new Error(`missing locked tarball for ${pkgName}: ${path.join(PACKAGES_DIR_REL, entry.tarball)}`);
  }
  const actualTarballSha = sha256File(tarballPath);
  if (actualTarballSha !== entry.tarball_sha256) {
    throw new Error(
      `tarball SHA-256 mismatch for ${pkgName}: expected ${entry.tarball_sha256}, got ${actualTarballSha}`,
    );
  }

  const cacheRoot = opts.cacheRoot ?? path.join(tmpdir(), "manvi-contracts-cache");
  const extractRoot = path.join(cacheRoot, entry.tarball_sha256);
  const pkgDir = path.join(extractRoot, "package");

  if (!existsSync(path.join(pkgDir, "CHECKSUMS"))) {
    mkdirSync(cacheRoot, { recursive: true });
    const stage = mkdtempSync(path.join(cacheRoot, `.stage-${entry.tarball_sha256.slice(0, 12)}-`));
    try {
      execFileSync("tar", ["-xzf", tarballPath, "-C", stage]);
      try {
        renameSync(stage, extractRoot);
      } catch {
        rmSync(stage, { recursive: true, force: true });
      }
    } catch (err) {
      rmSync(stage, { recursive: true, force: true });
      throw err;
    }
  }

  const checksumsBytes = readFileSync(path.join(pkgDir, "CHECKSUMS"));
  const actualChecksumsSha = sha256Hex(checksumsBytes);
  if (actualChecksumsSha !== entry.checksums_sha256) {
    throw new Error(
      `CHECKSUMS SHA-256 mismatch for ${pkgName}: expected ${entry.checksums_sha256}, got ${actualChecksumsSha}`,
    );
  }

  const checksums = parseChecksumsText(checksumsBytes.toString("utf8"));
  for (const [rel, expectedSha] of checksums.entries()) {
    const filePath = path.join(pkgDir, rel);
    if (!existsSync(filePath)) {
      throw new Error(`extracted package ${pkgName} is missing ${rel}`);
    }
    if (sha256File(filePath) !== expectedSha) {
      throw new Error(`extracted file ${pkgName}:${rel} failed CHECKSUMS verification`);
    }
  }

  for (const [rel, spec] of Object.entries(entry.files)) {
    const pkgSha = checksums.get(rel);
    if (!pkgSha || pkgSha !== spec.sha256) {
      throw new Error(`lockfile digest mismatch for ${pkgName}:${rel}`);
    }
  }

  return { pkgDir, entry, checksums };
}

export function loadContractText(pkgName, relPath, repoRoot = REPO_ROOT, opts = {}) {
  const { pkgDir, entry } = ensureExtractedPackage(pkgName, repoRoot, opts);
  const spec = entry.files[relPath];
  if (!spec) {
    throw new Error(`unpinned contract file requested: ${pkgName}:${relPath}`);
  }
  const bytes = readFileSync(path.join(pkgDir, relPath));
  const actualSha = sha256Hex(bytes);
  if (actualSha !== spec.sha256) {
    throw new Error(`digest mismatch reading ${pkgName}:${relPath}`);
  }
  return bytes.toString("utf8");
}

export function loadContractJson(pkgName, relPath, repoRoot = REPO_ROOT, opts = {}) {
  return JSON.parse(loadContractText(pkgName, relPath, repoRoot, opts));
}

export function verifyPinnedConsumer(repoRoot = REPO_ROOT, opts = {}) {
  const errors = [];
  let verifiedFiles = 0;
  let lock;
  try {
    lock = readContractLock(repoRoot);
  } catch (err) {
    return { ok: false, errors: [err instanceof Error ? err.message : String(err)], verifiedFiles: 0 };
  }

  for (const [pkgName, entry] of Object.entries(lock.packages)) {
    try {
      ensureExtractedPackage(pkgName, repoRoot, opts);
    } catch (err) {
      errors.push(`${pkgName}: ${err instanceof Error ? err.message : String(err)}`);
      continue;
    }
    for (const [rel, spec] of Object.entries(entry.files)) {
      verifiedFiles += 1;
      if (!spec.consumer_path) continue;
      const consumerAbs = path.join(repoRoot, spec.consumer_path);
      if (!existsSync(consumerAbs)) {
        errors.push(`${spec.consumer_path} is missing (pinned from ${pkgName}:${rel})`);
        continue;
      }
      const actual = sha256File(consumerAbs);
      if (actual !== spec.sha256) {
        errors.push(
          `${spec.consumer_path} was altered or drifted from pinned ${pkgName}:${rel} (expected ${spec.sha256.slice(0, 12)}, got ${actual.slice(0, 12)})`,
        );
      }
    }
  }

  return { ok: errors.length === 0, errors, verifiedFiles };
}
