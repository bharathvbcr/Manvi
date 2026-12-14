"""Manvi execution driver tests: provider matrix, NDJSON parsing, exit codes,
account refusals, pooling safety, tenancy probes, secret isolation, and stdlib-only check.

No live LLM server and no GPU required.
"""
import ast
import http.server
import json
import os
import stat
import subprocess
import sys
import tempfile
import threading

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

from mh import keystore  # noqa: E402
from mh.checks import FAIL, PASS, check  # noqa: E402
from mh.manvi_driver import (MANVI_CONFIGS, MANVI_MATRIX, ManviHarness,
                             build_manvi_env, detect_account_refusal,
                             map_exit_code, parse_ndjson_stream,
                             resolve_target, scrub_secrets)  # noqa: E402
from mh.model import AccountRefused  # noqa: E402
from mh.pool import CONFIG_FLAGS, PROTOCOL_KEYS, merge_conflicts, protocol_drift  # noqa: E402
from mh.runtime import (PROVENANCE_KEYS, api_provider, ensure_sole_tenant,
                        local_model_id, local_runtime, protocol_block,
                        serving_env)  # noqa: E402
from run import ACCOUNT_REFUSED_RC  # noqa: E402

# ---------------------------------------------------------------------------
# 1. Unified provider & model matrix resolution
# ---------------------------------------------------------------------------
print("provider matrix and target resolution")

matrix_roles = [role for role, _ in MANVI_MATRIX]
check("MANVI_MATRIX covers all 6 providers",
      set(matrix_roles) == {"ollama", "vllm", "lmstudio", "anthropic", "gemini", "xai"},
      str(matrix_roles))

expected_env = {
    "ollama:qwen3.8:27b": ("local", "ollama", "qwen3.8:27b", "http://127.0.0.1:11434/v1"),
    "vllm:Qwen/Qwen2.5-Coder-32B-Instruct": ("local", "vllm", "Qwen/Qwen2.5-Coder-32B-Instruct", "http://127.0.0.1:8000/v1"),
    "lmstudio:qwen3.8-27b": ("local", "lmstudio", "qwen3.8-27b", "http://127.0.0.1:1234/v1"),
    "anthropic:claude-sonnet-4-6": ("anthropic", "anthropic", "claude-sonnet-4-6", "https://api.anthropic.com/v1/messages"),
    "gemini:gemini-2.5-pro": ("gemini", "gemini", "gemini-2.5-pro", "https://generativelanguage.googleapis.com/v1beta/interactions"),
    "xai:grok-4": ("xai", "xai", "grok-4", "https://api.x.ai/v1/chat/completions"),
}

for raw, (want_prov, want_backend, want_mid, want_ep) in expected_env.items():
    t = resolve_target(raw, environ={})
    check(f"resolve_target({raw}) provider/backend/model/endpoint",
          t.provider == want_prov and t.backend == want_backend
          and t.model_id == want_mid and t.endpoint == want_ep,
          repr(t))
    check(f"resolve_target({raw}) sets MANVI_LLM_PROVIDER_DEFAULT",
          t.env.get("MANVI_LLM_PROVIDER_DEFAULT") == want_prov, repr(t.env))
    if t.is_local:
        check(f"resolve_target({raw}) sets local base URL and model",
              t.env.get("MANVI_LLM_LOCAL_BASE_URL") == want_ep
              and t.env.get("MANVI_LLM_LOCAL_MODEL") == want_mid
              and t.env.get("MANVI_MODEL") == want_mid,
              repr(t.env))
    elif want_prov == "anthropic":
        check(f"resolve_target({raw}) sets MANVI_LLM_TIER_MAIN",
              t.env.get("MANVI_LLM_TIER_MAIN") == want_mid
              and t.env.get("MANVI_MODEL") == want_mid,
              repr(t.env))
    else:
        check(f"resolve_target({raw}) sets MANVI_MODEL",
              t.env.get("MANVI_MODEL") == want_mid,
              repr(t.env))

# Custom base_url override
t_vllm_custom = resolve_target("vllm:my-model", base_url="http://10.0.0.5:9000/v1", environ={})
check("base_url override applies to vllm target",
      t_vllm_custom.endpoint == "http://10.0.0.5:9000/v1"
      and t_vllm_custom.env["MANVI_LLM_LOCAL_BASE_URL"] == "http://10.0.0.5:9000/v1")

# Unsupported provider refused cleanly
try:
    resolve_target("cerebras:gpt-oss-120b")
    check("cerebras is refused for manvi driver", False, "should have raised ValueError")
