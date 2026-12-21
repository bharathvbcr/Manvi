"""Composable regression and ergonomics gate evaluators.

Separates gate policy from report generation so deterministic replay CI
(`profile="replay"`) and stochastic sweeps (`profile="stochastic"`) enforce
explicit, auditable soundness rules without silent passes.
"""

import math

from mh.pool import V4_PROTOCOL_KEYS, protocol_drift
from mh.telemetry import tool_call_rates

GATE_PROFILES = ("stochastic", "replay")
DEFAULT_GATE_PROFILE = "stochastic"

CELL_METRIC_KEYS = ("prompt_tokens", "output_tokens", "wall_s", "tool_errors")
RELATIVE_METRIC_KEYS = ("prompt_tokens", "output_tokens", "wall_s")
ABSOLUTE_METRIC_KEYS = ("tool_errors",)

ERGONOMICS_METRIC_KEYS = (
    "calls_to_first_useful_answer",
    "wrong_tool_rate",
    "grep_fallback_rate",
    "tool_output_tokens",
)


def _finite_number(val):
    """Return float(val) when finite (and not a bool), else None."""
    if isinstance(val, bool) or not isinstance(val, (int, float)):
        return None
    x = float(val)
    return x if math.isfinite(x) else None


def _finite_int(val):
    """Return int(val) when an integer (and not a bool), else None."""
    if isinstance(val, bool) or not isinstance(val, int):
        return None
    return val


def _nonneg_int(val):
    """Return non-negative int(val) for int or integral finite float, else None."""
    if isinstance(val, bool) or val is None:
        return None
    if isinstance(val, int):
        return val if val >= 0 else None
    if isinstance(val, float) and math.isfinite(val) and val.is_integer() and val >= 0:
        return int(val)
    return None


def _cell_has_decoding_telemetry(cell):
    """Return True if a cell explicitly records decoding rates or tool_call_telemetry."""
    if not isinstance(cell, dict):
        return False
    for k in ("malformed_rate_per_call", "fallback_rate_per_call", "repair_rate_per_call"):
        if _finite_number(cell.get(k)) is not None:
            return True
    return isinstance(cell.get("tool_call_telemetry"), dict)


def _cell_decoding_rates(cell, allow_legacy_zero=False):
    """Extract (malformed, fallback, repair) per-call rates for a report cell."""
    if not isinstance(cell, dict):
        return {"malformed": None, "fallback": None, "repair": None}
    mal = _finite_number(cell.get("malformed_rate_per_call"))
    fb = _finite_number(cell.get("fallback_rate_per_call"))
    rep = _finite_number(cell.get("repair_rate_per_call"))
    if mal is not None or fb is not None or rep is not None:
        return {"malformed": mal, "fallback": fb, "repair": rep}
    tc_tel = cell.get("tool_call_telemetry")
    tool_calls = cell.get("tool_calls", 0) or 0
    if isinstance(tc_tel, dict):
        computed = tool_call_rates(tool_calls, tc_tel)
        return {
            "malformed": _finite_number(computed["malformed_rate_per_call"]),
            "fallback": _finite_number(computed["fallback_rate_per_call"]),
            "repair": _finite_number(computed["repair_rate_per_call"]),
        }
    # Legacy baseline cell without tool_call_telemetry: only default to 0.0 when
    # explicitly requested for warn-only diagnostics; configured thresholds must
    # fail closed rather than fabricating a 0.0 baseline.
    if allow_legacy_zero and tool_calls > 0:
        return {"malformed": 0.0, "fallback": 0.0, "repair": 0.0}
    return {"malformed": None, "fallback": None, "repair": None}


def check_coverage(
    report,
    baseline,
    max_starved_fraction=None,
    allow_partial_cells=False,
    allow_dropped_cells=False,
):
    """Verify bidirectional cell coverage, per-task sets, repeats, and usable counts.

    Fails closed when:
      - any baseline cell is absent from `report["cells"]` without
        `allow_partial_cells` / `allow_dropped_cells` (`missing_candidate_cells`,
        `dropped_baseline_cells`),
      - any current cell is absent from `baseline["cells"]` (`missing_baseline_cells`),
      - per-task sets in `per_task` differ or a task has fewer episodes than the
        baseline for any matched cell (`task_set_mismatch`, `dropped_tasks`),
      - `cur["n_repeats"] < base["n_repeats"]` (`insufficient_repeats`), or
      - `cur["n_usable"] < base["n_usable"]` (`insufficient_usable`,
        `shrunk_sample_size`); when `max_starved_fraction` is explicitly
        configured and starvation stays within budget, budgeted starvation is
        permitted while still rejecting dropped episodes.
    """
    waive_missing_cells = bool(allow_partial_cells or allow_dropped_cells)
    base_cells = (baseline.get("cells") or {}) if isinstance(baseline, dict) else {}
    cur_cells = (report.get("cells") or {}) if isinstance(report, dict) else {}
    base_per_task = (baseline.get("per_task") or {}) if isinstance(baseline, dict) else {}
    cur_per_task = (report.get("per_task") or {}) if isinstance(report, dict) else {}

    dropped_baseline = sorted(
        k for k, v in base_cells.items()
        if isinstance(v, dict) and (k not in cur_cells or not isinstance(cur_cells.get(k), dict))
    )
    missing_baseline = sorted(
        k for k in cur_cells
        if k not in base_cells or not isinstance(base_cells.get(k), dict)
    )

    task_mismatches = []
    dropped_tasks = {}
    insufficient_repeats = []
    insufficient_repeat_cells = []
    insufficient_usable = []
    shrunk_sample_cells = []

    eps = 1e-12
    matched_keys = sorted(
        k for k in cur_cells
        if k in base_cells and isinstance(base_cells.get(k), dict) and isinstance(cur_cells.get(k), dict)
    )
    for key in matched_keys:
        base = base_cells[key]
        cur = cur_cells[key]

        base_pt = base_per_task.get(key) if isinstance(base_per_task, dict) else None
        cur_pt = cur_per_task.get(key) if isinstance(cur_per_task, dict) else None
        if isinstance(base_pt, dict) and base_pt:
            cur_tasks_map = cur_pt if isinstance(cur_pt, dict) else {}
            missing_tasks = []
            short_tasks = []
            for task_name, base_rec in sorted(base_pt.items()):
                expected_n = (
                    _nonneg_int(base_rec.get("n"))
                    if isinstance(base_rec, dict) else None
                )
                expected_n = expected_n if expected_n is not None else 0
                cur_rec = cur_tasks_map.get(task_name)
                if not isinstance(cur_rec, dict):
                    missing_tasks.append(task_name)
                    continue
                actual_n = _nonneg_int(cur_rec.get("n"))
                actual_n = actual_n if actual_n is not None else 0
                if actual_n < expected_n:
                    short_tasks.append({
                        "task": task_name,
                        "expected_n": expected_n,
                        "actual_n": actual_n,
                    })
            extra_tasks = sorted(set(cur_tasks_map.keys()) - set(base_pt.keys()))
            if missing_tasks:
                dropped_tasks[key] = list(missing_tasks)
            if missing_tasks or extra_tasks or short_tasks:
                task_mismatches.append({
                    "cell": key,
                    "missing_tasks": missing_tasks,
                    "extra_tasks": extra_tasks,
                    "underrepresented_tasks": short_tasks,
                })

        base_reps = _nonneg_int(base.get("n_repeats"))
        cur_reps = _nonneg_int(cur.get("n_repeats"))
        if base_reps is not None and (cur_reps is None or cur_reps < base_reps):
            insufficient_repeats.append({
                "cell": key,
                "baseline_n_repeats": base_reps,
                "current_n_repeats": cur_reps,
                "baseline": base_reps,
                "current": cur_reps,
                "required": base_reps,
            })
            insufficient_repeat_cells.append(key)

        base_usable = _nonneg_int(base.get("n_usable"))
        cur_usable = _nonneg_int(cur.get("n_usable"))
        cur_starved = int(cur.get("n_starved", 0) or 0)
        base_starved = int(base.get("n_starved", 0) or 0)
        n_total = int(cur.get("n", 0) or 0)
        starved_fraction = (cur_starved / n_total) if n_total > 0 else None
        starved_exceeded = bool(
            max_starved_fraction is not None
            and starved_fraction is not None
            and starved_fraction > max_starved_fraction + eps
        )
        if base_usable is not None:
            shrunk = False
            if cur_usable is None:
                shrunk = True
            elif cur_usable < base_usable:
                if max_starved_fraction is not None and not starved_exceeded:
                    budgeted_starved = max(0, cur_starved - base_starved)
                    shrunk = (cur_usable + budgeted_starved) < base_usable
                else:
                    shrunk = True
            if shrunk:
                insufficient_usable.append({
                    "cell": key,
                    "current": cur_usable,
                    "required": base_usable,
                    "n_starved": cur_starved,
                })
                shrunk_sample_cells.append(key)

    failure_reasons = []
    if dropped_baseline and not waive_missing_cells:
        failure_reasons.append("missing_candidate_cells")
        failure_reasons.append("dropped_baseline_cells")
    if missing_baseline:
        failure_reasons.append("missing_baseline_cells")
    if task_mismatches:
        failure_reasons.append("task_set_mismatch")
    if dropped_tasks:
        failure_reasons.append("dropped_tasks")
    if insufficient_repeats:
        failure_reasons.append("insufficient_repeats")
    if insufficient_usable:
        failure_reasons.append("insufficient_usable")
        failure_reasons.append("shrunk_sample_size")

    return {
        "passed": len(failure_reasons) == 0,
        "failure_reasons": failure_reasons,
        "allow_partial_cells": waive_missing_cells,
        "partial_cells_allowed": waive_missing_cells,
        "allow_dropped_cells": waive_missing_cells,
        "dropped_cells_allowed": waive_missing_cells and bool(dropped_baseline),
        "missing_candidate_cells": dropped_baseline,
        "dropped_baseline_cells": dropped_baseline,
        "missing_baseline_cells": missing_baseline,
        "task_set_mismatches": task_mismatches,
        "task_mismatches": task_mismatches,
        "dropped_tasks": dropped_tasks,
        "insufficient_repeats": insufficient_repeats,
        "insufficient_repeat_cells": insufficient_repeat_cells,
        "insufficient_usable": insufficient_usable,
        "shrunk_sample_cells": shrunk_sample_cells,
    }


