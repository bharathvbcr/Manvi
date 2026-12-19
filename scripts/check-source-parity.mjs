#!/usr/bin/env node
/**
 * Read-only source-parity gate for Manvi CI and local verification.
 *
 * Verifies without requiring installed binaries:
 * 1. `contracts/serve.ops.schema.json` SHA-256 matches `contracts/CHECKSUMS`
 *    and `manvi/serve/contract_digest.go`.
 * 2. `scripts/module-pins.txt` and `manvi/go.mod` agree on the pinned DevCouncil
 *    commit (via `goModPinProblems`).
 * 3. The pinned `../DevCouncil` checkout's `protocols/schema-versions/v1.json`
 *    matches its owning Rust constants (including `csr_graph_version` and
 *    `resolution_reuse_epoch`).
 * 4. When a sibling Waylode/GitPulse checkout is present, its copy of
 *    `contracts/serve.ops.schema.json` matches Manvi's byte for byte.
 */
import { createHash } from "node:crypto";
import { existsSync, readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { goModPinProblems } from "./check-release.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

function sha256File(filePath) {
  return createHash("sha256").update(readFileSync(filePath)).digest("hex");
}

function readRustIntOrStrConst(text, name) {
  const re = new RegExp(
    String.raw`pub const ${name}:\s*(?:[iu](?:8|16|32|64|size)\s*=\s*(\d+)|&(?:'static\s+)?str\s*=\s*"(\d+)")\s*;`,
  );
  const m = re.exec(text);
  if (!m) return null;
  return Number(m[1] ?? m[2]);
}

function checkServeContractDigest(root) {
  const errors = [];
  const contractFile = path.join(root, "contracts", "serve.ops.schema.json");
  const checksumsFile = path.join(root, "contracts", "CHECKSUMS");
  const digestGoFile = path.join(root, "manvi", "serve", "contract_digest.go");

  if (!existsSync(contractFile)) {
    return { errors: [`missing ${contractFile}`], digest: null };
  }
  const digest = sha256File(contractFile);

  if (!existsSync(checksumsFile)) {
    errors.push(`missing ${checksumsFile}`);
  } else {
    const line = readFileSync(checksumsFile, "utf8")
      .split(/\r?\n/)
      .find((l) => l.trim().endsWith("  serve.ops.schema.json"));
    const recorded = line?.trim().split(/\s+/)[0];
    if (recorded !== digest) {
      errors.push(`contracts/CHECKSUMS has ${recorded ?? "none"} for serve.ops.schema.json, expected ${digest}`);
    }
  }

  if (!existsSync(digestGoFile)) {
    errors.push(`missing ${digestGoFile}`);
  } else {
    const m = /compiledContractDigest\s*=\s*"([0-9a-f]{64})"/.exec(readFileSync(digestGoFile, "utf8"));
    if (!m || m[1] !== digest) {
      errors.push(`manvi/serve/contract_digest.go has ${m?.[1] ?? "none"}, expected ${digest}`);
    }
  }

  return { errors, digest };
}

function checkDevCouncilManifest(devcouncilRoot) {
  const errors = [];
  const manifestPath = path.join(devcouncilRoot, "protocols", "schema-versions", "v1.json");
  if (!existsSync(manifestPath)) {
    return [`missing ${manifestPath}`];
  }
  const v1 = JSON.parse(readFileSync(manifestPath, "utf8"));
  const checks = [
    ["devmap_store.current_schema_version", v1?.devmap_store?.current_schema_version, "rust/devmap-store/src/schema.rs", "CURRENT_SCHEMA_VERSION"],
    ["devmap_store.min_reader_schema_version", v1?.devmap_store?.min_reader_schema_version, "rust/devmap-store/src/schema.rs", "MIN_READER_SCHEMA_VERSION"],
    ["devmap_formats.extraction_schema_version", v1?.devmap_formats?.extraction_schema_version, "rust/devmap-extract/src/cache.rs", "EXTRACTION_SCHEMA_VERSION"],
    ["devmap_formats.code_graph_schema_version", v1?.devmap_formats?.code_graph_schema_version, "rust/devmap-query/src/code_graph.rs", "CODE_GRAPH_SCHEMA_VERSION"],
    ["devmap_formats.resolution_reuse_epoch", v1?.devmap_formats?.resolution_reuse_epoch, "rust/devmap-resolve/src/resolver/resolve_all.rs", "RESOLUTION_REUSE_EPOCH"],
    ["devmap_formats.stack_lease_format", v1?.devmap_formats?.stack_lease_format, "rust/devmap-query/src/stacked.rs", "STACK_FORMAT_VERSION"],
    ["devmap_formats.host_contract_version", v1?.devmap_formats?.host_contract_version, "rust/devmap-query/src/contract.rs", "HOST_CONTRACT_VERSION"],
    ["devmap_formats.csr_graph_version", v1?.devmap_formats?.csr_graph_version, "rust/devmap-store/src/csr/graph.rs", "DC_GRAPH_VERSION"],
    ["dc_store.schema_version", v1?.dc_store?.schema_version, "rust/dc-store/src/lib.rs", "SCHEMA_VERSION"],
    ["dc_store.workbench_schema", v1?.dc_store?.workbench_schema, "rust/dc-store/src/workbench/mod.rs", "WORKBENCH_SCHEMA"],
  ];

  for (const [label, manifestVal, relFile, constant] of checks) {
    const expected = Number(manifestVal);
    if (!Number.isSafeInteger(expected) || expected <= 0) {
      errors.push(`v1.json ${label} is missing or non-numeric (${JSON.stringify(manifestVal)})`);
      continue;
    }
    const full = path.join(devcouncilRoot, relFile);
    if (!existsSync(full)) {
      errors.push(`missing ${full} for ${label}`);
      continue;
    }
    const actual = readRustIntOrStrConst(readFileSync(full, "utf8"), constant);
    if (actual !== expected) {
      errors.push(`${label}: v1.json has ${expected}, ${relFile} ${constant} has ${actual}`);
    }
  }
  return errors;
}

export function runSourceParity(root = REPO_ROOT, env = process.env) {
  const errors = [];
  errors.push(...goModPinProblems(root));

  const { errors: contractErrors, digest } = checkServeContractDigest(root);
  errors.push(...contractErrors);

  const devcouncilRoot = env.MANVI_DEVCOUNCIL_ROOT ?? env.WAYLODE_DEVCOUNCIL_ROOT ?? path.resolve(root, "..", "DevCouncil");
  if (!existsSync(devcouncilRoot)) {
    errors.push(`DevCouncil checkout not found at ${devcouncilRoot}; run scripts/fetch-modules.sh`);
  } else {
    errors.push(...checkDevCouncilManifest(devcouncilRoot));
  }

  const waylodeRoot = env.WAYLODE_ROOT ?? env.GITPULSE_ROOT ?? path.resolve(root, "..", "GitPulse");
  let waylodeChecked = false;
  if (existsSync(path.join(waylodeRoot, "contracts", "serve.ops.schema.json"))) {
    waylodeChecked = true;
    const waylodeDigest = sha256File(path.join(waylodeRoot, "contracts", "serve.ops.schema.json"));
    if (digest && waylodeDigest !== digest) {
      errors.push(`Waylode contracts/serve.ops.schema.json (${waylodeDigest.slice(0, 12)}) differs from Manvi (${digest.slice(0, 12)})`);
    }
  }

  return {
    ok: errors.length === 0,
    contract_digest: digest,
    devcouncil: devcouncilRoot,
    waylode_checked: waylodeChecked,
    errors,
  };
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const json = process.argv.includes("--json");
  const result = runSourceParity();
  if (json) {
    console.log(JSON.stringify(result));
  } else if (result.ok) {
    console.log(`OK: source parity passed (serve.ops.schema.json sha256=${result.contract_digest})`);
  } else {
    for (const err of result.errors) console.error(`FAIL: ${err}`);
  }
  process.exit(result.ok ? 0 : 1);
}