except ValueError as e:
    check("cerebras is refused for manvi driver", "not a supported manvi backend" in str(e), str(e))

# Secret isolation in build_manvi_env
_fake_base = {
    "PATH": "/usr/bin:/bin",
    "ANTHROPIC_API_KEY": "sk-ant-secret-123456",
    "GEMINI_API_KEY": "gem-secret-654321",
    "XAI_API_KEY": "xai-secret-abcdef",
    "MANVI_LLM_PROVIDER_DEFAULT": "stale-provider",
    "MANVI_MODEL": "stale-model",
}
env_anth = build_manvi_env(resolve_target("anthropic:claude-sonnet-4-6", environ={}),
                           config_name="full", base_env=_fake_base)
check("anthropic env receives only ANTHROPIC_API_KEY",
      env_anth.get("ANTHROPIC_API_KEY") == "sk-ant-secret-123456"
      and "GEMINI_API_KEY" not in env_anth
      and "XAI_API_KEY" not in env_anth,
      str(sorted(k for k in env_anth if "KEY" in k)))

env_vllm = build_manvi_env(resolve_target("vllm:Qwen/Qwen2.5-Coder-32B-Instruct", environ={}),
                           config_name="full", base_env=_fake_base, seed=7)
check("local vllm env receives no hosted API keys",
      "ANTHROPIC_API_KEY" not in env_vllm
      and "GEMINI_API_KEY" not in env_vllm
      and "XAI_API_KEY" not in env_vllm
      and env_vllm.get("MANVI_LLM_LOCAL_SEED") == "7",
      str(env_vllm))

check("scrub_secrets redacts secret values in nested structures",
      scrub_secrets({"err": ["failed with sk-ant-secret-123456"]},
                    extra_secrets=["sk-ant-secret-123456"])
      == {"err": ["failed with [REDACTED]"]})

# ---------------------------------------------------------------------------
# 2. grid.py --driver manvi --dry-run
# ---------------------------------------------------------------------------
print("grid.py --driver manvi --dry-run")

dry_env = {k: v for k, v in os.environ.items()
           if not keystore.is_secret_entry(k, v)}
dry_proc = subprocess.run(
    [sys.executable, os.path.join(HERE, "grid.py"), "--driver", "manvi", "--dry-run"],
    cwd=HERE, env=dry_env, capture_output=True, text=True,
)
check("grid.py --driver manvi --dry-run exits 0 without API keys or GPUs",
      dry_proc.returncode == 0, dry_proc.stderr[-300:])
for role, target_name in MANVI_MATRIX:
    check(f"dry-run lists {role} ({target_name})",
          target_name in dry_proc.stdout and "--driver manvi" in dry_proc.stdout,
          dry_proc.stdout)

# ---------------------------------------------------------------------------
# 3. NDJSON stream parsing
# ---------------------------------------------------------------------------
print("NDJSON stream parsing")

sample_stream = [
    json.dumps({"kind": "session.start", "session_id": "sess-001", "model": "claude-sonnet-4-6"}),
    json.dumps({"kind": "tool.start", "tool": "devcouncil_read_file"}),
    json.dumps({"kind": "tool.result", "tool": "devcouncil_read_file", "text": "ok", "is_error": False}),
    json.dumps({"kind": "step.usage", "input_tokens": 1200, "output_tokens": 150}),
    json.dumps({"kind": "tool.start", "tool": "devcouncil_run_shell"}),
    json.dumps({"kind": "tool.result", "tool": "devcouncil_run_shell", "text": "exit 1: fail", "is_error": True}),
    json.dumps({"kind": "step.usage", "input_tokens": 1800, "output_tokens": 220}),
    json.dumps({"kind": "step.usage", "agent": "sub-scout", "input_tokens": 9999, "output_tokens": 999}),
    json.dumps({"kind": "notice", "text": "compacted context"}),
    json.dumps({"kind": "error", "text": "transient warning"}),
    json.dumps({"kind": "assistant.text", "text": "Fixed "}),
    json.dumps({"kind": "assistant.text", "text": "the bug."}),
    json.dumps({"kind": "turn.usage", "input_tokens": 3000, "output_tokens": 370,
                "cache_read_tokens": 900, "cost_nano_usd": 42000, "unpriced_steps": 0}),
    "not-valid-json",
]
parsed = parse_ndjson_stream(sample_stream)
check("session_id extracted", parsed["session_id"] == "sess-001")
check("steps counted (sub-agent ignored)", parsed["steps"] == 2, str(parsed["steps"]))
check("tool_calls counted", parsed["tool_calls"] == 2, str(parsed["tool_calls"]))
check("tool_errors counted from is_error tool.result", parsed["tool_errors"] == 1, str(parsed["tool_errors"]))
check("turn.usage tokens aggregated",
      parsed["input_tokens"] == 3000 and parsed["output_tokens"] == 370
      and parsed["cache_read_tokens"] == 900 and parsed["cost_nano_usd"] == 42000)
