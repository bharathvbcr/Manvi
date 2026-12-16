# Research Study: CRANE-Style Constrained Local Tool Decoding (`MANVI_EXP_LOCAL_CONSTRAINED_TOOLS=1`)

## 1. Context and Hypothesis

Manvi's baseline local-model tool pipeline relies on post-hoc recovery after decode completes:

- **Wire text recovery**: `manvi/llm/openaicompat/recover.go` (`RecoverFromText`) extracts `hermes-json`, `qwen-xml`, and `fenced-json` tool calls from assistant text after separating `<think>...</think>` reasoning spans.
- **JSON repair**: `manvi/llm/openaicompat/jsonrepair.go` (`sanitizeJSONArgumentsReport`, `sanitizeJSONArgumentsWithUnwrap`) repairs common malformed JSON literals, fenced payloads, and double-encoded JSON strings.
- **Retry ladder**: `manvi/agent/malformed.go` (`malformedController`, `DefaultMaxMalformedTotal = 6`) escalates reasoning effort and narrows schemas to `CoreToolsOnly`, terminating turns with `Outcome.MalformedExhausted` when malformed tool calls persist.

**Hypothesis**: Allowing unconstrained `<think>...</think>` reasoning followed by runtime-aware grammar or XGrammar structured tool constraints — following **CRANE** (arXiv:2502.09061) and **XGrammar** (arXiv:2411.15100) — reduces malformed tool-call retries and `Outcome.MalformedExhausted` turn terminations on local 7B–32B models without degrading reasoning accuracy or exceeding acceptable latency overhead.

---

## 2. Prototype Architecture

| Component | File | Behavior |
|---|---|---|
| Opt-in flag | `manvi/llm/local/constrained.go` | `MANVI_EXP_LOCAL_CONSTRAINED_TOOLS=1` (unset by default; baseline behavior unchanged). |
| Non-serialized request fields | `manvi/llm/provider.go` | `Grammar` and `GuidedJSON` tagged `json:"-"` so session logs and hosted adapters never serialize them. Structured output uses the existing `llm.ResponseFormat`; this experiment adds no second response-format type. |
| Wire emission gate | `manvi/llm/openaicompat/openaicompat.go` | `Options.SendConstrainedTools` (default `false`; enabled only by `manvi/llm/local`). Emits `grammar` or `guided_json` only when populated, `!req.NoToolCalls`, and `len(req.Tools) > 0`. `grammar` is sent only in text-fallback tool mode (no wire `tools` array), because `llama-server` refuses a request carrying both ("Cannot use custom grammar constraints with tools."); a model offered native tools gets no grammar. |
| `llama.cpp` compiler | `manvi/llm/local/constrained.go` | Compiles offered `llm.ToolSchema`s to CRANE-style GBNF: optional unconstrained `<think>...</think>` (or prefilled `think-content "</think>"` when `AssumeReasoningPrefill` is true), followed by either schema-constrained `<tool_call>` JSON blocks or plain non-tool final text. |
| `vLLM` compiler | `manvi/llm/local/constrained.go` | Compiles offered `llm.ToolSchema`s to an XGrammar-compatible `guided_json` schema (`anyOf` over `{name: {const: ...}, arguments: <schema>}`). vLLM's reasoning parser leaves `<think>` spans unconstrained. |
| Runtime dispatch & fallback | `manvi/llm/local/adapter.go` | Dispatches using cached `Runtime`. Omits all constraint fields for `RuntimeOllama`, `RuntimeLMStudio`, `RuntimeUnidentified`, unknown/unprobed runtimes, hosted `openaicompat` providers (`xai`), `NoToolCalls: true`, zero tools, unsupported JSON Schema keywords (`$ref`, `$defs`, `allOf`, `not`, `if`/`then`/`else`, `patternProperties`, `pattern`, etc.), or exceeded complexity limits (`>64` tools, depth `>8`, `>64` properties/object, `>512` GBNF rules, `>64 KiB` output). |
| Compilation cache | `manvi/llm/local/constrained.go` | Bounded (`64` entries), thread-safe cache keyed by `(Runtime, AssumeReasoningPrefill, sha256(offered tools))`, caching both compiled outputs and negative fallback decisions. |
| Defense in depth | `openaicompat/recover.go`, `jsonrepair.go`, `agent/malformed.go` | Kept active unconditionally; any fallback or runtime-ignored constraint falls through cleanly to existing recovery. |

