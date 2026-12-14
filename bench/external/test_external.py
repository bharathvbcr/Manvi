"""Stdlib-only unit tests for `bench/external/` bridge and reporting.

No GPU, Docker, or network access required. Uses mocked container runner
outputs to verify:
  - container command construction (`:ro` binary mount, pinned sha256 digest,
    scrubbed env allowlist blocking host secrets and git/verifier env vars),
  - `manvi run --json` NDJSON telemetry parsing and all exit codes,
  - non-cheating verifier invariant (official verifier is sole pass/fail
    authority; timeout/container error/missing verdict always `passed: False`),
  - end-to-end `run_suite` episode and `summary.json` generation,
  - strict protocol isolation from internal `bench/tasks/` cells in `mh.pool`
    and `bench/compare.py`,
  - `compare_suite.py` bootstrap 95% CIs, separated literature baselines, and
    loud refusal of paired delta math against unpaired literature scores.
"""
import json
import os
import subprocess
import sys
import tempfile

BENCH_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
if BENCH_DIR not in sys.path:
    sys.path.insert(0, BENCH_DIR)

from external.compare_suite import (  # noqa: E402
    UnpairedReferenceError,
    build_suite_report,
    compute_paired_delta,
    format_report,
    load_reference_scores,
)
from external.container import (  # noqa: E402
    ContainerRunner,
    ManviRunResult,
    TaskSpec,
    VerifierResult,
    build_container_exec_args,
    build_container_run_cmd,
    build_container_start_args,
    scrub_container_env,
    validate_runtime_bin,
    validate_verifier_cmd,
)
from external.protocol import (  # noqa: E402
    canonical_suite,
    external_protocol_block,
    manifest_digest,
    validate_image_digest,
)
from external.run_suite import (  # noqa: E402
    cell_dir_for,
    load_task_manifest,
    run_suite,
)
from external.telemetry import (  # noqa: E402
    parse_manvi_output,
    resolve_verdict,
    stop_reason_for_exit,
)
from mh.checks import FAIL, PASS, check  # noqa: E402
from mh.pool import PROTOCOL_KEYS, merge_conflicts, protocol_drift  # noqa: E402
from mh.runtime import protocol_block, read_episode  # noqa: E402

DIGEST_A = "sha256:" + "a" * 64
DIGEST_B = "sha256:" + "b" * 64
COMMIT_1 = "1111111111111111111111111111111111111111"
COMMIT_2 = "2222222222222222222222222222222222222222"

SAMPLE_NDJSON = "\n".join(
    [
        json.dumps({"kind": "session.start", "session_id": "sess-001", "model": "qwen3.8:27b"}),
        json.dumps({"kind": "tool.start", "call_id": "c1", "tool": "read_file"}),
        json.dumps({"kind": "tool.result", "call_id": "c1", "tool": "read_file", "is_error": False}),
        json.dumps({"kind": "step.usage", "input_tokens": 1200, "output_tokens": 250}),
        json.dumps({"kind": "tool.start", "call_id": "c2", "tool": "run_shell"}),
        json.dumps({"kind": "tool.result", "call_id": "c2", "tool": "run_shell", "is_error": True, "text": "exit 1"}),
        json.dumps({"kind": "step.usage", "input_tokens": 1500, "output_tokens": 300}),
        json.dumps({"kind": "turn.usage", "input_tokens": 2700, "output_tokens": 550}),
        json.dumps({"kind": "turn.end"}),
    ]
)

# --------------------------------------------------------------- 1. Protocol & digests
print("protocol & digests")
check("terminal-bench alias resolves", canonical_suite("terminal-bench") == "terminal-bench-2.0")
check("swe-bench alias resolves", canonical_suite("swe-bench") == "swe-bench-verified")
try:
    canonical_suite("unknown-suite")
    check("unknown suite rejected", False)
except ValueError:
    check("unknown suite rejected", True)

check("valid sha256 digest accepted", validate_image_digest(DIGEST_A) == DIGEST_A)
try:
    validate_image_digest("latest")
    check("mutable tag rejected", False)
except ValueError:
    check("mutable tag rejected", True)
