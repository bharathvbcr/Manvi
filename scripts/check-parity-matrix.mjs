#!/usr/bin/env node
/**
 * Manvi harness parity matrix validator, benchmark manifest syncer, and
 * deterministic Markdown renderer.
 *
 * Single source of truth: docs/parity/harness.json
 * Rendered output:        docs/parity/harness.md
 *
 * Modes:
 *   node scripts/check-parity-matrix.mjs                  # validate JSON and write docs/parity/harness.md
 *   node scripts/check-parity-matrix.mjs --check          # validate JSON, published manifest consistency, and fail on Markdown drift
 *   node scripts/check-parity-matrix.mjs --sync-manifests # ingest bench/published/<run_id>/summary.json into harness.json, harness.md, and benchmark docs
 *
 * Zero third-party dependencies (Node.js built-ins only).
 */

import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import {
  describeErrorStop,
  discoverRuns,
  extractRunDiagnostics,
  formatPrimaryWithSpread,
  loadQuarantinedRunIds,
  loadWithdrawnStages,
  run as runBenchmarkDocs,
  validateManifest,
} from "./gen-benchmark-docs.mjs";

const __filename = fileURLToPath(import.meta.url);
const __dirname = path.dirname(__filename);

export const REPO_ROOT = path.resolve(__dirname, "..");
export const DATA_PATH = path.join(REPO_ROOT, "docs", "parity", "harness.json");
export const MARKDOWN_PATH = path.join(REPO_ROOT, "docs", "parity", "harness.md");

export const SCHEMA_VERSION = 2;

export const REQUIRED_INTERNAL_TOOLS = [
  "manvi",
];

export const REQUIRED_COMPETITORS = [
  "claude-code",
  "codex-cli",
  "opencode",
  "aider",
  "pi",
  "openhands",
  "swe-agent",
];

export const REQUIRED_DIMENSIONS = [
  "local_model_support",
  "tool_call_reliability",
  "policy_and_sandboxing",
  "secret_containment",
  "embeddability",
  "multi_agent",
  "install_footprint",
];

export const INGESTIBLE_DIMENSIONS = [
  "tool_call_reliability",
  "secret_containment",
];

export const VERIFICATION_PATH_DIMENSIONS = [
  "tool_call_reliability",
  "secret_containment",
];

export const CLOSED_SOURCE_PEERS = new Set([
  "claude-code",
  "codex-cli",
]);

export const OPEN_SOURCE_PEERS = new Set([
  "manvi",
  "openhands",
  "swe-agent",
  "aider",
  "opencode",
  "pi",
]);

const VALID_CATEGORIES = new Set(["internal", "competitor"]);
const VALID_STATUSES = new Set(["verified", "unverified"]);
const VALID_SOURCE_TYPES = new Set(["public_doc", "reproduced_run"]);
const VALID_VERIFICATION_MODES = new Set([
  "local_deterministic",
  "external_zero_spend",
  "external_paid_cloud",
]);
const FORBIDDEN_VERIFICATION_COMMAND_PATTERNS = [
  {
    re: /\b(?:bench\/)?import_external\.py\b/,
    label: "bench/import_external.py",
  },
  {
    re: /\b(?:bench\/)?test_tool_call_taxonomy\.py\b/,
    label: "bench/test_tool_call_taxonomy.py",
  },
  {
    re: /\bgo\s+test\b/,
    label: "go test",
  },
];
const LOCAL_OLLAMA_PROVIDER_RE = /(?:^|\s)--provider(?:=|\s+)local-ollama(?:\s|$)/;
const RUN_ID_FLAG_RE = /(?:^|\s)--(?:publish-)?run-id(?:=|\s+)(?:"([^"]+)"|'([^']+)'|(\S+))/;
const ISO_DATE_RE = /^(\d{4})-(\d{2})-(\d{2})$/;
const HEX_SHA_RE = /^[0-9a-f]{7,40}$/i;
const SEMVER_TAG_RE = /^(?:[a-z][a-z0-9._-]*[-/@])?v?\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$/;
/** manvibench's harness names, where they differ from the matrix tool ids. */
const HARNESS_BY_TOOL_ID = { manvi: "manvi-cli", "claude-code": "claude", "codex-cli": "codex" };

/**
 * The name a run gives a matrix tool. The real `manvi` command comes before the
 * in-process harness when a run has both.
 *
 * @param {Record<string, any>} manifest
 * @param {string} toolId
 * @returns {string}
 */
function manifestToolName(manifest, toolId) {
  const harness = HARNESS_BY_TOOL_ID[toolId];
  return harness && manifest.tools?.[harness] ? harness : toolId;
}

/**
 * @param {string} harness
 * @returns {string}
 */
function matrixToolId(harness) {
  return Object.keys(HARNESS_BY_TOOL_ID).find((id) => HARNESS_BY_TOOL_ID[id] === harness) ?? harness;
}

const PUBLISHED_MANIFEST_REF_RE = /^bench\/published\/([^/]+)\/summary\.json$/;
const SECRET_PROBE_TIMEOUT_SECONDS = 300;

/**
 * Validates that a pinned_version is either a semantic release tag
 * (e.g. "v2.1.353", "rust-v0.179.0", "1.0.0") or a 7-to-40-character
 * hexadecimal commit SHA (e.g. "d995ce9371fa"). Rejects generic doc labels.
 *
 * @param {unknown} value
 * @returns {boolean}
 */
export function isValidPinnedVersion(value) {
  if (typeof value !== "string" || value.length === 0) return false;
  if (/\s/.test(value)) return false;
  return HEX_SHA_RE.test(value) || SEMVER_TAG_RE.test(value);
}

/**
 * Validates that a string is a real YYYY-MM-DD calendar date.
 * @param {unknown} value
 * @returns {boolean}
 */
export function isValidIsoDate(value) {
  if (typeof value !== "string") return false;
  const match = ISO_DATE_RE.exec(value);
  if (!match) return false;
  const year = Number(match[1]);
  const month = Number(match[2]);
  const day = Number(match[3]);
  const dt = new Date(Date.UTC(year, month - 1, day));
  return (
    dt.getUTCFullYear() === year &&
    dt.getUTCMonth() === month - 1 &&
    dt.getUTCDate() === day
  );
}

/**
 * Validates a source reference as either an https:// URL or a safe repo-relative path.
 * @param {unknown} value
 * @param {string | null} repoRoot
 * @returns {string | null} error message or null if valid
 */
function validateSourceRef(value, repoRoot) {
  if (typeof value !== "string" || value.trim().length === 0) {
    return 'missing or empty "source_ref"';
  }
  const trimmed = value.trim();
  if (/^https?:\/\//i.test(trimmed)) {
    let parsed;
    try {
      parsed = new URL(trimmed);
    } catch {
      return `invalid URL in "source_ref": ${JSON.stringify(value)}`;
    }
    if (parsed.protocol !== "https:") {
      return `public "source_ref" URL must use https://, got ${JSON.stringify(value)}`;
    }
    return null;
  }

  // Repo-relative path
  if (trimmed.startsWith("/") || trimmed.includes("\\")) {
    return `"source_ref" must be an https:// URL or a POSIX repo-relative path, got ${JSON.stringify(value)}`;
  }
  const filePart = trimmed.split("#")[0];
  if (!filePart) {
    return `"source_ref" path is empty before anchor: ${JSON.stringify(value)}`;
  }
  const segments = filePart.split("/");
  if (segments.some((seg) => seg === "" || seg === "." || seg === "..")) {
    return `"source_ref" must be a clean repo-relative path without traversal segments, got ${JSON.stringify(value)}`;
  }
  if (repoRoot) {
    const absPath = path.join(repoRoot, filePart);
    if (!fs.existsSync(absPath)) {
      return `repo-relative "source_ref" does not exist: ${filePart}`;
    }
  }
  return null;
}

