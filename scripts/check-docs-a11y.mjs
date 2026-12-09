#!/usr/bin/env node
// Check structural WCAG 2.2 Level A HTML accessibility invariants across
// tracked HTML documentation using jsdom (no browser or extra packages).
//
//   node scripts/check-docs-a11y.mjs            # every tracked docs/*.html file
//   node scripts/check-docs-a11y.mjs FILE...    # named files, for debugging
//
// Rules enforced on every HTML document:
//   1. landmark-one-main / region: exactly one <main> landmark, and all
//      visible primary content in <body> lives inside a landmark.
//   2. skip-link: a focusable skip link before <main> targets <main>.
//   3. heading-order: monotonic heading levels (h1-h6) with no skipped levels.
//   4. table-semantics: every data <table> has a non-empty <caption> (or
//      aria-label / aria-labelledby) and every <th> carries a valid scope.
//
// Exit status is 0 only when every file passes all rules and, in tracked-file
// mode, at least MIN_FILES HTML files were scanned.

import fs from "fs";
import path from "path";
import { pathToFileURL } from "url";
import { execFileSync } from "child_process";
import { JSDOM } from "jsdom";

const MIN_FILES = 1;
const VALID_SCOPES = new Set(["col", "row", "colgroup", "rowgroup"]);
const LANDMARK_ROLES = new Set([
  "banner",
  "navigation",
  "main",
  "complementary",
  "contentinfo",
  "search",
  "region",
]);
const IGNORED_TAGS = new Set(["SCRIPT", "STYLE", "TEMPLATE", "NOSCRIPT", "LINK", "META"]);

const repoRoot = path.resolve(path.dirname(new URL(import.meta.url).pathname), "..");

function trackedHtmlDocFiles() {
  const out = execFileSync("git", ["ls-files", "docs/*.html"], { cwd: repoRoot, encoding: "utf8" });
  return out.split("\n").filter(Boolean).filter((f) => fs.existsSync(path.join(repoRoot, f)));
}

function isHidden(el) {
  if (!el || el.nodeType !== 1) return false;
  if (el.hasAttribute("hidden")) return true;
  if (el.getAttribute("aria-hidden") === "true") return true;
  return false;
}

function hasAccessibleName(el, doc) {
  const ariaLabel = (el.getAttribute("aria-label") || "").trim();
  if (ariaLabel.length > 0) return true;
  const labelledBy = (el.getAttribute("aria-labelledby") || "").trim();
  if (labelledBy.length > 0) {
    const ids = labelledBy.split(/\s+/);
    const text = ids
      .map((id) => doc.getElementById(id)?.textContent?.trim() || "")
      .join(" ")
      .trim();
    if (text.length > 0) return true;
  }
  return false;
}

function isLandmark(el, doc) {
  const role = (el.getAttribute("role") || "").trim().toLowerCase();
  if (role === "none" || role === "presentation") return false;
  if (LANDMARK_ROLES.has(role)) return true;

  const tag = el.tagName;
  if (tag === "MAIN" || tag === "NAV" || tag === "ASIDE") return true;
  if (tag === "HEADER" || tag === "FOOTER") return true;
  if ((tag === "SECTION" || tag === "FORM") && hasAccessibleName(el, doc)) return true;
  return false;
}

function findPrimarySkipLink(doc, mainEl) {
  const mainId = mainEl ? (mainEl.getAttribute("id") || "").trim() : "";
  const links = [...doc.querySelectorAll("a[href]")].filter((a) => !isHidden(a));
  for (const a of links) {
    const href = (a.getAttribute("href") || "").trim();
    if (!href.startsWith("#") || href.length <= 1) continue;
    const targetId = href.slice(1);
    const text = (a.textContent || "").trim() || (a.getAttribute("aria-label") || "").trim();
    if (!text) continue;
    if (mainEl && mainId && targetId === mainId) {
      const pos = a.compareDocumentPosition(mainEl);
      const isBeforeMain = Boolean(pos & 4); // DOCUMENT_POSITION_FOLLOWING
      if (isBeforeMain) {
        return a;
      }
    }
  }
  return null;
}

function checkLandmarks(doc, violations, skipLink) {
  const mains = [...doc.querySelectorAll('main, [role="main"]')].filter((el) => !isHidden(el));
  if (mains.length === 0) {
    violations.push({
      rule: "landmark-one-main",
      message: "document must contain one <main> landmark",
    });
  } else if (mains.length > 1) {
    violations.push({
      rule: "landmark-one-main",
      message: `document contains ${mains.length} <main> landmarks; expected exactly 1`,
    });
  }

  const body = doc.body;
  if (!body) return;

  function walkOutsideLandmarks(node) {
    for (const child of node.childNodes) {
      if (child.nodeType === 3) {
        if (child.textContent && child.textContent.trim().length > 0) {
          violations.push({
            rule: "region",
            message: `text content outside any landmark: "${child.textContent.trim().slice(0, 60)}"`,
          });
        }
        continue;
      }
      if (child.nodeType !== 1) continue;
      const el = child;
      if (IGNORED_TAGS.has(el.tagName) || isHidden(el)) continue;
      if (skipLink && el === skipLink) continue;
      if (isLandmark(el, doc)) continue;

      if (el.tagName === "DIV" || el.tagName === "SPAN") {
        walkOutsideLandmarks(el);
      } else {
        const idAttr = el.id ? `#${el.id}` : "";
        const clsAttr =
          typeof el.className === "string" && el.className.trim()
            ? `.${el.className.trim().split(/\s+/).join(".")}`
            : "";
        violations.push({
          rule: "region",
          message: `<${el.tagName.toLowerCase()}${idAttr}${clsAttr}> is outside all page landmarks`,
        });
      }
    }
  }

  walkOutsideLandmarks(body);
}

