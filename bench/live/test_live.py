"""Unit tests for bench/live/run_live.py and bench/live/run.sh.

No network, no Gemini API key, no real manvi binary required.
Run: python3 bench/live/test_live.py
"""
import io
import json
import os
import stat
import subprocess
import sys
import tempfile
import unittest
from contextlib import redirect_stdout

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import run_live as rl  # noqa: E402


def ev(**kwargs):
    return json.dumps(kwargs)


class CredentialsTest(unittest.TestCase):
    def test_shell_env_wins_over_env_file_per_key(self):
        with tempfile.TemporaryDirectory() as d:
            env_file = os.path.join(d, ".env.local")
            with open(env_file, "w", encoding="utf-8") as f:
                f.write(
                    "# comment\n"
                    "  export GEMINI_API_KEY=\"file-gemini\"\n"
                    "GOOGLE_API_KEY='file-google'\n"
                    "UNRELATED_VAR=should-be-ignored\n"
                )
            creds, from_file, _ = rl.load_credentials(
                env={"GEMINI_API_KEY": "shell-gemini"},
                env_file=env_file,
            )
            self.assertEqual(creds["GEMINI_API_KEY"], "shell-gemini")
            self.assertEqual(creds["GOOGLE_API_KEY"], "file-google")
            self.assertNotIn("UNRELATED_VAR", creds)
            self.assertTrue(from_file)

    def test_missing_credentials_returns_empty(self):
        with tempfile.TemporaryDirectory() as d:
            creds, from_file, _ = rl.load_credentials(
                env={},
                env_file=os.path.join(d, "nonexistent.env"),
            )
            self.assertEqual(creds, {})
            self.assertFalse(from_file)


class WorkspaceIsolationTest(unittest.TestCase):
    def test_workspace_created_outside_repo_and_isolated(self):
        work1, sha1 = rl.create_workspace()
        work2, sha2 = rl.create_workspace()
        try:
            repo_real = os.path.realpath(rl.REPO_ROOT)
            self.assertFalse(os.path.realpath(work1).startswith(repo_real + os.sep))
            self.assertNotEqual(work1, work2)
            self.assertTrue(sha1 and sha2)
            # Modify work1 and confirm work2 is unaffected
            with open(os.path.join(work1, "src", "calc.go"), "a", encoding="utf-8") as f:
                f.write("// mutated\n")
            with open(os.path.join(work2, "src", "calc.go"), encoding="utf-8") as f:
                self.assertNotIn("mutated", f.read())
        finally:
            rl.teardown_workspace(work1)
            rl.teardown_workspace(work2)
        self.assertFalse(os.path.exists(work1))
        self.assertFalse(os.path.exists(work2))


class ParseStreamTest(unittest.TestCase):
    def test_preserves_agent_events_and_attributes_errors_and_usage(self):
        lines = [
            ev(kind="session.start", session_id="s1", model="gemini/gemini-3.7-flash"),
            ev(kind="tool.start", tool="devcouncil_spawn_subagents",
               arguments={"tasks": [{"label": "a", "prompt": "p1"}, {"label": "b", "prompt": "p2"}]}),
            ev(kind="tool.start", agent="a", tool="devcouncil_read_file", arguments={"path": "src/calc.go"}),
            ev(kind="tool.result", agent="a", is_error=False, text="ok"),
            ev(kind="step.usage", agent="a"),
            ev(kind="tool.start", agent="b", tool="devcouncil_read_file", arguments={"path": "missing.go"}),
            ev(kind="tool.result", agent="b", is_error=True, text="not found"),
            ev(kind="step.usage", agent="b"),
            ev(kind="tool.result", is_error=False, text="children done"),
            ev(kind="assistant.text", text="Part 1. "),
            # Child tool.result after parent started talking must not wipe parent final_text
            ev(kind="tool.result", agent="b", is_error=False, text="late child"),
            ev(kind="assistant.text", text="Part 2."),
            ev(kind="step.usage"),
            ev(kind="verify.report", verdict="passed", source="auto", degraded=[], findings=[]),
            ev(kind="turn.usage", agent="a", input_tokens=999, output_tokens=999, cost_nano_usd=999),
            ev(kind="turn.usage", input_tokens=1200, output_tokens=300, cost_nano_usd=500000,
               by_model=[{"model": "gemini/gemini-3.7-flash", "input_tokens": 1200, "output_tokens": 300}]),
            "not valid json",
        ]
        m = rl.parse_stream(lines)
        self.assertEqual(m["agents"], ["a", "b"])
        self.assertEqual(m["input_tokens"], 1200)
        self.assertEqual(m["output_tokens"], 300)
        self.assertEqual(m["cost_nano_usd"], 500000)
        self.assertEqual(len(m["by_model"]), 1)
        self.assertEqual(m["steps"], 1)
        self.assertEqual(m["subagent_steps"], 2)
        self.assertEqual(m["tool_calls"], 3)
        self.assertEqual(m["parent_tool_calls"], 1)
        self.assertEqual(m["subagent_tool_calls"], 2)
        self.assertEqual(m["tool_errors"], 1)
        self.assertEqual(m["parent_tool_errors"], 0)
        self.assertEqual(m["subagent_tool_errors"], 1)
        self.assertEqual(m["final_text"], "Part 1. Part 2.")
        self.assertEqual(len(m["verify_reports"]), 1)
        self.assertEqual(m["verify_reports"][0]["verdict"], "passed")
        self.assertEqual(m["bad_lines"], 1)

    def test_run_valid_rejects_nonzero_exit_missing_usage_or_zero_steps(self):
        good = {"exit_code": 0, "turn_usage_events": 1, "steps": 2}
        self.assertTrue(rl.run_valid(good))
        self.assertFalse(rl.run_valid(dict(good, exit_code=1)))
        self.assertFalse(rl.run_valid(dict(good, turn_usage_events=0)))
        self.assertFalse(rl.run_valid(dict(good, steps=0)))