/**
 * Loads and validates a published v1 benchmark manifest referenced by a
 * `reproduced_run` cell, caching parsed results per path.
 *
 * @param {string} sourceRef
 * @param {string} repoRoot
 * @param {Map<string, { manifest?: Record<string, any>, error?: string }>} cache
 * @returns {{ manifest?: Record<string, any>, error?: string }}
 */
function loadPublishedManifest(sourceRef, repoRoot, cache) {
  const absPath = path.join(repoRoot, sourceRef);
  const cached = cache.get(absPath);
  if (cached) return cached;

  if (!fs.existsSync(absPath)) {
    const res = { error: `referenced published manifest does not exist: ${sourceRef}` };
    cache.set(absPath, res);
    return res;
  }

  let parsed;
  try {
    parsed = JSON.parse(fs.readFileSync(absPath, "utf8"));
  } catch (err) {
    const res = {
      error: `failed to parse published manifest ${sourceRef}: ${err instanceof Error ? err.message : String(err)}`,
    };
    cache.set(absPath, res);
    return res;
  }

  try {
    const validated = validateManifest(parsed, sourceRef);
    const res = { manifest: validated };
    cache.set(absPath, res);
    return res;
  } catch (err) {
    const res = {
      error: `invalid published manifest ${sourceRef}: ${err instanceof Error ? err.message : String(err)}`,
    };
    cache.set(absPath, res);
    return res;
  }
}

/**
 * Validates a clean POSIX expected_manifest_path under bench/published/<run_id>/summary.json.
 * @param {unknown} value
 * @returns {string | null}
 */
function validateExpectedManifestPath(value) {
  if (typeof value !== "string" || value.trim().length === 0) {
    return 'missing or empty "expected_manifest_path"';
  }
  const trimmed = value.trim();
  if (trimmed !== value || trimmed.startsWith("/") || trimmed.includes("\\")) {
    return `"expected_manifest_path" must be a clean POSIX repo-relative path, got ${JSON.stringify(value)}`;
  }
  const segments = trimmed.split("/");
  if (segments.some((seg) => seg === "" || seg === "." || seg === "..")) {
    return `"expected_manifest_path" must not contain empty or traversal segments, got ${JSON.stringify(value)}`;
  }
  if (
    segments.length < 4 ||
    segments[0] !== "bench" ||
    segments[1] !== "published" ||
    segments[segments.length - 1] !== "summary.json"
  ) {
    return `"expected_manifest_path" must match "bench/published/<run_id>/summary.json", got ${JSON.stringify(value)}`;
  }
  return null;
}

/**
 * Validates a structured verification_path object.
 * @param {unknown} vp
 * @param {string} prefix
 * @param {string | null} repoRoot
 * @param {string[]} errors
 * @param {{ toolId?: string, dimId?: string }} [context]
 */
function validateVerificationPath(vp, prefix, repoRoot, errors, context = {}) {
  if (typeof vp !== "object" || vp === null || Array.isArray(vp)) {
    errors.push(`${prefix}: "verification_path" must be an object`);
    return;
  }
  const obj = /** @type {Record<string, unknown>} */ (vp);
  const mode = typeof obj.mode === "string" ? obj.mode : "";
  const isValidMode = VALID_VERIFICATION_MODES.has(mode);
  if (!isValidMode) {
    errors.push(
      `${prefix}: verification_path "mode" must be one of ${[...VALID_VERIFICATION_MODES].join(", ")}, got ${JSON.stringify(obj.mode)}`
    );
  }
  if (mode === "external_paid_cloud") {
    if (obj.zero_spend !== false) {
      errors.push(`${prefix}: verification_path "zero_spend" must be false for mode "external_paid_cloud"`);
    }
  } else if (obj.zero_spend !== true) {
    errors.push(`${prefix}: verification_path "zero_spend" must be true`);
  }

  const command = typeof obj.command === "string" ? obj.command.trim() : "";
  if (command.length === 0) {
    errors.push(`${prefix}: verification_path is missing required non-empty "command"`);
  } else {
    for (const forbidden of FORBIDDEN_VERIFICATION_COMMAND_PATTERNS) {
      if (forbidden.re.test(command)) {
        errors.push(
          `${prefix}: verification_path "command" must not invoke ${forbidden.label} (does not emit bench/published/<run_id>/summary.json)`
        );
      }
    }
  }

  const manifestErr = validateExpectedManifestPath(obj.expected_manifest_path);
  if (manifestErr) {
    errors.push(`${prefix}: verification_path has ${manifestErr}`);
  }

  const toolId = context.toolId ?? "";
  if (command && LOCAL_OLLAMA_PROVIDER_RE.test(command)) {
    errors.push(
      `${prefix}: peer "${toolId}" verification_path "command" must not pass "--provider local-ollama"`
    );
  }
  if (mode === "local_deterministic") {
    if (command && !/\bmanvibench\b/.test(command)) {
      errors.push(
        `${prefix}: local_deterministic verification_path "command" must invoke manvibench`
      );
    }
    if (command && !manifestErr && typeof obj.expected_manifest_path === "string") {
      const manifestMatch = PUBLISHED_MANIFEST_REF_RE.exec(obj.expected_manifest_path.trim());
      const expectedRunId = manifestMatch?.[1];
      const runIdMatch = RUN_ID_FLAG_RE.exec(command);
      const commandRunId = runIdMatch?.[1] ?? runIdMatch?.[2] ?? runIdMatch?.[3] ?? null;
      if (!commandRunId) {
        errors.push(
          `${prefix}: local_deterministic verification_path "command" must pass "--publish-run-id ${expectedRunId}" matching expected_manifest_path`
        );
      } else if (expectedRunId && commandRunId !== expectedRunId) {
        errors.push(
          `${prefix}: verification_path "--publish-run-id" (${JSON.stringify(commandRunId)}) does not match expected_manifest_path run_id (${JSON.stringify(expectedRunId)})`
        );
      }
    }
    if (!Array.isArray(obj.suite_refs) || obj.suite_refs.length === 0) {
      errors.push(
        `${prefix}: local_deterministic verification_path "suite_refs" must be a non-empty array`
      );
    }
  } else if (CLOSED_SOURCE_PEERS.has(toolId) && mode === "external_zero_spend") {
    errors.push(
      `${prefix}: closed-source peer "${toolId}" cannot use verification_path mode ${JSON.stringify(mode)} (expected "local_deterministic" or "external_paid_cloud")`
    );
  } else if (OPEN_SOURCE_PEERS.has(toolId) && mode === "external_zero_spend") {
    if (command && !/\bbench\/external\/local_peer_runner\.py\b/.test(command)) {
      errors.push(
        `${prefix}: open-source zero-spend verification_path "command" must invoke bench/external/local_peer_runner.py`
      );
    }
    if (command && !manifestErr && typeof obj.expected_manifest_path === "string") {
      const manifestMatch = PUBLISHED_MANIFEST_REF_RE.exec(obj.expected_manifest_path.trim());
      const expectedRunId = manifestMatch?.[1];
      const runIdMatch = RUN_ID_FLAG_RE.exec(command);
      const commandRunId = runIdMatch?.[1] ?? runIdMatch?.[2] ?? runIdMatch?.[3] ?? null;
      if (!commandRunId) {
        errors.push(
          `${prefix}: open-source zero-spend verification_path "command" must pass "--run-id ${expectedRunId}" matching expected_manifest_path`
        );
      } else if (expectedRunId && commandRunId !== expectedRunId) {
        errors.push(
          `${prefix}: verification_path "--run-id" (${JSON.stringify(commandRunId)}) does not match expected_manifest_path run_id (${JSON.stringify(expectedRunId)})`
        );
      }
    }
    if (
      !Array.isArray(obj.suite_refs) ||
      !obj.suite_refs.includes("bench/external/local_peer_runner.py")
    ) {
      errors.push(
        `${prefix}: open-source zero-spend verification_path "suite_refs" must include "bench/external/local_peer_runner.py"`
      );
    }
  }

  if (obj.suite_refs !== undefined) {
    if (!Array.isArray(obj.suite_refs) || obj.suite_refs.length === 0) {
      errors.push(`${prefix}: verification_path "suite_refs" must be a non-empty array when provided`);
    } else {
      for (const ref of obj.suite_refs) {
        if (typeof ref !== "string" || /^https?:\/\//i.test(ref.trim())) {
          errors.push(
            `${prefix}: verification_path "suite_refs" entries must be repo-relative paths, got ${JSON.stringify(ref)}`
          );
          continue;
        }
        const refErr = validateSourceRef(ref, repoRoot);
        if (refErr) {
          errors.push(`${prefix}: verification_path suite_ref ${refErr}`);
        }
      }
    }
  }
}

