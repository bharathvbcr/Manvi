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
    finally:
        shutil.rmtree(tmp, ignore_errors=True)

    print(f"\n{PASSED} passed, {FAILED} failed")
    return 1 if FAILED else 0


if __name__ == "__main__":
    raise SystemExit(main())
