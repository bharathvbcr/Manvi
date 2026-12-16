#!/usr/bin/env python3
"""Validate a committed live manvibench baseline JSON report.

Fails closed unless every cell in the baseline carries:
  - provenance.<cell>.protocol.runner == "manvibench"
  - all 19 benchmark tasks in bench/tasks/
  - n_repeats >= min_repeats (default 3) and n_unserved == 0
  - non-zero cell_metrics.<cell>.wall_s.mean and all four metric blocks
  - non-degenerate confidence intervals across repeats (lo < hi, not flagged degenerate)
  - complete tool_call_telemetry and finite *_rate_per_call fields
"""

import argparse
import json
import math
import os
import sys

REQUIRED_METRICS = ("prompt_tokens", "output_tokens", "wall_s", "tool_errors")
REQUIRED_RATE_KEYS = (
    "malformed_rate_per_call",
    "fallback_rate_per_call",
    "repair_rate_per_call",
)


def _discover_tasks(bench_root):
    tasks_dir = os.path.join(bench_root, "tasks")
    if not os.path.isdir(tasks_dir):
        return []
    return sorted(
        name
        for name in os.listdir(tasks_dir)
        if os.path.isfile(os.path.join(tasks_dir, name, "task.json"))
    )


def _is_finite(val):
    return isinstance(val, (int, float)) and not isinstance(val, bool) and math.isfinite(val)


def validate_baseline_doc(doc, expected_tasks=None, min_repeats=3):
    """Return a list of validation error strings (empty list means valid)."""
    errors = []
    if not isinstance(doc, dict):
        return ["baseline root must be a JSON object"]

    cells = doc.get("cells")
    if not isinstance(cells, dict) or not cells:
        return ["baseline must contain a non-empty 'cells' object"]

    provenance = doc.get("provenance") or {}
    per_task = doc.get("per_task") or {}
    cell_metrics = doc.get("cell_metrics") or {}
    degenerate = doc.get("degenerate_intervals") or {}

    for key, cell in cells.items():
        if not isinstance(cell, dict):
            errors.append(f"{key}: cell entry is not an object")
            continue

        # 1. Provenance & runner check.
        prov = provenance.get(key)
        proto = (prov.get("protocol") if isinstance(prov, dict) else None) or {}
        if proto.get("runner") != "manvibench":
            errors.append(
                f"{key}: provenance.{key}.protocol.runner must be 'manvibench', "
                f"got {proto.get('runner')!r}"
            )
        if not proto.get("env_api_provider") and not proto.get("env_node"):
            errors.append(
                f"{key}: protocol must record serving provenance "
                "(env_api_provider for hosted or env_node for local)"
            )

        # 2. Repeat count and unserved check.
        n_repeats = cell.get("n_repeats")
        if not isinstance(n_repeats, int) or n_repeats < min_repeats:
            errors.append(f"{key}: n_repeats={n_repeats!r} < {min_repeats}")
        n_unserved = int(cell.get("n_unserved", 0) or 0)
        if n_unserved != 0:
            errors.append(f"{key}: n_unserved={n_unserved} (must be 0)")

        # 3. Non-degenerate confidence interval check.
        lo = cell.get("lo")
        hi = cell.get("hi")
        if not (_is_finite(lo) and _is_finite(hi)):
            errors.append(f"{key}: non-finite confidence interval lo={lo!r} hi={hi!r}")
        elif hi <= lo:
            errors.append(
                f"{key}: degenerate zero-width confidence interval [{lo}, {hi}]"
            )
        if f"cells:{key}" in degenerate:
            errors.append(
                f"{key}: flagged in degenerate_intervals: {degenerate[f'cells:{key}']}"
            )

        # 4. Complete task coverage check.
        task_map = per_task.get(key)
        if not isinstance(task_map, dict):
            errors.append(f"{key}: missing per_task.{key} map")
        elif expected_tasks:
            missing = [t for t in expected_tasks if t not in task_map]
            if missing:
                errors.append(
                    f"{key}: missing {len(missing)} task(s) in per_task: "
                    + ", ".join(missing[:5])
                )

        # 5. Cell metrics and non-zero wall_s check.
        metrics = cell_metrics.get(key)
        if not isinstance(metrics, dict):
            errors.append(f"{key}: missing cell_metrics.{key}")
        else:
            for mname in REQUIRED_METRICS:
                m = metrics.get(mname)
                if not isinstance(m, dict) or not _is_finite(m.get("mean")):
                    errors.append(f"{key}: cell_metrics.{key}.{mname} missing finite mean")
            wall_mean = (metrics.get("wall_s") or {}).get("mean")
            if not _is_finite(wall_mean) or wall_mean <= 0.0:
                errors.append(
                    f"{key}: cell_metrics.{key}.wall_s.mean must be > 0, got {wall_mean!r}"
                )

        # 6. Decoding telemetry and *_rate_per_call check.
        if not isinstance(cell.get("tool_call_telemetry"), dict):
            errors.append(f"{key}: missing tool_call_telemetry object")
        for rkey in REQUIRED_RATE_KEYS:
            if not _is_finite(cell.get(rkey)):
                errors.append(f"{key}: missing finite {rkey} (got {cell.get(rkey)!r})")

    return errors


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("baseline", help="Path to a live baseline JSON file")
    ap.add_argument(
        "--bench-root",
        default=os.path.abspath(os.path.join(os.path.dirname(__file__), "..")),
        help="Path to bench/ directory (used to verify all 19 tasks are covered)",
    )
    ap.add_argument(
        "--min-repeats",
        type=int,
        default=3,
        help="Minimum required repeats per cell (default: 3)",
    )
    args = ap.parse_args()

    try:
        with open(args.baseline) as f:
            doc = json.load(f)
    except (OSError, ValueError) as exc:
        print(f"ERROR: cannot read {args.baseline}: {exc}", file=sys.stderr)
        return 2

    expected_tasks = _discover_tasks(args.bench_root)
    if len(expected_tasks) != 19:
        print(
            f"ERROR: expected 19 tasks under {args.bench_root}/tasks, found {len(expected_tasks)}",
            file=sys.stderr,
        )
        return 2

    errors = validate_baseline_doc(
        doc, expected_tasks=expected_tasks, min_repeats=args.min_repeats
    )
    if errors:
        print(f"INVALID live baseline {args.baseline}:", file=sys.stderr)
        for err in errors:
            print(f"  - {err}", file=sys.stderr)
        return 1

    cell_names = ", ".join(sorted(doc["cells"].keys()))
    print(
        f"OK: {args.baseline} validated ({len(doc['cells'])} cell(s): {cell_names}; "
        f"{len(expected_tasks)} tasks, >= {args.min_repeats} repeats)"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
