"""Run headless `manvi run` across Terminal-Bench 2.0 or SWE-bench Verified tasks.

Stdlib-only CLI bridge. Mounts the compiled `manvi` binary read-only into each
pinned task container, drives `manvi run --json`, delegates final grading
strictly to the suite's official container verifier, and writes `bench/`-
compatible `{task}.rep{rep}.json` and `summary.json` files with external
protocol provenance (`suite`, `dataset_revision`, `container_image_digest`,
`manvi_commit`).
"""
import argparse
import json
import os
import re
import sys
import time

BENCH_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
if BENCH_DIR not in sys.path:
    sys.path.insert(0, BENCH_DIR)

from external.container import (  # noqa: E402
    ContainerRunner,
    TaskSpec,
    scrub_container_env,
    validate_verifier_cmd,
)
from external.protocol import (  # noqa: E402
    DEFAULT_DATASET_REVISIONS,
    canonical_suite,
    external_config_dict,
    external_protocol_block,
    manifest_digest,
    resolve_manvi_commit,
    validate_image_digest,
)
from external.telemetry import build_episode_payload, parse_manvi_output  # noqa: E402
from mh.runtime import (  # noqa: E402
    CellError,
    episode_name,
    extension_reps,
    write_episode,
    write_summary,
)

RESULTS_DEFAULT = os.environ.get("MH_RESULTS") or os.path.join(BENCH_DIR, "results")

_SAFE_COMPONENT_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]*$")


def validate_path_component(value, label):
    """Require a safe single path component (no traversal, separators, or NUL)."""
    val = str(value or "").strip()
    if (
        not val
        or val in (".", "..")
        or ".." in val
        or "/" in val
        or "\\" in val
        or "\x00" in val
        or not _SAFE_COMPONENT_RE.match(val)
    ):
        raise ValueError(
            f"invalid {label} {value!r}: must be a safe path component without "
            f"path separators or '..'"
        )
    return val


def _ensure_within(base_dir, target_path, label):
    """Verify `target_path` resolves strictly inside `base_dir`."""
    base_real = os.path.realpath(base_dir)
    target_real = os.path.realpath(target_path)
    if os.path.commonpath([base_real, target_real]) != base_real or target_real == base_real:
        raise ValueError(f"{label} path {target_path!r} escapes {base_dir!r}")
    return target_path


def load_task_manifest(path):
    """Load and validate a pinned external task manifest JSON file.

    Expected format:
      {
        "dataset_revision": "...",   # optional
        "tasks": [
          {
            "task_id": "...",
            "prompt": "...",
            "image": "ghcr.io/...",
            "image_digest": "sha256:...",
            "verifier_cmd": ["docker", "exec", "{container}", "..."],
            "workdir": "/workspace"  # optional
          }
        ]
      }
    """
    with open(path, "r", encoding="utf-8") as fh:
        raw = json.load(fh)
    if isinstance(raw, list):
        items = raw
        dataset_rev = None
    elif isinstance(raw, dict) and isinstance(raw.get("tasks"), list):
        items = raw["tasks"]
        dataset_rev = raw.get("dataset_revision")
    else:
        raise ValueError(f"{path}: expected a JSON object with a 'tasks' list")
    if not items:
        raise ValueError(f"{path}: task manifest is empty")
    tasks = []
    seen = set()
    for i, item in enumerate(items):
        if not isinstance(item, dict):
            raise ValueError(f"{path}: tasks[{i}] is not an object")
        tid = str(item.get("task_id") or "").strip()
        if not tid:
            raise ValueError(f"{path}: tasks[{i}] missing task_id")
        validate_path_component(tid, "task_id")
        if tid in seen:
            raise ValueError(f"{path}: duplicate task_id {tid!r}")
        seen.add(tid)
        prompt = str(item.get("prompt") or "").strip()
        if not prompt:
            raise ValueError(f"{path}: task {tid!r} missing prompt")
        image = str(item.get("image") or "").strip()
        if not image:
            raise ValueError(f"{path}: task {tid!r} missing image")
        digest = validate_image_digest(item.get("image_digest"), task_id=tid)
        verifier_cmd = item.get("verifier_cmd")
        if not isinstance(verifier_cmd, list) or not verifier_cmd:
            raise ValueError(f"{path}: task {tid!r} missing verifier_cmd list")
        validate_verifier_cmd(verifier_cmd)
        tasks.append(
            TaskSpec(
                task_id=tid,
                prompt=prompt,
                image=image,
                image_digest=digest,
                verifier_cmd=[str(x) for x in verifier_cmd],
                workdir=str(item.get("workdir") or "/workspace"),
            )
        )
    return tasks, dataset_rev


