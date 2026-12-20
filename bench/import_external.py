#!/usr/bin/env python3
"""Stdlib-only importer for external benchmark suite outputs into bench/compare.py.

Converts Terminal-Bench output directories (both Manvi runs produced by
`bench/external/manvi_tb_agent.py` and external-agent runs such as Claude Code,
Aider, OpenHands, or SWE-agent) into `bench/compare.py`-compatible episode JSON
files and `summary.json` cells under `bench/results/` (or `$MH_RESULTS`).

Preserves full provenance metadata (external suite name & version, pinned task
split ID, model ID, harness name & version, wall time, token counts, and
explicit protocol boundaries) and fails closed on malformed inputs, mixed
splits, duplicate (task, rep) pairs, or collisions with the 19 local tasks in
`bench/tasks/`.
"""

import argparse
from datetime import datetime
import json
import os
from pathlib import Path
import re
import sys
from typing import Any, Dict, List, Optional, Set, Tuple

HERE = os.path.dirname(os.path.abspath(__file__))
if HERE not in sys.path:
    sys.path.insert(0, HERE)

from external.manvi_tb_agent import (  # noqa: E402
    parse_manvi_ndjson,
)
from mh.pool import (  # noqa: E402
    build_protocol_stamp,
)
from mh.runtime import (  # noqa: E402
    build_summary,
    write_episode,
    write_json_atomic,
)
from mh.telemetry import (  # noqa: E402
    empty_tool_call_telemetry,
    merge_tool_call_telemetry,
)

DEFAULT_SUITE_NAME = "terminal-bench"
DEFAULT_SUITE_VERSION = "0.2.18"
TASKS_DIR = os.path.join(HERE, "tasks")

PROTOCOL_BOUNDARIES = [
    "Container-based external suites do not replicate Manvi's host-level "
    "bwrap/sandbox-exec containment (bench/mh/tools.py).",
    "External suites do not enforce bench/run.py's single-resident-GPU "
    "memory residency check.",
    "Head-to-head parity requires matching model endpoints and pinned task "
    "splits; mismatches are flagged automatically by bench/mh/pool.py.",
]

# Terminal-Bench trial_name pattern: `<task_id>.<attempt>-of-<total>.<timestamp>`
_TRIAL_REP_RE = re.compile(r"\.(\d+)-of-(\d+)\.")
_SAFE_SLUG_RE = re.compile(r"[^A-Za-z0-9._-]+")


class ImportValidationError(ValueError):
    """Raised when external benchmark artifacts fail validation."""


def local_task_names(tasks_dir: str = TASKS_DIR) -> Set[str]:
    """Return the set of local task directory names in bench/tasks/."""
    if not os.path.isdir(tasks_dir):
        return set()
    return {
        name for name in os.listdir(tasks_dir)
        if os.path.isdir(os.path.join(tasks_dir, name))
        and not name.startswith(".")
    }


def _slugify(value: str) -> str:
    cleaned = _SAFE_SLUG_RE.sub("_", value.strip())
    return cleaned.strip("_") or "unknown"


def _sanitize_task_id(task_id: str) -> str:
    """Normalize a task_id so it is a safe episode filename component."""
    cleaned = task_id.strip().replace("/", "__").replace("\\", "__")
    cleaned = re.sub(r"[^A-Za-z0-9._-]+", "_", cleaned)
    if not cleaned or cleaned in (".", "..") or ".." in cleaned:
        raise ImportValidationError(f"invalid task_id {task_id!r}")
    return cleaned


def _parse_iso_duration(started: Any, ended: Any) -> Optional[float]:
    """Compute wall seconds between two ISO-8601 timestamps, or None."""
    if not isinstance(started, str) or not isinstance(ended, str):
        return None
    try:
        s_dt = datetime.fromisoformat(started.replace("Z", "+00:00"))
        e_dt = datetime.fromisoformat(ended.replace("Z", "+00:00"))
        delta = (e_dt - s_dt).total_seconds()
        return round(max(0.0, delta), 3)
    except ValueError:
        return None