for bad_len in (16, 63, 65):
    try:
        validate_image_digest("sha256:" + "a" * bad_len)
        check(f"truncated/wrong-length sha256 ({bad_len}) rejected", False)
    except ValueError:
        check(f"truncated/wrong-length sha256 ({bad_len}) rejected", True)

check("uniform digest stays verbatim", manifest_digest({"t1": DIGEST_A, "t2": DIGEST_A}) == DIGEST_A)
mixed = manifest_digest({"t1": DIGEST_A, "t2": DIGEST_B})
check("mixed digest is deterministic sha256",
      mixed.startswith("sha256:") and mixed == manifest_digest({"t2": DIGEST_B, "t1": DIGEST_A}))
check("mixed digest changes when one task changes",
      mixed != manifest_digest({"t1": DIGEST_A, "t2": "sha256:" + "c" * 64}))

for k in ("suite", "dataset_revision", "container_image_digest", "manvi_commit"):
    check(f"{k} is in mh.pool.PROTOCOL_KEYS", k in PROTOCOL_KEYS)

internal_proto = protocol_block(
    0, 1800, False, 32768, 4096, 0.6, True,
    env={"node": "box", "gpu": "GH200", "platform": "Linux/aarch64",
         "ollama_version": "0.33.0", "api_provider": None, "api_endpoint": None,
         "client_node": "box"},
)
check("internal protocol_block omits suite key", "suite" not in internal_proto)

ext_proto = external_protocol_block(
    suite="terminal-bench",
    dataset_revision="2.0.0",
    container_image_digest=DIGEST_A,
    manvi_commit=COMMIT_1,
    model="qwen3.8:27b",
    max_steps=500,
    max_wall=1800,
    env={"node": "box", "gpu": "GH200", "platform": "Linux/aarch64",
         "ollama_version": "0.33.0", "api_provider": None, "api_endpoint": None,
         "client_node": "box"},
)
drift = protocol_drift(internal_proto, ext_proto)
check("external vs internal protocol drifts on suite", "suite" in drift, str(drift))
check("external vs internal protocol drifts on dataset_revision", "dataset_revision" in drift)
check("external vs internal protocol drifts on container_image_digest", "container_image_digest" in drift)
check("external vs internal protocol drifts on manvi_commit", "manvi_commit" in drift)

# --------------------------------------------------------------- 2. Container command & env scrubbing
print("container command & env scrubbing")
scrubbed = scrub_container_env(
    {
        "MANVI_MODEL": "qwen3.8:27b",
        "OLLAMA_HOST": "http://127.0.0.1:11434",
        "AWS_SECRET_ACCESS_KEY": "supersecret",
        "GH_TOKEN": "ghp_secret",
        "GITHUB_TOKEN": "ghs_secret",
        "GIT_DIR": "/host/.git",
        "SSH_AUTH_SOCK": "/tmp/ssh",
        "VERIFIER_SECRET": "hidden",
        "ENV_LOCAL_PATH": "/repo/.env.local",
        "RANDOM_HOST_VAR": "leak",
    }
)
check("allowlisted MANVI_MODEL kept", scrubbed.get("MANVI_MODEL") == "qwen3.8:27b")
check("allowlisted OLLAMA_HOST kept", scrubbed.get("OLLAMA_HOST") == "http://127.0.0.1:11434")
check("MANVI_HARNESS_INIT_ENABLED forced false", scrubbed.get("MANVI_HARNESS_INIT_ENABLED") == "false")
for forbidden in ("AWS_SECRET_ACCESS_KEY", "GH_TOKEN", "GITHUB_TOKEN", "GIT_DIR",
                  "SSH_AUTH_SOCK", "VERIFIER_SECRET", "ENV_LOCAL_PATH", "RANDOM_HOST_VAR"):
    check(f"forbidden env {forbidden} stripped", forbidden not in scrubbed)

