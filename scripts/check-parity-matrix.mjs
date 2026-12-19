#!/usr/bin/env node
/**
 * Manvi harness parity matrix validator and deterministic Markdown renderer.
 *
 * Single source of truth: docs/parity/harness.json
 * Rendered output:        docs/parity/harness.md
 *
 * Modes:
 *   node scripts/check-parity-matrix.mjs          # validate JSON and write docs/parity/harness.md
 *   node scripts/check-parity-matrix.mjs --check  # validate JSON and fail if docs/parity/harness.md drifted
 *
 * Zero third-party dependencies (Node.js built-ins only).
 */

import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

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

export const VERIFICATION_PATH_DIMENSIONS = [
  "tool_call_reliability",
  "secret_containment",
];

const VALID_CATEGORIES = new Set(["internal", "competitor"]);
const VALID_STATUSES = new Set(["verified", "unverified"]);
const VALID_SOURCE_TYPES = new Set(["public_doc", "reproduced_run"]);
const VALID_VERIFICATION_MODES = new Set(["local_deterministic", "external_zero_spend"]);
const ISO_DATE_RE = /^(\d{4})-(\d{2})-(\d{2})$/;
const HEX_SHA_RE = /^[0-9a-f]{7,40}$/i;
const SEMVER_TAG_RE = /^(?:[a-z][a-z0-9._-]*[-/@])?v?\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$/;

/**
 * Validates that a pinned_version is either a semantic release tag
 * (e.g. "v2.1.353", "rust-v0.179.0", "1.0.0") or a 7-to-40-character
 * hexadecimal commit SHA (e.g. "d995ce9371fa"). Rejects generic doc labels.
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
 */
function validateVerificationPath(vp, prefix, repoRoot, errors) {
  if (typeof vp !== "object" || vp === null || Array.isArray(vp)) {
    errors.push(`${prefix}: "verification_path" must be an object`);
    return;
  }
  const obj = /** @type {Record<string, unknown>} */ (vp);
  if (typeof obj.mode !== "string" || !VALID_VERIFICATION_MODES.has(obj.mode)) {
    errors.push(
      `${prefix}: verification_path "mode" must be one of ${[...VALID_VERIFICATION_MODES].join(", ")}, got ${JSON.stringify(obj.mode)}`
    );
  }
  if (obj.zero_spend !== true) {
    errors.push(`${prefix}: verification_path "zero_spend" must be true`);
  }
  if (typeof obj.command !== "string" || obj.command.trim().length === 0) {
    errors.push(`${prefix}: verification_path is missing required non-empty "command"`);
  }
  const manifestErr = validateExpectedManifestPath(obj.expected_manifest_path);
  if (manifestErr) {
    errors.push(`${prefix}: verification_path has ${manifestErr}`);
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
          validateVerificationPath(c.verification_path, prefix, repoRoot, errors);
        }
      } else if (c.verification_path !== undefined) {
        validateVerificationPath(c.verification_path, prefix, repoRoot, errors);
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
    "- **Validate in CI:** `npm run check:parity-matrix`",
    "",
    "Every cell without a pinned version, ISO verification date (`YYYY-MM-DD`), and dated public source or reproduced benchmark run is explicitly marked `unverified`.",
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
        row.push("`unverified`");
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
    "Every `tool_call_reliability` and `secret_containment` cell without a committed `reproduced_run` manifest records a reproducible, zero-spend local verification path and its expected manifest path under `bench/published/`."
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
    lines.push("| Tool | Dimension | Mode | Zero-spend command | Expected manifest | Suite refs |");
    lines.push("| --- | --- | --- | --- | --- | --- |");
    for (const { tool, dim, vp } of verificationRows) {
      const refs = Array.isArray(vp.suite_refs) && vp.suite_refs.length > 0
        ? vp.suite_refs
            .map((ref) => {
              const { label, href } = formatSourceLink(ref);
              return `[${escapeCell(label)}](${href})`;
            })
            .join(", ")
        : "—";
      lines.push(
        `| ${escapeCell(tool.name)} | ${escapeCell(dim.name)} | \`${escapeCell(vp.mode)}\` | \`${escapeCell(vp.command)}\` | \`${escapeCell(vp.expected_manifest_path)}\` | ${refs} |`
      );
    }
  }

  lines.push("");
  lines.push("## Updating This Matrix");
  lines.push("");
  lines.push(
    "1. Edit `docs/parity/harness.json` and update the target cell with `status: \"verified\"`, `summary`, a strict `pinned_version` (semantic release tag such as `v1.2.3` or 7–40 character hex commit SHA), `verified_date` (`YYYY-MM-DD`), `source_type` (`public_doc` or `reproduced_run`), and `source_ref` (HTTPS URL or repo-relative benchmark/doc path such as `bench/published/<run_id>/summary.json`). For `tool_call_reliability` and `secret_containment`, either cite a `reproduced_run` or keep a zero-spend `verification_path`."
  );
  lines.push("2. Run `npm run gen:parity-matrix` to regenerate `docs/parity/harness.md`.");
  lines.push("3. Run `npm run check:parity-matrix` to verify schema compliance and zero Markdown drift.");
  lines.push("");

  return lines.join("\n");
}

/**
 * Runs validation and either generates or checks the rendered Markdown file.
 *
 * @param {{ dataPath?: string, markdownPath?: string, repoRoot?: string | null, check?: boolean }} [options]
 * @returns {{ ok: boolean, errors: string[], drifted: boolean, rendered?: string }}
 */
export function runParityMatrix(options = {}) {
  const dataPath = options.dataPath ?? DATA_PATH;
  const markdownPath = options.markdownPath ?? MARKDOWN_PATH;
  const repoRoot = options.repoRoot === undefined ? REPO_ROOT : options.repoRoot;
  const check = Boolean(options.check);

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

  const errors = validateParityMatrix(parsed, { repoRoot });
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

  fs.writeFileSync(markdownPath, rendered, "utf8");
  return { ok: true, errors: [], drifted: false, rendered };
}

function main() {
  const args = process.argv.slice(2);
  const check = args.includes("--check");
  const unknownArgs = args.filter((arg) => arg !== "--check");
  if (unknownArgs.length > 0) {
    console.error(`Unknown argument(s): ${unknownArgs.join(", ")}`);
    console.error("Usage: node scripts/check-parity-matrix.mjs [--check]");
    process.exit(2);
  }

  const result = runParityMatrix({ check });
  if (!result.ok) {
    console.error("Parity matrix validation failed:");
    for (const err of result.errors) {
      console.error(`  - ${err}`);
    }
    process.exit(1);
  }

  if (check) {
    console.log("Parity matrix JSON is valid and docs/parity/harness.md is up to date.");
  } else {
    console.log("Validated docs/parity/harness.json and generated docs/parity/harness.md.");
  }
}

if (process.argv[1] && path.resolve(process.argv[1]) === __filename) {
  main();
}
