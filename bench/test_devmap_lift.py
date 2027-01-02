"""Tests for multi-language external repo regression verification and
bench/compare.py DevMap lift reporting + identical-repeat noise-floor gate.
"""
import json
import os
import shutil
import subprocess
import sys
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import compare  # noqa: E402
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


def run_verify_cli(task_name, sandbox, tasks_dir, extra_env=None):
    env = os.environ.copy()
    env["PYTHONPATH"] = HERE
    if extra_env:
        env.update(extra_env)
    return subprocess.run(
        [sys.executable, "-m", "mh.bench", "verify",
         "--task", task_name, "--sandbox", sandbox, "--tasks-dir", tasks_dir],
        capture_output=True, text=True, timeout=90, env=env,
    )


def test_regression_and_hidden_verification():
    print("mh.bench verify: hidden + repository regression suites")
    tasks_dir = os.path.join(HERE, "tasks-devmap")
    extra_env = {}
    if not shutil.which("bwrap") and sys.platform.startswith("linux"):
        extra_env["MH_UNCONTAINED_SHELL"] = "1"

    tmp = tempfile.mkdtemp(prefix="mh-devmap-verify-")
    try:
        # 1. Python fixture: broken setup fails hidden, passes regression -> overall fail.
        py_task = benchmod.load_tasks(["ext-py-urlnorm"], tasks_dir=tasks_dir)[0]
        sb_py_fail = os.path.join(tmp, "py-fail")
        py_task.materialise(sb_py_fail)
        r = run_verify_cli("ext-py-urlnorm", sb_py_fail, tasks_dir, extra_env)
        d = json.loads(r.stdout)
        check("ext-py-urlnorm broken setup fails overall", r.returncode == 0 and d["passed"] is False, d)
        check("ext-py-urlnorm broken setup reports hidden_passed=False", d.get("hidden_passed") is False, d)
        check("ext-py-urlnorm broken setup reports regression_passed=True", d.get("regression_passed") is True, d)

        # 2. Python fixture: fixed normalize.py passes BOTH hidden and regression.
        sb_py_pass = os.path.join(tmp, "py-pass")
        py_task.materialise(sb_py_pass)
        fixed_norm = """from .parse import parse_url

DEFAULT_PORTS = {"http": 80, "https": 443}


def _remove_dot_segments(path: str) -> str:
    if not path:
        return "/"
    trailing = path.endswith("/") or path.endswith("/.") or path.endswith("/..")
    out = []
    for seg in path.split("/"):
        if seg in ("", "."):
            continue
        if seg == "..":
            if out:
                out.pop()
            continue
        out.append(seg)
    res = "/" + "/".join(out)
    if trailing and not res.endswith("/"):
        res += "/"
    return res


def normalize_url(raw: str) -> str:
    parsed = parse_url(raw)
    authority = parsed.host
    if parsed.port is not None and DEFAULT_PORTS.get(parsed.scheme) != parsed.port:
        authority = f"{authority}:{parsed.port}"
    path = _remove_dot_segments(parsed.path or "/")
    out = f"{parsed.scheme}://{authority}{path}"
    if parsed.query:
        out += f"?{parsed.query}"
    if parsed.fragment:
        out += f"#{parsed.fragment}"
    return out
"""
        with open(os.path.join(sb_py_pass, "urlnorm", "normalize.py"), "w", encoding="utf-8") as f:
            f.write(fixed_norm)
        r2 = run_verify_cli("ext-py-urlnorm", sb_py_pass, tasks_dir, extra_env)
        d2 = json.loads(r2.stdout)
        check("ext-py-urlnorm fixed passes both hidden and regression",
              d2["passed"] is True and d2["hidden_passed"] is True and d2["regression_passed"] is True, d2)

        # 3. Python fixture: hidden passes, but regression suite is broken -> MUST FAIL overall!
        sb_py_regfail = os.path.join(tmp, "py-regfail")
        shutil.copytree(sb_py_pass, sb_py_regfail)
        parse_path = os.path.join(sb_py_regfail, "urlnorm", "parse.py")
        with open(parse_path, "r", encoding="utf-8") as f:
            psrc = f.read()
        # Break IPv6 bracket preservation (tested by tests/test_parse.py, not hidden_test.py).
        with open(parse_path, "w", encoding="utf-8") as f:
            f.write(psrc.replace('host = f"[{host}]"', 'host = host'))
        r3 = run_verify_cli("ext-py-urlnorm", sb_py_regfail, tasks_dir, extra_env)
        d3 = json.loads(r3.stdout)
        check("ext-py-urlnorm fails episode when regression suite fails even if hidden passes",
              d3["passed"] is False and d3["hidden_passed"] is True and d3["regression_passed"] is False, d3)

        # 4. Go fixture: broken setup fails hidden, passes regression.
        go_task = benchmod.load_tasks(["ext-go-semver"], tasks_dir=tasks_dir)[0]
        sb_go_fail = os.path.join(tmp, "go-fail")
        go_task.materialise(sb_go_fail)
        r4 = run_verify_cli("ext-go-semver", sb_go_fail, tasks_dir, extra_env)
        d4 = json.loads(r4.stdout)
        check("ext-go-semver broken setup fails overall",
              r4.returncode == 0 and d4["passed"] is False and d4["hidden_passed"] is False and d4["regression_passed"] is True, d4)
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