def _coerce_nonneg_int(val: Any) -> Optional[int]:
    if val is None or isinstance(val, bool):
        return None
    if isinstance(val, int) and val >= 0:
        return val
    if isinstance(val, float) and val >= 0 and val.is_integer():
        return int(val)
    return None


def _coerce_nonneg_float(val: Any) -> Optional[float]:
    if val is None or isinstance(val, bool):
        return None
    if isinstance(val, (int, float)) and val >= 0:
        return float(val)
    return None


def _infer_rep(
    trial: Dict[str, Any],
    default_rep: Optional[int],
    rep_offset: int = 0,
    prefer_dir_rep: bool = False,
) -> int:
    """Determine 0-based repeat index for a trial."""
    if "rep" in trial and trial["rep"] is not None:
        rep = trial["rep"]
        if isinstance(rep, bool) or not isinstance(rep, int) or rep < 0:
            raise ImportValidationError(
                f"trial {trial.get('task_id')!r}: rep must be a non-negative int, "
                f"got {rep!r}"
            )
        return rep
    trial_name = trial.get("trial_name")
    if isinstance(trial_name, str):
        m = _TRIAL_REP_RE.search(trial_name)
        if m:
            attempt = int(m.group(1))
            total = int(m.group(2))
            if total == 1 and prefer_dir_rep and default_rep is not None:
                return default_rep
            return max(0, attempt - 1) + rep_offset
    if default_rep is not None:
        return default_rep
    return rep_offset


def _map_stop_reason(trial: Dict[str, Any], traj: Optional[Dict[str, Any]]) -> str:
    """Resolve bench/ stop_reason from trial verdict and optional trajectory."""
    if isinstance(trial.get("stop_reason"), str) and trial["stop_reason"].strip():
        return trial["stop_reason"].strip()
    if traj and isinstance(traj.get("stop_reason"), str) and traj["stop_reason"].strip():
        return traj["stop_reason"].strip()
    fm = str(trial.get("failure_mode") or "none").strip().lower()
    if fm in ("", "none", "unset"):
        return "finished"
    if "timeout" in fm:
        return "wall_timeout"
    if "context" in fm:
        return "output_cap"
    return f"error:{fm}"


def _load_json_object(path: Path, label: str) -> Dict[str, Any]:
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError) as exc:
        raise ImportValidationError(f"{label} ({path}) is unreadable JSON: {exc}") from exc
    if not isinstance(data, dict):
        raise ImportValidationError(
            f"{label} ({path}) must be a JSON object, got {type(data).__name__}"
        )
    return data


def _load_ndjson_telemetry(base_dir: Path) -> Optional[Dict[str, Any]]:
    """Parse tool_call_telemetry from a sibling manvi_stdout.ndjson if present."""
    for cand in (
        base_dir / "agent-logs" / "manvi_stdout.ndjson",
        base_dir / "manvi_stdout.ndjson",
    ):
        if cand.is_file():
            try:
                parsed = parse_manvi_ndjson(cand.read_text(encoding="utf-8", errors="replace"))
            except OSError:
                return None
            tel = parsed.get("tool_call_telemetry")
            if isinstance(tel, dict):
                return tel
    return None


def _find_trajectory_beside(input_dir: Path, trial: Dict[str, Any]) -> Optional[Dict[str, Any]]:
    """Look for an optional trajectory.json (or manvi_stdout.ndjson) beside a trial directory."""
    task_id = trial.get("task_id")
    trial_name = trial.get("trial_name")
    base: Optional[Path] = None
    candidates: List[Path] = []
    if isinstance(task_id, str) and isinstance(trial_name, str):
        base = input_dir / task_id / trial_name
        candidates.extend([
            base / "agent-logs" / "trajectory.json",
            base / "trajectory.json",
        ])
    traj: Optional[Dict[str, Any]] = None
    for cand in candidates:
        if cand.is_file():
            try:
                data = json.loads(cand.read_text(encoding="utf-8"))
                if isinstance(data, dict):
                    traj = data
                    break
            except (OSError, ValueError):
                return None
    if base is not None and (traj is None or not isinstance(traj.get("tool_call_telemetry"), dict)):
        ndjson_tel = _load_ndjson_telemetry(base)
        if ndjson_tel is not None:
            if traj is None:
                traj = {"tool_call_telemetry": ndjson_tel}
            else:
                traj = dict(traj)
                traj["tool_call_telemetry"] = ndjson_tel
    return traj


