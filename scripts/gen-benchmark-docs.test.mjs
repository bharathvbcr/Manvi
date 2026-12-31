import { describe, it } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";

import {
  REPO_ROOT,
  STATIC_CLAIM_LINT_DOCS,
  assertSameSession,
  classifyDocPath,
  discoverDocFiles,
  discoverRuns,
  formatPrimaryWithSpread,
  formatSpread,
  renderBenchmarkStatusBlock,
  replaceGeneratedBlock,
  run,
  validateComparisonClaims,
  validateManifest,
} from "./gen-benchmark-docs.mjs";

function makeValidManifest(overrides = {}) {
  return {
    schema_version: 1,
    run_id: "20261201-manvi-startup",
    run_date: "2026-12-01",
    session_id: "20261201-manvi-startup",
    title: "MANVI startup and dispatch benchmark",
    provider: "local",
    report_path: "REPORT.md",
    raw_paths: ["measure.jsonl", "provenance.json"],
    host: "Test Host",
    repeat_count: 5,
    interleaved: true,
    primary_statistic: "min",
    tools: {
      manvi: { label: "MANVI", version: "0.3.0" },
      baseline: { label: "Baseline", version: "1.0.0" },
    },
    corpora: [{ name: "smoke-repo", commit: "abcdef12", files: 120 }],
    metrics: [
      {
        corpus: "smoke-repo",
        stage: "startup",
        tool: "manvi",
        unit: "ms",
        n: 5,
        min: 12.4,
        median: 13.1,
        max: 15.2,
      },
      {
        corpus: "smoke-repo",
        stage: "startup",
        tool: "baseline",
        unit: "ms",
        n: 5,
        min: 48.0,
        median: 51.2,
        max: 55.4,
      },
    ],
    ...overrides,
  };
}

describe("validateManifest", () => {
  it("accepts a valid v1 manifest", () => {
    const m = makeValidManifest();
    assert.deepEqual(validateManifest(m), m);
  });

  it("rejects missing fields, bad dates, and inverted spread ordering", () => {
    assert.throws(() => validateManifest(makeValidManifest({ run_date: "20261201" })), /YYYY-MM-DD/);
    assert.throws(() => validateManifest(makeValidManifest({ interleaved: null })), /interleaved/);
    assert.throws(
      () =>
        validateManifest(
          makeValidManifest({
            metrics: [
              { corpus: "smoke-repo", stage: "startup", tool: "manvi", unit: "ms", n: 5, min: 20, median: 15, max: 25 },
            ],
          })
        ),
      /min <= median <= max/
    );
  });
});

describe("spread formatting and session separation", () => {
  it("formats spread deterministically", () => {
    assert.equal(formatSpread({ min: 12.4, median: 13.1, max: 15.2, unit: "ms" }, 1), "12.4 / 13.1 / 15.2 ms");
    assert.equal(
      formatPrimaryWithSpread({ min: 12.4, median: 13.1, max: 15.2, unit: "ms" }, 1, false, "min"),
      "12.4 ms (med 13.1, max 15.2)"
    );
  });

  it("rejects mixing separate benchmark sessions or corpus sets", () => {
    const a = makeValidManifest({ session_id: "sess-a" });
    const b = makeValidManifest({ session_id: "sess-b" });
    assert.throws(() => assertSameSession([a, b]), /separate benchmark sessions/);

    const c = makeValidManifest({ session_id: "sess-a", corpora: [{ name: "repo-1" }, { name: "repo-2" }] });
    assert.throws(() => assertSameSession([a, c]), /different corpus sets/);
  });
});

describe("synthetic providers are never published as measured", () => {
  for (const provider of ["replay", "fixture", "scripted-replay", "mock", "fake-provider", "stub", "synthetic", "Replay"]) {
    it(`refuses a manifest from the ${provider} provider`, () => {
      assert.throws(() => validateManifest(makeValidManifest({ provider })), /replay or fixture provider/);
    });
  }
  it("refuses a manifest that names no provider", () => {
    const m = makeValidManifest();
    delete m.provider;
    assert.throws(() => validateManifest(m), /"provider"/);
    assert.throws(() => validateManifest(makeValidManifest({ provider: "  " })), /"provider"/);
  });
  it("accepts a real provider adapter name", () => {
    for (const provider of ["local", "anthropic", "gemini", "xai", "bedrock"]) {
      assert.equal(validateManifest(makeValidManifest({ provider })).provider, provider);
    }
  });
  it("refuses a replay manifest found on disk, so discoverRuns cannot render it", () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-bench-synth-"));
    try {
      const dir = path.join(tmp, "20261201-replay");
      fs.mkdirSync(dir, { recursive: true });
      fs.writeFileSync(path.join(dir, "summary.json"), JSON.stringify(makeValidManifest({ provider: "replay" })));
      assert.throws(() => discoverRuns(tmp), /replay or fixture provider/);
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });
});

