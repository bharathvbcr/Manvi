import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";
import { runSourceParity } from "./check-source-parity.mjs";

const SCRIPT_PATH = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "check-source-parity.mjs");

const DEFAULT_SERVE_CONTRACT = `${JSON.stringify({ version: 1, ops: ["hello", "status"] }, null, 2)}\n`;
const DEFAULT_DEVMAP_MCP = `${JSON.stringify({ version: 1, tools: ["devmap_query"] }, null, 2)}\n`;
const DEFAULT_SCHEMA_V1 = `${JSON.stringify(
  {
    devmap_store: {
      current_schema_version: 49,
      min_reader_schema_version: 49,
    },
    devmap_formats: {
      extraction_schema_version: 161,
      code_graph_schema_version: 5,
      resolution_reuse_epoch: 53,
      stack_lease_format: 2,
      host_contract_version: 3,
      csr_graph_version: 4,
    },
    dc_store: {
      schema_version: 12,
      workbench_schema: 19,
    },
  },
  null,
  2,
)}\n`;

function sha256(content) {
  return createHash("sha256").update(content).digest("hex");
}

function writeFile(filePath, content) {
  mkdirSync(path.dirname(filePath), { recursive: true });
  writeFileSync(filePath, content);
}

function makeWorkspace(overrides = {}) {
  const base = mkdtempSync(path.join(tmpdir(), "manvi-source-parity-"));
  const manviRoot = path.join(base, "Manvi");
  const devcouncilRoot = path.join(base, "DevCouncil");
  const waylodeRoot = path.join(base, "WayLode");

  const serveContract = overrides.manviServeContract ?? DEFAULT_SERVE_CONTRACT;
  const serveDigest = sha256(serveContract);
  const schemaV1 = overrides.devcouncilSchemaV1 ?? DEFAULT_SCHEMA_V1;
  const devmapMcp = overrides.devcouncilDevmapMcp ?? DEFAULT_DEVMAP_MCP;

  // Manvi files
  writeFile(
    path.join(manviRoot, "scripts", "module-pins.txt"),
    "DevCouncil\thttps://github.com/bharathvbcr/DevCouncil.git\tfa5d6b728a7d943bf813d939892f1541bd13deef\n" +
      "gusset\thttps://github.com/bharathvbcr/gusset.git\t4bf426aeaa18a3f70908b87f7385835be553bd9a\n",
  );
  writeFile(
    path.join(manviRoot, "manvi", "go.mod"),
    "module github.com/bharathvbcr/Manvi/manvi\n\ngo 1.27.0\n\ntoolchain go1.27.5\n\nrequire (\n" +
      "\tgithub.com/bharathvbcr/DevCouncil/backend/go_orchestrator v0.0.0-20261219150459-fa5d6b728a7d\n" +
      "\tgithub.com/bharathvbcr/gusset v0.0.4-0.20261205023559-4bf426aeaa18\n)\n",
  );
  writeFile(path.join(manviRoot, "contracts", "serve.ops.schema.json"), serveContract);
  writeFile(path.join(manviRoot, "contracts", "CHECKSUMS"), `${serveDigest}  serve.ops.schema.json\n`);
  writeFile(
    path.join(manviRoot, "manvi", "serve", "contract_digest.go"),
    `package serve\n\nconst compiledContractDigest = "${serveDigest}"\n`,
  );

  const manviSchemaV1 = overrides.manviSchemaV1 ?? schemaV1;
  writeFile(
    path.join(manviRoot, "protocols", "schema-versions", "v1.json"),
    overrides.manviProtocolsSchemaV1 ?? manviSchemaV1,
  );
  writeFile(
    path.join(manviRoot, "manvi", "serve", "schema_versions_v1.json"),
    overrides.manviServeSchemaV1 ?? manviSchemaV1,
  );
  writeFile(
    path.join(manviRoot, "packages", "shared-contracts", "schema-versions", "v1.json"),
    overrides.manviSharedSchemaV1 ?? manviSchemaV1,
  );
  writeFile(
    path.join(manviRoot, "contracts", "devmap.mcp.schema.json"),
    overrides.manviDevmapMcp ?? devmapMcp,
  );

  // DevCouncil files
  writeFile(path.join(devcouncilRoot, "protocols", "schema-versions", "v1.json"), schemaV1);
  writeFile(
    path.join(devcouncilRoot, "rust", "devmap-store", "src", "schema.rs"),
    "pub const CURRENT_SCHEMA_VERSION: i64 = 49;\npub const MIN_READER_SCHEMA_VERSION: i64 = 49;\n",
  );
  writeFile(
    path.join(devcouncilRoot, "rust", "devmap-extract", "src", "cache.rs"),
    "pub const EXTRACTION_SCHEMA_VERSION: u32 = 161;\n",
  );
  writeFile(
    path.join(devcouncilRoot, "rust", "devmap-query", "src", "code_graph.rs"),
    "pub const CODE_GRAPH_SCHEMA_VERSION: u32 = 5;\n",
  );
  writeFile(
    path.join(devcouncilRoot, "rust", "devmap-resolve", "src", "resolver", "resolve_all.rs"),
    "pub const RESOLUTION_REUSE_EPOCH: u32 = 53;\n",
  );
  writeFile(
    path.join(devcouncilRoot, "rust", "devmap-query", "src", "stacked.rs"),
    "pub const STACK_FORMAT_VERSION: u32 = 2;\n",
  );
  writeFile(
    path.join(devcouncilRoot, "rust", "devmap-query", "src", "contract.rs"),
    "pub const HOST_CONTRACT_VERSION: u32 = 3;\n",
  );
  writeFile(
    path.join(devcouncilRoot, "rust", "devmap-store", "src", "csr", "graph.rs"),
    "pub const DC_GRAPH_VERSION: u32 = 4;\n",
  );
  writeFile(
    path.join(devcouncilRoot, "rust", "dc-store", "src", "lib.rs"),
    "pub const SCHEMA_VERSION: i64 = 12;\n",
  );
  writeFile(
    path.join(devcouncilRoot, "rust", "dc-store", "src", "workbench", "mod.rs"),
    'pub const WORKBENCH_SCHEMA: &str = "19";\n',
  );
  writeFile(path.join(devcouncilRoot, "backend", "contracts", "devmap.mcp.schema.json"), devmapMcp);

  // WayLode files (created unless explicitly omitted)
  if (overrides.includeWaylode !== false) {
    mkdirSync(waylodeRoot, { recursive: true });
    if (overrides.includeWaylodeContract !== false) {
      writeFile(
        path.join(waylodeRoot, "packages", "shared-contracts", "serve.ops.schema.json"),
        overrides.waylodeServeContract ?? serveContract,
      );
    }
  }

  return { base, manviRoot, devcouncilRoot, waylodeRoot };
}