def load_terminal_bench_dir(
    input_dir: Path,
    default_rep: Optional[int] = None,
) -> Tuple[Dict[str, Any], List[Tuple[Dict[str, Any], Optional[Dict[str, Any]]]]]:
    """Load metadata and (trial, optional_trajectory) pairs from a TB directory."""
    if not input_dir.is_dir():
        raise ImportValidationError(f"input directory does not exist: {input_dir}")

    top_file = input_dir / "results.json"
    meta: Dict[str, Any] = {}
    trials: List[Tuple[Dict[str, Any], Optional[Dict[str, Any]]]] = []

    if top_file.is_file():
        top = _load_json_object(top_file, "results.json")
        meta = {
            k: top.get(k) for k in (
                "suite", "suite_version", "dataset_name", "dataset_version",
                "split_id", "external_split_id", "agent_name", "agent_version",
                "model_name", "provider", "api_endpoint",
            ) if top.get(k) is not None
        }
        raw_results = top.get("results")
        if not isinstance(raw_results, list):
            raise ImportValidationError(
                f"{top_file}: expected 'results' to be a list, "
                f"got {type(raw_results).__name__}"
            )
        for idx, item in enumerate(raw_results):
            if not isinstance(item, dict):
                raise ImportValidationError(
                    f"{top_file}: results[{idx}] is a {type(item).__name__}, not an object"
                )
            traj = _find_trajectory_beside(input_dir, item)
            trials.append((item, traj))
    else:
        # Discover nested per-trial results.json files (`<task>/<trial>/results.json`).
        found = sorted(input_dir.rglob("results.json"))
        for fpath in found:
            trial = _load_json_object(fpath, "trial results.json")
            traj_candidates = [
                fpath.parent / "agent-logs" / "trajectory.json",
                fpath.parent / "trajectory.json",
            ]
            traj = None
            for tc in traj_candidates:
                if tc.is_file():
                    traj = _load_json_object(tc, "trajectory.json")
                    break
            if traj is None or not isinstance(traj.get("tool_call_telemetry"), dict):
                ndjson_tel = _load_ndjson_telemetry(fpath.parent)
                if ndjson_tel is not None:
                    if traj is None:
                        traj = {"tool_call_telemetry": ndjson_tel}
                    else:
                        traj = dict(traj)
                        traj["tool_call_telemetry"] = ndjson_tel
            trials.append((trial, traj))

    if not trials:
        raise ImportValidationError(
            f"{input_dir}: no Terminal-Bench trial results found"
        )
    return meta, trials


def _trial_split_id(trial: Dict[str, Any], meta: Dict[str, Any]) -> Optional[str]:
    for container in (trial, meta):
        for key in ("external_split_id", "split_id", "dataset_version"):
            val = container.get(key)
            if isinstance(val, str) and val.strip():
                return val.strip()
    return None


