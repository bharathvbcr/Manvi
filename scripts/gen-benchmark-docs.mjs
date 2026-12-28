#!/usr/bin/env node
/**
 * Generate marker-delimited benchmark status and result blocks in Manvi
 * documentation from committed v1 benchmark manifests under
 * `bench/published/<run_id>/summary.json`.
 *
 * While no head-to-head MANVI benchmark artifacts exist, renders explicit
 * unverified disclosures rather than unbacked comparative latency claims.
 *
 * Modes:
 *   node scripts/gen-benchmark-docs.mjs          # regenerate all managed blocks
 *   node scripts/gen-benchmark-docs.mjs --check  # exit 1 with diff if any block drifted
 *
 * Zero third-party dependencies (Node.js built-ins only).
 */

import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const __filename = fileURLToPath(import.meta.url);
const __dirname = path.dirname(__filename);
export const REPO_ROOT = path.resolve(__dirname, "..");
export const RESULTS_DIR = path.join(REPO_ROOT, "bench", "published");

const VALID_UNITS = new Set(["s", "ms", "B_instr"]);
const VALID_PRIMARY_STATS = new Set(["min", "median"]);
// A manifest whose provider is a replay, fixture or scripted stand-in measured
// nothing about a model or a harness, so it can never be rendered as a measured
// result. The provider is named in the manifest; anything that is not a real
// provider adapter is refused rather than guessed at.
const SYNTHETIC_PROVIDER_RE = /(^|[^a-z])(replay|fixture|fake|mock|scripted|stub|synthetic|simulated)([^a-z]|$)/i;
const DATE_RE = /^\d{4}-\d{2}-\d{2}$/;

const GENERATED_BEGIN_RE = /^\s*<!--\s*BEGIN GENERATED:\s*[^>]+-->/;
const GENERATED_END_RE = /<!--\s*END GENERATED:\s*[^>]+-->/;
const FENCE_OPEN_RE = /^\s*(`{3,}|~{3,})\s*([^\s`~]*)/;
const LINTED_FENCE_LANGS = new Set(["text", "txt"]);
const CLAIM_LINT_IGNORE_RE = /<!--\s*claim-lint-ignore\b([\s\S]*?)-->/gi;
export const ALLOWED_SUPPRESSION_REASONS = new Set(["operational-timer"]);
export const DOC_CLASSES = Object.freeze({
  PUBLIC: "public",
  HISTORICAL_FROZEN: "historical-frozen",
  PREREGISTERED_RESEARCH: "preregistered-research",
});
const DOC_FILE_EXT_RE = /\.(?:md|html)$/i;
const PUBLIC_DOC_ROOT_DIRS = new Set([
  ".agents",
  ".github",
  "bench",
  "changelog.d",
  "contracts",
  "crates",
  "docs",
  "manvi",
  "native",
  "packages",
  "protocols",
  "scripts",
  "specs",
]);
const WALK_SKIP_DIRS = new Set([".git", "node_modules", "target", ".devcouncil"]);
const TABLE_SEPARATOR_RE = /^\|?\s*:?-{3,}:?\s*(\|\s*:?-{3,}:?\s*)+\|?$/;
const COMPETITOR_HEADER_RE =
  /\b(swe-agent|openhands|aider|claude\s*code|oh\s*my\s*pi|pi|kon|autogen|crewai|typical\s+agent\s+harnesses|interactive\s+coding\s+clis|competitor|comparator|other\s+harnesses)\b/i;
const MANVI_OR_DIM_HEADER_RE = /^\*{0,2}\s*(?:manvi(?:\s+harness)?|dimension|feature|category|metric)\s*\*{0,2}$/i;
const PUBLIC_URL_RE = /https?:\/\/\S+/i;
const INLINE_DATE_RE = /\b\d{4}-\d{2}-\d{2}\b/;
const UNVERIFIED_MARKER_RE = /\bunverified\b/i;
const BENCHMARK_MANIFEST_REF_RE = /(?:bench\/published\/|summary\.json)/i;
const ZERO_ALLOC_CLAIM_RE =
  /\b(?:zero[- ]alloc(?:ation)?|0[- ]alloc(?:ation)?|zero[- ]runtime[- ]overhead|0[- ]runtime[- ]overhead|0\s+bytes?\s+(?:on\s+idle|per\s+tick|alloc|allocated|overhead))\b/i;
const QUALITATIVE_PERF_CLAIM_RE =
  /\b(?:high[- ]performance|first[- ]class\s+local|orders?\s+of\s+magnitude)\b/i;
const SPEEDUP_CLAIM_RE =
  /\b\d+(?:\.\d+)?\s*(?:[x×]\s*(?:faster|slower|speedup|quicker|lower\s+latency|less\s+memory|less\s+overhead)|%\s*(?:faster|slower|speedup|lower\s+latency|less\s+memory|less\s+overhead|latency\s+reduction|memory\s+reduction))\b/i;
const SUBSECOND_LATENCY_RE =
  /(?:sub-?\s*)?\b\d+(?:\.\d+)?\s*(?:ns|us|µs|ms)\b/i;
const PERF_UNIT_RE =
  /(?:sub-?\s*)?\b\d+(?:\.\d+)?\s*(?:ns|us|µs|ms|sec|seconds|s(?=\s+(?:startup|latency|prefill|cold|warm|dispatch|ttft))|tok\/s|tokens\/s|ops\/s|req\/s|mb\/s|gb\/s|fps)\b/i;
const PERF_CONTEXT_RE =
  /\b(?:startup|latency|prefill|dispatch|overhead|throughput|benchmark|faster|slower|speedup|p50|p95|p99|cold\s+start|warm\s+start|idle\s+tick|render(?:ing)?|frame\s+time|alloc(?:ation)?s?|memory\s+footprint|ttft)\b/i;
const UI_SAFETY_TIMER_RE =
  /\b(?:quiet\s+period|activation\s+delay|debounce|cooldown|grace\s+period)\b/i;