def check_degeneracy(report, baseline=None, profile=DEFAULT_GATE_PROFILE):
    """Evaluate interval degeneracy and minimum repeat count under a gate profile.

    Profiles:
      - `stochastic` (default): fails closed on every entry in
        `report["degenerate_intervals"]` and on any cell with `n_repeats < 2`.
      - `replay`: permits degenerate interval keys already documented in
        `baseline["degenerate_intervals"]` when the cell has `n_repeats >= 2`,
        and fails closed on `n_repeats < 2` or any newly degenerate interval.
    """
    if profile not in GATE_PROFILES:
        raise ValueError(
            f"gate_profile must be one of {GATE_PROFILES}, got {profile!r}"
        )

    cur_cells = (report.get("cells") or {}) if isinstance(report, dict) else {}
    cur_deg = dict((report.get("degenerate_intervals") or {})) if isinstance(report, dict) else {}
    base_deg = (
        dict((baseline.get("degenerate_intervals") or {}))
        if isinstance(baseline, dict)
        else {}
    )

    blocking_degenerate = {}
    allowed_degenerate = {}
    degenerate_list = []
    degenerate_cell_keys = set()
    degenerate_cells = []
    failed_degenerate_cells = []
    cell_info = {}

    for key, cur in sorted(cur_cells.items()):
        cur_reps = _nonneg_int(cur.get("n_repeats")) if isinstance(cur, dict) else None
        deg_key = f"cells:{key}"
        cur_reason = cur_deg.get(deg_key) or cur_deg.get(key)
        base_reason = base_deg.get(deg_key) or base_deg.get(key)
        is_low_rep = bool(
            cur_reps is None
            or cur_reps < 2
            or (
                isinstance(cur_reason, str)
                and (
                    cur_reason.startswith("no repeats:")
                    or cur_reason.startswith("single repeat:")
                )
            )
        )
        newly_degenerate = bool(cur_reason and not base_reason)
        degeneracy_failed = bool(
            cur_reason and (newly_degenerate or profile == "stochastic")
        )
        if cur_reason:
            degenerate_cells.append(key)
        if degeneracy_failed:
            failed_degenerate_cells.append(key)
        cell_info[key] = {
            "cur_reason": cur_reason,
            "base_reason": base_reason,
            "is_low_rep": is_low_rep,
            "newly_degenerate": newly_degenerate,
            "degeneracy_failed": degeneracy_failed,
        }
        if is_low_rep:
            if isinstance(cur_reason, str) and cur_reason:
                reason = cur_reason
            elif cur_reps == 0:
                reason = "no repeats: there is no interval"
            elif cur_reps == 1:
                reason = (
                    "single repeat: lo and hi are the point estimate, not a "
                    "bootstrap interval"
                )
            else:
                reason = "missing repeat count: cannot verify bootstrap interval"
            blocking_degenerate[deg_key] = reason
            degenerate_cell_keys.add(key)
            degenerate_list.append({
                "cell": key,
                "n_repeats": cur_reps,
                "reason": reason,
            })

    for deg_key, reason in sorted(cur_deg.items()):
        if deg_key in blocking_degenerate:
            continue
        cell_name = (
            deg_key[len("cells:"):]
            if isinstance(deg_key, str) and deg_key.startswith("cells:")
            else (deg_key if deg_key in cur_cells else None)
        )
        cur_reps = (
            _nonneg_int(cur_cells[cell_name].get("n_repeats"))
            if (cell_name is not None and isinstance(cur_cells.get(cell_name), dict))
            else None
        )
        in_base = (
            deg_key in base_deg
            or (cell_name is not None and (f"cells:{cell_name}" in base_deg or cell_name in base_deg))
        )
        if profile == "stochastic":
            blocking_degenerate[deg_key] = reason
            if cell_name is not None:
                degenerate_cell_keys.add(cell_name)
            degenerate_list.append({
                "cell": cell_name or deg_key,
                "n_repeats": cur_reps,
                "reason": reason,
            })
        elif in_base:
            allowed_degenerate[deg_key] = reason
        else:
            blocking_degenerate[deg_key] = reason
            if cell_name is not None:
                degenerate_cell_keys.add(cell_name)
            degenerate_list.append({
                "cell": cell_name or deg_key,
                "n_repeats": cur_reps,
                "reason": reason,
            })

    failure_reasons = []
    if blocking_degenerate:
        failure_reasons.append("degenerate_interval")
    if failed_degenerate_cells:
        failure_reasons.append("degenerate_intervals")

    return {
        "passed": len(failure_reasons) == 0,
        "profile": profile,
        "failure_reasons": failure_reasons,
        "degenerate_intervals": degenerate_list,
        "degenerate_cell_keys": sorted(degenerate_cell_keys),
        "degenerate_cells": degenerate_cells,
        "failed_degenerate_cells": failed_degenerate_cells,
        "blocking_degenerate_intervals": blocking_degenerate,
        "allowed_degenerate_intervals": allowed_degenerate,
        "cell_info": cell_info,
    }


