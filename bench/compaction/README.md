# `bench/compaction/` — Multi-turn Local Compaction & KV Cache Benchmark

Drives the compiled `manvi run --json` binary directly against local OpenAI-compatible inference servers (Ollama, vLLM, LM Studio) on multi-turn coding tasks whose tool outputs intentionally exceed `Budget.Threshold()` and trigger `context/tool_result_compacted` diagnostic events.

## Quickstart

```bash
# 1. Validate the suite, compaction triggering, and regression gate offline (no GPU or API keys)
python3 bench/compaction/selftest.py

# 2. Run fast unit tests for metrics, comparison, and gate logic
python3 bench/compaction/test_compaction_bench.py

# 3. Run against a live local server (Ollama, vLLM, or LM Studio)
python3 bench/compaction/run.py \
  --server ollama \
  --model qwen3.8:27b \
  --context-window 14336 \
  --repeat 5 \
  --seed 0 \
  --out bench/results/compaction-ollama.json

# 4. Compare multiple server backends aligned by (server, model, seed)
python3 bench/compaction/compare.py \
  bench/results/compaction-ollama.json \
  bench/results/compaction-vllm.json \
  bench/results/compaction-lmstudio.json

# 5. Run the regression gate against a pinned baseline (exits non-zero on regression)
python3 bench/compaction/gate.py \
  --baseline bench/results/compaction-baseline.json \
  --candidate bench/results/compaction-candidate.json
```

## Notes

- Every task × repeat runs in an isolated temporary workspace and isolated `MANVI_STATE_DIR` / `MANVI_USER_CONFIG` with cloud API keys stripped.
- Missing server timing or cache fields are recorded as `null` (`UNREPORTED` in tables), never coerced to `0`.
- Bootstrap confidence intervals and paired-delta statistics reuse `bench/mh/stats.py`.