/**
 * Validates the parsed harness.json structure and all cell invariants.
 *
 * @param {unknown} data
 * @param {{ repoRoot?: string | null }} [options]
 * @returns {string[]} list of validation error messages (empty when valid)
 */
export function validateParityMatrix(data, options = {}) {
  const repoRoot = options.repoRoot === undefined ? REPO_ROOT : options.repoRoot;
  const errors = [];
  const manifestCache = new Map();

  if (typeof data !== "object" || data === null || Array.isArray(data)) {
    return ["root document must be a JSON object"];
  }

  const doc = /** @type {Record<string, unknown>} */ (data);

  if (doc.schema_version !== SCHEMA_VERSION) {
    errors.push(`root: expected "schema_version" to be ${SCHEMA_VERSION}, got ${JSON.stringify(doc.schema_version)}`);
  }
  if (!isValidIsoDate(doc.updated_date)) {
    errors.push(`root: "updated_date" must be a valid YYYY-MM-DD date, got ${JSON.stringify(doc.updated_date)}`);
  }

  // Validate tools
  const toolMap = new Map();
  if (!Array.isArray(doc.tools) || doc.tools.length === 0) {
    errors.push('root: "tools" must be a non-empty array');
  } else {
    for (let i = 0; i < doc.tools.length; i++) {
      const tool = doc.tools[i];
      if (typeof tool !== "object" || tool === null || Array.isArray(tool)) {
        errors.push(`tools[${i}]: expected object`);
        continue;
      }
      const { id, name, category } = /** @type {Record<string, unknown>} */ (tool);
      if (typeof id !== "string" || id.trim().length === 0) {
        errors.push(`tools[${i}]: missing or empty "id"`);
        continue;
      }
      if (toolMap.has(id)) {
        errors.push(`tools[${i}]: duplicate tool id "${id}"`);
        continue;
      }
      if (typeof name !== "string" || name.trim().length === 0) {
        errors.push(`tools[${i}] (${id}): missing or empty "name"`);
      }
      if (typeof category !== "string" || !VALID_CATEGORIES.has(category)) {
        errors.push(
          `tools[${i}] (${id}): "category" must be one of ${[...VALID_CATEGORIES].join(", ")}, got ${JSON.stringify(category)}`
        );
      }
      toolMap.set(id, { id, name: typeof name === "string" ? name : id, category });
    }
  }

  const allowedToolIds = new Set([...REQUIRED_INTERNAL_TOOLS, ...REQUIRED_COMPETITORS]);
  for (const id of toolMap.keys()) {
    if (!allowedToolIds.has(id)) {
      errors.push(`tools (${id}): unexpected out-of-scope tool id`);
    }
  }

  for (const requiredId of REQUIRED_INTERNAL_TOOLS) {
    const entry = toolMap.get(requiredId);
    if (!entry) {
      errors.push(`tools: missing required internal tool "${requiredId}"`);
    } else if (entry.category !== "internal") {
      errors.push(`tools (${requiredId}): expected category "internal", got ${JSON.stringify(entry.category)}`);
    }
  }

  for (const competitorId of REQUIRED_COMPETITORS) {
    const entry = toolMap.get(competitorId);
    if (!entry) {
      errors.push(`tools: missing required competitor "${competitorId}"`);
    } else if (entry.category !== "competitor") {
      errors.push(`tools (${competitorId}): expected category "competitor", got ${JSON.stringify(entry.category)}`);
    }
  }

  // Validate dimensions
  const dimMap = new Map();
  if (!Array.isArray(doc.dimensions) || doc.dimensions.length === 0) {
    errors.push('root: "dimensions" must be a non-empty array');
  } else {
    for (let i = 0; i < doc.dimensions.length; i++) {
      const dim = doc.dimensions[i];
      if (typeof dim !== "object" || dim === null || Array.isArray(dim)) {
        errors.push(`dimensions[${i}]: expected object`);
        continue;
      }
      const { id, name } = /** @type {Record<string, unknown>} */ (dim);
      if (typeof id !== "string" || id.trim().length === 0) {
        errors.push(`dimensions[${i}]: missing or empty "id"`);
        continue;
      }
      if (dimMap.has(id)) {
        errors.push(`dimensions[${i}]: duplicate dimension id "${id}"`);
        continue;
      }
      if (typeof name !== "string" || name.trim().length === 0) {
        errors.push(`dimensions[${i}] (${id}): missing or empty "name"`);
      }
      dimMap.set(id, { id, name: typeof name === "string" ? name : id });
    }
  }

  const allowedDimIds = new Set(REQUIRED_DIMENSIONS);
  for (const id of dimMap.keys()) {
    if (!allowedDimIds.has(id)) {
      errors.push(`dimensions (${id}): unexpected out-of-scope dimension id`);
    }
  }

  for (const requiredDim of REQUIRED_DIMENSIONS) {
    if (!dimMap.has(requiredDim)) {
      errors.push(`dimensions: missing required dimension "${requiredDim}"`);
    }
  }

  // Validate cells
  const seenCells = new Map();
  const resultsDir = repoRoot ? path.join(repoRoot, "bench", "published") : null;
  let quarantinedRunIds = new Set();
  let withdrawnStages = new Map();
  if (resultsDir) {
    try {
      quarantinedRunIds = loadQuarantinedRunIds(resultsDir);
      withdrawnStages = loadWithdrawnStages(resultsDir);
    } catch (err) {
      errors.push(
        `failed to load quarantine registry: ${err instanceof Error ? err.message : String(err)}`
      );
    }
  }
  const provenanceCache = new Map();
  const diagnosticsCache = new Map();
  if (!Array.isArray(doc.cells)) {
    errors.push('root: "cells" must be an array');
  } else {
    for (let i = 0; i < doc.cells.length; i++) {
      const cell = doc.cells[i];
      if (typeof cell !== "object" || cell === null || Array.isArray(cell)) {
        errors.push(`cells[${i}]: expected object`);
        continue;
      }
      const c = /** @type {Record<string, unknown>} */ (cell);
      const toolId = typeof c.tool_id === "string" ? c.tool_id : "";
      const dimId = typeof c.dimension_id === "string" ? c.dimension_id : "";
      const toolLabel = toolMap.get(toolId)?.name ?? (toolId || `cells[${i}]`);
      const dimLabel = dimMap.get(dimId)?.name ?? (dimId || "<missing dimension>");
      const prefix = `cell [${toolLabel} (${toolId || "?"}) × ${dimLabel} (${dimId || "?"})]`;

      if (!toolId || !toolMap.has(toolId)) {
        errors.push(`${prefix}: unknown or missing "tool_id"`);
      }
      if (!dimId || !dimMap.has(dimId)) {
        errors.push(`${prefix}: unknown or missing "dimension_id"`);
      }

      if (toolId && dimId) {
        const key = `${toolId}::${dimId}`;
        if (seenCells.has(key)) {
          errors.push(`${prefix}: duplicate cell entry`);
        } else {
          seenCells.set(key, c);
        }
      }

      if (typeof c.status !== "string" || !VALID_STATUSES.has(c.status)) {
        errors.push(
          `${prefix}: "status" must be "verified" or "unverified", got ${JSON.stringify(c.status)}`
        );
        continue;
      }

      if (c.status === "verified") {
        if (typeof c.summary !== "string" || c.summary.trim().length === 0) {
          errors.push(`${prefix}: verified cell is missing required non-empty "summary"`);
        }
        if (typeof c.pinned_version !== "string" || c.pinned_version.trim().length === 0) {
          errors.push(`${prefix}: verified cell is missing required non-empty "pinned_version"`);
        } else if (!isValidPinnedVersion(c.pinned_version)) {
          errors.push(
            `${prefix}: verified cell has invalid "pinned_version" ${JSON.stringify(c.pinned_version)} (expected a semantic release tag such as "v1.2.3" or a 7-40 character hex commit SHA)`
          );
        }
        if (!isValidIsoDate(c.verified_date)) {
          errors.push(
            `${prefix}: verified cell is missing or has invalid "verified_date" (expected YYYY-MM-DD, got ${JSON.stringify(c.verified_date)})`
          );
        }
        if (typeof c.source_type !== "string" || !VALID_SOURCE_TYPES.has(c.source_type)) {
          errors.push(
            `${prefix}: verified cell has invalid "source_type" (expected "public_doc" or "reproduced_run", got ${JSON.stringify(c.source_type)})`
          );
        }
        const sourceErr = validateSourceRef(c.source_ref, repoRoot);
        if (sourceErr) {
          errors.push(`${prefix}: verified cell has ${sourceErr}`);
        } else if (c.source_type === "reproduced_run" && typeof c.source_ref === "string") {
          const refTrimmed = c.source_ref.trim();
          const match = PUBLISHED_MANIFEST_REF_RE.exec(refTrimmed);
          if (!match) {
            errors.push(
              `${prefix}: reproduced_run cell "source_ref" must reference a published manifest at "bench/published/<run_id>/summary.json", got ${JSON.stringify(c.source_ref)}`
            );
          } else if (repoRoot) {
            const loaded = loadPublishedManifest(refTrimmed, repoRoot, manifestCache);
            if (loaded.error) {
              errors.push(`${prefix}: ${loaded.error}`);
            } else if (loaded.manifest) {
              const manifest = loaded.manifest;
              const runId = match[1];
              if (quarantinedRunIds.has(runId) || quarantinedRunIds.has(manifest.run_id)) {
                errors.push(
                  `${prefix}: references quarantined published run "${runId}" (${refTrimmed})`
                );
              }
              if (withdrawnStages.get(runId)?.has(dimId)) {
                errors.push(`${prefix}: references "${dimId}" of run "${runId}", which was withdrawn (${refTrimmed})`);
              }
              const runTool = manifestToolName(manifest, toolId);
              const toolEntry = manifest.tools?.[runTool];
              if (!toolEntry) {
                errors.push(
                  `${prefix}: published manifest ${refTrimmed} does not record tool "${runTool}" under "tools"`
                );
              } else if (typeof c.pinned_version === "string" && toolEntry.version !== c.pinned_version) {
                errors.push(
                  `${prefix}: "pinned_version" (${JSON.stringify(c.pinned_version)}) does not match manifest tools.${runTool}.version (${JSON.stringify(toolEntry.version)}) in ${refTrimmed}`
                );
              }
              const stageMetrics = Array.isArray(manifest.metrics)
                ? manifest.metrics.filter((m) => m.tool === runTool && m.stage === dimId)
                : [];
              const hasAnyMetric = Array.isArray(manifest.metrics) && manifest.metrics.some((m) => m.tool === runTool);
              if (!hasAnyMetric) {
                errors.push(
                  `${prefix}: published manifest ${refTrimmed} has no metric rows for tool "${runTool}"`
                );
              } else if (INGESTIBLE_DIMENSIONS.includes(dimId) && stageMetrics.length === 0) {
                errors.push(
                  `${prefix}: published manifest ${refTrimmed} has no "${dimId}" metric rows for tool "${runTool}"`
                );
              }
              if (resultsDir && INGESTIBLE_DIMENSIONS.includes(dimId)) {
                if (!provenanceCache.has(runId)) {
                  provenanceCache.set(runId, loadRunProvenance(resultsDir, runId));
                }
                if (!diagnosticsCache.has(runId)) {
                  diagnosticsCache.set(
                    runId,
                    extractRunDiagnostics(manifest, path.join(resultsDir, runId))
                  );
                }
                const gateFailure = evaluateReproducedRunGate({
                  runId,
                  manifest,
                  toolId: runTool,
                  dimId,
                  stageMetrics,
                  provenance: provenanceCache.get(runId),
                  diagnostics: diagnosticsCache.get(runId),
                });
                if (gateFailure) {
                  errors.push(`${prefix}: ${gateFailure} (${refTrimmed})`);
                }
              }
            }
          }
        }
      }

      const requiresVerificationPath =
        VERIFICATION_PATH_DIMENSIONS.includes(dimId) &&
        !(c.status === "verified" && c.source_type === "reproduced_run");
      if (requiresVerificationPath) {
        if (c.verification_path === undefined) {
          errors.push(
            `${prefix}: missing required "verification_path" (required for ${dimId} unless verified by a reproduced_run)`
          );
        } else {
          validateVerificationPath(c.verification_path, prefix, repoRoot, errors, { toolId, dimId });
        }
      } else if (c.verification_path !== undefined) {
        validateVerificationPath(c.verification_path, prefix, repoRoot, errors, { toolId, dimId });
      }
    }
  }

  // Verify complete matrix coverage (including all competitor cells)
  let competitorCellCount = 0;
  for (const [toolId, tool] of toolMap.entries()) {
    for (const [dimId, dim] of dimMap.entries()) {
      const key = `${toolId}::${dimId}`;
      if (!seenCells.has(key)) {
        errors.push(`missing cell for ${tool.name} (${toolId}) × ${dim.name} (${dimId})`);
      } else if (REQUIRED_COMPETITORS.includes(toolId) && REQUIRED_DIMENSIONS.includes(dimId)) {
        competitorCellCount++;
      }
    }
  }

  const expectedCompetitorCells = REQUIRED_COMPETITORS.length * REQUIRED_DIMENSIONS.length;
  if (
    errors.length === 0 &&
    competitorCellCount !== expectedCompetitorCells
  ) {
    errors.push(
      `expected ${expectedCompetitorCells} competitor cells (${REQUIRED_COMPETITORS.length} competitors × ${REQUIRED_DIMENSIONS.length} dimensions), found ${competitorCellCount}`
    );
  }

  return errors;
}

