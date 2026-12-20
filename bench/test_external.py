"""Tests for external benchmark integration (Terminal-Bench adapter, importer,
generalized contrast guards, and compare.py --reference-config).

Stdlib only; no network, no Docker, no GPU required.
"""
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
if HERE not in sys.path:
    sys.path.insert(0, HERE)

from external.manvi_tb_agent import (  # noqa: E402
    MANVI_EXIT_CODES,
    ManviTerminalBenchAgent,
    SMOKE_SPLIT_ID,
    map_exit_code,
    parse_manvi_ndjson,
    run_smoke_suite,
)
from import_external import (  # noqa: E402
    ImportValidationError,
    PROTOCOL_BOUNDARIES,
    import_terminal_bench_run,
    local_task_names,
)
from mh.checks import FAIL, PASS, check  # noqa: E402
from mh.pool import (  # noqa: E402
    PROTOCOL_KEYS,
    contrast_conflicts,
    contrast_drift,
    merge_conflicts,
    protocol_drift,
)


def _run_py(script_name, *args, env_extra=None):
    env = dict(os.environ)
    if env_extra:
        env.update(env_extra)
    return subprocess.run(
        [sys.executable, os.path.join(HERE, script_name), *args],
        capture_output=True,
        text=True,
        env=env,
        cwd=HERE,
    )


def _write_tb_run(
    root: Path,
    *,
    agent_name: str,
    model_name: str,
    split_id: str,
    trials: list,
    suite_version: str = "0.2.18",
    agent_version: str = "1.0.0",
    nested_only: bool = False,
) -> Path:
    root.mkdir(parents=True, exist_ok=True)
    if nested_only:
        for t in trials:
            tname = t.get("trial_name") or f"{t['task_id']}.{t.get('rep', 0) + 1}-of-1.2026"
            tdir = root / t["task_id"] / tname
            tdir.mkdir(parents=True, exist_ok=True)
            rec = dict(t)
            rec.setdefault("trial_name", tname)
            rec.setdefault("dataset_version", split_id)
            rec.setdefault("suite_version", suite_version)
            rec.setdefault("agent_name", agent_name)
            rec.setdefault("agent_version", agent_version)
            rec.setdefault("model_name", model_name)
            (tdir / "results.json").write_text(json.dumps(rec), encoding="utf-8")
            if "trajectory" in t:
                logs = tdir / "agent-logs"
                logs.mkdir(parents=True, exist_ok=True)
                (logs / "trajectory.json").write_text(
                    json.dumps(t["trajectory"]), encoding="utf-8"
                )
    else:
        doc = {
            "suite": "terminal-bench",
            "suite_version": suite_version,
            "dataset_name": "terminal-bench",
            "dataset_version": split_id,
            "agent_name": agent_name,
            "agent_version": agent_version,
            "model_name": model_name,
            "results": trials,
        }
        (root / "results.json").write_text(json.dumps(doc), encoding="utf-8")
    return root


# ------------------------------------------------ 1. Generalized pool.py guards
print("generalized contrast_conflicts and contrast_drift")
EXT_PROTO = {
    "external_suite": "terminal-bench",
    "external_suite_version": "0.2.18",
    "external_split_id": "terminal-bench-core==0.1.1",
    "env_api_provider": "anthropic",
    "env_api_endpoint": "https://api.anthropic.com/v1/messages",
    "max_steps": 100,
    "max_wall": 900,
    "temperature": 0.0,
}
MODEL = "anthropic/claude-sonnet-4-20250514"
EXT_TASKS = ["tb-task-a", "tb-task-b", "tb-task-c"]


def _rows(tasks, reps=(0, 1, 2)):
    return [
        {"task": t, "rep": r, "seed": r, "passed": True, "wall_s": 5.0}
        for r in reps for t in tasks
    ]