def import_terminal_bench_run(
    input_dirs: List[Path],
    results_dir: Path,
    tag: str,
    harness: Optional[str] = None,
    harness_version: Optional[str] = None,
    model: Optional[str] = None,
    suite: str = DEFAULT_SUITE_NAME,
    suite_version: Optional[str] = None,
    split_id: Optional[str] = None,
    provider: Optional[str] = None,
    endpoint: Optional[str] = None,
    seed_base: Optional[int] = None,
    max_steps: Optional[int] = None,
    max_wall: Optional[int] = None,
    temperature: Optional[float] = None,
    rep_offset: int = 0,
    tasks_dir: str = TASKS_DIR,
) -> Tuple[Path, Dict[str, Any]]:
    """Validate and import one or more Terminal-Bench output directories into a cell.

    Returns `(cell_dir, summary_dict)`. Raises `ImportValidationError` on any
    malformed record, mixed split/model/harness, duplicate `(task, rep)`, or
    collision with the 19 local tasks in `bench/tasks/`.
    """
    if not input_dirs:
        raise ImportValidationError("at least one --input directory is required")
    clean_tag = (tag or "").strip()
    if not clean_tag:
        raise ImportValidationError("--tag must be a non-empty string")
    if rep_offset < 0:
        raise ImportValidationError(f"--rep-offset must be >= 0, got {rep_offset}")

    local_tasks = local_task_names(tasks_dir)

    all_loaded: List[Tuple[Path, Dict[str, Any], Dict[str, Any], Optional[Dict[str, Any]], int]] = []
    observed_splits: Set[str] = set()
    observed_models: Set[str] = set()
    observed_harnesses: Set[str] = set()
    observed_suite_versions: Set[str] = set()
    observed_harness_versions: Set[str] = set()

    for dir_idx, in_dir in enumerate(input_dirs):
        default_rep = (dir_idx + rep_offset) if len(input_dirs) > 1 else rep_offset
        meta, trials = load_terminal_bench_dir(Path(in_dir), default_rep=default_rep)

        if meta.get("suite_version"):
            observed_suite_versions.add(str(meta["suite_version"]).strip())
        if meta.get("agent_version"):
            observed_harness_versions.add(str(meta["agent_version"]).strip())

        for trial, traj in trials:
            tsplit = _trial_split_id(trial, meta)
            if tsplit:
                observed_splits.add(tsplit)

            tmodel = trial.get("model_name") or meta.get("model_name")
            if isinstance(tmodel, str) and tmodel.strip():
                observed_models.add(tmodel.strip())

            tagent = trial.get("agent_name") or meta.get("agent_name")
            if isinstance(tagent, str) and tagent.strip():
                observed_harnesses.add(tagent.strip())

            if trial.get("suite_version"):
                observed_suite_versions.add(str(trial["suite_version"]).strip())
            if trial.get("agent_version"):
                observed_harness_versions.add(str(trial["agent_version"]).strip())

            rep = _infer_rep(
                trial,
                default_rep=default_rep,
                rep_offset=rep_offset,
                prefer_dir_rep=len(input_dirs) > 1,
            )
            all_loaded.append((Path(in_dir), meta, trial, traj, rep))

    # Resolve & validate split ID (fail closed on mixed or missing splits).
    if len(observed_splits) > 1:
        raise ImportValidationError(
            f"mixed task splits detected in input directories: "
            f"{sorted(observed_splits)}"
        )
    resolved_split = (split_id or "").strip()
    if resolved_split and observed_splits:
        only_split = next(iter(observed_splits))
        if only_split != resolved_split:
            raise ImportValidationError(
                f"split mismatch: --split-id={resolved_split!r} does not match "
                f"input artifact split {only_split!r}"
            )
    if not resolved_split:
        if len(observed_splits) == 1:
            resolved_split = next(iter(observed_splits))
        else:
            raise ImportValidationError(
                "pinned task split ID is required (pass --split-id or record "
                "dataset_version/split_id in results.json)"
            )

    # Resolve & validate model ID.
    if len(observed_models) > 1:
        raise ImportValidationError(
            f"mixed models detected in input directories: {sorted(observed_models)}"
        )
    resolved_model = (model or "").strip()
    if resolved_model and observed_models:
        only_model = next(iter(observed_models))
        if only_model != resolved_model:
            raise ImportValidationError(
                f"model mismatch: --model={resolved_model!r} does not match "
                f"input artifact model {only_model!r}"
            )
    if not resolved_model:
        if len(observed_models) == 1:
            resolved_model = next(iter(observed_models))
        else:
            raise ImportValidationError(
                "model ID is required (pass --model or record model_name in results.json)"
            )

    # Resolve & validate harness name.
    if len(observed_harnesses) > 1:
        raise ImportValidationError(
            f"mixed harnesses detected in input directories: {sorted(observed_harnesses)}"
        )
    resolved_harness = (harness or "").strip()
    if resolved_harness and observed_harnesses:
        only_harness = next(iter(observed_harnesses))
        if only_harness != resolved_harness:
            raise ImportValidationError(
                f"harness mismatch: --harness={resolved_harness!r} does not match "
                f"input artifact agent_name {only_harness!r}"
            )
    if not resolved_harness:
        if len(observed_harnesses) == 1:
            resolved_harness = next(iter(observed_harnesses))
        else:
            raise ImportValidationError(
                "harness name is required (pass --harness or record agent_name in results.json)"
            )

    resolved_suite_version = (
        (suite_version or "").strip()
        or (next(iter(observed_suite_versions)) if len(observed_suite_versions) == 1 else DEFAULT_SUITE_VERSION)
    )
    resolved_harness_version = (
        (harness_version or "").strip()
        or (next(iter(observed_harness_versions)) if len(observed_harness_versions) == 1 else "unknown")
    )

    imported_task_ids = sorted({
        _sanitize_task_id(trial["task_id"])
        for _, _, trial, _, _ in all_loaded
        if isinstance(trial.get("task_id"), str) and trial["task_id"].strip()
    })
    imported_repeat_count = len({rep for _, _, _, _, rep in all_loaded}) or None

    protocol: Dict[str, Any] = build_protocol_stamp(
        strict_tool_decoding=False,
        provider_credentials_forwarded=False,
        external_suite=suite,
        external_suite_version=resolved_suite_version,
        external_split_id=resolved_split,
        env_api_provider=provider or None,
        env_api_endpoint=endpoint or None,
        max_steps=max_steps,
        max_wall=max_wall,
        temperature=temperature,
        task_ids=imported_task_ids or None,
        repeat_count=imported_repeat_count,
    )
    config: Dict[str, Any] = {
        "name": resolved_harness,
        "harness_version": resolved_harness_version,
        "external_suite": suite,
        "external_suite_version": resolved_suite_version,
        "external_split_id": resolved_split,
    }

    # Validate every trial before writing anything to disk.
    seen_pairs: Set[Tuple[str, int]] = set()
    episodes_to_write: List[Tuple[str, int, Dict[str, Any]]] = []

    for in_dir, _meta, trial, traj, rep in all_loaded:
        raw_task_id = trial.get("task_id")
        if not isinstance(raw_task_id, str) or not raw_task_id.strip():
            raise ImportValidationError(
                f"{in_dir}: trial is missing a valid string 'task_id'"
            )
        task_id = _sanitize_task_id(raw_task_id)
        if task_id in local_tasks or raw_task_id.strip() in local_tasks:
            raise ImportValidationError(
                f"{in_dir}: external task_id {raw_task_id!r} collides with a "
                f"local task in bench/tasks/; refusing to mix local and "
                f"external benchmark tasks"
            )

        if "is_resolved" in trial:
            verdict = trial["is_resolved"]
        elif "passed" in trial:
            verdict = trial["passed"]
        else:
            raise ImportValidationError(
                f"{in_dir}: trial {raw_task_id!r} is missing boolean 'is_resolved'"
            )
        if not isinstance(verdict, bool):
            raise ImportValidationError(
                f"{in_dir}: trial {raw_task_id!r} has non-boolean verdict {verdict!r}"
            )

        pair = (task_id, rep)
        if pair in seen_pairs:
            raise ImportValidationError(
                f"duplicate (task_id, rep) pair detected: {task_id}.rep{rep}"
            )
        seen_pairs.add(pair)

        wall_s = (
            _coerce_nonneg_float(trial.get("wall_s"))
            if trial.get("wall_s") is not None
            else _coerce_nonneg_float(trial.get("duration_s"))
        )
        if wall_s is None:
            wall_s = _parse_iso_duration(
                trial.get("agent_started_at"), trial.get("agent_ended_at")
            )
        if wall_s is None and traj is not None:
            wall_s = _coerce_nonneg_float(traj.get("wall_s"))

        prompt_tokens = _coerce_nonneg_int(trial.get("total_input_tokens"))
        if prompt_tokens is None and traj is not None:
            prompt_tokens = _coerce_nonneg_int(traj.get("total_input_tokens"))

        output_tokens = _coerce_nonneg_int(trial.get("total_output_tokens"))
        if output_tokens is None and traj is not None:
            output_tokens = _coerce_nonneg_int(traj.get("total_output_tokens"))

        steps = _coerce_nonneg_int(trial.get("steps"))
        if steps is None and traj is not None:
            steps = _coerce_nonneg_int(traj.get("steps_count"))

        tool_calls = _coerce_nonneg_int(trial.get("tool_calls"))
        if tool_calls is None and traj is not None:
            tool_calls = _coerce_nonneg_int(traj.get("tool_calls"))

        tool_errors = _coerce_nonneg_int(trial.get("tool_errors"))
        if tool_errors is None and traj is not None:
            tool_errors = _coerce_nonneg_int(traj.get("tool_errors"))

        raw_tc_tel = trial.get("tool_call_telemetry")
        if not isinstance(raw_tc_tel, dict) and traj is not None:
            raw_tc_tel = traj.get("tool_call_telemetry")
        tool_call_telemetry: Optional[Dict[str, Any]] = None
        if isinstance(raw_tc_tel, dict):
            tool_call_telemetry = merge_tool_call_telemetry(
                empty_tool_call_telemetry(), raw_tc_tel
            )

        seed_val: Optional[int] = None
        if "seed" in trial and trial["seed"] is not None:
            if isinstance(trial["seed"], bool) or not isinstance(trial["seed"], int):
                raise ImportValidationError(
                    f"{in_dir}: trial {raw_task_id!r} has non-integer seed {trial['seed']!r}"
                )
            seed_val = trial["seed"]
        elif seed_base is not None:
            seed_val = seed_base + rep

        stop_reason = _map_stop_reason(trial, traj)
        row: Dict[str, Any] = {
            "task": task_id,
            "rep": rep,
            "seed": seed_val,
            "passed": verdict,
            "stop_reason": stop_reason,
            "wall_s": round(wall_s, 3) if wall_s is not None else None,
            "steps": steps,
            "prompt_tokens": prompt_tokens,
            "output_tokens": output_tokens,
            "tool_calls": tool_calls,
            "tool_errors": tool_errors,
            "infra_errors": 0,
        }
        if tool_call_telemetry is not None:
            row["tool_call_telemetry"] = tool_call_telemetry
        if traj and traj.get("errors"):
            row["errors"] = list(traj["errors"])

        episode_payload: Dict[str, Any] = {
            "model": resolved_model,
            "config": config,
            "protocol": protocol,
            "run": {
                "source": "import_external",
                "seed_base": seed_base,
                "rep_offset": rep_offset,
            },
            "external_provenance": {
                "suite": suite,
                "suite_version": resolved_suite_version,
                "split_id": resolved_split,
                "harness": resolved_harness,
                "harness_version": resolved_harness_version,
                "original_task_id": raw_task_id.strip(),
                "trial_name": trial.get("trial_name"),
                "failure_mode": trial.get("failure_mode"),
                "exit_code": trial.get("exit_code"),
                "source_dir": str(in_dir),
                "tokens_available": prompt_tokens is not None or output_tokens is not None,
            },
            "row": row,
        }
        episodes_to_write.append((task_id, rep, episode_payload))

    cell_dirname = f"{_slugify(resolved_model)}__{_slugify(resolved_harness)}__{_slugify(clean_tag)}"
    cell_dir = Path(results_dir) / cell_dirname
    cell_dir.mkdir(parents=True, exist_ok=True)

    for task_id, rep, payload in episodes_to_write:
        write_episode(str(cell_dir), task_id, rep, payload)

    summary = build_summary(str(cell_dir), resolved_model, config, protocol=protocol)
    summary["external_provenance"] = {
        "suite": suite,
        "suite_version": resolved_suite_version,
        "split_id": resolved_split,
        "harness": resolved_harness,
        "harness_version": resolved_harness_version,
        "model": resolved_model,
        "provider": provider,
        "endpoint": endpoint,
        "protocol_boundaries": list(PROTOCOL_BOUNDARIES),
        "source_dirs": [str(p) for p in input_dirs],
    }
    write_json_atomic(os.path.join(str(cell_dir), "summary.json"), summary)
    return cell_dir, summary


