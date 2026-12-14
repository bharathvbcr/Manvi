#!/usr/bin/env python3
"""Regression gate for local compaction & KV cache benchmark reports.

Reuses bench/mh/stats.py bootstrap confidence intervals and paired-delta
statistics to compare a candidate report against a pinned baseline report.
Exits 0 on pass and non-zero (1) on statistically significant or threshold
regressions in warm cache reuse, prefill latency, or task pass rate.
"""
import argparse
import json
import os
import sys

_HERE = os.path.dirname(os.path.abspath(__file__))
_BENCH_ROOT = os.path.dirname(_HERE)
if _HERE not in sys.path:
    sys.path.insert(0, _HERE)
if _BENCH_ROOT not in sys.path:
    sys.path.append(_BENCH_ROOT)

from metrics import per_repeat_metric  # noqa: E402
from mh import stats as mh_stats  # noqa: E402


def _paired_check(
    name,
    base_by_rep,
    cand_by_rep,
    higher_is_better,
    max_regression,
    n_boot=5000,
    rng_seed=0,
):
    """Compare candidate vs baseline on paired repeat indices using bootstrap CI."""
    if not base_by_rep and not cand_by_rep:
        return {
            "metric": name,
            "status": "skipped",
            "reason": "unreported in both baseline and candidate",
            "regressed": False,
        }
    if base_by_rep and not cand_by_rep:
        return {
            "metric": name,
            "status": "regressed",
            "reason": "telemetry present in baseline but missing in candidate",
            "regressed": True,
        }
    if not base_by_rep and cand_by_rep:
        return {
            "metric": name,
            "status": "ok",
            "reason": "newly reported in candidate",
            "regressed": False,
        }

    deltas, keys = mh_stats.aligned_deltas(cand_by_rep, base_by_rep)
    if not deltas:
        return {
            "metric": name,
            "status": "regressed",
            "reason": "no overlapping repeat indices between baseline and candidate",
            "regressed": True,
        }

    mean_delta, ci_lo, ci_hi = mh_stats.bootstrap_ci(
        deltas, n_boot=n_boot, rng_seed=rng_seed
    )

    # For higher_is_better (pass rate, cache reuse): regression means delta < -max_regression
    # and the upper bound of the CI is below 0 (or single-repeat/degenerate delta exceeds tolerance).
    # For lower_is_better (prefill ms, warm/cold ratio): regression means delta > max_regression
    # and the lower bound of the CI is above 0.
    if higher_is_better:
        regressed = (mean_delta < -max_regression) and (ci_hi <= 0.0)
    else:
        regressed = (mean_delta > max_regression) and (ci_lo >= 0.0)

    return {
        "metric": name,
        "status": "regressed" if regressed else "ok",
        "paired_repeats": keys,
        "baseline_mean": mh_stats.mean(base_by_rep[k] for k in keys),
        "candidate_mean": mh_stats.mean(cand_by_rep[k] for k in keys),
        "delta_mean": mean_delta,
        "delta_ci_lo": ci_lo,
        "delta_ci_hi": ci_hi,
        "max_regression": max_regression,
        "higher_is_better": higher_is_better,
        "regressed": regressed,
    }


def evaluate_gate(
    baseline,
    candidate,
    max_pass_drop=0.05,
    max_cache_drop=0.05,
    max_latency_increase_ms=50.0,
    max_ratio_increase=0.10,
    n_boot=5000,
):
    base_trials = baseline.get("trials", [])
    cand_trials = candidate.get("trials", [])

    checks = [
        _paired_check(
            "pass_rate",
            per_repeat_metric(base_trials, "passed"),
            per_repeat_metric(cand_trials, "passed"),
            higher_is_better=True,
            max_regression=max_pass_drop,
            n_boot=n_boot,
        ),
        _paired_check(
            "post_compaction_pass_rate",
            per_repeat_metric(base_trials, "passed", only_compacted=True),
            per_repeat_metric(cand_trials, "passed", only_compacted=True),
            higher_is_better=True,
            max_regression=max_pass_drop,
            n_boot=n_boot,
        ),
        _paired_check(
            "warm_cache_reuse_ratio",
            per_repeat_metric(base_trials, "warm_cache_reuse_ratio"),
            per_repeat_metric(cand_trials, "warm_cache_reuse_ratio"),
            higher_is_better=True,
            max_regression=max_cache_drop,
            n_boot=n_boot,
        ),
        _paired_check(
            "warm_prefill_ms",
            per_repeat_metric(base_trials, "warm_prefill_ms"),
            per_repeat_metric(cand_trials, "warm_prefill_ms"),
            higher_is_better=False,
            max_regression=max_latency_increase_ms,
            n_boot=n_boot,
        ),
        _paired_check(
            "warm_to_cold_prefill_ratio",
            per_repeat_metric(base_trials, "warm_to_cold_prefill_ratio"),
            per_repeat_metric(cand_trials, "warm_to_cold_prefill_ratio"),
            higher_is_better=False,
            max_regression=max_ratio_increase,
            n_boot=n_boot,
        ),
    ]

    failures = [c for c in checks if c["regressed"]]
    return {
        "passed": len(failures) == 0,
        "checks": checks,
        "failures": [c["metric"] for c in failures],
    }


def main(argv=None):
    ap = argparse.ArgumentParser(
        description="Regression gate comparing candidate vs baseline compaction benchmark JSON."
    )
    ap.add_argument("--baseline", required=True, help="Pinned baseline JSON report.")
    ap.add_argument("--candidate", required=True, help="Candidate JSON report.")
    ap.add_argument("--max-pass-drop", type=float, default=0.05)
    ap.add_argument("--max-cache-drop", type=float, default=0.05)
    ap.add_argument("--max-latency-increase-ms", type=float, default=50.0)
    ap.add_argument("--max-ratio-increase", type=float, default=0.10)
    ap.add_argument("--json-out", default="", help="Optional path to write gate verdict JSON.")
    args = ap.parse_args(argv)

    with open(args.baseline, encoding="utf-8") as f:
        baseline = json.load(f)
    with open(args.candidate, encoding="utf-8") as f:
        candidate = json.load(f)

    verdict = evaluate_gate(
        baseline=baseline,
        candidate=candidate,
        max_pass_drop=args.max_pass_drop,
        max_cache_drop=args.max_cache_drop,
        max_latency_increase_ms=args.max_latency_increase_ms,
        max_ratio_increase=args.max_ratio_increase,
    )

    for c in verdict["checks"]:
        if c["status"] == "skipped":
            print(f"[SKIP] {c['metric']}: {c['reason']}")
        elif "delta_mean" in c:
            tag = "FAIL" if c["regressed"] else "PASS"
            print(
                f"[{tag}] {c['metric']}: base={c['baseline_mean']:.4f} "
                f"cand={c['candidate_mean']:.4f} delta={c['delta_mean']:+.4f} "
                f"95%CI=[{c['delta_ci_lo']:+.4f}, {c['delta_ci_hi']:+.4f}]"
            )
        else:
            tag = "FAIL" if c["regressed"] else "PASS"
            print(f"[{tag}] {c['metric']}: {c.get('reason', '')}")

    if args.json_out:
        with open(args.json_out, "w", encoding="utf-8") as f:
            json.dump(verdict, f, indent=2, sort_keys=True)

    return 0 if verdict["passed"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
