#!/usr/bin/env python3
"""Unit tests for bench/compaction/ metrics, compare, and gate modules."""
import copy
import json
import os
import sys
import unittest

_HERE = os.path.dirname(os.path.abspath(__file__))
if _HERE not in sys.path:
    sys.path.insert(0, _HERE)

import compare  # noqa: E402
import gate  # noqa: E402
import metrics  # noqa: E402
import run as compaction_run  # noqa: E402


class TestMetricsAndGate(unittest.TestCase):
    def test_parse_ndjson_distinguishes_unreported_from_zero(self):
        ndjson = "\n".join([
            json.dumps({"kind": "session.start", "session_id": "sess-1"}),
            json.dumps({
                "kind": "step.usage",
                "input_tokens": 1000,
                "output_tokens": 50,
            }),
            json.dumps({
                "kind": "step.usage",
                "input_tokens": 1500,
                "output_tokens": 40,
                "cache_read_tokens": 0,
                "prompt_eval_ms": 120.0,
            }),
            json.dumps({
                "kind": "step.usage",
                "input_tokens": 2000,
                "output_tokens": 60,
                "cache_read_tokens": 1800,
                "prompt_eval_ms": 45.0,
                "prompt_tokens_per_second": 900.0,
                "output_tokens_per_second": 32.0,
            }),
            json.dumps({
                "kind": "diagnostic",
                "type": "context/tool_result_compacted",
                "data": {"from_bytes": 24000, "to_bytes": 1200},
            }),
        ])
        parsed = metrics.parse_ndjson_stream(ndjson)
        self.assertEqual(parsed["session_id"], "sess-1")
        self.assertEqual(parsed["compaction_count"], 1)
        self.assertEqual(parsed["overflow_count"], 0)
        # Step 0: unreported fields remain None
        self.assertIsNone(parsed["steps"][0]["cache_read_tokens"])
        self.assertIsNone(parsed["steps"][0]["cache_reuse_ratio"])
        self.assertIsNone(parsed["steps"][0]["prompt_eval_ms"])
        # Step 1: explicit zero cache_read_tokens stays 0 / 0.0 (not None)
        self.assertEqual(parsed["steps"][1]["cache_read_tokens"], 0)
        self.assertEqual(parsed["steps"][1]["cache_reuse_ratio"], 0.0)
        self.assertEqual(parsed["steps"][1]["prompt_eval_ms"], 120.0)
        # Step 2: positive cache_read_tokens
        self.assertEqual(parsed["steps"][2]["cache_read_tokens"], 1800)
        self.assertAlmostEqual(parsed["steps"][2]["cache_reuse_ratio"], 0.9)
        self.assertEqual(parsed["steps"][2]["prompt_eval_ms"], 45.0)

        summary = metrics.summarize_trial_telemetry(parsed, passed=True)
        self.assertIsNone(summary["cold_prefill_ms"])
        self.assertAlmostEqual(summary["warm_prefill_ms"], 82.5)
        self.assertIsNone(summary["warm_to_cold_prefill_ratio"])
        self.assertAlmostEqual(summary["warm_cache_reuse_ratio"], 0.45)
        self.assertTrue(summary["compacted"])
        self.assertTrue(summary["post_compaction_passed"])

    def test_compare_flags_missing_telemetry_as_unreported(self):
        rep = {
            "protocol": {
                "server_kind": "vllm",
                "model": "qwen3-27b",
                "seed": 0,
                "repeat": 2,
                "context_window": 8192,
                "manvi_commit": "abc1234",
            },
            "trials": [
                {
                    "task": "t1",
                    "repeat": 0,
                    "passed": True,
                    "compacted": True,
                    "compaction_count": 1,
                    "overflow_count": 0,
                    "warm_cache_reuse_ratio": None,
                    "cold_prefill_ms": None,
                    "warm_prefill_ms": None,
                    "warm_to_cold_prefill_ratio": None,
                    "telemetry_coverage": {
                        "total_steps": 3,
                        "cache_reported_steps": 0,
                        "timing_reported_steps": 0,
                        "cache_telemetry_missing": True,
                        "timing_telemetry_missing": True,
                    },
                }
            ],
        }
        rep["summary"] = metrics.summarize_report(rep["trials"], n_boot=200)
        rows = compare.build_comparison_rows([rep])
        self.assertEqual(
            compare._fmt_cell(rows[0]["warm_cache_reuse_ratio"], pct=True),
            "UNREPORTED",
        )
        table = compare.format_table(rows)
        header, _, data_row = table.splitlines()[:3]
        warm_cache_start = header.index("WarmCache")
        warm_ms_start = header.index("WarmMS")
        warm_cache_cell = data_row[warm_cache_start:warm_ms_start].strip()
        self.assertEqual(warm_cache_cell, "UNREPORTED")
        self.assertIn("missing telemetry", table)

    def test_build_manvi_env_strips_arbitrary_credentials(self):
        old_gh = os.environ.get("GH_TOKEN")
        old_custom = os.environ.get("CUSTOM_SECRET_TOKEN")
        os.environ["GH_TOKEN"] = "ghp_secret_value"
        os.environ["CUSTOM_SECRET_TOKEN"] = "super_secret"
        try:
            env = compaction_run.build_manvi_env(
                base_url="http://127.0.0.1:11434/v1",
                model="test-model",
                context_window=8192,
                max_output_tokens=512,
                temperature=0.0,
                seed=0,
                state_dir="/tmp/fake-state/state",
                user_config="/tmp/fake-state/user-config.yaml",
                home_dir="/tmp/fake-state",
            )
            self.assertNotIn("GH_TOKEN", env)
            self.assertNotIn("CUSTOM_SECRET_TOKEN", env)
            self.assertEqual(env["HOME"], "/tmp/fake-state")
            self.assertEqual(env["MANVI_LLM_PROVIDER_DEFAULT"], "local")
        finally:
            if old_gh is None:
                os.environ.pop("GH_TOKEN", None)
            else:
                os.environ["GH_TOKEN"] = old_gh
            if old_custom is None:
                os.environ.pop("CUSTOM_SECRET_TOKEN", None)
            else:
                os.environ["CUSTOM_SECRET_TOKEN"] = old_custom

    def test_gate_passes_identical_and_fails_on_regressions(self):
        trials = []
        for rep in range(3):
            trials.append({
                "task": "t1",
                "repeat": rep,
                "passed": True,
                "compacted": True,
                "compaction_count": 1,
                "overflow_count": 0,
                "warm_cache_reuse_ratio": 0.92,
                "cold_prefill_ms": 1200.0,
                "warm_prefill_ms": 50.0,
                "warm_to_cold_prefill_ratio": 50.0 / 1200.0,
            })
        baseline = {
            "protocol": {
                "server_kind": "ollama",
                "model": "qwen3",
                "context_window": 14336,
                "seed": 0,
                "temperature": 0.0,
                "tasks": ["t1"],
            },
            "trials": trials,
        }
        self.assertTrue(gate.evaluate_gate(baseline, copy.deepcopy(baseline), n_boot=200)["passed"])

        # Empty reports must fail closed
        empty_verdict = gate.evaluate_gate({"trials": []}, {"trials": []}, n_boot=200)
        self.assertFalse(empty_verdict["passed"])
        self.assertIn("report_completeness", empty_verdict["failures"])

        # Protocol mismatch must fail closed
        cand_proto = copy.deepcopy(baseline)
        cand_proto["protocol"]["model"] = "other-model"
        proto_verdict = gate.evaluate_gate(baseline, cand_proto, n_boot=200)
        self.assertFalse(proto_verdict["passed"])
        self.assertIn("protocol_match", proto_verdict["failures"])

        # Partial telemetry loss in one repeat must fail closed
        cand_partial = copy.deepcopy(baseline)
        cand_partial["trials"][0]["warm_cache_reuse_ratio"] = None
        partial_verdict = gate.evaluate_gate(baseline, cand_partial, n_boot=200)
        self.assertFalse(partial_verdict["passed"])
        self.assertIn("warm_cache_reuse_ratio", partial_verdict["failures"])

        cand_missing = copy.deepcopy(baseline)
        for t in cand_missing["trials"]:
            t["warm_cache_reuse_ratio"] = None
        verdict_missing = gate.evaluate_gate(baseline, cand_missing, n_boot=200)
        self.assertFalse(verdict_missing["passed"])
        self.assertIn("warm_cache_reuse_ratio", verdict_missing["failures"])

        cand_slow = copy.deepcopy(baseline)
        for t in cand_slow["trials"]:
            t["warm_prefill_ms"] = 400.0
            t["warm_to_cold_prefill_ratio"] = 400.0 / 1200.0
        verdict_slow = gate.evaluate_gate(baseline, cand_slow, n_boot=200)
        self.assertFalse(verdict_slow["passed"])
        self.assertIn("warm_prefill_ms", verdict_slow["failures"])


if __name__ == "__main__":
    unittest.main()
