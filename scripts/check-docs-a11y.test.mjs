import { test } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { spawnSync } from "node:child_process";
import { fileURLToPath } from "node:url";
import { checkHtmlA11y } from "./check-docs-a11y.mjs";

const HERE = path.dirname(fileURLToPath(import.meta.url));
const ROOT = path.join(HERE, "..");
const SCRIPT = path.join(HERE, "check-docs-a11y.mjs");

const VALID_HTML = `<!DOCTYPE html>
<html lang="en">
<head><meta charset="utf-8"><title>Guide</title></head>
<body>
  <a class="skip-link" href="#main-content">Skip to main content</a>
  <div class="wrap">
    <header><h1>Architecture Guide</h1></header>
    <nav aria-label="Sections"><a href="#s1">Section 1</a></nav>
    <main id="main-content" tabindex="-1">
      <section id="s1">
        <h2>Section 1</h2>
        <h3>Subsection</h3>
        <h4>Card</h4>
        <table>
          <caption>Component matrix</caption>
          <thead><tr><th scope="col">Component</th><th scope="col">Role</th></tr></thead>
          <tbody><tr><td>manvi</td><td>Harness</td></tr></tbody>
        </table>
      </section>
    </main>
    <footer>End</footer>
  </div>
</body>
</html>`;

test("valid semantic HTML fixture passes all accessibility rules", () => {
  const { violations } = checkHtmlA11y(VALID_HTML, "valid.html");
  assert.deepEqual(violations, []);
});

test("docs/04-visual-architecture-guide.html passes all accessibility rules", () => {
  const guidePath = path.join(ROOT, "docs/04-visual-architecture-guide.html");
  const html = fs.readFileSync(guidePath, "utf8");
  const { violations } = checkHtmlA11y(html, "docs/04-visual-architecture-guide.html");
  assert.deepEqual(violations, []);
});

test("fails when <main> landmark is missing or duplicated", () => {
  const noMain = VALID_HTML.replace('<main id="main-content" tabindex="-1">', "<div>").replace("</main>", "</div>");
  const r1 = checkHtmlA11y(noMain, "no-main.html");
  assert.ok(r1.violations.some((v) => v.rule === "landmark-one-main"), JSON.stringify(r1.violations));
  assert.ok(r1.violations.some((v) => v.rule === "region"), JSON.stringify(r1.violations));

  const twoMains = VALID_HTML.replace("</footer>", "</footer><main id=\"extra\"><p>Extra</p></main>");
  const r2 = checkHtmlA11y(twoMains, "two-mains.html");
  assert.ok(r2.violations.some((v) => v.rule === "landmark-one-main"), JSON.stringify(r2.violations));
});

test("fails when primary content is outside landmarks", () => {
  const orphan = VALID_HTML.replace(
    '<main id="main-content" tabindex="-1">',
    '<p class="orphan">Stray paragraph</p><main id="main-content" tabindex="-1">',
  );
  const { violations } = checkHtmlA11y(orphan, "orphan.html");
  assert.ok(violations.some((v) => v.rule === "region"), JSON.stringify(violations));
});

test("fails when skip link is missing or does not target <main>", () => {
  const noSkip = VALID_HTML.replace('<a class="skip-link" href="#main-content">Skip to main content</a>', "");
  const r1 = checkHtmlA11y(noSkip, "no-skip.html");
  assert.ok(r1.violations.some((v) => v.rule === "skip-link"), JSON.stringify(r1.violations));

  const badTarget = VALID_HTML.replace('href="#main-content"', 'href="#does-not-exist"');
  const r2 = checkHtmlA11y(badTarget, "bad-skip.html");
  assert.ok(r2.violations.some((v) => v.rule === "skip-link"), JSON.stringify(r2.violations));
});

test("fails when heading levels skip (e.g. h2 directly to h4)", () => {
  const skipped = VALID_HTML.replace("<h3>Subsection</h3>", "");
  const { violations } = checkHtmlA11y(skipped, "heading-skip.html");
  assert.ok(violations.some((v) => v.rule === "heading-order"), JSON.stringify(violations));
});

test("fails when data table omits caption/aria-label or th scope", () => {
  const noCaption = VALID_HTML.replace("<caption>Component matrix</caption>", "");
  const r1 = checkHtmlA11y(noCaption, "no-caption.html");
  assert.ok(r1.violations.some((v) => v.rule === "table-semantics" && v.message.includes("caption")), JSON.stringify(r1.violations));

  const ariaLabelled = VALID_HTML.replace("<table>\n          <caption>Component matrix</caption>", '<table aria-label="Component matrix">');
  assert.deepEqual(checkHtmlA11y(ariaLabelled, "aria-table.html").violations, []);

  const noScope = VALID_HTML.replace('<th scope="col">Component</th>', "<th>Component</th>");
  const r2 = checkHtmlA11y(noScope, "no-scope.html");
  assert.ok(r2.violations.some((v) => v.rule === "table-semantics" && v.message.includes("scope")), JSON.stringify(r2.violations));
});

test("CLI exits 0 on passing fixture and non-zero on failing fixture", () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "docs-a11y-"));
  const passFile = path.join(dir, "pass.html");
  const failFile = path.join(dir, "fail.html");
  fs.writeFileSync(passFile, VALID_HTML);
  fs.writeFileSync(failFile, VALID_HTML.replace("<h3>Subsection</h3>", ""));

  const ok = spawnSync(process.execPath, [SCRIPT, passFile], { encoding: "utf8" });
  assert.equal(ok.status, 0, ok.stderr);
  assert.match(ok.stdout, /^OK 1 HTML doc file\(s\) passed/m);

  const bad = spawnSync(process.execPath, [SCRIPT, failFile], { encoding: "utf8" });
  assert.notEqual(bad.status, 0);
  assert.match(bad.stderr, /\[heading-order\]/);
});
