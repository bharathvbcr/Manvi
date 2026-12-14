#!/usr/bin/env python3
"""Multi-turn local server compaction and KV cache benchmark runner.

Drives the compiled `manvi run --json` binary directly against configurable
local OpenAI-compatible endpoints (Ollama, vLLM, LM Studio, or custom URL).
Each task x repeat trial runs in a fresh isolated temporary workspace and
state directory with pinned seeds and no cloud API keys.
"""
import argparse
import datetime
import json
import os
import shutil
import subprocess
import sys
import tempfile
import time

_HERE = os.path.dirname(os.path.abspath(__file__))
if _HERE not in sys.path:
    sys.path.insert(0, _HERE)

from metrics import (  # noqa: E402
    parse_ndjson_stream,
    summarize_report,
    summarize_trial_telemetry,
)

REPO_ROOT = os.path.abspath(os.path.join(_HERE, "..", ".."))
TASKS_DIR = os.path.join(_HERE, "tasks")

SERVER_DEFAULTS = {
    "ollama": "http://127.0.0.1:11434/v1",
    "vllm": "http://127.0.0.1:8000/v1",
    "lm-studio": "http://127.0.0.1:1234/v1",
    "openai-compatible": "http://127.0.0.1:8080/v1",
}

# Safe non-credential environment variables forwarded to isolated subprocesses.
_ALLOWED_ENV_KEYS = (
    "PATH",
    "USER",
    "LOGNAME",
    "LANG",
    "LC_ALL",
    "LC_CTYPE",
    "TERM",
    "TMPDIR",
    "TEMP",
    "TMP",
    "TZ",
    "SYSTEMROOT",
    "COMSPEC",
    "PATHEXT",
    "WINDIR",
)


def _base_sanitized_env(home_dir):
    """Build a minimal allowlisted environment free of host credentials."""
    env = {k: os.environ[k] for k in _ALLOWED_ENV_KEYS if k in os.environ}
    env["HOME"] = home_dir
    return env


def git_commit_sha(repo_root=REPO_ROOT):
    try:
        out = subprocess.check_output(
            ["git", "rev-parse", "HEAD"],
            cwd=repo_root,
            stderr=subprocess.DEVNULL,
            text=True,
        )
        return out.strip()
    except (OSError, subprocess.SubprocessError):
        return "unknown"


def discover_tasks(tasks_dir=TASKS_DIR, selected=None):
    tasks = []
    for name in sorted(os.listdir(tasks_dir)):
        tdir = os.path.join(tasks_dir, name)
        meta_path = os.path.join(tdir, "task.json")
        if not os.path.isdir(tdir) or not os.path.isfile(meta_path):
            continue
        if selected and name not in selected:
            continue
        with open(meta_path, encoding="utf-8") as f:
            meta = json.load(f)
        with open(os.path.join(tdir, "TASK.md"), encoding="utf-8") as f:
            prompt = f.read().strip()
        meta["dir"] = tdir
        meta["prompt"] = prompt
        tasks.append(meta)
    return tasks


def ensure_manvi_binary(manvi_bin=None, build_dir=None):
    if manvi_bin:
        resolved = os.path.abspath(manvi_bin)
        if not os.path.isfile(resolved):
            raise FileNotFoundError(f"manvi binary not found: {resolved}")
        return resolved

    out_dir = build_dir or tempfile.mkdtemp(prefix="manvi-compaction-bin-")
    bin_path = os.path.join(out_dir, "manvi")
    env = dict(os.environ)
    env["CGO_ENABLED"] = "0"
    subprocess.run(
        ["go", "-C", os.path.join(REPO_ROOT, "manvi"), "build", "-o", bin_path, "./cmd/manvi"],
        check=True,
        env=env,
    )
    return bin_path


def _copy_tree(src, dst):
    for root, _, files in os.walk(src):
        rel = os.path.relpath(root, src)
        target = os.path.join(dst, rel) if rel != "." else dst
        os.makedirs(target, exist_ok=True)
        for fname in files:
            shutil.copy2(os.path.join(root, fname), os.path.join(target, fname))