check("peak_prompt_tokens tracked from step.usage", parsed["peak_prompt_tokens"] == 1800)
check("notices and errors collected",
      parsed["notices"] == ["compacted context"]
      and len(parsed["errors"]) == 2)
check("assistant.text concatenated after last tool.result", parsed["final_text"] == "Fixed the bug.")
check("bad JSON lines counted without crashing", parsed["bad_lines"] == 1)

# Fallback to step.usage when turn.usage is absent (e.g. aborted mid-turn)
partial = parse_ndjson_stream([
    json.dumps({"kind": "step.usage", "input_tokens": 500, "output_tokens": 80}),
    json.dumps({"kind": "step.usage", "input_tokens": 700, "output_tokens": 90}),
])
check("fallback to step.usage sums when turn.usage absent",
      partial["input_tokens"] == 1200 and partial["output_tokens"] == 170
      and partial["peak_prompt_tokens"] == 700)

# ---------------------------------------------------------------------------
# 4. Exit code mapping & HTTP 401/402/403 account refusal detection
# ---------------------------------------------------------------------------
print("exit code mapping and account refusals")

exit_cases = [
    (0, True, "finished"),
    (1, False, "error:ManviRunFailed"),
    (2, False, "max_steps"),
    (3, False, "output_cap"),
    (4, False, "no_answer"),
    (5, False, "unfinished"),
    (10, False, "verify_failed"),
    (11, False, "verify_not_run"),
    (99, False, "error:ManviExit99"),
]
for rc, want_fin, want_stop in exit_cases:
    fin, stop = map_exit_code(rc)
    check(f"exit code {rc} -> ({want_fin}, {want_stop})",
          fin == want_fin and stop == want_stop, f"got ({fin}, {stop})")

check("timeout maps to wall_timeout", map_exit_code(-1, timed_out=True) == (False, "wall_timeout"))

for code_str in ("HTTP 401 Unauthorized", "HTTP 402 Payment Required", "HTTP 403 Forbidden"):
    check(f"detect_account_refusal catches {code_str}",
          detect_account_refusal(1, errors=[f"provider error: {code_str}"]) is not None)
check("detect_account_refusal catches stderr 402",
      detect_account_refusal(1, stderr="manvi: request failed: status 402 credit balance is too low") is not None)
check("detect_account_refusal ignores rc == 0",
      detect_account_refusal(0, errors=["HTTP 401 in log"]) is None)
check("detect_account_refusal ignores HTTP 500",
      detect_account_refusal(1, errors=["provider error: HTTP 500 Internal Server Error"]) is None)

# ---------------------------------------------------------------------------
# 5. Protocol & pooling safety (mh.pool.merge_conflicts)
# ---------------------------------------------------------------------------
print("pooling safety across drivers, runtimes, and client hosts")

def _make_src(dirname, reps, proto):
    rows = [{"task": "binsearch", "rep": r, "seed": r, "passed": True,
             "steps": 3, "output_tokens": 120, "stop_reason": "finished", "wall_s": 5.0}
            for r in reps]
    cfg = {f: True for f in CONFIG_FLAGS}
    cfg.update(name="full", max_steps=0, wall_s=1800)
    return {"dir": dirname, "protocol": proto, "config": cfg, "rows": rows}

check("driver and env_local_runtime are in PROTOCOL_KEYS",
      "driver" in PROTOCOL_KEYS and "env_local_runtime" in PROTOCOL_KEYS)
check("env_client_node remains in PROVENANCE_KEYS and not PROTOCOL_KEYS",
      "env_client_node" in PROVENANCE_KEYS and "env_client_node" not in PROTOCOL_KEYS)

proto_mh = protocol_block(0, 1800, False, 32768, 4096, 0.6, True, driver="mh",
                          env={"node": "h1", "gpu": "GH200", "local_runtime": "ollama",
                               "ollama_version": "0.33.0", "platform": "Linux/aarch64",
                               "api_provider": None, "api_endpoint": None, "client_node": "h1"})