def main() -> None:
    ap = argparse.ArgumentParser(
        description="Import Terminal-Bench outputs into bench/compare.py cells."
    )
    ap.add_argument("--input", dest="inputs", action="append", required=True,
                    metavar="DIR",
                    help="Terminal-Bench output directory (repeatable for multi-repeat runs)")
    ap.add_argument("--tag", required=True,
                    help="results tag suffix (e.g. tb-core-0.1.1)")
    ap.add_argument("--results-dir", default="",
                    help="destination results tree (defaults to $MH_RESULTS or bench/results)")
    ap.add_argument("--harness", default="",
                    help="harness/config name (e.g. manvi, claude-code, aider, openhands)")
    ap.add_argument("--harness-version", default="",
                    help="harness version string recorded in provenance")
    ap.add_argument("--model", default="",
                    help="model identifier (must match across compared harnesses)")
    ap.add_argument("--suite", default=DEFAULT_SUITE_NAME,
                    help=f"external suite name (default: {DEFAULT_SUITE_NAME})")
    ap.add_argument("--suite-version", default="",
                    help=f"pinned external suite version (default: {DEFAULT_SUITE_VERSION})")
    ap.add_argument("--split-id", default="",
                    help="pinned task split identifier (required unless in results.json)")
    ap.add_argument("--provider", default="",
                    help="serving provider identifier (e.g. anthropic, local-vllm)")
    ap.add_argument("--endpoint", default="",
                    help="serving API endpoint URL")
    ap.add_argument("--seed-base", type=int, default=None,
                    help="optional base seed (seed = seed_base + rep) if runs were seeded")
    ap.add_argument("--max-steps", type=int, default=None,
                    help="optional max_steps protocol stamp")
    ap.add_argument("--max-wall", type=int, default=None,
                    help="optional max_wall (seconds) protocol stamp")
    ap.add_argument("--temperature", type=float, default=None,
                    help="optional sampling temperature protocol stamp")
    ap.add_argument("--rep-offset", type=int, default=0,
                    help="repeat index offset when importing additional repeats (default: 0)")
    args = ap.parse_args()

    results_root = Path(
        args.results_dir
        or os.environ.get("MH_RESULTS")
        or os.path.join(HERE, "results")
    )
    try:
        cell_dir, summary = import_terminal_bench_run(
            input_dirs=[Path(p) for p in args.inputs],
            results_dir=results_root,
            tag=args.tag,
            harness=args.harness or None,
            harness_version=args.harness_version or None,
            model=args.model or None,
            suite=args.suite,
            suite_version=args.suite_version or None,
            split_id=args.split_id or None,
            provider=args.provider or None,
            endpoint=args.endpoint or None,
            seed_base=args.seed_base,
            max_steps=args.max_steps,
            max_wall=args.max_wall,
            temperature=args.temperature,
            rep_offset=args.rep_offset,
        )
    except ImportValidationError as exc:
        print(f"error: import refused: {exc}", file=sys.stderr)
        raise SystemExit(2)

    print(
        f"imported {summary['passed']}/{summary['n']} passed "
        f"({summary['pass_rate']:.1f}%) -> {cell_dir}"
    )


if __name__ == "__main__":
    main()
