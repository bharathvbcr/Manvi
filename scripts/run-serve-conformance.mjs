#!/usr/bin/env node
/**
 * Black-box NDJSON wire conformance runner for `manvi serve`.
 *
 * Usage:
 *   node scripts/run-serve-conformance.mjs --bin /path/to/manvi \
 *     [--cases contracts/serve.conformance.cases.json] \
 *     [--schema contracts/serve.ops.schema.json]
 *
 * Zero external dependencies so Manvi, Waylode, Jarvis, and Vani CI can run it
 * directly against any compiled `manvi` binary.
 */
import { spawn } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

function parseArgs(argv) {
  const args = {
    bin: process.env.MANVI_BIN || "",
    cases: path.join(REPO, "contracts", "serve.conformance.cases.json"),
    schema: path.join(REPO, "contracts", "serve.ops.schema.json"),
  };
  for (let i = 0; i < argv.length; i++) {
    if (argv[i] === "--bin" && argv[i + 1]) args.bin = argv[++i];
    else if (argv[i] === "--cases" && argv[i + 1]) args.cases = argv[++i];
    else if (argv[i] === "--schema" && argv[i + 1]) args.schema = argv[++i];
    else {
      console.error(`unknown argument: ${argv[i]}`);
      process.exit(2);
    }
  }
  if (!args.bin) {
    console.error("run-serve-conformance: --bin <manvi-binary> (or MANVI_BIN) is required");
    process.exit(2);
  }
  return args;
}

/**
 * Lightweight Draft 2020-12 JSON Schema validator for wire envelopes and payloads.
 */
export function validateSchema(schema, value, defs, loc = "$") {
  const errors = [];
  if (!schema || typeof schema !== "object") return errors;

  if (typeof schema.$ref === "string") {
    const prefix = "#/$defs/";
    if (!schema.$ref.startsWith(prefix)) {
      errors.push(`${loc}: unsupported $ref ${schema.$ref}`);
      return errors;
    }
    const target = defs?.[schema.$ref.slice(prefix.length)];
    if (!target) {
      errors.push(`${loc}: unresolved $ref ${schema.$ref}`);
      return errors;
    }
    return validateSchema(target, value, defs, loc);
  }

  if (Array.isArray(schema.anyOf)) {
    const matched = schema.anyOf.some((branch) => validateSchema(branch, value, defs, loc).length === 0);
    if (!matched) errors.push(`${loc}: value did not match any anyOf branch`);
    return errors;
  }

  if ("const" in schema && value !== schema.const) {
    errors.push(`${loc}: expected const ${JSON.stringify(schema.const)}, got ${JSON.stringify(value)}`);
  }

  if (Array.isArray(schema.enum)) {
    if (!schema.enum.includes(value)) {
      errors.push(`${loc}: value ${JSON.stringify(value)} is not in enum ${JSON.stringify(schema.enum)}`);
    }
  }

  if (schema.type !== undefined) {
    const types = Array.isArray(schema.type) ? schema.type : [schema.type];
    const ok = types.some((t) => {
      if (t === "null") return value === null;
      if (t === "boolean") return typeof value === "boolean";
      if (t === "string") return typeof value === "string";
      if (t === "number") return typeof value === "number" && Number.isFinite(value);
      if (t === "integer") return typeof value === "number" && Number.isInteger(value);
      if (t === "array") return Array.isArray(value);
      if (t === "object") return value !== null && typeof value === "object" && !Array.isArray(value);
      return false;
    });
    if (!ok) {
      errors.push(`${loc}: expected type ${JSON.stringify(types)}, got ${value === null ? "null" : Array.isArray(value) ? "array" : typeof value}`);
      return errors;
    }
  }

  if (value === null || value === undefined) return errors;

  if (Array.isArray(value) && schema.items) {
    for (let i = 0; i < value.length; i++) {
      errors.push(...validateSchema(schema.items, value[i], defs, `${loc}[${i}]`));
    }
  }

  if (typeof value === "object" && !Array.isArray(value)) {
    if (Array.isArray(schema.required)) {
      for (const req of schema.required) {
        if (!(req in value)) {
          errors.push(`${loc}: missing required property ${JSON.stringify(req)}`);
        }
      }
    }
    const props = schema.properties || {};
    for (const [k, v] of Object.entries(value)) {
      if (k in props) {
        errors.push(...validateSchema(props[k], v, defs, `${loc}.${k}`));
      } else if (schema.additionalProperties === false) {
        errors.push(`${loc}.${k}: additional property not allowed`);
      } else if (schema.additionalProperties && typeof schema.additionalProperties === "object") {
        errors.push(...validateSchema(schema.additionalProperties, v, defs, `${loc}.${k}`));
      }
    }
  }

  return errors;
}

function substituteRoot(obj, tempRoot) {
  return JSON.parse(JSON.stringify(obj).replaceAll("{{TEMP_ROOT}}", tempRoot));
}

function runSession(bin, lines) {
  return new Promise((resolve, reject) => {
    const child = spawn(bin, ["serve"], { stdio: ["pipe", "pipe", "pipe"] });
    let stdout = "";
    let stderr = "";
    child.stdout.setEncoding("utf8");
    child.stderr.setEncoding("utf8");
    child.stdout.on("data", (chunk) => (stdout += chunk));
    child.stderr.on("data", (chunk) => (stderr += chunk));
    child.on("error", reject);
    child.on("close", (code) => {
      if (code !== 0) {
        reject(new Error(`manvi serve exited ${code}: ${stderr.trim()}`));
        return;
      }
      const outLines = stdout
        .split("\n")
        .map((l) => l.trim())
        .filter(Boolean);
      resolve(outLines.map((l) => JSON.parse(l)));
    });
    for (const line of lines) {
      child.stdin.write(line + "\n");
    }
    child.stdin.end();
  });
}