proto_manvi_ollama = protocol_block(0, 1800, False, 32768, 4096, 0.6, True, driver="manvi",
                                    env={"node": "h1", "gpu": "GH200", "local_runtime": "ollama",
                                         "ollama_version": "0.33.0", "platform": "Linux/aarch64",
                                         "api_provider": None, "api_endpoint": "http://127.0.0.1:11434/v1",
                                         "client_node": "h1"})
proto_manvi_vllm = protocol_block(0, 1800, False, 32768, 4096, 0.6, True, driver="manvi",
                                  env={"node": "h1", "gpu": "GH200", "local_runtime": "vllm",
                                       "ollama_version": None, "platform": "Linux/aarch64",
                                       "api_provider": None, "api_endpoint": "http://127.0.0.1:8000/v1",
                                       "client_node": "h1"})
proto_manvi_lms = protocol_block(0, 1800, False, 32768, 4096, 0.6, True, driver="manvi",
                                 env={"node": "h1", "gpu": "GH200", "local_runtime": "lmstudio",
                                      "ollama_version": None, "platform": "Linux/aarch64",
                                      "api_provider": None, "api_endpoint": "http://127.0.0.1:1234/v1",
                                      "client_node": "h1"})

c_drv = merge_conflicts([_make_src("a", [0, 1], proto_mh),
                         _make_src("b", [2, 3], proto_manvi_ollama)])
check("merge_conflicts rejects driver='manvi' vs driver='mh'",
      bool(c_drv) and any("driver" in x for x in c_drv), str(c_drv))

c_vllm_lms = merge_conflicts([_make_src("a", [0, 1], proto_manvi_vllm),
                              _make_src("b", [2, 3], proto_manvi_lms)])
check("merge_conflicts rejects vllm vs lmstudio",
      bool(c_vllm_lms) and any("env_local_runtime" in x for x in c_vllm_lms), str(c_vllm_lms))

c_vllm_oll = merge_conflicts([_make_src("a", [0, 1], proto_manvi_vllm),
                              _make_src("b", [2, 3], proto_manvi_ollama)])
check("merge_conflicts rejects vllm vs ollama",
      bool(c_vllm_oll) and any("env_local_runtime" in x for x in c_vllm_oll), str(c_vllm_oll))

# Two hosted manvi cells from different env_client_node hosts pool cleanly
proto_anth_a = protocol_block(0, 1800, False, 32768, 4096, 0.6, True, driver="manvi",
                              env=dict(serving_env(model="anthropic:claude-sonnet-4-6"),
                                       client_node="laptop-a"))
proto_anth_b = protocol_block(0, 1800, False, 32768, 4096, 0.6, True, driver="manvi",
                              env=dict(serving_env(model="anthropic:claude-sonnet-4-6"),
                                       client_node="laptop-b"))
check("merge_conflicts accepts two manvi cells from different env_client_node hosts",
      merge_conflicts([_make_src("a", [0, 1], proto_anth_a),
                       _make_src("b", [2, 3], proto_anth_b)]) == [],
      str(protocol_drift(proto_anth_a, proto_anth_b)))

# ---------------------------------------------------------------------------
# 6. ensure_sole_tenant across hosted, vllm, lmstudio, and ollama
# ---------------------------------------------------------------------------
print("ensure_sole_tenant runtime dispatch")

check("api_provider recognizes anthropic, gemini, xai",
      api_provider("anthropic:claude-sonnet-4-6") == "anthropic"
      and api_provider("gemini:gemini-2.5-pro") == "gemini"
      and api_provider("xai:grok-4") == "xai")
check("local_runtime and local_model_id handle prefixes",
      local_runtime("vllm:m") == "vllm" and local_model_id("vllm:m") == "m"
      and local_runtime("lmstudio:m") == "lmstudio" and local_model_id("lmstudio:m") == "m"
      and local_runtime("ollama:qwen3.8:27b") == "ollama"
      and local_model_id("ollama:qwen3.8:27b") == "qwen3.8:27b"
      and local_runtime("anthropic:claude-sonnet-4-6") is None)

for hosted_target in ("anthropic:claude-sonnet-4-6", "gemini:gemini-2.5-pro", "xai:grok-4"):
    check(f"ensure_sole_tenant skips local GPU for {hosted_target}",
          ensure_sole_tenant(hosted_target) == [])

