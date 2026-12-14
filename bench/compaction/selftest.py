#!/usr/bin/env python3
"""Self-test for bench/compaction/.

Verifies:
  1. Every task starts broken (hidden tests fail on setup/).
  2. Every task passes its reference solution (reference/ overlaid on setup/).
  3. Driving the real compiled `manvi run --json` binary against an in-process
     local OpenAI-compatible SSE server with `--repeat 3 --seed 0` under a
     small context window (8192) triggers `context/tool_result_compacted`
     diagnostic events, streams per-step cache/prefill telemetry, and passes
     all post-compaction hidden tests.
  4. The regression gate exits 0 on an unchanged baseline and exits non-zero
     when injected with degraded cache-hit, prefill-latency, or pass-rate data.
"""
import argparse
import copy
import http.server
import json
import os
import shutil
import socketserver
import sys
import tempfile
import threading

_HERE = os.path.dirname(os.path.abspath(__file__))
if _HERE not in sys.path:
    sys.path.insert(0, _HERE)

import gate  # noqa: E402
from run import (  # noqa: E402
    _copy_tree,
    discover_tasks,
    ensure_manvi_binary,
    prepare_isolated_workspace,
    run_benchmark,
    run_hidden_test,
)


def _find_tool(tools, candidates):
    names = []
    for t in tools or []:
        fn = t.get("function") if isinstance(t, dict) else None
        if isinstance(fn, dict) and fn.get("name"):
            names.append(fn["name"])
    for cand in candidates:
        for n in names:
            if cand in n:
                return n
    return names[0] if names else candidates[0]


def _match_task(messages, tasks):
    blob = json.dumps(messages)
    for t in tasks:
        if t["inspect_command"] in blob or t["target_file"] in blob:
            return t
    return tasks[0]


