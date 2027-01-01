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
const CAPTURE_SCRIPT = path.join(ROOT, "bench/capture_baselines.py");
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

// The in-process harness plans and leases its task in a real dcstore, which it
// runs by name. Built as verify.sh builds it, once.
let builtDcstoreDir;
function dcstoreDir() {
  if (!builtDcstoreDir) {
    const crates = path.join(ROOT, "crates");
    const build = spawnSync("cargo", ["build", "-q", "-p", "dc-store", "--bin", "dcstore"], { cwd: crates, encoding: "utf8" });
    assert.equal(build.status, 0, `building dcstore failed: ${build.error ?? ""}\n${build.stderr}`);
    builtDcstoreDir = path.join(path.resolve(crates, process.env.CARGO_TARGET_DIR || "target"), "debug");
  }
  return builtDcstoreDir;
}

test("bench-gpu.yml puts a pinned dcstore beside manvibench in every job that runs it", () => {
  const jobs = WORKFLOW.split("- name: Build manvibench").slice(1);
  assert.equal(jobs.length, 2);
  for (const job of jobs) {
    const build = job.slice(0, job.indexOf("- name: Run "));
    assert.match(build, /scripts\/module-pins\.txt/);
    assert.match(build, /cargo build [^\n]*-p dc-store --bin dcstore/);
    assert.match(build, /RUNNER_TEMP\/bin" >> "\$GITHUB_PATH"/);
  }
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
        // A real server calls no tool for a request that offers none.
        const offersTools = (body.tools || []).length > 0;
        if (toolResults === 0 && (offersTools || !cfg.onlyCountToolOffers)) {
          episodeCount += 1;
        }
        const shouldPass =
          cfg.mode === "pass" ||
          (cfg.mode === "mixed" && episodeCount % 2 === 1) ||
          (cfg.mode === "one-of-five" && episodeCount % 5 === 1);
        res.writeHead(200, { "Content-Type": "text/event-stream" });
        if (offersTools && shouldPass && toolResults < 2) {
          const isClassfix = cfg.task === "classfix";
          const readArgs = cfg.repairableArgs
            ? `{"path": "${isClassfix ? "slugify.py" : "searchlib.py"}",}`
            : JSON.stringify({ path: isClassfix ? "slugify.py" : "searchlib.py" });
          const toolCall =
            toolResults === 0
              ? {
                  name: "devcouncil_read_file",
                  arguments: readArgs,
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

    // Stub peer binaries responding to --version, --help capability probes,
    // making a single completion request through the accounting proxy, and exiting 0.
    const piBin = path.join(tmp, "pi");
    const opencodeBin = path.join(tmp, "opencode");
    const openhandsBin = path.join(tmp, "openhands");
    const sweAgentBin = path.join(tmp, "sweagent");

    const peerProxyCall = `python3 -c 'import os,urllib.request; u=os.environ.get("OPENAI_BASE_URL","").rstrip("/"); u and urllib.request.urlopen(urllib.request.Request(u+"/chat/completions", data=b"{\\"model\\":\\"mock-vllm-model\\",\\"stream\\":true,\\"messages\\":[{\\"role\\":\\"user\\",\\"content\\":\\"hi\\"}]}", headers={"Content-Type":"application/json"})).read()'`;

    writeFileSync(
      aiderBin,
      `#!/usr/bin/env bash\nif [[ "\${1:-}" == "--version" ]]; then echo 'aider 0.86.1'; exit 0; fi\nif [[ "\${1:-}" == "--help" ]]; then echo 'usage: aider --yes-always --no-auto-commits --model MODEL --openai-api-base URL --message MSG'; exit 0; fi\n${peerProxyCall}\necho 'aider stub done'\nexit 0\n`,
    );
    writeFileSync(
      piBin,
      `#!/usr/bin/env bash\nif [[ "\${1:-}" == "--version" ]]; then echo '0.73.1'; exit 0; fi\nif [[ "\${1:-}" == "--help" ]]; then echo 'Usage: pi --print --provider <name> --model <id>'; exit 0; fi\n${peerProxyCall}\necho 'pi stub done'\nexit 0\n`,
    );
    writeFileSync(
      opencodeBin,
      `#!/usr/bin/env bash\nif [[ "\${1:-}" == "--version" ]]; then echo 'opencode 1.19.6'; exit 0; fi\nif [[ "\${1:-}" == "run" && "\${2:-}" == "--help" ]]; then echo 'Usage: opencode run --model <id> --base-url <url> -- <prompt>'; exit 0; fi\n${peerProxyCall}\necho 'opencode stub done'\nexit 0\n`,
    );
    writeFileSync(
      openhandsBin,
      `#!/usr/bin/env bash\nif [[ "\${1:-}" == "--version" ]]; then echo 'openhands 0.41.0'; exit 0; fi\nif [[ "\${1:-}" == "--help" ]]; then echo 'Usage: openhands --headless --override-with-envs --model <id> --base-url <url> --task <prompt>'; exit 0; fi\n${peerProxyCall}\necho 'openhands stub done'\nexit 0\n`,
    );
    writeFileSync(
      sweAgentBin,
      `#!/usr/bin/env bash\nif [[ "\${1:-}" == "--version" ]]; then echo 'sweagent 1.1.0'; exit 0; fi\nif [[ "\${1:-}" == "run" && "\${2:-}" == "--help" ]]; then echo 'This is SWE-agent version 1.1.0. Usage: sweagent run --agent.model.name <id> --agent.model.api_base <url> --problem_statement.text <prompt> --env.repo.path <dir>'; exit 0; fi\n${peerProxyCall}\necho 'sweagent stub done'\nexit 0\n`,
    );
    for (const b of [aiderBin, piBin, opencodeBin, openhandsBin, sweAgentBin]) {
      chmodSync(b, 0o755);
    }

    const hasBwrap = spawnSync("which", ["bwrap"]).status === 0;
    const extraFlags = hasBwrap ? [] : ["--allow-uncontained"];
    // manvibench refuses a peer that applies no OS containment. The peers here are
    // this test's own stubs, so runs that name one use the test-only opt-out.
    const peerFlags = ["--allow-uncontained"];
    const baseEnv = {
      ...process.env,
      PATH: `${dcstoreDir()}${path.delimiter}${process.env.PATH}`,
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
          ...peerFlags,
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
      assert.ok(capDoc.cells["mock-vllm-model|aider"], "proxy-instrumented aider cell must enter baseline-candidate.json");
      assert.ok(
        capDoc.cell_metrics["mock-vllm-model|aider"].prompt_tokens.mean > 0,
        "aider prompt_tokens must be captured via accounting proxy",
      );
      assert.ok(
        capDoc.cell_metrics["mock-vllm-model|aider"].output_tokens.mean > 0,
        "aider output_tokens must be captured via accounting proxy",
      );
      assert.equal(
        capDoc.cell_metrics["mock-vllm-model|aider"].tool_errors.mean,
        0,
        "aider tool_errors must be non-null via accounting proxy",
      );
      const capH2H = JSON.parse(readFileSync(path.join(capDir, "head-to-head.json"), "utf8"));
      assert.ok(capH2H.cells["mock-vllm-model|aider"], "aider cell must be present in head-to-head.json");
      assert.ok(capH2H.deltas["mock-vllm-model|aider"], "head-to-head.json must include paired manvi vs aider delta");
      const transcriptsRoot = path.join(capDir, "transcripts");
      assert.ok(readdirSync(transcriptsRoot).length >= 1, "scrubbed transcripts must be collected");

      // 1b. All five locally runnable peers (aider, pi, opencode, openhands, swe-agent)
      // pass capability probes, appear in head-to-head.json, and enter multi-metric gate.json.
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
          ...peerFlags,
        ],
        { env: baseEnv },
      );
      assert.equal(rAllPeers.status, 0, `all-peers capture failed:\n${rAllPeers.stdout}\n${rAllPeers.stderr}`);
      const allPeersGate = JSON.parse(readFileSync(path.join(allPeersDir, "gate.json"), "utf8"));
      const allPeersH2H = JSON.parse(readFileSync(path.join(allPeersDir, "head-to-head.json"), "utf8"));
      for (const peer of ["aider", "pi", "opencode", "openhands", "swe-agent"]) {
        assert.ok(
          allPeersGate.cells[`mock-vllm-model|${peer}`],
          `multi-metric gate.json must include proxy-instrumented ${peer} cell`,
        );
        assert.ok(
          allPeersGate.cell_metrics[`mock-vllm-model|${peer}`].prompt_tokens.mean > 0,
          `${peer} prompt_tokens must be captured via accounting proxy`,
        );
        assert.ok(allPeersH2H.cells[`mock-vllm-model|${peer}`], `${peer} cell must be present in head-to-head.json`);
        assert.ok(allPeersH2H.deltas[`mock-vllm-model|${peer}`], `head-to-head.json must include paired manvi vs ${peer} delta`);
      }

      // 1c. A peer emitting complete token + tool-error telemetry (opencode --format json)
      // is eligible for gate.json while a telemetry-less peer (aider stub without proxy call) stays excluded.
      const opencodeTelBin = path.join(tmp, "opencode-telemetry");
      writeFileSync(
        opencodeTelBin,
        "#!/usr/bin/env bash\n" +
          "if [[ \"${1:-}\" == \"--version\" ]]; then echo 'opencode 1.19.6'; exit 0; fi\n" +
          "if [[ \"${1:-}\" == \"run\" && \"${2:-}\" == \"--help\" ]]; then echo 'Usage: opencode run --model <id> --base-url <url> --format <fmt> --max-steps <n> -- <prompt>'; exit 0; fi\n" +
          "echo '{\"type\":\"tool_use\",\"part\":{\"type\":\"tool\",\"tool\":\"read\",\"state\":{\"status\":\"completed\"}}}'\n" +
          "echo '{\"type\":\"step_finish\",\"part\":{\"tokens\":{\"input\":180,\"output\":40},\"cost\":0.001}}'\n" +
          "exit 0\n",
      );
      chmodSync(opencodeTelBin, 0o755);
      const aiderNoTelBin = path.join(tmp, "aider-no-telemetry");
      writeFileSync(
        aiderNoTelBin,
        "#!/usr/bin/env bash\n" +
          "if [[ \"${1:-}\" == \"--version\" ]]; then echo 'aider 0.86.1'; exit 0; fi\n" +
          "if [[ \"${1:-}\" == \"--help\" ]]; then echo 'usage: aider --yes-always --no-auto-commits --model MODEL --openai-api-base URL --message MSG'; exit 0; fi\n" +
          "echo 'aider no-telemetry stub done'\n" +
          "exit 0\n",
      );
      chmodSync(aiderNoTelBin, 0o755);
      const telPeerDir = path.join(tmp, "art-telemetry-peer");
      const rTelPeer = await runAsync(
        "bash",
        [
          RUN_SCRIPT,
          "--runtime", "vllm",
          "--model", "mock-vllm-model",
          "--base-url", vllmPass.baseURL,
          "--repeat", "1",
          "--seed", "0",
          "--harnesses", "manvi,opencode,aider",
          "--schedule", "rotate",
          "--tasks", "classfix",
          "--max-steps", "2",
          "--timeout", "1m",
          "--manvibench-bin", binPath,
          "--artifact-dir", telPeerDir,
          "--capture-baseline",
          "--allow-short-dry-run",
          "--no-coverage-audit",
          ...peerFlags,
        ],
        { env: { ...baseEnv, MANVIBENCH_OPENCODE_BIN: opencodeTelBin, MANVIBENCH_AIDER_BIN: aiderNoTelBin } },
      );
      assert.equal(rTelPeer.status, 0, `telemetry-peer capture failed:\n${rTelPeer.stdout}\n${rTelPeer.stderr}`);
      const telGate = JSON.parse(readFileSync(path.join(telPeerDir, "gate.json"), "utf8"));
      assert.ok(
        telGate.cells["mock-vllm-model|opencode"],
        "opencode cell with complete token and tool-error telemetry must be eligible for gate.json",
      );
      assert.equal(
        telGate.cells["mock-vllm-model|aider"],
        undefined,
        "telemetry-less aider stub must remain excluded from gate.json",
      );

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
          ...peerFlags,
        ],
        { env: baseEnv },
      );
      assert.equal(rPass.status, 0, `passing gate failed:\n${rPass.stdout}\n${rPass.stderr}`);
      const passGate = JSON.parse(readFileSync(path.join(passDir, "gate.json"), "utf8"));
      assert.equal(passGate.regression_gate.passed, true);
      assert.equal(passGate.regression_gate.max_drop, 0.05);
      const passDecodingGate = JSON.parse(readFileSync(path.join(passDir, "manvi-decoding-gate.json"), "utf8"));
      assert.equal(passDecodingGate.regression_gate.passed, true);
      assert.equal(passDecodingGate.regression_gate.max_drop, 0.05);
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
            ...peerFlags,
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

test("bench-gpu-run.sh decoding gate uses configured 0.05 max-drop while still failing closed on >0.05 pass drop or >0.02 decoding increase", async () => {
  const tmp = mkdtempSync(path.join(tmpdir(), "bench-gpu-maxdrop-"));
  const binPath = path.join(tmp, "manvibench");
  const aiderBin = path.join(tmp, "aider");
  try {
    const build = spawnSync("go", ["build", "-o", binPath, "./cmd/manvibench"], {
      cwd: path.join(ROOT, "manvi"),
      encoding: "utf8",
      env: { ...process.env, CGO_ENABLED: "0" },
    });
    assert.equal(build.status, 0, `go build manvibench failed:\n${build.stdout}\n${build.stderr}`);

    const peerProxyCall = `python3 -c 'import os,urllib.request; u=os.environ.get("OPENAI_BASE_URL","").rstrip("/"); u and urllib.request.urlopen(urllib.request.Request(u+"/chat/completions", data=b"{\\"model\\":\\"mock-vllm-model\\",\\"stream\\":true,\\"messages\\":[{\\"role\\":\\"user\\",\\"content\\":\\"hi\\"}]}", headers={"Content-Type":"application/json"})).read()'`;
    writeFileSync(
      aiderBin,
      `#!/usr/bin/env bash\nif [[ "\${1:-}" == "--version" ]]; then echo 'aider 0.86.1'; exit 0; fi\nif [[ "\${1:-}" == "--help" ]]; then echo 'usage: aider --yes-always --no-auto-commits --model MODEL --openai-api-base URL --message MSG'; exit 0; fi\n${peerProxyCall}\necho 'aider stub done'\nexit 0\n`,
    );
    chmodSync(aiderBin, 0o755);

    const hasBwrap = spawnSync("which", ["bwrap"]).status === 0;
    const baseEnv = {
      ...process.env,
      PATH: `${dcstoreDir()}${path.delimiter}${process.env.PATH}`,
      MANVIBENCH_AIDER_BIN: aiderBin,
      ...(hasBwrap ? {} : { MH_UNCONTAINED_SHELL: "1" }),
    };

    const manifest = JSON.parse(readFileSync(MANIFEST_PATH, "utf8"));
    const expectedMaxDrop = manifest.gate_thresholds.max_drop;
    assert.equal(expectedMaxDrop, 0.05);

    // Capture a baseline with manvi passing 1/5 episodes on classfix (non-degenerate, cur_hi < 0.90)
    // and aider stub (so gate.json excludes decoding telemetry and manvi-decoding-gate.json is the
    // sole enforcer of white-box decoding rates).
    const srv = await startMockLocalServer({
      runtime: "vllm",
      model: "mock-vllm-model",
      mode: "one-of-five",
      task: "classfix",
      onlyCountToolOffers: true,
    });
    try {
      const capDir = path.join(tmp, "art-cap");
      const rCap = await runAsync(
        "bash",
        [
          RUN_SCRIPT,
          "--runtime", "vllm",
          "--model", "mock-vllm-model",
          "--base-url", srv.baseURL,
          "--repeat", "5",
          "--seed", "0",
          "--harnesses", "manvi,aider",
          "--schedule", "rotate",
          "--tasks", "classfix",
          "--max-steps", "4",
          "--timeout", "1m",
          "--manvibench-bin", binPath,
          "--artifact-dir", capDir,
          "--capture-baseline",
          "--allow-short-dry-run",
          "--no-coverage-audit",
          "--allow-uncontained",
        ],
        { env: baseEnv },
      );
      assert.equal(rCap.status, 0, `capture failed:\n${rCap.stdout}\n${rCap.stderr}`);
      const capBaseline = JSON.parse(readFileSync(path.join(capDir, "baseline-candidate.json"), "utf8"));
      const cellKey = "mock-vllm-model|manvi";
      const curHi = capBaseline.cells[cellKey].hi;
      assert.ok(curHi < 0.90, `expected cur_hi < 0.90 so drop_ci_lo in (0, 0.05] and > 0.05 are constructible, got ${curHi}`);

      // 1. Baseline yielding 0.0 < drop_ci_lo <= 0.05 with unchanged decoding rates:
      //    must pass both gate.json and manvi-decoding-gate.json with max_drop === 0.05.
      const smallDropBase = structuredClone(capBaseline);
      smallDropBase.cells[cellKey].mean = Number((curHi + 0.03).toFixed(6));
      const smallDropFile = path.join(tmp, "baseline-small-drop.json");
      writeFileSync(smallDropFile, JSON.stringify(smallDropBase, null, 2));

      const smallDropDir = path.join(tmp, "art-small-drop");
      const rSmallDrop = await runAsync(
        "bash",
        [
          RUN_SCRIPT,
          "--runtime", "vllm",
          "--model", "mock-vllm-model",
          "--base-url", srv.baseURL,
          "--repeat", "5",
          "--seed", "0",
          "--harnesses", "manvi,aider",
          "--schedule", "rotate",
          "--tasks", "classfix",
          "--max-steps", "4",
          "--timeout", "1m",
          "--baseline", smallDropFile,
          "--manvibench-bin", binPath,
          "--artifact-dir", smallDropDir,
          "--allow-short-dry-run",
          "--no-coverage-audit",
          "--allow-uncontained",
        ],
        { env: baseEnv },
      );
      assert.equal(
        rSmallDrop.status,
        0,
        `run with 0 < drop_ci_lo <= 0.05 must pass both gates:\n${rSmallDrop.stdout}\n${rSmallDrop.stderr}`,
      );
      const smallGate = JSON.parse(readFileSync(path.join(smallDropDir, "gate.json"), "utf8"));
      const smallDecGate = JSON.parse(readFileSync(path.join(smallDropDir, "manvi-decoding-gate.json"), "utf8"));
      assert.equal(smallGate.regression_gate.passed, true);
      assert.equal(smallGate.regression_gate.max_drop, expectedMaxDrop);
      assert.equal(smallDecGate.regression_gate.passed, true);
      assert.equal(smallDecGate.regression_gate.max_drop, expectedMaxDrop);
      assert.ok(
        smallDecGate.regression_gate.cells[cellKey].drop_ci_lo > 0.0 &&
          smallDecGate.regression_gate.cells[cellKey].drop_ci_lo <= expectedMaxDrop,
        `expected 0 < drop_ci_lo <= 0.05, got ${smallDecGate.regression_gate.cells[cellKey].drop_ci_lo}`,
      );

      // 2. Baseline yielding drop_ci_lo > 0.05 must still fail closed with regression.
      const bigDropBase = structuredClone(capBaseline);
      bigDropBase.cells[cellKey].mean = Number((curHi + 0.08).toFixed(6));
      const bigDropFile = path.join(tmp, "baseline-big-drop.json");
      writeFileSync(bigDropFile, JSON.stringify(bigDropBase, null, 2));

      const bigDropDir = path.join(tmp, "art-big-drop");
      const rBigDrop = await runAsync(
        "bash",
        [
          RUN_SCRIPT,
          "--runtime", "vllm",
          "--model", "mock-vllm-model",
          "--base-url", srv.baseURL,
          "--repeat", "5",
          "--seed", "0",
          "--harnesses", "manvi,aider",
          "--schedule", "rotate",
          "--tasks", "classfix",
          "--max-steps", "4",
          "--timeout", "1m",
          "--baseline", bigDropFile,
          "--manvibench-bin", binPath,
          "--artifact-dir", bigDropDir,
          "--allow-short-dry-run",
          "--no-coverage-audit",
          "--allow-uncontained",
        ],
        { env: baseEnv },
      );
      assert.notEqual(rBigDrop.status, 0, "drop_ci_lo > 0.05 must fail closed");
      const bigGate = JSON.parse(readFileSync(path.join(bigDropDir, "gate.json"), "utf8"));
      assert.equal(bigGate.regression_gate.passed, false);
      assert.ok(bigGate.regression_gate.failure_reasons.includes("regression"), JSON.stringify(bigGate.regression_gate));

      // 3. Decoding-rate increase above 0.02 (repair_rate_per_call > 0.02) must still fail closed
      //    in manvi-decoding-gate.json even when pass-rate drop is within [0, 0.05].
      const srvRepair = await startMockLocalServer({
        runtime: "vllm",
        model: "mock-vllm-model",
        mode: "one-of-five",
        task: "classfix",
        onlyCountToolOffers: true,
        repairableArgs: true,
      });
      try {
        const decBase = structuredClone(smallDropBase);
        for (const p of Object.values(decBase.provenance)) {
          p.protocol.local_base_url = srvRepair.baseURL;
        }
        const decBaseFile = path.join(tmp, "baseline-decoding-regress.json");
        writeFileSync(decBaseFile, JSON.stringify(decBase, null, 2));

        const decDir = path.join(tmp, "art-decoding-regress");
        const rDec = await runAsync(
          "bash",
          [
            RUN_SCRIPT,
            "--runtime", "vllm",
            "--model", "mock-vllm-model",
            "--base-url", srvRepair.baseURL,
            "--repeat", "5",
            "--seed", "0",
            "--harnesses", "manvi,aider",
            "--schedule", "rotate",
            "--tasks", "classfix",
            "--max-steps", "4",
            "--timeout", "1m",
            "--baseline", decBaseFile,
            "--manvibench-bin", binPath,
            "--artifact-dir", decDir,
            "--allow-short-dry-run",
            "--no-coverage-audit",
            "--allow-uncontained",
          ],
          { env: baseEnv },
        );
        assert.notEqual(rDec.status, 0, "decoding-rate increase > 0.02 must fail closed");
        const decGate = JSON.parse(readFileSync(path.join(decDir, "manvi-decoding-gate.json"), "utf8"));
        assert.equal(decGate.regression_gate.passed, false);
        assert.equal(decGate.regression_gate.max_drop, expectedMaxDrop);
        assert.ok(
          decGate.regression_gate.failure_reasons.includes("tool_call_decoding_regression"),
          JSON.stringify(decGate.regression_gate),
        );
      } finally {
        await srvRepair.close();
      }
    } finally {
      await srv.close();
    }
  } finally {
    rmSync(tmp, { recursive: true, force: true });
  }
});

// ---------------------------------------------------------------- 4. Hosted-live manifest & capture_baselines.py

test("bench/baselines/hosted-live/manifest.json and bench-gpu.yml define pinned hosted defaults, episode caps, and validation", () => {
  assert.ok(existsSync(HOSTED_MANIFEST_PATH), "bench/baselines/hosted-live/manifest.json must exist");
  const hosted = JSON.parse(readFileSync(HOSTED_MANIFEST_PATH, "utf8"));
  assert.equal(hosted.schema_version, "hosted-live-baselines.v1");
  assert.equal(hosted.approval_phrase, "APPROVE-PAID-BENCH");
  assert.equal(hosted.approval_environment, "gpu-bench-paid-approval");
  assert.ok(hosted.max_episodes_per_run >= 1 && hosted.max_episodes_per_run <= 190);
  assert.deepEqual(Object.keys(hosted.providers).sort(), ["anthropic", "gemini", "xai"]);
  for (const [prov, cfg] of Object.entries(hosted.providers)) {
    assert.ok(cfg.model && typeof cfg.model === "string", `hosted manifest must pin model for ${prov}`);
    assert.equal(cfg.baseline_file, `${prov}.json`);
    assert.equal(cfg.status, "pending_owner_measurement", `${prov} must remain pending_owner_measurement`);
    assert.ok(
      !existsSync(path.join(ROOT, "bench/baselines/hosted-live", cfg.baseline_file)),
      `must not commit synthetic baseline bench/baselines/hosted-live/${cfg.baseline_file}`,
    );
  }
  assert.match(WORKFLOW, /paid_max_episodes:/, "bench-gpu.yml must declare paid_max_episodes input");
  assert.match(WORKFLOW, /bench\/capture_baselines\.py/, "bench-gpu.yml must validate captured baselines via bench/capture_baselines.py");
});

/**
 * Mock local server that produces mixed pass/fail across episodes so 95% CIs
 * are non-degenerate (lo < hi) and coverage.skipped is false.
 */
function startMixedMockLocalServer(cfg) {
  let reqCount = 0;
  let episodeIndex = 0;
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

  const server = http.createServer((req, res) => {
    const chunks = [];
    req.on("data", (c) => chunks.push(c));
    req.on("end", () => {
      const urlPath = (req.url || "").split("?")[0];
      if (urlPath === "/api/ps" && cfg.runtime === "ollama") {
        const models = cfg.extraModel
          ? [{ name: cfg.model }, { name: cfg.extraModel }]
          : [{ name: cfg.model }];
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ models }));
        return;
      }
      if (urlPath === "/api/version" && cfg.runtime === "ollama") {
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ version: "0.6.5" }));
        return;
      }
      if (urlPath === "/v1/models") {
        const data = cfg.extraModel
          ? [{ id: cfg.model, max_model_len: 32768 }, { id: cfg.extraModel, max_model_len: 32768 }]
          : [{ id: cfg.model, max_model_len: 32768 }];
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end(JSON.stringify({ object: "list", data }));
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
        const body = JSON.parse(Buffer.concat(chunks).toString("utf8") || "{}");
        const messages = body.messages || [];
        const isAiderPing = messages.length === 1 && messages[0]?.content === "__aider_stub__";
        const toolResults = messages.filter((m) => m.role === "tool").length;
        if (!isAiderPing && toolResults === 0) {
          episodeIndex += 1;
        }
        // In mixed mode, pass on odd episodes and fail on even episodes (50% pass rate, non-degenerate CI).
        const shouldPass = !isAiderPing && (cfg.mode === "mixed" ? (episodeIndex % 2 === 1) : false);
        res.writeHead(200, { "Content-Type": "text/event-stream" });
        // Only a client that offered tools is told to call one. The peer stubs
        // offer none and answer no call, and an error in an unanswered call is
        // recorded as unknown, which keeps a cell out of the baseline.
        if (shouldPass && toolResults < 2 && body.tools?.length) {
          const toolCall =
            toolResults === 0
              ? { name: "devcouncil_read_file", arguments: JSON.stringify({ path: "searchlib.py" }) }
              : { name: "devcouncil_write_file", arguments: JSON.stringify({ path: "searchlib.py", content: fixedSearch }) };
          const toolChunk = {
            id: `chatcmpl-${reqCount}`,
            object: "chat.completion.chunk",
            model: cfg.model,
            choices: [{
              index: 0,
              delta: {
                role: "assistant",
                tool_calls: [{ index: 0, id: `call-${reqCount}`, type: "function", function: toolCall }],
              },
              finish_reason: null,
            }],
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

test("bench/capture_baselines.py handles status, sequential GPU capture, zero-pass/degenerate rejection, and hosted validation", async () => {
  const tmp = mkdtempSync(path.join(tmpdir(), "capture-baselines-test-"));
  const binPath = path.join(tmp, "manvibench");
  const aiderBin = path.join(tmp, "aider");
  try {
    // 1. --status reports 0/6 ready and --require-ready fails closed.
    const rStatus = spawnSync("python3", [CAPTURE_SCRIPT, "--status", "--json"], { encoding: "utf8" });
    assert.equal(rStatus.status, 0, rStatus.stderr);
    const statusDoc = JSON.parse(rStatus.stdout);
    assert.equal(statusDoc.total, 6);
    assert.equal(statusDoc.ready, 0);
    assert.equal(statusDoc.all_ready, false);

    const rReqReady = spawnSync("python3", [CAPTURE_SCRIPT, "--status", "--require-ready"], { encoding: "utf8" });
    assert.equal(rReqReady.status, 1, "--status --require-ready must exit 1 while baselines are pending");

    // 2. Hosted capture guardrails: approval phrase, secret presence, and episode cap.
    const rNoApprove = spawnSync(
      "python3",
      [CAPTURE_SCRIPT, "--provider", "anthropic"],
      { encoding: "utf8", env: { ...process.env, ANTHROPIC_API_KEY: "test-key" } },
    );
    assert.notEqual(rNoApprove.status, 0);
    assert.match(rNoApprove.stderr, /APPROVE-PAID-BENCH/);

    const envNoKey = { ...process.env };
    delete envNoKey.ANTHROPIC_API_KEY;
    const rNoKey = spawnSync(
      "python3",
      [CAPTURE_SCRIPT, "--provider", "anthropic", "--allow-paid-spend", "--owner-approval", "APPROVE-PAID-BENCH"],
      { encoding: "utf8", env: envNoKey },
    );
    assert.notEqual(rNoKey.status, 0);
    assert.match(rNoKey.stderr, /ANTHROPIC_API_KEY/);

    const rCapExceeded = spawnSync(
      "python3",
      [
        CAPTURE_SCRIPT,
        "--provider", "anthropic",
        "--allow-paid-spend",
        "--owner-approval", "APPROVE-PAID-BENCH",
        "--harnesses", "manvi,aider",
        "--repeat", "5",
        "--max-episodes", "50",
      ],
      { encoding: "utf8", env: { ...process.env, ANTHROPIC_API_KEY: "test-key" } },
    );
    assert.notEqual(rCapExceeded.status, 0);
    assert.match(rCapExceeded.stderr, /exceed cap/);

    // 3. Hosted baseline candidate validation (--validate): valid vs zero-pass vs degenerate/skipped-coverage.
    const validHostedPath = path.join(tmp, "hosted-valid.json");
    const validHosted = {
      cells: {
        "claude-sonnet-4-20250514|manvi": {
          n_repeats: 5, n: 20, n_usable: 20, n_starved: 0, n_unserved: 0,
          mean: 0.75, lo: 0.60, hi: 0.90,
        },
      },
      unserved_cells: {},
      degenerate_intervals: {},
      coverage: { skipped: false, nominal: 0.95, measured: 0.94 },
      provenance: {},
    };
    writeFileSync(validHostedPath, JSON.stringify(validHosted, null, 2));
    const rValOk = spawnSync(
      "python3",
      [CAPTURE_SCRIPT, "--validate", validHostedPath, "--provider", "anthropic"],
      { encoding: "utf8" },
    );
    assert.equal(rValOk.status, 0, rValOk.stderr);

    const zeroHostedPath = path.join(tmp, "hosted-zero.json");
    const zeroHosted = structuredClone(validHosted);
    zeroHosted.cells["claude-sonnet-4-20250514|manvi"].mean = 0.0;
    zeroHosted.cells["claude-sonnet-4-20250514|manvi"].lo = 0.0;
    zeroHosted.cells["claude-sonnet-4-20250514|manvi"].hi = 0.0;
    zeroHosted.coverage = { skipped: true, reason: "p=0.0" };
    writeFileSync(zeroHostedPath, JSON.stringify(zeroHosted, null, 2));
    const rValZero = spawnSync(
      "python3",
      [CAPTURE_SCRIPT, "--validate", zeroHostedPath, "--provider", "anthropic"],
      { encoding: "utf8" },
    );
    assert.equal(rValZero.status, 1, "zero-pass hosted candidate must be rejected");
    assert.match(rValZero.stderr, /unmeasurable_pass_rate_baseline/);
    assert.match(rValZero.stderr, /degenerate_interval/);
    assert.match(rValZero.stderr, /coverage_audit_skipped/);

    // 4. Sequential GPU capture across ollama, vllm, lm-studio against mock endpoints + zero-pass rejection.
    const build = spawnSync("go", ["build", "-o", binPath, "./cmd/manvibench"], {
      cwd: path.join(ROOT, "manvi"),
      encoding: "utf8",
      env: { ...process.env, CGO_ENABLED: "0" },
    });
    assert.equal(build.status, 0, `go build manvibench failed:\n${build.stdout}\n${build.stderr}`);

    const aiderCounter = path.join(tmp, "aider-counter.txt");
    const fixedSearchFile = path.join(tmp, "fixed-searchlib.py");
    writeFileSync(
      fixedSearchFile,
      [
        "def binary_search(nums, target):",
        "    lo, hi = 0, len(nums) - 1",
        "    while lo <= hi:",
        "        mid = (lo + hi) // 2",
        "        if nums[mid] == target:",
        "            return mid",
        "        if nums[mid] < target:",
        "            lo = mid + 1",
        "        else:",
        "            hi = mid - 1",
        "    return -1",
        "",
        "def search_range(nums, target):",
        "    lo, hi = 0, len(nums)",
        "    while lo < hi:",
        "        mid = (lo + hi) // 2",
        "        if nums[mid] < target:",
        "            lo = mid + 1",
        "        else:",
        "            hi = mid",
        "    first = lo",
        "    if first >= len(nums) or nums[first] != target:",
        "        return (-1, -1)",
        "    lo, hi = first, len(nums)",
        "    while lo < hi:",
        "        mid = (lo + hi) // 2",
        "        if nums[mid] <= target:",
        "            lo = mid + 1",
        "        else:",
        "            hi = mid",
        "    return (first, lo - 1)",
        "",
      ].join("\n"),
    );
    writeFileSync(
      aiderBin,
      [
        "#!/usr/bin/env bash",
        'if [[ "${1:-}" == "--version" ]]; then echo \'aider 0.86.1\'; exit 0; fi',
        'if [[ "${1:-}" == "--help" ]]; then echo \'usage: aider --yes-always --no-auto-commits --model MODEL --openai-api-base URL --message MSG\'; exit 0; fi',
        `python3 -c 'import os,urllib.request; u=os.environ.get("OPENAI_BASE_URL","").rstrip("/"); u and urllib.request.urlopen(urllib.request.Request(u+"/chat/completions", data=b"{\\"model\\":\\"mock\\",\\"stream\\":true,\\"messages\\":[{\\"role\\":\\"user\\",\\"content\\":\\"__aider_stub__\\"}]}", headers={"Content-Type":"application/json"})).read()'`,
        `count=0; [[ -f "${aiderCounter}" ]] && count=$(cat "${aiderCounter}"); count=$((count + 1)); echo "$count" > "${aiderCounter}"`,
        `if (( count % 2 == 0 )) && [[ -f searchlib.py ]]; then cp "${fixedSearchFile}" searchlib.py; fi`,
        "echo 'aider stub done'",
        "exit 0",
        "",
      ].join("\n"),
    );
    chmodSync(aiderBin, 0o755);

    const hasBwrap = spawnSync("which", ["bwrap"]).status === 0;
    const extraFlags = hasBwrap ? [] : ["--allow-uncontained"];
    // manvibench refuses a peer that applies no OS containment. The peers here are
    // this test's own stubs, so runs that name one use the test-only opt-out.
    const peerFlags = ["--allow-uncontained"];
    const env = {
      ...process.env,
      PATH: `${dcstoreDir()}${path.delimiter}${process.env.PATH}`,
      MANVIBENCH_AIDER_BIN: aiderBin,
      ...(hasBwrap ? {} : { MH_UNCONTAINED_SHELL: "1" }),
    };

    // 4a. Multi-model GPU residency violation is rejected in pre-flight.
    const vllmMulti = await startMixedMockLocalServer({
      runtime: "vllm", model: "mock-vllm", extraModel: "second-model", mode: "mixed",
    });
    try {
      const rMulti = await runAsync(
        "python3",
        [
          CAPTURE_SCRIPT,
          "--runtimes", "vllm",
          "--base-url", `vllm=${vllmMulti.baseURL}`,
          "--model-override", "vllm=mock-vllm",
          "--repeat", "2",
          "--tasks", "binsearch",
          "--manvibench-bin", binPath,
          "--allow-short-dry-run",
          ...extraFlags,
        ],
        { env },
      );
      assert.notEqual(rMulti.status, 0);
      assert.match(rMulti.stderr, /single-model GPU residency violated/);
    } finally {
      await vllmMulti.close();
    }

    // 4b. Zero-pass GPU capture is rejected even though manvibench exits 0.
    const vllmZero = await startMixedMockLocalServer({
      runtime: "vllm", model: "mock-vllm-zero", mode: "zero",
    });
    try {
      const rZero = await runAsync(
        "python3",
        [
          CAPTURE_SCRIPT,
          "--runtimes", "vllm",
          "--base-url", `vllm=${vllmZero.baseURL}`,
          "--model-override", "vllm=mock-vllm-zero",
          "--repeat", "2",
          "--harnesses", "manvi",
          "--tasks", "binsearch",
          "--max-steps", "2",
          "--timeout", "1m",
          "--manvibench-bin", binPath,
          "--artifact-dir", path.join(tmp, "art-zero"),
          "--allow-short-dry-run",
          ...extraFlags,
        ],
        { env },
      );
      assert.notEqual(rZero.status, 0, "zero-pass candidate must be rejected by capture_baselines.py");
      assert.match(rZero.stderr, /unmeasurable_pass_rate_baseline/);
    } finally {
      await vllmZero.close();
    }

    // 4c. Sequential capture across ollama, vllm, and lm-studio with mixed pass/fail produces valid PR bundle.
    const ollamaSrv = await startMixedMockLocalServer({ runtime: "ollama", model: "mock-ollama", mode: "mixed" });
    const vllmSrv = await startMixedMockLocalServer({ runtime: "vllm", model: "mock-vllm", mode: "mixed" });
    const lmsSrv = await startMixedMockLocalServer({ runtime: "lm-studio", model: "mock-lms", mode: "mixed" });
    try {
      const outDir = path.join(tmp, "bundle");
      const rSeq = await runAsync(
        "python3",
        [
          CAPTURE_SCRIPT,
          "--runtimes", "ollama,vllm,lm-studio",
          "--base-url", `ollama=${ollamaSrv.baseURL}`,
          "--base-url", `vllm=${vllmSrv.baseURL}`,
          "--base-url", `lm-studio=${lmsSrv.baseURL}`,
          "--model-override", "ollama=mock-ollama",
          "--model-override", "vllm=mock-vllm",
          "--model-override", "lm-studio=mock-lms",
          "--local-server-version", "lm-studio=0.3.14",
          "--repeat", "2",
          "--harnesses", "manvi,aider",
          "--tasks", "binsearch",
          "--max-steps", "4",
          "--timeout", "1m",
          "--manvibench-bin", binPath,
          "--artifact-dir", path.join(tmp, "art-seq"),
          "--output-dir", outDir,
          "--allow-short-dry-run",
          "--json",
          ...peerFlags,
        ],
        { env },
      );
      assert.equal(rSeq.status, 0, `sequential GPU capture failed:\n${rSeq.stdout}\n${rSeq.stderr}`);
      const seqDoc = JSON.parse(rSeq.stdout);
      assert.deepEqual(seqDoc.captured.map((c) => c.runtime), ["ollama", "vllm", "lm-studio"]);
      const bundleManifest = JSON.parse(readFileSync(path.join(outDir, "gpu-live/manifest.json"), "utf8"));
      for (const rt of ["ollama", "vllm", "lm-studio"]) {
        assert.equal(bundleManifest.runtimes[rt].status, "measured");
        assert.ok(existsSync(path.join(outDir, "gpu-live", `${rt}.json`)));
      }
    } finally {
      await ollamaSrv.close();
      await vllmSrv.close();
      await lmsSrv.close();
    }
  } finally {
    rmSync(tmp, { recursive: true, force: true });
  }
});

// ---------------------------------------------------------------- 5. Consolidated live gating & release-bench-gate.sh

test("bench-live.yml is retired, no workflow schedules paid runs or collides on the GPU cron, and bench-gpu.yml exposes governed workflow_call", () => {
  const workflowsDir = path.join(ROOT, ".github/workflows");
  assert.equal(
    existsSync(path.join(workflowsDir, "bench-live.yml")),
    false,
    ".github/workflows/bench-live.yml must be retired",
  );

  // Across all workflows, only bench-gpu.yml may schedule [self-hosted, linux, gpu] runs,
  // and no workflow may run paid hosted providers on a schedule without explicit approval.
  const workflowFiles = readdirSync(workflowsDir).filter((f) => f.endsWith(".yml") || f.endsWith(".yaml"));
  const gpuScheduledWorkflows = [];
  for (const wf of workflowFiles) {
    const raw = readFileSync(path.join(workflowsDir, wf), "utf8");
    const stripped = raw.split("\n").filter((l) => !/^\s*#/.test(l)).join("\n");
    const hasSchedule = /^\s+schedule:/m.test(stripped);
    const usesGpuRunner = /runs-on:\s*\[[^\]]*self-hosted[^\]]*gpu[^\]]*\]/.test(stripped);
    if (hasSchedule && usesGpuRunner) {
      gpuScheduledWorkflows.push(wf);
    }
    if (hasSchedule && /--provider\s+"?\$(?:HOSTED_PROVIDER|PAID_PROVIDER)|--provider\s+(?:anthropic|gemini|xai)/.test(stripped)) {
      // Any scheduled workflow that also contains a hosted provider job must gate that job
      // off schedule (i.e. never run paid hosted arms on schedule).
      assert.doesNotMatch(
        stripped,
        /if:\s*[^\n]*github\.event_name\s*==\s*'schedule'[^\n]*paid/i,
        `${wf} must not run paid hosted arms on schedule`,
      );
      if (wf !== "bench-gpu.yml" && wf !== "bench-nightly.yml") {
        assert.fail(`${wf} schedules a hosted provider run without governance`);
      }
    }
  }
  assert.deepEqual(
    gpuScheduledWorkflows,
    ["bench-gpu.yml"],
    "only .github/workflows/bench-gpu.yml may schedule [self-hosted, linux, gpu] runs",
  );

  // bench-gpu.yml exposes workflow_call while preserving strict paid-spend approval gates.
  const onBlock = WORKFLOW.slice(WORKFLOW.indexOf("\non:\n"), WORKFLOW.indexOf("\nconcurrency:\n"));
  assert.match(onBlock, /^\s+workflow_call:/m, "bench-gpu.yml must expose a workflow_call trigger");

  const paidIdx = WORKFLOW.indexOf("\n  paid-comparison:\n");
  assert.ok(paidIdx > 0, "paid-comparison job must exist");
  const paidJob = WORKFLOW.slice(paidIdx);
  // In a called workflow github.event_name is the caller's event, so a job that
  // waits for 'workflow_call' never runs and the gate that called it passes empty.
  const live = WORKFLOW.split("\n").filter((l) => !/^\s*#/.test(l)).join("\n");
  assert.doesNotMatch(live, /github\.event_name\s*==\s*'workflow_call'/);
  const callBlock = onBlock.slice(onBlock.indexOf("  workflow_call:"), onBlock.indexOf("  workflow_dispatch:"));
  assert.match(callBlock, /called:[\s\S]*?type: boolean\s+default: true/);
  assert.doesNotMatch(onBlock.slice(onBlock.indexOf("  workflow_dispatch:")), /called:/);
  const localJob = WORKFLOW.slice(WORKFLOW.indexOf("\n  gpu-local-matrix:\n"), paidIdx);
  for (const job of [localJob, paidJob]) {
    assert.match(job, /inputs\.called == true && !startsWith\(github\.event_name, 'pull_request'\)/);
  }
  assert.match(
    paidJob,
    /if:[^\n]*inputs\.enable_paid_arms == true[^\n]*inputs\.owner_approval == 'APPROVE-PAID-BENCH'/,
    "paid-comparison job if: must require enable_paid_arms == true and owner_approval == 'APPROVE-PAID-BENCH'",
  );
  assert.match(paidJob, /environment:\s*gpu-bench-paid-approval/);
});

test("fabricated baselines under bench/ci/live-baselines/ are removed and docs point to bench-gpu.yml without false release.yml claims", () => {
  const liveBaselinesDir = path.join(ROOT, "bench/ci/live-baselines");
  assert.equal(
    existsSync(path.join(liveBaselinesDir, "local-ollama.json")),
    false,
    "fabricated bench/ci/live-baselines/local-ollama.json must be removed",
  );
  assert.equal(
    existsSync(path.join(liveBaselinesDir, "hosted-anthropic.json")),
    false,
    "fabricated bench/ci/live-baselines/hosted-anthropic.json must be removed",
  );
  if (existsSync(liveBaselinesDir)) {
    const jsonFiles = readdirSync(liveBaselinesDir).filter((f) => f.endsWith(".json"));
    assert.deepEqual(jsonFiles, [], "no fabricated JSON baselines may remain in bench/ci/live-baselines/");
  }

  const gpuRunnerDoc = readFileSync(path.join(ROOT, "docs/SELF_HOSTED_GPU_RUNNER.md"), "utf8");
  assert.match(gpuRunnerDoc, /\.github\/workflows\/bench-gpu\.yml/);
  assert.match(gpuRunnerDoc, /bench\/baselines\/gpu-live\//);
  assert.match(gpuRunnerDoc, /bench\/baselines\/hosted-live\//);
  assert.doesNotMatch(
    gpuRunnerDoc,
    /workflow_call\s*\(from\s+`\.github\/workflows\/release\.yml`\)|release\.yml.*bench-live\.yml/i,
    "docs/SELF_HOSTED_GPU_RUNNER.md must not falsely claim release.yml invokes bench-live.yml",
  );

  const liveReadmePath = path.join(liveBaselinesDir, "README.md");
  if (existsSync(liveReadmePath)) {
    const liveReadme = readFileSync(liveReadmePath, "utf8");
    assert.match(liveReadme, /\.github\/workflows\/bench-gpu\.yml/);
    assert.match(liveReadme, /bench\/baselines\/gpu-live\//);
    assert.match(liveReadme, /bench\/baselines\/hosted-live\//);
    assert.doesNotMatch(liveReadme, /--strict-gate/);
    assert.doesNotMatch(
      liveReadme,
      /used by `\.github\/workflows\/bench-live\.yml` and `\.github\/workflows\/release\.yml`/,
      "bench/ci/live-baselines/README.md must not falsely claim release.yml uses bench-live.yml",
    );
  }
});

test("scripts/release-bench-gate.sh invokes compare.py with --gate-profile stochastic, blocks regressions, and restricts break-glass to unserved_episodes", () => {
  const gateScript = path.join(HERE, "release-bench-gate.sh");
  const compareScript = path.join(ROOT, "bench/compare.py");
  const tmp = mkdtempSync(path.join(tmpdir(), "release-bench-gate-test-"));

  const writeSummaryDir = (resultsDir, tag, opts = {}) => {
    const cellDir = path.join(resultsDir, `test-model__manvi__${tag}`);
    const tasks = ["binsearch", "classfix", "cryptic", "globmatch", "intervals", "multifile"];
    const repeats = 3;
    const rows = [];
    for (let rep = 0; rep < repeats; rep += 1) {
      for (let ti = 0; ti < tasks.length; ti += 1) {
        // Non-degenerate baseline: per-repeat pass rates vary (5/6, 4/6, 3/6 -> mean 66.7%, lo < hi).
        const defaultPass = ti < 5 - rep;
        const passed = opts.forcePass !== undefined ? opts.forcePass(ti, rep) : defaultPass;
        const isUnserved = opts.isUnserved ? opts.isUnserved(ti, rep) : false;
        rows.push({
          task: tasks[ti],
          rep,
          seed: rep,
          passed: isUnserved ? false : passed,
          outcome: isUnserved ? "unserved" : (passed ? "pass" : "fail"),
          stop_reason: isUnserved ? "error:AccountRefused: provider outage" : "stop",
          unserved: isUnserved,
          unserved_reason: isUnserved ? "provider_http_503" : "",
          starved: false,
          wall_s: opts.wallS ?? 12.0 + rep * 0.5,
          prompt_tokens: opts.promptTokens ?? 1000 + rep * 10,
          output_tokens: opts.outputTokens ?? 200 + rep * 5,
          tool_calls: 4,
          tool_errors: opts.toolErrors ?? 0,
          infra_errors: isUnserved ? 1 : 0,
          tool_call_telemetry: {
            malformed_calls: 0,
            fallback_parses: 0,
            arguments_repaired: 0,
            duplicate_ids_refused: 0,
            reasoning_reclassified: 0,
            prefill_disproved: 0,
            unknown_kinds: 0,
            unknown_tool_errors: 0,
            disabled_tool_errors: 0,
            invalid_arg_errors: 0,
            execution_errors: 0,
            panicked: 0,
            malformed_exhausted: false,
            malformed_exhausted_reason: "",
            tool_surface_narrowed: false,
            fallback_formats: {},
            malformed_reasons: {},
          },
        });
      }
    }
    const n = rows.length;
    const passedCount = rows.filter((r) => r.passed).length;
    const summary = {
      model: "test-model",
      config: { name: "manvi" },
      n,
      passed: passedCount,
      pass_rate: Math.round((1000 * passedCount) / n) / 10,
      wall_s: rows.reduce((a, r) => a + r.wall_s, 0),
      prompt_tokens: rows.reduce((a, r) => a + r.prompt_tokens, 0),
      output_tokens: rows.reduce((a, r) => a + r.output_tokens, 0),
      tool_calls: rows.reduce((a, r) => a + r.tool_calls, 0),
      tool_errors: rows.reduce((a, r) => a + r.tool_errors, 0),
      infra_errors: rows.reduce((a, r) => a + r.infra_errors, 0),
      tool_error_rate_per_episode: rows.reduce((a, r) => a + r.tool_errors, 0) / n,
      tool_error_rate_per_call: 0.0,
      tool_call_telemetry: rows[0].tool_call_telemetry,
      malformed_rate_per_call: 0.0,
      fallback_rate_per_call: 0.0,
      repair_rate_per_call: 0.0,
      seed_base: 0,
      repeat: repeats,
      rep_offset: 0,
      reps: [0, repeats - 1],
      protocol: {
        runner: "manvibench",
        harness: "manvi",
        local_runtime: "ollama",
        local_server_version: "0.6.5",
        containment: true,
        share_gpu: false,
        schedule_mode: "rotate",
      },
      rows,
    };
    spawnSync("mkdir", ["-p", cellDir]);
    writeFileSync(path.join(cellDir, "summary.json"), JSON.stringify(summary, null, 2));
  };

  try {
    // Build a valid temporary baseline using compare.py.
    const baseResults = path.join(tmp, "res-base");
    writeSummaryDir(baseResults, "base-tag");
    const baselinePath = path.join(tmp, "baseline.json");
    const rBase = spawnSync(
      "python3",
      [compareScript, "--tag", "base-tag", "--no-coverage-audit", "--json-out", baselinePath],
      { encoding: "utf8", env: { ...process.env, MH_RESULTS: baseResults } },
    );
    assert.equal(rBase.status, 0, `failed to generate temporary baseline:\n${rBase.stdout}\n${rBase.stderr}`);

    // 1. Passing run exits 0 with stochastic gate profile.
    const passOut = path.join(tmp, "gate-pass.json");
    const rPass = spawnSync("bash", [gateScript], {
      encoding: "utf8",
      env: {
        ...process.env,
        RESULTS_DIR: baseResults,
        BENCH_TAG: "base-tag",
        BASELINE_PATH: baselinePath,
        GATE_JSON_OUT: passOut,
        REQUIRE_SEEDED: "1",
      },
    });
    assert.equal(rPass.status, 0, `expected exit 0 on passing gate, got ${rPass.status}:\n${rPass.stdout}\n${rPass.stderr}`);
    const passDoc = JSON.parse(readFileSync(passOut, "utf8"));
    assert.equal(passDoc.regression_gate.passed, true);
    assert.equal(passDoc.regression_gate.gate_profile, "stochastic");

    // 2. Pass-rate regression exits 1 (not exit 2 from invalid CLI flag).
    const regResults = path.join(tmp, "res-regress");
    writeSummaryDir(regResults, "reg-tag", { forcePass: (ti, rep) => ti === 0 && rep === 0 });
    const regOut = path.join(tmp, "gate-reg.json");
    const rReg = spawnSync("bash", [gateScript], {
      encoding: "utf8",
      env: {
        ...process.env,
        RESULTS_DIR: regResults,
        BENCH_TAG: "reg-tag",
        BASELINE_PATH: baselinePath,
        GATE_JSON_OUT: regOut,
      },
    });
    assert.equal(rReg.status, 1, `expected exit 1 on pass-rate regression, got ${rReg.status}:\n${rReg.stderr}`);
    const regDoc = JSON.parse(readFileSync(regOut, "utf8"));
    assert.equal(regDoc.regression_gate.passed, false);
    assert.ok(regDoc.regression_gate.failure_reasons.includes("regression"), JSON.stringify(regDoc.regression_gate));

    // 3. Metric regression (prompt_tokens doubled) exits 1.
    const metricResults = path.join(tmp, "res-metric");
    writeSummaryDir(metricResults, "metric-tag", { promptTokens: 2500 });
    const metricOut = path.join(tmp, "gate-metric.json");
    const rMetric = spawnSync("bash", [gateScript], {
      encoding: "utf8",
      env: {
        ...process.env,
        RESULTS_DIR: metricResults,
        BENCH_TAG: "metric-tag",
        BASELINE_PATH: baselinePath,
        GATE_JSON_OUT: metricOut,
      },
    });
    assert.equal(rMetric.status, 1, `expected exit 1 on prompt_tokens regression, got ${rMetric.status}:\n${rMetric.stderr}`);
    const metricDoc = JSON.parse(readFileSync(metricOut, "utf8"));
    assert.equal(metricDoc.regression_gate.passed, false);

    // 4. Break-glass override MUST be rejected when a regression occurs.
    const rBreakReg = spawnSync("bash", [gateScript], {
      encoding: "utf8",
      env: {
        ...process.env,
        RESULTS_DIR: regResults,
        BENCH_TAG: "reg-tag",
        BASELINE_PATH: baselinePath,
        GATE_JSON_OUT: path.join(tmp, "gate-break-reg.json"),
        BREAK_GLASS_UNSERVED_OVERRIDE: "true",
        BREAK_GLASS_REASON: "attempting to waive a real regression",
      },
    });
    assert.equal(rBreakReg.status, 1, "break-glass override must refuse to waive a regression");
    assert.match(rBreakReg.stderr, /break-glass override refused/);

    // 5. Break-glass override works ONLY when failure_reasons is strictly ["unserved_episodes"]
    //    and a non-empty BREAK_GLASS_REASON is provided.
    const unservedResults = path.join(tmp, "res-unserved");
    // Mark one already-failing episode (ti=5, rep=0 -> defaultPass=false) as unserved
    // so served pass rate does not regress.
    writeSummaryDir(unservedResults, "unserved-tag", { isUnserved: (ti, rep) => ti === 5 && rep === 0 });
    const unservedOut = path.join(tmp, "gate-unserved.json");
    const rUnservedBlocked = spawnSync("bash", [gateScript], {
      encoding: "utf8",
      env: {
        ...process.env,
        RESULTS_DIR: unservedResults,
        BENCH_TAG: "unserved-tag",
        BASELINE_PATH: baselinePath,
        GATE_JSON_OUT: unservedOut,
      },
    });
    assert.equal(rUnservedBlocked.status, 1, "unserved episodes must fail closed without break-glass override");

    const rUnservedNoReason = spawnSync("bash", [gateScript], {
      encoding: "utf8",
      env: {
        ...process.env,
        RESULTS_DIR: unservedResults,
        BENCH_TAG: "unserved-tag",
        BASELINE_PATH: baselinePath,
        GATE_JSON_OUT: path.join(tmp, "gate-unserved-noreason.json"),
        BREAK_GLASS_UNSERVED_OVERRIDE: "true",
        BREAK_GLASS_REASON: "   ",
      },
    });
    assert.equal(rUnservedNoReason.status, 1, "break-glass override must require a non-empty reason");

    const auditOut = path.join(tmp, "break-glass-audit.json");
    const rUnservedWaived = spawnSync("bash", [gateScript], {
      encoding: "utf8",
      env: {
        ...process.env,
        RESULTS_DIR: unservedResults,
        BENCH_TAG: "unserved-tag",
        BASELINE_PATH: baselinePath,
        GATE_JSON_OUT: path.join(tmp, "gate-unserved-waived.json"),
        BREAK_GLASS_UNSERVED_OVERRIDE: "true",
        BREAK_GLASS_REASON: "Provider 503 outage verified on status page",
        BREAK_GLASS_AUDIT_OUT: auditOut,
      },
    });
    assert.equal(rUnservedWaived.status, 0, `expected exit 0 for valid unserved-only break-glass:\n${rUnservedWaived.stderr}`);
    assert.ok(existsSync(auditOut), "break-glass audit JSON must be written");
    const auditDoc = JSON.parse(readFileSync(auditOut, "utf8"));
    assert.equal(auditDoc.override, "break_glass_unserved_episodes");
    assert.equal(auditDoc.reason, "Provider 503 outage verified on status page");
  } finally {
    rmSync(tmp, { recursive: true, force: true });
  }
});

// workflow_call inputs have no `choice` type, so a caller can pass any string.
test("the local GPU job refuses a runtime it does not have instead of skipping every leg", () => {
  const job = WORKFLOW.slice(WORKFLOW.indexOf("\n  gpu-local-matrix:\n"), WORKFLOW.indexOf("\n  paid-comparison:\n"));
  const legs = [...job.matchAll(/^ {10}- runtime: (\S+)$/gm)].map((m) => m[1]);
  assert.equal(legs.length, 3);
  const block = /id: select\n[\s\S]*?\n {8}run: \|\n((?: {10}.*\n)+)/.exec(job);
  assert.ok(block, "the runtime selection step has no script");
  const script = block[1].replace(/^ {10}/gm, "");
  const tmp = mkdtempSync(path.join(tmpdir(), "bench-gpu-select-"));
  try {
    const select = (runtime, leg, event = "workflow_call") => {
      const output = path.join(tmp, "output");
      writeFileSync(output, "");
      const r = spawnSync("bash", ["-e", "-c", script], {
        encoding: "utf8",
        // An empty HOME: bash run from node reads ~/.bashrc, and without HOME it finds the account's own.
        env: { PATH: process.env.PATH, HOME: tmp, GITHUB_OUTPUT: output, EVENT_NAME: event, INPUT_RUNTIME: runtime, MATRIX_RUNTIME: leg },
      });
      return { status: r.status, err: r.stderr, output: readFileSync(output, "utf8").trim() };
    };
    for (const leg of legs) {
      for (const runtime of ["lmstudio", "Ollama", "ollama,vllm", " ollama", "*"]) {
        const r = select(runtime, leg);
        assert.notEqual(r.status, 0, `${JSON.stringify(runtime)} on ${leg}: ${r.output}`);
        assert.match(r.err, /Unknown runtime/);
      }
      assert.deepEqual(select("all", leg), { status: 0, err: "", output: "run=true" });
      assert.deepEqual(select("all", leg, "schedule"), { status: 0, err: "", output: "run=true" });
      // Each name in the matrix is accepted, and starts its own leg only.
      for (const runtime of legs) {
        assert.deepEqual(select(runtime, leg), { status: 0, err: "", output: `run=${runtime === leg}` });
      }
    }
  } finally {
    rmSync(tmp, { recursive: true, force: true });
  }
});

test("bench-gpu.yml gates scheduled GPU runs behind BENCH_GPU_SCHEDULE_ENABLED and cancels stale scheduled runs", () => {
  const concurrencyBlock = WORKFLOW.slice(
    WORKFLOW.indexOf("\nconcurrency:\n"),
    WORKFLOW.indexOf("\npermissions:\n"),
  );
  assert.match(
    concurrencyBlock,
    /cancel-in-progress:\s*\$\{\{\s*github\.event_name == 'schedule'\s*\}\}/,
    "scheduled GPU runs must set cancel-in-progress: true so stalled runs do not stack pending nightly runs",
  );

  const paidIdx = WORKFLOW.indexOf("\n  paid-comparison:\n");
  const localJob = WORKFLOW.slice(WORKFLOW.indexOf("\n  gpu-local-matrix:\n"), paidIdx);
  const ifBlock = localJob.slice(localJob.indexOf("    if:"), localJob.indexOf("    runs-on:"));
  assert.match(
    ifBlock,
    /github\.event_name == 'schedule'[^\n]*vars\.BENCH_GPU_SCHEDULE_ENABLED == 'true'/,
    "scheduled execution of gpu-local-matrix must require vars.BENCH_GPU_SCHEDULE_ENABLED == 'true'",
  );
  // On-demand workflow_dispatch and workflow_call must remain runnable without BENCH_GPU_SCHEDULE_ENABLED.
  assert.match(
    ifBlock,
    /\(inputs\.called != true && github\.event_name == 'workflow_dispatch' && inputs\.enable_paid_arms != true\)/,
  );
  assert.match(
    ifBlock,
    /\(inputs\.called == true && !startsWith\(github\.event_name, 'pull_request'\) && inputs\.enable_paid_arms != true\)/,
  );

  const gpuRunnerDoc = readFileSync(path.join(ROOT, "docs/SELF_HOSTED_GPU_RUNNER.md"), "utf8");
  assert.match(
    gpuRunnerDoc,
    /BENCH_GPU_SCHEDULE_ENABLED/,
    "docs/SELF_HOSTED_GPU_RUNNER.md must document the BENCH_GPU_SCHEDULE_ENABLED opt-in variable",
  );
});