function checkSkipLink(doc, violations, mainEl, skipLink) {
  if (!mainEl) {
    violations.push({
      rule: "skip-link",
      message: "cannot verify skip link target because <main> landmark is missing",
    });
    return;
  }
  const mainId = (mainEl.getAttribute("id") || "").trim();
  if (!mainId) {
    violations.push({
      rule: "skip-link",
      message: "<main> landmark must have an id attribute so a skip link can target it",
    });
    return;
  }
  if (!skipLink) {
    violations.push({
      rule: "skip-link",
      message: `missing focusable skip link before <main> targeting "#${mainId}"`,
    });
    return;
  }
  const tabIndex = skipLink.getAttribute("tabindex");
  if (tabIndex !== null && Number(tabIndex) < 0) {
    violations.push({
      rule: "skip-link",
      message: `skip link targeting "#${mainId}" is not keyboard-focusable (tabindex="${tabIndex}")`,
    });
  }
}

function checkHeadingOrder(doc, violations) {
  const headings = [...doc.querySelectorAll("h1, h2, h3, h4, h5, h6")].filter((h) => {
    let cur = h;
    while (cur && cur.nodeType === 1) {
      if (isHidden(cur)) return false;
      cur = cur.parentElement;
    }
    return true;
  });

  let prevLevel = 0;
  for (const h of headings) {
    const level = Number(h.tagName.slice(1));
    const label = (h.textContent || "").trim().replace(/\s+/g, " ").slice(0, 60);
    if (prevLevel > 0 && level > prevLevel + 1) {
      violations.push({
        rule: "heading-order",
        message: `skipped heading level from <h${prevLevel}> to <h${level}> ("${label}")`,
      });
    }
    prevLevel = level;
  }
}

function checkTables(doc, violations) {
  const tables = [...doc.querySelectorAll("table")].filter((t) => {
    if (isHidden(t)) return false;
    const role = (t.getAttribute("role") || "").trim().toLowerCase();
    return role !== "presentation" && role !== "none";
  });

  tables.forEach((table, idx) => {
    const tableNum = idx + 1;
    const caption = table.querySelector(":scope > caption");
    const hasCaption = Boolean(caption && (caption.textContent || "").trim().length > 0);
    if (!hasCaption && !hasAccessibleName(table, doc)) {
      violations.push({
        rule: "table-semantics",
        message: `table #${tableNum} is missing a non-empty <caption>, aria-label, or aria-labelledby`,
      });
    }

    const headers = [...table.querySelectorAll("th")].filter((th) => !isHidden(th));
    for (const th of headers) {
      const scope = (th.getAttribute("scope") || "").trim().toLowerCase();
      const text = (th.textContent || "").trim().replace(/\s+/g, " ").slice(0, 40);
      if (!VALID_SCOPES.has(scope)) {
        violations.push({
          rule: "table-semantics",
          message: `table #${tableNum} <th> ("${text}") is missing a valid scope attribute (col, row, colgroup, rowgroup)`,
        });
      }
    }
  });
}

export function checkHtmlA11y(html, fileLabel = "<input>") {
  const dom = new JSDOM(html);
  const doc = dom.window.document;
  const violations = [];

  const mains = [...doc.querySelectorAll('main, [role="main"]')].filter((el) => !isHidden(el));
  const mainEl = mains.length === 1 ? mains[0] : null;
  const skipLink = findPrimarySkipLink(doc, mainEl);

  checkLandmarks(doc, violations, skipLink);
  checkSkipLink(doc, violations, mainEl, skipLink);
  checkHeadingOrder(doc, violations);
  checkTables(doc, violations);

  return { file: fileLabel, violations };
}

function main() {
  const explicit = process.argv.slice(2);
  const gitMode = explicit.length === 0;
  const files = gitMode ? trackedHtmlDocFiles() : explicit;

  if (files.length === 0) {
    console.error("FAIL no HTML doc files to scan");
    process.exit(1);
  }
  if (gitMode && files.length < MIN_FILES) {
    console.error(`FAIL only ${files.length} HTML doc files found; expected at least ${MIN_FILES}`);
    process.exit(1);
  }

  let failedFiles = 0;
  let totalViolations = 0;
  for (const file of files) {
    const abs = gitMode ? path.join(repoRoot, file) : path.resolve(process.cwd(), file);
    const html = fs.readFileSync(abs, "utf8");
    const { violations } = checkHtmlA11y(html, file);
    if (violations.length > 0) {
      failedFiles++;
      totalViolations += violations.length;
      for (const v of violations) {
        console.error(`FAIL ${file}: [${v.rule}] ${v.message}`);
      }
    }
  }

  if (failedFiles > 0) {
    console.error(`FAIL ${totalViolations} accessibility violation(s) in ${failedFiles} of ${files.length} HTML doc file(s)`);
    process.exit(1);
  }

  console.log(`OK ${files.length} HTML doc file(s) passed structural accessibility checks`);
}

function invokedAsMain() {
  if (!process.argv[1]) {
    return false;
  }
  return import.meta.url === pathToFileURL(path.resolve(process.argv[1])).href;
}

if (invokedAsMain()) {
  try {
    main();
  } catch (e) {
    console.error(`FAIL ${e?.stack || e}`);
    process.exit(1);
  }
}