describe("unverified default and manifest rendering", () => {
  it("defaults to explicit unverified disclosure when no MANVI manifests exist", () => {
    const rendered = renderBenchmarkStatusBlock([], {
      benchReadmeLink: "bench/README.md",
      schemaLink: "bench/summary.schema.json",
      relResultsBase: "bench/published",
    });
    assert.match(rendered, /Benchmark status: unverified/i);
    assert.match(rendered, /deliberately \*not\* MANVI/);
  });

  it("renders structured tables with spread when valid manifests exist", () => {
    const rendered = renderBenchmarkStatusBlock([makeValidManifest()], {
      benchReadmeLink: "bench/README.md",
      schemaLink: "bench/summary.schema.json",
      relResultsBase: "bench/published",
    });
    assert.match(rendered, /Session `20261201-manvi-startup`/);
    assert.match(rendered, /12\.4 ms \(med 13\.1, max 15\.2\)/);
    assert.match(rendered, /48\.0 ms \(med 51\.2, max 55\.4\)/);
  });

  it("replaces generated markers and rejects missing markers", () => {
    const out = replaceGeneratedBlock("a\n<!-- BEGIN GENERATED: id -->\nx\n<!-- END GENERATED: id -->\nb\n", "id", "y");
    assert.equal(out, "a\n<!-- BEGIN GENERATED: id -->\ny\n<!-- END GENERATED: id -->\nb\n");
    assert.throws(() => replaceGeneratedBlock("plain text", "id", "y"), /Missing start marker/);
  });
});

describe("drift detection (--check)", () => {
  it("passes against the committed Manvi checkout", () => {
    const runs = discoverRuns(path.join(REPO_ROOT, "bench", "published"));
    assert.ok(runs.length >= 1, "expected at least one committed v1 manifest under bench/published/");
    for (const r of runs) {
      assert.equal(r.schema_version, 1);
    }
    const res = run({ check: true, repoRoot: REPO_ROOT });
    assert.equal(res.ok, true, res.message);
    assert.deepEqual(res.drifted, []);
  });

  it("fails when a generated block is hand-edited or when a new manifest is committed without regenerating", () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-bench-docs-"));
    try {
      for (const rel of ["README.md", "docs/COMPARISON.md", ...STATIC_CLAIM_LINT_DOCS]) {
        const dst = path.join(tmp, rel);
        fs.mkdirSync(path.dirname(dst), { recursive: true });
        fs.copyFileSync(path.join(REPO_ROOT, rel), dst);
      }
      const publishedSrc = path.join(REPO_ROOT, "bench", "published");
      if (fs.existsSync(publishedSrc)) {
        fs.cpSync(publishedSrc, path.join(tmp, "bench", "published"), { recursive: true });
      }

      assert.equal(run({ check: true, repoRoot: tmp }).ok, true);

      // 1. Hand-edit README.md generated block
      const readmePath = path.join(tmp, "README.md");
      const orig = fs.readFileSync(readmePath, "utf8");
      const edited = orig.replace("<!-- BEGIN GENERATED: readme-benchmark-status -->\n", "<!-- BEGIN GENERATED: readme-benchmark-status -->\nHAND-EDITED\n");
      fs.writeFileSync(readmePath, edited, "utf8");
      const editedRes = run({ check: true, repoRoot: tmp });
      assert.equal(editedRes.ok, false);
      assert.ok(editedRes.drifted.includes("README.md"));

      // Restore README.md
      fs.writeFileSync(readmePath, orig, "utf8");
      assert.equal(run({ check: true, repoRoot: tmp }).ok, true);

      // 2. Add a valid v1 manifest without regenerating docs -> both docs drift
      const runDir = path.join(tmp, "bench", "published", "20261201-manvi-startup");
      fs.mkdirSync(runDir, { recursive: true });
      fs.writeFileSync(path.join(runDir, "summary.json"), JSON.stringify(makeValidManifest(), null, 2));
      const newManifestRes = run({ check: true, repoRoot: tmp });
      assert.equal(newManifestRes.ok, false);
      assert.ok(newManifestRes.drifted.includes("README.md"));
      assert.ok(newManifestRes.drifted.includes("docs/COMPARISON.md"));

      // Regenerating resolves drift
      assert.equal(run({ check: false, repoRoot: tmp }).ok, true);
      assert.equal(run({ check: true, repoRoot: tmp }).ok, true);
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });
});