def _make_mock_server(tasks):
    ref_contents = {}
    for t in tasks:
        ref_path = os.path.join(t["dir"], "reference", t["target_file"])
        with open(ref_path, encoding="utf-8") as f:
            ref_contents[t["name"]] = f.read()

    class Handler(http.server.BaseHTTPRequestHandler):
        def log_message(self, format, *args):  # noqa: A002
            pass

        def do_GET(self):
            if self.path.rstrip("/").endswith("/models"):
                payload = {
                    "object": "list",
                    "data": [{"id": "mock-local-27b", "object": "model"}],
                }
                body = json.dumps(payload).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
                return
            self.send_response(404)
            self.end_headers()

        def do_POST(self):
            length = int(self.headers.get("Content-Length", "0"))
            raw = self.rfile.read(length)
            req = json.loads(raw.decode("utf-8"))
            messages = req.get("messages") or []
            tools = req.get("tools") or []
            task = _match_task(messages, tasks)

            msg_blob = json.dumps(messages)
            if "call_write_3" in msg_blob:
                step = 4
            elif "call_read_2" in msg_blob:
                step = 3
            elif "call_inspect_1" in msg_blob:
                step = 2
            else:
                step = 1
            prompt_tokens = max(500, len(raw) // 4)

            if step == 1:
                tool_name = _find_tool(
                    tools, ["run_command", "exec", "shell", "bash"]
                )
                args_json = json.dumps({"command": task["inspect_command"]})
                frames = [
                    {
                        "choices": [{
                            "delta": {
                                "tool_calls": [{
                                    "index": 0,
                                    "id": "call_inspect_1",
                                    "type": "function",
                                    "function": {"name": tool_name, "arguments": args_json},
                                }]
                            }
                        }]
                    },
                    {
                        "choices": [{"finish_reason": "tool_calls"}],
                        "usage": {
                            "prompt_tokens": prompt_tokens,
                            "completion_tokens": 24,
                            "prompt_tokens_details": {"cached_tokens": 0},
                        },
                        "timings": {
                            "prompt_ms": 1200.0,
                            "prompt_per_second": 48.0,
                            "predicted_per_second": 30.5,
                        },
                    },
                ]
            elif step == 2:
                tool_name = _find_tool(tools, ["read_file", "read"])
                args_json = json.dumps({"path": task["target_file"]})
                cached = int(prompt_tokens * 0.90)
                frames = [
                    {
                        "choices": [{
                            "delta": {
                                "tool_calls": [{
                                    "index": 0,
                                    "id": "call_read_2",
                                    "type": "function",
                                    "function": {"name": tool_name, "arguments": args_json},
                                }]
                            }
                        }]
                    },
                    {
                        "choices": [{"finish_reason": "tool_calls"}],
                        "usage": {
                            "prompt_tokens": prompt_tokens,
                            "completion_tokens": 18,
                            "prompt_tokens_details": {"cached_tokens": cached},
                        },
                        "timings": {
                            "prompt_ms": 52.0,
                            "prompt_per_second": 920.0,
                            "predicted_per_second": 31.5,
                        },
                    },
                ]
            elif step == 3:
                tool_name = _find_tool(tools, ["write_file"])
                args_json = json.dumps({
                    "path": task["target_file"],
                    "content": ref_contents[task["name"]],
                })
                cached = int(prompt_tokens * 0.92)
                frames = [
                    {
                        "choices": [{
                            "delta": {
                                "tool_calls": [{
                                    "index": 0,
                                    "id": "call_write_3",
                                    "type": "function",
                                    "function": {"name": tool_name, "arguments": args_json},
                                }]
                            }
                        }]
                    },
                    {
                        "choices": [{"finish_reason": "tool_calls"}],
                        "usage": {
                            "prompt_tokens": prompt_tokens,
                            "completion_tokens": 110,
                            "prompt_tokens_details": {"cached_tokens": cached},
                        },
                        "timings": {
                            "prompt_ms": 48.0,
                            "prompt_per_second": 960.0,
                            "predicted_per_second": 32.0,
                        },
                    },
                ]
            else:
                cached = int(prompt_tokens * 0.95)
                frames = [
                    {"choices": [{"delta": {"content": "Applied fix after inspecting output."}}]},
                    {
                        "choices": [{"finish_reason": "stop"}],
                        "usage": {
                            "prompt_tokens": prompt_tokens,
                            "completion_tokens": 12,
                            "prompt_tokens_details": {"cached_tokens": cached},
                        },
                        "timings": {
                            "prompt_ms": 42.0,
                            "prompt_per_second": 1020.0,
                            "predicted_per_second": 34.0,
                        },
                    },
                ]

            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Cache-Control", "no-cache")
            self.end_headers()
            for fr in frames:
                line = f"data: {json.dumps(fr)}\n\n".encode("utf-8")
                self.wfile.write(line)
            self.wfile.write(b"data: [DONE]\n\n")
            self.wfile.flush()

    class ThreadedTCPServer(socketserver.ThreadingMixIn, http.server.HTTPServer):
        daemon_threads = True

    srv = ThreadedTCPServer(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=srv.serve_forever, daemon=True)
    thread.start()
    return srv


def validate_tasks(tasks):
    print("== 1. Validating task suite (broken setup + passing reference) ==")
    for task in tasks:
        work = prepare_isolated_workspace(task)
        try:
            ok_broken, out_broken = run_hidden_test(task, work)
            if ok_broken:
                raise AssertionError(
                    f"task {task['name']} passed hidden tests before any fix!\n{out_broken}"
                )
            _copy_tree(os.path.join(task["dir"], "reference"), work)
            ok_ref, out_ref = run_hidden_test(task, work)
            if not ok_ref:
                raise AssertionError(
                    f"task {task['name']} reference solution failed hidden tests!\n{out_ref}"
                )
            print(f"  [OK] {task['name']}: setup fails, reference passes")
        finally:
            shutil.rmtree(work, ignore_errors=True)


def validate_live_compaction_and_gate(tasks, manvi_bin):
    print("== 2. Running real manvi binary (--repeat 3 --seed 0) against local mock server ==")
    srv = _make_mock_server(tasks)
    base_url = f"http://127.0.0.1:{srv.server_address[1]}/v1"
    try:
        report = run_benchmark(
            server_kind="openai-compatible",
            base_url=base_url,
            model="mock-local-27b",
            context_window=14336,
            max_output_tokens=1024,
            repeat=3,
            seed=0,
            temperature=0.0,
            max_steps=16,
            timeout_str="2m",
            manvi_bin=manvi_bin,
        )
    finally:
        srv.shutdown()
        srv.server_close()

    trials = report["trials"]
    assert len(trials) == len(tasks) * 3, f"expected {len(tasks) * 3} trials, got {len(trials)}"
    for tr in trials:
        if tr["compaction_count"] < 1:
            raise AssertionError(
                f"trial {tr['task']} rep={tr['repeat']} did not trigger compaction "
                f"(steps={len(tr['steps'])}, exit_code={tr['exit_code']})"
            )
        if not tr["passed"] or not tr["post_compaction_passed"]:
            raise AssertionError(
                f"trial {tr['task']} rep={tr['repeat']} failed hidden tests: {tr['verify_output']}"
            )
        if tr["warm_cache_reuse_ratio"] is None or tr["warm_cache_reuse_ratio"] < 0.8:
            raise AssertionError(
                f"trial {tr['task']} rep={tr['repeat']} unexpected warm_cache_reuse_ratio={tr['warm_cache_reuse_ratio']}"
            )
        if tr["warm_to_cold_prefill_ratio"] is None or tr["warm_to_cold_prefill_ratio"] > 0.2:
            raise AssertionError(
                f"trial {tr['task']} rep={tr['repeat']} unexpected warm_to_cold_prefill_ratio={tr['warm_to_cold_prefill_ratio']}"
            )
    print(
        f"  [OK] {len(trials)} trials passed; total compactions={report['summary']['total_compactions']}, "
        f"warm_cache={report['summary']['warm_cache_reuse_ratio']['mean']:.3f}, "
        f"warm/cold={report['summary']['warm_to_cold_prefill_ratio']['mean']:.3f}x"
    )

    print("== 3. Validating regression gate (unchanged=0, degraded!=0) ==")
    tmp_dir = tempfile.mkdtemp(prefix="manvi-gate-selftest-")
    try:
        base_path = os.path.join(tmp_dir, "baseline.json")
        with open(base_path, "w", encoding="utf-8") as f:
            json.dump(report, f, indent=2)

        rc_same = gate.main(["--baseline", base_path, "--candidate", base_path])
        if rc_same != 0:
            raise AssertionError(f"gate exited {rc_same} on unchanged baseline, want 0")

        # Inject degraded cache-hit report
        degraded_cache = copy.deepcopy(report)
        for tr in degraded_cache["trials"]:
            tr["warm_cache_reuse_ratio"] = 0.20
        cache_path = os.path.join(tmp_dir, "degraded_cache.json")
        with open(cache_path, "w", encoding="utf-8") as f:
            json.dump(degraded_cache, f)
        rc_cache = gate.main(["--baseline", base_path, "--candidate", cache_path])
        if rc_cache == 0:
            raise AssertionError("gate exited 0 on degraded cache-hit report, want non-zero")

        # Inject degraded pass-rate report
        degraded_pass = copy.deepcopy(report)
        for tr in degraded_pass["trials"]:
            tr["passed"] = False
            tr["post_compaction_passed"] = False
        pass_path = os.path.join(tmp_dir, "degraded_pass.json")
        with open(pass_path, "w", encoding="utf-8") as f:
            json.dump(degraded_pass, f)
        rc_pass = gate.main(["--baseline", base_path, "--candidate", pass_path])
        if rc_pass == 0:
            raise AssertionError("gate exited 0 on degraded pass-rate report, want non-zero")

        # Inject degraded prefill latency report
        degraded_lat = copy.deepcopy(report)
        for tr in degraded_lat["trials"]:
            tr["warm_prefill_ms"] = 950.0
            tr["warm_to_cold_prefill_ratio"] = 0.79
        lat_path = os.path.join(tmp_dir, "degraded_latency.json")
        with open(lat_path, "w", encoding="utf-8") as f:
            json.dump(degraded_lat, f)
        rc_lat = gate.main(["--baseline", base_path, "--candidate", lat_path])
        if rc_lat == 0:
            raise AssertionError("gate exited 0 on degraded prefill-latency report, want non-zero")

        print("  [OK] gate exited 0 on unchanged baseline and non-zero on all 3 regressions")
    finally:
        shutil.rmtree(tmp_dir, ignore_errors=True)


def main(argv=None):
    ap = argparse.ArgumentParser(description="Self-test bench/compaction suite and gate.")
    ap.add_argument("--manvi-bin", default="", help="Optional path to prebuilt manvi binary.")
    args = ap.parse_args(argv)

    tasks = discover_tasks()
    if not tasks:
        raise RuntimeError("no tasks found under bench/compaction/tasks/")
    validate_tasks(tasks)

    own_dir = None
    manvi_bin = args.manvi_bin or None
    if not manvi_bin:
        own_dir = tempfile.mkdtemp(prefix="manvi-selftest-bin-")
        manvi_bin = ensure_manvi_binary(build_dir=own_dir)
    try:
        validate_live_compaction_and_gate(tasks, manvi_bin)
    finally:
        if own_dir:
            shutil.rmtree(own_dir, ignore_errors=True)

    print("SELFTEST PASSED")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
