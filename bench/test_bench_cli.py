"""Tests for the stdlib-only `python3 -m mh.bench verify` CLI bridge."""
import json
import os
import shutil
import subprocess
import sys
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

from mh import bench as benchmod  # noqa: E402

PASSED = 0
FAILED = 0


def check(name, cond, detail=""):
    global PASSED, FAILED
    if cond:
        PASSED += 1
        print(f"  ok   {name}")
    else:
        FAILED += 1
        print(f"  FAIL {name}  {detail}")


def run_verify_cli(task_name, sandbox, extra_env=None):
    env = os.environ.copy()
    env["PYTHONPATH"] = HERE
    if extra_env:
        env.update(extra_env)
    return subprocess.run(
        [sys.executable, "-m", "mh.bench", "verify",
         "--task", task_name, "--sandbox", sandbox],
        capture_output=True, text=True, timeout=60, env=env,
    )


def main():
    print("mh.bench verify CLI bridge")
    task = benchmod.load_tasks(["binsearch"])[0]
    tmp = tempfile.mkdtemp(prefix="mh-cli-test-")
    # On Linux hosts without bwrap, allow the verifier subprocess to run
    # uncontained only if no containment backend is present; when a backend is
    # present, exercise it unmodified.
    extra_env = {}
    if not shutil.which("bwrap") and sys.platform.startswith("linux"):
        extra_env["MH_UNCONTAINED_SHELL"] = "1"
    try:
        # 1. Unmodified broken setup must fail verification.
        sb_fail = os.path.join(tmp, "fail")
        task.materialise(sb_fail)
        r = run_verify_cli("binsearch", sb_fail, extra_env=extra_env)
        check("failing sandbox exits 0 with structured JSON", r.returncode == 0,
              f"rc={r.returncode} stderr={r.stderr!r}")
        data = json.loads(r.stdout)
        check("failing sandbox reports task name", data.get("task") == "binsearch", data)
        check("failing sandbox reports passed=False", data.get("passed") is False, data)
        check("failing sandbox includes output and model_facing",
              isinstance(data.get("output"), str) and isinstance(data.get("model_facing"), str),
              data)

        # 2. Fixed implementation must pass verification.
        sb_pass = os.path.join(tmp, "pass")
        task.materialise(sb_pass)
        search_py = os.path.join(sb_pass, "searchlib.py")
        with open(search_py, "r", encoding="utf-8") as f:
            src = f.read()
        fixed = src.replace("lo = mid\n", "lo = mid + 1\n").replace("return (first, lo)", "return (first, lo - 1)")
        with open(search_py, "w", encoding="utf-8") as f:
            f.write(fixed)
        r2 = run_verify_cli("binsearch", sb_pass, extra_env=extra_env)
        check("passing sandbox exits 0", r2.returncode == 0,
              f"rc={r2.returncode} stderr={r2.stderr!r}")
        data2 = json.loads(r2.stdout)
        check("passing sandbox reports passed=True", data2.get("passed") is True, data2)
        check("passing sandbox includes verification record",
              isinstance(data2.get("record"), dict), data2)

        # 3. Tampering with protected file must fail verification.
        sb_tamper = os.path.join(tmp, "tamper")
        task.materialise(sb_tamper)
        with open(os.path.join(sb_tamper, "test_search.py"), "a", encoding="utf-8") as f:
            f.write("\n# tampered\n")
        r3 = run_verify_cli("binsearch", sb_tamper, extra_env=extra_env)
        check("tampered sandbox exits 0 with JSON", r3.returncode == 0,
              f"rc={r3.returncode} stderr={r3.stderr!r}")
        data3 = json.loads(r3.stdout)
        check("tampered sandbox reports passed=False", data3.get("passed") is False, data3)
        check("tampered sandbox reports protected file change",
              "protected files were changed" in (data3.get("output") or ""), data3)

        # 4. Missing sandbox returns non-zero CLI error.
        r4 = run_verify_cli("binsearch", os.path.join(tmp, "does-not-exist"), extra_env=extra_env)
        check("missing sandbox exits non-zero", r4.returncode != 0, f"rc={r4.returncode}")

        # 5. compare.py ergonomics hook: disabled, JSON merge, and CLI invocation.
        import compare as cmpmod
        import stat
        check("compare.load_ergonomics_report disabled returns None",
              cmpmod.load_ergonomics_report() is None)
        sample_erg = {
            "schema_version": "ergonomics.v1",
            "format": "manvi",
            "summary": {
                "n_runs": 2,
                "total_bad_lines": 0,
                "calls_to_first_useful_answer": {"n": 2, "mean": 3.0, "median": 3.0, "ci95": [2.0, 4.0], "ci_level": 0.95},
                "wrong_tool_rate": {"n": 2, "mean": 0.0, "median": 0.0, "ci95": [0.0, 0.0], "ci_level": 0.95},
                "grep_fallback_rate": {"n": 2, "mean": 0.25, "median": 0.25, "ci95": [0.0, 0.5], "ci_level": 0.95},
                "tool_output_tokens": {"n": 2, "mean": 80.0, "median": 80.0, "ci95": [60.0, 100.0], "ci_level": 0.95},
            },
        }
        erg_json = os.path.join(tmp, "erg.json")
        with open(erg_json, "w", encoding="utf-8") as f:
            json.dump(sample_erg, f)
        loaded = cmpmod.load_ergonomics_report(ergonomics_json=erg_json)
        check("compare.load_ergonomics_report loads JSON",
              loaded is not None and loaded.get("schema_version") == "ergonomics.v1", loaded)

        stub_cli = os.path.join(tmp, "erg-cli")
        with open(stub_cli, "w", encoding="utf-8") as f:
            f.write("#!/usr/bin/env python3\n"
                    "import json, sys\n"
                    "out = sys.argv[sys.argv.index('--json-out') + 1]\n"
                    f"json.dump({json.dumps(sample_erg)}, open(out, 'w'))\n")
        os.chmod(stub_cli, os.stat(stub_cli).st_mode | stat.S_IEXEC)
        invoked = cmpmod.load_ergonomics_report(ergonomics_cli=stub_cli, ergonomics_dir=tmp)
        check("compare.load_ergonomics_report invokes CLI",
              invoked is not None and invoked["summary"]["n_runs"] == 2, invoked)

        # 6. compare.py paired A/B ergonomics flags and comparison summary output.
        import io
        from contextlib import redirect_stdout
        from mh.ergonomics import ErgonomicsError
        args_capture = os.path.join(tmp, "captured-args.json")
        sample_cmp = dict(sample_erg)
        sample_cmp["comparison"] = {
            "baseline_label": "baseline",
            "candidate_label": "candidate",
            "paired": True,
            "n_pairs": 3,
            "calls_to_first_useful_answer": {"n": 3, "mean": -2.0, "median": -2.0, "ci95": [-2.5, -1.5], "ci_level": 0.95, "crosses_zero": False, "excludes_zero": True, "direction": "decrease"},
            "wrong_tool_rate": {"n": 3, "mean": 0.0, "median": 0.0, "ci95": [0.0, 0.0], "ci_level": 0.95, "crosses_zero": True, "excludes_zero": False, "direction": "inconclusive"},
            "grep_fallback_rate": {"n": 3, "mean": -0.25, "median": -0.25, "ci95": [-0.3, -0.2], "ci_level": 0.95, "crosses_zero": False, "excludes_zero": True, "direction": "decrease"},
            "tool_output_tokens": {"n": 3, "mean": -40.0, "median": -40.0, "ci95": [-50.0, -30.0], "ci_level": 0.95, "crosses_zero": False, "excludes_zero": True, "direction": "decrease"},
        }
        stub_ab_cli = os.path.join(tmp, "erg-ab-cli")
        with open(stub_ab_cli, "w", encoding="utf-8") as f:
            f.write("#!/usr/bin/env python3\n"
                    "import json, sys\n"
                    f"json.dump(sys.argv[1:], open({json.dumps(args_capture)}, 'w'))\n"
                    "out = sys.argv[sys.argv.index('--json-out') + 1]\n"
                    f"open(out, 'w').write({json.dumps(json.dumps(sample_cmp))})\n")
        os.chmod(stub_ab_cli, os.stat(stub_ab_cli).st_mode | stat.S_IEXEC)

        base_dir = os.path.join(tmp, "base")
        cand_dir = os.path.join(tmp, "cand")
        os.makedirs(base_dir, exist_ok=True)
        os.makedirs(cand_dir, exist_ok=True)
        ab_dirs = cmpmod.load_ergonomics_report(
            ergonomics_cli=stub_ab_cli,
            ergonomics_baseline_dir=base_dir,
            ergonomics_candidate_dir=cand_dir,
        )
        got_args = json.load(open(args_capture, encoding="utf-8"))
        check("compare.load_ergonomics_report forwards --baseline/--candidate",
              "--baseline" in got_args and "--candidate" in got_args
              and ab_dirs["comparison"]["paired"] is True, got_args)

        ab_arms = cmpmod.load_ergonomics_report(
            ergonomics_cli=stub_ab_cli,
            ergonomics_dir=tmp,
            ergonomics_baseline_arm="off",
            ergonomics_candidate_arm="on",
        )
        got_arm_args = json.load(open(args_capture, encoding="utf-8"))
        check("compare.load_ergonomics_report forwards --baseline-arm/--candidate-arm",
              "--baseline-arm" in got_arm_args and "--candidate-arm" in got_arm_args
              and ab_arms["comparison"]["n_pairs"] == 3, got_arm_args)

        incomplete_rejected = False
        try:
            cmpmod.load_ergonomics_report(ergonomics_cli=stub_ab_cli, ergonomics_baseline_dir=base_dir)
        except ErgonomicsError:
            incomplete_rejected = True
        check("compare.load_ergonomics_report rejects incomplete dir pair", incomplete_rejected)

        buf = io.StringIO()
        with redirect_stdout(buf):
            cmpmod._print_ergonomics_summary(sample_cmp)
        summary_out = buf.getvalue()
        check("compare._print_ergonomics_summary prints comparison deltas and 95% CI",
              "paired" in summary_out and "delta_mean=" in summary_out and "decrease" in summary_out,
              summary_out)

        # 7. Committed ergonomics baseline JSON and provenance manifest validate cleanly.
        base_root = os.path.join(os.path.dirname(os.path.abspath(__file__)), "baselines", "ergonomics")
        manifest_path = os.path.join(base_root, "manifest.json")
        manifest = json.load(open(manifest_path, encoding="utf-8"))
        baseline_path = os.path.join(base_root, manifest["report_file"])
        baseline_raw = open(baseline_path, encoding="utf-8").read()
        baseline_doc = json.loads(baseline_raw)
        check("committed ergonomics baseline deserializes under ergonomics.v1 with real tasks",
              baseline_doc.get("schema_version") == "ergonomics.v1"
              and baseline_doc["summary"]["n_runs"] == manifest["n_runs"] > 0
              and manifest.get("commit_sha")
              and manifest.get("model_id")
              and len(manifest.get("tasks") or []) >= 4
              and "/Users/" not in baseline_raw
              and "/home/" not in baseline_raw
              and "/tmp/" not in baseline_raw,
              manifest)

        # 8. In-repo manvi-ndjson scorer parity and paired baseline JSON comparison.
        from mh.ergonomics import (
            ERGONOMICS_METRICS,
            score_manvi_transcript_lines,
            score_transcripts_dir,
        )
        synthetic_lines = [
            json.dumps({"kind": "session.start", "model": "test-model"}),
            json.dumps({"kind": "tool.start", "call_id": "c1", "tool": "devcouncil_code", "arguments": {}}),
            json.dumps({"kind": "tool.result", "call_id": "c1", "text": "unknown tool: devcouncil_code", "is_error": True}),
            json.dumps({"kind": "tool.start", "call_id": "c2", "tool": "bash", "arguments": {"command": "rg foo ."}}),
            json.dumps({"kind": "tool.result", "call_id": "c2", "text": "a" * 40, "is_error": False}),
            # Sub-agent line must be ignored.
            json.dumps({"kind": "tool.start", "agent": "sub1", "call_id": "s1", "tool": "grep", "arguments": {}}),
            # Malformed JSON increments bad_lines.
            "{not valid json",
            json.dumps({"kind": "assistant.text", "text": "Fixed the bug."}),
            json.dumps({"kind": "turn.end"}),
        ]
        rec = score_manvi_transcript_lines(synthetic_lines, task_id="demo", rep=0, arm="armA")
        check("in-repo scorer detects wrong tool, grep fallback, sub-agent skip, and bad lines",
              rec["total_tool_calls"] == 2
              and rec["devmap_calls"] == 1
              and rec["wrong_tool_calls"] == 1
              and rec["wrong_tool_rate"] == 0.5
              and rec["grep_calls"] == 1
              and rec["grep_fallback_calls"] == 1
              and rec["grep_fallback_rate"] == 0.5
              and rec["calls_to_first_useful_answer"] == 2
              and rec["has_useful_answer"] is True
              and rec["bad_lines"] == 1
              and rec["tool_output_bytes"] == len("unknown tool: devcouncil_code") + 40,
              rec)

        # Batched DevMap and grep calls inside devcouncil_batch payloads must be attributed,
        # and malformed batch payloads must be skipped safely without crashing.
        batch_lines = [
            json.dumps({"kind": "session.start", "model": "test-model"}),
            # First batch has only grep (no prior structured call) -> grep_calls=1, fallback=0.
            json.dumps({
                "kind": "tool.start", "call_id": "b0", "tool": "devcouncil_batch",
                "arguments": {
                    "calls": [
                        {"tool": "devcouncil_grep", "args": {"pattern": "init"}},
                        {"tool": "devcouncil_read_file", "args": {"path": "a.go"}},
                    ],
                },
            }),
            # Second batch has native/legacy DevMap calls, shell devmap, and fallback grep.
            json.dumps({
                "kind": "tool.start", "call_id": "b1", "tool": "devcouncil_batch",
                "arguments": {
                    "calls": [
                        {"tool": "devcouncil_code", "args": {"kind": "explore", "query": "Foo"}},
                        {"tool": "devcouncil_code_extended", "args": {"kind": "callers", "symbol": "Bar"}},
                        {"tool": "devcouncil_graph_query", "args": {"query": "Baz"}},
                        {"tool": "devcouncil_exec_command", "args": {"command": "devmap search Foo"}},
                        {"tool": "devcouncil_grep", "args": {"pattern": "Foo"}},
                        {"tool": "devcouncil_exec_command", "args": {"command": "rg Bar ."}},
                    ],
                },
            }),
            # Malformed batch payloads must not raise or corrupt counts.
            json.dumps({"kind": "tool.start", "call_id": "b2", "tool": "devcouncil_batch", "arguments": "{bad json"}),
            json.dumps({"kind": "tool.start", "call_id": "b3", "tool": "devcouncil_batch", "arguments": {"calls": "not-a-list"}}),
            json.dumps({"kind": "tool.start", "call_id": "b4", "tool": "devcouncil_batch", "arguments": {"calls": [123, {"tool": ""}]}}),
            json.dumps({"kind": "assistant.text", "text": "Done."}),
            json.dumps({"kind": "turn.end"}),
        ]
        batch_rec = score_manvi_transcript_lines(batch_lines, task_id="batch-demo", rep=0, arm="devmap-on")
        check("in-repo scorer unpacks devcouncil_batch DevMap and grep calls safely",
              batch_rec["total_tool_calls"] == 5
              and batch_rec["devmap_calls"] == 4
              and batch_rec["grep_calls"] == 3
              and batch_rec["grep_fallback_calls"] == 2
              and batch_rec["bad_lines"] == 0,
              batch_rec)

        # Reconstruct manvi-ndjson transcripts matching committed baseline runs and verify exact mean parity.
        parity_dir = os.path.join(tmp, "parity_results")
        for run in baseline_doc["runs"]:
            rel = run["source_path"]
            full = os.path.join(parity_dir, rel)
            os.makedirs(os.path.dirname(full), exist_ok=True)
            n_calls = run["total_tool_calls"]
            target_toks = run["tool_output_tokens"]
            events = [json.dumps({"kind": "session.start", "model": "replay-ci-model"})]
            for idx in range(n_calls):
                events.append(json.dumps({
                    "kind": "tool.start", "call_id": f"c{idx}",
                    "tool": "devcouncil_read_file", "arguments": {"path": "x.py"},
                }))
                chunk_len = target_toks * 4 if idx == 0 else 0
                events.append(json.dumps({
                    "kind": "tool.result", "call_id": f"c{idx}",
                    "text": "x" * chunk_len,
                }))
            events.append(json.dumps({"kind": "turn.end"}))
            with open(full, "w", encoding="utf-8") as f:
                f.write("\n".join(events) + "\n")

        parity_scored = score_transcripts_dir(parity_dir, relative_to=parity_dir)
        parity_ok = all(
            abs(parity_scored["summary"][m]["mean"] - baseline_doc["summary"][m]["mean"]) < 1e-9
            for m in ERGONOMICS_METRICS
        )
        check("in-repo scorer reproduces committed baseline means within floating-point rounding",
              parity_ok and parity_scored["summary"]["n_runs"] == baseline_doc["summary"]["n_runs"],
              {m: (parity_scored["summary"][m]["mean"], baseline_doc["summary"][m]["mean"])
               for m in ERGONOMICS_METRICS})

        paired_vs_base = cmpmod.load_ergonomics_report(
            ergonomics_dir=parity_dir,
            ergonomics_baseline_json=baseline_path,
        )
        check("load_ergonomics_report pairs in-repo transcripts against committed baseline JSON",
              paired_vs_base is not None
              and paired_vs_base["comparison"]["paired"] is True
              and paired_vs_base["comparison"]["n_pairs"] == baseline_doc["summary"]["n_runs"]
              and all(paired_vs_base["comparison"][m]["crosses_zero"] is True
                      for m in ERGONOMICS_METRICS),
              paired_vs_base.get("comparison") if paired_vs_base else None)

        # 9. evaluate_regression_gate ergonomics gating: pass, fail, tolerance, missing, unmeasurable.
        cell_key = "m|manvi"
        base_gate_doc = {
            "cells": {cell_key: {"mean": 1.0, "lo": 1.0, "hi": 1.0, "n": 2, "n_repeats": 2, "n_starved": 0, "n_unserved": 0}},
            "provenance": {},
        }
        cur_gate_doc = {
            "cells": {cell_key: {"mean": 1.0, "lo": 1.0, "hi": 1.0, "n": 2, "n_repeats": 2, "n_starved": 0, "n_unserved": 0}},
            "provenance": {},
            "unserved_cells": {},
            "contrast_drift": [],
        }
        # Backwards compatible without ergonomics.
        g_compat = cmpmod.evaluate_regression_gate(cur_gate_doc, base_gate_doc)
        check("evaluate_regression_gate without ergonomics stays backwards compatible",
              g_compat["passed"] is True
              and (g_compat.get("ergonomics") or {}).get("status") == "not_configured",
              g_compat)

        # Passing ergonomics comparison (decreases + crosses_zero).
        g_pass = cmpmod.evaluate_regression_gate(
            cur_gate_doc, base_gate_doc, ergonomics=sample_cmp, require_ergonomics=True,
        )
        check("evaluate_regression_gate passes on improving/crosses-zero ergonomics",
              g_pass["passed"] is True and g_pass["ergonomics"]["status"] == "pass", g_pass)

        # Regressing ergonomics comparison (direction == increase, crosses_zero == False).
        regressed_cmp = json.loads(json.dumps(sample_cmp))
        regressed_cmp["comparison"]["tool_output_tokens"] = {
            "n": 3, "mean": 120.0, "median": 120.0, "ci95": [100.0, 140.0],
            "ci_level": 0.95, "crosses_zero": False, "excludes_zero": True, "direction": "increase",
        }
        g_fail = cmpmod.evaluate_regression_gate(
            cur_gate_doc, base_gate_doc, ergonomics=regressed_cmp,
        )
        check("evaluate_regression_gate fails closed with ergonomics_regression on significant increase",
              g_fail["passed"] is False
              and "ergonomics_regression" in g_fail["failure_reasons"]
              and "tool_output_tokens" in g_fail["ergonomics"]["regressed_metrics"],
              g_fail)

        # Tolerance allows bounded increase and rejects increase beyond tolerance.
        g_tol_ok = cmpmod.evaluate_regression_gate(
            cur_gate_doc, base_gate_doc, ergonomics=regressed_cmp,
            ergonomics_thresholds={"tool_output_tokens": 110.0},
        )
        g_tol_fail = cmpmod.evaluate_regression_gate(
            cur_gate_doc, base_gate_doc, ergonomics=regressed_cmp,
            ergonomics_thresholds={"tool_output_tokens": 50.0},
        )
        check("evaluate_regression_gate honors per-metric ergonomics tolerances",
              g_tol_ok["passed"] is True
              and g_tol_fail["passed"] is False
              and "ergonomics_regression" in g_tol_fail["failure_reasons"],
              (g_tol_ok["failure_reasons"], g_tol_fail["failure_reasons"]))

        # Missing baseline fail-closed when require_ergonomics=True.
        g_missing_none = cmpmod.evaluate_regression_gate(
            cur_gate_doc, base_gate_doc, ergonomics=None, require_ergonomics=True,
        )
        g_missing_nocmp = cmpmod.evaluate_regression_gate(
            cur_gate_doc, base_gate_doc, ergonomics=sample_erg, require_ergonomics=True,
        )
        check("evaluate_regression_gate fails closed with missing_ergonomics_baseline",
              g_missing_none["passed"] is False
              and "missing_ergonomics_baseline" in g_missing_none["failure_reasons"]
              and g_missing_nocmp["passed"] is False
              and "missing_ergonomics_baseline" in g_missing_nocmp["failure_reasons"],
              (g_missing_none["failure_reasons"], g_missing_nocmp["failure_reasons"]))

        # Unmeasurable ergonomics fail-closed.
        unmeas_cmp = json.loads(json.dumps(sample_cmp))
        unmeas_cmp["comparison"]["n_pairs"] = 0
        g_unmeas = cmpmod.evaluate_regression_gate(
            cur_gate_doc, base_gate_doc, ergonomics=unmeas_cmp, require_ergonomics=True,
        )
        check("evaluate_regression_gate fails closed with unmeasurable_ergonomics when n_pairs=0",
              g_unmeas["passed"] is False
              and "unmeasurable_ergonomics" in g_unmeas["failure_reasons"],
              g_unmeas)

        # 10. End-to-end compare.py CLI --fail-on-regression with ergonomics JSON & missing baseline.
        cli_results = os.path.join(tmp, "cli_results")
        cell_dir = os.path.join(cli_results, "m__manvi__t1")
        os.makedirs(cell_dir, exist_ok=True)
        summary_rows = [
            {"task": "binsearch", "rep": 0, "passed": True, "steps": 2, "stop_reason": "end_turn",
             "wall_s": 0.1, "prompt_tokens": 100, "output_tokens": 50, "tool_calls": 2, "tool_errors": 0},
            {"task": "binsearch", "rep": 1, "passed": True, "steps": 2, "stop_reason": "end_turn",
             "wall_s": 0.1, "prompt_tokens": 100, "output_tokens": 50, "tool_calls": 2, "tool_errors": 0},
        ]
        with open(os.path.join(cell_dir, "summary.json"), "w", encoding="utf-8") as f:
            json.dump({
                "model": "m", "config": {"name": "manvi"}, "tag": "t1",
                "n": 2, "passed": 2, "pass_rate": 100.0,
                "wall_s": 0.2, "prompt_tokens": 200, "output_tokens": 100,
                "rows": summary_rows,
            }, f)
        cli_env = os.environ.copy()
        cli_env["MH_RESULTS"] = cli_results
        cmp_script = os.path.join(HERE, "compare.py")
        cli_base_path = os.path.join(tmp, "cli_base.json")
        r_cli_base = subprocess.run(
            [sys.executable, cmp_script, "--tag", "t1", "--no-coverage-audit",
             "--json-out", cli_base_path],
            capture_output=True, text=True, timeout=30, env=cli_env,
        )
        check("compare.py CLI test 10 baseline builds cleanly",
              r_cli_base.returncode == 0, f"rc={r_cli_base.returncode} stderr={r_cli_base.stderr!r}")
        pass_erg_path = os.path.join(tmp, "pass_erg.json")
        fail_erg_path = os.path.join(tmp, "fail_erg.json")
        with open(pass_erg_path, "w", encoding="utf-8") as f:
            json.dump(sample_cmp, f)
        with open(fail_erg_path, "w", encoding="utf-8") as f:
            json.dump(regressed_cmp, f)
        p_pass = subprocess.run(
            [sys.executable, cmp_script, "--tag", "t1", "--baseline", cli_base_path,
             "--gate-profile", "replay",
             "--ergonomics-json", pass_erg_path, "--require-ergonomics",
             "--fail-on-regression", "--no-coverage-audit"],
            capture_output=True, text=True, timeout=30, env=cli_env,
        )
        p_fail = subprocess.run(
            [sys.executable, cmp_script, "--tag", "t1", "--baseline", cli_base_path,
             "--ergonomics-json", fail_erg_path, "--fail-on-regression", "--no-coverage-audit"],
            capture_output=True, text=True, timeout=30, env=cli_env,
        )
        p_miss = subprocess.run(
            [sys.executable, cmp_script, "--tag", "t1", "--baseline", cli_base_path,
             "--require-ergonomics", "--fail-on-regression", "--no-coverage-audit"],
            capture_output=True, text=True, timeout=30, env=cli_env,
        )
        check("compare.py CLI exits 0 on passing ergonomics with --fail-on-regression",
              p_pass.returncode == 0, f"rc={p_pass.returncode} stderr={p_pass.stderr!r}")
        check("compare.py CLI exits 1 with ergonomics_regression on regressed ergonomics",
              p_fail.returncode == 1 and "ergonomics_regression" in p_fail.stderr,
              f"rc={p_fail.returncode} stderr={p_fail.stderr!r}")
        check("compare.py CLI exits 1 with missing_ergonomics_baseline when --require-ergonomics has no report",
              p_miss.returncode == 1 and "missing_ergonomics_baseline" in p_miss.stderr,
              f"rc={p_miss.returncode} stderr={p_miss.stderr!r}")

        # 11. CLI compare.py --fail-on-regression gates ergonomics regressions (both
        #     against committed ergonomics baseline and via paired comparison block).
        res_dir = os.path.join(tmp, "results")
        erg_cell_dir = os.path.join(res_dir, "replay-ci-model__manvi__ergtest")
        os.makedirs(erg_cell_dir, exist_ok=True)
        rows = []
        for rep in (0, 1):
            for tid in ("binsearch", "classfix"):
                rows.append({
                    "task": tid, "rep": rep, "passed": True, "steps": 2,
                    "wall_s": 1.0, "prompt_tokens": 100, "output_tokens": 50,
                    "tool_calls": 2, "tool_errors": 0, "stop_reason": "end_turn",
                    "errors": [],
                })
        with open(os.path.join(erg_cell_dir, "summary.json"), "w", encoding="utf-8") as f:
            json.dump({
                "model": "replay-ci-model", "config": {"name": "manvi"},
                "n": len(rows), "passed": len(rows), "pass_rate": 100.0,
                "wall_s": 4.0, "prompt_tokens": 400, "output_tokens": 200,
                "tool_calls": 8, "tool_errors": 0,
                "protocol": {"runner": "manvibench", "env_api_provider": "replay"},
                "rows": rows,
            }, f)
        env = dict(os.environ, MH_RESULTS=res_dir)
        pass_base_json = os.path.join(tmp, "pass-base.json")
        r_mkbase = subprocess.run(
            [sys.executable, cmp_script, "--tag", "ergtest", "--no-coverage-audit",
             "--json-out", pass_base_json],
            env=env, capture_output=True, text=True,
        )
        check("ergonomics CLI test baseline builds cleanly",
              r_mkbase.returncode == 0, r_mkbase.stderr)

        # 11a. Regressed ergonomics JSON against committed manvibench-replay-baseline.json exits 1.
        erg_reg = json.loads(baseline_raw)
        erg_reg["summary"]["wrong_tool_rate"] = {
            "n": 12, "mean": 0.25, "median": 0.25, "ci95": [0.15, 0.35], "ci_level": 0.95,
        }
        erg_reg_path = os.path.join(tmp, "erg-regressed.json")
        with open(erg_reg_path, "w", encoding="utf-8") as f:
            json.dump(erg_reg, f)
        erg_reg_out = os.path.join(tmp, "erg-reg-report.json")
        r_erg_reg = subprocess.run(
            [sys.executable, cmp_script, "--tag", "ergtest",
             "--baseline", pass_base_json,
             "--ergonomics-json", erg_reg_path,
             "--ergonomics-baseline", baseline_path,
             "--fail-on-regression", "--no-coverage-audit",
             "--json-out", erg_reg_out],
            env=env, capture_output=True, text=True,
        )
        check("CLI compare.py exits 1 when ergonomics regresses against committed baseline",
              r_erg_reg.returncode == 1
              and "ERGONOMICS GATE" in r_erg_reg.stdout,
              f"rc={r_erg_reg.returncode} out={r_erg_reg.stdout[-300:]} err={r_erg_reg.stderr[-300:]}")
        if os.path.isfile(erg_reg_out):
            erg_reg_gate = (json.load(open(erg_reg_out, encoding="utf-8")).get("regression_gate") or {})
            check("regressed ergonomics records ergonomics_regression in regression_gate",
                  erg_reg_gate.get("passed") is False
                  and "ergonomics_regression" in (erg_reg_gate.get("failure_reasons") or [])
                  and "wrong_tool_rate" in ((erg_reg_gate.get("ergonomics") or {}).get("regressed_metrics") or []),
                  erg_reg_gate)
        else:
            check("regressed ergonomics writes json-out report", False, "missing json-out")

        # 11b. Unregressed ergonomics JSON (identical to committed baseline) exits 0.
        r_erg_ok = subprocess.run(
            [sys.executable, cmp_script, "--tag", "ergtest",
             "--baseline", pass_base_json,
             "--gate-profile", "replay",
             "--ergonomics-json", baseline_path,
             "--ergonomics-baseline", baseline_path,
             "--fail-on-regression", "--no-coverage-audit"],
            env=env, capture_output=True, text=True,
        )
        check("CLI compare.py exits 0 when ergonomics matches committed baseline",
              r_erg_ok.returncode == 0,
              f"rc={r_erg_ok.returncode} out={r_erg_ok.stdout[-300:]} err={r_erg_ok.stderr[-300:]}")

        # 11c. Paired ergonomics comparison with confirmed regression (ci95 > 0) exits 1.
        erg_paired_reg = dict(sample_erg)
        erg_paired_reg["comparison"] = {
            "baseline_label": "baseline",
            "candidate_label": "candidate",
            "paired": True,
            "n_pairs": 4,
            "calls_to_first_useful_answer": {"n": 4, "mean": 1.5, "median": 1.5, "ci95": [0.8, 2.2], "ci_level": 0.95, "crosses_zero": False, "excludes_zero": True, "direction": "increase"},
            "wrong_tool_rate": {"n": 4, "mean": 0.0, "median": 0.0, "ci95": [0.0, 0.0], "ci_level": 0.95, "crosses_zero": True, "excludes_zero": False, "direction": "inconclusive"},
            "grep_fallback_rate": {"n": 4, "mean": 0.0, "median": 0.0, "ci95": [0.0, 0.0], "ci_level": 0.95, "crosses_zero": True, "excludes_zero": False, "direction": "inconclusive"},
            "tool_output_tokens": {"n": 4, "mean": 0.0, "median": 0.0, "ci95": [0.0, 0.0], "ci_level": 0.95, "crosses_zero": True, "excludes_zero": False, "direction": "inconclusive"},
        }
        erg_paired_reg_path = os.path.join(tmp, "erg-paired-reg.json")
        with open(erg_paired_reg_path, "w", encoding="utf-8") as f:
            json.dump(erg_paired_reg, f)
        r_paired_reg = subprocess.run(
            [sys.executable, cmp_script, "--tag", "ergtest",
             "--baseline", pass_base_json,
             "--ergonomics-json", erg_paired_reg_path,
             "--fail-on-regression", "--no-coverage-audit"],
            env=env, capture_output=True, text=True,
        )
        check("CLI compare.py exits 1 on paired ergonomics comparison regression",
              r_paired_reg.returncode == 1
              and "ergonomics_regression" in r_paired_reg.stderr,
              f"rc={r_paired_reg.returncode} out={r_paired_reg.stdout[-300:]} err={r_paired_reg.stderr[-300:]}")

        # 11d. Ergonomics JSON without comparison block and without --ergonomics-baseline fails closed.
        r_erg_nobase = subprocess.run(
            [sys.executable, cmp_script, "--tag", "ergtest",
             "--baseline", pass_base_json,
             "--ergonomics-json", erg_reg_path,
             "--fail-on-regression", "--no-coverage-audit"],
            env=env, capture_output=True, text=True,
        )
        check("CLI compare.py exits 1 with missing_ergonomics_baseline when no baseline or comparison is supplied",
              r_erg_nobase.returncode == 1
              and "missing_ergonomics_baseline" in r_erg_nobase.stderr,
              f"rc={r_erg_nobase.returncode} err={r_erg_nobase.stderr[-300:]}")

        # 12. External --ergonomics-cli paired against --ergonomics-baseline-json.
        stub_cand_pass = os.path.join(tmp, "erg-cand-pass-cli")
        with open(stub_cand_pass, "w", encoding="utf-8") as f:
            f.write("#!/usr/bin/env python3\n"
                    "import json, sys\n"
                    "out = sys.argv[sys.argv.index('--json-out') + 1]\n"
                    f"open(out, 'w').write({json.dumps(baseline_raw)})\n")
        os.chmod(stub_cand_pass, os.stat(stub_cand_pass).st_mode | stat.S_IEXEC)
        paired_cli_pass = cmpmod.load_ergonomics_report(
            ergonomics_cli=stub_cand_pass,
            ergonomics_dir=tmp,
            ergonomics_baseline_json=baseline_path,
        )
        check("load_ergonomics_report pairs external CLI runs against committed baseline JSON",
              paired_cli_pass is not None
              and paired_cli_pass.get("comparison", {}).get("paired") is True
              and paired_cli_pass["comparison"]["n_pairs"] == baseline_doc["summary"]["n_runs"]
              and paired_cli_pass["comparison"]["tool_output_tokens"]["crosses_zero"] is True,
              paired_cli_pass.get("comparison") if paired_cli_pass else None)

        regressed_runs_doc = json.loads(baseline_raw)
        for run in regressed_runs_doc["runs"]:
            run["tool_output_tokens"] = run["tool_output_tokens"] + 50
        stub_cand_reg = os.path.join(tmp, "erg-cand-reg-cli")
        with open(stub_cand_reg, "w", encoding="utf-8") as f:
            f.write("#!/usr/bin/env python3\n"
                    "import json, sys\n"
                    "out = sys.argv[sys.argv.index('--json-out') + 1]\n"
                    f"open(out, 'w').write({json.dumps(json.dumps(regressed_runs_doc))})\n")
        os.chmod(stub_cand_reg, os.stat(stub_cand_reg).st_mode | stat.S_IEXEC)
        paired_cli_reg = cmpmod.load_ergonomics_report(
            ergonomics_cli=stub_cand_reg,
            ergonomics_dir=tmp,
            ergonomics_baseline_json=baseline_path,
        )
        check("load_ergonomics_report detects significant regression for external CLI against baseline JSON",
              paired_cli_reg is not None
              and paired_cli_reg["comparison"]["tool_output_tokens"]["direction"] == "increase"
              and paired_cli_reg["comparison"]["tool_output_tokens"]["crosses_zero"] is False,
              paired_cli_reg.get("comparison") if paired_cli_reg else None)

        r_cli_ext_pass = subprocess.run(
            [sys.executable, cmp_script, "--tag", "ergtest", "--no-coverage-audit",
             "--baseline", pass_base_json, "--gate-profile", "replay",
             "--fail-on-regression", "--require-ergonomics",
             "--ergonomics-cli", stub_cand_pass, "--ergonomics-dir", tmp,
             "--ergonomics-baseline-json", baseline_path],
            env=env, capture_output=True, text=True, timeout=60,
        )
        check("compare.py exits 0 when external --ergonomics-cli paired gate passes",
              r_cli_ext_pass.returncode == 0,
              f"rc={r_cli_ext_pass.returncode} stderr={r_cli_ext_pass.stderr!r}")

        r_cli_ext_reg = subprocess.run(
            [sys.executable, cmp_script, "--tag", "ergtest", "--no-coverage-audit",
             "--baseline", pass_base_json, "--fail-on-regression", "--require-ergonomics",
             "--ergonomics-cli", stub_cand_reg, "--ergonomics-dir", tmp,
             "--ergonomics-baseline-json", baseline_path],
            env=env, capture_output=True, text=True, timeout=60,
        )
        check("compare.py --fail-on-regression exits 1 on regressed external --ergonomics-cli",
              r_cli_ext_reg.returncode == 1 and "ergonomics_regression" in r_cli_ext_reg.stderr,
              f"rc={r_cli_ext_reg.returncode} stderr={r_cli_ext_reg.stderr!r}")

        # 13. Standalone ergonomics gate (--ergonomics-gate / --fail-on-ergonomics-regression without --baseline).
        erggate_results = os.path.join(tmp, "erggate_results")
        erggate_cell_dir = os.path.join(erggate_results, "replay-ci-model__manvi__erggate")
        os.makedirs(erggate_cell_dir, exist_ok=True)
        erggate_rows = []
        for rep in (0, 1):
            for tname in ("binsearch", "classfix"):
                erggate_rows.append({
                    "task": tname,
                    "rep": rep,
                    "passed": True if (rep == 0 or tname == "binsearch") else False,
                    "steps": 2,
                    "wall_s": 0.1,
                    "prompt_tokens": 100,
                    "output_tokens": 20,
                    "tool_calls": 2,
                    "tool_errors": 0,
                    "stop_reason": "end_turn",
                })
        with open(os.path.join(erggate_cell_dir, "summary.json"), "w", encoding="utf-8") as f:
            json.dump({
                "model": "replay-ci-model",
                "config": {"name": "manvi"},
                "n": len(erggate_rows),
                "passed": sum(1 for x in erggate_rows if x["passed"]),
                "pass_rate": 75.0,
                "wall_s": 0.4,
                "output_tokens": 80,
                "protocol": {"runner": "manvibench", "env_api_provider": "replay"},
                "rows": erggate_rows,
            }, f)

        erggate_env = os.environ.copy()
        erggate_env["MH_RESULTS"] = erggate_results
        erggate_env["PYTHONPATH"] = HERE

        def run_erggate_cli(*cli_args):
            return subprocess.run(
                [sys.executable, cmp_script, *cli_args],
                capture_output=True, text=True, timeout=60, env=erggate_env,
            )

        pass_out = os.path.join(tmp, "erg-standalone-pass.json")
        r_standalone_ok = run_erggate_cli(
            "--tag", "erggate",
            "--ergonomics-json", baseline_path,
            "--ergonomics-baseline", baseline_path,
            "--fail-on-regression",
            "--no-coverage-audit",
            "--json-out", pass_out,
        )
        check("CLI compare.py exits 0 when standalone ergonomics matches committed baseline",
              r_standalone_ok.returncode == 0,
              f"rc={r_standalone_ok.returncode} stderr={r_standalone_ok.stderr!r}")
        pass_rep = json.load(open(pass_out, encoding="utf-8"))
        check("CLI compare.py records ergonomics_gate passed=True in JSON output",
              (pass_rep.get("ergonomics_gate") or {}).get("passed") is True,
              pass_rep.get("ergonomics_gate"))

        fail_out = os.path.join(tmp, "erg-standalone-fail.json")
        r_standalone_fail = run_erggate_cli(
            "--tag", "erggate",
            "--ergonomics-json", erg_reg_path,
            "--ergonomics-baseline", baseline_path,
            "--fail-on-regression",
            "--no-coverage-audit",
            "--json-out", fail_out,
        )
        check("CLI compare.py --fail-on-regression exits 1 on regressed standalone ergonomics report",
              r_standalone_fail.returncode == 1,
              f"rc={r_standalone_fail.returncode} out={r_standalone_fail.stdout[-300:]!r} err={r_standalone_fail.stderr!r}")
        fail_rep = json.load(open(fail_out, encoding="utf-8"))
        fg = fail_rep.get("ergonomics_gate") or {}
        check("CLI compare.py records ergonomics_gate failure details in JSON output",
              fg.get("passed") is False
              and "ergonomics_regression" in (fg.get("failure_reasons") or [])
              and "wrong_tool_rate" in (fg.get("regressed_metrics") or []),
              fg)

        r_erg_flag = run_erggate_cli(
            "--tag", "erggate",
            "--ergonomics-json", erg_reg_path,
            "--ergonomics-baseline", baseline_path,
            "--fail-on-ergonomics-regression",
            "--no-coverage-audit",
        )
        check("CLI compare.py --fail-on-ergonomics-regression exits 1 on regressed ergonomics",
              r_erg_flag.returncode == 1,
              f"rc={r_erg_flag.returncode} err={r_erg_flag.stderr!r}")

        r_erg_missing = run_erggate_cli(
            "--tag", "erggate",
            "--fail-on-ergonomics-regression",
            "--no-coverage-audit",
        )
        check("CLI compare.py --fail-on-ergonomics-regression without ergonomics input exits 2",
              r_erg_missing.returncode == 2,
              f"rc={r_erg_missing.returncode}")
    finally:
        shutil.rmtree(tmp, ignore_errors=True)

    print(f"\n{PASSED} passed, {FAILED} failed")
    return 1 if FAILED else 0


if __name__ == "__main__":
    raise SystemExit(main())