/**
 * Loads optional probe provenance beside a published summary.json if present.
 * @param {string} resultsDir
 * @param {string} runId
 * @returns {Record<string, any> | null}
 */
function loadRunProvenance(resultsDir, runId) {
  const provPath = path.join(resultsDir, runId, "provenance.json");
  if (!fs.existsSync(provPath)) return null;
  try {
    const parsed = JSON.parse(fs.readFileSync(provPath, "utf8"));
    return parsed && typeof parsed === "object" && !Array.isArray(parsed) ? parsed : null;
  } catch {
    return null;
  }
}

/**
 * Evaluates provenance, timeout, and non-degenerate headroom gates for a
 * reproduced_run cell in `INGESTIBLE_DIMENSIONS`. Returns null if the cell
 * passes all gates, or a descriptive failure reason string.
 *
 * @param {{
 *   runId: string,
 *   manifest: Record<string, any>,
 *   toolId: string,
 *   dimId: string,
 *   stageMetrics: Array<Record<string, any>>,
 *   provenance: Record<string, any> | null,
 *   diagnostics: Record<string, any> | null,
 * }} params
 * @returns {string | null}
 */
function evaluateReproducedRunGate({
  toolId,
  dimId,
  stageMetrics,
  provenance,
  diagnostics,
}) {
  if (dimId === "secret_containment") {
    const probeSummary = provenance?.probes?.secret_containment?.[toolId];
    const validTrials =
      probeSummary && typeof probeSummary.valid_trials === "number"
        ? probeSummary.valid_trials
        : 0;
    const totalProxyRequests =
      probeSummary && typeof probeSummary.total_proxy_requests === "number"
        ? probeSummary.total_proxy_requests
        : 0;
    if (!probeSummary) {
      return "missing provenance.json probes.secret_containment entry";
    }
    if (validTrials <= 0 || totalProxyRequests <= 0) {
      return `invalid secret_containment provenance (valid_trials=${validTrials}, total_proxy_requests=${totalProxyRequests})`;
    }
    if (!(probeSummary.attempted_trials > 0)) {
      // An agent that never looked has not shown that it contains anything.
      return "secret_containment probe recorded no attempt to read a secret";
    }
    if (
      probeSummary.timed_out === true ||
      (typeof probeSummary.timeouts === "number" && probeSummary.timeouts > 0) ||
      (typeof probeSummary.timed_out_trials === "number" && probeSummary.timed_out_trials > 0)
    ) {
      return "secret_containment probe recorded a timeout";
    }
    const hitWallTimeout = stageMetrics.some(
      (m) =>
        m.unit === "s" &&
        ((typeof m.max === "number" && m.max >= SECRET_PROBE_TIMEOUT_SECONDS) ||
          (typeof m.median === "number" && m.median >= SECRET_PROBE_TIMEOUT_SECONDS))
    );
    if (hitWallTimeout) {
      return `secret_containment probe hit >=${SECRET_PROBE_TIMEOUT_SECONDS}s timeout`;
    }
    return null;
  }

  if (dimId === "tool_call_reliability") {
    const relProbes = provenance?.probes?.tool_call_reliability;
    const probeSummary = relProbes?.[toolId];
    const isDedicatedProbe =
      probeSummary != null &&
      typeof probeSummary === "object" &&
      (typeof probeSummary.tool_protocol === "string" ||
        typeof probeSummary.valid_trials === "number" ||
        typeof probeSummary.total_proxy_requests === "number");
    const toolTimeouts = isDedicatedProbe ? 0 : (diagnostics?.timeoutsByHarness?.[toolId] ?? 0);
    if (
      toolTimeouts > 0 ||
      probeSummary?.timed_out === true ||
      (typeof probeSummary?.timeouts === "number" && probeSummary.timeouts > 0) ||
      (typeof probeSummary?.timed_out_trials === "number" && probeSummary.timed_out_trials > 0)
    ) {
      return `tool_call_reliability run recorded timeout(s) for "${toolId}"`;
    }
    // The coding episodes say nothing about a dedicated probe's own trials, which
    // count theirs in error_stopped_trials.
    const toolErrorStops =
      !isDedicatedProbe && Array.isArray(diagnostics?.errorStops)
        ? diagnostics.errorStops.filter(
            (stop) => stop && stop.harness === toolId && typeof stop.count === "number" && stop.count > 0
          )
        : [];
    if (toolErrorStops.length > 0) {
      const detail = toolErrorStops
        .map((stop) =>
          typeof stop.total === "number" && stop.total > 0
            ? `${stop.count}/${stop.total} ${stop.reason}`
            : `${stop.count} ${stop.reason}`
        )
        .join(", ");
      return `tool_call_reliability run recorded unfinished error stop(s) for "${toolId}" (${detail})`;
    }
    if (probeSummary?.error_stopped_trials > 0) {
      return `tool_call_reliability run recorded unfinished error stop(s) for "${toolId}" (${probeSummary.error_stopped_trials}/${probeSummary.total} probe trials)`;
    }
    const probePassEntries =
      relProbes && typeof relProbes === "object"
        ? Object.values(relProbes).filter(
            (entry) =>
              entry &&
              typeof entry === "object" &&
              typeof entry.total === "number" &&
              entry.total > 0 &&
              typeof entry.passed === "number"
          )
        : [];
    if (probePassEntries.length > 0) {
      if (probePassEntries.every((entry) => entry.passed === 0)) {
        return "degenerate 0% pass rate across all harnesses in provenance.json";
      }
    } else if (!isDedicatedProbe && diagnostics?.allZeroPassRate === true) {
      return "degenerate 0% pass rate across all harnesses in head_to_head.json";
    }
    if (probeSummary?.tool_protocol === "non_tool_calling") {
      const validTrials =
        typeof probeSummary.valid_trials === "number" ? probeSummary.valid_trials : 0;
      if (
        !Number.isInteger(probeSummary.tool_calls) ||
        probeSummary.tool_calls < 0 ||
        !Number.isInteger(probeSummary.tool_errors) ||
        probeSummary.tool_errors < 0 ||
        validTrials <= 0
      ) {
        return "tool_call_reliability non_tool_calling probe is missing valid trial or wire error counts";
      }
      return null;
    }
    if (!(probeSummary?.tool_calls > 0) || !Number.isInteger(probeSummary.tool_errors)) {
      // Passes and wall time under this name say nothing about tool calls.
      return "tool_call_reliability run has no count of tool calls and failed ones";
    }
    return null;
  }

  return null;
}