check(
    "external protocol keys are in PROTOCOL_KEYS",
    all(
        k in PROTOCOL_KEYS
        for k in ("external_suite", "external_suite_version", "external_split_id")
    ),
)
check(
    "contrast_conflicts passes for matching reference_config='manvi'",
    contrast_conflicts(
        {
            (MODEL, "manvi"): _rows(EXT_TASKS),
            (MODEL, "claude-code"): _rows(EXT_TASKS),
        },
        reference_config="manvi",
    ) == [],
)
cc_cell = contrast_conflicts(
    {
        (MODEL, "manvi"): _rows(EXT_TASKS),
        (MODEL, "claude-code"): _rows(EXT_TASKS[:2]),
    },
    reference_config="manvi",
)
check(
    "contrast_conflicts catches cell-level task mismatch for reference_config='manvi'",
    len(cc_cell) == 1 and "`manvi`" in cc_cell[0] and "`claude-code`" in cc_cell[0],
    str(cc_cell),
)
hole_rows = [
    r for r in _rows(EXT_TASKS) if not (r["rep"] == 1 and r["task"] == "tb-task-c")
]
cc_rep = contrast_conflicts(
    {
        (MODEL, "manvi"): _rows(EXT_TASKS),
        (MODEL, "aider"): hole_rows,
    },
    reference_config="manvi",
)
check(
    "contrast_conflicts catches per-repeat task mismatch for reference_config='manvi'",
    len(cc_rep) == 1 and "rep 1" in cc_rep[0] and "`manvi`" in cc_rep[0],
    str(cc_rep),
)
cd_ext = contrast_drift(
    {
        (MODEL, "manvi"): dict(EXT_PROTO),
        (MODEL, "aider"): dict(EXT_PROTO, external_split_id="terminal-bench-core==0.1.0"),
    },
    reference_config="manvi",
)
check(
    "contrast_drift flags split mismatch for reference_config='manvi'",
    len(cd_ext) == 1
    and cd_ext[0][0] == f"{MODEL}: manvi vs aider"
    and cd_ext[0][1] == ["external_split_id"],
    str(cd_ext),
)
check(
    "local vs external protocol cannot pool silently",
    "external_suite" in protocol_drift(
        {"max_steps": 0, "max_wall": 1800},
        EXT_PROTO,
    )
    and merge_conflicts([
        {"dir": "local", "protocol": {"max_steps": 0, "max_wall": 1800},
         "config": {"name": "manvi"}, "rows": _rows(EXT_TASKS, reps=(0,))},
        {"dir": "ext", "protocol": EXT_PROTO,
         "config": {"name": "manvi"}, "rows": _rows(EXT_TASKS, reps=(1,))},
    ]) != [],
)

# ------------------------------------------------ 2. Manvi Terminal-Bench adapter
print("ManviTerminalBenchAgent NDJSON parsing, exit codes, and endpoints")
sample_ndjson = "\n".join([
    json.dumps({"kind": "session.start", "session_id": "s-42", "model": "qwen3.8:27b", "posture": "dev"}),
    "non-json banner line",
    json.dumps({"kind": "tool.start", "call_id": "1", "tool": "read_file", "arguments": {"path": "a.py"}}),
    json.dumps({"kind": "tool.result", "call_id": "1", "tool": "read_file", "is_error": False, "text": "ok"}),
    json.dumps({"kind": "tool.start", "call_id": "2", "tool": "run_shell", "arguments": {"command": "pytest"}}),
    json.dumps({"kind": "tool.result", "call_id": "2", "tool": "run_shell", "is_error": True, "text": "failed"}),
    json.dumps({"kind": "step.usage", "input_tokens": 100, "output_tokens": 50, "reasoning_tokens": 10, "cache_read_tokens": 80}),
    json.dumps({"kind": "step.usage", "input_tokens": 150, "output_tokens": 70, "reasoning_tokens": 5, "cache_read_tokens": 120}),
    json.dumps({"kind": "turn.usage", "input_tokens": 250, "output_tokens": 120}),
    json.dumps({"kind": "verify.report", "verdict": "passed", "paths": ["a.py"], "findings": []}),
    json.dumps({"kind": "assistant.text", "text": "done"}),
])
parsed = parse_manvi_ndjson(sample_ndjson)
check("NDJSON parses session_id and model", parsed["session_id"] == "s-42" and parsed["model"] == "qwen3.8:27b")
check("NDJSON counts steps, tool_calls, and tool_errors",
      parsed["steps_count"] == 2 and parsed["tool_calls"] == 2 and parsed["tool_errors"] == 1,
      str(parsed))
check("NDJSON prefers turn.usage without double counting step.usage",
      parsed["total_input_tokens"] == 250 and parsed["total_output_tokens"] == 120,
      str((parsed["total_input_tokens"], parsed["total_output_tokens"])))
check("NDJSON captures reasoning and cache_read tokens",
      parsed["reasoning_tokens"] == 15 and parsed["cache_read_tokens"] == 200)
check("NDJSON tolerates non-JSON lines", parsed["unparsed_lines"] == ["non-json banner line"])
check("NDJSON captures verify.report", len(parsed["verify_reports"]) == 1)

for code, (exp_fm, exp_sr) in MANVI_EXIT_CODES.items():
    got_fm, got_sr = map_exit_code(code)
    check(f"exit code {code} maps cleanly", (got_fm, got_sr) == (exp_fm, exp_sr),
          f"got {(got_fm, got_sr)}")
check("exit code 11 (verify_not_run) maps to failure_mode='none' and stop_reason='verify_not_run'",
      map_exit_code(11) == ("none", "verify_not_run"),
      str(map_exit_code(11)))
check("timeout maps to agent_timeout/wall_timeout",
      map_exit_code(124, timed_out=True) == ("agent_timeout", "wall_timeout"))
check("unknown exit code maps to unknown_agent_error",
      map_exit_code(77) == ("unknown_agent_error", "error:manvi_exit_77"))