def seed_for_repeat(base, rep, n_repeat):
    """Pin one seed per repeat index (matching `bench/run.py`)."""
    if base is not None:
        return int(base) + int(rep)
    if n_repeat > 1:
        return int(rep)
    return None


def cell_dir_for(results_root, model, config_name, tag):
    slug = validate_path_component(model.replace("/", "_").replace(":", "_"), "model")
    safe_cfg = validate_path_component(config_name, "config_name")
    safe_tag = validate_path_component(tag, "tag")
    candidate = os.path.join(results_root, f"{slug}__{safe_cfg}__{safe_tag}")
    return _ensure_within(results_root, candidate, "cell")


def run_suite(
    *,
    suite,
    model,
    tasks,
    tag,
    repeat=1,
    rep_offset=0,
    seed=None,
    max_steps=500,
    max_wall=1800,
    num_ctx=32768,
    num_predict=4096,
    temperature=0.0,
    top_p=None,
    think=True,
    reasoning_effort=None,
    config_name="manvi-headless",
    dataset_revision=None,
    manvi_commit=None,
    results_root=None,
    runner=None,
    env_overrides=None,
    force=False,
):
    """Execute `tasks` across `repeat` runs and write `bench/` cell artifacts."""
    canon = canonical_suite(suite)
    if repeat < 1:
        raise ValueError(f"repeat must be >= 1, got {repeat}")
    if rep_offset < 0:
        raise ValueError(f"rep_offset must be >= 0, got {rep_offset}")
    if max_steps < 0:
        raise ValueError(f"max_steps must be >= 0, got {max_steps}")
    if max_wall < 0:
        raise ValueError(f"max_wall must be >= 0, got {max_wall}")
    if not tasks:
        raise ValueError("tasks must not be empty")
    if runner is None:
        raise ValueError("runner must be provided")

    rev = dataset_revision or DEFAULT_DATASET_REVISIONS[canon]
    commit = manvi_commit or resolve_manvi_commit()
    cell_digest = manifest_digest({t.task_id: t.image_digest for t in tasks})
    protocol = external_protocol_block(
        suite=canon,
        dataset_revision=rev,
        container_image_digest=cell_digest,
        manvi_commit=commit,
        model=model,
        max_steps=max_steps,
        max_wall=max_wall,
        num_ctx=num_ctx,
        num_predict=num_predict,
        temperature=temperature,
        top_p=top_p,
        think=think,
        reasoning_effort=reasoning_effort,
    )
    cfg = external_config_dict(name=config_name, max_steps=max_steps, max_wall=max_wall)

    root = results_root or os.environ.get("MH_RESULTS") or RESULTS_DEFAULT
    outdir = cell_dir_for(root, model, config_name, tag)
    os.makedirs(outdir, exist_ok=True)

    reps = extension_reps(rep_offset, repeat)
    total_repeats = rep_offset + repeat
    run_meta = {
        "suite": canon,
        "dataset_revision": rev,
        "manvi_commit": commit,
        "tag": tag,
        "seed_base": seed,
        "repeat": repeat,
        "rep_offset": rep_offset,
        "started_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
    }

    written = 0
    kept = 0
    for rep in reps:
        recorded_seed = seed_for_repeat(seed, rep, total_repeats)
        for task in tasks:
            validate_path_component(task.task_id, "task_id")
            ep_path = _ensure_within(
                outdir, os.path.join(outdir, episode_name(task.task_id, rep)), "episode"
            )
            if os.path.isfile(ep_path) and not force:
                kept += 1
                continue
            ep_env = dict(env_overrides or {})
            ep_env.setdefault("MANVI_MODEL", model)
            if recorded_seed is not None:
                ep_env["MANVI_SEED"] = str(recorded_seed)
            if temperature is not None:
                ep_env.setdefault("MANVI_TEMPERATURE", str(temperature))
            if top_p is not None:
                ep_env.setdefault("MANVI_TOP_P", str(top_p))
            ep_env = scrub_container_env(ep_env)

            manvi_res, verifier_res = runner.run_episode(
                task,
                max_steps=max_steps,
                max_wall=max_wall,
                env_overrides=ep_env,
            )
            telemetry = parse_manvi_output(
                manvi_res.stdout,
                stderr=manvi_res.stderr,
                returncode=manvi_res.returncode,
                timed_out=manvi_res.timed_out,
                container_error=manvi_res.container_error,
            )
            payload = build_episode_payload(
                model=model,
                config=cfg,
                protocol=protocol,
                run_meta=run_meta,
                task_id=task.task_id,
                rep=rep,
                seed=recorded_seed,
                telemetry=telemetry,
                wall_s=manvi_res.wall_s,
                verifier_passed=verifier_res.passed,
                verifier_exit_code=verifier_res.exit_code,
                verifier_output=verifier_res.output,
                verifier_error=verifier_res.error,
                timed_out=manvi_res.timed_out,
                container_error=manvi_res.container_error,
                task_image_digest=task.image_digest,
            )
            write_episode(outdir, task.task_id, rep, payload)
            written += 1

    outcomes = {
        "run": run_meta,
        "episodes_written": written,
        "episodes_kept": kept,
        "force": bool(force),
    }
    try:
        summary = write_summary(
            outdir, model, cfg, protocol=protocol, outcomes=outcomes
        )
    except CellError as exc:
        raise RuntimeError(f"refusing to write summary.json: {exc}") from exc
    return outdir, summary