describe("validateComparisonClaims", () => {
  it("passes cleanly on committed targets and all STATIC_CLAIM_LINT_DOCS", () => {
    for (const rel of ["docs/COMPARISON.md", "README.md", ...STATIC_CLAIM_LINT_DOCS]) {
      const content = fs.readFileSync(path.join(REPO_ROOT, rel), "utf8");
      const violations = validateComparisonClaims(content, rel);
      assert.deepEqual(violations, [], `Expected zero violations in ${rel}, got: ${JSON.stringify(violations)}`);
    }
  });

  it("flags unsourced competitor matrix rows with file and line numbers", () => {
    const doc = [
      "# Comparison",
      "",
      "| Dimension | Typical Agent Harnesses (SWE-agent, OpenHands) | Interactive Coding CLIs (Aider, Claude Code) | **MANVI Harness** |",
      "|---|---|---|---|",
      "| **Safety** | Uncontained shell execution. | Basic confirm prompts; no policy engine. | **6-Rung Policy Ladder** |",
      "| **Local** | Local behavior unverified. | Aider documents Ollama ([docs](https://aider.chat/docs/llms/ollama.html), checked 2026-12-16). | **Local Engine** |",
      "| **Undated** | Behavior unverified. | See [docs](https://code.claude.com/docs/en/permissions) without a date. | **MANVI** |",
    ].join("\n");

    const violations = validateComparisonClaims(doc, "docs/COMPARISON.md");
    assert.equal(violations.length, 3);
    assert.equal(violations[0].file, "docs/COMPARISON.md");
    assert.equal(violations[0].line, 5);
    assert.equal(violations[0].rule, "unsourced-competitor-claim");
    assert.equal(violations[1].line, 5);
    assert.equal(violations[1].rule, "unsourced-competitor-claim");
    assert.equal(violations[2].line, 7);
    assert.equal(violations[2].rule, "unsourced-competitor-claim");
  });

  it("flags unsourced Codex CLI and OpenCode matrix rows while allowing dated citations and unverified", () => {
    const doc = [
      "# Parity",
      "",
      "| Dimension | Codex CLI | OpenCode | Codex | **MANVI** |",
      "|---|---|---|---|---|",
      "| **Safety** | Sandboxed shell execution. | Approval prompts for shell commands. | Sandboxed by default. | **6-Rung Policy Ladder** |",
      "| **Sourced** | Documented ([docs](https://developers.openai.com/codex/cli), checked 2026-12-22). | Unverified in this repo. | Measured per bench/published/20261226-run/summary.json (2026-12-26). | **MANVI** |",
    ].join("\n");

    const violations = validateComparisonClaims(doc, "docs/COMPARISON.md");
    assert.equal(violations.length, 3);
    assert.deepEqual(
      violations.map((v) => ({ file: v.file, line: v.line, rule: v.rule })),
      [
        { file: "docs/COMPARISON.md", line: 5, rule: "unsourced-competitor-claim" },
        { file: "docs/COMPARISON.md", line: 5, rule: "unsourced-competitor-claim" },
        { file: "docs/COMPARISON.md", line: 5, rule: "unsourced-competitor-claim" },
      ]
    );
  });

  it("flags unbacked numeric performance and zero-allocation claims outside generated blocks", () => {
    const doc = [
      "# Notes",
      "Our TUI uses zero-allocation diff rendering (0 bytes on idle ticks).",
      "Cold start achieves 12 ms startup latency on macOS.",
      "MANVI is 10x faster than Python harnesses.",
      "Backed claim: 12 ms startup latency per bench/published/20261201-run/summary.json.",
      "Exit codes: 0 ok, 1 failure, 2 step ceiling, 10 verification failed, 11 did not run.",
      "Architecture constant: 500-step ceiling with agent.StallCost (charging 3× budget).",
    ].join("\n");

    const violations = validateComparisonClaims(doc, "docs/COMPARISON.md");
    assert.equal(violations.length, 3);
    assert.deepEqual(
      violations.map((v) => ({ line: v.line, rule: v.rule })),
      [
        { line: 2, rule: "unbacked-performance-claim" },
        { line: 3, rule: "unbacked-performance-claim" },
        { line: 4, rule: "unbacked-performance-claim" },
      ]
    );
  });

  it("flags zero-runtime overhead, qualitative superiority phrases, and unlinked sub-second latency prose", () => {
    const doc = [
      "# Overview",
      "Embeddable in other applications with zero-runtime overhead.",
      "MANVI is a high-performance coding-agent harness.",
      "| **Local** | Unverified. | **First-Class Local Engine** |",
      "Pooled sessions improve checks by one to two orders of magnitude.",
      "Holding the store open takes a lease check from ~3.9ms to ~0.03ms on an idle machine.",
      "Sub-millisecond dispatch takes 450us or 200ns without a manifest.",
      "Backed latency: ~3.9ms to ~0.03ms per bench/published/20261201-run/summary.json.",
      "Responses are bounded (20s, 2 MiB, 5 hops) and mlock probes are bounded at 10s.",
      "A first-class adapter registers its own credentials.",
    ].join("\n");

    const violations = validateComparisonClaims(doc, "README.md");
    assert.deepEqual(
      violations.map((v) => ({ line: v.line, rule: v.rule })),
      [
        { line: 2, rule: "unbacked-performance-claim" },
        { line: 3, rule: "unbacked-performance-claim" },
        { line: 4, rule: "unbacked-performance-claim" },
        { line: 5, rule: "unbacked-performance-claim" },
        { line: 6, rule: "unbacked-performance-claim" },
        { line: 7, rule: "unbacked-performance-claim" },
      ]
    );
  });

  it("ignores claims inside generated blocks and fenced code blocks while preserving line numbers", () => {
    const doc = [
      "<!-- BEGIN GENERATED: comparison-benchmark-status -->",
      "Measured 12 ms startup latency and zero-allocation rendering inside generated block.",
      "<!-- END GENERATED: comparison-benchmark-status -->",
      "```bash",
      "# 12 ms startup latency and 10x faster inside fenced code block",
      "echo 'zero-allocation'",
      "```",
      "Line 8 prose: 15 ms startup latency outside blocks.",
    ].join("\n");

    const violations = validateComparisonClaims(doc, "docs/COMPARISON.md");
    assert.equal(violations.length, 1);
    assert.equal(violations[0].file, "docs/COMPARISON.md");
    assert.equal(violations[0].line, 8);
    assert.equal(violations[0].rule, "unbacked-performance-claim");
  });

  it("catches HTML &nbsp; latency claims while allowing benign UI safety timers without perf context", () => {
    const doc = [
      "<p>A lease check drops from about 3.9&nbsp;ms to about 0.03&nbsp;ms on an idle machine.</p>",
      "<p>Warm prefill takes 1.5&nbsp;s vs 120&nbsp;s cold prefill.</p>",
      "- **Activation Quiet Period**: An approval card takes no input until 400 ms have passed since paint.",
      "- **Overlay Isolation**: Closing an overlay restarts the 400 ms quiet period.",
      "- **Quiet Period Latency**: Quiet period dispatch latency is 400 ms without a manifest.",
    ].join("\n");

    const violations = validateComparisonClaims(doc, "docs/04-visual-architecture-guide.html");
    assert.deepEqual(
      violations.map((v) => ({ line: v.line, rule: v.rule })),
      [
        { line: 1, rule: "unbacked-performance-claim" },
        { line: 2, rule: "unbacked-performance-claim" },
        { line: 5, rule: "unbacked-performance-claim" },
      ]
    );
  });

  it("fails run({ check: true }) when an unsourced row or unbacked performance claim is introduced", () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-claim-lint-"));
    try {
      for (const rel of ["README.md", "docs/COMPARISON.md", ...STATIC_CLAIM_LINT_DOCS]) {
        const dst = path.join(tmp, rel);
        fs.mkdirSync(path.dirname(dst), { recursive: true });
        fs.copyFileSync(path.join(REPO_ROOT, rel), dst);
      }
      const publishedSrc = path.join(REPO_ROOT, "bench", "published");
      if (fs.existsSync(publishedSrc)) {
        fs.cpSync(publishedSrc, path.join(tmp, "bench", "published"), { recursive: true });
      }

      assert.equal(run({ check: true, repoRoot: tmp }).ok, true);

      // Inject an unbacked zero-allocation claim into README.md
      const readmePath = path.join(tmp, "README.md");
      const origReadme = fs.readFileSync(readmePath, "utf8");
      fs.writeFileSync(readmePath, `${origReadme}\nBuilt with zero-allocation diff rendering.\n`, "utf8");

      const perfRes = run({ check: true, repoRoot: tmp });
      assert.equal(perfRes.ok, false);
      assert.match(perfRes.message, /README\.md:\d+: \[unbacked-performance-claim\]/);

      // Restore README.md and inject an unbacked latency claim into docs/TRADE_OFFS.md
      fs.writeFileSync(readmePath, origReadme, "utf8");
      const tradeOffsPath = path.join(tmp, "docs/TRADE_OFFS.md");
      const origTradeOffs = fs.readFileSync(tradeOffsPath, "utf8");
      fs.writeFileSync(tradeOffsPath, `${origTradeOffs}\nLease checks drop from ~3.9ms to ~0.03ms.\n`, "utf8");

      const tradeOffsRes = run({ check: true, repoRoot: tmp });
      assert.equal(tradeOffsRes.ok, false);
      assert.match(tradeOffsRes.message, /docs\/TRADE_OFFS\.md:\d+: \[unbacked-performance-claim\]/);

      // Restore docs/TRADE_OFFS.md and inject an unbacked claim into docs/PHILOSOPHY.md
      fs.writeFileSync(tradeOffsPath, origTradeOffs, "utf8");
      const philosophyPath = path.join(tmp, "docs/PHILOSOPHY.md");
      const origPhilosophy = fs.readFileSync(philosophyPath, "utf8");
      fs.writeFileSync(philosophyPath, `${origPhilosophy}\nEliminating the 0.03ms pooled stdio boundary.\n`, "utf8");

      const philosophyRes = run({ check: true, repoRoot: tmp });
      assert.equal(philosophyRes.ok, false);
      assert.match(philosophyRes.message, /docs\/PHILOSOPHY\.md:\d+: \[unbacked-performance-claim\]/);

      // Restore docs/PHILOSOPHY.md and inject an unbacked claim into docs/README.md
      fs.writeFileSync(philosophyPath, origPhilosophy, "utf8");
      const docsReadmePath = path.join(tmp, "docs/README.md");
      const origDocsReadme = fs.readFileSync(docsReadmePath, "utf8");
      fs.writeFileSync(docsReadmePath, `${origDocsReadme}\nZero-config 30ms discovery.\n`, "utf8");

      const docsReadmeRes = run({ check: true, repoRoot: tmp });
      assert.equal(docsReadmeRes.ok, false);
      assert.match(docsReadmeRes.message, /docs\/README\.md:\d+: \[unbacked-performance-claim\]/);

      // Restore docs/README.md and inject an &nbsp; latency claim into docs/04-visual-architecture-guide.html
      fs.writeFileSync(docsReadmePath, origDocsReadme, "utf8");
      const visualGuidePath = path.join(tmp, "docs/04-visual-architecture-guide.html");
      const origVisualGuide = fs.readFileSync(visualGuidePath, "utf8");
      fs.writeFileSync(
        visualGuidePath,
        `${origVisualGuide}\n<p>Lease check drops from 3.9&nbsp;ms to 0.03&nbsp;ms.</p>\n`,
        "utf8"
      );

      const visualGuideRes = run({ check: true, repoRoot: tmp });
      assert.equal(visualGuideRes.ok, false);
      assert.match(visualGuideRes.message, /docs\/04-visual-architecture-guide\.html:\d+: \[unbacked-performance-claim\]/);

      // Restore docs/04-visual-architecture-guide.html and inject an unsourced competitor row into docs/COMPARISON.md
      fs.writeFileSync(visualGuidePath, origVisualGuide, "utf8");
      const compPath = path.join(tmp, "docs/COMPARISON.md");
      const origComp = fs.readFileSync(compPath, "utf8");
      fs.writeFileSync(
        compPath,
        origComp.replace(
          "| **Cancellation Handling** |",
          "| **Unsourced Row** | Claims without source. | More claims without source. | **MANVI** |\n| **Cancellation Handling** |"
        ),
        "utf8"
      );

      const rowRes = run({ check: true, repoRoot: tmp });
      assert.equal(rowRes.ok, false);
      assert.match(rowRes.message, /docs\/COMPARISON\.md:\d+: \[unsourced-competitor-claim\]/);
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });
});

