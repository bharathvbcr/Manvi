"""Tests for shared tool_call_telemetry taxonomy, --strict-tool-decoding, and protocol stamping.

Runs without GPU, network, or live model server.
"""
import io
import json
import os
import sys
import tempfile
from contextlib import redirect_stdout

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import run as runner  # noqa: E402
from mh import tools as toolmod  # noqa: E402
from mh.bench import load_tasks  # noqa: E402
from mh.checks import FAIL, PASS, check  # noqa: E402
from mh.harness import Config, Harness  # noqa: E402
from mh.model import Client, Reply, _coerce_args, _extract_tool_calls  # noqa: E402
from mh.pool import PROTOCOL_KEYS, protocol_drift  # noqa: E402
from mh.runtime import (build_summary, protocol_block, protocol_diff,  # noqa: E402
                        write_episode)
from mh.telemetry import (aggregate_tool_call_telemetry,  # noqa: E402
                          empty_tool_call_telemetry, tool_call_rates)

print("1. model.py non-strict vs strict decoding telemetry")
# Non-strict mode: <tool_call> regex fallback + _raw coercion recorded in telemetry.
tel_ns = empty_tool_call_telemetry()
calls_ns = _extract_tool_calls(
    {"content": '<tool_call>{"name": "read_file", "arguments": "not-json"}</tool_call>'},
    strict=False, telemetry=tel_ns)
check("non-strict <tool_call> fallback extracts call and repairs _raw args",
      len(calls_ns) == 1 and calls_ns[0]["name"] == "read_file"
      and calls_ns[0]["args"] == {"_raw": "not-json"}
      and tel_ns["fallback_parses"] == 1
      and tel_ns["fallback_formats"].get("tool_call_tag") == 1
      and tel_ns["arguments_repaired"] == 1,
      f"calls={calls_ns} tel={tel_ns}")

# Non-strict mode: raw JSON content fallback recorded in telemetry.
tel_raw = empty_tool_call_telemetry()
calls_raw = _extract_tool_calls(
    {"content": '{"name": "read_file", "arguments": {"path": "a.py"}}'},
    strict=False, telemetry=tel_raw)
check("non-strict raw JSON content fallback extracts call and records format",
      len(calls_raw) == 1 and tel_raw["fallback_parses"] == 1
      and tel_raw["fallback_formats"].get("raw_json_content") == 1
      and tel_raw["arguments_repaired"] == 0,
      f"calls={calls_raw} tel={tel_raw}")

# Non-strict mode: nameless native call -> malformed; double-encoded -> repaired; normal JSON string -> clean.
tel_dbl = empty_tool_call_telemetry()
calls_dbl = _extract_tool_calls(
    {"tool_calls": [
        {"id": "c0", "function": {"name": "", "arguments": "{}"}},
        {"id": "c1", "function": {"name": "read_file", "arguments": json.dumps(json.dumps({"path": "a.py"}))}},
        {"id": "c2", "function": {"name": "read_file", "arguments": json.dumps({"path": "b.py"})}},
    ]},
    strict=False, telemetry=tel_dbl)
check("non-strict counts nameless call as malformed, double-encoded as repaired, normal JSON string as clean",
      len(calls_dbl) == 2 and tel_dbl["malformed_calls"] == 1
      and tel_dbl["malformed_reasons"].get("missing_name") == 1
      and tel_dbl["arguments_repaired"] == 1,
      f"calls={calls_dbl} tel={tel_dbl}")

# Backward-compatible _coerce_args still works identically.
check("_coerce_args backward compatible for invalid JSON",
      _coerce_args("bare-value") == {"_raw": "bare-value"})

# Strict mode: disables <tool_call> regex fallback, raw JSON fallback, and _raw/double-encoded coercion.
tel_s1 = empty_tool_call_telemetry()
calls_s1 = _extract_tool_calls(
    {"content": '<tool_call>{"name": "read_file", "arguments": {"path": "a.py"}}</tool_call>'},
    strict=True, telemetry=tel_s1)
check("strict mode rejects <tool_call> fallback as malformed",
      calls_s1 == [] and tel_s1["malformed_calls"] == 1
      and tel_s1["fallback_parses"] == 0
      and tel_s1["malformed_reasons"].get("fallback_tool_call_tag_rejected") == 1,
      f"calls={calls_s1} tel={tel_s1}")

tel_s2 = empty_tool_call_telemetry()
calls_s2 = _extract_tool_calls(
    {"content": '{"name": "read_file", "arguments": {"path": "a.py"}}'},
    strict=True, telemetry=tel_s2)