---

## 3. Experimental Setup (7B–32B Local A/B Study)

### 3.1 Arms

- **Baseline (`MANVI_EXP_LOCAL_CONSTRAINED_TOOLS` unset)**: Native wire tools + `RecoverFromText` + `sanitizeJSONArgumentsReport` + `malformedController` (`DefaultMaxMalformedTotal = 6`).
- **Treatment (`MANVI_EXP_LOCAL_CONSTRAINED_TOOLS=1`)**: Identical prompts, sampling (`temperature=0.6`, `top_p=0.95`, `top_k=20`, pinned `--seed`), and tools, plus runtime-dispatched `grammar` (`llama.cpp`) or `guided_json` (`vLLM`), with baseline recovery retained as defense in depth.

### 3.2 Model and Runtime Matrix (7B–32B)

| Model | Size | Runtime | Reasoning Parser / Prefill | Notes |
|---|---:|---|---|---|
| `Qwen2.5-Coder-7B-Instruct` | 7B | `llama.cpp` (`llama-server`) | Standard (`<think>` optional) | Small dense coding model; high baseline malformed-JSON rate |
| `Qwen3-8B` | 8B | `llama.cpp` + `vLLM` (XGrammar) | `<think>...</think>` | Tests CRANE unconstrained reasoning + constrained tool handoff |
| `Qwen2.5-Coder-14B-Instruct` | 14B | `llama.cpp` + `vLLM` (XGrammar) | Standard | Mid-size dense model; tests multi-step coding turns |
| `Qwen3-32B` / `Qwen3.8-27B` | 27B–32B | `llama.cpp` + `vLLM` (XGrammar) | `<think>...</think>` | High-capability local tier; tests reasoning preservation & overhead |

### 3.3 Acceptance and Overhead Bounds

Before graduating `MANVI_EXP_LOCAL_CONSTRAINED_TOOLS` from opt-in to default-on, the live GPU A/B sweep must meet all four criteria:

1. **First-try valid tool-call rate**: Treatment improves over baseline on 7B–14B models and does not regress on 27B–32B models.
2. **Malformed churn & turn exhaustion**: Total malformed steps and `Outcome.MalformedExhausted` rate drop on multi-step coding tasks.
3. **Reasoning preservation**: Task pass rate (reasoning accuracy) does not regress beyond the `bench/compare.py` `--max-drop 0.05` gate relative to unconstrained baseline runs.
4. **Latency overhead bounds**:
   - Harness-side constraint compilation: `< 1 ms` cold compile, `< 10 µs` cached hit per step.
   - Server-side median TTFT overhead: `<= 5%` (or `<= 50 ms` absolute) vs baseline.
   - Server-side decode throughput (tok/s): `<= 5%` degradation vs baseline.

---

## 4. Measured In-Sandbox Results (Harness Overhead & Grammar Validation)

The development sandbox has no local GPU, `llama-server`, or `vLLM` daemon; live model inference sweeps must be executed on a CUDA/Apple-Silicon host (Section 5). All harness-side compilation overhead, caching, runtime dispatch, and grammar validity checks were measured directly in-process:

### 4.1 Harness Compilation & Cache Microbenchmarks

Command:
```bash
cd manvi && CGO_ENABLED=0 go test -bench="BenchmarkCompile|BenchmarkConstraintCacheHit" -benchmem -run=^$ ./llm/local
```

These figures are **one linux/amd64 sandbox run of the committed benchmarks** (`Intel(R) Xeon(R) CPU @ 2.30GHz`, Go 1.27.5, 3-tool coding surface `read_file` + `run_command` + `list_files`). They were not repeated, so there is no noise floor, and they say nothing about server-side cost:

| Benchmark | Mean Latency | Memory / op | Allocs / op | Target Bound | Status |
|---|---:|---:|---:|---:|---|
| `BenchmarkCompileLlamaCPPGrammar` (cold GBNF compile) | **68.8 µs** | 23,981 B | 367 | `< 1,000 µs` | Pass |
| `BenchmarkCompileVLLMGuidedJSON` (cold XGrammar schema) | **51.7 µs** | 12,086 B | 204 | `< 1,000 µs` | Pass |
| `BenchmarkConstraintCacheHit` (per-step steady state) | **3.12 µs** | 32 B | 1 | `< 10 µs` | Pass |

In that run the per-step harness overhead on steady-state turns was **3.12 µs** (one 32-byte SHA-256 hash allocation).

### 4.2 Deterministic Grammar & Fallback Verification

Verified by `TestCRANEGrammarMatchesValidAndRejectsMalformed`, `TestCRANEGrammarAssumeReasoningPrefill`, `TestConstrainedToolsRuntimeDispatch`, and `TestUnsupportedSchemaFallsBackCleanlyToBaselineRecovery`:

| Failure / Output Class | CRANE GBNF Grammar | Baseline `RecoverFromText` + `jsonrepair` |
|---|---|---|
| `<think>` containing broken JSON / `<tool_call>` prose + valid `<tool_call>` | **Accepted** (reasoning unconstrained) | Accepted |
| Prefilled `reasoning...</think>` + valid `<tool_call>` (`AssumeReasoningPrefill=true`) | **Accepted** | Accepted |
| `<think>` + plain final answer (no `<tool_call>`) | **Accepted** | Accepted |
| Unoffered / hallucinated tool name in `<tool_call>` | **Rejected at decode time** | Fails post-hoc → retry step |
| Missing closing brace / truncated JSON in `<tool_call>` | **Rejected at decode time** | Fails post-hoc → retry step |
| Unquoted JSON keys in `<tool_call>` | **Rejected at decode time** | Post-hoc repair or retry step |
| Missing required argument or wrong primitive type (`"ten"` for `integer`) | **Rejected at decode time** | Tool validation error → retry step |
| Invalid `enum` value or disallowed `additionalProperties` | **Rejected at decode time** | Tool validation error → retry step |
| Unsupported JSON Schema keyword (`$ref`, `allOf`, `patternProperties`) | **Clean fallback** (constraint omitted) | Handles normally |
| `RuntimeOllama`, `RuntimeLMStudio`, `RuntimeUnidentified`, hosted `xai` | **Constraint omitted** | Handles normally |

---

## 5. Live GPU A/B Evaluation Protocol

Run paired baseline and treatment cells (llama.cpp cells need a model the server reports as text-fallback-only, since that is the only mode a grammar is sent in) on a GPU host with pinned seeds (`--seed 0 --repeat 5`) against `llama-server` (`llama.cpp`) and `vLLM` (`--guided-decoding-backend xgrammar --enable-reasoning`):

```bash
# Baseline (default, flag unset)
manvi run --json --max-steps 40 -p "<task prompt>"

# Treatment (CRANE / XGrammar constrained local tool decoding)
MANVI_EXP_LOCAL_CONSTRAINED_TOOLS=1 manvi run --json --max-steps 40 -p "<task prompt>"
```

Record each cell's model, runtime, arm, first-try valid tool-call rate, malformed steps per turn, `MalformedExhausted` rate, task pass rate, median TTFT and decode tok/s, with n and the per-arm spread across the repeats. No live GPU results have been collected yet.