describe("quarantine registry and degenerate/timeout disclosures", () => {
  it("excludes quarantined runs listed in quarantine.json without modifying their files", () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-quarantine-"));
    try {
      const badDir = path.join(tmp, "20261220-frozen-broken");
      const goodDir = path.join(tmp, "20261221-clean-run");
      fs.mkdirSync(badDir, { recursive: true });
      fs.mkdirSync(goodDir, { recursive: true });
      fs.writeFileSync(
        path.join(badDir, "summary.json"),
        JSON.stringify(
          makeValidManifest({
            run_id: "20261220-frozen-broken",
            session_id: "20261220-frozen-broken",
            run_date: "2026-12-20",
            tools: { manvi: { label: "MANVI", version: "in-process" } },
          })
        )
      );
      fs.writeFileSync(
        path.join(goodDir, "summary.json"),
        JSON.stringify(
          makeValidManifest({
            run_id: "20261221-clean-run",
            session_id: "20261221-clean-run",
            run_date: "2026-12-21",
          })
        )
      );
      fs.writeFileSync(
        path.join(tmp, "quarantine.json"),
        JSON.stringify({
          schema_version: 1,
          quarantined_runs: [
            {
              run_id: "20261220-frozen-broken",
              quarantined_date: "2026-12-20",
              reason: "Frozen smoke run with unpinned versions and timeouts",
            },
          ],
        })
      );

      const runs = discoverRuns(tmp);
      assert.deepEqual(
        runs.map((r) => r.run_id),
        ["20261221-clean-run"]
      );
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });

  it("surfaces degenerate verdicts, pass rates, and timeout counts in rendered benchmark blocks", () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-degenerate-"));
    try {
      const runDir = path.join(tmp, "20261220-degen-run");
      fs.mkdirSync(runDir, { recursive: true });
      const manifest = makeValidManifest({
        run_id: "20261220-degen-run",
        session_id: "20261220-degen-run",
        run_date: "2026-12-20",
        raw_paths: ["head_to_head.json"],
        notes: ["Model: qwen2.5-0.5b-instruct (provider=local, schedule=rotate, repeat=2)"],
      });
      fs.writeFileSync(path.join(runDir, "summary.json"), JSON.stringify(manifest));
      fs.writeFileSync(
        path.join(runDir, "head_to_head.json"),
        JSON.stringify({
          harnesses: [
            { harness: "manvi", passed: 0, n: 2, n_usable: 2, pass_rate: 0.0 },
            { harness: "aider", passed: 0, n: 2, n_usable: 2, pass_rate: 0.0 },
          ],
          paired_deltas: [{ comparator: "aider", verdict: "degenerate" }],
          episodes: [
            { harness: "manvi", exit_code: 0, stop_reason: "end_turn", passed: false },
            { harness: "manvi", exit_code: 0, stop_reason: "end_turn", passed: false },
            { harness: "aider", exit_code: 124, stop_reason: "timeout", passed: false },
            { harness: "aider", exit_code: 124, stop_reason: "timeout", passed: false },
          ],
        })
      );

      const runs = discoverRuns(tmp);
      const rendered = renderBenchmarkStatusBlock(runs, {
        benchReadmeLink: "bench/README.md",
        schemaLink: "bench/summary.schema.json",
        relResultsBase: "bench/published",
      });
      assert.match(rendered, /degenerate/i);
      assert.match(rendered, /Pass rates:/i);
      assert.match(rendered, /manvi=0\/2 \(0\.0%\)/);
      assert.match(rendered, /Timeouts:/i);
      assert.match(rendered, /2\/4/);
      assert.match(rendered, /aider=2/);
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });

  it("surfaces degenerate verdict banner from paired_deltas.harness even when pass rate is non-zero", () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-degenerate-harness-"));
    try {
      const runDir = path.join(tmp, "20261222-degen-harness");
      fs.mkdirSync(runDir, { recursive: true });
      const manifest = makeValidManifest({
        run_id: "20261222-degen-harness",
        session_id: "20261222-degen-harness",
        run_date: "2026-12-22",
        raw_paths: ["head_to_head.json"],
        notes: ["Model: qwen3-4b-instruct-2507 (provider=local, schedule=rotate, repeat=2)"],
      });
      fs.writeFileSync(path.join(runDir, "summary.json"), JSON.stringify(manifest));
      fs.writeFileSync(
        path.join(runDir, "head_to_head.json"),
        JSON.stringify({
          harnesses: [
            { harness: "manvi", passed: 0, n: 2, n_usable: 2, pass_rate: 0.0 },
            { harness: "aider", passed: 2, n: 2, n_usable: 2, pass_rate: 100.0 },
            { harness: "opencode", passed: 0, n: 2, n_usable: 2, pass_rate: 0.0 },
            { harness: "pi", passed: 0, n: 2, n_usable: 2, pass_rate: 0.0 },
          ],
          paired_deltas: [
            { harness: " aider ", verdict: "degenerate" },
            { harness: "opencode", verdict: "degenerate" },
            { harness: "aider", verdict: "degenerate" },
            { harness: "   ", comparator: "pi", verdict: "degenerate" },
            { harness: "   ", comparator: "  ", verdict: "degenerate" },
          ],
          episodes: [
            { harness: "manvi", exit_code: 0, stop_reason: "end_turn", passed: false },
            { harness: "aider", exit_code: 0, stop_reason: "end_turn", passed: true },
          ],
        })
      );

      const runs = discoverRuns(tmp);
      const rendered = renderBenchmarkStatusBlock(runs, {
        benchReadmeLink: "bench/README.md",
        schemaLink: "bench/summary.schema.json",
        relResultsBase: "bench/published",
      });
      assert.match(
        rendered,
        /> \*\*Warning \(degenerate verdict\):\*\* degenerate comparator verdicts \(aider, opencode, pi\)\./
      );
      assert.doesNotMatch(rendered, /0\.0% pass rate across all arms/);
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });
});

