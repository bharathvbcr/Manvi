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

        # 8. CLI compare.py ergonomics gate against committed ergonomics baseline.
        results_dir = os.path.join(tmp, "results")
        cell_dir = os.path.join(results_dir, "replay-ci-model__manvi__erggate")
        os.makedirs(cell_dir, exist_ok=True)
        rows = []
        for rep in (0, 1):
            for tname in ("binsearch", "classfix"):
                rows.append({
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
        with open(os.path.join(cell_dir, "summary.json"), "w", encoding="utf-8") as f:
            json.dump({
                "model": "replay-ci-model",
                "config": {"name": "manvi"},
                "n": len(rows),
                "passed": sum(1 for x in rows if x["passed"]),
                "pass_rate": 75.0,
                "wall_s": 0.4,
                "output_tokens": 80,
                "protocol": {"runner": "manvibench", "env_api_provider": "replay"},
                "rows": rows,
            }, f)

        cmp_env = os.environ.copy()
        cmp_env["MH_RESULTS"] = results_dir
        cmp_env["PYTHONPATH"] = HERE

        def run_compare_cli(*cli_args):
            return subprocess.run(
                [sys.executable, os.path.join(HERE, "compare.py"), *cli_args],
                capture_output=True, text=True, timeout=60, env=cmp_env,
            )

        pass_out = os.path.join(tmp, "erg-pass.json")
        r_erg_ok = run_compare_cli(
            "--tag", "erggate",
            "--ergonomics-json", baseline_path,
            "--ergonomics-baseline", baseline_path,
            "--fail-on-regression",
            "--no-coverage-audit",
            "--json-out", pass_out,
        )
        check("CLI compare.py exits 0 when ergonomics matches committed baseline",
              r_erg_ok.returncode == 0,
              f"rc={r_erg_ok.returncode} stderr={r_erg_ok.stderr!r}")
        pass_rep = json.load(open(pass_out, encoding="utf-8"))
        check("CLI compare.py records ergonomics_gate passed=True in JSON output",
              (pass_rep.get("ergonomics_gate") or {}).get("passed") is True,
              pass_rep.get("ergonomics_gate"))

        regressed_erg = json.loads(baseline_raw)
        regressed_erg["summary"]["wrong_tool_rate"]["mean"] = 0.25
        regressed_erg["summary"]["wrong_tool_rate"]["ci95"] = [0.25, 0.25]
        regressed_path = os.path.join(tmp, "erg-regressed.json")
        with open(regressed_path, "w", encoding="utf-8") as f:
            json.dump(regressed_erg, f)

        fail_out = os.path.join(tmp, "erg-fail.json")
        r_erg_fail = run_compare_cli(
            "--tag", "erggate",
            "--ergonomics-json", regressed_path,
            "--ergonomics-baseline", baseline_path,
            "--fail-on-regression",
            "--no-coverage-audit",
            "--json-out", fail_out,
        )
        check("CLI compare.py --fail-on-regression exits 1 on regressed ergonomics report",
              r_erg_fail.returncode == 1,
              f"rc={r_erg_fail.returncode} out={r_erg_fail.stdout[-300:]!r} err={r_erg_fail.stderr!r}")
        fail_rep = json.load(open(fail_out, encoding="utf-8"))
        fg = fail_rep.get("ergonomics_gate") or {}
        check("CLI compare.py records ergonomics_gate failure details in JSON output",
              fg.get("passed") is False
              and "ergonomics_regression" in (fg.get("failure_reasons") or [])
              and "wrong_tool_rate" in (fg.get("regressed_metrics") or []),
              fg)

        r_erg_flag = run_compare_cli(
            "--tag", "erggate",
            "--ergonomics-json", regressed_path,
            "--ergonomics-baseline", baseline_path,
            "--fail-on-ergonomics-regression",
            "--no-coverage-audit",
        )
        check("CLI compare.py --fail-on-ergonomics-regression exits 1 on regressed ergonomics",
              r_erg_flag.returncode == 1,
              f"rc={r_erg_flag.returncode} err={r_erg_flag.stderr!r}")

        r_erg_missing = run_compare_cli(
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