local_agent = ManviTerminalBenchAgent(
    model_name="qwen3.8:27b",
    api_base="http://127.0.0.1:8000/v1",
    max_steps=40,
    timeout_s=120,
)
local_env = local_agent.build_env({"PATH": "/usr/bin", "OPENAI_API_KEY": "sk-secret-value"})
check("local OpenAI-compatible endpoint sets MANVI_LLM_LOCAL_BASE_URL and provider=local",
      local_env.get("MANVI_LLM_LOCAL_BASE_URL") == "http://127.0.0.1:8000/v1"
      and local_env.get("MANVI_LLM_PROVIDER_DEFAULT") == "local"
      and local_env.get("MANVI_LLM_LOCAL_MODEL") == "qwen3.8:27b")

# The adapter routes manvi through environment variables, so a name manvi does
# not read is a run that silently goes to the default provider while the
# trajectory records the requested routing. Every MANVI_ name it writes must be
# one docs/CLI_AND_CONFIGURATION.md documents (that file is the documented set
# of variables manvi reads, enforced by the Go env-doc ratchet).
_cli_doc = (Path(HERE).parent / "docs" / "CLI_AND_CONFIGURATION.md").read_text(encoding="utf-8")
_documented_env = set(re.findall(r"`(MANVI_[A-Z0-9_]+)`", _cli_doc))
_written_env = {k for k in local_env if k.startswith("MANVI_")}
check("every MANVI_ variable the adapter writes is one manvi documents and reads",
      bool(_documented_env) and _written_env <= _documented_env,
      str(sorted(_written_env - _documented_env)))

cloud_agent = ManviTerminalBenchAgent(
    model_name="anthropic/claude-sonnet-4-20250514",
    provider="anthropic",
    max_steps=50,
    timeout_s=300,
)
cloud_env = cloud_agent.build_env({"PATH": "/usr/bin", "ANTHROPIC_API_KEY": "sk-ant-secret"})
check("cloud provider sets MANVI_LLM_PROVIDER_DEFAULT and MANVI_MODEL",
      cloud_env.get("MANVI_LLM_PROVIDER_DEFAULT") == "anthropic"
      and cloud_env.get("MANVI_MODEL") == "anthropic/claude-sonnet-4-20250514"
      and "MANVI_LLM_LOCAL_BASE_URL" not in cloud_env)


class _FakeSession:
    def __init__(self, rc, stdout):
        self.rc = rc
        self.stdout = stdout
        self.calls = []

    def exec_command(self, cmd, input_text, env, timeout):
        self.calls.append((cmd, input_text, timeout))
        return {"exit_code": self.rc, "stdout": self.stdout, "stderr": "", "timed_out": False}


with tempfile.TemporaryDirectory() as tmp:
    logdir = Path(tmp) / "logs"
    fake_sess = _FakeSession(10, sample_ndjson)
    agent = ManviTerminalBenchAgent(
        model_name="qwen3.8:27b",
        api_base="http://127.0.0.1:8000/v1",
        env_overrides={"ANTHROPIC_API_KEY": "sk-must-not-leak"},
    )
    res = agent.perform_task("fix bug", session=fake_sess, logging_dir=logdir)
    check("session perform_task handles exit 10 cleanly",
          res.exit_code == 10 and res.stop_reason == "verify_failed")
    traj_text = (logdir / "trajectory.json").read_text(encoding="utf-8")
    check("trajectory.json is written and never leaks secret keys",
          "sk-must-not-leak" not in traj_text and "ANTHROPIC_API_KEY" not in traj_text)
    traj_doc = json.loads(traj_text)
    check("trajectory records token counts and exit_code",
          traj_doc["total_input_tokens"] == 250
          and traj_doc["total_output_tokens"] == 120
          and traj_doc["exit_code"] == 10)

    # TmuxSession path: binary staging via copy_to_container + log extraction
    # via container.get_archive + TimeoutError handling.
    import io
    import tarfile

    def _tar_bytes(name, content):
        buf = io.BytesIO()
        raw = content.encode("utf-8")
        info = tarfile.TarInfo(name=name)
        info.size = len(raw)
        with tarfile.open(fileobj=buf, mode="w") as tf:
            tf.addfile(info, io.BytesIO(raw))
        return [buf.getvalue()]

    class _FakeContainer:
        def __init__(self, files):
            self.files = files

        def get_archive(self, path):
            if path not in self.files:
                raise KeyError(path)
            return _tar_bytes(os.path.basename(path), self.files[path]), {}

    class _FakeTmuxSession:
        def __init__(self, container, raise_timeout=False):
            self.container = container
            self.raise_timeout = raise_timeout
            self.copied = []
            self.sent = []
            self._marker = None

        def copy_to_container(self, paths, container_dir=None, container_filename=None):
            self.copied.append((str(paths), container_dir, container_filename))

        def send_keys(self, keys, block=True, max_timeout_sec=None):
            self.sent.append(keys[0])
            m = re.search(r"(__MANVI_DONE_\d+__)", keys[0])
            if m:
                self._marker = m.group(1)
            if self.raise_timeout:
                raise TimeoutError("tmux timeout")

        def capture_pane(self):
            return f"{self._marker}:0\n"

    fake_bin = Path(tmp) / "fake-manvi"
    fake_bin.write_text("#!/bin/sh\n", encoding="utf-8")
    tmux_ok = _FakeTmuxSession(
        _FakeContainer({
            "/tmp/manvi_stdout.ndjson": sample_ndjson,
            "/tmp/manvi_stderr.log": "warn: sample stderr",
        })
    )
    tmux_agent = ManviTerminalBenchAgent(
        model_name="qwen2.5-coder-1.5b-instruct",
        manvi_bin=str(fake_bin),
        api_base="http://127.0.0.1:8080/v1",
    )
    res_tmux = tmux_agent.perform_task("hello", session=tmux_ok, logging_dir=Path(tmp) / "tmux_ok")
    check("TmuxSession stages host manvi_bin into /usr/local/bin/manvi",
          len(tmux_ok.copied) == 1
          and tmux_ok.copied[0][1] == "/usr/local/bin"
          and tmux_ok.copied[0][2] == "manvi"
          and "/usr/local/bin/manvi" in tmux_ok.sent[0])
    check("TmuxSession extracts stdout/stderr via container.get_archive",
          res_tmux.exit_code == 0
          and res_tmux.total_input_tokens == 250
          and res_tmux.total_output_tokens == 120)

    tmux_to = _FakeTmuxSession(
        _FakeContainer({"/tmp/manvi_stdout.ndjson": sample_ndjson}),
        raise_timeout=True,
    )
    res_to = tmux_agent.perform_task("slow", session=tmux_to, logging_dir=Path(tmp) / "tmux_to")
    check("TmuxSession catches TimeoutError and still extracts partial trajectory",
          res_to.exit_code == 124
          and res_to.stop_reason == "wall_timeout"
          and res_to.failure_mode == "agent_timeout"
          and res_to.total_input_tokens == 250)