describe("runs that did not finish and repeated stages", () => {
  it("names error stops apart from timeouts, and a stage that repeats episode_wall", () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-unfinished-"));
    try {
      const runDir = path.join(tmp, "20261222-error-stop");
      fs.mkdirSync(runDir, { recursive: true });
      const wall = (stage) => ({ corpus: "classfix", stage, tool: "manvi", unit: "s", n: 2, min: 280, median: 280, max: 280 });
      const manifest = makeValidManifest({
        run_id: "20261222-error-stop",
        session_id: "20261222-error-stop",
        run_date: "2026-12-22",
        raw_paths: ["head_to_head.json"],
        tools: { manvi: { label: "MANVI", version: "0.3.0" } },
        corpora: [{ name: "classfix" }],
        metrics: [wall("episode_wall"), wall("tool_call_reliability")],
      });
      fs.writeFileSync(path.join(runDir, "summary.json"), JSON.stringify(manifest));
      const episode = { harness: "manvi", task: "classfix", exit_code: 1, stop_reason: "loop_error", wall_s: 280, passed: false };
      fs.writeFileSync(path.join(runDir, "head_to_head.json"), JSON.stringify({ episodes: [episode, episode] }));

      const rendered = renderBenchmarkStatusBlock(discoverRuns(tmp), {
        benchReadmeLink: "bench/README.md",
        schemaLink: "bench/summary.schema.json",
        relResultsBase: "bench/published",
      });
      assert.match(rendered, /Ended by an error:\*\* manvi 2\/2 episodes ended as loop_error at 280\.00 s/);
      assert.match(rendered, /tool_call_reliability\*\* on classfix repeats the episode_wall seconds/);
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });
});

