"""NDJSON telemetry parser and summary statistics for bench/compaction/.

Stdlib-only plus bench/mh/stats.py for bootstrap confidence intervals.
Explicitly distinguishes unreported cache/timing fields (None) from explicit
zero measurements so missing server telemetry never masquerades as 0.
"""
import json
import math
import os
import statistics
import sys

_BENCH_ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
if _BENCH_ROOT not in sys.path:
    sys.path.append(_BENCH_ROOT)

from mh import stats as mh_stats  # noqa: E402


def _optional_number(obj, key, cast=float):
    """Return cast(obj[key]) when present and finite, else None (unreported)."""
    if key not in obj or obj[key] is None:
        return None
    try:
        val = cast(obj[key])
    except (TypeError, ValueError):
        return None
    if isinstance(val, float) and not math.isfinite(val):
        return None
    return val


def parse_ndjson_stream(raw_text):
    """Parse manvi run --json NDJSON output into per-step telemetry and diagnostics.

    Returns a dict with:
      - steps: list of per-step usage dicts
      - compaction_events: list of context/tool_result_compacted payloads
      - overflow_events: list of context/overflow payloads
      - compaction_count: int
      - overflow_count: int
      - session_id: str or None
      - malformed_lines: int
    """
    steps = []
    compaction_events = []
    overflow_events = []
    session_id = None
    malformed_lines = 0
    step_idx = 0

    for line in (raw_text or "").splitlines():
        line = line.strip()
        if not line:
            continue
        try:
            ev = json.loads(line)
        except json.JSONDecodeError:
            malformed_lines += 1
            continue
        if not isinstance(ev, dict):
            malformed_lines += 1
            continue

        kind = ev.get("kind")
        if kind == "session.start" and ev.get("session_id"):
            session_id = ev["session_id"]
        elif kind == "step.usage":
            step_idx += 1
            inp = _optional_number(ev, "input_tokens", int)
            out = _optional_number(ev, "output_tokens", int)
            cache_read = _optional_number(ev, "cache_read_tokens", int)
            prompt_eval_ms = _optional_number(ev, "prompt_eval_ms", float)
            prompt_tps = _optional_number(ev, "prompt_tokens_per_second", float)
            output_tps = _optional_number(ev, "output_tokens_per_second", float)

            # Distinguish unreported cache_read_tokens (None) from a reported value.
            cache_reuse = None
            if cache_read is not None and inp is not None and inp > 0:
                cache_reuse = cache_read / inp

            steps.append({
                "step": step_idx,
                "input_tokens": inp,
                "output_tokens": out,
                "cache_read_tokens": cache_read,
                "cache_reuse_ratio": cache_reuse,
                "prompt_eval_ms": prompt_eval_ms,
                "prompt_tokens_per_second": prompt_tps,
                "output_tokens_per_second": output_tps,
                "no_response": bool(ev.get("no_response", False)),
            })
        elif kind == "diagnostic":
            diag_type = ev.get("type")
            data = ev.get("data")
            if diag_type == "context/tool_result_compacted":
                compaction_events.append(data if isinstance(data, dict) else {})
            elif diag_type == "context/overflow":
                overflow_events.append(data if isinstance(data, dict) else {})

    return {
        "session_id": session_id,
        "steps": steps,
        "compaction_events": compaction_events,
        "overflow_events": overflow_events,
        "compaction_count": len(compaction_events),
        "overflow_count": len(overflow_events),
        "malformed_lines": malformed_lines,
    }


def summarize_trial_telemetry(parsed, passed):
    """Compute per-trial KV cache, prefill latency, and compaction metrics.

    Cold prefill latency is step 1's prompt_eval_ms; warm prefill latency is the
    median prompt_eval_ms across steps 2..N. Unreported timings stay None.
    """
    steps = [s for s in parsed["steps"] if not s.get("no_response")]

    cold_prefill_ms = None
    warm_prefill_ms = None
    warm_to_cold_ratio = None

    if steps:
        cold_prefill_ms = steps[0].get("prompt_eval_ms")
        warm_vals = [
            s["prompt_eval_ms"] for s in steps[1:]
            if s.get("prompt_eval_ms") is not None
        ]
        if warm_vals:
            warm_prefill_ms = statistics.median(warm_vals)
        if (
            cold_prefill_ms is not None
            and cold_prefill_ms > 0
            and warm_prefill_ms is not None
        ):
            warm_to_cold_ratio = warm_prefill_ms / cold_prefill_ms

    # Warm cache reuse is computed across steps 2..N (step 1 is cold prefill).
    warm_reuse_vals = [
        s["cache_reuse_ratio"] for s in steps[1:]
        if s.get("cache_reuse_ratio") is not None
    ]
    warm_cache_reuse_mean = (
        sum(warm_reuse_vals) / len(warm_reuse_vals) if warm_reuse_vals else None
    )

    all_reuse_vals = [
        s["cache_reuse_ratio"] for s in steps
        if s.get("cache_reuse_ratio") is not None
    ]
    cache_reported_steps = len(all_reuse_vals)
    timing_reported_steps = sum(
        1 for s in steps if s.get("prompt_eval_ms") is not None
    )

    prompt_tps_vals = [
        s["prompt_tokens_per_second"] for s in steps
        if s.get("prompt_tokens_per_second") is not None
    ]
    output_tps_vals = [
        s["output_tokens_per_second"] for s in steps
        if s.get("output_tokens_per_second") is not None
    ]

    compacted = parsed["compaction_count"] > 0
    return {
        "step_count": len(steps),
        "cold_prefill_ms": cold_prefill_ms,
        "warm_prefill_ms": warm_prefill_ms,
        "warm_to_cold_prefill_ratio": warm_to_cold_ratio,
        "warm_cache_reuse_ratio": warm_cache_reuse_mean,
        "prompt_tokens_per_second_mean": (
            sum(prompt_tps_vals) / len(prompt_tps_vals) if prompt_tps_vals else None
        ),
        "output_tokens_per_second_mean": (
            sum(output_tps_vals) / len(output_tps_vals) if output_tps_vals else None
        ),
        "compaction_count": parsed["compaction_count"],
        "overflow_count": parsed["overflow_count"],
        "compacted": compacted,
        "passed": bool(passed),
        "post_compaction_passed": bool(passed) if compacted else None,
        "telemetry_coverage": {
            "total_steps": len(steps),
            "cache_reported_steps": cache_reported_steps,
            "timing_reported_steps": timing_reported_steps,
            "cache_telemetry_missing": len(steps) > 0 and cache_reported_steps == 0,
            "timing_telemetry_missing": len(steps) > 0 and timing_reported_steps == 0,
        },
    }


