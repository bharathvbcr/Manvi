# Running Against Local LLMs (Ollama, MLX, vLLM, llama.cpp, LM Studio)

MANVI has a dedicated `local` provider for local LLMs (e.g. Qwen 2.5 / 3.8 / 27B / 32B, DeepSeek-R1, LLaMA 3.x, Mistral, Gemma) running on Apple Silicon (MLX), vLLM, Ollama, LM Studio, Jan, or llama.cpp.

---

## Quickstart

```bash
# 1. Discover local LLM servers running on your machine
manvi local

# 2. Switch MANVI (CLI, scripts, and Waylode) to local models persistently
manvi use local
# (Or override for a single shell session: export MANVI_LLM_PROVIDER_DEFAULT=local)

# 3. Inspect the resolved endpoint and model candidate
manvi local --resolve

# 4. Probe the live local server with a real tool call to certify the wire contract
manvi probe local

# 5. Verify overall setup and execute an agent turn
manvi doctor
manvi run -p "remove unused imports from helper.go"
```

---

## Configuration & Discovery

The server and the model are both discovered automatically when they are unambiguous. You can name them yourself when they are not, or to override discovery:

```bash
# Force a specific local endpoint (stops loopback port scan)
export MANVI_LLM_LOCAL_BASE_URL=http://127.0.0.1:11434/v1

# Target a specific model served by the endpoint
export MANVI_MODEL=mlx-community/Qwen3.8-27B-4bit
```

### Sampling Defaults

Sampling defaults follow what open-weight models ship beside their weights. For example, Qwen3's `generation_config.json` declares temperature 1.0, top_k 20, top_p 0.95:

```bash
export MANVI_LLM_LOCAL_TEMPERATURE=0.7                 # Near-deterministic without being greedy
export MANVI_LLM_LOCAL_TOP_K=20                        # Model's own recommendation
export MANVI_LLM_LOCAL_TOP_P=0.95                      # Nucleus sampling threshold
export MANVI_LLM_LOCAL_SEED=1234                       # Makes failing turns investigable
export MANVI_LLM_LOCAL_STOP="<|im_end|>,<|endoftext|>" # Custom stop tokens
```

### Durable Settings (`.devcouncil/config.yaml`)

Settings that outlive a shell go into `.devcouncil/config.yaml`, a flat mapping of dotted names to scalars (the one file under `.devcouncil/` intended to be committed to version control):

```yaml
llm.local.model: qwen3.8:27b-mlx
llm.local.temperature: 0.7
llm.local.core_tools_only: false
```

Resolution precedence is lowest-first:
1. Catalogue built-in defaults
2. `.devcouncil/config.yaml`
3. Environment variables (`MANVI_<FLAG>`)
4. Process runtime overrides (`/flags set` or `manvi flags set`)

`manvi flags` displays every setting and its origin layer. `manvi doctor` verifies that the config file was read correctly and reports active values.

---

## Certifying Wire Contracts (`manvi probe local`)

```bash
manvi probe local
```

`manvi probe local` offers the local model a tool (`manvi_probe_echo`) and requires a schema-compliant tool call response (exact tool name and non-empty `word` string argument), then completes a turn-2 tool-result round-trip before reporting `OK` — because tool calling and tool-result replay are the paths that actually break agent harnesses. It reports:
- Whether the **server** parsed the call natively into OpenAI tool call format, OR
- Whether the **harness** had to recover it from raw message text (e.g. Qwen XML, Hermes JSON),
- The decoded tool call arguments and the assistant's turn-2 reply after receiving the tool result.

> [!NOTE]
> Recovery is covered by unit tests; its success rate on live servers is not measured. Needing it indicates that the server lacks a native tool parser for the model it serves, which may incur slight latency or token overhead.

---

## Key Local LLM Optimizations in MANVI

### 1. Zero-Config Loopback Endpoint Discovery
`llm.local.base_url` defaults to vLLM's standard port (8000), but if untouched, MANVI automatically scans loopback ports commonly used by local servers:
- Ollama: `11434`
- vLLM: `8000`
- LM Studio: `1234`
- llama.cpp & `mlx_lm.server`: `8080`
- Jan: `1337`

Unused loopback ports refuse connections immediately during the local scan. The runtime is identified by querying native capability endpoints (`/api/version` on Ollama, `/props` on llama.cpp, `max_model_len` on vLLM model cards), never by guessing based on port numbers.

**Credentials go only where you sent them.** The scan sends no credential to any address: a key exported for another service (`OPENAI_API_KEY`) is never offered to whatever happens to listen on a well-known port. A `401`/`403` from a port still counts as "a server is here", and `manvi local` lists it as requiring a credential. Adopting a listener the scan found is a proposal, not a decision: MANVI says which server it used and, because a key goes only to an address you named, prints the command that names it:

```bash
manvi use local --base-url http://127.0.0.1:11434/v1   # saves llm.local.base_url in your user config
```

Naming the address once (that command, `MANVI_LLM_LOCAL_BASE_URL`, or a flag) is the confirmation; nothing else is stored. Until then an adopted server that needs a key fails the turn with that same command in the message, and one that needs none runs with no key sent. A borrowed variable such as `OPENAI_API_KEY` additionally requires a loopback address, as before; `LOCAL_API_KEY` is the variable to set for a server you name that is not on this machine.

Strings a listener chooses (model ids, the version it reports) are neutralised once, where the listing is decoded: terminal control sequences and line breaks in them are shown as visible escapes, never executed.