def evaluate_cell_decoding(cell_key, cur, base, thresholds, eps=1e-12):
    """Evaluate per-cell tool-call decoding rates against baseline rates."""
    base_has_dec = _cell_has_decoding_telemetry(base)
    base_dec = _cell_decoding_rates(base, allow_legacy_zero=False)
    base_dec_warn = _cell_decoding_rates(base, allow_legacy_zero=True)
    cur_dec = _cell_decoding_rates(cur, allow_legacy_zero=False)

    dec_metrics = {}
    exceeded_metrics = []
    warned_metrics = []
    missing_dec_metrics = []
    unmeasurable_dec_metrics = []
    missing_records = []
    unmeasurable_records = []

    for mname in ("malformed", "fallback", "repair"):
        max_inc = thresholds[mname]
        c_rate = cur_dec[mname]
        if max_inc is not None:
            b_rate = base_dec[mname]
            if not base_has_dec or b_rate is None:
                missing_dec_metrics.append(mname)
                missing_records.append({"cell": cell_key, "metric": mname})
                dec_metrics[mname] = {
                    "status": "missing_baseline_telemetry",
                    "baseline_rate": None,
                    "current_rate": c_rate,
                    "increase": None,
                    "max_increase": max_inc,
                    "exceeded": False,
                    "warned": False,
                }
                continue
            if c_rate is None:
                unmeasurable_dec_metrics.append(mname)
                unmeasurable_records.append({"cell": cell_key, "metric": mname})
                dec_metrics[mname] = {
                    "status": "unmeasurable",
                    "baseline_rate": b_rate,
                    "current_rate": None,
                    "increase": None,
                    "max_increase": max_inc,
                    "exceeded": False,
                    "warned": False,
                }
                continue
            inc = c_rate - b_rate
            exceeded = bool(inc > max_inc + eps)
            if exceeded:
                exceeded_metrics.append(mname)
            dec_metrics[mname] = {
                "status": "regressed" if exceeded else "pass",
                "baseline_rate": b_rate,
                "current_rate": c_rate,
                "increase": inc,
                "max_increase": max_inc,
                "exceeded": exceeded,
                "warned": False,
            }
        else:
            b_rate = base_dec_warn[mname]
            if b_rate is None and c_rate is not None:
                b_rate = 0.0
            inc = (c_rate - b_rate) if (b_rate is not None and c_rate is not None) else None
            warned = bool(inc is not None and inc > eps)
            if warned:
                warned_metrics.append(mname)
            dec_metrics[mname] = {
                "status": "warned" if warned else "pass",
                "baseline_rate": b_rate,
                "current_rate": c_rate,
                "increase": inc,
                "max_increase": max_inc,
                "exceeded": False,
                "warned": warned,
            }

    diag = {
        "regressed": bool(exceeded_metrics),
        "warned": bool(warned_metrics),
        "exceeded_metrics": exceeded_metrics,
        "warned_metrics": warned_metrics,
        "missing_baseline_metrics": missing_dec_metrics,
        "unmeasurable_metrics": unmeasurable_dec_metrics,
        "metrics": dec_metrics,
    }
    return diag, missing_records, unmeasurable_records


def evaluate_cell_metrics(
    cell_key,
    cur_m_map,
    base_m_map,
    active_thresholds,
    n_unserved,
    wall_s_abs_tolerance=0.0,
    eps=1e-12,
):
    """Evaluate per-cell resource and error metrics against configured thresholds."""
    metric_verdicts = {}
    any_metric_regressed = False
    any_metric_missing = False
    any_metric_unmeasurable = False
    missing_records = []
    unmeasurable_records = []
    regressed_records = []

    for metric, max_inc in active_thresholds.items():
        mode = "relative" if metric in RELATIVE_METRIC_KEYS else "absolute"
        bm = base_m_map.get(metric) if isinstance(base_m_map, dict) else None
        cm = cur_m_map.get(metric) if isinstance(cur_m_map, dict) else None
        b_mean = _finite_number(bm.get("mean")) if isinstance(bm, dict) else None
        b_lo = _finite_number(bm.get("lo")) if isinstance(bm, dict) else None
        b_hi = _finite_number(bm.get("hi")) if isinstance(bm, dict) else None
        c_mean = _finite_number(cm.get("mean")) if isinstance(cm, dict) else None
        c_lo = _finite_number(cm.get("lo")) if isinstance(cm, dict) else None
        c_hi = _finite_number(cm.get("hi")) if isinstance(cm, dict) else None

        if b_mean is None:
            any_metric_missing = True
            missing_records.append({"cell": cell_key, "metric": metric})
            metric_verdicts[metric] = {
                "status": "missing_baseline_metric",
                "mode": mode,
                "regressed": False,
                "max_increase": max_inc,
                "baseline_mean": b_mean,
                "current_mean": c_mean,
                "current_lo": c_lo,
                "current_hi": c_hi,
            }
            continue
        if c_mean is None or c_lo is None or c_hi is None:
            any_metric_unmeasurable = True
            unmeasurable_records.append({"cell": cell_key, "metric": metric})
            metric_verdicts[metric] = {
                "status": "unmeasurable",
                "mode": mode,
                "regressed": False,
                "max_increase": max_inc,
                "baseline_mean": b_mean,
                "baseline_lo": b_lo,
                "baseline_hi": b_hi,
                "current_mean": c_mean,
                "current_lo": c_lo,
                "current_hi": c_hi,
            }
            continue

        inc = c_mean - b_mean
        inc_ci_lo = c_lo - b_mean
        inc_ci_hi = c_hi - b_mean
        if mode == "relative":
            m_threshold = b_mean * (1.0 + max_inc)
            if metric == "wall_s" and wall_s_abs_tolerance > 0.0:
                m_threshold = max(m_threshold, b_mean + wall_s_abs_tolerance)
            if b_mean == 0.0:
                rel_inc = 0.0 if c_mean == 0.0 else None
                rel_inc_ci_lo = 0.0 if c_lo == 0.0 else None
                m_regressed = bool(c_lo > m_threshold + eps)
            else:
                rel_inc = inc / b_mean
                rel_inc_ci_lo = inc_ci_lo / b_mean
                m_regressed = bool(c_lo > m_threshold + eps)
        else:
            m_threshold = b_mean + max_inc
            rel_inc = None
            rel_inc_ci_lo = None
            m_regressed = bool(inc_ci_lo > max_inc + eps)

        if n_unserved > 0:
            m_status = "unserved"
        elif m_regressed:
            m_status = "regressed"
            any_metric_regressed = True
            regressed_records.append({"cell": cell_key, "metric": metric})
        else:
            m_status = "pass"

        metric_verdicts[metric] = {
            "status": m_status,
            "mode": mode,
            "regressed": m_regressed,
            "baseline_mean": b_mean,
            "baseline_lo": b_lo,
            "baseline_hi": b_hi,
            "current_mean": c_mean,
            "current_lo": c_lo,
            "current_hi": c_hi,
            "increase": inc,
            "increase_ci_lo": inc_ci_lo,
            "increase_ci_hi": inc_ci_hi,
            "relative_increase": rel_inc,
            "relative_increase_ci_lo": rel_inc_ci_lo,
            "max_increase": max_inc,
            "threshold": m_threshold,
        }

    return (
        metric_verdicts,
        any_metric_regressed,
        any_metric_missing,
        any_metric_unmeasurable,
        missing_records,
        unmeasurable_records,
        regressed_records,
    )