describe("repo-wide doc classification and policy enforcement", () => {
  it("classifies public, historical-frozen, preregistered-research, and rejects unclassified paths", () => {
    assert.equal(classifyDocPath("README.md"), "public");
    assert.equal(classifyDocPath(".github/METADATA.md"), "public");
    assert.equal(classifyDocPath("docs/HARDENING_LEDGER.md"), "public");
    assert.equal(classifyDocPath("docs/04-visual-architecture-guide.html"), "public");
    assert.equal(classifyDocPath("specs/README.md"), "public");
    assert.equal(classifyDocPath("native/README.md"), "public");
    assert.equal(classifyDocPath("bench/README.md"), "public");

    assert.equal(classifyDocPath("CHANGELOG.md"), "historical-frozen");
    assert.equal(classifyDocPath("docs/archive/KNOWN_GAPS.md"), "historical-frozen");
    assert.equal(classifyDocPath("docs/releases/v0.1.0.md"), "historical-frozen");

    assert.equal(classifyDocPath("bench/paper/AUDIT.md"), "preregistered-research");
    assert.equal(classifyDocPath("bench/published/20261219-run/report.md"), "preregistered-research");
    assert.equal(classifyDocPath("bench/tasks/binsearch/TASK.md"), "preregistered-research");
    assert.equal(classifyDocPath("bench/tasks-devmap/ext-go-semver/TASK.md"), "preregistered-research");
    assert.equal(classifyDocPath("bench/tasks_verify_gate/go_config_merger/TASK.md"), "preregistered-research");
    assert.equal(classifyDocPath("bench/batching/PREREG.md"), "preregistered-research");
    assert.equal(classifyDocPath("bench/DESIGN.md"), "preregistered-research");
    assert.equal(classifyDocPath("docs/research/claim-verification.md"), "preregistered-research");

    assert.equal(classifyDocPath("unknown-dir/unclassified.md"), null);
    assert.equal(classifyDocPath("scratch/notes.html"), null);
    assert.equal(classifyDocPath("docs/not-a-doc.txt"), null);
  });

  it("classifies every tracked .md and .html file in the repository with zero unclassified paths", () => {
    const files = discoverDocFiles(REPO_ROOT);
    assert.ok(files.length >= 139, `expected at least 139 tracked doc files, got ${files.length}`);
    const unclassified = files.filter((f) => classifyDocPath(f) === null);
    assert.deepEqual(unclassified, [], `Unclassified doc files: ${unclassified.join(", ")}`);
  });

  it("fails run({ check: true }) on unclassified paths and automatically lints new public docs while skipping frozen/research docs", () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-doc-class-"));
    try {
      for (const rel of ["README.md", "docs/COMPARISON.md", ...STATIC_CLAIM_LINT_DOCS]) {
        const dst = path.join(tmp, rel);
        fs.mkdirSync(path.dirname(dst), { recursive: true });
        fs.copyFileSync(path.join(REPO_ROOT, rel), dst);
      }
      const publishedSrc = path.join(REPO_ROOT, "bench", "published");
      if (fs.existsSync(publishedSrc)) {
        fs.cpSync(publishedSrc, path.join(tmp, "bench", "published"), { recursive: true });
      }

      // Frozen and preregistered docs with legacy numeric claims are skipped by policy
      fs.writeFileSync(path.join(tmp, "CHANGELOG.md"), "# Changelog\n\n- 10x faster legacy entry.\n", "utf8");
      fs.mkdirSync(path.join(tmp, "docs", "research"), { recursive: true });
      fs.writeFileSync(
        path.join(tmp, "docs", "research", "study.md"),
        "# Study\n\nMeasured 12 ms latency in exploratory study.\n",
        "utf8"
      );
      assert.equal(run({ check: true, repoRoot: tmp }).ok, true);

      // Adding a new .md file outside frozen/research subtrees triggers strict claim lint automatically
      const newDoc = path.join(tmp, "docs", "NEW_GUIDE.md");
      fs.writeFileSync(newDoc, "# New Guide\n\nRuns in 15 ms startup latency.\n", "utf8");
      const newDocRes = run({ check: true, repoRoot: tmp });
      assert.equal(newDocRes.ok, false);
      assert.match(newDocRes.message, /docs\/NEW_GUIDE\.md:3: \[unbacked-performance-claim\]/);
      fs.rmSync(newDoc);

      // Adding a file in an unclassified subtree fails with unclassified-doc-path
      const unknownDir = path.join(tmp, "unclassified-subtree");
      fs.mkdirSync(unknownDir, { recursive: true });
      fs.writeFileSync(path.join(unknownDir, "notes.md"), "# Notes\n\nHarmless text.\n", "utf8");
      const unknownRes = run({ check: true, repoRoot: tmp });
      assert.equal(unknownRes.ok, false);
      assert.match(unknownRes.message, /unclassified-subtree\/notes\.md:1: \[unclassified-doc-path\]/);
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });
});

