#!/usr/bin/env python3
"""Unit tests for bench/external/manvi_tb_agent.py and NDJSON telemetry import.

Stdlib-only; verifies:
- Exit code 11 (verify_not_run) maps to failure_mode="none" with
  stop_reason="verify_not_run" in both map_exit_code() and perform_task().
- parse_manvi_ndjson() emits structured tool_call_telemetry from run.summary,
  diagnostic (tool/malformed, tool/malformed_recovery, llm/decoding_compensated),
  and call_fallback_* tool.start/tool.result events without double-counting.
- bench/import_external.py populates row["tool_call_telemetry"] and summary
  tool_call_telemetry from trajectory.json and from sibling manvi_stdout.ndjson,
  and bench/compare.py propagates it into comparison.json.
"""

import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

BENCH_DIR = Path(__file__).resolve().parent.parent
if str(BENCH_DIR) not in sys.path:
    sys.path.insert(0, str(BENCH_DIR))

from external.manvi_tb_agent import (  # noqa: E402
    MANVI_EXIT_CODES,
    ManviTerminalBenchAgent,
    map_exit_code,
    parse_manvi_ndjson,
)
from import_external import import_terminal_bench_run  # noqa: E402


class _StubSession:
    def __init__(self, exit_code: int, stdout: str) -> None:
        self.exit_code = exit_code
        self.stdout = stdout

    def exec_command(self, cmd, input_text, env, timeout):
        return {
            "exit_code": self.exit_code,
            "stdout": self.stdout,
            "stderr": "",
            "timed_out": False,
        }