def _evaluate_ergonomics_gate(
    ergonomics,
    ergonomics_baseline=None,
    require_ergonomics=False,
    ergonomics_thresholds=None,
    eps=1e-12,
):
    """Evaluate transcript ergonomics metrics for statistically confirmed regressions.

    All four ergonomics metrics (`calls_to_first_useful_answer`, `wrong_tool_rate`,
    `grep_fallback_rate`, `tool_output_tokens`) are lower-is-better: a statistically
    confirmed regression occurs when the 95% CI of (candidate - baseline) lies
    strictly above the allowed tolerance (default 0.0, i.e. `delta_ci_lo > eps`).
    """
    active_thresholds = {}
    for metric, val in (ergonomics_thresholds or {}).items():
        if metric not in ERGONOMICS_METRIC_KEYS:
            raise ValueError(f"unknown ergonomics metric {metric!r}")
        if val is not None:
            fval = float(val)
            if not math.isfinite(fval) or fval < 0.0:
                raise ValueError(
                    f"ergonomics threshold for {metric} must be a finite number >= 0.0, "
                    f"got {val!r}"
                )
            active_thresholds[metric] = fval

    if (
        ergonomics is None
        and ergonomics_baseline is None
        and not require_ergonomics
        and not active_thresholds
    ):
        return {
            "status": "not_configured",
            "passed": True,
            "mode": None,
            "failure_reasons": [],
            "paired": False,
            "n_pairs": 0,
            "baseline_label": None,
            "candidate_label": None,
            "thresholds": active_thresholds,
            "regressed_metrics": [],
            "missing_baseline_metrics": [],
            "unmeasurable_metrics": [],
            "metrics": {},
        }
    if ergonomics is None and ergonomics_baseline is not None:
        return {
            "status": "unmeasurable",
            "passed": False,
            "mode": "missing_report",
            "failure_reasons": ["unmeasurable_ergonomics"],
            "paired": False,
            "n_pairs": 0,
            "baseline_label": None,
            "candidate_label": None,
            "thresholds": active_thresholds,
            "regressed_metrics": [],
            "missing_baseline_metrics": [],
            "unmeasurable_metrics": list(ERGONOMICS_METRIC_KEYS),
            "metrics": {},
        }
    if ergonomics is None:
        return {
            "status": "missing_baseline",
            "passed": False,
            "mode": "missing_baseline",
            "failure_reasons": ["missing_ergonomics_baseline"],
            "paired": False,
            "n_pairs": 0,
            "baseline_label": None,
            "candidate_label": None,
            "thresholds": active_thresholds,
            "regressed_metrics": [],
            "missing_baseline_metrics": list(ERGONOMICS_METRIC_KEYS),
            "unmeasurable_metrics": [],
            "metrics": {},
        }

    cmp_block = ergonomics.get("comparison") if isinstance(ergonomics, dict) else None
    metrics = {}
    regressed_metrics = []
    missing_baseline_metrics = []
    unmeasurable_metrics = []
    paired = False
    n_pairs = 0
    baseline_label = None
    candidate_label = None

    if isinstance(cmp_block, dict) and cmp_block:
        paired = bool(cmp_block.get("paired", False))
        mode = "paired_comparison" if paired else "comparison"
        baseline_label = cmp_block.get("baseline_label")
        candidate_label = cmp_block.get("candidate_label")
        raw_n_pairs = cmp_block.get("n_pairs")
        has_invalid_n_pairs = (
            "n_pairs" in cmp_block
            and (
                not isinstance(raw_n_pairs, int)
                or isinstance(raw_n_pairs, bool)
                or raw_n_pairs <= 0
            )
        )
        n_pairs = (
            raw_n_pairs
            if isinstance(raw_n_pairs, int) and not isinstance(raw_n_pairs, bool) and raw_n_pairs > 0
            else 0
        )
        if has_invalid_n_pairs:
            for metric in ERGONOMICS_METRIC_KEYS:
                tol = active_thresholds.get(metric, 0.0)
                unmeasurable_metrics.append(metric)
                metrics[metric] = {
                    "status": "unmeasurable",
                    "regressed": False,
                    "max_delta": tol,
                    "n": 0,
                    "delta_mean": None,
                    "delta_ci_lo": None,
                    "delta_ci_hi": None,
                    "ci95": None,
                    "direction": None,
                    "crosses_zero": None,
                }
        else:
            for metric in ERGONOMICS_METRIC_KEYS:
                tol = active_thresholds.get(metric, 0.0)
                d = cmp_block.get(metric)
                delta_mean = _finite_number(d.get("mean")) if isinstance(d, dict) else None
                ci_lo, ci_hi = _extract_ci95(d)
                n_val = d.get("n") if isinstance(d, dict) else None
                invalid_n = (
                    isinstance(d, dict)
                    and "n" in d
                    and (not isinstance(n_val, int) or isinstance(n_val, bool) or n_val <= 0)
                )
                direction = d.get("direction") if isinstance(d, dict) else None
                crosses_zero = d.get("crosses_zero") if isinstance(d, dict) else None
                if delta_mean is None or ci_lo is None or ci_hi is None or invalid_n:
                    unmeasurable_metrics.append(metric)
                    metrics[metric] = {
                        "status": "unmeasurable",
                        "regressed": False,
                        "max_delta": tol,
                        "n": n_val if isinstance(n_val, int) and not isinstance(n_val, bool) else 0,
                        "delta_mean": delta_mean,
                        "delta_ci_lo": ci_lo,
                        "delta_ci_hi": ci_hi,
                        "ci95": [ci_lo, ci_hi] if (ci_lo is not None and ci_hi is not None) else None,
                        "direction": direction if isinstance(direction, str) else None,
                        "crosses_zero": crosses_zero if isinstance(crosses_zero, bool) else None,
                    }
                    continue
                if tol > 0.0:
                    regressed = bool(ci_lo > tol + eps)
                else:
                    regressed = bool(
                        (direction == "increase" and crosses_zero is False)
                        or ci_lo > eps
                    )
                if regressed:
                    regressed_metrics.append(metric)
                metrics[metric] = {
                    "status": "regressed" if regressed else "pass",
                    "regressed": regressed,
                    "max_delta": tol,
                    "n": n_val if isinstance(n_val, int) and not isinstance(n_val, bool) else n_pairs,
                    "delta_mean": delta_mean,
                    "delta_ci_lo": ci_lo,
                    "delta_ci_hi": ci_hi,
                    "ci95": [ci_lo, ci_hi],
                    "direction": direction,
                    "crosses_zero": crosses_zero,
                }
    elif isinstance(ergonomics_baseline, dict):
        mode = "baseline_summary"
        cur_summary = ergonomics.get("summary") if isinstance(ergonomics, dict) else None
        base_summary = ergonomics_baseline.get("summary")
        for metric in ERGONOMICS_METRIC_KEYS:
            tol = active_thresholds.get(metric, 0.0)
            bm = base_summary.get(metric) if isinstance(base_summary, dict) else None
            cm = cur_summary.get(metric) if isinstance(cur_summary, dict) else None
            b_mean = _finite_number(bm.get("mean")) if isinstance(bm, dict) else None
            b_lo, b_hi = _extract_ci95(bm)
            c_mean = _finite_number(cm.get("mean")) if isinstance(cm, dict) else None
            c_lo, c_hi = _extract_ci95(cm)
            if b_mean is None:
                missing_baseline_metrics.append(metric)
                metrics[metric] = {
                    "status": "missing_baseline",
                    "regressed": False,
                    "max_delta": tol,
                    "baseline_mean": None,
                    "current_mean": c_mean,
                    "current_lo": c_lo,
                    "current_hi": c_hi,
                }
                continue
            if c_mean is None or c_lo is None or c_hi is None:
                unmeasurable_metrics.append(metric)
                metrics[metric] = {
                    "status": "unmeasurable",
                    "regressed": False,
                    "max_delta": tol,
                    "baseline_mean": b_mean,
                    "baseline_lo": b_lo,
                    "baseline_hi": b_hi,
                    "current_mean": c_mean,
                    "current_lo": c_lo,
                    "current_hi": c_hi,
                }
                continue
            delta_mean = c_mean - b_mean
            delta_ci_lo = c_lo - b_mean
            delta_ci_hi = c_hi - b_mean
            regressed = bool(delta_ci_lo > tol + eps)
            if regressed:
                regressed_metrics.append(metric)
            metrics[metric] = {
                "status": "regressed" if regressed else "pass",
                "regressed": regressed,
                "max_delta": tol,
                "baseline_mean": b_mean,
                "baseline_lo": b_lo,
                "baseline_hi": b_hi,
                "current_mean": c_mean,
                "current_lo": c_lo,
                "current_hi": c_hi,
                "delta_mean": delta_mean,
                "delta_ci_lo": delta_ci_lo,
                "delta_ci_hi": delta_ci_hi,
                "ci95": [delta_ci_lo, delta_ci_hi],
            }
    else:
        return {
            "status": "missing_baseline",
            "passed": False,
            "mode": "missing_baseline",
            "failure_reasons": ["missing_ergonomics_baseline"],
            "paired": False,
            "n_pairs": 0,
            "baseline_label": None,
            "candidate_label": None,
            "thresholds": active_thresholds,
            "regressed_metrics": [],
            "missing_baseline_metrics": list(ERGONOMICS_METRIC_KEYS),
            "unmeasurable_metrics": [],
            "metrics": {},
        }

    reasons = []
    if regressed_metrics:
        reasons.append("ergonomics_regression")
    if missing_baseline_metrics:
        reasons.append("missing_ergonomics_baseline")
    if unmeasurable_metrics:
        reasons.append("unmeasurable_ergonomics")

    if regressed_metrics:
        status = "regressed"
    elif missing_baseline_metrics:
        status = "missing_baseline"
    elif unmeasurable_metrics:
        status = "unmeasurable"
    else:
        status = "pass"

    return {
        "status": status,
        "passed": status == "pass",
        "mode": mode,
        "failure_reasons": reasons,
        "paired": paired,
        "n_pairs": n_pairs,
        "baseline_label": baseline_label,
        "candidate_label": candidate_label,
        "thresholds": active_thresholds,
        "regressed_metrics": regressed_metrics,
        "missing_baseline_metrics": missing_baseline_metrics,
        "unmeasurable_metrics": unmeasurable_metrics,
        "metrics": metrics,
    }