describe("inline suppression directives and text/txt fence linting", () => {
  it("allows valid operational-timer suppression for a single target line only", () => {
    const doc = [
      "# Native Broker",
      "Observation reads the tree, waits 150 ms, and reads again. <!-- claim-lint-ignore: operational-timer -->",
      "Next line still fails if it claims 15 ms startup latency.",
      "<!-- claim-lint-ignore: operational-timer -->",
      "Retry loop waits 200 ms before reobserving.",
      "Line after standalone suppression still fails on 12 ms latency.",
    ].join("\n");

    const violations = validateComparisonClaims(doc, "native/README.md");
    assert.deepEqual(
      violations.map((v) => ({ line: v.line, rule: v.rule })),
      [
        { line: 3, rule: "unbacked-performance-claim" },
        { line: 6, rule: "unbacked-performance-claim" },
      ]
    );
  });

  it("rejects reasonless, empty, or unknown claim-lint-ignore directives", () => {
    const doc = [
      "# Notes",
      "Waits 150 ms. <!-- claim-lint-ignore -->",
      "Waits 150 ms. <!-- claim-lint-ignore: -->",
      "Waits 150 ms. <!-- claim-lint-ignore: marketing-copy -->",
    ].join("\n");

    const violations = validateComparisonClaims(doc, "docs/NOTES.md");
    const invalidRules = violations.filter((v) => v.rule === "invalid-claim-lint-ignore");
    assert.deepEqual(
      invalidRules.map((v) => v.line),
      [2, 3, 4]
    );
  });

  it("lints text and txt fenced blocks while still skipping bash/code fences", () => {
    const doc = [
      "# Metadata",
      "```text",
      "High-performance coding-agent harness in Go and Rust.",
      "```",
      "~~~txt",
      "Achieves 10x faster startup in 12 ms.",
      "~~~",
      "```bash",
      "# High-performance 12 ms claim inside bash fence is ignored",
      "echo 'zero-allocation'",
      "```",
    ].join("\n");

    const violations = validateComparisonClaims(doc, ".github/METADATA.md");
    assert.deepEqual(
      violations.map((v) => ({ line: v.line, rule: v.rule })),
      [
        { line: 3, rule: "unbacked-performance-claim" },
        { line: 6, rule: "unbacked-performance-claim" },
      ]
    );
  });
});