def prepare_isolated_workspace(task):
    """Create a fresh scratch workspace outside the repo and initialize git."""
    work = tempfile.mkdtemp(prefix=f"manvi-compact-{task['name']}-")
    _copy_tree(os.path.join(task["dir"], "setup"), work)
    subprocess.run(
        ["git", "init", "-q"],
        cwd=work,
        check=True,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    subprocess.run(
        ["git", "add", "-A"],
        cwd=work,
        check=True,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    subprocess.run(
        ["git", "-c", "user.email=bench@local", "-c", "user.name=bench", "commit", "-qm", "seed"],
        cwd=work,
        check=True,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    return work


def run_hidden_test(task, workspace, timeout_s=30):
    """Copy hidden_test.py into a fresh copy of workspace and execute it."""
    task_dir = os.path.realpath(task["dir"])
    hidden_src = os.path.realpath(os.path.join(task_dir, task["hidden_test"]))
    if os.path.commonpath([task_dir, hidden_src]) != task_dir or not os.path.isfile(hidden_src):
        raise ValueError(f"invalid hidden_test path: {hidden_src}")
    verify_dir = tempfile.mkdtemp(prefix=f"manvi-verify-{task['name']}-")
    try:
        _copy_tree(workspace, verify_dir)
        dst = os.path.realpath(os.path.join(verify_dir, os.path.basename(hidden_src)))
        if os.path.commonpath([os.path.realpath(verify_dir), dst]) != os.path.realpath(verify_dir):
            raise ValueError(f"invalid verifier destination: {dst}")
        shutil.copy2(hidden_src, dst)
        verify_env = _base_sanitized_env(verify_dir)
        verify_env["PYTHONDONTWRITEBYTECODE"] = "1"
        verify_env["PYTHONNOUSERSITE"] = "1"
        # sys.executable and dst are validated local paths; shell=False prevents shell injection.
        proc = subprocess.run(  # nosemgrep: python.lang.security.audit.dangerous-subprocess-use-audit
            [sys.executable, "-B", "-s", dst],
            cwd=verify_dir,
            env=verify_env,
            shell=False,
            capture_output=True,
            text=True,
            timeout=timeout_s,
        )
        return proc.returncode == 0, proc.stdout + proc.stderr
    except subprocess.TimeoutExpired:
        return False, "hidden test timed out"
    finally:
        shutil.rmtree(verify_dir, ignore_errors=True)


def build_manvi_env(
    base_url,
    model,
    context_window,
    max_output_tokens,
    temperature,
    seed,
    state_dir,
    user_config,
    extra_env=None,
    home_dir=None,
):
    """Construct an isolated allowlisted environment for manvi run --json."""
    env = _base_sanitized_env(home_dir or os.path.dirname(os.path.abspath(state_dir)))
    env.update({
        "MANVI_LLM_PROVIDER_DEFAULT": "local",
        "MANVI_LLM_LOCAL_BASE_URL": base_url,
        "MANVI_LLM_LOCAL_MODEL": model,
        "MANVI_MODEL": model,
        "MANVI_LLM_LOCAL_CONTEXT_WINDOW": str(context_window),
        "MANVI_LLM_LOCAL_TRUST_DECLARED_CONTEXT": "true",
        "MANVI_LLM_LOCAL_MAX_OUTPUT_TOKENS": str(max_output_tokens),
        "MANVI_LLM_LOCAL_TEMPERATURE": str(temperature),
        "MANVI_LLM_LOCAL_SEED": str(seed),
        "MANVI_LLM_LOCAL_ASSUME_MODEL_SERVED": "true",
        "MANVI_STATE_DIR": state_dir,
        "MANVI_USER_CONFIG": user_config,
        "MANVI_HARNESS_INIT_ENABLED": "false",
    })
    if extra_env:
        env.update(extra_env)
    return env


def run_single_trial(
    manvi_bin,
    task,
    repeat_idx,
    seed,
    base_url,
    model,
    context_window,
    max_output_tokens,
    temperature,
    max_steps,
    timeout_str,
    extra_env=None,
):
    """Run one isolated task trial via `manvi run --yolo --json` and score it."""
    workspace = prepare_isolated_workspace(task)
    state_root = tempfile.mkdtemp(prefix=f"manvi-state-{task['name']}-")
    state_dir = os.path.join(state_root, "state")
    user_config = os.path.join(state_root, "user-config.yaml")
    os.makedirs(state_dir, exist_ok=True)
    with open(user_config, "w", encoding="utf-8") as f:
        f.write("# isolated benchmark config\n")

    try:
        resolved_bin = os.path.abspath(manvi_bin)
        if not os.path.isfile(resolved_bin) or not os.access(resolved_bin, os.X_OK):
            raise FileNotFoundError(f"manvi binary is not an executable file: {resolved_bin}")
        env = build_manvi_env(
            base_url=base_url,
            model=model,
            context_window=context_window,
            max_output_tokens=max_output_tokens,
            temperature=temperature,
            seed=seed,
            state_dir=state_dir,
            user_config=user_config,
            extra_env=extra_env,
            home_dir=state_root,
        )
        cmd = [
            resolved_bin,
            "run",
            "--yolo",
            "--json",
            "-p",
            task["prompt"],
            "--max-steps",
            str(max_steps),
            "--timeout",
            timeout_str,
        ]
        t0 = time.monotonic()
        # resolved_bin is a validated local executable; shell=False prevents shell injection.
        proc = subprocess.run(  # nosemgrep: python.lang.security.audit.dangerous-subprocess-use-audit
            cmd,
            cwd=workspace,
            env=env,
            shell=False,
            capture_output=True,
            text=True,
        )
        elapsed_s = time.monotonic() - t0

        parsed = parse_ndjson_stream(proc.stdout)
        passed, verify_output = run_hidden_test(task, workspace)
        summary = summarize_trial_telemetry(parsed, passed=passed)

        return {
            "task": task["name"],
            "repeat": repeat_idx,
            "seed": seed,
            "exit_code": proc.returncode,
            "stderr_excerpt": (proc.stderr or "").strip()[-500:],
            "elapsed_s": round(elapsed_s, 3),
            "session_id": parsed["session_id"],
            "steps": parsed["steps"],
            "compaction_events": parsed["compaction_events"],
            "overflow_events": parsed["overflow_events"],
            "malformed_ndjson_lines": parsed["malformed_lines"],
            "verify_output": verify_output.strip()[-500:],
            **summary,
        }
    finally:
        shutil.rmtree(workspace, ignore_errors=True)
        shutil.rmtree(state_root, ignore_errors=True)


def run_benchmark(
    server_kind,
    base_url,
    model,
    context_window=14336,
    max_output_tokens=1024,
    repeat=3,
    seed=0,
    temperature=0.0,
    max_steps=20,
    timeout_str="5m",
    manvi_bin=None,
    selected_tasks=None,
    extra_env=None,
):
    tasks = discover_tasks(selected=selected_tasks)
    if not tasks:
        raise RuntimeError("no tasks matched")

    own_bin_dir = None
    if not manvi_bin:
        own_bin_dir = tempfile.mkdtemp(prefix="manvi-compaction-bin-")
        manvi_bin = ensure_manvi_binary(build_dir=own_bin_dir)

    try:
        trials = []
        for rep in range(repeat):
            rep_seed = seed + rep
            for task in tasks:
                trial = run_single_trial(
                    manvi_bin=manvi_bin,
                    task=task,
                    repeat_idx=rep,
                    seed=rep_seed,
                    base_url=base_url,
                    model=model,
                    context_window=context_window,
                    max_output_tokens=max_output_tokens,
                    temperature=temperature,
                    max_steps=max_steps,
                    timeout_str=timeout_str,
                    extra_env=extra_env,
                )
                trials.append(trial)

        protocol = {
            "server_kind": server_kind,
            "base_url": base_url,
            "model": model,
            "context_window": context_window,
            "max_output_tokens": max_output_tokens,
            "seed": seed,
            "repeat": repeat,
            "temperature": temperature,
            "max_steps": max_steps,
            "manvi_commit": git_commit_sha(),
            "timestamp_utc": datetime.datetime.now(datetime.timezone.utc).isoformat(),
            "tasks": [t["name"] for t in tasks],
        }
        return {
            "schema_version": 1,
            "protocol": protocol,
            "summary": summarize_report(trials),
            "trials": trials,
        }
    finally:
        if own_bin_dir:
            shutil.rmtree(own_bin_dir, ignore_errors=True)


def _fmt_metric(m, pct=False, unit=""):
    if not m or not m.get("reported"):
        return "N/A (unreported)"
    val = m["mean"]
    lo = m["ci_lo"]
    hi = m["ci_hi"]
    if pct:
        return f"{val * 100:.1f}% [{lo * 100:.1f}%, {hi * 100:.1f}%]"
    return f"{val:.2f}{unit} [{lo:.2f}, {hi:.2f}]"


def print_summary(report):
    p = report["protocol"]
    s = report["summary"]
    print("=== Local Compaction & KV Cache Benchmark ===")
    print(
        f"Server: {p['server_kind']} ({p['base_url']}) | Model: {p['model']} | "
        f"Ctx: {p['context_window']} | Seed: {p['seed']} (x{p['repeat']}) | "
        f"Temp: {p['temperature']} | Commit: {p['manvi_commit'][:12]}"
    )
    print(
        f"Trials: {s['n_trials']} | Compacted: {s['compacted_trials']} "
        f"(compactions={s['total_compactions']}, overflows={s['total_overflows']})"
    )
    print(f"Pass rate:               {_fmt_metric(s['pass_rate'], pct=True)}")
    print(f"Post-compaction pass:    {_fmt_metric(s['post_compaction_pass_rate'], pct=True)}")
    print(f"Warm cache reuse ratio:  {_fmt_metric(s['warm_cache_reuse_ratio'], pct=True)}")
    print(f"Cold prefill latency:    {_fmt_metric(s['cold_prefill_ms'], unit='ms')}")
    print(f"Warm prefill latency:    {_fmt_metric(s['warm_prefill_ms'], unit='ms')}")
    print(f"Warm/cold prefill ratio: {_fmt_metric(s['warm_to_cold_prefill_ratio'], unit='x')}")
    mt = s["missing_telemetry"]
    if mt["cache_missing_trials"] or mt["timing_missing_trials"]:
        print(
            f"NOTE: unreported telemetry in {mt['cache_missing_trials']} trial(s) (cache) "
            f"and {mt['timing_missing_trials']} trial(s) (timing)."
        )
    failed_trials = [t for t in report.get("trials", []) if t.get("exit_code", 0) != 0]
    if failed_trials:
        print(f"WARN: {len(failed_trials)} trial(s) exited non-zero:")
        for t in failed_trials[:5]:
            excerpt = (t.get("stderr_excerpt") or "").replace("\n", " ").strip()
            print(
                f"  - task={t.get('task')} repeat={t.get('repeat')} "
                f"exit={t.get('exit_code')} stderr={excerpt[:160]!r}"
            )


def main(argv=None):
    ap = argparse.ArgumentParser(
        description="Run multi-turn local compaction and KV cache benchmark via manvi run --json."
    )
    ap.add_argument(
        "--server",
        choices=sorted(SERVER_DEFAULTS.keys()),
        default="ollama",
        help="Local server backend kind (sets default base URL if --base-url is omitted).",
    )
    ap.add_argument("--base-url", default="", help="Override OpenAI-compatible base URL.")
    ap.add_argument("--model", required=True, help="Model tag served by the local endpoint.")
    ap.add_argument("--context-window", type=int, default=14336)
    ap.add_argument("--max-output-tokens", type=int, default=1024)
    ap.add_argument("--repeat", type=int, default=3)
    ap.add_argument("--seed", type=int, default=0)
    ap.add_argument("--temperature", type=float, default=0.0)
    ap.add_argument("--max-steps", type=int, default=20)
    ap.add_argument("--timeout", default="5m")
    ap.add_argument("--manvi-bin", default="", help="Path to prebuilt manvi binary.")
    ap.add_argument(
        "--tasks",
        default="",
        help="Comma-separated subset of tasks (default: all tasks under bench/compaction/tasks/).",
    )
    ap.add_argument("--out", default="", help="Path to write JSON report artifact.")
    args = ap.parse_args(argv)

    base_url = args.base_url or SERVER_DEFAULTS[args.server]
    selected = [t.strip() for t in args.tasks.split(",") if t.strip()] or None
    report = run_benchmark(
        server_kind=args.server,
        base_url=base_url,
        model=args.model,
        context_window=args.context_window,
        max_output_tokens=args.max_output_tokens,
        repeat=args.repeat,
        seed=args.seed,
        temperature=args.temperature,
        max_steps=args.max_steps,
        timeout_str=args.timeout,
        manvi_bin=args.manvi_bin or None,
        selected_tasks=selected,
    )
    print_summary(report)
    if args.out:
        out_dir = os.path.dirname(os.path.abspath(args.out))
        if out_dir:
            os.makedirs(out_dir, exist_ok=True)
        with open(args.out, "w", encoding="utf-8") as f:
            json.dump(report, f, indent=2, sort_keys=True)
        print(f"Wrote report to {args.out}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