# Spin up a tiny loopback HTTP server to test vllm (/v1/models) and lmstudio (/api/v1/models)
_probed_paths = []


class _MockLocalHandler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        _probed_paths.append(self.path)
        if self.path in ("/v1/models", "/api/v1/models"):
            body = json.dumps({"data": [{"id": "test-model"}]}).encode("utf-8")
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(body)
        else:
            self.send_response(404)
            self.end_headers()

    def log_message(self, format, *args):
        pass


_srv = http.server.HTTPServer(("127.0.0.1", 0), _MockLocalHandler)
_port = _srv.server_address[1]
_thr = threading.Thread(target=_srv.serve_forever, daemon=True)
_thr.start()
try:
    check("ensure_sole_tenant probes /v1/models for vllm",
          ensure_sole_tenant("vllm:test-model", base_url=f"http://127.0.0.1:{_port}/v1") == []
          and "/v1/models" in _probed_paths, str(_probed_paths))
    _probed_paths.clear()
    check("ensure_sole_tenant probes /api/v1/models for lmstudio",
          ensure_sole_tenant("lmstudio:test-model", base_url=f"http://127.0.0.1:{_port}/v1") == []
          and "/api/v1/models" in _probed_paths, str(_probed_paths))
finally:
    _srv.shutdown()
    _srv.server_close()

try:
    ensure_sole_tenant("vllm:test-model", base_url="http://127.0.0.1:1/v1")
    check("ensure_sole_tenant raises when vllm endpoint unreachable", False, "did not raise")
except RuntimeError as e:
    check("ensure_sole_tenant raises when vllm endpoint unreachable", "vllm" in str(e), str(e))

# ---------------------------------------------------------------------------
# 7. End-to-end bench/run.py --driver manvi (mocked manvi binary + real task)
# ---------------------------------------------------------------------------
print("end-to-end bench/run.py --driver manvi")

def _write_fake_manvi(path, script_body):
    with open(path, "w") as f:
        f.write("#!/usr/bin/env python3\n" + script_body)
    os.chmod(path, os.stat(path).st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)