# Pinned 10-task multi-language split manifest sanity check
_manifest_path = Path(HERE) / "external" / "tb-core-0.1.1-local-h2h-v1.json"
_manifest = json.loads(_manifest_path.read_text(encoding="utf-8"))
_manifest_ids = [t["task_id"] for t in _manifest.get("tasks", [])]
check("pinned local h2h manifest has 10 unique tasks with zero bench/tasks/ collisions",
      len(_manifest_ids) == 10
      and len(set(_manifest_ids)) == 10
      and not (set(_manifest_ids) & local_task_names()),
      str(_manifest_ids))

# ------------------------------------------------ 3. End-to-end smoke + import + compare
print("end-to-end smoke run -> import_external -> compare.py --reference-config manvi")
with tempfile.TemporaryDirectory() as tmp:
    tmp_path = Path(tmp)
    smoke_out = tmp_path / "tb-smoke-manvi"
    smoke_res = run_smoke_suite(
        out_dir=smoke_out,
        model_name="smoke-model-1",
        repeats=3,
    )
    check("smoke suite runs 3 tasks x 3 repeats = 9 trials",
          len(smoke_res["results"]) == 9)
    check("mock-CLI plumbing check: the scripted mock resolves 6/9 by construction "
          "(2 solved, 1 exit-2 step_ceiling per repeat); not a score",
          smoke_res["n_resolved"] == 6 and smoke_res["n_unresolved"] == 3,
          str((smoke_res["n_resolved"], smoke_res["n_unresolved"])))
    check("smoke results are labelled as a scripted-mock plumbing check",
          smoke_res.get("manvi_binary") == "scripted-mock"
          and smoke_res.get("plumbing_check") is True,
          str((smoke_res.get("manvi_binary"), smoke_res.get("plumbing_check"))))
    exit2_trials = [t for t in smoke_res["results"] if t["exit_code"] == 2]
    check("smoke suite records non-zero exit code 2 cleanly",
          len(exit2_trials) == 3
          and all(t["stop_reason"] == "step_ceiling" and t["is_resolved"] is False
                  for t in exit2_trials))
    check("smoke suite writes per-trial trajectory.json",
          len(list(smoke_out.rglob("trajectory.json"))) == 9)

    # Create two external-agent runs on the exact same pinned split and model:
    # - claude-code: 1/3 passed per repeat (Δ = +1/3 for manvi)
    # - aider: 3/3 passed per repeat (Δ = -1/3 for manvi), using nested-only layout
    cc_trials = []
    aider_trials = []
    for rep in range(3):
        for idx, tid in enumerate(["tb-smoke-hello-file", "tb-smoke-fix-math", "tb-smoke-json-normalize"]):
            cc_trials.append({
                "task_id": tid,
                "trial_name": f"{tid}.{rep + 1}-of-3.2026-12-15",
                "is_resolved": idx == 0,
                "failure_mode": "none" if idx == 0 else "unknown_agent_error",
                "agent_started_at": "2026-12-15T00:00:00Z",
                "agent_ended_at": "2026-12-15T00:00:12Z",
                "total_input_tokens": 300,
                "total_output_tokens": 90,
                "seed": rep,
            })
            aider_trials.append({
                "task_id": tid,
                "trial_name": f"{tid}.{rep + 1}-of-3.2026-12-15",
                "is_resolved": True,
                "failure_mode": "none",
                "wall_s": 8.5,
                "seed": rep,
                "trajectory": {
                    "total_input_tokens": 220,
                    "total_output_tokens": 75,
                    "steps_count": 3,
                    "tool_calls": 2,
                    "tool_errors": 0,
                },
            })

    cc_dir = _write_tb_run(
        tmp_path / "tb-claude-code",
        agent_name="claude-code",
        agent_version="1.0.24",
        model_name="smoke-model-1",
        split_id=SMOKE_SPLIT_ID,
        trials=cc_trials,
    )
    aider_dir = _write_tb_run(
        tmp_path / "tb-aider",
        agent_name="aider",
        agent_version="0.82.0",
        model_name="smoke-model-1",
        split_id=SMOKE_SPLIT_ID,
        trials=aider_trials,
        nested_only=True,
    )

    results_root = tmp_path / "results"
    for in_dir, harness in ((smoke_out, "manvi"), (cc_dir, "claude-code"), (aider_dir, "aider")):
        r_imp = _run_py(
            "import_external.py",
            "--input", str(in_dir),
            "--tag", "tb-smoke",
            "--results-dir", str(results_root),
            "--harness", harness,
            "--provider", "local-mock",
            "--endpoint", "http://127.0.0.1:11434/v1",
        )
        check(f"import_external.py imports {harness} cleanly", r_imp.returncode == 0,
              r_imp.stderr[-300:])

    # Verify provenance preserved in summary.json
    manvi_summary = json.loads(
        (results_root / "smoke-model-1__manvi__tb-smoke" / "summary.json").read_text()
    )
    ep_prov = manvi_summary.get("external_provenance") or {}
    check("summary.json preserves external provenance and protocol boundaries",
          ep_prov.get("suite") == "terminal-bench"
          and ep_prov.get("split_id") == SMOKE_SPLIT_ID
          and ep_prov.get("harness") == "manvi"
          and ep_prov.get("protocol_boundaries") == PROTOCOL_BOUNDARIES,
          str(ep_prov))
    manvi_proto = manvi_summary.get("protocol") or {}
    check("imported cell protocol conforms to shared protocol_schema.json contract",
          manvi_proto.get("protocol_schema_version") is not None
          and manvi_proto.get("strict_tool_decoding") is False
          and all(k in manvi_proto for k in PROTOCOL_KEYS),
          str(sorted(set(PROTOCOL_KEYS) - set(manvi_proto))))
    aider_summary = json.loads(
        (results_root / "smoke-model-1__aider__tb-smoke" / "summary.json").read_text()
    )
    check("nested-only import enriches tokens and steps from trajectory.json",
          aider_summary["prompt_tokens"] == 220 * 9
          and aider_summary["output_tokens"] == 75 * 9
          and aider_summary["tool_calls"] == 2 * 9,
          str({k: aider_summary[k] for k in ("prompt_tokens", "output_tokens", "tool_calls")}))

    # Run compare.py --reference-config manvi
    stats_out = tmp_path / "compare-manvi.json"
    r_cmp = _run_py(
        "compare.py",
        "--tag", "tb-smoke",
        "--reference-config", "manvi",
        "--no-coverage-audit",
        "--json-out", str(stats_out),
        env_extra={"MH_RESULTS": str(results_root)},
    )
    check("compare.py --reference-config manvi exits 0 without config 'full'",
          r_cmp.returncode == 0, r_cmp.stderr[-400:])
    doc = json.loads(stats_out.read_text(encoding="utf-8"))
    check("compare.py records reference_config='manvi'",
          doc.get("reference_config") == "manvi")
    check("compare.py omits internal H1/H2 confirmatory block for external reference",
          "confirmatory" not in doc)
    d_cc = doc["deltas"].get("smoke-model-1|claude-code") or {}
    d_ai = doc["deltas"].get("smoke-model-1|aider") or {}
    check("paired delta manvi - claude-code equals +1/3",
          abs(d_cc.get("mean", 0) - (1.0 / 3.0)) < 1e-9 and d_cc.get("n") == 3,
          str(d_cc))
    check("paired delta manvi - aider equals -1/3",
          abs(d_ai.get("mean", 0) - (-1.0 / 3.0)) < 1e-9 and d_ai.get("n") == 3,
          str(d_ai))
    check("clean external comparison reports no contrast_drift",
          not doc.get("contrast_drift"))

    # Protocol drift check: import a third comparator with a different endpoint
    oh_dir = _write_tb_run(
        tmp_path / "tb-openhands",
        agent_name="openhands",
        model_name="smoke-model-1",
        split_id=SMOKE_SPLIT_ID,
        trials=cc_trials,
    )
    import_terminal_bench_run(
        input_dirs=[oh_dir],
        results_dir=results_root,
        tag="tb-smoke",
        harness="openhands",
        provider="anthropic",
        endpoint="https://api.anthropic.com/v1/messages",
    )
    drift_out = tmp_path / "compare-drift.json"
    r_drift = _run_py(
        "compare.py",
        "--tag", "tb-smoke",
        "--reference-config", "manvi",
        "--no-coverage-audit",
        "--json-out", str(drift_out),
        env_extra={"MH_RESULTS": str(results_root)},
    )
    check("compare.py flags endpoint drift against reference_config='manvi'",
          r_drift.returncode == 0 and "different protocols" in r_drift.stdout,
          r_drift.stdout[-400:])
    drift_doc = json.loads(drift_out.read_text(encoding="utf-8"))
    cd_list = drift_doc.get("contrast_drift") or []
    check("contrast_drift names env_api_endpoint and manvi vs openhands",
          any(
              item["contrast"] == "smoke-model-1: manvi vs openhands"
              and "env_api_endpoint" in item["keys"]
              for item in cd_list
          ),
          str(cd_list))

    # Empty --reference-config is refused with exit 2
    r_bad_ref = _run_py(
        "compare.py",
        "--tag", "tb-smoke",
        "--reference-config", "   ",
        env_extra={"MH_RESULTS": str(results_root)},
    )
    check("empty --reference-config exits 2", r_bad_ref.returncode == 2)