### 2. Zero-Config Model Discovery
If a local server hosts exactly one model capable of driving coding turns, no `MANVI_MODEL` setting is required. Non-coding and embedding models are automatically filtered out (e.g. via Ollama capability lists).

### 3. Discovered Context Dimensions with Declared Fallback
Context windows are dynamically retrieved from server metadata:
- Ollama: `/api/ps` returns the active runtime `context_length` for loaded models, `/api/show` `parameters` provides Modelfile `num_ctx`, and `/api/show` `model_info.<arch>.context_length` provides the GGUF training maximum (used as an upper clamp, never as an unverified runtime budget). Outgoing Ollama chat turns send `options.num_ctx` matching the resolved window so cold models allocate the exact KV-cache size MANVI compacts against.
- vLLM: `max_model_len` from model card
- llama.cpp: `/props` returns active `n_ctx`
If the server exposes no runtime window, MANVI falls back to `llm.local.context_window` (default `32768`). Non-Ollama servers (vLLM, llama.cpp, MLX) never receive Ollama-specific `options` or `num_ctx` fields.

> [!NOTE]
> Changing `num_ctx` causes Ollama to reload the model and reallocate KV-cache VRAM. Declaring a `llm.local.context_window` larger than available GPU memory can fail with an out-of-memory error from Ollama. When a model is already loaded in `/api/ps`, MANVI prefers its active `context_length` to avoid unnecessary reloads.

### 4. Prefix-Cache-Preserving Compaction
Local server inference throughput relies heavily on prompt-prefix KV cache reuse. Rewriting history on every turn invalidates the KV cache, triggering a full prompt re-prefill.

MANVI records one-way compactions in the session log and projects them deterministically so that the token prefix grows forward between compactions, preserving KV prefix cache reuse across warm turns. A compaction, and a summary of the conversation (`harness.auto_compact`, on by default), does replace part of the prefix, so the request after one is prefilled again. The request that asks for a summary keeps the prefix and reuses the cache. With a small window most of which goes to the prompt and tools, old results are shortened first and a summary is written only when exchanges would otherwise be dropped.

### 5. Self-Calibrating Token Budget
Token estimators can diverge from model tokenizers (e.g. ~25% high on Qwen, up to 58% on structured JSON tool outputs, against the Qwen3.8-27B tokenizer; the raw measurements are not committed). MANVI reads the exact `prompt_tokens` returned by the server on each response and self-calibrates its estimation over successive steps. Tool schemas are explicitly budgeted.

### 6. Server Telemetry Ingestion
MANVI parses `prompt_tokens_details.cached_tokens` and server `timings` blocks from SSE streams, tracking prefix cache hit ratios and generation tokens/second directly on `llm.Usage`.

### 7. Wire-Level Parser Recovery
When local inference engines lack built-in tool call parsers, MANVI automatically parses:
- Hermes JSON format
- Qwen3 nested XML: `<function=name><parameter=key>value</parameter></function>`
- Markdown code fenced JSON

Argument types are validated and coerced using the tool's declared schema, preventing malformed types (e.g. octal string `"0755"` becoming integer `755`).

### 8. Prefilled Thinking Tag Sanitization
Models like Qwen 2.5 / 3.x prefill `<think>` tags in prompt templates, emitting only the closing `</think>` tag. MANVI detects unmatched closing tags, reclassifies reasoning content, and prevents raw CoT text from polluting subsequent conversation history.

### 9. Recoverable Output Truncation
Local servers frequently enforce output token caps (e.g. MLX defaults to 2048). If a tool call is truncated mid-arguments, MANVI catches the cut-off, formats a retryable hint for the model, and prompts for continuation without crashing the turn. Both `max_completion_tokens` and `max_tokens` are transmitted to ensure compatibility with llama.cpp.

### 10. Streaming Stall Detection
The delay between streamed tokens is bounded separately from overall turn timeout (`llm.local.stall_timeout`, default `5m`). If a local server emits one token and freezes due to GPU lockups, the turn fails fast with actionable diagnostics rather than hanging indefinitely.

### 11. Model-Aware Prompting
Local open-weight models receive explicit environment descriptions, tool contracts, and stopping conditions that larger frontier models infer automatically. The `llm.local.tool_surface` flag (`full`, `dynamic`, or `core_only`; replacing the deprecated `llm.local.core_tools_only` and `llm.local.dynamic_tools` booleans) allows restricting the offered tools to a minimal subset (`core_only`) or loading extended tools on demand (`dynamic`) for smaller parameter models.

The default is `dynamic`: the first request carries the core tools only, and the model finds and loads the rest when it needs them. The first prompt is shorter, but loading a tool changes the tool list, so the server reads the whole prompt again (120 s for a 14.7k-token prompt on a 27B 4-bit model). In [18 attempts with one very small model](../bench/tool-surface/RESULTS.md) the change made no difference to passes. Set `llm.local.tool_surface` to `full` to declare every tool up front and keep the list fixed. A deprecated key that you set yourself still applies while `llm.local.tool_surface` is unset.

### 12. Local Delegation Guard & Loopback Transport
When the default provider is `local`, `agents.max_spawn_depth` is forced to `0` so a local session delegates nothing and never contends with child models for one device's weights and memory. When a frontier parent explicitly places sub-agents on `local`, pool concurrency is narrowed automatically. Loopback connections bypass proxy lookups and decompression overhead.

### 13. Fail-Closed Actionable Diagnostics
Connection refusals, missing models, and context overflows produce specific error messages with remediation commands rather than generic network timeouts.