with tempfile.TemporaryDirectory() as tmp:
    results_dir = os.path.join(tmp, "results")
    fake_bin = os.path.join(tmp, "fake-manvi")
    _write_fake_manvi(fake_bin, """
import json, os, sys
# Verify expected env vars were injected
assert os.environ.get("MANVI_LLM_PROVIDER_DEFAULT") == "anthropic", os.environ.get("MANVI_LLM_PROVIDER_DEFAULT")
assert os.environ.get("MANVI_LLM_TIER_MAIN") == "claude-sonnet-4-6", os.environ.get("MANVI_LLM_TIER_MAIN")
assert os.environ.get("ANTHROPIC_API_KEY") == "sk-ant-test-secret-9999"
assert "GEMINI_API_KEY" not in os.environ
# Emit valid NDJSON stream
events = [
    {"kind": "session.start", "session_id": "s-e2e", "model": "claude-sonnet-4-6"},
    {"kind": "tool.start", "tool": "devcouncil_read_file"},
    {"kind": "tool.result", "tool": "devcouncil_read_file", "text": "read ok", "is_error": False},
    {"kind": "step.usage", "input_tokens": 800, "output_tokens": 110},
    {"kind": "tool.start", "tool": "devcouncil_edit_file"},
    {"kind": "tool.result", "tool": "devcouncil_edit_file", "text": "bad edit", "is_error": True},
    {"kind": "step.usage", "input_tokens": 950, "output_tokens": 140},
    {"kind": "notice", "text": "echoed sk-ant-test-secret-9999 in notice"},
    {"kind": "assistant.text", "text": "Attempted fix."},
    {"kind": "turn.usage", "input_tokens": 1750, "output_tokens": 250, "cost_nano_usd": 12345},
]
for ev in events:
    print(json.dumps(ev))
sys.exit(0)
""")

    env = dict(os.environ)
    env["MH_RESULTS"] = results_dir
    env["MH_UNCONTAINED_SHELL"] = "1"
    env["ANTHROPIC_API_KEY"] = "sk-ant-test-secret-9999"
    env["GEMINI_API_KEY"] = "gem-other-secret-8888"

    p = subprocess.run(
        [sys.executable, os.path.join(HERE, "run.py"),
         "--driver", "manvi",
         "--manvi-bin", fake_bin,
         "--model", "anthropic:claude-sonnet-4-6",
         "--config", "full",
         "--tasks", "binsearch",
         "--repeat", "1",
         "--max-steps", "20",
         "--max-wall", "60",
         "--tag", "e2e-manvi"],
        cwd=HERE, env=env, capture_output=True, text=True,
    )
    check("run.py --driver manvi exits 0", p.returncode == 0,
          f"rc={p.returncode}\nstdout={p.stdout[-400:]}\nstderr={p.stderr[-400:]}")

    cell_dir = os.path.join(results_dir, "anthropic_claude-sonnet-4-6__full__e2e-manvi")
    ep_path = os.path.join(cell_dir, "binsearch.rep0.json")
    sum_path = os.path.join(cell_dir, "summary.json")
    check("episode and summary JSON files written",
          os.path.isfile(ep_path) and os.path.isfile(sum_path),
          str(os.listdir(cell_dir) if os.path.isdir(cell_dir) else "no dir"))

    if os.path.isfile(ep_path) and os.path.isfile(sum_path):
        ep_text = open(ep_path).read()
        ep = json.loads(ep_text)
        row = ep["row"]
        proto = ep["protocol"]
        summary = json.load(open(sum_path))
        required_row_keys = ("passed", "steps", "tool_calls", "prompt_tokens",
                             "output_tokens", "wall_s", "tool_errors")
        check("episode row contains all required metrics",
              all(k in row for k in required_row_keys), str(row))
        check("episode metrics match NDJSON stream",
              row["steps"] == 2 and row["tool_calls"] == 2
              and row["prompt_tokens"] == 1750 and row["output_tokens"] == 250
              and row["tool_errors"] == 1 and row["stop_reason"] == "finished"
              and row["passed"] is False,  # binsearch starts broken and mock didn't fix it
              str(row))
        check("protocol stamp records driver='manvi' and anthropic provider/endpoint",
              proto.get("driver") == "manvi"
              and proto.get("env_api_provider") == "anthropic"
              and proto.get("env_api_endpoint") == "https://api.anthropic.com/v1/messages"
              and proto.get("env_local_runtime") is None,
              str(proto))
        check("summary.json reflects the episode and protocol",
              summary["n"] == 1 and summary["protocol"]["driver"] == "manvi",
              str(summary))
        check("API key is scrubbed and never appears in stored episode JSON",
              "sk-ant-test-secret-9999" not in ep_text
              and "gem-other-secret-8888" not in ep_text)

    # HTTP 402 refusal -> run.py exits ACCOUNT_REFUSED_RC (3) and writes no episode row
    refuse_bin = os.path.join(tmp, "fake-manvi-402")
    _write_fake_manvi(refuse_bin, """
import json, sys
print(json.dumps({"kind": "error", "text": "HTTP 402 Payment Required: credit balance is too low"}))
sys.exit(1)
""")
    p402 = subprocess.run(
        [sys.executable, os.path.join(HERE, "run.py"),
         "--driver", "manvi",
         "--manvi-bin", refuse_bin,
         "--model", "anthropic:claude-sonnet-4-6",
         "--config", "full",
         "--tasks", "binsearch",
         "--repeat", "1",
         "--tag", "e2e-402"],
        cwd=HERE, env=env, capture_output=True, text=True,
    )
    refuse_dir = os.path.join(results_dir, "anthropic_claude-sonnet-4-6__full__e2e-402")
    check("HTTP 402 causes run.py to exit ACCOUNT_REFUSED_RC (3)",
          p402.returncode == ACCOUNT_REFUSED_RC, f"got rc={p402.returncode}")
    check("HTTP 402 writes no poisoned episode file",
          not os.path.isfile(os.path.join(refuse_dir, "binsearch.rep0.json")))

    # grid.py aborts the whole grid on ACCOUNT_REFUSED_RC
    g402 = subprocess.run(
        [sys.executable, os.path.join(HERE, "grid.py"),
         "--driver", "manvi",
         "--manvi-bin", refuse_bin,
         "--models", "anthropic,xai",
         "--tasks", "binsearch",
         "--repeats", "1",
         "--tag", "grid-402"],
        cwd=HERE, env=env, capture_output=True, text=True,
    )
    check("grid.py aborts whole grid on ACCOUNT_REFUSED_RC",
          g402.returncode == 1 and "ABORTING GRID" in g402.stdout
          and "1 cell(s) not attempted" in g402.stdout,
          g402.stdout[-400:])

    # Direct ManviHarness verification of exit codes 0, 2, 3, 4, 5, 10, 11 and 401/403 refusals
    class _StubTask:
        instruction = "Fix the bug"
        def verify(self, sandbox):
            return True, "exit=0\nok"

    target_xai = resolve_target("xai:grok-4", environ={})
    check("MANVI_CONFIGS includes production full profile", "full" in MANVI_CONFIGS)
    for rc, want_stop in ((0, "finished"), (2, "max_steps"), (3, "output_cap"),
                          (4, "no_answer"), (5, "unfinished"),
                          (10, "verify_failed"), (11, "verify_not_run")):
        rc_bin = os.path.join(tmp, f"fake-rc-{rc}")
        _write_fake_manvi(rc_bin, f"""
import json, sys
print(json.dumps({{"kind": "session.start", "session_id": "s-{rc}"}}))
print(json.dumps({{"kind": "step.usage", "input_tokens": 100, "output_tokens": 20}}))
print(json.dumps({{"kind": "turn.usage", "input_tokens": 100, "output_tokens": 20}}))
sys.exit({rc})
""")
        h = ManviHarness(target_xai, "full", tmp, _StubTask(), manvi_bin=rc_bin,
                         max_steps=10, max_wall=30)
        res = h.run()
        check(f"ManviHarness exit {rc} -> stop_reason={want_stop}",
              res.stop_reason == want_stop and res.steps == 1 and res.output_tokens == 20,
              f"got {res.stop_reason}")

    for http_code in (401, 403):
        ref_bin = os.path.join(tmp, f"fake-http-{http_code}")
        _write_fake_manvi(ref_bin, f"""
import json, sys
print(json.dumps({{"kind": "error", "text": "HTTP {http_code}: access denied"}}))
sys.exit(1)
""")
        h = ManviHarness(target_xai, "full", tmp, _StubTask(), manvi_bin=ref_bin,
                         max_steps=10, max_wall=30)
        try:
            h.run()
            check(f"ManviHarness HTTP {http_code} raises AccountRefused", False, "did not raise")
        except AccountRefused as e:
            check(f"ManviHarness HTTP {http_code} raises AccountRefused",
                  str(http_code) in str(e), str(e))