# ------------------------------------------------ 4. Importer validation refusals
print("import_external.py fail-closed validation")
with tempfile.TemporaryDirectory() as tmp:
    tmp_path = Path(tmp)
    out_res = tmp_path / "res"

    def _expect_refusal(label, fn):
        try:
            fn()
            check(f"refuses {label}", False, "did not raise ImportValidationError")
        except ImportValidationError:
            check(f"refuses {label}", True)

    # 4a. Malformed JSON
    bad_json_dir = tmp_path / "bad_json"
    bad_json_dir.mkdir()
    (bad_json_dir / "results.json").write_text("{broken", encoding="utf-8")
    _expect_refusal(
        "malformed JSON",
        lambda: import_terminal_bench_run([bad_json_dir], out_res, "t", split_id="s1", model="m", harness="h"),
    )

    # 4b. Non-boolean is_resolved
    bad_bool_dir = _write_tb_run(
        tmp_path / "bad_bool",
        agent_name="aider",
        model_name="m1",
        split_id="s1",
        trials=[{"task_id": "tb-x", "is_resolved": "true", "rep": 0}],
    )
    _expect_refusal(
        "non-boolean is_resolved",
        lambda: import_terminal_bench_run([bad_bool_dir], out_res, "t"),
    )

    # 4c. Mixed splits inside one input directory
    mixed_dir = _write_tb_run(
        tmp_path / "mixed_split",
        agent_name="aider",
        model_name="m1",
        split_id="s1",
        trials=[
            {"task_id": "tb-a", "is_resolved": True, "rep": 0, "dataset_version": "s1"},
            {"task_id": "tb-b", "is_resolved": False, "rep": 0, "dataset_version": "s2"},
        ],
    )
    _expect_refusal(
        "mixed task splits",
        lambda: import_terminal_bench_run([mixed_dir], out_res, "t"),
    )

    # 4d. Mismatching --split-id flag
    clean_dir = _write_tb_run(
        tmp_path / "clean_s1",
        agent_name="aider",
        model_name="m1",
        split_id="s1",
        trials=[{"task_id": "tb-a", "is_resolved": True, "rep": 0}],
    )
    _expect_refusal(
        "mismatching --split-id",
        lambda: import_terminal_bench_run([clean_dir], out_res, "t", split_id="s2"),
    )

    # 4e. Duplicate (task_id, rep)
    dup_dir = _write_tb_run(
        tmp_path / "dup_pair",
        agent_name="aider",
        model_name="m1",
        split_id="s1",
        trials=[
            {"task_id": "tb-a", "is_resolved": True, "rep": 0},
            {"task_id": "tb-a", "is_resolved": False, "rep": 0},
        ],
    )
    _expect_refusal(
        "duplicate (task_id, rep)",
        lambda: import_terminal_bench_run([dup_dir], out_res, "t"),
    )

    # 4f. Collision with local bench/tasks/ task name
    local_sample = sorted(local_task_names())[0]
    collide_dir = _write_tb_run(
        tmp_path / "local_collide",
        agent_name="aider",
        model_name="m1",
        split_id="s1",
        trials=[{"task_id": local_sample, "is_resolved": True, "rep": 0}],
    )
    _expect_refusal(
        f"collision with local task {local_sample!r}",
        lambda: import_terminal_bench_run([collide_dir], out_res, "t"),
    )

    # 4g. CLI exits 2 cleanly without traceback on malformed input
    r_cli_bad = _run_py(
        "import_external.py",
        "--input", str(mixed_dir),
        "--tag", "t",
        "--results-dir", str(out_res),
    )
    check("CLI exits 2 without traceback on mixed split",
          r_cli_bad.returncode == 2 and "Traceback" not in r_cli_bad.stderr,
          r_cli_bad.stderr[-200:])