check("strict mode rejects raw JSON content fallback as malformed",
      calls_s2 == [] and tel_s2["malformed_calls"] == 1
      and tel_s2["fallback_parses"] == 0
      and tel_s2["malformed_reasons"].get("fallback_raw_json_rejected") == 1,
      f"calls={calls_s2} tel={tel_s2}")

tel_s3 = empty_tool_call_telemetry()
calls_s3 = _extract_tool_calls(
    {"tool_calls": [
        {"id": "c1", "function": {"name": "read_file", "arguments": "not-json"}},
        {"id": "c2", "function": {"name": "read_file", "arguments": json.dumps(json.dumps({"path": "a.py"}))}},
        {"id": "c3", "function": {"name": "read_file", "arguments": json.dumps({"path": "ok.py"})}},
    ]},
    strict=True, telemetry=tel_s3)
check("strict mode rejects _raw and double-encoded args while accepting valid native JSON args",
      len(calls_s3) == 1 and calls_s3[0]["args"] == {"path": "ok.py"}
      and tel_s3["malformed_calls"] == 2 and tel_s3["arguments_repaired"] == 0
      and tel_s3["malformed_reasons"].get("invalid_json_args") == 1
      and tel_s3["malformed_reasons"].get("double_encoded_args") == 1,
      f"calls={calls_s3} tel={tel_s3}")

# Client stores strict_tool_decoding flag.
c_default = Client("qwen3:8b")
c_strict = Client("qwen3:8b", strict_tool_decoding=True)
check("Client defaults strict_tool_decoding to False and honours True",
      c_default.strict_tool_decoding is False and c_strict.strict_tool_decoding is True)

print("2. Harness dispatch classification and strict-mode malformed error surfacing")
task = load_tasks(["binsearch"])[0]
with tempfile.TemporaryDirectory() as tmp:
    class _StrictRejectClient:
        options = {}
        strict_tool_decoding = True

        def __init__(self):
            self.turn = 0

        def chat(self, msgs, tools=None):
            self.turn += 1
            if self.turn == 1:
                dec = empty_tool_call_telemetry()
                calls = _extract_tool_calls(
                    {"content": '<tool_call>{"name": "read_file", "arguments": {"path": "a.py"}}</tool_call>'},
                    strict=True, telemetry=dec)
                return Reply(content="", reasoning="", tool_calls=calls, raw={},
                             prompt_tokens=10, output_tokens=5, latency_s=0.01,
                             done_reason="stop", decoding=dec)
            return Reply(content="done", reasoning="", tool_calls=[], raw={},
                         prompt_tokens=10, output_tokens=5, latency_s=0.01,
                         done_reason="stop")

    sb_strict = os.path.join(tmp, "s1")
    task.materialise(sb_strict)
    strict_res = Harness(_StrictRejectClient(), Config(name="strict"), sb_strict, task).run()
    check("strict Harness turns rejected fallback into explicit tool_errors and malformed_calls",
          strict_res.tool_calls == 0
          and strict_res.tool_call_telemetry["malformed_calls"] == 1
          and strict_res.tool_call_telemetry["fallback_parses"] == 0
          and len(strict_res.tool_errors) == 1
          and "malformed tool call" in strict_res.tool_errors[0],
          f"tc={strict_res.tool_calls} tel={strict_res.tool_call_telemetry} errs={strict_res.tool_errors}")

    class _DispatchTaxClient:
        options = {}
        strict_tool_decoding = False

        def __init__(self):
            self.turn = 0

        def chat(self, msgs, tools=None):
            self.turn += 1
            if self.turn == 1:
                return Reply(
                    content="", reasoning="",
                    tool_calls=[
                        {"id": "c1", "name": "read_file", "args": {"path": "x.py"}},
                        {"id": "c2", "name": "no_such_tool", "args": {}},
                        {"id": "c3", "name": "run_shell", "args": ["not-a-dict"]},
                        {"id": "c4", "name": "run_shell", "args": {"bad_kw": 1}},
                    ],
                    raw={}, prompt_tokens=10, output_tokens=5, latency_s=0.01, done_reason="stop")
            return Reply(content="done", reasoning="", tool_calls=[], raw={},
                         prompt_tokens=10, output_tokens=5, latency_s=0.01, done_reason="stop")

    sb_disp = os.path.join(tmp, "s2")
    task.materialise(sb_disp)
    disp_res = Harness(_DispatchTaxClient(), Config(name="no-nativetools", nativetools=False),
                       sb_disp, task).run()
    check("Harness classifies disabled, unknown, invalid_arg, and execution dispatch errors while keeping flat tool_errors",
          len(disp_res.tool_errors) == 4
          and disp_res.tool_call_telemetry["disabled_tool_errors"] == 1
          and disp_res.tool_call_telemetry["unknown_tool_errors"] == 1
          and disp_res.tool_call_telemetry["invalid_arg_errors"] == 1
          and disp_res.tool_call_telemetry["execution_errors"] == 1,
          f"errs={disp_res.tool_errors} tel={disp_res.tool_call_telemetry}")