task_a = TaskSpec(
    task_id="tb-task-a",
    prompt="Fix the failing parser.",
    image="ghcr.io/laude-institute/t-bench/task-a",
    image_digest=DIGEST_A,
    verifier_cmd=["docker", "exec", "{container}", "pytest", "/tests/test_outputs.py"],
)
cmd = build_container_run_cmd(
    runtime_bin="docker",
    manvi_bin="/opt/bin/manvi",
    task=task_a,
    max_steps=120,
    max_wall=900,
    env_overrides={
        "MANVI_MODEL": "qwen3.8:27b",
        "OPENAI_API_KEY": "sk-secret-never-in-argv",
        "GH_TOKEN": "secret",
    },
    container_name="manvi-ext-test",
)
check("mounts manvi binary read-only", "/opt/bin/manvi:/usr/local/bin/manvi:ro" in cmd, str(cmd))
check("uses pinned image@sha256 digest", f"{task_a.image}@{DIGEST_A}" in cmd, str(cmd))
check("applies resource limits",
      "--memory" in cmd and "--cpus" in cmd and "--pids-limit" in cmd, str(cmd))
check("passes --max-steps budget", "--max-steps" in cmd and "120" in cmd, str(cmd))
check("passes --timeout budget", "--timeout" in cmd and "900s" in cmd, str(cmd))
manvi_idx = cmd.index("/usr/local/bin/manvi")
check("invokes manvi run --yolo --json",
      cmd[manvi_idx : manvi_idx + 4] == ["/usr/local/bin/manvi", "run", "--yolo", "--json"],
      str(cmd[manvi_idx:]))
check("secret env not in container cmd", all("GH_TOKEN" not in tok for tok in cmd))
check("allowlisted API key passed by name only (value never in argv)",
      "OPENAI_API_KEY" in cmd and all("sk-secret-never-in-argv" not in tok for tok in cmd),
      str(cmd))

# Runtime allowlist & verifier command validation
check("docker runtime accepted", validate_runtime_bin("docker") == "docker")
check("podman runtime accepted", validate_runtime_bin("podman") == "podman")
for bad_rt in ("sh", "/bin/bash", "nerdctl", "docker; rm -rf /", ""):
    try:
        validate_runtime_bin(bad_rt)
        check(f"untrusted runtime {bad_rt!r} rejected", False)
    except ValueError:
        check(f"untrusted runtime {bad_rt!r} rejected", True)

check("valid docker exec verifier accepted",
      validate_verifier_cmd(task_a.verifier_cmd) == ["pytest", "/tests/test_outputs.py"])
for bad_v in (
    ["true"],
    ["sh", "-c", "id"],
    ["docker", "run", "{container}", "pytest"],
    ["docker", "exec", "--privileged", "{container}", "pytest"],
    ["docker", "exec", "{container}"],
    ["docker", "exec", "{container}", "pytest\x00evil"],
):
    try:
        validate_verifier_cmd(bad_v)
        check(f"untrusted verifier {bad_v!r} rejected", False)
    except ValueError:
        check(f"untrusted verifier {bad_v!r} rejected", True)

# Detached container lifecycle in ContainerRunner.run_episode (mocked subprocess.run)
import external.container as _container_mod  # noqa: E402

_recorded_calls = []


def _fake_subprocess_run(argv, **kwargs):
    _recorded_calls.append((list(argv), dict(kwargs)))
    if argv[:2] == ["docker", "run"]:
        return subprocess.CompletedProcess(argv, 0, stdout="cid123\n", stderr="")
    if argv[:2] == ["docker", "exec"] and "/usr/local/bin/manvi" in argv:
        return subprocess.CompletedProcess(argv, 0, stdout=SAMPLE_NDJSON, stderr="")
    if argv[:2] == ["docker", "exec"]:
        return subprocess.CompletedProcess(argv, 0, stdout="1 passed\n", stderr="")
    if argv[:2] == ["docker", "rm"]:
        return subprocess.CompletedProcess(argv, 0, stdout="", stderr="")
    raise AssertionError(f"unexpected subprocess call: {argv}")


_orig_subproc_run = _container_mod.subprocess.run
_container_mod.subprocess.run = _fake_subprocess_run
try:
    _cr = ContainerRunner(runtime_bin="docker", manvi_bin="/opt/bin/manvi")
    _mres, _vres = _cr.run_episode(
        task_a,
        max_steps=50,
        max_wall=300,
        env_overrides={"OPENAI_API_KEY": "sk-live-secret", "GH_TOKEN": "nope"},
    )