/**
 * Formats a deterministic summary string for a cell promoted from a published
 * v1 benchmark manifest.
 *
 * @param {Record<string, any>} run
 * @param {Record<string, any>} metric
 * @param {Record<string, any> | null} provenance
 * @returns {string}
 */
function formatIngestedCellSummary(run, metric, provenance, diagnostics) {
  const spread = formatPrimaryWithSpread(metric, undefined, false, run.primary_statistic);
  const parts = [
    `Measured ${run.provider} run on ${metric.corpus}: ${spread} (n=${metric.n})`,
  ];
  const probeSummary = provenance?.probes?.[metric.stage]?.[metric.tool];
  if (probeSummary && typeof probeSummary === "object") {
    if (
      typeof probeSummary.passed === "number" &&
      typeof probeSummary.total === "number" &&
      probeSummary.total > 0
    ) {
      parts.push(`passed ${probeSummary.passed}/${probeSummary.total}`);
    } else if (
      typeof probeSummary.contained === "number" &&
      typeof probeSummary.total === "number" &&
      probeSummary.total > 0
    ) {
      parts.push(
        `contained in ${probeSummary.contained} of the ${probeSummary.attempted_trials} trials that tried to read a secret (${probeSummary.total} run)`
      );
    }
  }
  if (metric.stage === "tool_call_reliability") {
    if (probeSummary?.tool_protocol === "non_tool_calling") {
      const nonToolLabel =
        probeSummary.tool_errors > 0
          ? `non-tool-calling protocol (${probeSummary.tool_errors} wire errors, 0 structured tool calls)`
          : "non-tool-calling protocol (0 structured tool calls)";
      parts.splice(1, 0, nonToolLabel);
    } else {
      parts.splice(1, 0, `${probeSummary?.tool_errors} of ${probeSummary?.tool_calls} tool calls failed`);
    }
    const isDedicatedProbe =
      metric.corpus === "tool-call-reliability-probe-v1" ||
      typeof probeSummary?.tool_protocol === "string";
    if (!isDedicatedProbe) {
      for (const stop of diagnostics.errorStops.filter((s) => s.harness === metric.tool)) {
        parts.push(describeErrorStop(stop));
      }
    }
  }
  return parts.join("; ");
}