def _make_cell(model, cfg_name, mode, rows):
    return {
        "model": model,
        "config": {"name": cfg_name, "devmap_mode": mode},
        "dir": f"{model}__{cfg_name}__t",
        "rows": rows,
        "summary": {},
    }


def test_compare_devmap_lift_and_noise_floor_gate():
    print("compare.py: DevMap lift bootstrap ratios and identical-repeat noise-floor gate")

    # 1. Identical repeats (zero variance) must fail the noise-floor gate.
    ident_off = []
    ident_on = []
    for rep in range(3):
        ident_off.append({
            "task": "t1", "rep": rep, "passed": True, "wall_s": 10.0,
            "prompt_tokens": 1000, "output_tokens": 200, "cost_usd": 0.10,
            "devmap_invocations": 0,
        })
        ident_on.append({
            "task": "t1", "rep": rep, "passed": True, "wall_s": 12.0,
            "prompt_tokens": 1100, "output_tokens": 220, "cost_usd": 0.12,
            "devmap_invocations": 2,
        })
    cells_ident = {
        ("m1", "devmap-off"): _make_cell("m1", "devmap-off", "off", ident_off),
        ("m1", "devmap-on"): _make_cell("m1", "devmap-on", "on", ident_on),
    }
    lift_ident = compare.evaluate_devmap_lift(cells_ident, n_boot=1000)
    g1 = lift_ident["m1"]["noise_floor_gate"]
    check("identical repeats fail noise-floor gate", g1["passed"] is False, g1)
    check("identical repeats report identical_repeats_zero_variance",
          "identical_repeats_zero_variance" in g1["reasons"], g1)
    check("wall_s_ratio computed accurately",
          abs(lift_ident["m1"]["wall_s_ratio"]["ratio"] - 1.2) < 1e-6, lift_ident["m1"]["wall_s_ratio"])
    check("tokens_ratio computed accurately",
          abs(lift_ident["m1"]["tokens_ratio"]["ratio"] - 1.1) < 1e-6, lift_ident["m1"]["tokens_ratio"])
    check("cost_ratio computed accurately",
          abs(lift_ident["m1"]["cost_ratio"]["ratio"] - 1.2) < 1e-6, lift_ident["m1"]["cost_ratio"])

    # 2. Genuine multi-repeat variance passes the noise-floor gate and detects clear overhead.
    var_off = []
    var_on = []
    off_walls = [10.0, 10.5, 9.8, 10.2, 10.1]
    on_walls = [14.0, 15.2, 13.5, 14.8, 14.1]
    off_toks = [1000, 1040, 980, 1020, 1010]
    on_toks = [1300, 1380, 1250, 1340, 1290]
    off_pass = [True, True, False, True, True]
    on_pass = [True, False, True, True, False]
    for rep in range(5):
        var_off.append({
            "task": "t1", "rep": rep, "passed": off_pass[rep], "wall_s": off_walls[rep],
            "prompt_tokens": off_toks[rep], "output_tokens": 100,
            "devmap_invocations": 0,
        })
        var_on.append({
            "task": "t1", "rep": rep, "passed": on_pass[rep], "wall_s": on_walls[rep],
            "prompt_tokens": on_toks[rep], "output_tokens": 120,
            "devmap_invocations": 1,
        })
    cells_var = {
        ("m2", "devmap-off"): _make_cell("m2", "devmap-off", "off", var_off),
        ("m2", "devmap-on"): _make_cell("m2", "devmap-on", "on", var_on),
    }
    lift_var = compare.evaluate_devmap_lift(cells_var, n_boot=2000)
    g2 = lift_var["m2"]["noise_floor_gate"]
    check("multi-repeat varied run passes noise-floor gate", g2["passed"] is True, g2)
    check("wall_s overhead clears noise floor", g2["above_noise_floor"]["wall_s"] is True, g2)
    check("tokens overhead clears noise floor", g2["above_noise_floor"]["tokens"] is True, g2)
    check("wall_s_ratio CI excludes 1.0 above", lift_var["m2"]["wall_s_ratio"]["lo"] > 1.0, lift_var["m2"]["wall_s_ratio"])

    # 3. Control arm contamination fails the noise-floor gate.
    contam_off = [dict(r, devmap_invocations=1) for r in var_off]
    cells_contam = {
        ("m3", "devmap-off"): _make_cell("m3", "devmap-off", "off", contam_off),
        ("m3", "devmap-on"): _make_cell("m3", "devmap-on", "on", var_on),
    }
    lift_contam = compare.evaluate_devmap_lift(cells_contam, n_boot=500)
    check("control arm contamination fails gate",
          "control_arm_contaminated" in lift_contam["m3"]["noise_floor_gate"]["reasons"],
          lift_contam["m3"]["noise_floor_gate"])

    # 4. 5-repeat 9-task run with constant pass_deltas ([0.0]*5, e.g., 9/9 pass in both arms)
    #    and varied continuous metrics must pass the noise-floor gate while keeping
    #    pass_rate_delta recorded as degenerate and above_noise_floor.pass_rate == False.
    const_pass_off = []
    const_pass_on = []
    rep_wall_off = [100.0, 104.0, 98.0, 102.0, 99.0]
    rep_wall_on = [74.0, 77.5, 73.2, 76.1, 74.4]
    rep_tok_off = [10000, 10300, 9800, 10150, 9950]
    rep_tok_on = [7550, 7820, 7460, 7710, 7560]
    for rep in range(5):
        for t_idx in range(9):
            const_pass_off.append({
                "task": f"task-{t_idx}", "rep": rep, "passed": True,
                "wall_s": rep_wall_off[rep] / 9.0,
                "prompt_tokens": int(rep_tok_off[rep] / 9), "output_tokens": 100,
                "devmap_invocations": 0,
            })
            const_pass_on.append({
                "task": f"task-{t_idx}", "rep": rep, "passed": True,
                "wall_s": rep_wall_on[rep] / 9.0,
                "prompt_tokens": int(rep_tok_on[rep] / 9), "output_tokens": 80,
                "devmap_invocations": 2,
            })
    cells_const_pass = {
        ("m4", "devmap-off"): _make_cell("m4", "devmap-off", "off", const_pass_off),
        ("m4", "devmap-on"): _make_cell("m4", "devmap-on", "on", const_pass_on),
    }
    lift_const_pass = compare.evaluate_devmap_lift(cells_const_pass, n_boot=2000)
    g4 = lift_const_pass["m4"]["noise_floor_gate"]
    check("5-repeat 9-task constant pass_deltas passes noise-floor gate when continuous metrics vary",
          g4["passed"] is True and "identical_repeats_zero_variance" not in g4["reasons"], g4)
    check("constant pass_deltas stays recorded in degenerate_metrics",
          "pass_rate_delta" in g4["degenerate_metrics"], g4)
    check("constant pass_deltas keeps above_noise_floor.pass_rate False",
          g4["above_noise_floor"]["pass_rate"] is False, g4)
    check("5-repeat 9-task continuous metrics clear noise floor",
          g4["above_noise_floor"]["wall_s"] is True and g4["above_noise_floor"]["tokens"] is True, g4)


