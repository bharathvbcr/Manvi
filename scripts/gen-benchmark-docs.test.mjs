import { describe, it } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";

import {
  REPO_ROOT,
  assertSameSession,
  discoverRuns,
  formatPrimaryWithSpread,
  formatSpread,
  renderBenchmarkStatusBlock,
  replaceGeneratedBlock,
  run,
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
    assert.equal(runs.length, 0);
    const res = run({ check: true, repoRoot: REPO_ROOT });
    assert.equal(res.ok, true, res.message);
    assert.deepEqual(res.drifted, []);
  });

  it("fails when a generated block is hand-edited or when a new manifest is committed without regenerating", () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "manvi-bench-docs-"));
    try {
      for (const rel of ["README.md", "docs/COMPARISON.md"]) {
        const dst = path.join(tmp, rel);
        fs.mkdirSync(path.dirname(dst), { recursive: true });
        fs.copyFileSync(path.join(REPO_ROOT, rel), dst);
      }

      assert.equal(run({ check: true, repoRoot: tmp }).ok, true);

      // 1. Hand-edit README.md generated block
      const readmePath = path.join(tmp, "README.md");
      const orig = fs.readFileSync(readmePath, "utf8");
      fs.writeFileSync(readmePath, orig.replace("Benchmark status: unverified", "Benchmark status: verified"), "utf8");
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
