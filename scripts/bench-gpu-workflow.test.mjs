import { test } from "node:test";
import assert from "node:assert/strict";
import { chmodSync, existsSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import http from "node:http";
import { spawn, spawnSync } from "node:child_process";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const HERE = path.dirname(fileURLToPath(import.meta.url));
const ROOT = path.join(HERE, "..");
const WORKFLOW_PATH = path.join(ROOT, ".github/workflows/bench-gpu.yml");
const RUN_SCRIPT = path.join(HERE, "bench-gpu-run.sh");
const MANIFEST_PATH = path.join(ROOT, "bench/baselines/gpu-live/manifest.json");
const HOSTED_MANIFEST_PATH = path.join(ROOT, "bench/baselines/hosted-live/manifest.json");

const WORKFLOW_RAW = readFileSync(WORKFLOW_PATH, "utf8");
const WORKFLOW = WORKFLOW_RAW.split("\n").filter((l) => !/^\s*#/.test(l)).join("\n");

// ---------------------------------------------------------------- 1. Replay coverage

test("bench/tasks/, bench/ci/replay/, and bench/ci/replay-baseline.json agree on all 19 tasks", () => {
  const tasksDir = path.join(ROOT, "bench/tasks");
  const diskTasks = readdirSync(tasksDir, { withFileTypes: true })
    .filter((d) => d.isDirectory() && existsSync(path.join(tasksDir, d.name, "task.json")))
    .map((d) => d.name)
    .sort();
  assert.equal(diskTasks.length, 19, `expected 19 tasks in bench/tasks/, got ${diskTasks.length}`);

  const replayDir = path.join(ROOT, "bench/ci/replay");
  const fixtureTasks = readdirSync(replayDir)
    .filter((f) => f.endsWith(".json"))
    .map((f) => f.slice(0, -".json".length))
    .sort();
  assert.deepEqual(fixtureTasks, diskTasks, "bench/ci/replay/ fixtures must match bench/tasks/");

  const baseline = JSON.parse(readFileSync(path.join(ROOT, "bench/ci/replay-baseline.json"), "utf8"));
  const baselineTasks = Object.keys(baseline.per_task["replay-ci-model|manvi"]).sort();
  assert.deepEqual(baselineTasks, diskTasks, "bench/ci/replay-baseline.json per_task must match bench/tasks/");

  const repDenoms = baseline.provenance["replay-ci-model|manvi"].rep_denominators;
  assert.ok(Object.keys(repDenoms).length >= 2, "expected at least 2 repeats in replay-baseline.json");
  for (const [rep, count] of Object.entries(repDenoms)) {
    assert.equal(count, diskTasks.length, `repeat ${rep} denominator must equal ${diskTasks.length}`);
  }
});

// ---------------------------------------------------------------- 2. Workflow security & contract

test("bench-gpu.yml triggers only on schedule and workflow_dispatch, never pull_request", () => {
  const onBlock = WORKFLOW.slice(WORKFLOW.indexOf("\non:\n"), WORKFLOW.indexOf("\nconcurrency:\n"));
  assert.match(onBlock, /^\s+schedule:/m);
  assert.match(onBlock, /^\s+workflow_dispatch:/m);
  assert.doesNotMatch(onBlock, /pull_request/i, "self-hosted GPU workflow must never trigger on pull_request");
  assert.doesNotMatch(onBlock, /^\s+push:/m, "self-hosted GPU workflow must not trigger on push");
  assert.match(WORKFLOW, /^permissions:\n\s+contents: read$/m, "workflow must declare minimal contents: read permissions");
  assert.doesNotMatch(WORKFLOW, /:\s*write\b/, "workflow must not request write permissions");
});

test("bench-gpu.yml pins every GitHub Action to a 40-char commit SHA", () => {
  const usesLines = [...WORKFLOW.matchAll(/uses:\s*(\S+)/g)].map((m) => m[1]);
  assert.ok(usesLines.length >= 6, `expected pinned actions in bench-gpu.yml, found ${usesLines.length}`);
  for (const ref of usesLines) {
    assert.match(ref, /^[^@]+@[0-9a-f]{40}$/, `action must be pinned by 40-char commit SHA: ${ref}`);
  }
});

test("bench-gpu.yml configures single-model GPU residency across ollama, vllm, and lm-studio", () => {
  assert.match(WORKFLOW, /runs-on:\s*\[self-hosted,\s*linux,\s*gpu\]/);
  assert.match(WORKFLOW, /max-parallel:\s*1/);
  assert.doesNotMatch(WORKFLOW, /--share-gpu/, "workflow must never pass --share-gpu");
  assert.doesNotMatch(WORKFLOW, /--allow-uncontained/, "workflow must never opt out of OS containment");
  assert.match(WORKFLOW, /--repeat 5/);
  assert.match(WORKFLOW, /--seed 0/);
  assert.match(WORKFLOW, /--harnesses "\$\{LOCAL_HARNESSES:-manvi,aider\}"/);
  assert.match(WORKFLOW, /--schedule rotate/);

  const manifest = JSON.parse(readFileSync(MANIFEST_PATH, "utf8"));
  assert.deepEqual(Object.keys(manifest.runtimes).sort(), ["lm-studio", "ollama", "vllm"]);
  for (const [rt, cfg] of Object.entries(manifest.runtimes)) {
    assert.match(WORKFLOW, new RegExp(`runtime:\\s*${rt}\\b`), `matrix must include runtime ${rt}`);
    assert.ok(WORKFLOW.includes(cfg.model), `matrix must pin model ${cfg.model} for ${rt}`);
    assert.ok(
      WORKFLOW.includes(`bench/baselines/gpu-live/${cfg.baseline_file}`),
      `matrix must reference baseline bench/baselines/gpu-live/${cfg.baseline_file}`,
    );
  }
});

test("bench-gpu.yml gates paid providers and competitor arms behind workflow_dispatch, environment approval, and secrets, and allows selectable local peers", () => {
  const paidIdx = WORKFLOW.indexOf("\n  paid-comparison:\n");
  assert.ok(paidIdx > 0, "paid-comparison job must exist");
  const paidJob = WORKFLOW.slice(paidIdx);
  assert.match(paidJob, /if:\s*github\.event_name == 'workflow_dispatch' && inputs\.enable_paid_arms == true/);
  assert.match(paidJob, /environment:\s*gpu-bench-paid-approval/);
  assert.match(paidJob, /OWNER_APPROVAL.*APPROVE-PAID-BENCH/s);
  assert.match(paidJob, /secrets\.ANTHROPIC_API_KEY/);
  assert.match(paidJob, /secrets\.GEMINI_API_KEY/);
  assert.match(paidJob, /secrets\.XAI_API_KEY/);
  assert.match(paidJob, /--allow-paid-spend/);

  // Local job must not reference paid API keys or --allow-paid-spend.
  const localJob = WORKFLOW.slice(WORKFLOW.indexOf("\n  gpu-local-matrix:\n"), paidIdx);
  assert.doesNotMatch(localJob, /--allow-paid-spend/);
  assert.doesNotMatch(localJob, /secrets\.(ANTHROPIC|GEMINI|XAI)_API_KEY/);

  // Capability-probed local peers are selectable via local_harnesses input and manifest.
  assert.match(WORKFLOW, /local_harnesses:/, "bench-gpu.yml must allow selecting capability-probed local harnesses");
  const manifest = JSON.parse(readFileSync(MANIFEST_PATH, "utf8"));
  assert.deepEqual(manifest.excluded_harnesses, [], "manifest.excluded_harnesses must no longer exclude opencode");
  for (const peer of ["aider", "pi", "opencode", "openhands", "swe-agent"]) {
    assert.ok(
      Array.isArray(manifest.selectable_local_harnesses) && manifest.selectable_local_harnesses.includes(peer),
      `manifest.selectable_local_harnesses must include ${peer}`,
    );
  }

  // Nightly workflow must no longer write $HOME/.aider.conf.yml workaround.
  const nightlyWorkflow = readFileSync(path.join(ROOT, ".github/workflows/bench-nightly.yml"), "utf8");
  assert.doesNotMatch(nightlyWorkflow, /\.aider\.conf\.yml/, "bench-nightly.yml must not write $HOME/.aider.conf.yml workaround");

  // Artifacts uploaded even on failure.
  assert.ok(
    (WORKFLOW.match(/actions\/upload-artifact@/g) || []).length >= 2,
    "both local and paid jobs must upload gate JSON and scrubbed transcripts",
  );
  assert.match(localJob, /if:\s*always\(\)/);
  assert.match(paidJob, /if:\s*always\(\)/);

  // Paid job supports hosted-live baseline gating and --capture-baseline without weakening approval gates.
  assert.match(paidJob, /bench\/baselines\/hosted-live\/\$\{PAID_PROVIDER\}\.json/);
  assert.match(paidJob, /--capture-baseline/);
  assert.doesNotMatch(WORKFLOW, /--allow-short-dry-run/, "CI workflow must never pass --allow-short-dry-run");
  assert.doesNotMatch(WORKFLOW, /--no-coverage-audit/, "CI workflow must never pass --no-coverage-audit");
});

test("bench/baselines/hosted-live/manifest.json mirrors gpu-live/manifest.json with pending_owner_measurement and no synthetic baselines", () => {
  assert.ok(existsSync(HOSTED_MANIFEST_PATH), "bench/baselines/hosted-live/manifest.json must exist");
  const gpuManifest = JSON.parse(readFileSync(MANIFEST_PATH, "utf8"));
  const hostedManifest = JSON.parse(readFileSync(HOSTED_MANIFEST_PATH, "utf8"));

  assert.equal(hostedManifest.schema_version, "hosted-live-baselines.v1");
  assert.equal(hostedManifest.tasks_expected, gpuManifest.tasks_expected);
  assert.equal(hostedManifest.repeat_min, gpuManifest.repeat_min);
  assert.equal(hostedManifest.approval_required, true);
  assert.equal(hostedManifest.approval_environment, "gpu-bench-paid-approval");
  assert.equal(hostedManifest.approval_phrase, "APPROVE-PAID-BENCH");
  assert.deepEqual(hostedManifest.gate_thresholds, gpuManifest.gate_thresholds);

  assert.deepEqual(Object.keys(hostedManifest.providers).sort(), ["anthropic", "gemini", "xai"]);
  const hostedDir = path.dirname(HOSTED_MANIFEST_PATH);
  for (const [prov, cfg] of Object.entries(hostedManifest.providers)) {
    assert.ok(typeof cfg.model === "string" && cfg.model.length > 0, `${prov} must pin a default model`);
    assert.equal(cfg.baseline_file, `${prov}.json`);
    assert.equal(cfg.status, "pending_owner_measurement", `${prov} must remain pending_owner_measurement`);
    assert.equal(
      existsSync(path.join(hostedDir, cfg.baseline_file)),
      false,
      `no synthetic hosted baseline JSON may be committed for ${prov}`,
    );
  }
});

// ---------------------------------------------------------------- 3. Runner guardrails & mock-endpoint dry runs

test("bench-gpu-run.sh refuses unknown harnesses, --share-gpu, unapproved paid spend, missing baseline, and repeat < 5", () => {
  const tmp = mkdtempSync(path.join(tmpdir(), "bench-gpu-guard-"));
  try {
    const run = (args, extraEnv = {}) =>
      spawnSync("bash", [RUN_SCRIPT, ...args], {
        encoding: "utf8",
        env: { ...process.env, ...extraEnv },
      });

    const rUnknown = run(["--runtime", "vllm", "--model", "m", "--harnesses", "manvi,unknown-cli", "--artifact-dir", tmp]);
    assert.equal(rUnknown.status, 2);
    assert.match(rUnknown.stderr, /unsupported harness 'unknown-cli'/);

    const rShare = run(["--runtime", "vllm", "--model", "m", "--share-gpu", "--artifact-dir", tmp]);
    assert.equal(rShare.status, 2);
    assert.match(rShare.stderr, /refusing --share-gpu/);

    const rPaidProv = run(["--provider", "anthropic", "--model", "claude-sonnet", "--artifact-dir", tmp]);
    assert.equal(rPaidProv.status, 2);
    assert.match(rPaidProv.stderr, /refusing paid provider 'anthropic'/);

    const rPaidHarness = run(["--runtime", "vllm", "--model", "m", "--harnesses", "manvi,claude", "--artifact-dir", tmp]);
    assert.equal(rPaidHarness.status, 2);
    assert.match(rPaidHarness.stderr, /refusing paid competitor harness 'claude'/);

    const rPaidCodex = run(["--runtime", "vllm", "--model", "m", "--harnesses", "manvi,codex", "--artifact-dir", tmp]);
    assert.equal(rPaidCodex.status, 2);
    assert.match(rPaidCodex.stderr, /refusing paid competitor harness 'codex'/);

    const rShort = run(["--runtime", "vllm", "--model", "m", "--repeat", "2", "--artifact-dir", tmp]);
    assert.equal(rShort.status, 2);
    assert.match(rShort.stderr, /--repeat must be >= 5/);

    const rMissingBase = run([
      "--runtime", "vllm", "--model", "m", "--baseline", path.join(tmp, "does-not-exist.json"),
      "--artifact-dir", tmp,
    ]);
    assert.equal(rMissingBase.status, 1);
    assert.match(rMissingBase.stderr, /FAIL-CLOSED: baseline file not found/);

    // Hosted provider also fails closed when its hosted-live baseline is absent (even with --allow-paid-spend).
    const rMissingHostedBase = run(
      [
        "--provider", "anthropic", "--model", "claude-sonnet-4-20250514",
        "--allow-paid-spend", "--artifact-dir", tmp,
      ],
      { ANTHROPIC_API_KEY: "test-key-not-sent" },
    );
    assert.equal(rMissingHostedBase.status, 1);
    assert.match(rMissingHostedBase.stderr, /FAIL-CLOSED: baseline file not found:.*hosted-live\/anthropic\.json/);
  } finally {
    rmSync(tmp, { recursive: true, force: true });
  }
});

/**
 * Starts a local loopback HTTP server mocking Ollama, vLLM, or LM Studio.
 * @param {{ runtime: 'ollama'|'vllm'|'lm-studio', model: string, mode: 'pass'|'regress'|'unserved'|'mixed' }} cfg
 */
function startMockLocalServer(cfg) {
  let reqCount = 0;
  let episodeCount = 0;
  const fixedSearch = [
    'def search_range(nums, target):',
    '    lo, hi = 0, len(nums)',
    '    while lo < hi:',
    '        mid = (lo + hi) // 2',
    '        if nums[mid] < target:',
    '            lo = mid + 1',
    '        else:',
    '            hi = mid',
    '    first = lo',
    '    if first >= len(nums) or nums[first] != target:',
    '        return (-1, -1)',
    '    lo, hi = first, len(nums)',
    '    while lo < hi:',
    '        mid = (lo + hi) // 2',
    '        if nums[mid] <= target:',
    '            lo = mid + 1',
    '        else:',
    '            hi = mid',
    '    return (first, lo - 1)',
    '',
  ].join("\n");

  const fixedSlugify = [
    'import re',
    'def slugify(s):',
    '    return re.sub(r"[^a-z0-9]+", "-", s.lower()).strip("-")',
    '',
  ].join("\n");

  const server = http.createServer((req, res) => {
    const chunks = [];
    req.on("data", (c) => chunks.push(c));
    req.on("end", () => {
      const urlPath = (req.url || "").split("?")[0];
      if (urlPath === "/api/ps" && cfg.runtime === "ollama") {
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ models: [{ name: cfg.model }] }));
        return;
      }
      if (urlPath === "/api/version" && cfg.runtime === "ollama") {
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ version: "0.6.5" }));
        return;
      }
      if (urlPath === "/v1/models") {
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ object: "list", data: [{ id: cfg.model, max_model_len: 32768 }] }));
        return;
      }
      if (urlPath === "/version" && cfg.runtime === "vllm") {
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ version: "0.8.2" }));
        return;
      }
      if (urlPath === "/api/v1/models" && cfg.runtime === "lm-studio") {
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ models: [{ key: cfg.model, state: "loaded" }] }));
        return;
      }
      if (urlPath === "/v1/chat/completions") {
        reqCount += 1;
        if (cfg.mode === "unserved") {
          res.writeHead(401, { "Content-Type": "application/json" });
          res.end(JSON.stringify({ error: { message: "unauthorized", type: "authentication_error" } }));
          return;
        }
        const body = JSON.parse(Buffer.concat(chunks).toString("utf8") || "{}");
        const messages = body.messages || [];
        const toolResults = messages.filter((m) => m.role === "tool").length;
        if (toolResults === 0) {
          episodeCount += 1;
        }
        const shouldPass =
          cfg.mode === "pass" || (cfg.mode === "mixed" && episodeCount % 2 === 1);
        res.writeHead(200, { "Content-Type": "text/event-stream" });
        if (shouldPass && toolResults < 2) {
          const isClassfix = cfg.task === "classfix";
          const toolCall =
            toolResults === 0
              ? {
                  name: "devcouncil_read_file",
                  arguments: JSON.stringify({ path: isClassfix ? "slugify.py" : "searchlib.py" }),
                }
              : {
                  name: "devcouncil_write_file",
                  arguments: JSON.stringify({
                    path: isClassfix ? "slugify.py" : "searchlib.py",
                    content: isClassfix ? fixedSlugify : fixedSearch,
                  }),
                };
          const toolChunk = {
            id: `chatcmpl-${reqCount}`,
            object: "chat.completion.chunk",
            model: cfg.model,
            choices: [
              {
                index: 0,
                delta: {
                  role: "assistant",
                  tool_calls: [
                    {
                      index: 0,
                      id: `call-${reqCount}`,
                      type: "function",
                      function: toolCall,
                    },
                  ],
                },
                finish_reason: null,
              },
            ],
          };
          const stopChunk = {
            id: `chatcmpl-${reqCount}`,
            object: "chat.completion.chunk",
            model: cfg.model,
            choices: [{ index: 0, delta: {}, finish_reason: "tool_calls" }],
            usage: { prompt_tokens: 200, completion_tokens: 80, total_tokens: 280 },
          };
          res.write(`data: ${JSON.stringify(toolChunk)}\n\n`);
          res.write(`data: ${JSON.stringify(stopChunk)}\n\n`);
          res.write("data: [DONE]\n\n");
          res.end();
          return;
        }
        const textChunk = {
          id: `chatcmpl-${reqCount}`,
          object: "chat.completion.chunk",
          model: cfg.model,
          choices: [{ index: 0, delta: { role: "assistant", content: "Done." }, finish_reason: null }],
        };
        const doneChunk = {
          id: `chatcmpl-${reqCount}`,
          object: "chat.completion.chunk",
          model: cfg.model,
          choices: [{ index: 0, delta: {}, finish_reason: "stop" }],
          usage: { prompt_tokens: 180, completion_tokens: 20, total_tokens: 200 },
        };
        res.write(`data: ${JSON.stringify(textChunk)}\n\n`);
        res.write(`data: ${JSON.stringify(doneChunk)}\n\n`);
        res.write("data: [DONE]\n\n");
        res.end();
        return;
      }
      res.writeHead(404);
      res.end("not found");
    });
  });

  return new Promise((resolve) => {
    server.listen(0, "127.0.0.1", () => {
      const addr = server.address();
      resolve({
        baseURL: `http://127.0.0.1:${addr.port}/v1`,
        close: () => new Promise((r) => server.close(r)),
      });
    });
  });
}