---|---|---|---:|---:|---:|---:|---:|---:|
| `Qwen2.5-Coder-7B-Instruct` | `llama.cpp` | Baseline | _TBD (GPU)_ | _TBD_ | _TBD_ | _TBD_ | _TBD_ | _TBD_ |
| `Qwen2.5-Coder-7B-Instruct` | `llama.cpp` | `CONSTRAINED=1` | _TBD (GPU)_ | _TBD_ | _TBD_ | _TBD_ | _TBD_ | _TBD_ |
| `Qwen3-8B` | `llama.cpp` | Baseline | _TBD (GPU)_ | _TBD_ | _TBD_ | _TBD_ | _TBD_ | _TBD_ |
| `Qwen3-8B` | `llama.cpp` | `CONSTRAINED=1` | _TBD (GPU)_ | _TBD_ | _TBD_ | _TBD_ | _TBD_ | _TBD_ |
| `Qwen3-8B` | `vLLM` | Baseline | _TBD (GPU)_ | _TBD_ | _TBD_ | _TBD_ | _TBD_ | _TBD_ |
| `Qwen3-8B` | `vLLM` | `CONSTRAINED=1` | _TBD (GPU)_ | _TBD_ | _TBD_ | _TBD_ | _TBD_ | _TBD_ |
| `Qwen2.5-Coder-14B-Instruct` | `llama.cpp` | Baseline | _TBD (GPU)_ | _TBD_ | _TBD_ | _TBD_ | _TBD_ | _TBD_ |
| `Qwen2.5-Coder-14B-Instruct` | `llama.cpp` | `CONSTRAINED=1` | _TBD (GPU)_ | _TBD_ | _TBD_ | _TBD_ | _TBD_ | _TBD_ |
| `Qwen3-32B` / `Qwen3.8-27B` | `vLLM` | Baseline | _TBD (GPU)_ | _TBD_ | _TBD_ | _TBD_ | _TBD_ | _TBD_ |
| `Qwen3-32B` / `Qwen3.8-27B` | `vLLM` | `CONSTRAINED=1` | _TBD (GPU)_ | _TBD_ | _TBD_ | _TBD_ | _TBD_ | _TBD_ |

---

## 6. Trade-Offs and Recommendation

### Key Trade-Offs

1. **Canonical key ordering in GBNF**: To keep GBNF grammar size $O(k)$ linear rather than $O(k!)$ / $O(2^k)$, object properties are constrained in deterministic sorted order (required keys first, optional keys second). Models fine-tuned to emit keys in a specific non-alphabetical order may experience slight token-probability distortion on the first key token; this should be monitored in the live GPU task pass-rate column.
2. **Server-side grammar compilation warm-up**: While Manvi's Go-side compilation takes `~69 µs` cold (`3.12 µs` cached), `llama.cpp` and `vLLM` parse the transmitted grammar/schema per request unless the server caches compiled finite-state machines. XGrammar's grammar cache minimizes this on `vLLM`; `llama.cpp` TTFT overhead must be verified on 50+ tool surfaces.
3. **llama.cpp grammar needs text-fallback mode**: `llama-server` refuses `grammar` together with a `tools` array, so the grammar is sent only when tools are rendered into the prompt (a model the server reports as unable to take native tools). A model given native tools is constrained by llama.cpp's own tool-call grammar, not this one.
4. **vLLM `guided_json` limits**: vLLM removed the `guided_json` request field in v0.12.0 in favour of `structured_outputs`, so this arm applies only to older vLLM servers. The compiled schema is an `anyOf` over tool-call objects with no plain-text branch, so where a server applies it to the whole reply the model cannot finish a turn with a plain answer. Both must be resolved before the vLLM arm is run.
5. **JSON Schema subset**: Tools using `$ref`, `allOf`, `patternProperties`, or regex `pattern` fall back cleanly to unconstrained decoding rather than risking grammar compilation errors or false rejections.

### Recommendation

**Keep `MANVI_EXP_LOCAL_CONSTRAINED_TOOLS=1` opt-in** (off by default). Do not add CLI config flags, TUI toggles, or default-on rollout until the live 7B–32B GPU A/B sweep in Section 5 confirms:
- Measurable gains in first-try valid tool-call rate and `MalformedExhausted` reduction,
- Zero task pass-rate regression beyond `--max-drop 0.05`, and
- Server-side TTFT and decode tok/s overhead within the 5% budget.

---

## 7. References

- **CRANE**: *Reasoning with Constrained LLM Generation* (arXiv:2502.09061)
- **XGrammar**: *Flexible and Efficient Structured Generation Engine for Large Language Models* (arXiv:2411.15100)
- Manvi baseline recovery & retry implementation: `manvi/llm/openaicompat/recover.go`, `manvi/llm/openaicompat/jsonrepair.go`, `manvi/agent/malformed.go`