def _parse_env_flags(pairs):
    out = {}
    for item in pairs or []:
        if "=" not in item:
            raise ValueError(f"--env expects KEY=VALUE, got {item!r}")
        k, v = item.split("=", 1)
        out[k.strip()] = v
    return out


def main(argv=None):
    ap = argparse.ArgumentParser(
        description="Run headless `manvi run` inside Terminal-Bench 2.0 or SWE-bench Verified containers."
    )
    ap.add_argument("--suite", required=True, help="external suite: terminal-bench or swe-bench-verified")
    ap.add_argument("--model", required=True, help="model identifier passed to manvi and stamped in results")
    ap.add_argument("--tasks-manifest", required=True, help="JSON manifest of tasks with pinned sha256 image digests")
    ap.add_argument("--manvi-bin", required=True, help="path to compiled manvi binary to mount read-only")
    ap.add_argument("--repeat", type=int, default=1, help="number of repeated runs per task")
    ap.add_argument("--rep-offset", type=int, default=0, help="starting repeat index")
    ap.add_argument("--seed", type=int, default=None, help="base seed (rep r gets seed + r)")
    ap.add_argument("--tag", default="", help="cell tag suffix (default: UTC timestamp)")
    ap.add_argument("--config", default="manvi-headless", help="config label (default: manvi-headless)")
    ap.add_argument("--max-steps", type=int, default=500, help="step ceiling passed to manvi run")
    ap.add_argument("--max-wall", type=int, default=1800, help="wall-clock timeout in seconds per episode")
    ap.add_argument("--num-ctx", type=int, default=32768)
    ap.add_argument("--num-predict", type=int, default=4096)
    ap.add_argument("--temperature", type=float, default=0.0)
    ap.add_argument("--top-p", type=float, default=None)
    ap.add_argument("--think", action=argparse.BooleanOptionalAction, default=True)
    ap.add_argument("--reasoning-effort", default=None)
    ap.add_argument("--dataset-revision", default=None, help="override dataset revision stamped in protocol")
    ap.add_argument("--runtime", default="docker", help="container runtime binary (default: docker)")
    ap.add_argument("--env", action="append", default=[], metavar="KEY=VAL",
                    help="allowlisted model/endpoint env var to pass into the container (repeatable)")
    ap.add_argument("--force", action="store_true", help="re-run even if episode file already exists")
    args = ap.parse_args(argv)

    if not os.path.isfile(args.manvi_bin):
        raise SystemExit(f"[external] --manvi-bin does not exist: {args.manvi_bin}")
    try:
        tasks, manifest_rev = load_task_manifest(args.tasks_manifest)
        env_overrides = _parse_env_flags(args.env)
    except (OSError, ValueError) as exc:
        raise SystemExit(f"[external] {exc}")

    tag = args.tag or time.strftime("%Y%m%d-%H%M%S", time.gmtime())
    try:
        runner = ContainerRunner(runtime_bin=args.runtime, manvi_bin=args.manvi_bin)
        outdir, summary = run_suite(
            suite=args.suite,
            model=args.model,
            tasks=tasks,
            tag=tag,
            repeat=args.repeat,
            rep_offset=args.rep_offset,
            seed=args.seed,
            max_steps=args.max_steps,
            max_wall=args.max_wall,
            num_ctx=args.num_ctx,
            num_predict=args.num_predict,
            temperature=args.temperature,
            top_p=args.top_p,
            think=args.think,
            reasoning_effort=args.reasoning_effort,
            config_name=args.config,
            dataset_revision=args.dataset_revision or manifest_rev,
            runner=runner,
            env_overrides=env_overrides,
            force=args.force,
        )
    except (ValueError, RuntimeError) as exc:
        raise SystemExit(f"[external] {exc}")

    print(
        f"[external] {args.suite} cell {summary['passed']}/{summary['n']} passed "
        f"({summary['pass_rate']}%)  wall={summary['wall_s']}s  -> {outdir}"
    )


if __name__ == "__main__":
    main()