async function main() {
  const args = parseArgs(process.argv.slice(2));
  const suite = JSON.parse(readFileSync(args.cases, "utf8"));
  const contract = JSON.parse(readFileSync(args.schema, "utf8"));
  const defs = contract.$defs || {};
  const tempRoot = mkdtempSync(path.join(tmpdir(), "manvi-conformance-"));

  try {
    // 1. Discover advertised ops via hello.
    const helloResps = await runSession(args.bin, [
      JSON.stringify({ id: "discover", op: "hello", params: { protocol: 1, host: "conformance-runner" } }),
    ]);
    if (helloResps.length !== 1 || !helloResps[0].ok) {
      throw new Error(`initial hello failed: ${JSON.stringify(helloResps)}`);
    }
    const advertisedOps = new Set(helloResps[0].result?.ops || []);

    const failures = [];
    let passed = 0;

    for (const tc of suite.cases) {
      const hasRequiredOp = !tc.requires_op || advertisedOps.has(tc.requires_op);
      const expectations = hasRequiredOp ? tc.expect : tc.expect_when_absent || tc.expect;

      let wireLines;
      if (Array.isArray(tc.raw_lines)) {
        wireLines = tc.raw_lines;
      } else {
        const reqs = substituteRoot(tc.requests, tempRoot);
        if (!tc.negative_params && hasRequiredOp && contract.operations?.[tc.op]) {
          for (const req of reqs) {
            if (req.op === tc.op && req.params !== undefined) {
              const pErrs = validateSchema(contract.operations[tc.op].params, req.params, defs, `${tc.name}.params`);
              if (pErrs.length > 0 && tc.category !== "compatibility") {
                failures.push(`${tc.name}: request params failed schema: ${pErrs.join("; ")}`);
              }
            }
          }
        }
        wireLines = reqs.map((r) => JSON.stringify(r));
      }

      const resps = await runSession(args.bin, wireLines);
      if (resps.length !== expectations.length) {
        failures.push(`${tc.name}: got ${resps.length} responses, want ${expectations.length}`);
        continue;
      }

      let caseOK = true;
      for (let i = 0; i < expectations.length; i++) {
        const exp = expectations[i];
        const resp = resps[i];

        // Validate Response envelope against Draft 2020-12 schema.
        const envErrs = validateSchema(contract.envelopes.response, resp, defs, `${tc.name}[${i}]`);
        if (envErrs.length > 0) {
          failures.push(`${tc.name}[${i}]: response envelope invalid: ${envErrs.join("; ")}`);
          caseOK = false;
        }
        if (resp.id !== exp.id) {
          failures.push(`${tc.name}[${i}]: response id=${JSON.stringify(resp.id)}, want ${JSON.stringify(exp.id)}`);
          caseOK = false;
        }
        if (resp.ok !== exp.ok) {
          failures.push(`${tc.name}[${i}]: response ok=${resp.ok}, want ${exp.ok} (error=${JSON.stringify(resp.error)})`);
          caseOK = false;
          continue;
        }
        if (!exp.ok) {
          if (exp.error_code && resp.error?.code !== exp.error_code) {
            failures.push(`${tc.name}[${i}]: error.code=${JSON.stringify(resp.error?.code)}, want ${JSON.stringify(exp.error_code)}`);
            caseOK = false;
          }
        } else {
          if (exp.result_schema_op && contract.operations?.[exp.result_schema_op]) {
            const rErrs = validateSchema(contract.operations[exp.result_schema_op].result, resp.result, defs, `${tc.name}[${i}].result`);
            if (rErrs.length > 0) {
              failures.push(`${tc.name}[${i}]: result failed schema for ${exp.result_schema_op}: ${rErrs.join("; ")}`);
              caseOK = false;
            }
          }
          if (exp.result_equals) {
            for (const [k, v] of Object.entries(exp.result_equals)) {
              if (JSON.stringify(resp.result?.[k]) !== JSON.stringify(v)) {
                failures.push(`${tc.name}[${i}]: result.${k}=${JSON.stringify(resp.result?.[k])}, want ${JSON.stringify(v)}`);
                caseOK = false;
              }
            }
          }
          if (Array.isArray(exp.result_has_fields)) {
            for (const f of exp.result_has_fields) {
              if (!(f in (resp.result || {}))) {
                failures.push(`${tc.name}[${i}]: result missing expected field ${JSON.stringify(f)}`);
                caseOK = false;
              }
            }
          }
        }
      }
      if (caseOK) passed++;
    }

    if (failures.length > 0) {
      console.error(`serve-conformance: FAIL (${passed}/${suite.cases.length} passed, ${failures.length} errors)`);
      for (const f of failures) console.error(`  - ${f}`);
      process.exit(1);
    }
    console.log(`serve-conformance: PASS (${passed}/${suite.cases.length} cases against ${args.bin})`);
  } finally {
    rmSync(tempRoot, { recursive: true, force: true });
  }
}

if (import.meta.url === `file://${process.argv[1]}`) {
  main().catch((err) => {
    console.error(`serve-conformance: ERROR: ${err.message}`);
    process.exit(1);
  });
}
