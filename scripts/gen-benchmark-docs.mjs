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
          const hasDatedSource = PUBLIC_URL_RE.test(cell) && INLINE_DATE_RE.test(cell);
          const hasUnverified = UNVERIFIED_MARKER_RE.test(cell);
          if (!hasDatedSource && !hasUnverified) {
            violations.push({
              file: relPath,
              line: i + 1,
              rule: "unsourced-competitor-claim",
              message: `Competitor column "${col.header}" must cite a dated public URL (https://... + YYYY-MM-DD) or explicitly state "unverified".`,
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

/**
 * Discover all committed v1 benchmark manifests under `resultsDir`, sorted
 * newest-first by run_date then run_id.
 * @param {string} [resultsDir]
 */
export function discoverRuns(resultsDir = RESULTS_DIR) {
  if (!fs.existsSync(resultsDir)) return [];
  const entries = fs.readdirSync(resultsDir, { withFileTypes: true });
  const runs = [];
  for (const entry of entries) {
    if (!entry.isDirectory()) continue;
    const summaryPath = path.join(resultsDir, entry.name, "summary.json");
    if (!fs.existsSync(summaryPath)) continue;
    const raw = JSON.parse(fs.readFileSync(summaryPath, "utf8"));
    runs.push(validateManifest(raw, summaryPath));
  }
  runs.sort((a, b) => {
    if (a.run_date !== b.run_date) return b.run_date.localeCompare(a.run_date);
    return b.run_id.localeCompare(a.run_id);
  });
  return runs;
}

function renderSessionTable(run, relResultsBase) {
  assertSameSession([run]);
  const toolIds = Object.keys(run.tools);
  const toolHeaders = toolIds.map((id) => `${run.tools[id].label} (\`${run.tools[id].version}\`)`);
  const stages = [...new Set(run.metrics.map((m) => m.stage))];

  const rows = [];
  for (const corpus of run.corpora) {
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

  const lines = [
    `#### Session \`${run.session_id}\` (${run.run_date}, ${statDesc})`,
    "",
    `- **Title:** ${run.title}`,
    `- **Provider:** \`${run.provider}\``,
    `- **Corpora:** ${run.corpora.map((c) => c.name).join(", ")}`,
    `- **Raw data:** ${reportLink} · ${summaryLink}`,
    "",
    `| Corpus | Stage | ${toolHeaders.join(" | ")} |`,
    `|---|---|${toolIds.map(() => "---:").join("|")}|`,
    ...rows,
  ];
  if (Array.isArray(run.notes) && run.notes.length > 0) {
    lines.push("");
    for (const note of run.notes) {
      lines.push(`- ${note}`);
    }
  }
  return lines.join("\n");
}

/**
 * Render the benchmark status block for README.md or docs/COMPARISON.md.
 *
 * @param {Array<Record<string, any>>} runs
 * @param {{ benchReadmeLink: string, schemaLink: string, relResultsBase: string }} links
 */
export function renderBenchmarkStatusBlock(runs, { benchReadmeLink, schemaLink, relResultsBase }) {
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
  for (const run of runs) {
    parts.push(renderSessionTable(run, relResultsBase), "");
  }
  return parts.join("\n").trimEnd();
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

  const targets = [
    {
      relPath: "README.md",
      blocks: [
        {
          id: "readme-benchmark-status",
          body: renderBenchmarkStatusBlock(runs, {
            benchReadmeLink: "bench/README.md",
            schemaLink: "bench/summary.schema.json",
            relResultsBase: "bench/published",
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