function runAsync(cmd, args, opts = {}) {
  return new Promise((resolve) => {
    const child = spawn(cmd, args, { ...opts, stdio: ["ignore", "pipe", "pipe"] });
    let stdout = "";
    let stderr = "";
    child.stdout.on("data", (d) => { stdout += d.toString("utf8"); });
    child.stderr.on("data", (d) => { stderr += d.toString("utf8"); });
    child.on("close", (status) => resolve({ status, stdout, stderr }));
  });
}

test("bench-gpu-run.sh dry-run against mock local endpoints passes baseline gate and fails closed on regression or unserved episodes", async () => {
  const tmp = mkdtempSync(path.join(tmpdir(), "bench-gpu-dryrun-"));
  const binPath = path.join(tmp, "manvibench");
  const aiderBin = path.join(tmp, "aider");
  try {
    // Build manvibench once for all dry-run sub-checks.
    const build = spawnSync("go", ["build", "-o", binPath, "./cmd/manvibench"], {
      cwd: path.join(ROOT, "manvi"),
      encoding: "utf8",
      env: { ...process.env, CGO_ENABLED: "0" },
    });
    assert.equal(build.status, 0, `go build manvibench failed:\n${build.stdout}\n${build.stderr}`);

    // Stub peer binaries responding to --version, --help capability probes, and exiting 0 cleanly.
    const piBin = path.join(tmp, "pi");
    const opencodeBin = path.join(tmp, "opencode");
    const openhandsBin = path.join(tmp, "openhands");
    const sweAgentBin = path.join(tmp, "sweagent");

    writeFileSync(
      aiderBin,
      "#!/usr/bin/env bash\nif [[ \"${1:-}\" == \"--version\" ]]; then echo 'aider 0.86.1'; exit 0; fi\nif [[ \"${1:-}\" == \"--help\" ]]; then echo 'usage: aider --yes-always --no-auto-commits --model MODEL --openai-api-base URL --message MSG'; exit 0; fi\necho 'aider stub done'\nexit 0\n",
    );
    writeFileSync(
      piBin,
      "#!/usr/bin/env bash\nif [[ \"${1:-}\" == \"--version\" ]]; then echo '0.73.1'; exit 0; fi\nif [[ \"${1:-}\" == \"--help\" ]]; then echo 'Usage: pi --print --provider <name> --model <id>'; exit 0; fi\necho 'pi stub done'\nexit 0\n",
    );
    writeFileSync(
      opencodeBin,
      "#!/usr/bin/env bash\nif [[ \"${1:-}\" == \"--version\" ]]; then echo 'opencode 1.19.6'; exit 0; fi\nif [[ \"${1:-}\" == \"run\" && \"${2:-}\" == \"--help\" ]]; then echo 'Usage: opencode run --model <id> --base-url <url> -- <prompt>'; exit 0; fi\necho 'opencode stub done'\nexit 0\n",
    );
    writeFileSync(
      openhandsBin,
      "#!/usr/bin/env bash\nif [[ \"${1:-}\" == \"--version\" ]]; then echo 'openhands 0.41.0'; exit 0; fi\nif [[ \"${1:-}\" == \"--help\" ]]; then echo 'Usage: openhands --headless --model <id> --base-url <url> --task <prompt>'; exit 0; fi\necho 'openhands stub done'\nexit 0\n",
    );
    writeFileSync(
      sweAgentBin,
      "#!/usr/bin/env bash\nif [[ \"${1:-}\" == \"--version\" ]]; then echo 'sweagent 1.1.0'; exit 0; fi\nif [[ \"${1:-}\" == \"run\" && \"${2:-}\" == \"--help\" ]]; then echo 'Usage: sweagent run --agent.model.name <id> --agent.model.api_base <url> --problem_statement.text <prompt>'; exit 0; fi\necho 'sweagent stub done'\nexit 0\n",
    );
    for (const b of [aiderBin, piBin, opencodeBin, openhandsBin, sweAgentBin]) {
      chmodSync(b, 0o755);
    }

    const hasBwrap = spawnSync("which", ["bwrap"]).status === 0;
    const extraFlags = hasBwrap ? [] : ["--allow-uncontained"];
    const baseEnv = {
      ...process.env,
      MANVIBENCH_AIDER_BIN: aiderBin,
      MANVIBENCH_PI_BIN: piBin,
      MANVIBENCH_OPENCODE_BIN: opencodeBin,
      MANVIBENCH_OPENHANDS_BIN: openhandsBin,
      MANVIBENCH_SWE_AGENT_BIN: sweAgentBin,
      ...(hasBwrap ? {} : { MH_UNCONTAINED_SHELL: "1" }),
    };

    // 1. Capture baseline against mock vLLM endpoint with interleaved manvi,aider + transcripts.
    const vllmPass = await startMockLocalServer({ runtime: "vllm", model: "mock-vllm-model", mode: "pass" });
    const capDir = path.join(tmp, "art-capture");
    try {
      const rCap = await runAsync(
        "bash",
        [
          RUN_SCRIPT,
          "--runtime", "vllm",
          "--model", "mock-vllm-model",
          "--base-url", vllmPass.baseURL,
          "--repeat", "2",
          "--seed", "0",
          "--harnesses", "manvi,aider",
          "--schedule", "rotate",
          "--tasks", "binsearch",
          "--max-steps", "4",
          "--timeout", "1m",
          "--manvibench-bin", binPath,
          "--artifact-dir", capDir,
          "--capture-baseline",
          "--allow-short-dry-run",
          "--no-coverage-audit",
          ...extraFlags,
        ],
        { env: baseEnv },
      );
      assert.equal(rCap.status, 0, `capture failed:\n${rCap.stdout}\n${rCap.stderr}`);
      const baselineFile = path.join(capDir, "baseline-candidate.json");
      assert.ok(existsSync(baselineFile), "baseline-candidate.json must be written");
      const capDoc = JSON.parse(readFileSync(baselineFile, "utf8"));
      const proto = capDoc.provenance["mock-vllm-model|manvi"].protocol;
      assert.equal(proto.local_runtime, "vllm");
      assert.equal(proto.local_server_version, "0.8.2");
      assert.equal(proto.share_gpu, false);
      assert.equal(proto.schedule_mode, "rotate");
      assert.equal(capDoc.cells["mock-vllm-model|manvi"].mean, 1.0);
      assert.equal(capDoc.cells["mock-vllm-model|aider"], undefined, "white-box baseline-candidate.json must exclude black-box aider cell");
      const capH2H = JSON.parse(readFileSync(path.join(capDir, "head-to-head.json"), "utf8"));
      assert.ok(capH2H.cells["mock-vllm-model|aider"], "aider cell must be present in head-to-head.json");
      assert.ok(capH2H.deltas["mock-vllm-model|aider"], "head-to-head.json must include paired manvi vs aider delta");
      const transcriptsRoot = path.join(capDir, "transcripts");
      assert.ok(readdirSync(transcriptsRoot).length >= 1, "scrubbed transcripts must be collected");

      // 1b. All five locally runnable peers (aider, pi, opencode, openhands, swe-agent)
      // pass capability probes, appear in head-to-head.json, and are excluded from white-box gate.json.
      const allPeersDir = path.join(tmp, "art-all-peers");
      const rAllPeers = await runAsync(
        "bash",
        [
          RUN_SCRIPT,
          "--runtime", "vllm",
          "--model", "mock-vllm-model",
          "--base-url", vllmPass.baseURL,
          "--repeat", "1",
          "--seed", "0",
          "--harnesses", "manvi,aider,pi,opencode,openhands,swe-agent",
          "--schedule", "rotate",
          "--tasks", "classfix",
          "--max-steps", "2",
          "--timeout", "1m",
          "--manvibench-bin", binPath,
          "--artifact-dir", allPeersDir,
          "--capture-baseline",
          "--allow-short-dry-run",
          "--no-coverage-audit",
          ...extraFlags,
        ],
        { env: baseEnv },
      );
      assert.equal(rAllPeers.status, 0, `all-peers capture failed:\n${rAllPeers.stdout}\n${rAllPeers.stderr}`);
      const allPeersGate = JSON.parse(readFileSync(path.join(allPeersDir, "gate.json"), "utf8"));
      const allPeersH2H = JSON.parse(readFileSync(path.join(allPeersDir, "head-to-head.json"), "utf8"));
      for (const peer of ["aider", "pi", "opencode", "openhands", "swe-agent"]) {
        assert.equal(
          allPeersGate.cells[`mock-vllm-model|${peer}`],
          undefined,
          `white-box gate.json must exclude black-box ${peer} cell`,
        );
        assert.ok(allPeersH2H.cells[`mock-vllm-model|${peer}`], `${peer} cell must be present in head-to-head.json`);
        assert.ok(allPeersH2H.deltas[`mock-vllm-model|${peer}`], `head-to-head.json must include paired manvi vs ${peer} delta`);
      }

      // 2. Passing gate run against captured baseline.
      const passDir = path.join(tmp, "art-pass");
      const rPass = await runAsync(
        "bash",
        [
          RUN_SCRIPT,
          "--runtime", "vllm",
          "--model", "mock-vllm-model",
          "--base-url", vllmPass.baseURL,
          "--repeat", "2",
          "--seed", "0",
          "--harnesses", "manvi,aider",
          "--schedule", "rotate",
          "--tasks", "binsearch",
          "--max-steps", "4",
          "--timeout", "1m",
          "--baseline", baselineFile,
          "--manvibench-bin", binPath,
          "--artifact-dir", passDir,
          "--allow-short-dry-run",
          "--no-coverage-audit",
          ...extraFlags,
        ],
        { env: baseEnv },
      );
      assert.equal(rPass.status, 0, `passing gate failed:\n${rPass.stdout}\n${rPass.stderr}`);
      const passGate = JSON.parse(readFileSync(path.join(passDir, "gate.json"), "utf8"));
      assert.equal(passGate.regression_gate.passed, true);
      const passH2H = JSON.parse(readFileSync(path.join(passDir, "head-to-head.json"), "utf8"));
      assert.ok(passH2H.deltas["mock-vllm-model|aider"], "head-to-head report must include paired manvi vs aider delta");

      // 3. Regressed run against captured baseline must fail closed (exit 1).
      const vllmRegress = await startMockLocalServer({ runtime: "vllm", model: "mock-vllm-model", mode: "regress" });
      const regDir = path.join(tmp, "art-regress");
      try {
        // Point baseline's local_base_url to the new ephemeral port so protocol drift does not mask the regression test.
        const adjustedBase = JSON.parse(readFileSync(baselineFile, "utf8"));
        for (const p of Object.values(adjustedBase.provenance)) {
          p.protocol.local_base_url = vllmRegress.baseURL;
        }
        const adjBaseFile = path.join(tmp, "adjusted-baseline.json");
        writeFileSync(adjBaseFile, JSON.stringify(adjustedBase, null, 2));

        const rReg = await runAsync(
          "bash",
          [
            RUN_SCRIPT,
            "--runtime", "vllm",
            "--model", "mock-vllm-model",
            "--base-url", vllmRegress.baseURL,
            "--repeat", "2",
            "--seed", "0",
            "--harnesses", "manvi,aider",
            "--schedule", "rotate",
            "--tasks", "binsearch",
            "--max-steps", "4",
            "--timeout", "1m",
            "--baseline", adjBaseFile,
            "--manvibench-bin", binPath,
            "--artifact-dir", regDir,
            "--allow-short-dry-run",
            "--no-coverage-audit",
            ...extraFlags,
          ],
          { env: baseEnv },
        );
        assert.notEqual(rReg.status, 0, "regressed run must fail closed");
        const regGate = JSON.parse(readFileSync(path.join(regDir, "gate.json"), "utf8"));
        assert.equal(regGate.regression_gate.passed, false);
        assert.ok(regGate.regression_gate.failure_reasons.includes("regression"), JSON.stringify(regGate.regression_gate));
      } finally {
        await vllmRegress.close();
      }

      // 4. Unserved episodes (HTTP 401) must fail closed even in capture-baseline mode.
      const vllmUnserved = await startMockLocalServer({ runtime: "vllm", model: "mock-vllm-model", mode: "unserved" });
      const unservedDir = path.join(tmp, "art-unserved");
      try {
        const rUnserved = await runAsync(
          "bash",
          [
            RUN_SCRIPT,
            "--runtime", "vllm",
            "--model", "mock-vllm-model",
            "--base-url", vllmUnserved.baseURL,
            "--repeat", "1",
            "--seed", "0",
            "--harnesses", "manvi",
            "--schedule", "rotate",
            "--tasks", "binsearch",
            "--max-steps", "2",
            "--timeout", "1m",
            "--manvibench-bin", binPath,
            "--artifact-dir", unservedDir,
            "--capture-baseline",
            "--allow-short-dry-run",
            "--no-coverage-audit",
            ...extraFlags,
          ],
          { env: baseEnv },
        );
        assert.notEqual(rUnserved.status, 0, "unserved episodes (HTTP 401) must fail closed");
        assert.match(rUnserved.stderr, /unserved/i);
      } finally {
        await vllmUnserved.close();
      }
    } finally {
      await vllmPass.close();
    }

    // 5. Mock Ollama and LM Studio runtimes also wire --runtime and version attestation cleanly.
    const ollamaSrv = await startMockLocalServer({ runtime: "ollama", model: "mock-ollama-model", mode: "pass" });
    try {
      const rOllama = await runAsync(
        "bash",
        [
          RUN_SCRIPT,
          "--runtime", "ollama",
          "--model", "mock-ollama-model",
          "--base-url", ollamaSrv.baseURL,
          "--repeat", "1",
          "--seed", "0",
          "--harnesses", "manvi",
          "--schedule", "rotate",
          "--tasks", "binsearch",
          "--max-steps", "4",
          "--timeout", "1m",
          "--manvibench-bin", binPath,
          "--artifact-dir", path.join(tmp, "art-ollama"),
          "--capture-baseline",
          "--allow-short-dry-run",
          "--no-coverage-audit",
          ...extraFlags,
        ],
        { env: baseEnv },
      );
      assert.equal(rOllama.status, 0, `ollama dry-run failed:\n${rOllama.stdout}\n${rOllama.stderr}`);
      const doc = JSON.parse(readFileSync(path.join(tmp, "art-ollama/gate.json"), "utf8"));
      assert.equal(doc.provenance["mock-ollama-model|manvi"].protocol.local_runtime, "ollama");
      assert.equal(doc.provenance["mock-ollama-model|manvi"].protocol.local_server_version, "0.6.5");
    } finally {
      await ollamaSrv.close();
    }

    const lmSrv = await startMockLocalServer({ runtime: "lm-studio", model: "mock-lms-model", mode: "pass" });
    try {
      const rLms = await runAsync(
        "bash",
        [
          RUN_SCRIPT,
          "--runtime", "lm-studio",
          "--model", "mock-lms-model",
          "--base-url", lmSrv.baseURL,
          "--local-server-version", "0.3.14",
          "--repeat", "1",
          "--seed", "0",
          "--harnesses", "manvi",
          "--schedule", "rotate",
          "--tasks", "binsearch",
          "--max-steps", "4",
          "--timeout", "1m",
          "--manvibench-bin", binPath,
          "--artifact-dir", path.join(tmp, "art-lms"),
          "--capture-baseline",
          "--allow-short-dry-run",
          "--no-coverage-audit",
          ...extraFlags,
        ],
        { env: baseEnv },
      );
      assert.equal(rLms.status, 0, `lm-studio dry-run failed:\n${rLms.stdout}\n${rLms.stderr}`);
      const doc = JSON.parse(readFileSync(path.join(tmp, "art-lms/gate.json"), "utf8"));
      assert.equal(doc.provenance["mock-lms-model|manvi"].protocol.local_runtime, "lm-studio");
      assert.equal(doc.provenance["mock-lms-model|manvi"].protocol.local_server_version, "0.3.14");
    } finally {
      await lmSrv.close();
    }

    // 6. Post-capture baseline validator (full --repeat 5 without --allow-short-dry-run or --no-coverage-audit):
    // rejects zero-pass candidates, rejects degenerate all-pass candidates, and accepts mixed non-degenerate candidates.
    const vllmZero = await startMockLocalServer({ runtime: "vllm", model: "mock-vllm-model", mode: "regress", task: "classfix" });
    const zeroCapDir = path.join(tmp, "art-cap-zero");
    try {
      const rZeroCap = await runAsync(
        "bash",
        [
          RUN_SCRIPT,
          "--runtime", "vllm",
          "--model", "mock-vllm-model",
          "--base-url", vllmZero.baseURL,
          "--repeat", "5",
          "--seed", "0",
          "--harnesses", "manvi",
          "--schedule", "rotate",
          "--tasks", "classfix",
          "--max-steps", "4",
          "--timeout", "1m",
          "--manvibench-bin", binPath,
          "--artifact-dir", zeroCapDir,
          "--capture-baseline",
          ...extraFlags,
        ],
        { env: baseEnv },
      );
      assert.notEqual(rZeroCap.status, 0, "capture-baseline must reject zero-pass candidate");
      assert.match(rZeroCap.stderr, /FAIL-CLOSED: candidate baseline rejected/);
      assert.match(rZeroCap.stderr, /unmeasurable pass-rate headroom/);
      assert.equal(existsSync(path.join(zeroCapDir, "baseline-candidate.json")), false);
    } finally {
      await vllmZero.close();
    }

    const vllmAllPass = await startMockLocalServer({ runtime: "vllm", model: "mock-vllm-model", mode: "pass", task: "classfix" });
    const degenCapDir = path.join(tmp, "art-cap-degen");
    try {
      const rDegenCap = await runAsync(
        "bash",
        [
          RUN_SCRIPT,
          "--runtime", "vllm",
          "--model", "mock-vllm-model",
          "--base-url", vllmAllPass.baseURL,
          "--repeat", "5",
          "--seed", "0",
          "--harnesses", "manvi",
          "--schedule", "rotate",
          "--tasks", "classfix",
          "--max-steps", "4",
          "--timeout", "1m",
          "--manvibench-bin", binPath,
          "--artifact-dir", degenCapDir,
          "--capture-baseline",
          ...extraFlags,
        ],
        { env: baseEnv },
      );
      assert.notEqual(rDegenCap.status, 0, "capture-baseline must reject degenerate all-pass candidate");
      assert.match(rDegenCap.stderr, /FAIL-CLOSED: candidate baseline rejected/);
      assert.match(rDegenCap.stderr, /degenerate_intervals is non-empty/);
      assert.equal(existsSync(path.join(degenCapDir, "baseline-candidate.json")), false);
    } finally {
      await vllmAllPass.close();
    }

    const vllmMixed = await startMockLocalServer({ runtime: "vllm", model: "mock-vllm-model", mode: "mixed", task: "classfix" });
    const mixedCapDir = path.join(tmp, "art-cap-mixed");
    try {
      const rMixedCap = await runAsync(
        "bash",
        [
          RUN_SCRIPT,
          "--runtime", "vllm",
          "--model", "mock-vllm-model",
          "--base-url", vllmMixed.baseURL,
          "--repeat", "5",
          "--seed", "0",
          "--harnesses", "manvi",
          "--schedule", "rotate",
          "--tasks", "classfix",
          "--max-steps", "4",
          "--timeout", "1m",
          "--manvibench-bin", binPath,
          "--artifact-dir", mixedCapDir,
          "--capture-baseline",
          ...extraFlags,
        ],
        { env: baseEnv },
      );
      assert.equal(rMixedCap.status, 0, `mixed non-degenerate capture must pass:\n${rMixedCap.stdout}\n${rMixedCap.stderr}`);
      const mixedFile = path.join(mixedCapDir, "baseline-candidate.json");
      assert.ok(existsSync(mixedFile), "validated mixed baseline-candidate.json must be written");
      const mixedDoc = JSON.parse(readFileSync(mixedFile, "utf8"));
      assert.ok(mixedDoc.cells["mock-vllm-model|manvi"].mean > 0.05);
      assert.deepEqual(mixedDoc.degenerate_intervals, {});
      assert.notEqual(mixedDoc.coverage.skipped, true);
    } finally {
      await vllmMixed.close();
    }
  } finally {
    rmSync(tmp, { recursive: true, force: true });
  }
});
