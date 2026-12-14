#!/usr/bin/env node
/**
 * Contract check for docs/HARDENING_LEDGER.md.
 *
 * Ensures every defect table carries `Affected Tags` and `Fixed In` columns and
 * every data row specifies valid semver tag metadata (never empty or prose).
 *
 * Exit codes: 0 holds · 1 a check failed · 2 the check could not run.
 */
import { readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const DEFAULT_LEDGER = path.join(REPO_ROOT, "docs", "HARDENING_LEDGER.md");

const SEMVER = String.raw`v(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)`;
const MINOR_WILDCARD = String.raw`v(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)\.x`;

const AFFECTED_ITEM_RE = new RegExp(
  `^(?:(?:<=|<|>=|>)?${SEMVER}|${MINOR_WILDCARD}|${SEMVER}(?:–|-|\\.\\.)${SEMVER})$`,
);
const FIXED_ITEM_RE = new RegExp(`^(?:${SEMVER}|unreleased)$`);

/**
 * Splits a Markdown table row into trimmed cells, respecting escaped pipes (\|).
 * @param {string} line
 * @returns {string[]}
 */
export function splitTableRow(line) {
  const trimmed = line.trim();
  const inner = trimmed.replace(/^\|/, "").replace(/\|$/, "");
  /** @type {string[]} */
  const cells = [];
  let cur = "";
  for (let i = 0; i < inner.length; i += 1) {
    if (inner[i] === "\\" && inner[i + 1] === "|") {
      cur += "|";
      i += 1;
    } else if (inner[i] === "|") {
      cells.push(cur.trim());
      cur = "";
    } else {
      cur += inner[i];
    }
  }
  cells.push(cur.trim());
  return cells;
}

/**
 * Strips optional backticks around a metadata token.
 * @param {string} raw
 * @returns {string}
 */
function stripTicks(raw) {
  return raw.trim().replace(/^`+/, "").replace(/`+$/, "").trim();
}

/**
 * @param {string} value
 * @returns {boolean}
 */
export function isValidAffectedTags(value) {
  const cleaned = stripTicks(value);
  if (!cleaned) return false;
  const parts = cleaned.split(",").map(stripTicks).filter(Boolean);
  if (parts.length === 0) return false;
  return parts.every((p) => AFFECTED_ITEM_RE.test(p));
}

/**
 * @param {string} value
 * @returns {boolean}
 */
export function isValidFixedIn(value) {
  const cleaned = stripTicks(value);
  if (!cleaned) return false;
  const parts = cleaned.split(",").map(stripTicks).filter(Boolean);
  if (parts.length === 0) return false;
  return parts.every((p) => FIXED_ITEM_RE.test(p));
}

/**
 * Checks whether a Markdown line is a table separator row (|---|---|).
 * @param {string} line
 * @returns {boolean}
 */
function isSeparatorRow(line) {
  const trimmed = line.trim();
  if (!trimmed.startsWith("|")) return false;
  const cells = splitTableRow(trimmed);
  return cells.length > 0 && cells.every((c) => /^:?-{3,}:?$/.test(c));
}

/**
 * Validates all Markdown tables in a hardening ledger document.
 * @param {string} markdown
 * @param {string} [label]
 * @returns {{ tables: number, rows: number, errors: string[] }}
 */
export function checkHardeningLedger(markdown, label = "docs/HARDENING_LEDGER.md") {
  const lines = markdown.split(/\r?\n/);
  /** @type {string[]} */
  const errors = [];
  let tables = 0;
  let rows = 0;

  let i = 0;
  while (i < lines.length) {
    const line = lines[i].trim();
    if (line.startsWith("|") && i + 1 < lines.length && isSeparatorRow(lines[i + 1])) {
      tables += 1;
      const headerLineNo = i + 1;
      const headers = splitTableRow(line);
      const affectedIdx = headers.indexOf("Affected Tags");
      const fixedIdx = headers.indexOf("Fixed In");

      if (affectedIdx === -1) {
        errors.push(`${label}:${headerLineNo}: table header is missing 'Affected Tags' column`);
      }
      if (fixedIdx === -1) {
        errors.push(`${label}:${headerLineNo}: table header is missing 'Fixed In' column`);
      }

      i += 2; // skip header and separator
      let tableRows = 0;
      while (i < lines.length && lines[i].trim().startsWith("|")) {
        const rowLineNo = i + 1;
        const cells = splitTableRow(lines[i]);
        tableRows += 1;
        rows += 1;
        if (cells.length !== headers.length) {
          errors.push(
            `${label}:${rowLineNo}: expected ${headers.length} columns, found ${cells.length}`,
          );
        } else {
          if (affectedIdx !== -1 && !isValidAffectedTags(cells[affectedIdx])) {
            errors.push(
              `${label}:${rowLineNo}: invalid Affected Tags ${JSON.stringify(cells[affectedIdx])} (expected semver tag/range like v0.1.0, <v0.0.1, <=v0.0.5, v0.0.1–v0.0.2, or v0.1.x)`,
            );
          }
          if (fixedIdx !== -1 && !isValidFixedIn(cells[fixedIdx])) {
            errors.push(
              `${label}:${rowLineNo}: invalid Fixed In ${JSON.stringify(cells[fixedIdx])} (expected semver tag(s) like v0.1.2, v0.2.1 or 'unreleased')`,
            );
          }
        }
        i += 1;
      }
      if (tableRows === 0) {
        errors.push(`${label}:${headerLineNo}: table has no data rows`);
      }
      continue;
    }
    i += 1;
  }

  if (tables === 0) {
    errors.push(`${label}: found no Markdown defect tables`);
  }
  if (rows === 0) {
    errors.push(`${label}: found no defect rows`);
  }

  return { tables, rows, errors };
}

function main() {
  const target = process.argv[2] ? path.resolve(process.argv[2]) : DEFAULT_LEDGER;
  let content;
  try {
    content = readFileSync(target, "utf8");
  } catch (err) {
    console.error(`check-hardening-ledger: could not read ${target}: ${err instanceof Error ? err.message : String(err)}`);
    process.exit(2);
  }
  const result = checkHardeningLedger(content, path.relative(REPO_ROOT, target) || target);
  if (result.errors.length > 0) {
    for (const err of result.errors) {
      console.error(`check-hardening-ledger: ${err}`);
    }
    process.exit(1);
  }
  console.log(`check-hardening-ledger: ok (${result.tables} tables, ${result.rows} rows with valid semver tag metadata)`);
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  main();
}