finally:
    _container_mod.subprocess.run = _orig_subproc_run

check("ContainerRunner executes 4 steps (start, exec manvi, exec verifier, rm)",
      len(_recorded_calls) == 4, str([c[0][:3] for c in _recorded_calls]))
check("step 1 starts detached keep-alive container",
      _recorded_calls[0][0][:3] == ["docker", "run", "-d"]
      and _recorded_calls[0][0][-3:] == ["tail", "-f", "/dev/null"],
      str(_recorded_calls[0][0]))
check("step 2 execs manvi with secret in env= and NOT in argv",
      _recorded_calls[1][0][:2] == ["docker", "exec"]
      and all("sk-live-secret" not in tok for tok in _recorded_calls[1][0])
      and _recorded_calls[1][1]["env"].get("OPENAI_API_KEY") == "sk-live-secret"
      and "GH_TOKEN" not in _recorded_calls[1][0],
      str(_recorded_calls[1][0]))
check("step 3 execs official verifier in running container",
      _recorded_calls[2][0][:2] == ["docker", "exec"]
      and _recorded_calls[2][0][-2:] == ["pytest", "/tests/test_outputs.py"],
      str(_recorded_calls[2][0]))
check("step 4 cleans up container with docker rm -f",
      _recorded_calls[3][0][:3] == ["docker", "rm", "-f"],
      str(_recorded_calls[3][0]))
check("ContainerRunner returns verifier pass",
      _mres.returncode == 0 and _vres.passed is True)
check("build_container_start_args includes :ro mount and resource limits",
      "/opt/bin/manvi:/usr/local/bin/manvi:ro" in build_container_start_args(
          manvi_bin="/opt/bin/manvi", task=task_a, container_name="c1"
      ))
_exec_a, _exec_e = build_container_exec_args(
    task=task_a, container_name="c1", max_steps=10, max_wall=60,
    env_overrides={"OPENAI_API_KEY": "sk-hidden"},
)
check("build_container_exec_args keeps secret out of argv",
      "OPENAI_API_KEY" in _exec_a and all("sk-hidden" not in x for x in _exec_a)
      and _exec_e["OPENAI_API_KEY"] == "sk-hidden")

# --------------------------------------------------------------- 3. Telemetry & non-cheating verifier
print("telemetry & non-cheating invariant")
t = parse_manvi_output(SAMPLE_NDJSON, returncode=0)
check("parsed steps == 2", t["steps"] == 2, str(t))
check("parsed tool_calls == 2", t["tool_calls"] == 2, str(t))
check("parsed prompt_tokens == 2700", t["prompt_tokens"] == 2700, str(t))
check("parsed output_tokens == 550", t["output_tokens"] == 550, str(t))
check("parsed tool_errors == 1", t["tool_errors"] == 1, str(t))
check("parsed errors has run_shell failure", len(t["errors"]) == 1 and "run_shell" in t["errors"][0])
check("parsed session_id", t["session_id"] == "sess-001")
check("exit 0 -> finished", t["stop_reason"] == "finished" and t["finished"] is True)

check("exit 2 -> max_steps", stop_reason_for_exit(2) == "max_steps")
check("exit 3 -> output_cap", stop_reason_for_exit(3) == "output_cap")
check("exit 4 -> no_answer", stop_reason_for_exit(4) == "no_answer")
check("exit 5 -> unfinished", stop_reason_for_exit(5) == "unfinished")
check("exit 10 -> verify_failed", stop_reason_for_exit(10) == "verify_failed")
check("exit 11 -> verify_degraded", stop_reason_for_exit(11) == "verify_degraded")
check("timeout -> wall_timeout", stop_reason_for_exit(0, timed_out=True) == "wall_timeout")

# Summary JSON fallback
t_sum = parse_manvi_output(
    json.dumps({"steps": 4, "tool_calls": 6, "prompt_tokens": 900, "output_tokens": 120, "tool_errors": 0}),
    returncode=0,
)
check("summary fallback parses tokens and steps",
      t_sum["steps"] == 4
      and t_sum["tool_calls"] == 6
      and t_sum["prompt_tokens"] == 900
      and t_sum["output_tokens"] == 120)

