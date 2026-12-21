# Offline Lappi RSI runner

Run after CPT, SFT and hunk training finish successfully. This is not a GPU-idleness monitor or a deployment hook. It requires Python 3.10+, PyTorch with CUDA or ROCm BF16 support, Qwen3-compatible Transformers, and PEFT. Use a completed **causal LM LoRA** adapter and its matching local base/tokenizer. Do not use a classifier-only hunk adapter. Verify compatibility and memory on a small disposable split first. The local runner does not know the remote training project's schemas.

Prepare four nonempty UTF-8 JSONL files under `$DATA`:

- `original.jsonl`, `hard.jsonl`: trusted replay examples, e.g. `{"task_id":"repo-pr-1","prompt":"formatted prompt","answer":"target completion"}`. Supply at least five original and two hard examples.
- `mine.jsonl`, `dev.jsonl`: `task_id` and `prompt` for correction mining and paired development evaluation respectively. At least three distinct greedy failures must have verified corrections for a training round. Use a representative, sufficiently large dev set.

Use fully formatted prompts (including any chat template), answer text without terminal EOS, each at most 4096 tokens. Ensure model context supports the combined length plus EOS. The runner rejects overlapping IDs or trimmed prompts. Also split related PRs, near duplicates and earlier training data upstream. Keep a separate final test set **outside** this directory; dev is reused for selection.

`$VERIFIER` must be a trusted executable. It receives one JSON object on stdin, e.g. `{"task_id":"repo-pr-42","answer":"generated text"}` and must emit exactly JSON `true` or `false` with exit 0 after independent deterministic checks. Resolve fixtures by task ID, not by model output. Never run generated code on the training host: use isolated disposable sandboxes with resource limits and no network or credentials for functional tests. Unknown IDs, infrastructure failures and unavailable tests must exit nonzero, not return false. Malformed output, nonzero exit or a 60-second timeout aborts the run. No verifier is bundled because the task oracle is dataset-specific.

From this checkout, set paths to your artifacts and a **new** output directory outside the incumbent, then run:

```sh
python3 scripts/lappi_rsi.py --base "$BASE" --incumbent "$ADAPTER" \
  --data "$DATA" --verifier "$VERIFIER" --out "$NEW_RUN"
```

Each round samples four corrections per greedy failure, retains at most one verified fix per task, and mixes original/fixes/hard at 5:3:2 without replacement. It trains one answer-only epoch (AdamW, 5e-6 peak LR, 5% warmup, gradient norm limit 1), then reloads the saved adapter. A candidate can become the next round's parent with at least +1 percentage point and a one-sided paired exact p-value at most 0.05/3. This is a selection heuristic, not proof of generalization. Stop after three rounds, two consecutive rejections or insufficient examples.

Inspect `baseline.json`, `report-N.json` and `review.json`. Missing review means incomplete; null candidate means keep incumbent. Review regressions and run a fresh independent final test before any deployment. No production pointer is changed. Protect output as training data.

CPU orchestration tests: `python3 -B -m unittest discover -s scripts -p test_lappi_rsi.py`.