print("3. protocol_block, protocol_drift, build_summary, and run.py --strict-tool-decoding")
p_def = protocol_block(0, 1800, False, 32768, 4096, 0.6, True,
                       env={"node": "h", "ollama_version": "0.6.1"})
p_str = protocol_block(0, 1800, False, 32768, 4096, 0.6, True,
                       env={"node": "h", "ollama_version": "0.6.1"},
                       strict_tool_decoding=True)
p_leg = {k: v for k, v in p_def.items()
         if k not in ("strict_tool_decoding", "protocol_schema_version")}
check("strict_tool_decoding is in PROTOCOL_KEYS", "strict_tool_decoding" in PROTOCOL_KEYS)
check("protocol_block defaults strict_tool_decoding to False and stamps True when enabled",
      p_def["strict_tool_decoding"] is False and p_str["strict_tool_decoding"] is True)
check("strict vs non-strict triggers drift in both protocol_drift and protocol_diff",
      protocol_drift(p_def, p_str) == ["strict_tool_decoding"]
      and protocol_diff(p_def, p_str) == ["strict_tool_decoding"])
check("legacy stamp without strict_tool_decoding agrees with default False and drifts against True",
      protocol_drift(p_leg, p_def) == [] and protocol_diff(p_leg, p_def) == []
      and protocol_drift(p_leg, p_str) == ["strict_tool_decoding"]
      and protocol_diff(p_leg, p_str) == ["strict_tool_decoding"])

with tempfile.TemporaryDirectory() as tmp:
    write_episode(tmp, "alpha", 0, {
        "model": "m", "config": {"name": "full"}, "task": "alpha",
        "protocol": p_str, "run": {"tag": "t"},
        "row": {"task": "alpha", "rep": 0, "passed": True, "tool_calls": 3, "tool_errors": 1,
                "wall_s": 1.0, "prompt_tokens": 10, "output_tokens": 5,
                "tool_call_telemetry": {"malformed_calls": 1, "fallback_parses": 0, "arguments_repaired": 0}},
    })
    s_built = build_summary(tmp, "m", {"name": "full"}, protocol=p_str)
    check("build_summary aggregates tool_call_telemetry and per-call rates",
          s_built["tool_call_telemetry"]["malformed_calls"] == 1
          and abs(s_built["malformed_rate_per_call"] - 0.25) < 1e-9
          and s_built["protocol"]["strict_tool_decoding"] is True,
          f"summary={s_built.get('tool_call_telemetry')} rate={s_built.get('malformed_rate_per_call')}")