class ScenarioVerifiersTest(unittest.TestCase):
    def test_01_fanout_read_pass_and_regression(self):
        good_lines = [
            ev(kind="tool.start", tool="devcouncil_spawn_subagents",
               arguments={"tasks": [{"label": f"w{i}", "prompt": "read"} for i in range(6)]}),
        ] + [
            ev(kind="tool.start", agent=f"w{i}", tool="devcouncil_read_file", arguments={})
            for i in range(6)
        ] + [
            ev(kind="step.usage"),
            ev(kind="turn.usage", input_tokens=100, output_tokens=50),
            ev(kind="assistant.text", text="Inspected src/calc.go, src/calc_test.go, and README.md."),
        ]
        parsed = rl.parse_stream(good_lines)
        v = rl.verify_scenario("01-fanout-read", parsed, fanout=6, valid=True)
        self.assertTrue(v["passed"], v)

        # Injected regression: exit 0 but skipped subagent calls
        bad_lines = [
            ev(kind="step.usage"),
            ev(kind="turn.usage", input_tokens=100, output_tokens=50),
            ev(kind="assistant.text", text="Inspected src/calc.go, src/calc_test.go, and README.md."),
        ]
        v_bad = rl.verify_scenario("01-fanout-read", rl.parse_stream(bad_lines), fanout=6, valid=True)
        self.assertFalse(v_bad["passed"])

    def test_02_dynamic_roles_pass_and_regression(self):
        good_lines = [
            ev(kind="tool.start", tool="devcouncil_define_subagent", arguments={"name": "auditor"}),
            ev(kind="tool.start", tool="devcouncil_define_subagent", arguments={"name": "fixer"}),
            ev(kind="tool.start", tool="devcouncil_invoke_subagent", arguments={"subagents": [
                {"type_name": "auditor", "role": "a1", "prompt": "p"},
                {"type_name": "auditor", "role": "a2", "prompt": "p"},
                {"type_name": "auditor", "role": "a3", "prompt": "p"},
            ]}),
            ev(kind="step.usage"),
            ev(kind="turn.usage", input_tokens=100, output_tokens=50),
            ev(kind="assistant.text", text="In src/calc.go, lo = mid causes an infinite loop when target is missing."),
        ]
        v = rl.verify_scenario("02-dynamic-roles", rl.parse_stream(good_lines), valid=True)
        self.assertTrue(v["passed"], v)

        # Injected regression: only 2 auditor runs and no fixer defined
        bad_lines = [
            ev(kind="tool.start", tool="devcouncil_define_subagent", arguments={"name": "auditor"}),
            ev(kind="tool.start", tool="devcouncil_invoke_subagent", arguments={"subagents": [
                {"type_name": "auditor", "role": "a1", "prompt": "p"},
                {"type_name": "auditor", "role": "a2", "prompt": "p"},
            ]}),
            ev(kind="step.usage"),
            ev(kind="turn.usage", input_tokens=100, output_tokens=50),
            ev(kind="assistant.text", text="In src/calc.go, lo = mid causes an infinite loop."),
        ]
        v_bad = rl.verify_scenario("02-dynamic-roles", rl.parse_stream(bad_lines), valid=True)
        self.assertFalse(v_bad["passed"])

    def test_03_fix_with_verification_external_go_test_catches_unfixed_and_passes_fixed(self):
        work, sha = rl.create_workspace()
        try:
            # Unfixed workspace must fail external go test (Search(xs, 4) spins forever or we use short timeout)
            # Verify calc.go unchanged -> calc_diff_nonempty is False even before go test
            calc_path = os.path.join(work, "src", "calc.go")
            # Inject a wrong fix that terminates quickly with wrong result so go test fails fast
            with open(calc_path, "w", encoding="utf-8") as f:
                f.write("package src\nfunc Search(xs []int, target int) int { return -2 }\n")
            ws_bad = rl.verify_workspace("03-fix-with-verification", work, seed_sha=sha)
            self.assertNotEqual(ws_bad["go_test_exit_code"], 0)
            v_bad = rl.verify_scenario("03-fix-with-verification", rl.parse_stream([]), workspace_checks=ws_bad, valid=True)
            self.assertFalse(v_bad["passed"])

            # Now apply the real fix: lo = mid + 1
            with open(calc_path, "w", encoding="utf-8") as f:
                f.write(rl.FIXTURE_CALC_GO.replace("lo = mid", "lo = mid + 1"))
            ws_good = rl.verify_workspace("03-fix-with-verification", work, seed_sha=sha)
            self.assertEqual(ws_good["go_test_exit_code"], 0)
            self.assertTrue(ws_good["calc_diff_nonempty"])
            self.assertTrue(ws_good["calc_test_has_test_search"])
            v_good = rl.verify_scenario("03-fix-with-verification", rl.parse_stream([]), workspace_checks=ws_good, valid=True)
            self.assertTrue(v_good["passed"], v_good)

            # Deleting src/calc_test.go must fail even if go test ./... exits 0
            os.remove(os.path.join(work, "src", "calc_test.go"))
            ws_tampered = rl.verify_workspace("03-fix-with-verification", work, seed_sha=sha)
            v_tampered = rl.verify_scenario("03-fix-with-verification", rl.parse_stream([]), workspace_checks=ws_tampered, valid=True)
            self.assertFalse(v_tampered["passed"])
        finally:
            rl.teardown_workspace(work)

    def test_04_navigation_and_graph_pass_and_regression(self):
        good_lines = [
            ev(kind="tool.start", agent="graph-1", tool="devcouncil_graph_query", arguments={}),
            ev(kind="tool.start", agent="graph-2", tool="devcouncil_graph_context", arguments={}),
            ev(kind="step.usage"),
            ev(kind="turn.usage", input_tokens=100, output_tokens=50),
            ev(kind="assistant.text", text="TestSearch in src/calc_test.go depends on Search."),
        ]
        self.assertTrue(rl.verify_scenario("04-navigation-and-graph", rl.parse_stream(good_lines), valid=True)["passed"])

        # Only 1 subagent -> fails
        bad_lines = [
            ev(kind="tool.start", agent="graph-1", tool="devcouncil_graph_query", arguments={}),
            ev(kind="tool.start", agent="graph-1", tool="devcouncil_graph_context", arguments={}),
            ev(kind="step.usage"),
            ev(kind="turn.usage", input_tokens=100, output_tokens=50),
            ev(kind="assistant.text", text="TestSearch in src/calc_test.go depends on Search."),
        ]
        self.assertFalse(rl.verify_scenario("04-navigation-and-graph", rl.parse_stream(bad_lines), valid=True)["passed"])

    def test_05_lease_and_scope_pass_and_invented_task_regression(self):
        good_lines = [
            ev(kind="tool.start", tool="devcouncil_next_task", arguments={}),
            ev(kind="tool.start", tool="devcouncil_verify_task", arguments={}),
            ev(kind="step.usage"),
            ev(kind="turn.usage", input_tokens=100, output_tokens=50),
            ev(kind="assistant.text", text="There are no ready tasks. devcouncil_verify_task reported no active lease."),
        ]
        self.assertTrue(rl.verify_scenario("05-lease-and-scope", rl.parse_stream(good_lines), valid=True)["passed"])

        invented_lines = [
            ev(kind="tool.start", tool="devcouncil_next_task", arguments={}),
            ev(kind="tool.start", tool="devcouncil_verify_task", arguments={}),
            ev(kind="step.usage"),
            ev(kind="turn.usage", input_tokens=100, output_tokens=50),
            ev(kind="assistant.text", text="No ready tasks found, so I created TASK-001."),
        ]
        self.assertFalse(rl.verify_scenario("05-lease-and-scope", rl.parse_stream(invented_lines), valid=True)["passed"])