const HTML_NBSP_RE = /(?:&nbsp;|&#160;|&#xa0;|\u00a0)/gi;
export const STATIC_CLAIM_LINT_DOCS = [
  "docs/TRADE_OFFS.md",
  "docs/PHILOSOPHY.md",
  "docs/README.md",
  "docs/TUI_AND_EVENT_SUBSYSTEM.md",
  "docs/ARCHITECTURE.md",
  "docs/04-visual-architecture-guide.html",
];

/**
 * Classify a repository-relative `.md` or `.html` path into an explicit
 * documentation policy class:
 *   - `historical-frozen`: `CHANGELOG.md`, `docs/archive/**`, `docs/releases/**`
 *   - `preregistered-research`: `bench/paper/**`, `bench/published/**`,
 *     `bench/tasks*\/**`, `bench/batching*\/**`, `bench/DESIGN.md`, `docs/research/**`
 *   - `public`: root docs and known documentation trees (`.github/`, `docs/`,
 *     `specs/`, `native/`, `bench/README.md`, etc.)
 *   - `null`: unclassified path (reported as an error in `--check` mode)
 *
 * @param {string} relPath
 * @returns {"public" | "historical-frozen" | "preregistered-research" | null}
 */
export function classifyDocPath(relPath) {
  if (typeof relPath !== "string" || relPath.length === 0) return null;
  const normalized = relPath.replace(/\\/g, "/").replace(/^\.\//, "");
  if (normalized.startsWith("/") || normalized.split("/").includes("..")) {
    return null;
  }
  if (!DOC_FILE_EXT_RE.test(normalized)) {
    return null;
  }

  if (
    normalized === "CHANGELOG.md" ||
    normalized.startsWith("docs/archive/") ||
    normalized.startsWith("docs/releases/")
  ) {
    return DOC_CLASSES.HISTORICAL_FROZEN;
  }

  if (
    normalized === "bench/DESIGN.md" ||
    normalized.startsWith("bench/paper/") ||
    normalized.startsWith("bench/published/") ||
    /^bench\/tasks[^/]*\//.test(normalized) ||
    /^bench\/batching[^/]*\//.test(normalized) ||
    normalized.startsWith("docs/research/")
  ) {
    return DOC_CLASSES.PREREGISTERED_RESEARCH;
  }

  const slashIdx = normalized.indexOf("/");
  if (slashIdx === -1) {
    return DOC_CLASSES.PUBLIC;
  }
  const topDir = normalized.slice(0, slashIdx);
  if (PUBLIC_DOC_ROOT_DIRS.has(topDir)) {
    return DOC_CLASSES.PUBLIC;
  }
  return null;
}

function walkDocFiles(rootDir, currentDir = rootDir, acc = []) {
  const entries = fs.readdirSync(currentDir, { withFileTypes: true });
  for (const entry of entries) {
    if (entry.isDirectory()) {
      if (WALK_SKIP_DIRS.has(entry.name)) continue;
      walkDocFiles(rootDir, path.join(currentDir, entry.name), acc);
    } else if (entry.isFile() && DOC_FILE_EXT_RE.test(entry.name)) {
      const rel = path.relative(rootDir, path.join(currentDir, entry.name)).replace(/\\/g, "/");
      acc.push(rel);
    }
  }
  return acc;
}

/**
 * Enumerate all tracked `.md` and `.html` files in a git repository, or fall
 * back to a deterministic directory walk for non-git fixture directories.
 *
 * @param {string} [repoRoot]
 * @returns {string[]}
 */
export function discoverDocFiles(repoRoot = REPO_ROOT) {
  if (fs.existsSync(path.join(repoRoot, ".git"))) {
    const raw = execFileSync("git", ["ls-files", "-z", "--", "*.md", "*.html"], {
      cwd: repoRoot,
      encoding: "utf8",
    });
    return raw
      .split("\0")
      .filter((rel) => rel.length > 0 && DOC_FILE_EXT_RE.test(rel) && fs.existsSync(path.join(repoRoot, rel)))
      .sort((a, b) => a.localeCompare(b));
  }
  return walkDocFiles(repoRoot).sort((a, b) => a.localeCompare(b));
}

function splitTableRow(line) {
  const trimmed = line.trim();
  if (!trimmed.includes("|")) return null;
  const stripped = trimmed.replace(/^\|/, "").replace(/\|$/, "");
  return stripped.split(/(?<!\\)\|/).map((cell) => cell.trim());
}

/**
 * Lint static prose and comparison tables outside `<!-- BEGIN GENERATED: ... -->`
 * and fenced code blocks for:
 *   1. Competitor comparison rows lacking a dated public URL or `unverified` marker.
 *   2. Unbacked numeric performance or `zero-allocation` claims without a benchmark
 *      manifest reference (`bench/published/` or `summary.json`).
 *
 * @param {string} content
 * @param {string} relPath
 * @returns {Array<{ file: string, line: number, rule: string, message: string }>}
 */
export function validateComparisonClaims(content, relPath) {
  const lines = content.split(/\r?\n/);
  const active = new Array(lines.length).fill(false);

  let inGenerated = false;
  /** @type {{ char: string, len: number, lintContents: boolean } | null} */
  let fence = null;

  for (let i = 0; i < lines.length; i += 1) {
    const line = lines[i];
    if (inGenerated) {
      if (GENERATED_END_RE.test(line)) {
        inGenerated = false;
      }
      continue;
    }
    if (fence) {
      const closeRe = new RegExp(`^\\s*${fence.char}{${fence.len},}\\s*$`);
      if (closeRe.test(line)) {
        fence = null;
        continue;
      }
      if (fence.lintContents) {
        active[i] = true;
      }
      continue;
    }
    if (GENERATED_BEGIN_RE.test(line)) {
      if (!GENERATED_END_RE.test(line)) {
        inGenerated = true;
      }
      continue;
    }
    const fenceMatch = FENCE_OPEN_RE.exec(line);
    if (fenceMatch) {
      const lang = (fenceMatch[2] ?? "").toLowerCase();
      fence = {
        char: fenceMatch[1][0],
        len: fenceMatch[1].length,
        lintContents: LINTED_FENCE_LANGS.has(lang),
      };
      continue;
    }
    active[i] = true;
  }

  /** @type {Array<{ file: string, line: number, rule: string, message: string }>} */
  const violations = [];
  const suppressedPerfLines = new Set();

  for (let i = 0; i < lines.length; i += 1) {
    if (!active[i]) continue;
    const line = lines[i];
    CLAIM_LINT_IGNORE_RE.lastIndex = 0;
    let match;
    let hasDirective = false;
    let allValid = true;
    while ((match = CLAIM_LINT_IGNORE_RE.exec(line)) !== null) {
      hasDirective = true;
      const raw = match[1].trim();
      const reasonMatch = /^:\s*([a-z0-9-]+)$/i.exec(raw);
      const reason = reasonMatch ? reasonMatch[1].toLowerCase() : "";
      if (!reason || !ALLOWED_SUPPRESSION_REASONS.has(reason)) {
        allValid = false;
        violations.push({
          file: relPath,
          line: i + 1,
          rule: "invalid-claim-lint-ignore",
          message: `Invalid claim-lint-ignore directive (${raw ? JSON.stringify(raw) : "missing reason"}). Allowed reasons: ${[...ALLOWED_SUPPRESSION_REASONS].join(", ")}.`,
        });
      }
    }
    if (hasDirective && allValid) {
      const remainder = line.replace(CLAIM_LINT_IGNORE_RE, "").trim();
      if (remainder.length === 0) {
        if (i + 1 < lines.length) {
          suppressedPerfLines.add(i + 1);
        }
      } else {
        suppressedPerfLines.add(i);
      }
    }
  }
  /** @type {{ competitorCols: Array<{ index: number, header: string }> } | null} */
  let activeTable = null;

  for (let i = 0; i < lines.length; i += 1) {
    if (!active[i]) {
      activeTable = null;
      continue;
    }
    const line = lines[i];
    const trimmed = line.trim();

    if (
      !activeTable &&
      trimmed.includes("|") &&
      i + 1 < lines.length &&
      active[i + 1] &&
      TABLE_SEPARATOR_RE.test(lines[i + 1].trim())
    ) {
      const headers = splitTableRow(line) ?? [];
      const competitorCols = [];
      for (let colIdx = 0; colIdx < headers.length; colIdx += 1) {
        const header = headers[colIdx];
        if (!MANVI_OR_DIM_HEADER_RE.test(header) && COMPETITOR_HEADER_RE.test(header)) {
          competitorCols.push({ index: colIdx, header });
        }
      }
      activeTable = { competitorCols };
      i += 1; // skip separator row
      continue;
    }

    if (activeTable) {
      if (trimmed.length === 0 || !trimmed.includes("|")) {
        activeTable = null;
      } else if (activeTable.competitorCols.length > 0) {
        const cells = splitTableRow(line) ?? [];
        for (const col of activeTable.competitorCols) {
          const cell = cells[col.index] ?? "";
          const hasDatedSource =
            (PUBLIC_URL_RE.test(cell) || BENCHMARK_MANIFEST_REF_RE.test(cell)) &&
            INLINE_DATE_RE.test(cell);
          const hasUnverified = UNVERIFIED_MARKER_RE.test(cell);
          if (!hasDatedSource && !hasUnverified) {
            violations.push({
              file: relPath,
              line: i + 1,
              rule: "unsourced-competitor-claim",
              message: `Competitor column "${col.header}" must cite a dated public URL (https://... + YYYY-MM-DD), a dated published benchmark manifest (bench/published/.../summary.json + YYYY-MM-DD), or explicitly state "unverified".`,
            });
          }
        }
      }
    }

    if (!suppressedPerfLines.has(i) && !BENCHMARK_MANIFEST_REF_RE.test(line)) {
      const claimLine = line.replace(HTML_NBSP_RE, " ");
      const isUiSafetyTimer = UI_SAFETY_TIMER_RE.test(claimLine) && !PERF_CONTEXT_RE.test(claimLine);
      if (ZERO_ALLOC_CLAIM_RE.test(claimLine)) {
        violations.push({
          file: relPath,
          line: i + 1,
          rule: "unbacked-performance-claim",
          message:
            'Unbacked "zero-allocation", "zero-runtime overhead", or 0-byte allocation claim outside generated benchmark blocks without a benchmark manifest reference.',
        });
      } else if (QUALITATIVE_PERF_CLAIM_RE.test(claimLine)) {
        violations.push({
          file: relPath,
          line: i + 1,
          rule: "unbacked-performance-claim",
          message:
            "Unbacked qualitative performance or superiority claim outside generated benchmark blocks without a benchmark manifest reference.",
        });
      } else if (
        SPEEDUP_CLAIM_RE.test(claimLine) ||
        (SUBSECOND_LATENCY_RE.test(claimLine) && !isUiSafetyTimer) ||
        (PERF_UNIT_RE.test(claimLine) && PERF_CONTEXT_RE.test(claimLine))
      ) {
        violations.push({
          file: relPath,
          line: i + 1,
          rule: "unbacked-performance-claim",
          message:
            "Unbacked numeric performance claim outside generated benchmark blocks without a benchmark manifest reference.",
        });
      }
    }
  }

  return violations;
}

/**
 * Validate a canonical v1 benchmark summary manifest (bench/summary.schema.json).
 * @param {unknown} manifest
 * @param {string} [sourceLabel]
 */
export function validateManifest(manifest, sourceLabel = "manifest") {
  if (!manifest || typeof manifest !== "object" || Array.isArray(manifest)) {
    throw new Error(`${sourceLabel}: manifest must be a JSON object`);
  }
  const m = /** @type {Record<string, any>} */ (manifest);
  if (m.schema_version !== 1) {
    throw new Error(`${sourceLabel}: schema_version must be 1 (got ${JSON.stringify(m.schema_version)})`);
  }
  for (const field of ["run_id", "session_id", "title", "report_path"]) {
    if (typeof m[field] !== "string" || m[field].trim().length === 0) {
      throw new Error(`${sourceLabel}: missing or empty required string field "${field}"`);
    }
  }
  if (typeof m.run_date !== "string" || !DATE_RE.test(m.run_date)) {
    throw new Error(`${sourceLabel}: run_date must match YYYY-MM-DD (got ${JSON.stringify(m.run_date)})`);
  }
  if (typeof m.provider !== "string" || m.provider.trim().length === 0) {
    throw new Error(`${sourceLabel}: missing or empty required string field "provider" (the provider adapter that produced the run)`);
  }
  if (SYNTHETIC_PROVIDER_RE.test(m.provider)) {
    throw new Error(
      `${sourceLabel}: provider ${JSON.stringify(m.provider)} is a replay or fixture provider; its cells are synthetic and cannot be published as measured results`
    );
  }
  if (!Array.isArray(m.raw_paths) || m.raw_paths.length === 0) {
    throw new Error(`${sourceLabel}: raw_paths must be a non-empty array`);
  }
  if (!Number.isInteger(m.repeat_count) || m.repeat_count < 1) {
    throw new Error(`${sourceLabel}: repeat_count must be an integer >= 1`);
  }
  if (typeof m.interleaved !== "boolean") {
    throw new Error(`${sourceLabel}: interleaved must be a boolean`);
  }
  if (!VALID_PRIMARY_STATS.has(m.primary_statistic)) {
    throw new Error(`${sourceLabel}: primary_statistic must be "min" or "median"`);
  }
  if (!m.tools || typeof m.tools !== "object" || Array.isArray(m.tools) || Object.keys(m.tools).length === 0) {
    throw new Error(`${sourceLabel}: tools must be a non-empty object`);
  }
  for (const [toolId, info] of Object.entries(m.tools)) {
    if (!info || typeof info !== "object" || typeof info.label !== "string" || typeof info.version !== "string") {
      throw new Error(`${sourceLabel}: tools.${toolId} must declare string label and version`);
    }
  }
  if (!Array.isArray(m.corpora) || m.corpora.length === 0) {
    throw new Error(`${sourceLabel}: corpora must be a non-empty array`);
  }
  for (const c of m.corpora) {
    if (!c || typeof c !== "object" || typeof c.name !== "string" || c.name.trim().length === 0) {
      throw new Error(`${sourceLabel}: every corpus entry must have a non-empty name`);
    }
  }
  if (!Array.isArray(m.metrics) || m.metrics.length === 0) {
    throw new Error(`${sourceLabel}: metrics must be a non-empty array`);
  }
  for (const [idx, row] of m.metrics.entries()) {
    if (!row || typeof row !== "object") {
      throw new Error(`${sourceLabel}: metrics[${idx}] must be an object`);
    }
    for (const f of ["corpus", "stage", "tool"]) {
      if (typeof row[f] !== "string" || row[f].length === 0) {
        throw new Error(`${sourceLabel}: metrics[${idx}].${f} must be a non-empty string`);
      }
    }
    if (!VALID_UNITS.has(row.unit)) {
      throw new Error(`${sourceLabel}: metrics[${idx}].unit "${row.unit}" is not supported`);
    }
    if (!Number.isInteger(row.n) || row.n < 1) {
      throw new Error(`${sourceLabel}: metrics[${idx}].n must be an integer >= 1`);
    }
    for (const numField of ["min", "median", "max"]) {
      if (typeof row[numField] !== "number" || !Number.isFinite(row[numField]) || row[numField] < 0) {
        throw new Error(`${sourceLabel}: metrics[${idx}].${numField} must be a non-negative finite number`);
      }
    }
    if (row.min > row.median + 1e-9 || row.median > row.max + 1e-9) {
      throw new Error(
        `${sourceLabel}: metrics[${idx}] violates min <= median <= max (${row.min}, ${row.median}, ${row.max})`
      );
    }
  }
  return m;
}

/**
 * Guard against mixing metrics from separate benchmark sessions or mismatched
 * corpora into one comparison table.
 *
 * @param {Array<{ session_id: string, corpora?: Array<{ name: string }> }>} items
 */
export function assertSameSession(items) {
  if (!Array.isArray(items) || items.length === 0) {
    throw new Error("assertSameSession requires at least one run or metric item");
  }
  const sessions = new Set(items.map((item) => item.session_id));
  if (sessions.size > 1) {
    throw new Error(
      `Cannot mix metrics from separate benchmark sessions (${[...sessions].join(", ")}) into a single comparison table`
    );
  }
  const corpusSignatures = new Set(
    items
      .filter((item) => Array.isArray(item.corpora))
      .map((item) =>
        item.corpora
          .map((c) => c.name)
          .slice()
          .sort()
          .join(",")
      )
  );
  if (corpusSignatures.size > 1) {
    throw new Error("Cannot mix metrics from different corpus sets into a single comparison table");
  }
}

/**
 * Format a metric's spread as `min / med / max <unit>`.
 * @param {{ min: number, median: number, max: number, unit: string }} metric
 * @param {number} [decimals]
 */
export function formatSpread(metric, decimals) {
  const d = decimals ?? (metric.unit === "ms" ? 1 : 2);
  const suffix = metric.unit === "B_instr" ? " B" : ` ${metric.unit}`;
  return `${metric.min.toFixed(d)} / ${metric.median.toFixed(d)} / ${metric.max.toFixed(d)}${suffix}`;
}

/**
 * Format a metric highlighting the primary statistic plus spread in parentheses.
 * @param {{ min: number, median: number, max: number, unit: string }} metric
 * @param {number} [decimals]
 * @param {boolean} [boldPrimary]
 * @param {"min" | "median"} [primary]
 */
export function formatPrimaryWithSpread(metric, decimals, boldPrimary = false, primary = "min") {
  const d = decimals ?? (metric.unit === "ms" ? 1 : 2);
  const unitSuffix = metric.unit === "B_instr" ? " B" : ` ${metric.unit}`;
  const mainVal = `${metric[primary].toFixed(d)}${unitSuffix}`;
  const lead = boldPrimary ? `**${mainVal}**` : mainVal;
  const spread =
    primary === "min"
      ? `med ${metric.median.toFixed(d)}, max ${metric.max.toFixed(d)}`
      : `min ${metric.min.toFixed(d)}, max ${metric.max.toFixed(d)}`;
  return `${lead} (${spread})`;
}

export const QUARANTINE_FILE = "quarantine.json";

const RUN_DIAGNOSTICS = new WeakMap();

/**
 * Load quarantined run IDs from `<resultsDir>/quarantine.json` (read-only registry).
 * Quarantined runs remain untouched on disk but are excluded from active docs and gates.
 *
 * @param {string} [resultsDir]
 * @returns {Set<string>}
 */
export function loadQuarantinedRunIds(resultsDir = RESULTS_DIR) {
  const registryPath = path.join(resultsDir, QUARANTINE_FILE);
  if (!fs.existsSync(registryPath)) return new Set();
  let parsed;
  try {
    parsed = JSON.parse(fs.readFileSync(registryPath, "utf8"));
  } catch (err) {
    throw new Error(
      `${registryPath}: failed to parse quarantine registry: ${err instanceof Error ? err.message : String(err)}`
    );
  }
  if (!parsed || typeof parsed !== "object" || parsed.schema_version !== 1) {
    throw new Error(`${registryPath}: schema_version must be 1`);
  }
  if (!Array.isArray(parsed.quarantined_runs)) {
    throw new Error(`${registryPath}: quarantined_runs must be an array`);
  }
  const ids = new Set();
  for (const [idx, entry] of parsed.quarantined_runs.entries()) {
    if (!entry || typeof entry !== "object" || typeof entry.run_id !== "string" || entry.run_id.trim().length === 0) {
      throw new Error(`${registryPath}: quarantined_runs[${idx}].run_id must be a non-empty string`);
    }
    ids.add(entry.run_id.trim());
  }
  return ids;
}

/**
 * Load the withdrawn stages from `<resultsDir>/quarantine.json`: run ID to stage
 * to reason. The rest of such a run stays in the docs; the withdrawn figures do
 * not, and no matrix cell may cite them.
 *
 * @param {string} [resultsDir]
 * @returns {Map<string, Map<string, string>>}
 */
export function loadWithdrawnStages(resultsDir = RESULTS_DIR) {
  const registryPath = path.join(resultsDir, QUARANTINE_FILE);
  const withdrawn = new Map();
  if (!fs.existsSync(registryPath)) return withdrawn;
  const entries = JSON.parse(fs.readFileSync(registryPath, "utf8")).withdrawn_stages ?? [];
  if (!Array.isArray(entries)) throw new Error(`${registryPath}: withdrawn_stages must be an array`);
  for (const [idx, entry] of entries.entries()) {
    for (const field of ["run_id", "stage", "reason"]) {
      if (typeof entry?.[field] !== "string" || entry[field].trim().length === 0) {
        throw new Error(`${registryPath}: withdrawn_stages[${idx}].${field} must be a non-empty string`);
      }
    }
    if (!withdrawn.has(entry.run_id)) withdrawn.set(entry.run_id, new Map());
    withdrawn.get(entry.run_id).set(entry.stage, entry.reason.trim());
  }
  return withdrawn;
}

/**
 * Load the cautions from `<resultsDir>/quarantine.json`: run ID to texts shown
 * with the run. A published run is not edited, so what is learned later goes here.
 *
 * @param {string} [resultsDir]
 * @returns {Map<string, string[]>}
 */
export function loadCautions(resultsDir = RESULTS_DIR) {
  const registryPath = path.join(resultsDir, QUARANTINE_FILE);
  const cautions = new Map();
  if (!fs.existsSync(registryPath)) return cautions;
  for (const [idx, entry] of (JSON.parse(fs.readFileSync(registryPath, "utf8")).cautions ?? []).entries()) {
    for (const field of ["run_id", "text"]) {
      if (typeof entry?.[field] !== "string" || entry[field].trim().length === 0) {
        throw new Error(`${registryPath}: cautions[${idx}].${field} must be a non-empty string`);
      }
    }
    cautions.set(entry.run_id, [...(cautions.get(entry.run_id) ?? []), entry.text.trim()]);
  }
  return cautions;
}

/**
 * Group the episodes that ended in an error (any stop_reason ending in
 * "_error"), per harness and reason, out of that harness's episodes. A timeout
 * is counted separately, and end_turn or a step limit is not an error.
 *
 * @param {Array<any>} episodes
 */
function summarizeErrorStops(episodes) {
  const totals = {};
  const groups = new Map();
  for (const ep of episodes) {
    if (!ep || typeof ep !== "object" || typeof ep.harness !== "string") continue;
    totals[ep.harness] = (totals[ep.harness] ?? 0) + 1;
    const reason = ep.stop_reason;
    if (typeof reason !== "string" || !reason.endsWith("_error")) continue;
    const key = `${ep.harness} ${reason}`;
    const group = groups.get(key) ?? { harness: ep.harness, reason, count: 0, deadlines: 0, walls: [] };
    group.count += 1;
    if (Array.isArray(ep.errors) && ep.errors.some((e) => /context deadline exceeded/i.test(String(e)))) {
      group.deadlines += 1;
    }
    if (typeof ep.wall_s === "number") group.walls.push(ep.wall_s);
    groups.set(key, group);
  }
  return [...groups.values()]
    .map((group) => ({ ...group, total: totals[group.harness] }))
    .sort((a, b) => a.harness.localeCompare(b.harness) || a.reason.localeCompare(b.reason));
}

/** "2/2 episodes ended as loop_error at 280.00 s" */
export function describeErrorStop({ count, total, reason, walls }) {
  let at = "";
  if (walls.length === count) {
    const low = Math.min(...walls).toFixed(2);
    const high = Math.max(...walls).toFixed(2);
    at = low === high ? ` at ${low} s` : ` at ${low} to ${high} s`;
  }
  return `${count}/${total} episodes ended as ${reason}${at}`;
}

/** Corpora whose tool_call_reliability timings are the episode_wall timings. */
function corporaRepeatingEpisodeWall(run) {
  const timings = (corpus, stage) =>
    run.metrics
      .filter((m) => m.corpus === corpus && m.stage === stage)
      .map((m) => JSON.stringify([m.tool, m.unit, m.n, m.min, m.median, m.max]))
      .sort()
      .join();
  return run.corpora
    .map((c) => c.name)
    .filter((name) => {
      const probe = timings(name, "tool_call_reliability");
      return probe !== "" && probe === timings(name, "episode_wall");
    });
}

/**
 * Extract pass rates, timeout counts, and degenerate verdicts from sibling
 * head_to_head.json / provenance.json artifacts in `runDir`.
 *
 * @param {Record<string, any>} run
 * @param {string | null} runDir
 */
export function extractRunDiagnostics(run, runDir) {
  /** @type {{ passRates: string[], totalEpisodes: number, timeoutCount: number, timeoutsByHarness: Record<string, number>, stepLimitsByHarness: Record<string, number>, withdrawn: Map<string, string>, cautions: string[], degenerateComparators: string[], allZeroPassRate: boolean, hasHeadToHead: boolean }} */
  const diag = {
    passRates: [],
    totalEpisodes: 0,
    timeoutCount: 0,
    timeoutsByHarness: {},
    stepLimitsByHarness: {},
    withdrawn: new Map(),
    cautions: [],
    degenerateComparators: [],
    allZeroPassRate: false,
    hasHeadToHead: false,
    errorStops: [],
  };
  if (!runDir || !fs.existsSync(runDir)) return diag;

  const h2hPath = path.join(runDir, "head_to_head.json");
  if (fs.existsSync(h2hPath)) {
    try {
      const h2h = JSON.parse(fs.readFileSync(h2hPath, "utf8"));
      if (h2h && typeof h2h === "object") {
        diag.hasHeadToHead = true;
        if (Array.isArray(h2h.harnesses)) {
          let armsCounted = 0;
          let armsZero = 0;
          for (const h of h2h.harnesses) {
            if (!h || typeof h !== "object" || typeof h.harness !== "string") continue;
            const denom =
              typeof h.n_usable === "number" && h.n_usable > 0
                ? h.n_usable
                : typeof h.n === "number"
                  ? h.n
                  : 0;
            const passed = typeof h.passed === "number" ? h.passed : 0;
            const rate =
              typeof h.pass_rate === "number"
                ? h.pass_rate
                : denom > 0
                  ? (100 * passed) / denom
                  : 0;
            if (denom > 0) {
              armsCounted += 1;
              if (passed === 0) armsZero += 1;
              diag.passRates.push(`${h.harness}=${passed}/${denom} (${rate.toFixed(1)}%)`);
            }
          }
          if (armsCounted > 0 && armsCounted === armsZero) {
            diag.allZeroPassRate = true;
          }
        }
        if (Array.isArray(h2h.paired_deltas)) {
          for (const d of h2h.paired_deltas) {
            if (d && typeof d === "object" && d.verdict === "degenerate" && typeof d.comparator === "string") {
              diag.degenerateComparators.push(d.comparator);
            }
          }
        }
        if (Array.isArray(h2h.episodes)) {
          diag.totalEpisodes = h2h.episodes.length;
          for (const ep of h2h.episodes) {
            if (!ep || typeof ep !== "object") continue;
            if (ep.stop_reason === "timeout" || ep.exit_code === 124) {
              diag.timeoutCount += 1;
              const harness = typeof ep.harness === "string" && ep.harness ? ep.harness : "unknown";
              diag.timeoutsByHarness[harness] = (diag.timeoutsByHarness[harness] ?? 0) + 1;
            } else if (ep.stop_reason === "max_steps" && typeof ep.harness === "string") {
              diag.stepLimitsByHarness[ep.harness] = (diag.stepLimitsByHarness[ep.harness] ?? 0) + 1;
            }
          }
          diag.errorStops = summarizeErrorStops(h2h.episodes);
        }
      }
    } catch {
      // Ignore malformed sibling diagnostics rather than crashing manifest loading.
    }
  }
  return diag;
}

/**
 * Discover all committed v1 benchmark manifests under `resultsDir`, sorted
 * newest-first by run_date then run_id. Quarantined runs listed in
 * `<resultsDir>/quarantine.json` are excluded by default.
 * @param {string} [resultsDir]
 * @param {{ includeQuarantined?: boolean }} [options]
 */
export function discoverRuns(resultsDir = RESULTS_DIR, options = {}) {
  if (!fs.existsSync(resultsDir)) return [];
  const quarantined = options.includeQuarantined ? new Set() : loadQuarantinedRunIds(resultsDir);
  const withdrawn = loadWithdrawnStages(resultsDir);
  const cautions = loadCautions(resultsDir);
  const entries = fs.readdirSync(resultsDir, { withFileTypes: true });
  const runs = [];
  for (const entry of entries) {
    if (!entry.isDirectory()) continue;
    if (quarantined.has(entry.name)) continue;
    const runDir = path.join(resultsDir, entry.name);
    const summaryPath = path.join(runDir, "summary.json");
    if (!fs.existsSync(summaryPath)) continue;
    const raw = JSON.parse(fs.readFileSync(summaryPath, "utf8"));
    if (raw && typeof raw === "object" && typeof raw.run_id === "string" && quarantined.has(raw.run_id)) {
      continue;
    }
    const validated = validateManifest(raw, summaryPath);
    const diagnostics = extractRunDiagnostics(validated, runDir);
    diagnostics.withdrawn = withdrawn.get(validated.run_id) ?? new Map();
    diagnostics.cautions = cautions.get(validated.run_id) ?? [];
    RUN_DIAGNOSTICS.set(validated, diagnostics);
    runs.push(validated);
  }
  runs.sort((a, b) => {
    if (a.run_date !== b.run_date) return b.run_date.localeCompare(a.run_date);
    return b.run_id.localeCompare(a.run_id);
  });
  return runs;
}

/** The warning a run with no usable pass rates carries, or null. */
function degenerateWarning(diag) {
  if (!diag?.hasHeadToHead || (diag.degenerateComparators.length === 0 && !diag.allZeroPassRate)) return null;
  const reasons = [];
  if (diag.degenerateComparators.length > 0) {
    reasons.push(`degenerate comparator verdicts (${diag.degenerateComparators.join(", ")})`);
  }
  if (diag.allZeroPassRate) {
    reasons.push("0.0% pass rate across all arms");
  }
  if (diag.timeoutCount > 0) {
    reasons.push(`${diag.timeoutCount}/${diag.totalEpisodes} episode timeouts`);
  }
  return `**Warning (degenerate verdict):** ${reasons.join("; ")}. Treat wall-time medians as diagnostic only, not comparative accuracy.`;
}

function renderSessionTable(run, relResultsBase) {
  assertSameSession([run]);
  const toolIds = Object.keys(run.tools);
  const toolHeaders = toolIds.map((id) => `${run.tools[id].label} (\`${run.tools[id].version}\`)`);
  const diag = RUN_DIAGNOSTICS.get(run) ?? null;
  const withdrawn = diag?.withdrawn ?? new Map();
  const stages = [...new Set(run.metrics.map((m) => m.stage))].filter((stage) => !withdrawn.has(stage));
  const corpora = run.corpora.filter((c) => run.metrics.some((m) => m.corpus === c.name && stages.includes(m.stage)));

  const rows = [];
  for (const corpus of corpora) {
    for (const stage of stages) {
      const cells = toolIds.map((toolId) => {
        const m = run.metrics.find((x) => x.corpus === corpus.name && x.stage === stage && x.tool === toolId);
        return m ? formatPrimaryWithSpread(m, undefined, false, run.primary_statistic) : "—";
      });
      if (cells.every((c) => c === "—")) continue;
      rows.push(`| ${corpus.name} | ${stage} | ${cells.join(" | ")} |`);
    }
  }

  const reportLink = `[${run.report_path}](${relResultsBase}/${run.run_id}/${run.report_path})`;
  const summaryLink = `[summary.json](${relResultsBase}/${run.run_id}/summary.json)`;
  const statDesc = `${run.primary_statistic}-of-${run.repeat_count}${run.interleaved ? " interleaved" : ""}`;
  const count = (byHarness) =>
    Object.entries(byHarness)
      .sort(([a], [b]) => a.localeCompare(b))
      .map(([h, n]) => `${h}=${n}`)
      .join(", ");
  const notes = (Array.isArray(run.notes) ? run.notes : []).map((note) => String(note).trim());
  const verdicts = notes.filter((note) => /^Verdict:/i.test(note));

  const lines = [
    `#### Session \`${run.session_id}\` (${run.run_date}, ${statDesc})`,
    "",
    `- **Title:** ${run.title}`,
    `- **Provider:** \`${run.provider}\``,
    `- **Corpora:** ${corpora.map((c) => c.name).join(", ")}`,
    `- **Raw data:** ${reportLink} · ${summaryLink}`,
  ];

  if (diag?.hasHeadToHead) {
    if (diag.passRates.length > 0) {
      lines.push(`- **Pass rates:** ${diag.passRates.join(", ")}`);
    }
    if (diag.timeoutCount > 0) {
      lines.push(
        `- **Timeouts:** ${diag.timeoutCount}/${diag.totalEpisodes} episodes were stopped by the time limit (${count(diag.timeoutsByHarness)})`
      );
    } else if (diag.totalEpisodes > 0) {
      lines.push(`- **Timeouts:** 0/${diag.totalEpisodes}`);
    }
    const stepLimits = Object.values(diag.stepLimitsByHarness).reduce((sum, n) => sum + n, 0);
    if (stepLimits > 0) {
      lines.push(
        `- **Request limit:** ${stepLimits}/${diag.totalEpisodes} episodes were stopped by the limit on model requests (${count(diag.stepLimitsByHarness)}), so their wall time is the time to the limit, not to an answer.`
      );
    }
    if (diag.errorStops.length > 0) {
      const stops = diag.errorStops.map((stop) => `${stop.harness} ${describeErrorStop(stop)}`).join("; ");
      lines.push(
        `- **Ended by an error:** ${stops}. These runs did not finish their work and are not in the timeout count, so their wall time is where they stopped, not the time to an answer.`
      );
      const deadlines = diag.errorStops.filter((stop) => stop.deadlines > 0);
      if (deadlines.length > 0) {
        const recorded = deadlines.map((stop) => `${stop.harness}=${stop.deadlines} recorded as ${stop.reason}`).join(", ");
        const hit = diag.timeoutCount + deadlines.reduce((sum, stop) => sum + stop.deadlines, 0);
        lines.push(
          `- **Stopped by a time limit:** ${hit}/${diag.totalEpisodes} episodes: ${diag.timeoutCount > 0 ? `the ${diag.timeoutCount} timeouts above, plus ` : ""}those that ended with "context deadline exceeded" (${recorded}).`
        );
      }
    }
    const warning = degenerateWarning(diag);
    if (warning) {
      lines.push("", `> ${warning}`);
    }
  }

  for (const caution of diag?.cautions ?? []) {
    lines.push(`- **Caution:** ${caution}`);
  }
  for (const [stage, reason] of withdrawn) {
    lines.push(`- **Withdrawn, not shown:** ${stage}. ${reason}`);
  }
  for (const corpus of withdrawn.has("tool_call_reliability") ? [] : corporaRepeatingEpisodeWall(run)) {
    lines.push(
      `- **tool_call_reliability** on ${corpus} repeats the episode_wall seconds; it is not a second measurement. What the probe adds is the pass count.`
    );
  }

  for (const verdict of verdicts) {
    lines.push("", `> **Verdict:** ${verdict.replace(/^Verdict:\s*/i, "")}`);
  }

  lines.push(
    "",
    `| Corpus | Stage | ${toolHeaders.join(" | ")} |`,
    `|---|---|${toolIds.map(() => "---:").join("|")}|`,
    ...rows
  );
  const shownAbove = diag?.hasHeadToHead && diag.passRates.length > 0 ? /^(Verdict|Pass rates):/i : /^Verdict:/i;
  const rest = notes.filter((note) => !shownAbove.test(note));
  if (rest.length > 0) {
    lines.push("", ...rest.map((note) => `- ${note}`));
  }
  return lines.join("\n");
}

/**
 * Render the full benchmark status block for docs/COMPARISON.md.
 *
 * @param {Array<Record<string, any>>} runs
 * @param {{ benchReadmeLink: string, schemaLink: string, relResultsBase: string, quarantinedRunIds?: Iterable<string> }} links
 */
export function renderBenchmarkStatusBlock(runs, { benchReadmeLink, schemaLink, relResultsBase, quarantinedRunIds = [] }) {
  if (runs.length === 0) {
    return [
      "> **Benchmark status: unverified (no committed head-to-head MANVI runs yet).**",
      ">",
      `> No committed head-to-head MANVI benchmark manifests currently exist under \`bench/published/\`. Startup latency, loopback endpoint discovery latency, local-model warm-vs-cold prefill latency, tool-dispatch latency, and head-to-head comparisons against other coding-agent harnesses (such as SWE-agent, OpenHands, Aider, Claude Code, Pi, Oh My Pi, or Kon) are **unmeasured / unverified** in this repository. Note that [\`bench/\`](${benchReadmeLink}) is a stdlib-only Python Meta-Harness ablation rig ("deliberately *not* MANVI") rather than a head-to-head benchmark of MANVI. To publish measured figures here, commit a validated v1 manifest matching [\`bench/summary.schema.json\`](${schemaLink}) under \`bench/published/<run_id>/summary.json\` and run \`npm run gen:benchmark-docs\`.`,
    ].join("\n");
  }

  const parts = [
    "**Committed MANVI benchmark runs (separate sessions — do not compare cells across sessions or different corpus sets):**",
    "",
  ];
  const quarantined = [...quarantinedRunIds].sort();
  if (quarantined.length > 0) {
    parts.push(
      `Also committed but quarantined, and not shown below: ${quarantined.map((id) => `\`${id}\``).join(", ")}. The reasons are in [quarantine.json](${relResultsBase}/${QUARANTINE_FILE}).`,
      ""
    );
  }
  for (const run of runs) {
    parts.push(renderSessionTable(run, relResultsBase), "");
  }
  return parts.join("\n").trimEnd();
}

/**
 * Render the short README block: one bullet per committed run with its pass
 * rates and every verdict, caution and degenerate warning in full. Tables and
 * run notes stay in docs/COMPARISON.md. With no runs it is the same
 * "unverified" disclosure as the full block.
 *
 * @param {Array<Record<string, any>>} runs
 * @param {{ benchReadmeLink: string, schemaLink: string, relResultsBase: string, comparisonLink: string, quarantinedRunIds?: Iterable<string> }} links
 */
export function renderBenchmarkSummaryBlock(runs, links) {
  if (runs.length === 0) return renderBenchmarkStatusBlock(runs, links);
  const { relResultsBase, comparisonLink, quarantinedRunIds = [] } = links;
  const parts = [
    `Committed runs, newest first. Each is a separate session, so do not compare one run with another. Timings, limits and withdrawn measurements are in the [full results](${comparisonLink}).`,
    "",
  ];
  for (const run of runs) {
    const diag = RUN_DIAGNOSTICS.get(run) ?? null;
    const notes = (Array.isArray(run.notes) ? run.notes : []).map((note) => String(note).trim());
    const said = [
      ...(diag?.hasHeadToHead && diag.passRates.length > 0 ? [`**Pass rates:** ${diag.passRates.join(", ")}.`] : []),
      ...notes.filter((note) => /^Verdict:/i.test(note)).map((note) => `**Verdict:** ${note.replace(/^Verdict:\s*/i, "")}`),
      ...(diag?.cautions ?? []).map((caution) => `**Caution:** ${caution}`),
      ...[degenerateWarning(diag)].filter(Boolean),
    ];
    parts.push(`- **${run.title}** (${run.run_date}, [report](${relResultsBase}/${run.run_id}/${run.report_path})). ${said.join(" ")}`.trimEnd());
  }
  const quarantined = [...quarantinedRunIds].length;
  if (quarantined > 0) {
    parts.push("", `Quarantined and not shown: ${quarantined} more, with [the reasons](${relResultsBase}/${QUARANTINE_FILE}).`);
  }
  return parts.join("\n");
}

/**
 * Replace the contents inside `<!-- BEGIN GENERATED: <blockId> -->` and
 * `<!-- END GENERATED: <blockId> -->` while preserving leading indentation.
 *
 * @param {string} content
 * @param {string} blockId
 * @param {string} renderedBody
 */
export function replaceGeneratedBlock(content, blockId, renderedBody) {
  const beginMarker = `<!-- BEGIN GENERATED: ${blockId} -->`;
  const endMarker = `<!-- END GENERATED: ${blockId} -->`;

  const beginIdx = content.indexOf(beginMarker);
  if (beginIdx === -1) {
    throw new Error(`Missing start marker "${beginMarker}"`);
  }
  if (content.indexOf(beginMarker, beginIdx + beginMarker.length) !== -1) {
    throw new Error(`Duplicate start marker "${beginMarker}"`);
  }
  const endIdx = content.indexOf(endMarker);
  if (endIdx === -1) {
    throw new Error(`Missing end marker "${endMarker}"`);
  }
  if (content.indexOf(endMarker, endIdx + endMarker.length) !== -1) {
    throw new Error(`Duplicate end marker "${endMarker}"`);
  }
  if (endIdx < beginIdx) {
    throw new Error(`End marker appears before start marker for "${blockId}"`);
  }

  const lineStart = content.lastIndexOf("\n", beginIdx) + 1;
  const indent = content.slice(lineStart, beginIdx);
  const endLineStart = content.lastIndexOf("\n", endIdx) + 1;
  const endIndent = content.slice(endLineStart, endIdx);

  const indentedBody = renderedBody
    .split("\n")
    .map((line) => (line.length > 0 ? `${indent}${line}` : ""))
    .join("\n");

  const before = content.slice(0, beginIdx + beginMarker.length);
  const after = content.slice(endLineStart);
  return `${before}\n${indentedBody}\n${endIndent}${after.slice(endIndent.length)}`;
}

/**
 * Compute all managed target files for a given Manvi repository root.
 * @param {string} [repoRoot]
 */
export function renderAllTargets(repoRoot = REPO_ROOT) {
  const resultsDir = path.join(repoRoot, "bench", "published");
  const runs = discoverRuns(resultsDir);
  const quarantinedRunIds = loadQuarantinedRunIds(resultsDir);

  const targets = [
    {
      relPath: "README.md",
      blocks: [
        {
          id: "readme-benchmark-status",
          body: renderBenchmarkSummaryBlock(runs, {
            comparisonLink: "docs/COMPARISON.md#architectural-summary--versioned-parity-matrix",
            benchReadmeLink: "bench/README.md",
            schemaLink: "bench/summary.schema.json",
            relResultsBase: "bench/published",
            quarantinedRunIds,
          }),
        },
      ],
    },
    {
      relPath: "docs/COMPARISON.md",
      blocks: [
        {
          id: "comparison-benchmark-status",
          body: renderBenchmarkStatusBlock(runs, {
            benchReadmeLink: "../bench/README.md",
            schemaLink: "../bench/summary.schema.json",
            relResultsBase: "../bench/published",
            quarantinedRunIds,
          }),
        },
      ],
    },
  ];

  return targets.map((t) => {
    const absPath = path.join(repoRoot, t.relPath);
    const original = fs.readFileSync(absPath, "utf8");
    let updated = original;
    for (const block of t.blocks) {
      updated = replaceGeneratedBlock(updated, block.id, block.body);
    }
    return {
      relPath: t.relPath,
      absPath,
      original,
      updated,
      changed: original !== updated,
    };
  });
}

function formatLineDiff(relPath, before, after) {
  const oldLines = before.split("\n");
  const newLines = after.split("\n");
  const maxLen = Math.max(oldLines.length, newLines.length);
  const diffLines = [`--- a/${relPath}`, `+++ b/${relPath}`];
  let shown = 0;
  for (let i = 0; i < maxLen; i += 1) {
    if (oldLines[i] === newLines[i]) continue;
    diffLines.push(`@@ line ${i + 1} @@`);
    if (oldLines[i] !== undefined) diffLines.push(`- ${oldLines[i]}`);
    if (newLines[i] !== undefined) diffLines.push(`+ ${newLines[i]}`);
    shown += 1;
    if (shown >= 30) {
      diffLines.push("... (diff truncated)");
      break;
    }
  }
  return diffLines.join("\n");
}

/**
 * Run generator or drift check.
 * @param {{ check?: boolean, repoRoot?: string }} [options]
 */
export function run({ check = false, repoRoot = REPO_ROOT } = {}) {
  const results = renderAllTargets(repoRoot);
  const drifted = results.filter((r) => r.changed);

  if (check) {
    const targetContentByRel = new Map(results.map((r) => [r.relPath, r.original]));
    const docFiles = discoverDocFiles(repoRoot);
    const counts = {
      [DOC_CLASSES.PUBLIC]: 0,
      [DOC_CLASSES.HISTORICAL_FROZEN]: 0,
      [DOC_CLASSES.PREREGISTERED_RESEARCH]: 0,
    };
    const violations = [];

    for (const relPath of docFiles) {
      const docClass = classifyDocPath(relPath);
      if (docClass === null) {
        violations.push({
          file: relPath,
          line: 1,
          rule: "unclassified-doc-path",
          message: `Documentation file "${relPath}" is not assigned to any doc-class policy (public, historical-frozen, or preregistered-research).`,
        });
        continue;
      }
      counts[docClass] += 1;
      if (docClass !== DOC_CLASSES.PUBLIC) {
        continue;
      }
      const content = targetContentByRel.get(relPath) ?? fs.readFileSync(path.join(repoRoot, relPath), "utf8");
      violations.push(...validateComparisonClaims(content, relPath));
    }

    if (drifted.length > 0 || violations.length > 0) {
      const parts = [];
      if (drifted.length > 0) {
        const details = drifted.map((r) => formatLineDiff(r.relPath, r.original, r.updated)).join("\n\n");
        parts.push(
          `Benchmark documentation drifted in ${drifted.length} file(s): ${drifted.map((r) => r.relPath).join(", ")}\n` +
            `Run \`npm run gen:benchmark-docs\` to regenerate.\n\n${details}`
        );
      }
      if (violations.length > 0) {
        const formatted = violations.map((v) => `${v.file}:${v.line}: [${v.rule}] ${v.message}`).join("\n");
        parts.push(`Comparison claim lint failed with ${violations.length} violation(s):\n${formatted}`);
      }
      return {
        ok: false,
        drifted: drifted.map((r) => r.relPath),
        violations,
        classified: counts,
        message: parts.join("\n\n"),
      };
    }
    return {
      ok: true,
      drifted: [],
      violations: [],
      classified: counts,
      message: `All ${results.length} benchmark documentation files match committed artifacts; classified ${docFiles.length} doc files (${counts[DOC_CLASSES.PUBLIC]} public linted, ${counts[DOC_CLASSES.HISTORICAL_FROZEN]} historical-frozen skipped, ${counts[DOC_CLASSES.PREREGISTERED_RESEARCH]} preregistered-research skipped).`,
    };
  }

  for (const r of drifted) {
    fs.writeFileSync(r.absPath, r.updated, "utf8");
  }
  return {
    ok: true,
    drifted: drifted.map((r) => r.relPath),
    message:
      drifted.length > 0
        ? `Updated ${drifted.length} benchmark documentation file(s): ${drifted.map((r) => r.relPath).join(", ")}`
        : `All ${results.length} benchmark documentation files are already up to date.`,
  };
}

function main() {
  const args = process.argv.slice(2);
  const check = args.includes("--check");
  const res = run({ check });
  if (!res.ok) {
    console.error(res.message);
    process.exit(1);
  }
  console.log(res.message);
}

if (process.argv[1] && path.resolve(process.argv[1]) === __filename) {
  main();
}