# Verify bench/run.py --strict-tool-decoding propagates flag to Client and stamps protocol.
with tempfile.TemporaryDirectory() as tmp:
    seen_client_kwargs = {}

    class _StubClient:
        ACCEPTS_SEED = True

        def __init__(self, model, **kwargs):
            seen_client_kwargs.update(kwargs)
            self.options = {}
            self.strict_tool_decoding = bool(kwargs.get("strict_tool_decoding", False))

    class _StubRes:
        def __init__(self):
            self.passed = True
            self.finished = True
            self.stop_reason = "finished"
            self.steps = 1
            self.tool_calls = 1
            self.wall_s = 0.1
            self.model_latency_s = 0.05
            self.prompt_tokens = 10
            self.output_tokens = 5
            self.tool_errors = ["malformed tool call (fallback_tool_call_tag_rejected)"]
            self.infra_errors = []
            self.errors = list(self.tool_errors)
            self.tool_call_telemetry = empty_tool_call_telemetry()
            self.tool_call_telemetry["malformed_calls"] = 1
            self.peak_prompt_tokens = 10
            self.eval_duration_ns = 0
            self.prompt_eval_duration_ns = 0
            self.verify_output = "ok"
            self.events = []

    class _StubHarness:
        def __init__(self, client, cfg, sandbox, task_obj, log_dir=None):
            self.client = client

        def run(self):
            return _StubRes()

    class _StubTask:
        name = "alpha"

        def materialise(self, dst):
            os.makedirs(dst, exist_ok=True)

    saved = (runner.RESULTS, runner.WORK, runner.Client, runner.Harness,
             runner.load_tasks, runner.ensure_sole_tenant, runner.require_containment,
             runner.resolve_local_endpoint,
             sys.argv, os.environ.get(toolmod.UNCONTAINED_ENV))
    try:
        runner.RESULTS = tmp
        runner.WORK = os.path.join(tmp, ".work")
        runner.Client = _StubClient
        runner.Harness = _StubHarness
        runner.load_tasks = lambda names=None: [_StubTask()]
        runner.ensure_sole_tenant = lambda *a, **kw: []
        runner.require_containment = lambda: "off"
        runner.resolve_local_endpoint = lambda *a, **kw: ("ollama", "http://127.0.0.1:11434", "0.32.13")
        sys.argv = ["run.py", "--model", "m", "--tag", "strict-e2e",
                    "--tasks", "alpha", "--strict-tool-decoding"]
        buf = io.StringIO()
        with redirect_stdout(buf):
            runner.main()
    finally:
        (runner.RESULTS, runner.WORK, runner.Client, runner.Harness,
         runner.load_tasks, runner.ensure_sole_tenant, runner.require_containment,
         runner.resolve_local_endpoint,
         sys.argv, prev_unc) = saved
        if prev_unc is None:
            os.environ.pop(toolmod.UNCONTAINED_ENV, None)
        else:
            os.environ[toolmod.UNCONTAINED_ENV] = prev_unc

    ep_path = os.path.join(tmp, "m__full__strict-e2e", "alpha.rep0.json")
    ep_doc = json.load(open(ep_path))
    check("run.py --strict-tool-decoding propagates strict_tool_decoding=True to Client",
          seen_client_kwargs.get("strict_tool_decoding") is True, str(seen_client_kwargs))
    check("run.py --strict-tool-decoding stamps episode protocol and row tool_call_telemetry",
          ep_doc["protocol"]["strict_tool_decoding"] is True
          and ep_doc["protocol"]["protocol_schema_version"] == 4
          and ep_doc["protocol"]["repeat_count"] == 1
          and isinstance(ep_doc["protocol"]["task_set_digest"], str)
          and len(ep_doc["protocol"]["task_set_digest"]) == 64
          and ep_doc["row"]["tool_call_telemetry"]["malformed_calls"] == 1
          and ep_doc["row"]["tool_errors"] == 1,
          f"proto={ep_doc.get('protocol')} row={ep_doc.get('row')}")

# Legacy rows with 0 tool_calls and 0 malformed_calls produce None rates cleanly.
agg_empty = aggregate_tool_call_telemetry([{"task": "a", "rep": 0, "passed": True}])
rates_empty = tool_call_rates(0, agg_empty)
check("empty/legacy rows with 0 calls yield None per-call rates",
      rates_empty["malformed_rate_per_call"] is None
      and rates_empty["fallback_rate_per_call"] is None
      and rates_empty["repair_rate_per_call"] is None)

# Versioned stamps fail closed in protocol_diff when strict_tool_decoding or v4 keys are omitted.
from mh.pool import PROTOCOL_SCHEMA_VERSION, task_set_digest  # noqa: E402
_ver_full = {k: None for k in PROTOCOL_KEYS}
_ver_full.update(p_def)
_ver_full["protocol_schema_version"] = PROTOCOL_SCHEMA_VERSION
_ver_full["task_set_digest"] = task_set_digest(["alpha", "beta"])
_ver_full["repeat_count"] = 2
_ver_no_strict = {k: v for k, v in _ver_full.items() if k != "strict_tool_decoding"}
check("protocol_diff flags missing strict_tool_decoding on versioned stamps",
      "strict_tool_decoding" in protocol_diff(_ver_no_strict, _ver_full)
      and "strict_tool_decoding" in protocol_diff(_ver_no_strict, dict(_ver_no_strict)),
      f"{protocol_diff(_ver_no_strict, _ver_full)}")
_ver_narrow = dict(_ver_full, task_set_digest=task_set_digest(["alpha"]))
_ver_shrunk = dict(_ver_full, repeat_count=1)
check("protocol_diff and protocol_drift flag narrowed task_set_digest and shrunk repeat_count",
      protocol_drift(_ver_full, _ver_narrow) == ["task_set_digest"]
      and protocol_diff(_ver_full, _ver_narrow) == ["task_set_digest"]
      and protocol_drift(_ver_full, _ver_shrunk) == ["repeat_count"]
      and protocol_diff(_ver_full, _ver_shrunk) == ["repeat_count"],
      f"narrow={protocol_drift(_ver_full, _ver_narrow)} shrunk={protocol_drift(_ver_full, _ver_shrunk)}")

print(f"{len(PASS)} passed, {len(FAIL)} failed")
if FAIL:
    sys.exit(1)