# Non-cheating invariant checks
check("manvi exit 0 + verifier fail => passed False",
      resolve_verdict(verifier_passed=False) is False)
check("manvi exit 2 + verifier pass => passed True (verifier is sole authority)",
      resolve_verdict(verifier_passed=True) is True)
check("missing verifier verdict (None) => passed False",
      resolve_verdict(verifier_passed=None) is False)
check("string 'true' verifier verdict => passed False",
      resolve_verdict(verifier_passed="true") is False)
check("verifier error => passed False even if flag True",
      resolve_verdict(verifier_passed=True, verifier_error="crash") is False)
check("wall_timeout => passed False even if verifier True",
      resolve_verdict(verifier_passed=True, timed_out=True) is False)
check("container error => passed False even if verifier True",
      resolve_verdict(verifier_passed=True, container_error="docker failed") is False)

# --------------------------------------------------------------- 4. Mocked run_suite end-to-end
print("mocked run_suite end-to-end")


class MockContainerRunner:
    def __init__(self, plan):
        self.plan = plan
        self.calls = []

    def run_episode(self, task, *, max_steps, max_wall, env_overrides=None):
        idx = len([c for c in self.calls if c[0] == task.task_id])
        self.calls.append((task.task_id, max_steps, max_wall, dict(env_overrides or {})))
        return self.plan[(task.task_id, idx)]


task_b = TaskSpec(
    task_id="tb-task-b",
    prompt="Fix the race condition.",
    image="ghcr.io/laude-institute/t-bench/task-b",
    image_digest=DIGEST_B,
    verifier_cmd=["docker", "exec", "{container}", "pytest", "/tests/test_outputs.py"],
)

