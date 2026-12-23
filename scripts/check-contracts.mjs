#!/usr/bin/env node
/**
 * Self-contained shared contracts conformance check for Manvi.
 *
 * Verifies without requiring sibling checkouts:
 * 1. `packages/shared-contracts/manifest.json` SHA-256 integrity for all contract files and bundle digest.
 * 2. `contracts/serve.ops.schema.json` matches `packages/shared-contracts/serve.ops.schema.json` byte-for-byte.
 * 3. `manvi/serve/contract_manifest.json` matches `packages/shared-contracts/manifest.json` byte-for-byte.
 * 4. `manvi/serve/protocol.go` declares `contract_package_version` and `contract_manifest_digest` on `HelloResult`.
 * 5. `manvi/serve/server.go` populates `ContractPackageVersion` and `ContractManifestDigest` in `hello`.
 */
import { existsSync, readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { verifyManifest, verifyReleaseTrainManifest } from "../packages/shared-contracts/index.mjs";

const DEFAULT_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

/**
 * @param {string} [root]
 * @returns {{ ok: boolean, version: string, digest: string, errors: string[] }}
 */
export function checkContracts(root = DEFAULT_ROOT) {
  const pkgDir = path.join(root, "packages", "shared-contracts");
  const errors = [];

  if (!existsSync(path.join(pkgDir, "manifest.json"))) {
    return { ok: false, version: "", digest: "", errors: [`missing ${path.join(pkgDir, "manifest.json")}`] };
  }

  const manifestResult = verifyManifest(pkgDir);
  errors.push(...manifestResult.errors);

  const pkgServe = path.join(pkgDir, "serve.ops.schema.json");
  const repoServe = path.join(root, "contracts", "serve.ops.schema.json");
  if (!existsSync(repoServe)) {
    errors.push(`missing ${repoServe}`);
  } else if (readFileSync(repoServe, "utf8") !== readFileSync(pkgServe, "utf8")) {
    errors.push("contracts/serve.ops.schema.json differs from packages/shared-contracts/serve.ops.schema.json");
  }

  const pkgManifest = path.join(pkgDir, "manifest.json");
  const embeddedManifest = path.join(root, "manvi", "serve", "contract_manifest.json");
  if (!existsSync(embeddedManifest)) {
    errors.push(`missing ${embeddedManifest}`);
  } else if (readFileSync(embeddedManifest, "utf8") !== readFileSync(pkgManifest, "utf8")) {
    errors.push("manvi/serve/contract_manifest.json differs from packages/shared-contracts/manifest.json");
  }

  const pkgSchemaV1 = path.join(pkgDir, "schema-versions", "v1.json");
  const embeddedSchemaV1 = path.join(root, "manvi", "serve", "schema_versions_v1.json");
  if (!existsSync(embeddedSchemaV1)) {
    errors.push(`missing ${embeddedSchemaV1}`);
  } else if (readFileSync(embeddedSchemaV1, "utf8") !== readFileSync(pkgSchemaV1, "utf8")) {
    errors.push("manvi/serve/schema_versions_v1.json differs from packages/shared-contracts/schema-versions/v1.json");
  }

  const repoSchemaV1 = path.join(root, "protocols", "schema-versions", "v1.json");
  if (!existsSync(repoSchemaV1)) {
    errors.push(`missing ${repoSchemaV1}`);
  } else if (readFileSync(repoSchemaV1, "utf8") !== readFileSync(pkgSchemaV1, "utf8")) {
    errors.push("protocols/schema-versions/v1.json differs from packages/shared-contracts/schema-versions/v1.json");
  }

  const releaseTrainResult = verifyReleaseTrainManifest(pkgDir, {
    repoReleaseTrainPath: path.join(root, "protocols", "release-train", "v1.json"),
  });
  errors.push(...releaseTrainResult.errors);

  const protocolPath = path.join(root, "manvi", "serve", "protocol.go");
  if (!existsSync(protocolPath)) {
    errors.push(`missing ${protocolPath}`);
  } else {
    const protocolSrc = readFileSync(protocolPath, "utf8");
    if (!protocolSrc.includes('`json:"contract_package_version,omitempty"`')) {
      errors.push('manvi/serve/protocol.go HelloResult missing json:"contract_package_version,omitempty"');
    }
    if (!protocolSrc.includes('`json:"contract_manifest_digest,omitempty"`')) {
      errors.push('manvi/serve/protocol.go HelloResult missing json:"contract_manifest_digest,omitempty"');
    }
  }

  const serverPath = path.join(root, "manvi", "serve", "server.go");
  if (!existsSync(serverPath)) {
    errors.push(`missing ${serverPath}`);
  } else {
    const serverSrc = readFileSync(serverPath, "utf8");
    if (!serverSrc.includes("ContractPackageVersion:")) {
      errors.push("manvi/serve/server.go hello does not populate ContractPackageVersion");
    }
    if (!serverSrc.includes("ContractManifestDigest:")) {
      errors.push("manvi/serve/server.go hello does not populate ContractManifestDigest");
    }
  }

  const compatPath = path.join(root, "manvi", "cmd", "manvi", "compat.go");
  if (!existsSync(compatPath)) {
    errors.push(`missing ${compatPath}`);
  } else {
    const compatSrc = readFileSync(compatPath, "utf8");
    if (!/\bvar\s+compatManifestDigest\s*=\s*serve\.CompatManifestDigest\b/.test(compatSrc)) {
      errors.push(
        "manvi/cmd/manvi/compat.go must derive compatManifestDigest from serve.CompatManifestDigest instead of hardcoding a hex digest",
      );
    }
    if (/\bcompatManifestDigest\s*=\s*"[0-9a-fA-F]{64}"/.test(compatSrc)) {
      errors.push("manvi/cmd/manvi/compat.go must not hardcode a 64-hex compatManifestDigest literal");
    }
  }

  return {
    ok: errors.length === 0,
    version: manifestResult.version,
    digest: manifestResult.digest,
    errors,
  };
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const json = process.argv.includes("--json");
  const res = checkContracts();
  if (json) {
    process.stdout.write(`${JSON.stringify(res, null, 2)}\n`);
  } else if (res.ok) {
    console.log(`OK: @bharathvbcr/shared-contracts@${res.version} (${res.digest.slice(0, 12)}) verified`);
  } else {
    console.error(`FAIL: shared contracts check failed (${res.errors.length} error(s)):`);
    for (const err of res.errors) console.error(`  - ${err}`);
  }
  process.exit(res.ok ? 0 : 1);
}