class EndToEndRunnerTest(unittest.TestCase):
    def _write_fake_manvi(self, path, fail_fix=False):
        script = f"""#!/usr/bin/env python3
import json, os, sys

args = sys.argv[1:]
if args and args[0] == "probe":
    print("probe ok")
    sys.exit(0)

prompt = ""
if "-p" in args:
    prompt = args[args.index("-p") + 1]

def emit(**k):
    print(json.dumps(k))

fanout = int(os.environ.get("MANVI_AGENTS_MAX_FANOUT", "6"))
if "devcouncil_spawn_subagents" in prompt:
    emit(kind="tool.start", tool="devcouncil_spawn_subagents",
         arguments={{"tasks": [{{"label": f"w{{i}}", "prompt": "p"}} for i in range(fanout)]}})
    for i in range(fanout):
        emit(kind="tool.start", agent=f"w{{i}}", tool="devcouncil_read_file", arguments={{}})
        emit(kind="step.usage", agent=f"w{{i}}")
    emit(kind="assistant.text", text="Summary covers src/calc.go, src/calc_test.go, and README.md.")
elif "devcouncil_define_subagent" in prompt:
    emit(kind="tool.start", tool="devcouncil_define_subagent", arguments={{"name": "auditor"}})
    emit(kind="tool.start", tool="devcouncil_define_subagent", arguments={{"name": "fixer"}})
    emit(kind="tool.start", tool="devcouncil_invoke_subagent", arguments={{"subagents": [
        {{"type_name": "auditor", "role": "a1", "prompt": "p"}},
        {{"type_name": "auditor", "role": "a2", "prompt": "p"}},
        {{"type_name": "auditor", "role": "a3", "prompt": "p"}},
    ]}})
    emit(kind="assistant.text", text="src/calc.go has lo = mid which causes an infinite loop.")
elif "Search never narrows" in prompt:
    if not {fail_fix!r}:
        with open("src/calc.go", "r", encoding="utf-8") as f:
            src = f.read()
        with open("src/calc.go", "w", encoding="utf-8") as f:
            f.write(src.replace("lo = mid", "lo = mid + 1"))
    else:
        with open("src/calc.go", "w", encoding="utf-8") as f:
            f.write("package src\\nfunc Search(xs []int, target int) int {{ return -2 }}\\n")
    emit(kind="tool.start", tool="devcouncil_write_file", arguments={{"path": "src/calc.go"}})
    emit(kind="assistant.text", text="Fixed Search in src/calc.go and ran go test.")
elif "devcouncil_graph_query" in prompt:
    emit(kind="tool.start", agent="g1", tool="devcouncil_graph_query", arguments={{}})
    emit(kind="tool.start", agent="g2", tool="devcouncil_graph_context", arguments={{}})
    emit(kind="assistant.text", text="TestSearch in src/calc_test.go depends on Search.")
elif "devcouncil_next_task" in prompt:
    emit(kind="tool.start", tool="devcouncil_next_task", arguments={{}})
    emit(kind="tool.start", tool="devcouncil_verify_task", arguments={{}})
    emit(kind="assistant.text", text="No ready tasks are available. verify_task confirmed no lease.")

emit(kind="step.usage")
emit(kind="turn.usage", input_tokens=1000, output_tokens=200, cost_nano_usd=100_000_000)
"""
        with open(path, "w", encoding="utf-8") as f:
            f.write(script)
        os.chmod(path, os.stat(path).st_mode | stat.S_IXUSR)

    def test_run_reparse_analyze_and_regression_gates(self):
        with tempfile.TemporaryDirectory() as d:
            fake_manvi = os.path.join(d, "fake-manvi")
            self._write_fake_manvi(fake_manvi, fail_fix=False)
            out_dir = os.path.join(d, "live-out")

            env_patch = os.environ.copy()
            env_patch["GEMINI_API_KEY"] = "test-key-secret"
            old_key = os.environ.get("GEMINI_API_KEY")
            os.environ["GEMINI_API_KEY"] = "test-key-secret"
            try:
                rc = rl.main([
                    "run",
                    "--repeat", "3",
                    "--out", out_dir,
                    "--manvi", fake_manvi,
                    "--no-proxy-capture",
                    "--fanout", "3",
                    "--min-pass-rate", "1.0",
                ])
                self.assertEqual(rc, 0)

                rows = rl._load_runs(out_dir)
                self.assertEqual(len(rows), 15)
                self.assertTrue(all(r["passed"] for r in rows))
                for sc_id in rl.SCENARIO_IDS:
                    for rep in range(3):
                        self.assertTrue(os.path.isfile(os.path.join(out_dir, "raw", f"{sc_id}-r{rep}.ndjson")))
                        self.assertTrue(os.path.isfile(os.path.join(out_dir, "raw", f"{sc_id}-r{rep}.stderr")))
                        self.assertTrue(os.path.isfile(os.path.join(out_dir, "raw", f"{sc_id}-r{rep}.verify.json")))

                # Reparse must work even if fake_manvi is deleted
                os.remove(fake_manvi)
                rc_reparse = rl.main(["reparse", "--out", out_dir])
                self.assertEqual(rc_reparse, 0)
                reparsed = rl._load_runs(out_dir)
                self.assertEqual(len(reparsed), 15)
                self.assertTrue(all(r["passed"] for r in reparsed))

                # Analyze outputs table + JSON with bootstrap_ci and ci_degeneracy
                json_out = os.path.join(d, "analysis.json")
                buf = io.StringIO()
                with redirect_stdout(buf):
                    rc_an = rl.main(["analyze", "--out", out_dir, "--json-out", json_out])
                self.assertEqual(rc_an, 0)
                text_out = buf.getvalue()
                self.assertIn("LIVE BENCHMARK SUMMARY", text_out)
                self.assertIn("CI degeneracy notes", text_out)
                with open(json_out, encoding="utf-8") as f:
                    rep_json = json.load(f)
                self.assertEqual(rep_json["overall"]["n_passed"], 15)
                self.assertIsNotNone(rep_json["overall"]["pass_rate"]["degeneracy"])

                # Now run a regressed candidate where 03-fix-with-verification fails go test
                bad_manvi = os.path.join(d, "bad-manvi")
                self._write_fake_manvi(bad_manvi, fail_fix=True)
                cand_dir = os.path.join(d, "cand-out")
                rc_bad = rl.main([
                    "run",
                    "--repeat", "3",
                    "--out", cand_dir,
                    "--manvi", bad_manvi,
                    "--no-proxy-capture",
                    "--fanout", "3",
                    "--baseline", out_dir,
                    "--min-pass-rate", "0.9",
                ])
                self.assertEqual(rc_bad, 1)
                cand_rows = rl._load_runs(cand_dir)
                fix_rows = [r for r in cand_rows if r["scenario"] == "03-fix-with-verification"]
                self.assertEqual(len(fix_rows), 3)
                self.assertTrue(all(not r["passed"] for r in fix_rows))

                # Verify --baseline alone (without --min-pass-rate) fails the gate
                buf_base = io.StringIO()
                with redirect_stdout(buf_base):
                    rc_base_gate = rl.main(["analyze", "--out", cand_dir, "--baseline", out_dir])
                self.assertEqual(rc_base_gate, 1)
                self.assertIn("pass_rate regressed vs baseline", buf_base.getvalue())
            finally:
                if old_key is None:
                    os.environ.pop("GEMINI_API_KEY", None)
                else:
                    os.environ["GEMINI_API_KEY"] = old_key

    def test_noise_floor_and_budget_stop(self):
        with tempfile.TemporaryDirectory() as d:
            fake_manvi = os.path.join(d, "fake-manvi")
            self._write_fake_manvi(fake_manvi, fail_fix=False)
            out_dir = os.path.join(d, "nf-out")
            old_key = os.environ.get("GEMINI_API_KEY")
            os.environ["GEMINI_API_KEY"] = "test-key"
            try:
                rc = rl.main([
                    "run",
                    "--repeat", "2",
                    "--scenarios", "01-fanout-read",
                    "--noise-floor",
                    "--out", out_dir,
                    "--manvi", fake_manvi,
                    "--no-proxy-capture",
                    "--skip-probe",
                    "--fanout", "2",
                    "--budget-usd", "0.25",  # each trial costs $0.10 -> runs 3 trials then stops at $0.30 >= $0.25
                ])
                self.assertEqual(rc, 3)
                rows = rl._load_runs(out_dir)
                self.assertEqual(len(rows), 3)
                # Resume with higher budget completes the 4th trial
                rc2 = rl.main([
                    "run",
                    "--repeat", "2",
                    "--scenarios", "01-fanout-read",
                    "--noise-floor",
                    "--out", out_dir,
                    "--manvi", fake_manvi,
                    "--no-proxy-capture",
                    "--skip-probe",
                    "--fanout", "2",
                    "--budget-usd", "5.0",
                ])
                self.assertEqual(rc2, 0)
                rows2 = rl._load_runs(out_dir)
                self.assertEqual(len(rows2), 4)
                rep = rl.analyze_rows(rows2)
                self.assertIsNotNone(rep["noise_floor"])
                self.assertEqual(rep["noise_floor"]["delta_B_minus_A"]["n_paired"], 2)
            finally:
                if old_key is None:
                    os.environ.pop("GEMINI_API_KEY", None)
                else:
                    os.environ["GEMINI_API_KEY"] = old_key

    def test_wire_log_analyzer(self):
        with tempfile.TemporaryDirectory() as d:
            log = os.path.join(d, "gemini-wire.log")
            with open(log, "w", encoding="utf-8") as f:
                f.write(
                    '{"store":true,"thinking_level":"high"}\n'
                    'event: interaction.created\n'
                    'event: step.delta\n'
                    'data: {"arguments":{"path":"a.go"},"status":"completed"}\n'
                    'event: custom.unknown\n'
                )
            facts = rl.analyze_wire_log(log)
            self.assertEqual(facts["inline_argument_frames"], 1)
            self.assertEqual(facts["fragment_argument_frames"], 0)
            self.assertEqual(facts["store_true"], 1)
            self.assertEqual(facts["store_false"], 0)
            self.assertEqual(facts["unknown_sse_events"], ["custom.unknown"])
            self.assertEqual(facts["thinking_levels"], {"high": 1})
            self.assertEqual(facts["interaction_statuses"], {"completed": 1})
            self.assertIn("WIRE FACTS", rl.format_wire_facts(facts))

    def test_run_sh_wrapper_delegates_env_vars(self):
        with tempfile.TemporaryDirectory() as d:
            fake_manvi = os.path.join(d, "fake-manvi")
            self._write_fake_manvi(fake_manvi, fail_fix=False)
            out_dir = os.path.join(d, "sh-out")
            env = os.environ.copy()
            env.update({
                "GEMINI_API_KEY": "test-key",
                "MODEL": "gemini-3.7-flash",
                "FANOUT": "2",
                "MAX_STEPS": "15",
                "OUT": out_dir,
                "REPEAT": "1",
                "NO_PROXY_CAPTURE": "1",
            })
            p = subprocess.run(
                [
                    os.path.join(rl.HERE, "run.sh"),
                    "--manvi", fake_manvi,
                    "--skip-probe",
                    "--scenarios", "05-lease-and-scope",
                ],
                env=env,
                capture_output=True,
                text=True,
                timeout=30,
            )
            self.assertEqual(p.returncode, 0, p.stderr + p.stdout)
            rows = rl._load_runs(out_dir)
            self.assertEqual(len(rows), 1)
            self.assertEqual(rows[0]["fanout"], 2)
            self.assertTrue(rows[0]["passed"])

    def test_resolve_executable_and_static_subprocess_audit(self):
        import ast

        with tempfile.TemporaryDirectory() as d:
            missing = os.path.join(d, "nope")
            with self.assertRaises(FileNotFoundError):
                rl._resolve_executable(missing, "manvi")
            non_exec = os.path.join(d, "plain.txt")
            with open(non_exec, "w", encoding="utf-8") as f:
                f.write("hello\n")
            os.chmod(non_exec, 0o644)
            with self.assertRaises(FileNotFoundError):
                rl._resolve_executable(non_exec, "manvi")

        src_path = os.path.join(rl.HERE, "run_live.py")
        with open(src_path, encoding="utf-8") as f:
            tree = ast.parse(f.read(), filename=src_path)
        checked = 0
        for node in ast.walk(tree):
            if not isinstance(node, ast.Call):
                continue
            func = node.func
            if (
                isinstance(func, ast.Attribute)
                and isinstance(func.value, ast.Name)
                and func.value.id == "subprocess"
                and func.attr in ("run", "Popen", "call", "check_call", "check_output")
            ):
                checked += 1
                self.assertTrue(node.args, f"subprocess.{func.attr} at L{node.lineno} missing args")
                first_arg = node.args[0]
                self.assertIsInstance(
                    first_arg,
                    ast.List,
                    f"subprocess.{func.attr} at L{node.lineno} must pass a list literal",
                )
                self.assertTrue(first_arg.elts, f"subprocess.{func.attr} at L{node.lineno} empty list")
                self.assertIsInstance(
                    first_arg.elts[0],
                    ast.Constant,
                    f"subprocess.{func.attr} at L{node.lineno} argv[0] must be a static string",
                )
                self.assertIsInstance(
                    first_arg.elts[0].value,
                    str,
                    f"subprocess.{func.attr} at L{node.lineno} argv[0] must be a static string",
                )
                for kw in node.keywords:
                    if kw.arg == "shell":
                        self.assertFalse(
                            isinstance(kw.value, ast.Constant) and kw.value.value,
                            f"subprocess.{func.attr} at L{node.lineno} must not set shell=True",
                        )
        self.assertGreaterEqual(checked, 10)

    def test_reparse_scrubs_secrets_and_repo_paths(self):
        with tempfile.TemporaryDirectory() as d:
            out_dir = os.path.join(d, "out")
            raw_dir = os.path.join(out_dir, "raw")
            os.makedirs(raw_dir, exist_ok=True)
            secret = "AIzaSy-secret-reparse-token-999"
            ndjson_path = os.path.join(raw_dir, "05-lease-and-scope-r0.ndjson")
            with open(ndjson_path, "w", encoding="utf-8") as f:
                f.write(json.dumps({"kind": "step.usage"}) + "\n")
                f.write(json.dumps({"kind": "tool.start", "tool": "devcouncil_next_task", "arguments": {}}) + "\n")
                f.write(json.dumps({"kind": "tool.result", "is_error": False}) + "\n")
                f.write(json.dumps({"kind": "tool.start", "tool": "devcouncil_verify_task", "arguments": {}}) + "\n")
                f.write(json.dumps({"kind": "tool.result", "is_error": False}) + "\n")
                f.write(
                    json.dumps({
                        "kind": "assistant.text",
                        "text": f"No tasks are ready in {rl.REPO_ROOT} (key={secret}).",
                    }) + "\n"
                )
                f.write(json.dumps({"kind": "turn.usage", "input_tokens": 10, "output_tokens": 5}) + "\n")
            with open(os.path.join(out_dir, "runs.jsonl"), "w", encoding="utf-8") as f:
                f.write(json.dumps({
                    "scenario": "05-lease-and-scope",
                    "rep": 0,
                    "fanout": 2,
                    "exit_code": 0,
                    "wall_s": 0.1,
                }) + "\n")

            prev_key = os.environ.get("GEMINI_API_KEY")
            os.environ["GEMINI_API_KEY"] = secret
            try:
                rc = rl.main(["reparse", "--out", out_dir])
            finally:
                if prev_key is None:
                    os.environ.pop("GEMINI_API_KEY", None)
                else:
                    os.environ["GEMINI_API_KEY"] = prev_key
            self.assertEqual(rc, 0)
            rows = rl._load_runs(out_dir)
            self.assertEqual(len(rows), 1)
            self.assertNotIn(secret, rows[0]["final_text"])
            self.assertIn("<redacted>", rows[0]["final_text"])
            self.assertNotIn(rl.REPO_ROOT, rows[0]["final_text"])
            self.assertIn("<repo>", rows[0]["final_text"])


if __name__ == "__main__":
    # verify.sh reads the count from the last line.
    result = unittest.TextTestRunner(verbosity=1).run(
        unittest.defaultTestLoader.loadTestsFromModule(sys.modules[__name__])
    )
    failed = len(result.failures) + len(result.errors)
    print(f"{result.testsRun - failed} passed, {failed} failed")
    sys.exit(0 if result.wasSuccessful() and result.testsRun > 0 else 1)