# ---------------------------------------------------------------------------
# 7b. Security hardening: base_url validation, endpoint redaction, cred FD
# ---------------------------------------------------------------------------
print("security hardening: base_url, endpoint redaction, credential FD")

for bad_url in (
    "http://attacker.example.com/v1",
    "https://user:secret@proxy.example.com/v1",
    "ftp://proxy.example.com/v1",
):
    try:
        resolve_target("anthropic:claude-sonnet-4-6", base_url=bad_url)
        check(f"resolve_target rejects unsafe hosted base_url {bad_url!r}", False, "did not raise")
    except ValueError:
        check(f"resolve_target rejects unsafe hosted base_url {bad_url!r}", True)

for ok_url in (
    "https://proxy.example.com/v1",
    "http://127.0.0.1:9000/v1",
    "http://localhost:9000/v1",
):
    t_ok = resolve_target("anthropic:claude-sonnet-4-6", base_url=ok_url)
    check(f"resolve_target accepts safe hosted base_url {ok_url!r}", t_ok.endpoint == ok_url, t_ok.endpoint)

try:
    resolve_target("vllm:Qwen/Qwen2.5-Coder-32B-Instruct", base_url="http://user:pass@127.0.0.1:8000/v1")
    check("resolve_target rejects credential-bearing local base_url", False, "did not raise")
except ValueError:
    check("resolve_target rejects credential-bearing local base_url", True)

senv_redacted = serving_env(
    model="anthropic:claude-sonnet-4-6",
    base_url="https://user:topsecret@proxy.example.com:8443/v1?api_key=leak#frag",
)
check("serving_env strips userinfo/query/fragment from api_endpoint",
      senv_redacted["api_endpoint"] == "https://proxy.example.com:8443/v1",
      senv_redacted["api_endpoint"])

# --base-url rejected under --driver mh
mh_base_proc = subprocess.run(
    [sys.executable, os.path.join(HERE, "run.py"),
     "--driver", "mh", "--model", "qwen3.8:27b",
     "--base-url", "http://127.0.0.1:9999"],
    cwd=HERE, capture_output=True, text=True, timeout=30,
)
check("run.py rejects --base-url when --driver mh",
      mh_base_proc.returncode != 0 and "--base-url" in (mh_base_proc.stderr + mh_base_proc.stdout),
      (mh_base_proc.returncode, mh_base_proc.stderr))