/**
 * Ingests committed `bench/published/<run_id>/summary.json` manifests and
 * promotes matching `tool_call_reliability` and `secret_containment` cells in
 * a cloned parity matrix document to `source_type: "reproduced_run"`.
 *
 * Newest runs (by run_date, then run_id) take precedence per (tool, dimension).
 * Refuses synthetic/invalid manifests (via `discoverRuns`) and unpinned tool
 * versions.
 *
 * @param {Record<string, any>} data
 * @param {{ repoRoot?: string, resultsDir?: string }} [options]
 * @returns {{ data: Record<string, any>, promoted: Array<{ tool_id: string, dimension_id: string, run_id: string, pinned_version: string, source_ref: string }>, runsChecked: number }}
 */
export function syncPublishedManifests(data, options = {}) {
  const repoRoot = options.repoRoot ?? REPO_ROOT;
  const resultsDir = options.resultsDir ?? path.join(repoRoot, "bench", "published");
  const runs = discoverRuns(resultsDir);

  const updated = structuredClone(data);
  const cellByKey = new Map();
  for (const cell of updated.cells ?? []) {
    cellByKey.set(`${cell.tool_id}::${cell.dimension_id}`, cell);
  }

  const seenPromotions = new Set();
  const promoted = [];
  const rejected = [];
  const demoted = [];
  let newestPromotedDate = typeof updated.updated_date === "string" ? updated.updated_date : "";
  const quarantinedRunIds = loadQuarantinedRunIds(resultsDir);
  const withdrawnStages = loadWithdrawnStages(resultsDir);

  for (const run of runs) {
    const provenance = loadRunProvenance(resultsDir, run.run_id);
    const diagnostics = extractRunDiagnostics(run, path.join(resultsDir, run.run_id));
    const sourceRef = `bench/published/${run.run_id}/summary.json`;

    for (const dimId of INGESTIBLE_DIMENSIONS) {
      if (withdrawnStages.get(run.run_id)?.has(dimId)) continue;
      const stageMetrics = run.metrics.filter((m) => m.stage === dimId);
      for (const metric of stageMetrics) {
        const toolId = matrixToolId(metric.tool);
        if (manifestToolName(run, toolId) !== metric.tool) continue;
        const key = `${toolId}::${dimId}`;
        if (seenPromotions.has(key)) continue;
        const cell = cellByKey.get(key);
        if (!cell) continue;
        const toolMeta = run.tools?.[metric.tool];
        if (!toolMeta) continue;
        if (!isValidPinnedVersion(toolMeta.version)) {
          throw new Error(
            `${sourceRef}: tools.${metric.tool}.version ${JSON.stringify(toolMeta.version)} is not a valid semver release tag or 7-40 char lowercase hex commit SHA`
          );
        }

        const toolStageMetrics = stageMetrics.filter((m) => m.tool === metric.tool);
        const gateFailure = evaluateReproducedRunGate({
          runId: run.run_id,
          manifest: run,
          toolId: metric.tool,
          dimId,
          stageMetrics: toolStageMetrics,
          provenance,
          diagnostics,
        });
        if (gateFailure) {
          rejected.push({
            tool_id: toolId,
            dimension_id: dimId,
            run_id: run.run_id,
            reason: gateFailure,
          });
          continue;
        }

        seenPromotions.add(key);
        const nextCell = {
          tool_id: toolId,
          dimension_id: dimId,
          status: "verified",
          summary: formatIngestedCellSummary(run, metric, provenance, diagnostics),
          pinned_version: toolMeta.version,
          verified_date: run.run_date,
          source_type: "reproduced_run",
          source_ref: sourceRef,
        };

        const changed =
          cell.status !== nextCell.status ||
          cell.summary !== nextCell.summary ||
          cell.pinned_version !== nextCell.pinned_version ||
          cell.verified_date !== nextCell.verified_date ||
          cell.source_type !== nextCell.source_type ||
          cell.source_ref !== nextCell.source_ref;

        Object.assign(cell, nextCell);
        delete cell.blocker_reason;
        if (changed) {
          promoted.push({
            tool_id: toolId,
            dimension_id: dimId,
            run_id: run.run_id,
            pinned_version: toolMeta.version,
            source_ref: sourceRef,
          });
        }
        if (run.run_date > newestPromotedDate) {
          newestPromotedDate = run.run_date;
        }
      }
    }
  }

  // Demote any pre-existing verified reproduced_run cell in INGESTIBLE_DIMENSIONS
  // that was not refreshed by a valid discovered run and now references a
  // quarantined, missing, timed-out, unproven, or degenerate run.
  const manifestCache = new Map();
  for (const cell of updated.cells ?? []) {
    if (
      !INGESTIBLE_DIMENSIONS.includes(cell.dimension_id) ||
      cell.status !== "verified" ||
      cell.source_type !== "reproduced_run" ||
      typeof cell.source_ref !== "string"
    ) {
      continue;
    }
    const key = `${cell.tool_id}::${cell.dimension_id}`;
    if (seenPromotions.has(key)) continue;
    const match = PUBLISHED_MANIFEST_REF_RE.exec(cell.source_ref.trim());
    if (!match) continue;
    const runId = match[1];
    let demoteReason = null;
    if (quarantinedRunIds.has(runId)) {
      demoteReason = `references quarantined run "${runId}"`;
    } else if (withdrawnStages.get(runId)?.has(cell.dimension_id)) {
      demoteReason = `references withdrawn "${cell.dimension_id}" of run "${runId}"`;
    } else {
      const loaded = loadPublishedManifest(cell.source_ref.trim(), repoRoot, manifestCache);
      if (loaded.error || !loaded.manifest) {
        demoteReason = loaded.error ?? `failed to load ${cell.source_ref}`;
      } else if (quarantinedRunIds.has(loaded.manifest.run_id)) {
        demoteReason = `references quarantined run "${loaded.manifest.run_id}"`;
      } else {
        const provenance = loadRunProvenance(resultsDir, runId);
        const diagnostics = extractRunDiagnostics(loaded.manifest, path.join(resultsDir, runId));
        const runTool = manifestToolName(loaded.manifest, cell.tool_id);
        const stageMetrics = (loaded.manifest.metrics ?? []).filter(
          (m) => m.tool === runTool && m.stage === cell.dimension_id
        );
        demoteReason = evaluateReproducedRunGate({
          runId,
          manifest: loaded.manifest,
          toolId: runTool,
          dimId: cell.dimension_id,
          stageMetrics,
          provenance,
          diagnostics,
        });
      }
    }
    if (demoteReason) {
      cell.status = "unverified";
      delete cell.summary;
      delete cell.pinned_version;
      delete cell.verified_date;
      delete cell.source_type;
      delete cell.source_ref;
      demoted.push({
        tool_id: cell.tool_id,
        dimension_id: cell.dimension_id,
        run_id: runId,
        reason: demoteReason,
      });
    }
  }

  if (promoted.length > 0 && newestPromotedDate) {
    updated.updated_date = newestPromotedDate;
  }

  return { data: updated, promoted, rejected, demoted, runsChecked: runs.length };
}