def evaluate_regression_gate(
    report,
    baseline,
    max_drop=0.0,
    allow_drift=False,
    allow_partial_cells=False,
    metric_thresholds=None,
    wall_s_abs_tolerance=0.0,
    max_malformed_rate_increase=None,
    max_fallback_rate_increase=None,
    max_repair_rate_increase=None,
    max_starved_fraction=None,
    allow_dropped_cells=False,
    strict_degeneracy=False,
    gate_profile=None,
    ergonomics=None,
    ergonomics_baseline=None,
    require_ergonomics=False,
    ergonomics_thresholds=None,
    allow_zero_pass_baseline=False,
    wire_probe_only=False,
):
    """Evaluate a compare.py report against a baseline report, failing closed.

    Composes:
      - `check_coverage` (bidirectional cell equality, per-task sets, repeat and usable counts),
      - `check_degeneracy` (profile-aware degenerate-interval and repeat checks),
      - per-cell pass-rate CI regression checks,
      - per-cell resource/error metric checks (`evaluate_cell_metrics`),
      - per-cell tool-call decoding checks (`evaluate_cell_decoding`), and
      - optional transcript ergonomics gating (`_evaluate_ergonomics_gate`).
    """
    if gate_profile is None:
        effective_profile = "stochastic" if strict_degeneracy else DEFAULT_GATE_PROFILE
    else:
        if gate_profile not in GATE_PROFILES:
            raise ValueError(
                f"gate_profile must be one of {GATE_PROFILES}, got {gate_profile!r}"
            )
        effective_profile = "stochastic" if strict_degeneracy else gate_profile

    max_starved_frac = (
        float(max_starved_fraction) if max_starved_fraction is not None else None
    )
    if max_starved_frac is not None and (
        not math.isfinite(max_starved_frac) or not (0.0 <= max_starved_frac <= 1.0)
    ):
        raise ValueError(
            f"max_starved_fraction must be a finite number in [0.0, 1.0], "
            f"got {max_starved_fraction!r}"
        )

    waive_missing_cells = bool(allow_partial_cells or allow_dropped_cells)
    base_cells = baseline.get("cells") or {}
    base_prov = baseline.get("provenance") or {}
    base_per_task_map = baseline.get("per_task")
    base_cell_metrics = baseline.get("cell_metrics")
    cur_cells = report.get("cells") or {}
    cur_prov = report.get("provenance") or {}
    cur_per_task_map = report.get("per_task") or {}
    cur_cell_metrics = report.get("cell_metrics") or {}

    active_thresholds = {}
    for metric in CELL_METRIC_KEYS:
        val = (metric_thresholds or {}).get(metric)
        if val is not None:
            active_thresholds[metric] = float(val)

    thresholds = {
        "malformed": (float(max_malformed_rate_increase)
                      if max_malformed_rate_increase is not None else None),
        "fallback": (float(max_fallback_rate_increase)
                     if max_fallback_rate_increase is not None else None),
        "repair": (float(max_repair_rate_increase)
                   if max_repair_rate_increase is not None else None),
    }

    coverage = check_coverage(
        report,
        baseline,
        max_starved_fraction=max_starved_frac,
        allow_partial_cells=waive_missing_cells,
        allow_dropped_cells=waive_missing_cells,
    )
    degeneracy_profile = (
        "replay"
        if ((wire_probe_only or allow_zero_pass_baseline) and not strict_degeneracy)
        else effective_profile
    )
    degeneracy = check_degeneracy(report, baseline=baseline, profile=degeneracy_profile)

    task_mismatch_cells = {x["cell"] for x in coverage["task_set_mismatches"]}
    dropped_tasks_map = coverage["dropped_tasks"]
    insuff_repeat_cells = set(coverage["insufficient_repeat_cells"])
    shrunk_sample_set = set(coverage["shrunk_sample_cells"])
    degenerate_cell_keys = set(degeneracy["degenerate_cell_keys"])
    degen_cell_info = degeneracy["cell_info"]

    unserved = dict(report.get("unserved_cells") or {})
    contrast_drifts = list(report.get("contrast_drift") or [])
    baseline_drifts = []
    missing_baseline = []
    unmeasurable = []
    unmeasurable_pass_rate_baseline = []
    regressed = []
    missing_baseline_metrics = []
    unmeasurable_metrics = []
    regressed_metrics = []
    missing_baseline_decoding = []
    unmeasurable_decoding = []
    decoding_regressed = []
    decoding_warned = []
    starved_exceeded_cells = []
    cell_results = {}

    eps = 1e-12
    for key, cur in cur_cells.items():
        n_total = int(cur.get("n", 0) or 0)
        n_starved = int(cur.get("n_starved", 0) or 0)
        starved_fraction = (n_starved / n_total) if n_total > 0 else None
        starved_exceeded = bool(
            max_starved_frac is not None
            and starved_fraction is not None
            and starved_fraction > max_starved_frac + eps
        )
        if starved_exceeded:
            starved_exceeded_cells.append(key)

        if key not in base_cells or not isinstance(base_cells[key], dict):
            missing_baseline.append(key)
            cell_results[key] = {
                "status": "missing_baseline",
                "regressed": False,
                "decoding_regressed": False,
                "current_mean": _finite_number(cur.get("mean")),
                "current_lo": _finite_number(cur.get("lo")),
                "current_hi": _finite_number(cur.get("hi")),
                "n_repeats": cur.get("n_repeats"),
                "n_starved": n_starved,
                "starved_fraction": starved_fraction,
                "starved_exceeded": starved_exceeded,
                "n_unserved": cur.get("n_unserved", 0),
            }
            continue

        base = base_cells[key]
        base_proto = (base_prov.get(key) or {}).get("protocol") if isinstance(base_prov, dict) else None
        cur_proto = (cur_prov.get(key) or {}).get("protocol") if isinstance(cur_prov, dict) else None
        base_cell_per_task = base_per_task_map.get(key) if isinstance(base_per_task_map, dict) else None
        cur_cell_per_task = cur_per_task_map.get(key) if isinstance(cur_per_task_map, dict) else None
        base_n_repeats_raw = base.get("n_repeats")
        cur_n_repeats_raw = cur.get("n_repeats")
        cell_drift = []
        if isinstance(base_proto, dict) and base_proto:
            base_ver = base_proto.get("protocol_schema_version")
            is_pre_v4 = (
                base_ver is None
                or (isinstance(base_ver, int) and not isinstance(base_ver, bool) and base_ver < 4)
            )
            if is_pre_v4:
                # Compatibility fallback for v3 and legacy unversioned baselines
                # lacking v4 keys: check all pre-v4 keys via protocol_drift, and
                # enforce task-set and repeat-count parity directly via per_task
                # and n_repeats below.
                compat_base = dict(base_proto)
                compat_cur = dict(cur_proto) if isinstance(cur_proto, dict) else cur_proto
                for k in V4_PROTOCOL_KEYS:
                    if k not in compat_base:
                        compat_base[k] = None
                    if isinstance(compat_cur, dict) and k in compat_cur and compat_base[k] is None:
                        compat_cur[k] = None
                cell_drift = protocol_drift(compat_base, compat_cur)
            else:
                cell_drift = protocol_drift(base_proto, cur_proto)

        base_task_names = (
            sorted(base_cell_per_task.keys())
            if isinstance(base_cell_per_task, dict) and base_cell_per_task else None
        )
        cur_task_names = (
            sorted(cur_cell_per_task.keys())
            if isinstance(cur_cell_per_task, dict) and cur_cell_per_task else None
        )
        if base_task_names is not None and cur_task_names is not None and cur_task_names != base_task_names:
            if "task_set_digest" not in cell_drift:
                cell_drift.append("task_set_digest")
        if (
            isinstance(base_n_repeats_raw, int) and not isinstance(base_n_repeats_raw, bool)
            and isinstance(cur_n_repeats_raw, int) and not isinstance(cur_n_repeats_raw, bool)
            and cur_n_repeats_raw > 0
            and cur_n_repeats_raw != base_n_repeats_raw
        ):
            if "repeat_count" not in cell_drift:
                cell_drift.append("repeat_count")
        if cell_drift:
            baseline_drifts.append({"cell": key, "keys": cell_drift})

        base_mean = _finite_number(base.get("mean"))
        base_lo = _finite_number(base.get("lo"))
        base_hi = _finite_number(base.get("hi"))
        cur_mean = _finite_number(cur.get("mean"))
        cur_lo = _finite_number(cur.get("lo"))
        cur_hi = _finite_number(cur.get("hi"))
        n_unserved = int(cur.get("n_unserved", 0) or 0)

        dec_diag, dec_missing_recs, dec_unmeas_recs = evaluate_cell_decoding(
            key, cur, base, thresholds, eps=eps
        )
        missing_baseline_decoding.extend(dec_missing_recs)
        unmeasurable_decoding.extend(dec_unmeas_recs)
        is_dec_regressed = dec_diag["regressed"]
        is_dec_warned = dec_diag["warned"]
        any_dec_missing = bool(dec_diag["missing_baseline_metrics"])
        any_dec_unmeasurable = bool(dec_diag["unmeasurable_metrics"])

        base_n_repeats = _nonneg_int(base.get("n_repeats"))
        cur_n_usable = _nonneg_int(cur.get("n_usable"))
        base_n_usable = _nonneg_int(base.get("n_usable"))
        cell_insufficient_repeats = key in insuff_repeat_cells
        cell_shrunk_sample = key in shrunk_sample_set
        cell_is_degenerate = key in degenerate_cell_keys
        cell_task_mismatch = key in task_mismatch_cells
        cell_dropped_tasks = list(dropped_tasks_map.get(key) or [])
        dinfo = degen_cell_info.get(key) or {}
        cur_degen_reason = dinfo.get("cur_reason")
        base_degen_reason = dinfo.get("base_reason")
        cell_newly_degenerate = bool(dinfo.get("newly_degenerate"))
        cell_degeneracy_failed = bool(dinfo.get("degeneracy_failed"))

        if base_mean is None or cur_mean is None or cur_lo is None or cur_hi is None:
            unmeasurable.append(key)
            cell_results[key] = {
                "status": "unmeasurable",
                "regressed": False,
                "decoding_regressed": is_dec_regressed,
                "tool_call_decoding": dec_diag,
                "baseline_mean": base_mean,
                "baseline_lo": base_lo,
                "baseline_hi": base_hi,
                "current_mean": cur_mean,
                "current_lo": cur_lo,
                "current_hi": cur_hi,
                "n_repeats": cur.get("n_repeats"),
                "baseline_n_repeats": base_n_repeats,
                "insufficient_repeats": cell_insufficient_repeats,
                "n_usable": cur_n_usable,
                "baseline_n_usable": base_n_usable,
                "shrunk_sample_size": cell_shrunk_sample,
                "dropped_tasks": cell_dropped_tasks,
                "task_set_mismatch": cell_task_mismatch,
                "degenerate_interval": cell_is_degenerate,
                "degenerate_interval_reason": cur_degen_reason,
                "baseline_degenerate_interval": base_degen_reason,
                "newly_degenerate": cell_newly_degenerate,
                "degeneracy_failed": cell_degeneracy_failed,
                "n_starved": n_starved,
                "starved_fraction": starved_fraction,
                "starved_exceeded": starved_exceeded,
                "n_unserved": n_unserved,
                "protocol_drift": cell_drift,
            }
            continue

        drop = base_mean - cur_mean
        drop_ci_lo = base_mean - cur_hi
        drop_ci_hi = base_mean - cur_lo
        threshold = base_mean - max_drop
        pass_rate_baseline_unmeasurable = bool(
            effective_profile == "stochastic" and base_mean <= max_drop + eps
        )
        if wire_probe_only:
            pass_rate_headroom_failed = False
            pass_regressed = False
        else:
            pass_rate_headroom_failed = bool(
                pass_rate_baseline_unmeasurable and not allow_zero_pass_baseline
            )
            if pass_rate_headroom_failed:
                unmeasurable_pass_rate_baseline.append(key)
            pass_regressed = bool(
                not pass_rate_baseline_unmeasurable and drop_ci_lo > max_drop + eps
            )

        if is_dec_regressed and n_unserved == 0:
            decoding_regressed.append(key)
        elif is_dec_warned and n_unserved == 0:
            decoding_warned.append(key)

        metric_verdicts = {}
        any_metric_regressed = False
        any_metric_missing = False
        any_metric_unmeasurable = False
        if active_thresholds:
            base_m_map = (base_cell_metrics.get(key)
                          if isinstance(base_cell_metrics, dict) else None)
            cur_m_map = (cur_cell_metrics.get(key)
                         if isinstance(cur_cell_metrics, dict) else None)
            (
                metric_verdicts,
                any_metric_regressed,
                any_metric_missing,
                any_metric_unmeasurable,
                m_missing_recs,
                m_unmeas_recs,
                m_reg_recs,
            ) = evaluate_cell_metrics(
                key,
                cur_m_map,
                base_m_map,
                active_thresholds,
                n_unserved,
                wall_s_abs_tolerance=wall_s_abs_tolerance,
                eps=eps,
            )
            missing_baseline_metrics.extend(m_missing_recs)
            unmeasurable_metrics.extend(m_unmeas_recs)
            regressed_metrics.extend(m_reg_recs)

        is_regressed = pass_regressed or any_metric_regressed
        if n_unserved > 0:
            status = "unserved"
        elif is_regressed:
            status = "regressed"
            if pass_regressed:
                regressed.append(key)
        elif is_dec_regressed:
            status = "decoding_regressed"
        elif pass_rate_headroom_failed:
            status = "unmeasurable_pass_rate_baseline"
        elif any_metric_missing or any_dec_missing:
            status = "missing_baseline_metric"
        elif any_metric_unmeasurable or any_dec_unmeasurable:
            status = "unmeasurable"
        elif starved_exceeded:
            status = "excessive_starvation"
        elif cell_task_mismatch:
            status = "task_set_mismatch"
        elif cell_insufficient_repeats:
            status = "insufficient_repeats"
        elif cell_is_degenerate or cell_degeneracy_failed:
            status = "degenerate_interval"
        elif cell_shrunk_sample:
            status = "shrunk_sample_size"
        else:
            status = "pass"

        entry = {
            "status": status,
            "regressed": is_regressed,
            "pass_rate_gated": not wire_probe_only and not (
                allow_zero_pass_baseline and pass_rate_baseline_unmeasurable
            ),
            "pass_rate_regressed": pass_regressed,
            "pass_rate_baseline_unmeasurable": pass_rate_baseline_unmeasurable,
            "unmeasurable_pass_rate_baseline": pass_rate_headroom_failed,
            "pass_rate_gating_disabled": bool(
                wire_probe_only
                or (allow_zero_pass_baseline and pass_rate_baseline_unmeasurable)
            ),
            "decoding_regressed": is_dec_regressed,
            "tool_call_decoding": dec_diag,
            "baseline_mean": base_mean,
            "baseline_lo": base_lo,
            "baseline_hi": base_hi,
            "current_mean": cur_mean,
            "current_lo": cur_lo,
            "current_hi": cur_hi,
            "drop": drop,
            "drop_ci_lo": drop_ci_lo,
            "drop_ci_hi": drop_ci_hi,
            "max_drop": float(max_drop),
            "threshold": threshold,
            "n_repeats": cur.get("n_repeats"),
            "baseline_n_repeats": base_n_repeats,
            "insufficient_repeats": cell_insufficient_repeats,
            "n_usable": cur_n_usable,
            "baseline_n_usable": base_n_usable,
            "shrunk_sample_size": cell_shrunk_sample,
            "dropped_tasks": cell_dropped_tasks,
            "task_set_mismatch": cell_task_mismatch,
            "degenerate_interval": cell_is_degenerate,
            "degenerate_interval_reason": cur_degen_reason,
            "baseline_degenerate_interval": base_degen_reason,
            "newly_degenerate": cell_newly_degenerate,
            "degeneracy_failed": cell_degeneracy_failed,
            "n_starved": n_starved,
            "starved_fraction": starved_fraction,
            "starved_exceeded": starved_exceeded,
            "n_unserved": n_unserved,
            "protocol_drift": cell_drift,
        }
        if metric_verdicts:
            entry["metrics"] = metric_verdicts
        cell_results[key] = entry

    erg_data = ergonomics if ergonomics is not None else report.get("ergonomics")
    ergonomics_gate = _evaluate_ergonomics_gate(
        erg_data,
        ergonomics_baseline=ergonomics_baseline,
        require_ergonomics=require_ergonomics,
        ergonomics_thresholds=ergonomics_thresholds,
        eps=eps,
    )

    has_drift = bool(contrast_drifts or baseline_drifts)
    failure_reasons = []

    def _add_reason(reason):
        if reason not in failure_reasons:
            failure_reasons.append(reason)

    if not cur_cells:
        _add_reason("no_cells")
    if unserved:
        _add_reason("unserved_episodes")
    if has_drift and not allow_drift:
        _add_reason("protocol_drift")
    if missing_baseline:
        _add_reason("missing_baseline_cells")
    if coverage["missing_candidate_cells"] and not waive_missing_cells:
        _add_reason("missing_candidate_cells")
        _add_reason("dropped_baseline_cells")
    if coverage["task_set_mismatches"]:
        _add_reason("task_set_mismatch")
    if coverage["dropped_tasks"]:
        _add_reason("dropped_tasks")
    if coverage["insufficient_repeats"]:
        _add_reason("insufficient_repeats")
    if coverage["insufficient_usable"]:
        _add_reason("insufficient_usable")
        _add_reason("shrunk_sample_size")
    if degeneracy["degenerate_intervals"]:
        _add_reason("degenerate_interval")
    if degeneracy["failed_degenerate_cells"]:
        _add_reason("degenerate_intervals")
    if unmeasurable:
        _add_reason("unmeasurable_cells")
    if unmeasurable_pass_rate_baseline:
        _add_reason("unmeasurable_pass_rate_baseline")
    if missing_baseline_metrics:
        _add_reason("missing_baseline_metrics")
    if unmeasurable_metrics:
        _add_reason("unmeasurable_metrics")
    if missing_baseline_decoding:
        _add_reason("missing_baseline_decoding_telemetry")
    if unmeasurable_decoding:
        _add_reason("unmeasurable_decoding_telemetry")
    if regressed:
        _add_reason("regression")
    if regressed_metrics:
        _add_reason("metric_regression")
    if decoding_regressed:
        _add_reason("tool_call_decoding_regression")
    if starved_exceeded_cells:
        _add_reason("excessive_starvation")
    for reason in ergonomics_gate.get("failure_reasons") or []:
        _add_reason(reason)

    return {
        "passed": len(failure_reasons) == 0,
        "gate_profile": effective_profile,
        "wire_probe_only": bool(wire_probe_only),
        "max_drop": float(max_drop),
        "max_starved_fraction": max_starved_frac,
        "metric_thresholds": active_thresholds,
        "allow_drift": bool(allow_drift),
        "allow_partial_cells": waive_missing_cells,
        "partial_cells_allowed": waive_missing_cells,
        "allow_dropped_cells": waive_missing_cells,
        "dropped_cells_allowed": waive_missing_cells and bool(coverage["dropped_baseline_cells"]),
        "allow_zero_pass_baseline": bool(allow_zero_pass_baseline),
        "zero_pass_baseline_allowed": bool(allow_zero_pass_baseline),
        "strict_degeneracy": bool(strict_degeneracy or effective_profile == "stochastic"),
        "tool_call_thresholds": {
            "max_malformed_rate_increase": thresholds["malformed"],
            "max_fallback_rate_increase": thresholds["fallback"],
            "max_repair_rate_increase": thresholds["repair"],
        },
        "failure_reasons": failure_reasons,
        "coverage": coverage,
        "degeneracy": degeneracy,
        "missing_candidate_cells": coverage["missing_candidate_cells"],
        "dropped_baseline_cells": coverage["dropped_baseline_cells"],
        "task_set_mismatches": coverage["task_set_mismatches"],
        "task_mismatches": coverage["task_mismatches"],
        "dropped_tasks": coverage["dropped_tasks"],
        "insufficient_repeats": coverage["insufficient_repeats"],
        "insufficient_repeat_cells": coverage["insufficient_repeat_cells"],
        "insufficient_usable": coverage["insufficient_usable"],
        "shrunk_sample_cells": coverage["shrunk_sample_cells"],
        "degenerate_intervals": degeneracy["degenerate_intervals"],
        "degenerate_cells": degeneracy["degenerate_cells"],
        "failed_degenerate_cells": degeneracy["failed_degenerate_cells"],
        "allowed_degenerate_intervals": degeneracy["allowed_degenerate_intervals"],
        "unserved_cells": unserved,
        "starved_exceeded_cells": starved_exceeded_cells,
        "protocol_drift": {
            "contrast": contrast_drifts,
            "baseline": baseline_drifts,
        },
        "protocol_drift_allowed": bool(allow_drift) and has_drift,
        "missing_baseline_cells": missing_baseline,
        "unmeasurable_cells": unmeasurable,
        "unmeasurable_pass_rate_baseline_cells": unmeasurable_pass_rate_baseline,
        "regressed_cells": regressed,
        "pass_rate_regressed_cells": list(regressed),
        "decoding_regressed_cells": decoding_regressed,
        "decoding_warned_cells": decoding_warned,
        "missing_baseline_decoding": missing_baseline_decoding,
        "unmeasurable_decoding": unmeasurable_decoding,
        "missing_baseline_metrics": missing_baseline_metrics,
        "unmeasurable_metrics": unmeasurable_metrics,
        "regressed_metrics": regressed_metrics,
        "ergonomics": ergonomics_gate,
        "cells": cell_results,
    }