describe("check-source-parity", () => {
  it("passes with waylode_checked=true when ../WayLode and ../DevCouncil contracts match", () => {
    const ws = makeWorkspace();
    try {
      const res = runSourceParity(ws.manviRoot, {}, { requireWaylode: true });
      assert.equal(res.ok, true, res.errors.join("\n"));
      assert.equal(res.waylode_checked, true);
      assert.deepEqual(res.errors, []);
    } finally {
      rmSync(ws.base, { recursive: true, force: true });
    }
  });

  it("resolves waylodeRoot from WAYLODE_ROOT, then GITPULSE_ROOT, then ../WayLode, falling back to ../GitPulse only when ../WayLode is absent", () => {
    const ws = makeWorkspace({ includeWaylode: false });
    try {
      const gitpulseDir = path.join(ws.base, "GitPulse");
      writeFile(
        path.join(gitpulseDir, "packages", "shared-contracts", "serve.ops.schema.json"),
        DEFAULT_SERVE_CONTRACT,
      );

      // Fallback to ../GitPulse when ../WayLode does not exist
      const fallbackRes = runSourceParity(ws.manviRoot, {});
      assert.equal(fallbackRes.ok, true, fallbackRes.errors.join("\n"));
      assert.equal(fallbackRes.waylode_checked, true);

      // Prefer ../WayLode over ../GitPulse when ../WayLode exists
      writeFile(
        path.join(ws.waylodeRoot, "packages", "shared-contracts", "serve.ops.schema.json"),
        '{"version":1,"ops":["drifted"]}\n',
      );
      const preferWaylodeRes = runSourceParity(ws.manviRoot, {});
      assert.equal(preferWaylodeRes.ok, false);
      assert.equal(preferWaylodeRes.waylode_checked, true);
      assert.match(preferWaylodeRes.errors.join("\n"), /packages\/shared-contracts\/serve\.ops\.schema\.json/);

      // GITPULSE_ROOT overrides ../WayLode
      const gitpulseEnvRes = runSourceParity(ws.manviRoot, { GITPULSE_ROOT: gitpulseDir });
      assert.equal(gitpulseEnvRes.ok, true, gitpulseEnvRes.errors.join("\n"));
      assert.equal(gitpulseEnvRes.waylode_checked, true);

      // WAYLODE_ROOT overrides GITPULSE_ROOT
      const waylodeEnvRes = runSourceParity(ws.manviRoot, {
        WAYLODE_ROOT: ws.waylodeRoot,
        GITPULSE_ROOT: gitpulseDir,
      });
      assert.equal(waylodeEnvRes.ok, false);
      assert.equal(waylodeEnvRes.waylode_checked, true);
    } finally {
      rmSync(ws.base, { recursive: true, force: true });
    }
  });

  it("fails on WayLode packages/shared-contracts/serve.ops.schema.json drift", () => {
    const ws = makeWorkspace({
      waylodeServeContract: `${JSON.stringify({ version: 1, ops: ["hello", "drifted"] }, null, 2)}\n`,
    });
    try {
      const res = runSourceParity(ws.manviRoot, {});
      assert.equal(res.ok, false);
      assert.equal(res.waylode_checked, true);
      assert.match(res.errors.join("\n"), /packages\/shared-contracts\/serve\.ops\.schema\.json/);
    } finally {
      rmSync(ws.base, { recursive: true, force: true });
    }
  });

  it("fails explicitly when WayLode checkout exists without packages/shared-contracts/serve.ops.schema.json", () => {
    const ws = makeWorkspace({ includeWaylodeContract: false });
    try {
      // Even if the removed legacy path exists, missing packages/shared-contracts/serve.ops.schema.json must fail
      writeFile(path.join(ws.waylodeRoot, "contracts", "serve.ops.schema.json"), DEFAULT_SERVE_CONTRACT);
      const res = runSourceParity(ws.manviRoot, {});
      assert.equal(res.ok, false);
      assert.equal(res.waylode_checked, false);
      assert.match(res.errors.join("\n"), /packages\/shared-contracts\/serve\.ops\.schema\.json/);
    } finally {
      rmSync(ws.base, { recursive: true, force: true });
    }
  });

  it("reports waylode_checked=false when WayLode is absent, and fails closed under --require-waylode", () => {
    const ws = makeWorkspace({ includeWaylode: false });
    try {
      const optionalRes = runSourceParity(ws.manviRoot, {});
      assert.equal(optionalRes.ok, true, optionalRes.errors.join("\n"));
      assert.equal(optionalRes.waylode_checked, false);

      const requiredRes = runSourceParity(ws.manviRoot, {}, { requireWaylode: true });
      assert.equal(requiredRes.ok, false);
      assert.equal(requiredRes.waylode_checked, false);
      assert.match(requiredRes.errors.join("\n"), /WayLode/i);
    } finally {
      rmSync(ws.base, { recursive: true, force: true });
    }
  });

  it("fails when any Manvi schema-versions/v1.json mirror drifts from DevCouncil", () => {
    const drifted = DEFAULT_SCHEMA_V1.replace('"current_schema_version": 49', '"current_schema_version": 48');
    const ws = makeWorkspace({
      manviProtocolsSchemaV1: drifted,
      manviServeSchemaV1: drifted,
      manviSharedSchemaV1: drifted,
    });
    try {
      const res = runSourceParity(ws.manviRoot, {});
      assert.equal(res.ok, false);
      const joined = res.errors.join("\n");
      assert.match(joined, /protocols\/schema-versions\/v1\.json/);
      assert.match(joined, /manvi\/serve\/schema_versions_v1\.json/);
      assert.match(joined, /packages\/shared-contracts\/schema-versions\/v1\.json/);
    } finally {
      rmSync(ws.base, { recursive: true, force: true });
    }
  });

  it("fails when Manvi contracts/devmap.mcp.schema.json drifts from DevCouncil backend/contracts/devmap.mcp.schema.json", () => {
    const ws = makeWorkspace({
      manviDevmapMcp: `${JSON.stringify({ version: 1, tools: ["stale_tool"] }, null, 2)}\n`,
    });
    try {
      const res = runSourceParity(ws.manviRoot, {});
      assert.equal(res.ok, false);
      const joined = res.errors.join("\n");
      assert.match(joined, /contracts\/devmap\.mcp\.schema\.json/);
      assert.match(joined, /backend\/contracts\/devmap\.mcp\.schema\.json/);
    } finally {
      rmSync(ws.base, { recursive: true, force: true });
    }
  });

  it("CLI --require-waylode --json exits non-zero when WayLode is missing", () => {
    const missingWaylode = path.join(tmpdir(), `manvi-missing-waylode-${process.pid}-${Date.now()}`);
    const proc = spawnSync(process.execPath, [SCRIPT_PATH, "--require-waylode", "--json"], {
      encoding: "utf8",
      env: {
        ...process.env,
        WAYLODE_ROOT: missingWaylode,
      },
    });
    assert.notEqual(proc.status, 0);
    const parsed = JSON.parse(proc.stdout);
    assert.equal(parsed.ok, false);
    assert.equal(parsed.waylode_checked, false);
    assert.match(parsed.errors.join("\n"), /WayLode/i);
  });
});