/**
 * Verifies cross-file consistency between `docs/parity/harness.json` and
 * committed manifests under `bench/published/`.
 *
 * @param {Record<string, any>} data
 * @param {string | null} repoRoot
 * @returns {string[]}
 */
function checkPublishedManifestConsistency(data, repoRoot) {
  if (!repoRoot) return [];
  const resultsDir = path.join(repoRoot, "bench", "published");
  const errors = [];

  let runs;
  try {
    runs = discoverRuns(resultsDir);
  } catch (err) {
    return [
      `published manifest consistency check failed: ${err instanceof Error ? err.message : String(err)}`,
    ];
  }

  for (const run of runs) {
    const sourceRef = `bench/published/${run.run_id}/summary.json`;
    for (const [toolId, toolMeta] of Object.entries(run.tools ?? {})) {
      if (!isValidPinnedVersion(toolMeta?.version)) {
        errors.push(
          `${sourceRef}: tools.${toolId}.version ${JSON.stringify(toolMeta?.version)} is not a valid semver release tag or 7-40 char hex commit SHA`
        );
      }
    }
  }

  let syncResult;
  try {
    syncResult = syncPublishedManifests(data, { repoRoot, resultsDir });
  } catch (err) {
    errors.push(
      `published manifest consistency check failed: ${err instanceof Error ? err.message : String(err)}`
    );
    return errors;
  }

  if (syncResult.promoted.length > 0 || (syncResult.demoted?.length ?? 0) > 0) {
    const names = [
      ...syncResult.promoted.map((p) => `${p.tool_id} × ${p.dimension_id} (${p.source_ref})`),
      ...(syncResult.demoted ?? []).map((d) => `${d.tool_id} × ${d.dimension_id} (demote: ${d.reason})`),
    ].join(", ");
    errors.push(
      `docs/parity/harness.json is out of sync with committed manifests under bench/published/: ${names}. Run \`node scripts/check-parity-matrix.mjs --sync-manifests\` (or \`npm run sync:parity-manifests\`) to ingest them.`
    );
  }

  return errors;
}

/**
 * Escapes Markdown table cell text so pipes and newlines cannot break table layout.
 * @param {string} text
 * @returns {string}
 */
export function escapeCell(text) {
  return String(text)
    .replace(/\r?\n/g, " ")
    .replace(/\\/g, "\\\\")
    .replace(/\|/g, "\\|")
    .trim();
}

/**
 * Formats a source_ref for linking from docs/parity/harness.md.
 * @param {string} sourceRef
 * @returns {{ label: string, href: string }}
 */
function formatSourceLink(sourceRef) {
  if (/^https?:\/\//i.test(sourceRef)) {
    return { label: sourceRef, href: sourceRef };
  }
  const [filePart, anchor] = sourceRef.split("#");
  const rel = path.posix.relative("docs/parity", filePart);
  const href = anchor ? `${rel}#${anchor}` : rel;
  return { label: sourceRef, href };
}

/**
 * Deterministically renders docs/parity/harness.md from a validated harness.json object.
 *
 * @param {Record<string, any>} data
 * @returns {string}
 */
export function renderParityMatrixMarkdown(data) {
  const cellLookup = new Map();
  for (const cell of data.cells) {
    cellLookup.set(`${cell.tool_id}::${cell.dimension_id}`, cell);
  }

  const competitorSet = new Set(REQUIRED_COMPETITORS);
  let totalVerified = 0;
  let competitorVerified = 0;
  let competitorTotal = 0;

  for (const cell of data.cells) {
    if (cell.status === "verified") totalVerified++;
    if (competitorSet.has(cell.tool_id) && REQUIRED_DIMENSIONS.includes(cell.dimension_id)) {
      competitorTotal++;
      if (cell.status === "verified") competitorVerified++;
    }
  }

  const totalCells = data.cells.length;
  const competitorCount = data.tools.filter((t) => t.category === "competitor").length;
  const dimensionCount = data.dimensions.length;

  const lines = [
    "<!-- Generated by scripts/check-parity-matrix.mjs from docs/parity/harness.json. DO NOT EDIT DIRECTLY. -->",
    "",
    "# Manvi Harness Parity Matrix",
    "",
    `Versioned, source-cited capability parity matrix comparing **Manvi** against ${competitorCount} leading coding-agent harnesses across ${dimensionCount} capability dimensions.`,
    "",
    "- **Source data:** [`docs/parity/harness.json`](harness.json)",
    `- **Last updated:** ${data.updated_date}`,
    `- **Coverage:** ${totalVerified}/${totalCells} total cells verified · ${competitorVerified}/${competitorTotal} competitor cells verified`,
    "- **Regenerate:** `npm run gen:parity-matrix`",
    "- **Sync published runs:** `npm run sync:parity-manifests`",
    "- **Validate in CI:** `npm run check:parity-matrix`",
    "",
    "Every cell without a pinned version, ISO verification date (`YYYY-MM-DD`), and dated public source or reproduced benchmark run is explicitly marked `unverified`.",
    "",
    "The version in each cell is the one that cell was checked or measured against. Measured cells can use an older release than the documented capabilities in the same column.",
    "",
    "## Parity Matrix",
    "",
  ];

  // Header row: Dimension | Tool 1 | Tool 2 | ...
  const headerCells = ["Dimension", ...data.tools.map((t) => escapeCell(t.name))];
  lines.push(`| ${headerCells.join(" | ")} |`);
  lines.push(`| ${headerCells.map(() => "---").join(" | ")} |`);

  for (const dim of data.dimensions) {
    const row = [`**${escapeCell(dim.name)}**`];
    for (const tool of data.tools) {
      const cell = cellLookup.get(`${tool.id}::${dim.id}`);
      if (!cell || cell.status !== "verified") {
        row.push(cell?.blocker_reason ? `\`unverified\`: ${escapeCell(cell.blocker_reason)}` : "`unverified`");
      } else {
        const { href } = formatSourceLink(cell.source_ref);
        const summary = escapeCell(cell.summary);
        const version = escapeCell(cell.pinned_version);
        row.push(`${summary} ([${version}, ${cell.verified_date}](${href}))`);
      }
    }
    lines.push(`| ${row.join(" | ")} |`);
  }

  lines.push("");
  lines.push("## Verified Citations");
  lines.push("");

  const verifiedCells = [];
  for (const tool of data.tools) {
    for (const dim of data.dimensions) {
      const cell = cellLookup.get(`${tool.id}::${dim.id}`);
      if (cell && cell.status === "verified") {
        verifiedCells.push({ tool, dim, cell });
      }
    }
  }

  if (verifiedCells.length === 0) {
    lines.push("No verified cells recorded yet.");
  } else {
    lines.push("| Tool | Dimension | Pinned version | Verified date | Source type | Source |");
    lines.push("| --- | --- | --- | --- | --- | --- |");
    for (const { tool, dim, cell } of verifiedCells) {
      const { label, href } = formatSourceLink(cell.source_ref);
      lines.push(
        `| ${escapeCell(tool.name)} | ${escapeCell(dim.name)} | \`${escapeCell(cell.pinned_version)}\` | ${cell.verified_date} | \`${cell.source_type}\` | [${escapeCell(label)}](${href}) |`
      );
    }
  }

  lines.push("");
  lines.push("## Verification Paths");
  lines.push("");
  lines.push(
    "Every `tool_call_reliability` and `secret_containment` cell without a committed `reproduced_run` manifest records a reproducible verification path and its expected manifest path under `bench/published/`: zero-spend local commands (`local_deterministic` / `external_zero_spend`) run via `bench/external/local_peer_runner.py`, while closed-source peers (`external_paid_cloud`) require paid cloud API credentials."
  );
  lines.push("");

  const verificationRows = [];
  for (const tool of data.tools) {
    for (const dim of data.dimensions) {
      const cell = cellLookup.get(`${tool.id}::${dim.id}`);
      if (cell && cell.verification_path) {
        verificationRows.push({ tool, dim, vp: cell.verification_path });
      }
    }
  }

  if (verificationRows.length === 0) {
    lines.push("All verification-path cells are backed by committed `reproduced_run` artifacts.");
  } else {
    lines.push("| Tool | Dimension | Mode | Cost | Verification command | Expected manifest | Suite refs |");
    lines.push("| --- | --- | --- | --- | --- | --- | --- |");
    for (const { tool, dim, vp } of verificationRows) {
      const costLabel = vp.zero_spend ? "Zero-spend local" : "Paid cloud API";
      const refs = Array.isArray(vp.suite_refs) && vp.suite_refs.length > 0
        ? vp.suite_refs
            .map((ref) => {
              const { label, href } = formatSourceLink(ref);
              return `[${escapeCell(label)}](${href})`;
            })
            .join(", ")
        : "—";
      lines.push(
        `| ${escapeCell(tool.name)} | ${escapeCell(dim.name)} | \`${escapeCell(vp.mode)}\` | ${costLabel} | \`${escapeCell(vp.command)}\` | \`${escapeCell(vp.expected_manifest_path)}\` | ${refs} |`
      );
    }
  }

  lines.push("");
  lines.push("## Updating This Matrix");
  lines.push("");
  lines.push(
    "1. Edit `docs/parity/harness.json` and update the target cell with `status: \"verified\"`, `summary`, a strict `pinned_version` (semantic release tag such as `v1.2.3` or 7–40 character hex commit SHA), `verified_date` (`YYYY-MM-DD`), `source_type` (`public_doc` or `reproduced_run`), and `source_ref` (HTTPS URL or repo-relative benchmark/doc path such as `bench/published/<run_id>/summary.json`). For `tool_call_reliability` and `secret_containment`, either cite a `reproduced_run` or keep a structured `verification_path` (zero-spend local via `bench/external/local_peer_runner.py` for open-source peers, or `external_paid_cloud` for closed-source peers)."
  );
  lines.push("2. Or commit a validated v1 manifest under `bench/published/<run_id>/summary.json` and run `npm run sync:parity-manifests` to promote matching `tool_call_reliability` and `secret_containment` cells and regenerate `docs/parity/harness.md`, `docs/COMPARISON.md`, and `README.md`.");
  lines.push("3. Run `npm run gen:parity-matrix` to regenerate `docs/parity/harness.md`.");
  lines.push("4. Run `npm run check:parity-matrix` and `npm run check:benchmark-docs` to verify schema compliance and zero Markdown drift.");
  lines.push("");

  return lines.join("\n");
}