def _bootstrap_metric(by_rep, n_boot=5000, rng_seed=0):
    """Run mh.stats.bootstrap_ci over per-repeat values, handling empty/unreported."""
    reps = sorted(by_rep.keys())
    xs = [by_rep[r] for r in reps if by_rep[r] is not None]
    if not xs:
        return {
            "reported": False,
            "n_repeats": 0,
            "mean": None,
            "ci_lo": None,
            "ci_hi": None,
            "degeneracy": "unreported",
        }
    m, lo, hi = mh_stats.bootstrap_ci(xs, n_boot=n_boot, rng_seed=rng_seed)
    return {
        "reported": True,
        "n_repeats": len(xs),
        "mean": m,
        "ci_lo": lo,
        "ci_hi": hi,
        "degeneracy": mh_stats.ci_degeneracy(xs),
    }


def per_repeat_metric(trials, field, only_compacted=False):
    """Aggregate a trial metric by repeat index -> mean across tasks in that repeat."""
    grouped = {}
    for t in trials:
        if only_compacted and not t.get("compacted"):
            continue
        val = t.get(field)
        if val is None:
            continue
        rep = int(t.get("repeat", 0))
        grouped.setdefault(rep, []).append(float(val))
    return {rep: sum(vs) / len(vs) for rep, vs in sorted(grouped.items()) if vs}


def summarize_report(trials, n_boot=5000, rng_seed=0):
    """Compute suite-level summary with bootstrap CIs across repeats."""
    pass_by_rep = per_repeat_metric(trials, "passed")
    post_compact_by_rep = per_repeat_metric(trials, "passed", only_compacted=True)
    warm_cache_by_rep = per_repeat_metric(trials, "warm_cache_reuse_ratio")
    cold_ms_by_rep = per_repeat_metric(trials, "cold_prefill_ms")
    warm_ms_by_rep = per_repeat_metric(trials, "warm_prefill_ms")
    ratio_by_rep = per_repeat_metric(trials, "warm_to_cold_prefill_ratio")

    total_compactions = sum(int(t.get("compaction_count", 0)) for t in trials)
    total_overflows = sum(int(t.get("overflow_count", 0)) for t in trials)
    compacted_trials = sum(1 for t in trials if t.get("compacted"))

    missing_cache_trials = sum(
        1 for t in trials
        if t.get("telemetry_coverage", {}).get("cache_telemetry_missing")
    )
    missing_timing_trials = sum(
        1 for t in trials
        if t.get("telemetry_coverage", {}).get("timing_telemetry_missing")
    )

    return {
        "n_trials": len(trials),
        "compacted_trials": compacted_trials,
        "total_compactions": total_compactions,
        "total_overflows": total_overflows,
        "pass_rate": _bootstrap_metric(pass_by_rep, n_boot=n_boot, rng_seed=rng_seed),
        "post_compaction_pass_rate": _bootstrap_metric(
            post_compact_by_rep, n_boot=n_boot, rng_seed=rng_seed
        ),
        "warm_cache_reuse_ratio": _bootstrap_metric(
            warm_cache_by_rep, n_boot=n_boot, rng_seed=rng_seed
        ),
        "cold_prefill_ms": _bootstrap_metric(
            cold_ms_by_rep, n_boot=n_boot, rng_seed=rng_seed
        ),
        "warm_prefill_ms": _bootstrap_metric(
            warm_ms_by_rep, n_boot=n_boot, rng_seed=rng_seed
        ),
        "warm_to_cold_prefill_ratio": _bootstrap_metric(
            ratio_by_rep, n_boot=n_boot, rng_seed=rng_seed
        ),
        "missing_telemetry": {
            "cache_missing_trials": missing_cache_trials,
            "timing_missing_trials": missing_timing_trials,
        },
    }