with tempfile.TemporaryDirectory(prefix="manvi-ext-test-") as tmp:
    # Verify manifest loader
    manifest_path = os.path.join(tmp, "tasks.json")
    with open(manifest_path, "w", encoding="utf-8") as fh:
        json.dump(
            {
                "dataset_revision": "2.0.0-pinned",
                "tasks": [
                    {
                        "task_id": task_a.task_id,
                        "prompt": task_a.prompt,
                        "image": task_a.image,
                        "image_digest": task_a.image_digest,
                        "verifier_cmd": task_a.verifier_cmd,
                    },
                    {
                        "task_id": task_b.task_id,
                        "prompt": task_b.prompt,
                        "image": task_b.image,
                        "image_digest": task_b.image_digest,
                        "verifier_cmd": task_b.verifier_cmd,
                    },
                ],
            },
            fh,
        )
    loaded_tasks, loaded_rev = load_task_manifest(manifest_path)
    check("manifest loads 2 tasks and revision", len(loaded_tasks) == 2 and loaded_rev == "2.0.0-pinned")

    # Path traversal and untrusted verifier manifest rejection
    bad_manifest = os.path.join(tmp, "bad_traversal.json")
    with open(bad_manifest, "w", encoding="utf-8") as fh:
        json.dump(
            {
                "tasks": [
                    {
                        "task_id": "../../escape",
                        "prompt": "p",
                        "image": "img",
                        "image_digest": DIGEST_A,
                        "verifier_cmd": ["docker", "exec", "{container}", "pytest"],
                    }
                ]
            },
            fh,
        )
    try:
        load_task_manifest(bad_manifest)
        check("manifest rejects traversal task_id", False)
    except ValueError:
        check("manifest rejects traversal task_id", True)

    bad_ver_manifest = os.path.join(tmp, "bad_verifier.json")
    with open(bad_ver_manifest, "w", encoding="utf-8") as fh:
        json.dump(
            {
                "tasks": [
                    {
                        "task_id": "ok-task",
                        "prompt": "p",
                        "image": "img",
                        "image_digest": DIGEST_A,
                        "verifier_cmd": ["true"],
                    }
                ]
            },
            fh,
        )
    try:
        load_task_manifest(bad_ver_manifest)
        check("manifest rejects host verifier_cmd ['true']", False)
    except ValueError:
        check("manifest rejects host verifier_cmd ['true']", True)

    for bad_comp in ("../escape", "/abs", "a/b", ".."):
        try:
            cell_dir_for(tmp, "qwen3.8:27b", "full", bad_comp)
            check(f"cell_dir_for rejects traversal tag {bad_comp!r}", False)
        except ValueError:
            check(f"cell_dir_for rejects traversal tag {bad_comp!r}", True)

    # Plan:
    # rep 0: task_a -> manvi exit 0, verifier PASS; task_b -> manvi exit 0, verifier FAIL (non-cheating!)
    # rep 1: task_a -> manvi exit 2 (max_steps), verifier PASS; task_b -> wall_timeout, verifier PASS (forced FAIL!)
    # rep 2: task_a -> manvi exit 0, verifier None (missing -> FAIL); task_b -> manvi exit 0, verifier PASS
    mock_plan = {
        ("tb-task-a", 0): (
            ManviRunResult(returncode=0, stdout=SAMPLE_NDJSON, stderr="", wall_s=12.4),
            VerifierResult(passed=True, exit_code=0, output="all tests passed"),
        ),
        ("tb-task-b", 0): (
            ManviRunResult(returncode=0, stdout=SAMPLE_NDJSON, stderr="", wall_s=15.0),
            VerifierResult(passed=False, exit_code=1, output="AssertionError"),
        ),
        ("tb-task-a", 1): (
            ManviRunResult(returncode=2, stdout=SAMPLE_NDJSON, stderr="", wall_s=20.0),
            VerifierResult(passed=True, exit_code=0, output="all tests passed"),
        ),
        ("tb-task-b", 1): (
            ManviRunResult(returncode=None, stdout=SAMPLE_NDJSON, stderr="", wall_s=1800.0, timed_out=True),
            VerifierResult(passed=True, exit_code=0, output="should be ignored"),
        ),
        ("tb-task-a", 2): (
            ManviRunResult(returncode=0, stdout=SAMPLE_NDJSON, stderr="", wall_s=11.0),
            VerifierResult(passed=None, exit_code=None, output="", error=None),
        ),
        ("tb-task-b", 2): (
            ManviRunResult(returncode=0, stdout=SAMPLE_NDJSON, stderr="", wall_s=14.0),
            VerifierResult(passed=True, exit_code=0, output="all tests passed"),
        ),
    }
    runner = MockContainerRunner(mock_plan)
    results_dir = os.path.join(tmp, "results")
    outdir, summary = run_suite(
        suite="terminal-bench",
        model="qwen3.8:27b",
        tasks=loaded_tasks,
        tag="tb2-mock",
        repeat=3,
        seed=10,
        max_steps=200,
        max_wall=1800,
        config_name="full",
        dataset_revision=loaded_rev,
        manvi_commit=COMMIT_1,
        results_root=results_dir,
        runner=runner,
    )
    check("summary written to cell dir", os.path.isfile(os.path.join(outdir, "summary.json")))
    check("summary has 6 episodes", summary["n"] == 6, str(summary["n"]))
    check("summary has 3 passes (strict verifier authority)", summary["passed"] == 3, str(summary["passed"]))
    check("summary protocol is unanimous (not None)", isinstance(summary.get("protocol"), dict))
    check("summary protocol stamps suite", summary["protocol"]["suite"] == "terminal-bench-2.0")
    check("summary protocol stamps dataset_revision", summary["protocol"]["dataset_revision"] == "2.0.0-pinned")
    check("summary protocol stamps manvi_commit", summary["protocol"]["manvi_commit"] == COMMIT_1)
    check("summary protocol stamps container_image_digest",
          summary["protocol"]["container_image_digest"].startswith("sha256:"))

    ep_b0 = read_episode(os.path.join(outdir, "tb-task-b.rep0.json"), "tb-task-b", 0)
    check("manvi exit 0 + verifier fail wrote passed=False",
          ep_b0["row"]["passed"] is False and ep_b0["row"]["stop_reason"] == "finished")
    ep_a1 = read_episode(os.path.join(outdir, "tb-task-a.rep1.json"), "tb-task-a", 1)
    check("manvi exit 2 + verifier pass wrote passed=True",
          ep_a1["row"]["passed"] is True and ep_a1["row"]["stop_reason"] == "max_steps")
    ep_b1 = read_episode(os.path.join(outdir, "tb-task-b.rep1.json"), "tb-task-b", 1)
    check("wall_timeout wrote passed=False",
          ep_b1["row"]["passed"] is False and ep_b1["row"]["stop_reason"] == "wall_timeout")
    ep_a2 = read_episode(os.path.join(outdir, "tb-task-a.rep2.json"), "tb-task-a", 2)
    check("missing verifier verdict wrote passed=False", ep_a2["row"]["passed"] is False)
    check("row records required telemetry fields",
          all(k in ep_a1["row"] for k in ("passed", "stop_reason", "steps", "tool_calls",
                                          "wall_s", "prompt_tokens", "output_tokens",
                                          "tool_errors", "errors")))

    # --------------------------------------------------------------- 5. Pool isolation in bench/compare.py
    print("protocol isolation in bench/compare.py")
    # Write an internal bench/tasks/ cell with the SAME model & config name ("full")
    # and disjoint repeats (reps 3..5) so ONLY protocol isolation prevents pooling!
    internal_dir = os.path.join(results_dir, "qwen3.8_27b__full__internal")
    os.makedirs(internal_dir, exist_ok=True)
    internal_rows = [
        {"task": t.task_id, "rep": r, "seed": 10 + r, "passed": True, "steps": 3,
         "output_tokens": 100, "stop_reason": "finished", "wall_s": 5.0}
        for r in (3, 4, 5)
        for t in loaded_tasks
    ]
    internal_summary = {
        "model": "qwen3.8:27b",
        "config": summary["config"],
        "n": len(internal_rows),
        "passed": len(internal_rows),
        "pass_rate": 100.0,
        "wall_s": 30.0,
        "output_tokens": 600,
        "protocol": {k: v for k, v in summary["protocol"].items()
                     if k not in ("suite", "dataset_revision", "container_image_digest", "manvi_commit")},
        "rows": internal_rows,
    }
    with open(os.path.join(internal_dir, "summary.json"), "w", encoding="utf-8") as fh:
        json.dump(internal_summary, fh)

    proc = subprocess.run(
        [sys.executable, os.path.join(BENCH_DIR, "compare.py"),
         "--tag", "tb2-mock,internal", "--no-coverage-audit"],
        capture_output=True,
        text=True,
        env=dict(os.environ, MH_RESULTS=results_dir),
        cwd=BENCH_DIR,
    )
    check("compare.py refuses pooling external + internal cells (exit 2)",
          proc.returncode == 2, f"rc={proc.returncode} stderr={proc.stderr}")
    check("refusal names suite protocol drift",
          "suite=" in proc.stderr and "protocol drift" in proc.stderr, proc.stderr)

    # Different manvi_commit also refused
    ext_src_1 = {"dir": "d1", "protocol": dict(summary["protocol"]),
                 "config": summary["config"], "rows": summary["rows"]}
    ext_src_2 = {"dir": "d2", "protocol": dict(summary["protocol"], manvi_commit=COMMIT_2),
                 "config": summary["config"], "rows": internal_rows}
    c_commit = merge_conflicts([ext_src_1, ext_src_2])
    check("different manvi_commit refused", any("manvi_commit" in x for x in c_commit), str(c_commit))

    # Identical external protocol + disjoint repeats pools cleanly
    ext_src_same = {"dir": "d3", "protocol": dict(summary["protocol"]),
                    "config": summary["config"], "rows": internal_rows}
    check("identical external protocol + disjoint reps pools cleanly",
          merge_conflicts([ext_src_1, ext_src_same]) == [])

    # --------------------------------------------------------------- 6. compare_suite.py & no false pairing
    print("compare_suite reporting & no-false-pairing")
    refs = load_reference_scores("terminal-bench")
    check("reference_scores.json has OpenHands baseline",
          any(b["harness"] == "OpenHands" and b["model"] == "claude-haiku-4-5"
              for b in refs["baselines"]))
    check("reference_scores.json has Claude Code baseline",
          any(b["harness"] == "Claude Code" and b["model"] == "claude-opus-4-6"
              for b in refs["baselines"]))
    check("every literature baseline marks has_per_repeat_episodes=False",
          all(b.get("has_per_repeat_episodes") is False and b.get("source_url", "").startswith("https://")
              for b in refs["baselines"]))

    report = build_suite_report("terminal-bench", results_root=results_dir, tags=("tb2-mock",))
    cell_rep = report["measured_cells"]["qwen3.8:27b|full"]
    check("compare_suite computes 3 repeats and 0.5 mean",
          cell_rep["n_repeats"] == 3 and abs(cell_rep["mean"] - 0.5) < 1e-9, str(cell_rep))
    check("compare_suite aggregates prompt_tokens and tool_errors",
          cell_rep["telemetry"]["prompt_tokens_total"] == 6 * 2700
          and cell_rep["telemetry"]["tool_errors_total"] == 6,
          str(cell_rep["telemetry"]))
    check("compare_suite paired_deltas is empty for literature-only refs",
          report["paired_deltas"] == [])

    rendered = format_report(report)
    check("rendered report separates measured and published sections",
          "## Measured Manvi Runs" in rendered
          and "## Published Reference Baselines (Unpaired Literature" in rendered
          and "OpenHands" in rendered
          and "Claude Code" in rendered)

    # Strict refusal of paired delta against literature reference
    manvi_cell_obj = {
        "model": "qwen3.8:27b",
        "protocol": summary["protocol"],
        "rows": summary["rows"],
    }
    try:
        compute_paired_delta(manvi_cell_obj, refs["baselines"][0])
        check("compute_paired_delta refuses unpaired literature baseline", False)
    except UnpairedReferenceError as exc:
        check("compute_paired_delta refuses unpaired literature baseline",
              "has_per_repeat_episodes=false" in str(exc), str(exc))

    # CLI --pair-with OpenHands exits 2
    cli_pair = subprocess.run(
        [sys.executable, os.path.join(BENCH_DIR, "external", "compare_suite.py"),
         "--suite", "terminal-bench", "--tag", "tb2-mock",
         "--results-dir", results_dir, "--pair-with", "OpenHands"],
        capture_output=True,
        text=True,
        cwd=BENCH_DIR,
    )
    check("compare_suite CLI --pair-with literature exits 2",
          cli_pair.returncode == 2 and "REFUSED" in cli_pair.stderr, cli_pair.stderr)

    # CLI --tag internal refused for --suite terminal-bench
    cli_internal = subprocess.run(
        [sys.executable, os.path.join(BENCH_DIR, "external", "compare_suite.py"),
         "--suite", "terminal-bench", "--tag", "internal",
         "--results-dir", results_dir],
        capture_output=True,
        text=True,
        cwd=BENCH_DIR,
    )
    check("compare_suite CLI refuses internal tag under external suite",
          cli_internal.returncode == 2 and "REFUSED" in cli_internal.stderr, cli_internal.stderr)

    # CLI --json-out writes valid JSON
    json_out = os.path.join(tmp, "ext_report.json")
    cli_ok = subprocess.run(
        [sys.executable, os.path.join(BENCH_DIR, "external", "compare_suite.py"),
         "--suite", "terminal-bench", "--tag", "tb2-mock",
         "--results-dir", results_dir, "--json-out", json_out],
        capture_output=True,
        text=True,
        cwd=BENCH_DIR,
    )
    check("compare_suite CLI succeeds and writes JSON",
          cli_ok.returncode == 0 and os.path.isfile(json_out), cli_ok.stderr)
    with open(json_out, "r", encoding="utf-8") as fh:
        written_doc = json.load(fh)
    check("written JSON separates measured_cells and reference_baselines",
          "measured_cells" in written_doc and "reference_baselines" in written_doc)

if FAIL:
    print(f"FAILED {len(FAIL)}/{len(PASS) + len(FAIL)} external bridge tests")
    sys.exit(1)
print(f"ok {len(PASS)} external bridge tests")