class TestManviTerminalBenchAgent(unittest.TestCase):
    def test_exit_code_11_maps_to_none_and_verify_not_run(self) -> None:
        self.assertEqual(MANVI_EXIT_CODES[11], ("none", "verify_not_run"))
        self.assertEqual(map_exit_code(11), ("none", "verify_not_run"))

        ndjson = "\n".join([
            json.dumps({"kind": "session.start", "session_id": "s-11", "model": "qwen2.5-coder:7b"}),
            json.dumps({"kind": "turn.usage", "input_tokens": 300, "output_tokens": 50}),
        ])
        with tempfile.TemporaryDirectory() as tmp:
            log_dir = Path(tmp) / "logs"
            agent = ManviTerminalBenchAgent(model_name="qwen2.5-coder:7b")
            res = agent.perform_task("create hello.txt", session=_StubSession(11, ndjson), logging_dir=log_dir)
            self.assertEqual(res.exit_code, 11)
            self.assertEqual(str(res.failure_mode), "none")
            self.assertEqual(res.stop_reason, "verify_not_run")

            traj = json.loads((log_dir / "trajectory.json").read_text(encoding="utf-8"))
            self.assertEqual(traj["failure_mode"], "none")
            self.assertEqual(traj["stop_reason"], "verify_not_run")

    def test_parse_ndjson_extracts_fallback_and_malformed_telemetry(self) -> None:
        ndjson = "\n".join([
            json.dumps({"kind": "session.start", "session_id": "s-tel", "model": "qwen2.5-coder:7b"}),
            json.dumps({"kind": "tool.start", "call_id": "call_fallback_s_t1_s1_1", "tool": "read_file", "arguments": {"path": "a.py"}}),
            json.dumps({"kind": "tool.result", "call_id": "call_fallback_s_t1_s1_1", "tool": "read_file", "is_error": False, "text": "ok"}),
            json.dumps({"kind": "tool.start", "call_id": "call_fallback_s_t1_s2_1", "tool": "run_shell", "arguments": {"command": "ls"}}),
            json.dumps({"kind": "tool.result", "call_id": "call_fallback_s_t1_s2_1", "tool": "run_shell", "is_error": False, "text": "a.py"}),
            json.dumps({"kind": "diagnostic", "type": "tool/malformed", "data": {"tool": "edit_file", "reason": "bad_json"}}),
            json.dumps({"kind": "diagnostic", "type": "tool/malformed_recovery", "data": {"action": "narrow_tool_surface"}}),
            json.dumps({
                "kind": "diagnostic",
                "type": "llm/decoding_compensated",
                "data": {"fallback_format": "hermes", "arguments_repaired": True},
            }),
            json.dumps({
                "kind": "run.summary",
                "schema_version": 1,
                "steps": 2,
                "tool_calls": 2,
                "tool_errors": 0,
                "malformed_calls": 1,
                "malformed_reasons": {"bad_json": 1},
                "tool_surface_narrowed": True,
                "fallback_parses": 2,
                "fallback_formats": {"hermes": 2},
                "arguments_repaired": 1,
            }),
        ])
        parsed = parse_manvi_ndjson(ndjson)
        tel = parsed["tool_call_telemetry"]
        self.assertEqual(tel["fallback_parses"], 2)
        self.assertEqual(tel["fallback_formats"], {"hermes": 2})
        self.assertEqual(tel["malformed_calls"], 1)
        self.assertEqual(tel["malformed_reasons"], {"bad_json": 1})
        self.assertEqual(tel["arguments_repaired"], 1)
        self.assertTrue(tel["tool_surface_narrowed"])
        self.assertFalse(tel["malformed_exhausted"])

    def test_parse_ndjson_fallback_call_ids_without_run_summary(self) -> None:
        # Simulates an older manvi binary or truncated stream that omitted run.summary
        # and llm/decoding_compensated diagnostics, leaving only call_fallback_* IDs.
        ndjson = "\n".join([
            json.dumps({"kind": "tool.start", "call_id": "call_fallback_1", "tool": "read_file", "arguments": {"path": "x"}}),
            json.dumps({"kind": "tool.result", "call_id": "call_fallback_1", "tool": "read_file", "is_error": False, "text": "ok"}),
            json.dumps({"kind": "tool.result", "call_id": "call_fallback_2", "tool": "run_shell", "is_error": True, "text": "err"}),
        ])
        parsed = parse_manvi_ndjson(ndjson)
        tel = parsed["tool_call_telemetry"]
        # call_fallback_1 appeared in both tool.start and tool.result -> counted once.
        self.assertEqual(tel["fallback_parses"], 2)
        self.assertEqual(tel["malformed_calls"], 0)

    def test_import_external_and_compare_propagate_ndjson_telemetry(self) -> None:
        ndjson = "\n".join([
            json.dumps({"kind": "session.start", "session_id": "s-imp", "model": "qwen2.5-coder:7b"}),
            json.dumps({"kind": "tool.start", "call_id": "call_fallback_1", "tool": "read_file", "arguments": {"path": "a.py"}}),
            json.dumps({"kind": "tool.result", "call_id": "call_fallback_1", "tool": "read_file", "is_error": False, "text": "ok"}),
            json.dumps({"kind": "diagnostic", "type": "tool/malformed", "data": {"tool": "write_file", "reason": "bad_json"}}),
            json.dumps({"kind": "turn.usage", "input_tokens": 500, "output_tokens": 80}),
        ])
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            tb_dir = tmp_path / "tb-manvi"
            results_root = tmp_path / "mh-results"

            trial_name = "ext-t1.1-of-1.2026-12-20__00-00-00"
            tdir = tb_dir / "ext-t1" / trial_name
            logs_dir = tdir / "agent-logs"
            logs_dir.mkdir(parents=True, exist_ok=True)
            # Write only manvi_stdout.ndjson (and a legacy trajectory.json without tool_call_telemetry)
            (logs_dir / "manvi_stdout.ndjson").write_text(ndjson + "\n", encoding="utf-8")
            (logs_dir / "trajectory.json").write_text(
                json.dumps({"stop_reason": "verify_not_run", "steps_count": 1, "tool_calls": 1, "tool_errors": 0}),
                encoding="utf-8",
            )
            (tb_dir / "results.json").write_text(
                json.dumps({
                    "suite": "terminal-bench",
                    "suite_version": "0.2.18",
                    "dataset_name": "terminal-bench",
                    "dataset_version": "tb-tel-split",
                    "agent_name": "manvi",
                    "agent_version": "0.1.0",
                    "model_name": "qwen2.5-coder:7b",
                    "results": [{
                        "task_id": "ext-t1",
                        "trial_name": trial_name,
                        "is_resolved": True,
                        "failure_mode": "none",
                        "stop_reason": "verify_not_run",
                        "exit_code": 11,
                        "total_input_tokens": 500,
                        "total_output_tokens": 80,
                        "steps": 1,
                        "tool_calls": 1,
                        "tool_errors": 0,
                        "wall_s": 4.2,
                        "rep": 0,
                    }],
                }),
                encoding="utf-8",
            )

            _cell_dir, summary = import_terminal_bench_run(
                input_dirs=[tb_dir],
                results_dir=results_root,
                tag="tb-tel-check",
                harness="manvi",
                provider="local-vllm",
                endpoint="http://127.0.0.1:8000/v1",
            )
            row = summary["rows"][0]
            self.assertEqual(row["stop_reason"], "verify_not_run")
            self.assertEqual(row["tool_call_telemetry"]["fallback_parses"], 1)
            self.assertEqual(row["tool_call_telemetry"]["malformed_calls"], 1)
            self.assertEqual(row["tool_call_telemetry"]["malformed_reasons"], {"bad_json": 1})
            self.assertEqual(summary["tool_call_telemetry"]["fallback_parses"], 1)
            self.assertEqual(summary["tool_call_telemetry"]["malformed_calls"], 1)

            cmp_out = tmp_path / "comparison.json"
            env = dict(os.environ, MH_RESULTS=str(results_root))
            proc = subprocess.run(
                [
                    sys.executable,
                    str(BENCH_DIR / "compare.py"),
                    "--tag", "tb-tel-check",
                    "--reference-config", "manvi",
                    "--no-coverage-audit",
                    "--json-out", str(cmp_out),
                ],
                capture_output=True,
                text=True,
                env=env,
                cwd=str(BENCH_DIR),
            )
            self.assertEqual(proc.returncode, 0, proc.stderr)
            cmp_doc = json.loads(cmp_out.read_text(encoding="utf-8"))
            cell_key = "qwen2.5-coder:7b|manvi"
            cell_tel = cmp_doc["cells"][cell_key]["tool_call_telemetry"]
            self.assertEqual(cell_tel["fallback_parses"], 1)
            self.assertEqual(cell_tel["malformed_calls"], 1)


if __name__ == "__main__":
    # verify.sh reads how many checks ran from the last line.
    result = unittest.main(exit=False).result
    failed = len(result.failures) + len(result.errors)
    print(f"\n{result.testsRun - failed - len(result.skipped)} passed, {failed} failed")
    sys.exit(0 if result.wasSuccessful() else 1)