# ------------------------------------------------ 5. Unified v4 protocol & null-aware telemetry contracts
print("unified v4 protocol factory & null-aware telemetry contracts")
from mh.pool import (BOOL_PROTOCOL_KEYS, PROTOCOL_SCHEMA_VERSION,  # noqa: E402
                     protocol_drift, task_set_digest)
from mh.runtime import is_starved_episode, protocol_block  # noqa: E402
from mh.stats import usable_rows  # noqa: E402

with tempfile.TemporaryDirectory() as tmp:
    tmp_path = Path(tmp)
    res_root = tmp_path / "results"

    # 5a. All Python emitters produce self-consistent v4 stamps (protocol_drift(p, p) == []).
    local_proto = protocol_block(
        max_steps=40, max_wall=600, share_gpu=False,
        num_ctx=32768, num_predict=4096, temperature=0.2, think=False,
        env={"node": "box", "gpu": "gpu0", "platform": "Linux/x86_64",
             "ollama_version": "0.6.0", "api_provider": None,
             "api_endpoint": None, "client_node": "box"},
        task_ids=["alpha", "beta"], repeat_count=3,
    )
    check("protocol_block produces a self-consistent v4 stamp",
          local_proto.get("protocol_schema_version") == PROTOCOL_SCHEMA_VERSION
          and PROTOCOL_SCHEMA_VERSION == 4
          and local_proto.get("task_set_digest") == task_set_digest(["beta", "alpha"])
          and local_proto.get("repeat_count") == 3
          and all(isinstance(local_proto.get(k), bool) for k in BOOL_PROTOCOL_KEYS)
          and protocol_drift(local_proto, local_proto) == [],
          str(protocol_drift(local_proto, local_proto)))

    # 5b. External run with missing telemetry + agent_timeout (no trajectory)
    notel_trials = []
    for rep in range(3):
        notel_trials.append({
            "task_id": "tb-notel-pass",
            "trial_name": f"tb-notel-pass.{rep + 1}-of-3.2026-12-15",
            "is_resolved": True,
            "failure_mode": "none",
            "seed": rep,
        })
        notel_trials.append({
            "task_id": "tb-notel-timeout",
            "trial_name": f"tb-notel-timeout.{rep + 1}-of-3.2026-12-15",
            "is_resolved": False,
            "failure_mode": "agent_timeout",
            "seed": rep,
        })
    notel_dir = _write_tb_run(
        tmp_path / "tb-notel",
        agent_name="claude-code",
        model_name="notel-model-1",
        split_id="tb-notel-v1",
        trials=notel_trials,
    )
    cell_dir, notel_summary = import_terminal_bench_run(
        input_dirs=[notel_dir],
        results_dir=res_root,
        tag="tb-notel",
        harness="claude-code",
        provider="anthropic",
        endpoint="https://api.anthropic.com/v1/messages",
    )
    notel_proto = notel_summary["protocol"]
    check("import_terminal_bench_run produces a self-consistent v4 stamp with task_set_digest and repeat_count",
          notel_proto.get("protocol_schema_version") == PROTOCOL_SCHEMA_VERSION
          and notel_proto.get("task_set_digest") == task_set_digest(["tb-notel-pass", "tb-notel-timeout"])
          and notel_proto.get("repeat_count") == 3
          and all(isinstance(notel_proto.get(k), bool) for k in BOOL_PROTOCOL_KEYS)
          and protocol_drift(notel_proto, notel_proto) == [],
          str((notel_proto.get("task_set_digest"), notel_proto.get("repeat_count"),
               protocol_drift(notel_proto, notel_proto))))

    # Episode rows preserve None for absent telemetry fields.
    notel_rows = notel_summary["rows"]
    check("imported rows preserve None for absent steps/tokens/tool_calls/tool_errors/wall_s",
          len(notel_rows) == 6
          and all(
              r[k] is None
              for r in notel_rows
              for k in ("steps", "prompt_tokens", "output_tokens",
                        "tool_calls", "tool_errors", "wall_s")
          ),
          str(notel_rows[0]))

    # summary.json records None for unrecorded totals and derived rates.
    check("summary.json records None for unrecorded totals and rates",
          all(
              notel_summary[k] is None
              for k in ("wall_s", "prompt_tokens", "output_tokens",
                        "tool_calls", "tool_errors",
                        "tool_error_rate_per_episode",
                        "tool_error_rate_per_call")
          ),
          str({k: notel_summary[k] for k in (
              "wall_s", "prompt_tokens", "output_tokens",
              "tool_calls", "tool_errors",
              "tool_error_rate_per_episode", "tool_error_rate_per_call")}))

    # Timed-out external trials without telemetry are NOT starved and stay in usable_rows.
    timeout_rows = [r for r in notel_rows if r["stop_reason"] == "wall_timeout"]
    check("imported agent_timeout rows without telemetry return False from is_starved_episode",
          len(timeout_rows) == 3
          and all(not is_starved_episode(r) for r in timeout_rows),
          str(timeout_rows))
    check("timed-out external rows without telemetry remain in usable_rows",
          len(usable_rows(notel_rows)) == 6,
          f"usable={len(usable_rows(notel_rows))}/6")

    # 5c. Regression gate fails closed (missing_baseline_metric / unmeasurable) instead of passing 0.0.
    base_json = tmp_path / "notel-baseline.json"
    r_base = _run_py(
        "compare.py",
        "--tag", "tb-notel",
        "--reference-config", "claude-code",
        "--no-coverage-audit",
        "--json-out", str(base_json),
        env_extra={"MH_RESULTS": str(res_root)},
    )
    check("compare.py builds baseline report on imported cell without telemetry",
          r_base.returncode == 0, r_base.stderr[-300:])

    gate_json = tmp_path / "notel-gate.json"
    r_gate = _run_py(
        "compare.py",
        "--tag", "tb-notel",
        "--reference-config", "claude-code",
        "--no-coverage-audit",
        "--baseline", str(base_json),
        "--max-prompt-tokens-increase", "0.10",
        "--max-tool-errors-increase", "0.10",
        "--fail-on-regression",
        "--json-out", str(gate_json),
        env_extra={"MH_RESULTS": str(res_root)},
    )
    gate_doc = json.loads(gate_json.read_text(encoding="utf-8"))
    rg = gate_doc.get("regression_gate") or {}
    cell_mv = ((rg.get("cells") or {}).get("notel-model-1|claude-code") or {}).get("metrics") or {}
    check("compare.py --baseline --fail-on-regression fails closed with missing_baseline_metric",
          r_gate.returncode == 1
          and rg.get("passed") is False
          and cell_mv.get("prompt_tokens", {}).get("status") == "missing_baseline_metric"
          and cell_mv.get("tool_errors", {}).get("status") == "missing_baseline_metric",
          f"rc={r_gate.returncode} rg={rg}")

    # Baseline WITH telemetry vs current WITHOUT telemetry -> unmeasurable.
    base_with_tel = json.loads(base_json.read_text(encoding="utf-8"))
    cm = base_with_tel["cell_metrics"]["notel-model-1|claude-code"]
    cm["prompt_tokens"] = {"n_repeats": 3, "n_usable": 6, "by_repeat": {},
                           "mean": 100.0, "lo": 95.0, "hi": 105.0}
    cm["tool_errors"] = {"n_repeats": 3, "n_usable": 6, "by_repeat": {},
                         "mean": 0.5, "lo": 0.0, "hi": 1.0}
    base_with_tel_path = tmp_path / "tel-baseline.json"
    base_with_tel_path.write_text(json.dumps(base_with_tel), encoding="utf-8")

    unm_json = tmp_path / "notel-unmeasurable.json"
    r_unm = _run_py(
        "compare.py",
        "--tag", "tb-notel",
        "--reference-config", "claude-code",
        "--no-coverage-audit",
        "--baseline", str(base_with_tel_path),
        "--max-prompt-tokens-increase", "0.10",
        "--max-tool-errors-increase", "0.10",
        "--fail-on-regression",
        "--json-out", str(unm_json),
        env_extra={"MH_RESULTS": str(res_root)},
    )
    unm_doc = json.loads(unm_json.read_text(encoding="utf-8"))
    rg_unm = unm_doc.get("regression_gate") or {}
    unm_mv = ((rg_unm.get("cells") or {}).get("notel-model-1|claude-code") or {}).get("metrics") or {}
    check("compare.py --baseline --fail-on-regression reports unmeasurable when candidate lacks telemetry",
          r_unm.returncode == 1
          and rg_unm.get("passed") is False
          and unm_mv.get("prompt_tokens", {}).get("status") == "unmeasurable"
          and unm_mv.get("tool_errors", {}).get("status") == "unmeasurable",
          f"rc={r_unm.returncode} rg={rg_unm}")

    # 5d. Multiple single-attempt (.1-of-1.) directories import as distinct repeats 0, 1, 2.
    interleaved_dirs = []
    for rep_idx in range(3):
        d = _write_tb_run(
            tmp_path / f"tb-interleaved-rep{rep_idx}",
            agent_name="terminus-2",
            model_name="local-test-model",
            split_id="tb-interleaved-v1",
            trials=[{
                "task_id": "ext-alpha",
                "trial_name": f"ext-alpha.1-of-1.2026-12-19__00-0{rep_idx}-00",
                "is_resolved": (rep_idx % 2 == 0),
                "failure_mode": "unset",
                "wall_s": 10.0 + rep_idx,
            }],
        )
        interleaved_dirs.append(d)
    _, interleaved_summary = import_terminal_bench_run(
        input_dirs=interleaved_dirs,
        results_dir=res_root,
        tag="tb-interleaved",
        harness="terminus-2",
        provider="local-llamacpp",
        endpoint="http://127.0.0.1:8080/v1",
    )
    interleaved_reps = sorted(r["rep"] for r in interleaved_summary["rows"])
    check("multi-dir import of 1-of-1 interleaved runs assigns reps [0, 1, 2]",
          interleaved_reps == [0, 1, 2]
          and interleaved_summary["n"] == 3
          and interleaved_summary["passed"] == 2,
          f"reps={interleaved_reps} summary={interleaved_summary.get('n')}/{interleaved_summary.get('passed')}")

print()
print(f"{len(PASS)} passed, {len(FAIL)} failed")
if FAIL:
    sys.exit(1)