def test_manifest_verify_command_and_regression():
    print("mh.bench verify --manifest: verify_command + regression_commands")
    extra_env = {}
    if not shutil.which("bwrap") and sys.platform.startswith("linux"):
        extra_env["MH_UNCONTAINED_SHELL"] = "1"

    manifest_path = os.path.join(HERE, "manifests", "devmap-discovery-multilang.json")
    tasks = benchmod.load_manifest_tasks(manifest_path)
    check("discovery manifest loads 9 tasks in Python", len(tasks) == 9, len(tasks))
    check("all 9 discovery manifest tasks declare verify_command and regression_commands",
          all(t.verify_command and t.regression_commands for t in tasks))

    tmp = tempfile.mkdtemp(prefix="mh-manifest-verify-")
    try:
        sb = os.path.join(tmp, "sb")
        os.makedirs(sb)
        mpath = os.path.join(tmp, "m.json")
        with open(mpath, "w", encoding="utf-8") as f:
            json.dump({
                "tasks": [
                    {
                        "name": "m-pass",
                        "kind": "shell",
                        "verify_command": ["sh", "-c", "test -f ok.txt"],
                        "regression_commands": ["test -f reg.txt"],
                        "prompt": "p",
                    }
                ]
            }, f)

        def run_mverify():
            env = os.environ.copy()
            env["PYTHONPATH"] = HERE
            env.update(extra_env)
            return subprocess.run(
                [sys.executable, "-m", "mh.bench", "verify",
                 "--manifest", mpath, "--task", "m-pass", "--sandbox", sb],
                capture_output=True, text=True, timeout=60, env=env,
            )

        with open(os.path.join(sb, "ok.txt"), "w", encoding="utf-8") as f:
            f.write("1")
        r1 = run_mverify()
        d1 = json.loads(r1.stdout)
        check("manifest verify fails overall when regression_commands fail",
              r1.returncode == 0 and d1["passed"] is False and d1["hidden_passed"] is True and d1["regression_passed"] is False,
              d1)

        with open(os.path.join(sb, "reg.txt"), "w", encoding="utf-8") as f:
            f.write("1")
        r2 = run_mverify()
        d2 = json.loads(r2.stdout)
        check("manifest verify passes when both verify_command and regression_commands pass",
              r2.returncode == 0 and d2["passed"] is True and d2["hidden_passed"] is True and d2["regression_passed"] is True,
              d2)
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


def main():
    test_regression_and_hidden_verification()
    test_manifest_verify_command_and_regression()
    test_compare_devmap_lift_and_noise_floor_gate()
    print(f"\n{PASSED} passed, {FAILED} failed")
    return 1 if FAILED else 0


if __name__ == "__main__":
    raise SystemExit(main())