# MANVI_CREDENTIAL_FD handoff when binary advertises accepts_credential_fd
if os.name == "posix":
    with tempfile.TemporaryDirectory() as tmp:
        fd_bin = os.path.join(tmp, "manvi-fd")
        with open(fd_bin, "w", encoding="utf-8") as fh:
            fh.write("""#!/usr/bin/env python3
import json, os, sys
if len(sys.argv) >= 2 and sys.argv[1] == "version":
    print(json.dumps({"version": "test", "accepts_credential_fd": 1}))
    sys.exit(0)
assert "ANTHROPIC_API_KEY" not in os.environ, "ANTHROPIC_API_KEY leaked into env"
fd = int(os.environ["MANVI_CREDENTIAL_FD"])
with os.fdopen(fd, "r", encoding="utf-8") as f:
    payload = json.load(f)
assert payload.get("ANTHROPIC_API_KEY") == "sk-ant-fd-handoff-999999", payload
print(json.dumps({"kind": "session.start", "session_id": "s-fd", "model": "claude-sonnet-4-6"}))
print(json.dumps({"kind": "turn.usage", "input_tokens": 10, "output_tokens": 5}))
sys.exit(0)
""")
        os.chmod(fd_bin, 0o755)
        old_ant = os.environ.get("ANTHROPIC_API_KEY")
        os.environ["ANTHROPIC_API_KEY"] = "sk-ant-fd-handoff-999999"
        try:
            t_ant_fd = resolve_target("anthropic:claude-sonnet-4-6")
            h_fd = ManviHarness(t_ant_fd, "full", tmp, _StubTask(), manvi_bin=fd_bin,
                                max_steps=10, max_wall=30)
            res_fd = h_fd.run()
            check("ManviHarness hands ANTHROPIC_API_KEY via MANVI_CREDENTIAL_FD",
                  res_fd.exit_code == 0 and res_fd.session_id == "s-fd",
                  (res_fd.exit_code, res_fd.errors))
        finally:
            if old_ant is None:
                os.environ.pop("ANTHROPIC_API_KEY", None)
            else:
                os.environ["ANTHROPIC_API_KEY"] = old_ant

# ---------------------------------------------------------------------------
# 8. Stdlib-only import verification across bench/
# ---------------------------------------------------------------------------
print("stdlib-only imports across bench/")

stdlib_names = set(sys.stdlib_module_names) | set(sys.builtin_module_names)
# Local top-level modules/packages that live inside bench/
local_bench_modules = set()
for entry in os.listdir(HERE):
    full = os.path.join(HERE, entry)
    if os.path.isdir(full) and not entry.startswith("."):
        local_bench_modules.add(entry)
    elif entry.endswith(".py"):
        local_bench_modules.add(entry[:-3])
# Also allow local modules inside subdirectories (e.g. batching/batching2/paper)
for sub in ("batching", "batching2", "paper", "mh"):
    sub_dir = os.path.join(HERE, sub)
    if os.path.isdir(sub_dir):
        for entry in os.listdir(sub_dir):
            if entry.endswith(".py"):
                local_bench_modules.add(entry[:-3])

third_party_imports = []
for dirpath, dirnames, filenames in os.walk(HERE):
    rel_dir = os.path.relpath(dirpath, HERE)
    # Exclude deliberately broken task fixtures, recorded results, and offline paper figure tools
    dirnames[:] = [d for d in dirnames if d not in ("tasks", "results", "paper", "__pycache__", ".work")]
    for fname in sorted(filenames):
        if not fname.endswith(".py"):
            continue
        fpath = os.path.join(dirpath, fname)
        with open(fpath, encoding="utf-8") as fh:
            tree = ast.parse(fh.read(), filename=fpath)
        for node in ast.walk(tree):
            if isinstance(node, ast.Import):
                for alias in node.names:
                    top = alias.name.split(".")[0]
                    if top not in stdlib_names and top not in local_bench_modules:
                        third_party_imports.append((os.path.join(rel_dir, fname), top))
            elif isinstance(node, ast.ImportFrom):
                if node.level and node.level > 0:
                    continue
                if node.module:
                    top = node.module.split(".")[0]
                    if top not in stdlib_names and top not in local_bench_modules:
                        third_party_imports.append((os.path.join(rel_dir, fname), top))

check("bench/ imports only Python standard library modules",
      third_party_imports == [], str(third_party_imports))

print()
print(f"{len(PASS)} passed, {len(FAIL)} failed")
if FAIL:
    sys.exit(1)