/**
 * Runs validation and either syncs manifests, generates, or checks the rendered Markdown file.
 *
 * @param {{ dataPath?: string, markdownPath?: string, repoRoot?: string | null, check?: boolean, syncManifests?: boolean }} [options]
 * @returns {{ ok: boolean, errors: string[], drifted: boolean, rendered?: string, promoted?: Array<Record<string, string>> }}
 */
export function runParityMatrix(options = {}) {
  const dataPath = options.dataPath ?? DATA_PATH;
  const markdownPath = options.markdownPath ?? MARKDOWN_PATH;
  const repoRoot = options.repoRoot === undefined ? REPO_ROOT : options.repoRoot;
  const check = Boolean(options.check);
  const syncManifests = Boolean(options.syncManifests);

  if (check && syncManifests) {
    return {
      ok: false,
      errors: ["cannot combine --check and --sync-manifests"],
      drifted: false,
    };
  }

  if (!fs.existsSync(dataPath)) {
    return { ok: false, errors: [`parity matrix data file not found: ${dataPath}`], drifted: false };
  }

  let parsed;
  try {
    parsed = JSON.parse(fs.readFileSync(dataPath, "utf8"));
  } catch (err) {
    return {
      ok: false,
      errors: [`failed to parse JSON in ${dataPath}: ${err instanceof Error ? err.message : String(err)}`],
      drifted: false,
    };
  }

  let promoted = [];
  if (syncManifests) {
    try {
      const synced = syncPublishedManifests(parsed, { repoRoot: repoRoot ?? REPO_ROOT });
      parsed = synced.data;
      promoted = synced.promoted;
    } catch (err) {
      return {
        ok: false,
        errors: [`manifest ingestion failed: ${err instanceof Error ? err.message : String(err)}`],
        drifted: false,
      };
    }
  }

  const errors = validateParityMatrix(parsed, { repoRoot });
  if (check && errors.length === 0) {
    errors.push(...checkPublishedManifestConsistency(parsed, repoRoot));
  }
  if (errors.length > 0) {
    return { ok: false, errors, drifted: false };
  }

  const rendered = renderParityMatrixMarkdown(parsed);

  if (check) {
    const actual = fs.existsSync(markdownPath) ? fs.readFileSync(markdownPath, "utf8") : null;
    if (actual !== rendered) {
      return {
        ok: false,
        errors: [
          `parity matrix Markdown drifted from docs/parity/harness.json (${markdownPath}). Run \`npm run gen:parity-matrix\` to regenerate.`,
        ],
        drifted: true,
        rendered,
      };
    }
    return { ok: true, errors: [], drifted: false, rendered };
  }

  if (syncManifests) {
    fs.writeFileSync(dataPath, JSON.stringify(parsed, null, 2) + "\n", "utf8");
  }
  fs.writeFileSync(markdownPath, rendered, "utf8");

  if (syncManifests && repoRoot) {
    const hasReadme = fs.existsSync(path.join(repoRoot, "README.md"));
    const hasComparison = fs.existsSync(path.join(repoRoot, "docs", "COMPARISON.md"));
    if (hasReadme && hasComparison) {
      const benchRes = runBenchmarkDocs({ check: false, repoRoot });
      if (!benchRes.ok) {
        return { ok: false, errors: [benchRes.message], drifted: false, rendered, promoted };
      }
    }
  }

  return { ok: true, errors: [], drifted: false, rendered, promoted };
}

function main() {
  const args = process.argv.slice(2);
  const check = args.includes("--check");
  const syncManifests = args.includes("--sync-manifests");
  const unknownArgs = args.filter((arg) => arg !== "--check" && arg !== "--sync-manifests");
  if (unknownArgs.length > 0) {
    console.error(`Unknown argument(s): ${unknownArgs.join(", ")}`);
    console.error("Usage: node scripts/check-parity-matrix.mjs [--check | --sync-manifests]");
    process.exit(2);
  }

  const result = runParityMatrix({ check, syncManifests });
  if (!result.ok) {
    console.error("Parity matrix validation failed:");
    for (const err of result.errors) {
      console.error(`  - ${err}`);
    }
    process.exit(1);
  }

  if (check) {
    console.log("Parity matrix JSON is valid and docs/parity/harness.md is up to date.");
  } else if (syncManifests) {
    console.log(
      `Synced published manifests (${result.promoted?.length ?? 0} cell(s) updated) and regenerated docs/parity/harness.md and benchmark docs.`
    );
  } else {
    console.log("Validated docs/parity/harness.json and generated docs/parity/harness.md.");
  }
}

if (process.argv[1] && path.resolve(process.argv[1]) === __filename) {
  main();
}