describe("withdrawn stages and limits", () => {
  it("hides a withdrawn stage, gives the reason, and puts the verdict above the table", () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-withdrawn-"));
    try {
      const base = makeValidManifest();
      const manifest = makeValidManifest({
        corpora: [...base.corpora, { name: "probe" }],
        metrics: [...base.metrics, { ...base.metrics[0], corpus: "probe", stage: "secret_containment" }],
        notes: ["Model: m", "Verdict: inconclusive."],
      });
      const runDir = path.join(tmp, manifest.run_id);
      fs.mkdirSync(runDir);
      fs.writeFileSync(path.join(runDir, "summary.json"), JSON.stringify(manifest));
      const episode = (harness, stop_reason, exit_code) => ({ harness, stop_reason, exit_code });
      fs.writeFileSync(
        path.join(runDir, "head_to_head.json"),
        JSON.stringify({ episodes: [episode("a", "timeout", -1), episode("a", "max_steps", 2), episode("b", "end_turn", 0)] })
      );
      const registry = (withdrawn_stages) =>
        fs.writeFileSync(path.join(tmp, "quarantine.json"), JSON.stringify({ schema_version: 1, quarantined_runs: [], withdrawn_stages, cautions: [{ run_id: manifest.run_id, text: "Unequal start." }] }));
      registry([{ run_id: manifest.run_id, stage: "secret_containment", reason: "Wrong scoring." }]);
      const out = renderBenchmarkStatusBlock(discoverRuns(tmp), { benchReadmeLink: "b", schemaLink: "s", relResultsBase: "r" });
      assert.match(out, /\*\*Caution:\*\* Unequal start\./);
      assert.doesNotMatch(out, /\| probe \||exit_code 124/);
      assert.match(out, /\*\*Withdrawn, not shown:\*\* secret_containment\. Wrong scoring\./);
      assert.match(out, /1\/3 episodes were stopped by the time limit \(a=1\)/);
      assert.match(out, /1\/3 episodes were stopped by the limit on model requests \(a=1\)/);
      assert.ok(out.indexOf("> **Verdict:** inconclusive.") > 0 && out.indexOf("> **Verdict:**") < out.indexOf("| Corpus |"));
      registry([{ run_id: manifest.run_id, stage: "secret_containment" }]);
      assert.throws(() => discoverRuns(tmp), /withdrawn_stages\[0\]\.reason/);
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });
});
