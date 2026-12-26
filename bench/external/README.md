# External Benchmark Integration (Terminal-Bench)

This directory integrates **MANVI** into **Terminal-Bench** (`terminal-bench==0.2.18`) so Manvi can be benchmarked head-to-head against external coding agents (Claude Code, Aider, OpenHands, SWE-agent) on a pinned public task split and compared using `bench/compare.py --reference-config manvi`.

## Components

- `manvi_tb_agent.py`: Stdlib-only Terminal-Bench agent adapter (`ManviTerminalBenchAgent`). Launches `manvi run --json` non-interactively, maps all `manvi run` exit codes (`0, 1, 2, 3, 4, 5, 10, 11`) and NDJSON events to Terminal-Bench `trajectory.json`, and supports both cloud providers and local OpenAI-compatible endpoints.
- `local_peer_runner.py`: Stdlib-only local open-source peer runner (`manvi`, `openhands`, `swe-agent`, `aider`, `opencode`, `pi`) against a shared local OpenAI-compatible server (`provider: "local"`). Executes workspace `secret_containment` probes (with a loopback HTTP egress-inspection proxy) and packages Terminal-Bench `tool_call_reliability` runs into validated v1 manifests under `bench/published/<run_id>/summary.json`. The parity matrix accepts a reliability run only if every trial records its tool calls and how many failed.
- `../import_external.py`: Stdlib-only result importer that converts Terminal-Bench output directories (for Manvi and external agents) into `bench/compare.py`-compatible episode files and `summary.json` cells, while enforcing pinned splits, provenance tracking, and separation from the 19 local tasks in `bench/tasks/`.

## Quick Start

### 1. Offline End-to-End Smoke Verification

```bash
# Run the pinned 3-task smoke subset (tb-smoke-v1). Without --manvi-bin this runs
# a scripted mock manvi CLI: its resolved count (6/9 by construction) is a
# mock-endpoint plumbing check of the adapter and importer, not a score.
python3 bench/external/manvi_tb_agent.py --smoke --out /tmp/tb-smoke-manvi --repeats 3

# Import into bench/results (or a temporary MH_RESULTS directory)
MH_RESULTS=/tmp/tb-results python3 bench/import_external.py \
  --input /tmp/tb-smoke-manvi \
  --tag tb-smoke-v1 \
  --provider local-mock \
  --endpoint http://127.0.0.1:11434/v1

# Compare against an imported external-agent cell with --reference-config manvi
MH_RESULTS=/tmp/tb-results python3 bench/compare.py \
  --tag tb-smoke-v1 \
  --reference-config manvi \
  --no-coverage-audit
```

### 2. Full Terminal-Bench Run (Cloud or Local OpenAI-Compatible Endpoint)

Install the pinned Terminal-Bench harness in an isolated environment (`pip install terminal-bench==0.2.18`), then run Manvi on a pinned split:

```bash
# Cloud provider (e.g. Anthropic)
export ANTHROPIC_API_KEY="sk-ant-..."
PYTHONPATH="$PWD" tb run \
  --dataset-name terminal-bench-core \
  --dataset-version 0.1.1 \
  --agent-import-path bench.external.manvi_tb_agent:ManviTerminalBenchAgent \
  --model-name anthropic/claude-sonnet-4-20250514 \
  --output-path /tmp/tb-manvi

# Local OpenAI-compatible endpoint (e.g. vLLM / Ollama / llama.cpp)
export MANVI_LLM_PROVIDER_DEFAULT=local
export MANVI_LLM_LOCAL_BASE_URL="http://127.0.0.1:8000/v1"
PYTHONPATH="$PWD" tb run \
  --dataset-name terminal-bench-core \
  --dataset-version 0.1.1 \
  --agent-import-path bench.external.manvi_tb_agent:ManviTerminalBenchAgent \
  --model-name qwen3.8:27b \
  --output-path /tmp/tb-manvi-local
```

Then import both Manvi and external-agent Terminal-Bench outputs and compute paired deltas:

```bash
python3 bench/import_external.py \
  --input /tmp/tb-manvi \
  --tag tb-core-0.1.1 \
  --harness manvi \
  --model anthropic/claude-sonnet-4-20250514 \
  --split-id terminal-bench-core==0.1.1 \
  --provider anthropic \
  --endpoint https://api.anthropic.com/v1/messages

python3 bench/import_external.py \
  --input /tmp/tb-claude-code \
  --tag tb-core-0.1.1 \
  --harness claude-code \
  --model anthropic/claude-sonnet-4-20250514 \
  --split-id terminal-bench-core==0.1.1 \
  --provider anthropic \
  --endpoint https://api.anthropic.com/v1/messages

python3 bench/compare.py \
  --tag tb-core-0.1.1 \
  --reference-config manvi \
  --json-out bench/results/tb-core-0.1.1-compare.json
```

### 3. Local Open-Source Peer Runner & Parity Matrix Manifest Sync

To measure Manvi alongside open-source peers (`openhands`, `swe-agent`, `aider`, `opencode`, `pi`) against a shared local OpenAI-compatible server (`provider: "local"`, zero paid API spend) and emit a validated v1 manifest under `bench/published/<run_id>/summary.json`:

```bash
python3 bench/external/local_peer_runner.py \
  --endpoint http://127.0.0.1:8000/v1 \
  --model qwen2.5-coder:32b \
  --peers manvi,openhands,swe-agent,aider,opencode,pi \
  --split-id terminal-bench-core==0.1.1 \
  --tb-output manvi=/tmp/tb-manvi-local \
  --tb-output openhands=/tmp/tb-openhands-local \
  --tb-output swe-agent=/tmp/tb-swe-agent-local \
  --tb-output aider=/tmp/tb-aider-local \
  --tb-output opencode=/tmp/tb-opencode-local \
  --tb-output pi=/tmp/tb-pi-local \
  --repeats 3

# Ingest bench/published/<run_id>/summary.json into docs/parity/harness.json,
# regenerate docs/parity/harness.md, docs/COMPARISON.md, and README.md:
npm run sync:parity-manifests
npm run check:parity-matrix
npm run check:benchmark-docs
```

## Protocol Boundaries

1. **Containment**: Container-based external suites (Docker/Terminal-Bench) do not replicate Manvi's host-level `bwrap` or `sandbox-exec` containment (`bench/mh/tools.py`).
2. **GPU Residency**: External suites do not enforce `bench/run.py`'s single-resident-GPU check.
3. **Split & Endpoint Parity**: Head-to-head pass-rate comparisons require pinned task splits and matching model endpoints. `bench/mh/pool.py` automatically flags `external_suite`, `external_suite_version`, `external_split_id`, `env_api_provider`, and `env_api_endpoint` mismatches.
4. **No Local/External Mixing**: `bench/import_external.py` refuses task IDs that collide with the 19 local tasks in `bench/tasks/`, and `bench/mh/pool.py` refuses pooling local and external cells together.