def _extract_ci95(metric_obj):
    """Extract finite (lo, hi) from a metric dict's ci95 list, else (None, None)."""
    if not isinstance(metric_obj, dict):
        return None, None
    ci = metric_obj.get("ci95")
    if not isinstance(ci, (list, tuple)) or len(ci) != 2:
        return None, None
    return _finite_number(ci[0]), _finite_number(ci[1])


def evaluate_ergonomics_gate(ergonomics, baseline=None, thresholds=None):
    """Evaluate a transcript ergonomics report against a baseline or paired comparison.

    All four ergonomics metrics (`calls_to_first_useful_answer`,
    `wrong_tool_rate`, `grep_fallback_rate`, `tool_output_tokens`) are
    lower-is-better: a statistically confirmed increase (`ci_lo > threshold`)
    fails closed.

    Modes:
      - `baseline`: when `baseline` is provided, compares `ergonomics["summary"]`
        against `baseline["summary"]`, verifies `n_runs >= baseline_n_runs`, and
        checks per-task set equality when `runs` records `task_id`.
      - `comparison`: when `baseline` is None and `ergonomics["comparison"]` is
        present, gates each metric's paired/unpaired delta CI (`ci95[0] > tol`).
      - `summary_only`: when neither `baseline` nor `comparison` is present,
        validates summary integrity (`n_runs > 0`, `total_bad_lines == 0`, and
        finite metric estimates).
    """
    eps = 1e-12
    tol_map = {}
    for metric in ERGONOMICS_METRIC_KEYS:
        raw = (thresholds or {}).get(metric, 0.0)
        val = _finite_number(raw)
        if val is None or val < 0.0:
            raise ValueError(
                f"ergonomics threshold for {metric!r} must be a finite number >= 0.0, "
                f"got {raw!r}"
            )
        tol_map[metric] = val

    failure_reasons = []

    def _add_reason(reason):
        if reason not in failure_reasons:
            failure_reasons.append(reason)

    if not isinstance(ergonomics, dict) or not isinstance(ergonomics.get("summary"), dict):
        return {
            "passed": False,
            "mode": "invalid",
            "failure_reasons": ["invalid_ergonomics_report"],
            "n_runs": 0,
            "total_bad_lines": 0,
            "regressed_metrics": [],
            "missing_baseline_metrics": [],
            "unmeasurable_metrics": list(ERGONOMICS_METRIC_KEYS),
            "task_mismatch": None,
            "metrics": {},
        }

    summary = ergonomics["summary"]
    n_runs = _finite_int(summary.get("n_runs"))
    total_bad_lines = _finite_int(summary.get("total_bad_lines"))
    if n_runs is None or n_runs <= 0:
        _add_reason("no_ergonomics_runs")
    if total_bad_lines is not None and total_bad_lines > 0:
        _add_reason("bad_transcript_lines")

    regressed_metrics = []
    missing_baseline_metrics = []
    unmeasurable_metrics = []
    metric_verdicts = {}
    task_mismatch = None

    if baseline is not None:
        mode = "baseline"
        if not isinstance(baseline, dict) or not isinstance(baseline.get("summary"), dict):
            _add_reason("invalid_ergonomics_baseline")
            return {
                "passed": False,
                "mode": mode,
                "failure_reasons": failure_reasons,
                "n_runs": n_runs or 0,
                "total_bad_lines": total_bad_lines or 0,
                "regressed_metrics": [],
                "missing_baseline_metrics": list(ERGONOMICS_METRIC_KEYS),
                "unmeasurable_metrics": [],
                "task_mismatch": None,
                "metrics": {},
            }

        base_summary = baseline["summary"]
        base_n_runs = _finite_int(base_summary.get("n_runs"))
        if base_n_runs is not None and (n_runs is None or n_runs < base_n_runs):
            _add_reason("insufficient_ergonomics_runs")

        base_runs = baseline.get("runs")
        cur_runs = ergonomics.get("runs")
        if isinstance(base_runs, list) and base_runs:
            base_tasks = {
                r["task_id"] for r in base_runs
                if isinstance(r, dict) and r.get("task_id")
            }
            if base_tasks:
                cur_tasks = (
                    {
                        r["task_id"] for r in cur_runs
                        if isinstance(r, dict) and r.get("task_id")
                    }
                    if isinstance(cur_runs, list)
                    else set()
                )
                if base_tasks != cur_tasks:
                    task_mismatch = {
                        "missing_tasks": sorted(base_tasks - cur_tasks),
                        "extra_tasks": sorted(cur_tasks - base_tasks),
                    }
                    _add_reason("ergonomics_task_mismatch")

        for metric in ERGONOMICS_METRIC_KEYS:
            bm = base_summary.get(metric)
            cm = summary.get(metric)
            b_mean = _finite_number(bm.get("mean")) if isinstance(bm, dict) else None
            b_lo, b_hi = _extract_ci95(bm)
            c_mean = _finite_number(cm.get("mean")) if isinstance(cm, dict) else None
            c_lo, c_hi = _extract_ci95(cm)
            tol = tol_map[metric]

            if b_mean is None:
                missing_baseline_metrics.append(metric)
                metric_verdicts[metric] = {
                    "status": "missing_baseline_metric",
                    "regressed": False,
                    "baseline_mean": None,
                    "current_mean": c_mean,
                    "current_lo": c_lo,
                    "current_hi": c_hi,
                    "max_increase": tol,
                }
                continue
            if c_mean is None or c_lo is None or c_hi is None:
                unmeasurable_metrics.append(metric)
                metric_verdicts[metric] = {
                    "status": "unmeasurable",
                    "regressed": False,
                    "baseline_mean": b_mean,
                    "baseline_lo": b_lo,
                    "baseline_hi": b_hi,
                    "current_mean": c_mean,
                    "current_lo": c_lo,
                    "current_hi": c_hi,
                    "max_increase": tol,
                }
                continue

            delta = c_mean - b_mean
            delta_ci_lo = c_lo - b_mean
            delta_ci_hi = c_hi - b_mean
            regressed = bool(delta_ci_lo > tol + eps)
            if regressed:
                regressed_metrics.append(metric)
            metric_verdicts[metric] = {
                "status": "regressed" if regressed else "pass",
                "regressed": regressed,
                "baseline_mean": b_mean,
                "baseline_lo": b_lo,
                "baseline_hi": b_hi,
                "current_mean": c_mean,
                "current_lo": c_lo,
                "current_hi": c_hi,
                "delta": delta,
                "delta_ci_lo": delta_ci_lo,
                "delta_ci_hi": delta_ci_hi,
                "max_increase": tol,
                "threshold": b_mean + tol,
            }
    elif isinstance(ergonomics.get("comparison"), dict) and ergonomics["comparison"]:
        mode = "comparison"
        cmp_block = ergonomics["comparison"]
        for metric in ERGONOMICS_METRIC_KEYS:
            d = cmp_block.get(metric)
            d_mean = _finite_number(d.get("mean")) if isinstance(d, dict) else None
            d_lo, d_hi = _extract_ci95(d)
            tol = tol_map[metric]
            if d_mean is None or d_lo is None or d_hi is None:
                unmeasurable_metrics.append(metric)
                metric_verdicts[metric] = {
                    "status": "unmeasurable",
                    "regressed": False,
                    "delta_mean": d_mean,
                    "delta_ci_lo": d_lo,
                    "delta_ci_hi": d_hi,
                    "max_increase": tol,
                }
                continue
            regressed = bool(d_lo > tol + eps)
            if regressed:
                regressed_metrics.append(metric)
            metric_verdicts[metric] = {
                "status": "regressed" if regressed else "pass",
                "regressed": regressed,
                "delta_mean": d_mean,
                "delta_ci_lo": d_lo,
                "delta_ci_hi": d_hi,
                "direction": d.get("direction", "inconclusive"),
                "max_increase": tol,
            }
    else:
        mode = "summary_only"
        for metric in ERGONOMICS_METRIC_KEYS:
            cm = summary.get(metric)
            c_mean = _finite_number(cm.get("mean")) if isinstance(cm, dict) else None
            c_lo, c_hi = _extract_ci95(cm)
            if c_mean is None or c_lo is None or c_hi is None:
                unmeasurable_metrics.append(metric)
                metric_verdicts[metric] = {
                    "status": "unmeasurable",
                    "regressed": False,
                    "current_mean": c_mean,
                    "current_lo": c_lo,
                    "current_hi": c_hi,
                }
            else:
                metric_verdicts[metric] = {
                    "status": "pass",
                    "regressed": False,
                    "current_mean": c_mean,
                    "current_lo": c_lo,
                    "current_hi": c_hi,
                }

    if missing_baseline_metrics:
        _add_reason("missing_baseline_ergonomics_metrics")
    if unmeasurable_metrics:
        _add_reason("unmeasurable_ergonomics_metrics")
    if regressed_metrics:
        _add_reason("ergonomics_regression")

    return {
        "passed": len(failure_reasons) == 0,
        "mode": mode,
        "failure_reasons": failure_reasons,
        "n_runs": n_runs or 0,
        "total_bad_lines": total_bad_lines or 0,
        "regressed_metrics": regressed_metrics,
        "missing_baseline_metrics": missing_baseline_metrics,
        "unmeasurable_metrics": unmeasurable_metrics,
        "task_mismatch": task_mismatch,
        "metrics": metric_verdicts,
    }
