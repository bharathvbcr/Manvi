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

        # 8. Ergonomics regression gate: pass, regression failure, tolerances,
        #    missing-comparison failure, backwards compatibility, and baseline JSON pairing.
        gate_base = {
            "cells": {
                "m|manvi": {
                    "mean": 1.0, "lo": 1.0, "hi": 1.0,
                    "n": 2, "n_usable": 2, "n_starved": 0, "n_unserved": 0,
                    "n_repeats": 2,
                }
            },
            "provenance": {},
        }
        gate_rep_base = {
            "cells": {
                "m|manvi": {
                    "mean": 1.0, "lo": 1.0, "hi": 1.0,
                    "n": 2, "n_usable": 2, "n_starved": 0, "n_unserved": 0,
                    "n_repeats": 2,
                }
            },
            "provenance": {},
        }

        # 8a. Backwards compatible when ergonomics is omitted and not required.
        g_compat = cmpmod.evaluate_regression_gate(dict(gate_rep_base), gate_base)
        check("evaluate_regression_gate stays backwards compatible without ergonomics",
              g_compat["passed"] is True and not g_compat["failure_reasons"], g_compat)

        # 8b. Missing comparison fails closed when require_ergonomics=True.
        g_missing = cmpmod.evaluate_regression_gate(
            dict(gate_rep_base), gate_base, require_ergonomics=True
        )
        check("evaluate_regression_gate fails with missing_ergonomics_comparison when absent",
              g_missing["passed"] is False
              and "missing_ergonomics_comparison" in g_missing["failure_reasons"],
              g_missing)

        rep_no_cmp = dict(gate_rep_base, ergonomics=sample_erg)
        g_no_cmp = cmpmod.evaluate_regression_gate(
            rep_no_cmp, gate_base, require_ergonomics=True
        )
        check("evaluate_regression_gate fails with missing_ergonomics_comparison when comparison block missing",
              g_no_cmp["passed"] is False
              and "missing_ergonomics_comparison" in g_no_cmp["failure_reasons"],
              g_no_cmp)

        # 8c. Passing comparison (decrease / inconclusive) passes with require_ergonomics=True.
        rep_pass_cmp = dict(gate_rep_base, ergonomics=sample_cmp)
        g_pass_cmp = cmpmod.evaluate_regression_gate(
            rep_pass_cmp, gate_base, require_ergonomics=True
        )
        check("evaluate_regression_gate passes on non-regressing ergonomics comparison",
              g_pass_cmp["passed"] is True and g_pass_cmp["ergonomics"]["passed"] is True,
              g_pass_cmp)

        # 8d. Significant regression (direction='increase', crosses_zero=False) fails closed.
        sample_regressed = dict(sample_erg)
        sample_regressed["comparison"] = {
            "baseline_label": "baseline",
            "candidate_label": "candidate",
            "paired": True,
            "n_pairs": 3,
            "calls_to_first_useful_answer": {"n": 3, "mean": 0.0, "median": 0.0, "ci95": [0.0, 0.0], "ci_level": 0.95, "crosses_zero": True, "excludes_zero": False, "direction": "inconclusive"},
            "wrong_tool_rate": {"n": 3, "mean": 0.0, "median": 0.0, "ci95": [0.0, 0.0], "ci_level": 0.95, "crosses_zero": True, "excludes_zero": False, "direction": "inconclusive"},
            "grep_fallback_rate": {"n": 3, "mean": 0.0, "median": 0.0, "ci95": [0.0, 0.0], "ci_level": 0.95, "crosses_zero": True, "excludes_zero": False, "direction": "inconclusive"},
            "tool_output_tokens": {"n": 3, "mean": 45.0, "median": 45.0, "ci95": [30.0, 60.0], "ci_level": 0.95, "crosses_zero": False, "excludes_zero": True, "direction": "increase"},
        }
        rep_regressed = dict(gate_rep_base, ergonomics=sample_regressed)
        g_reg = cmpmod.evaluate_regression_gate(rep_regressed, gate_base)
        check("evaluate_regression_gate fails with ergonomics_regression on significant increase",
              g_reg["passed"] is False
              and "ergonomics_regression" in g_reg["failure_reasons"]
              and g_reg["ergonomics_regressed_metrics"] == ["tool_output_tokens"],
              g_reg)

        # 8e. Per-metric tolerance waives small increase below tolerance and fails above it.
        g_tol_pass = cmpmod.evaluate_regression_gate(
            rep_regressed, gate_base, ergonomics_thresholds={"tool_output_tokens": 50.0}
        )
        check("evaluate_regression_gate respects per-metric ergonomics tolerance (within budget)",
              g_tol_pass["passed"] is True, g_tol_pass)
        g_tol_fail = cmpmod.evaluate_regression_gate(
            rep_regressed, gate_base, ergonomics_thresholds={"tool_output_tokens": 20.0}
        )
        check("evaluate_regression_gate fails when significant increase exceeds tolerance",
              g_tol_fail["passed"] is False
              and "ergonomics_regression" in g_tol_fail["failure_reasons"],
              g_tol_fail)

        # 8f. Paired comparison via --ergonomics-baseline-json against committed baseline.
        stub_cand_pass = os.path.join(tmp, "erg-cand-pass-cli")
        with open(stub_cand_pass, "w", encoding="utf-8") as f:
            f.write("#!/usr/bin/env python3\n"
                    "import json, sys\n"
                    "out = sys.argv[sys.argv.index('--json-out') + 1]\n"
                    f"open(out, 'w').write({json.dumps(baseline_raw)})\n")
        os.chmod(stub_cand_pass, os.stat(stub_cand_pass).st_mode | stat.S_IEXEC)
        paired_pass = cmpmod.load_ergonomics_report(
            ergonomics_cli=stub_cand_pass,
            ergonomics_dir=tmp,
            ergonomics_baseline_json=baseline_path,
        )
        check("load_ergonomics_report pairs candidate CLI runs against committed baseline JSON",
              paired_pass is not None
              and paired_pass.get("comparison", {}).get("paired") is True
              and paired_pass["comparison"]["n_pairs"] == baseline_doc["summary"]["n_runs"]
              and paired_pass["comparison"]["tool_output_tokens"]["crosses_zero"] is True,
              paired_pass.get("comparison") if paired_pass else None)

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
        paired_reg = cmpmod.load_ergonomics_report(
            ergonomics_cli=stub_cand_reg,
            ergonomics_dir=tmp,
            ergonomics_baseline_json=baseline_path,
        )
        check("load_ergonomics_report detects significant regression against baseline JSON",
              paired_reg is not None
              and paired_reg["comparison"]["tool_output_tokens"]["direction"] == "increase"
              and paired_reg["comparison"]["tool_output_tokens"]["crosses_zero"] is False,
              paired_reg.get("comparison") if paired_reg else None)

        # 8g. End-to-end compare.py CLI exit codes under --fail-on-regression.
        res_dir = os.path.join(tmp, "results")
        cell_dir = os.path.join(res_dir, "stub-model__manvi__ergtest")
        os.makedirs(cell_dir, exist_ok=True)
        for rep in (0, 1):
            row = {
                "task": "binsearch", "rep": rep, "passed": True,
                "steps": 2, "wall_s": 0.1, "prompt_tokens": 100,
                "output_tokens": 20, "tool_calls": 2, "tool_errors": 0,
                "stop_reason": "finished",
            }
            with open(os.path.join(cell_dir, f"binsearch.rep{rep}.json"), "w", encoding="utf-8") as f:
                json.dump(row, f)
        summary_doc = {
            "model": "stub-model",
            "config": {"name": "manvi", "runner": "manvibench", "provider": "replay"},
            "tag": "ergtest",
            "n": 2, "passed": 2, "pass_rate": 100.0,
            "wall_s": 0.2, "prompt_tokens": 200, "output_tokens": 40, "tool_errors": 0,
            "rows": [
                {"task": "binsearch", "rep": 0, "passed": True, "steps": 2, "wall_s": 0.1,
                 "prompt_tokens": 100, "output_tokens": 20, "tool_calls": 2, "tool_errors": 0,
                 "stop_reason": "finished"},
                {"task": "binsearch", "rep": 1, "passed": True, "steps": 2, "wall_s": 0.1,
                 "prompt_tokens": 100, "output_tokens": 20, "tool_calls": 2, "tool_errors": 0,
                 "stop_reason": "finished"},
            ],
        }
        with open(os.path.join(cell_dir, "summary.json"), "w", encoding="utf-8") as f:
            json.dump(summary_doc, f)

        cmp_env = os.environ.copy()
        cmp_env["MH_RESULTS"] = res_dir
        cmp_script = os.path.join(HERE, "compare.py")
        cli_baseline_json = os.path.join(tmp, "cli-baseline.json")
        r_seed = subprocess.run(
            [sys.executable, cmp_script, "--tag", "ergtest", "--no-coverage-audit",
             "--json-out", cli_baseline_json],
            capture_output=True, text=True, timeout=60, env=cmp_env,
        )
        check("compare.py seeds baseline JSON for ergonomics CLI gate tests",
              r_seed.returncode == 0 and os.path.exists(cli_baseline_json),
              f"rc={r_seed.returncode} stderr={r_seed.stderr!r}")

        reg_erg_json = os.path.join(tmp, "reg-erg.json")
        with open(reg_erg_json, "w", encoding="utf-8") as f:
            json.dump(sample_regressed, f)

        # CLI pass with stub CLI + --require-ergonomics.
        r_pass = subprocess.run(
            [sys.executable, cmp_script, "--tag", "ergtest", "--no-coverage-audit",
             "--baseline", cli_baseline_json, "--fail-on-regression", "--require-ergonomics",
             "--ergonomics-cli", stub_cand_pass, "--ergonomics-dir", tmp,
             "--ergonomics-baseline-json", baseline_path],
            capture_output=True, text=True, timeout=60, env=cmp_env,
        )
        check("compare.py exits 0 when paired ergonomics CLI gate passes",
              r_pass.returncode == 0, f"rc={r_pass.returncode} stderr={r_pass.stderr!r}")

        # CLI fail with --ergonomics-json containing a significant regression.
        r_reg_json = subprocess.run(
            [sys.executable, cmp_script, "--tag", "ergtest", "--no-coverage-audit",
             "--baseline", cli_baseline_json, "--fail-on-regression",
             "--ergonomics-json", reg_erg_json],
            capture_output=True, text=True, timeout=60, env=cmp_env,
        )
        check("compare.py --fail-on-regression exits 1 on regressed --ergonomics-json",
              r_reg_json.returncode == 1 and "ergonomics_regression" in r_reg_json.stderr,
              f"rc={r_reg_json.returncode} stderr={r_reg_json.stderr!r}")

        # CLI fail with --ergonomics-cli + --ergonomics-baseline-json containing a regression.
        r_reg_cli = subprocess.run(
            [sys.executable, cmp_script, "--tag", "ergtest", "--no-coverage-audit",
             "--baseline", cli_baseline_json, "--fail-on-regression", "--require-ergonomics",
             "--ergonomics-cli", stub_cand_reg, "--ergonomics-dir", tmp,
             "--ergonomics-baseline-json", baseline_path],
            capture_output=True, text=True, timeout=60, env=cmp_env,
        )
        check("compare.py --fail-on-regression exits 1 on regressed --ergonomics-cli",
              r_reg_cli.returncode == 1 and "ergonomics_regression" in r_reg_cli.stderr,
              f"rc={r_reg_cli.returncode} stderr={r_reg_cli.stderr!r}")

        # CLI fail with --require-ergonomics when comparison is absent.
        r_req_missing = subprocess.run(
            [sys.executable, cmp_script, "--tag", "ergtest", "--no-coverage-audit",
             "--baseline", cli_baseline_json, "--fail-on-regression", "--require-ergonomics"],
            capture_output=True, text=True, timeout=60, env=cmp_env,
        )
        check("compare.py --fail-on-regression --require-ergonomics exits 1 when comparison absent",
              r_req_missing.returncode == 1
              and "missing_ergonomics_comparison" in r_req_missing.stderr,
              f"rc={r_req_missing.returncode} stderr={r_req_missing.stderr!r}")

        # CLI fail with --require-ergonomics when --ergonomics-json lacks comparison block.
        r_req_nocmp = subprocess.run(
            [sys.executable, cmp_script, "--tag", "ergtest", "--no-coverage-audit",
             "--baseline", cli_baseline_json, "--fail-on-regression", "--require-ergonomics",
             "--ergonomics-json", erg_json],
            capture_output=True, text=True, timeout=60, env=cmp_env,
        )
        check("compare.py --fail-on-regression --require-ergonomics exits 1 when comparison block missing",
              r_req_nocmp.returncode == 1
              and "missing_ergonomics_comparison" in r_req_nocmp.stderr,
              f"rc={r_req_nocmp.returncode} stderr={r_req_nocmp.stderr!r}")
    finally:
        shutil.rmtree(tmp, ignore_errors=True)

    print(f"\n{PASSED} passed, {FAILED} failed")
    return 1 if FAILED else 0


if __name__ == "__main__":
    raise SystemExit(main())
