"""Optional transcript-ergonomics report shared by bench/compare.py and
bench/batching/run_batching.py.

The report is either a precomputed JSON file or the output of the unified
ergonomics CLI (DevCouncil), run against a directory of raw transcripts. The
hook stays optional: with neither configured it returns None and callers keep
their existing output schema.
"""

import json
import math
import os
import random
import subprocess
import tempfile

from .stats import bootstrap_ci

# The CLI scores a directory of transcripts; ten minutes bounds a hung binary
# without cutting off a large but healthy run.
DEFAULT_TIMEOUT_S = 600.0
DEFAULT_BOOTSTRAP_SAMPLES = 10000
DEFAULT_BOOTSTRAP_ALPHA = 0.05
DEFAULT_BOOTSTRAP_SEED = 20261215

ERGONOMICS_METRICS = (
    "calls_to_first_useful_answer",
    "wrong_tool_rate",
    "grep_fallback_rate",
    "tool_output_tokens",
)


class ErgonomicsError(RuntimeError):
    """The ergonomics report could not be produced. Never an empty report."""


def _median(xs):
    if not xs:
        return 0.0
    s = sorted(xs)
    n = len(s)
    if n % 2 == 1:
        return float(s[n // 2])
    return 0.5 * (float(s[n // 2 - 1]) + float(s[n // 2]))


def _summarize_paired_delta(diffs, seed, n_boot=DEFAULT_BOOTSTRAP_SAMPLES, alpha=DEFAULT_BOOTSTRAP_ALPHA):
    if not diffs:
        return {
            "n": 0,
            "mean": 0.0,
            "median": 0.0,
            "ci95": [0.0, 0.0],
            "ci_level": round(1.0 - alpha, 6),
            "positive": 0,
            "negative": 0,
            "zero": 0,
            "crosses_zero": True,
            "excludes_zero": False,
            "direction": "inconclusive",
        }
    m, lo, hi = bootstrap_ci(diffs, n_boot=n_boot, alpha=alpha, rng_seed=seed)
    pos = sum(1 for d in diffs if d > 0)
    neg = sum(1 for d in diffs if d < 0)
    zero = len(diffs) - pos - neg
    crosses = bool(lo <= 0.0 and hi >= 0.0)
    if lo > 0.0:
        direction = "increase"
    elif hi < 0.0:
        direction = "decrease"
    else:
        direction = "inconclusive"
    return {
        "n": len(diffs),
        "mean": m,
        "median": _median(diffs),
        "ci95": [lo, hi],
        "ci_level": round(1.0 - alpha, 6),
        "positive": pos,
        "negative": neg,
        "zero": zero,
        "crosses_zero": crosses,
        "excludes_zero": not crosses,
        "direction": direction,
    }


def _summarize_unpaired_delta(base_vals, cand_vals, seed, n_boot=DEFAULT_BOOTSTRAP_SAMPLES, alpha=DEFAULT_BOOTSTRAP_ALPHA):
    n = min(len(base_vals), len(cand_vals))
    if n == 0:
        return {
            "n": 0,
            "mean": 0.0,
            "median": 0.0,
            "ci95": [0.0, 0.0],
            "ci_level": round(1.0 - alpha, 6),
            "positive": 0,
            "negative": 0,
            "zero": 0,
            "crosses_zero": True,
            "excludes_zero": False,
            "direction": "inconclusive",
        }
    m = (sum(cand_vals) / len(cand_vals)) - (sum(base_vals) / len(base_vals))
    if len(base_vals) == 1 and len(cand_vals) == 1:
        lo = hi = m
    else:
        rng = random.Random(seed)
        nb = len(base_vals)
        nc = len(cand_vals)
        boots = sorted(
            (sum(cand_vals[rng.randrange(nc)] for _ in range(nc)) / nc)
            - (sum(base_vals[rng.randrange(nb)] for _ in range(nb)) / nb)
            for _ in range(n_boot)
        )
        lo_idx = max(0, min(n_boot - 1, int((alpha / 2.0) * n_boot)))
        hi_idx = max(0, min(n_boot - 1, int((1.0 - alpha / 2.0) * n_boot)))
        lo, hi = boots[lo_idx], boots[hi_idx]
    crosses = bool(lo <= 0.0 and hi >= 0.0)
    if lo > 0.0:
        direction = "increase"
    elif hi < 0.0:
        direction = "decrease"
    else:
        direction = "inconclusive"
    return {
        "n": n,
        "mean": m,
        "median": _median(cand_vals) - _median(base_vals),
        "ci95": [lo, hi],
        "ci_level": round(1.0 - alpha, 6),
        "positive": 0,
        "negative": 0,
        "zero": 0,
        "crosses_zero": crosses,
        "excludes_zero": not crosses,
        "direction": direction,
    }


def _extract_finite_metric(run, metric, source):
    val = run.get(metric)
    if isinstance(val, bool) or not isinstance(val, (int, float)) or not math.isfinite(float(val)):
        raise ErgonomicsError(
            f"ergonomics run from {source} has non-numeric {metric!r}: {val!r}"
        )
    return float(val)


def _label_for_report(doc, fallback):
    arms = doc.get("arms")
    if isinstance(arms, dict) and len(arms) == 1:
        return next(iter(arms.keys()))
    return fallback


def compare_ergonomics_reports(
    baseline_doc,
    candidate_doc,
    baseline_label="baseline",
    candidate_label="candidate",
    n_boot=DEFAULT_BOOTSTRAP_SAMPLES,
    alpha=DEFAULT_BOOTSTRAP_ALPHA,
    seed=DEFAULT_BOOTSTRAP_SEED,
):
    """Build a canonical ergonomics.v1 ComparisonSummary from two scored reports.

    Uses pre-scored per-run metrics emitted by the external ergonomics CLI (never
    re-scores transcripts). Pairs runs on (task_id, rep) when keys overlap, or
    falls back to an unpaired bootstrap difference of means.
    """
    base_runs = baseline_doc.get("runs") if isinstance(baseline_doc, dict) else None
    cand_runs = candidate_doc.get("runs") if isinstance(candidate_doc, dict) else None
    if not isinstance(base_runs, list) or not base_runs:
        raise ErgonomicsError(
            f"baseline ergonomics report ({baseline_label}) has no per-run entries to compare"
        )
    if not isinstance(cand_runs, list) or not cand_runs:
        raise ErgonomicsError(
            f"candidate ergonomics report ({candidate_label}) has no per-run entries to compare"
        )

    base_map = {}
    for r in base_runs:
        if isinstance(r, dict) and r.get("task_id"):
            base_map[f"{r['task_id']}#{r.get('rep', 0)}"] = r
    cand_map = {}
    for r in cand_runs:
        if isinstance(r, dict) and r.get("task_id"):
            cand_map[f"{r['task_id']}#{r.get('rep', 0)}"] = r

    keys = sorted(k for k in base_map if k in cand_map)
    if keys:
        out = {
            "baseline_label": _label_for_report(baseline_doc, baseline_label),
            "candidate_label": _label_for_report(candidate_doc, candidate_label),
            "paired": True,
            "n_pairs": len(keys),
        }
        for idx, metric in enumerate(ERGONOMICS_METRICS, start=11):
            diffs = [
                _extract_finite_metric(cand_map[k], metric, candidate_label)
                - _extract_finite_metric(base_map[k], metric, baseline_label)
                for k in keys
            ]
            out[metric] = _summarize_paired_delta(
                diffs, seed=seed + idx, n_boot=n_boot, alpha=alpha
            )
        return out

    out = {
        "baseline_label": _label_for_report(baseline_doc, baseline_label),
        "candidate_label": _label_for_report(candidate_doc, candidate_label),
        "paired": False,
        "n_pairs": min(len(base_runs), len(cand_runs)),
    }
    for idx, metric in enumerate(ERGONOMICS_METRICS, start=21):
        b_vals = [_extract_finite_metric(r, metric, baseline_label) for r in base_runs if isinstance(r, dict)]
        c_vals = [_extract_finite_metric(r, metric, candidate_label) for r in cand_runs if isinstance(r, dict)]
        out[metric] = _summarize_unpaired_delta(
            b_vals, c_vals, seed=seed + idx, n_boot=n_boot, alpha=alpha
        )
    return out


def load_ergonomics_report(
    ergonomics_cli=None,
    ergonomics_dir=None,
    ergonomics_json=None,
    timeout_s=DEFAULT_TIMEOUT_S,
    ergonomics_baseline_dir=None,
    ergonomics_candidate_dir=None,
    ergonomics_baseline_arm=None,
    ergonomics_candidate_arm=None,
    ergonomics_baseline_json=None,
):
    """Return the ergonomics report dict, or None when the hook is not configured.

    Supports:
      - a precomputed report (--ergonomics-json),
      - a single transcript directory (--input, optionally paired with
        --baseline-arm and --candidate-arm, or compared against a committed
        baseline JSON via --ergonomics-baseline-json), or
      - a baseline/candidate directory pair (--baseline and --candidate).

    Raises ErgonomicsError when flags are incomplete or conflicting, or when the
    CLI times out, exits non-zero, or writes no JSON object.
    """
    has_base_json = bool(ergonomics_baseline_json)
    has_base_dir = bool(ergonomics_baseline_dir)
    has_cand_dir = bool(ergonomics_candidate_dir)
    has_base_arm = bool(ergonomics_baseline_arm)
    has_cand_arm = bool(ergonomics_candidate_arm)
    has_input_dir = bool(ergonomics_dir)

    if has_base_json and (has_base_dir or has_cand_dir or has_base_arm or has_cand_arm):
        raise ErgonomicsError(
            "cannot combine --ergonomics-baseline-json with directory or arm comparison flags"
        )

    report = None
    if ergonomics_json:
        try:
            with open(ergonomics_json, encoding="utf-8") as f:
                report = _require_report(json.load(f), ergonomics_json)
        except (OSError, ValueError) as e:
            raise ErgonomicsError(
                f"could not read --ergonomics-json {ergonomics_json}: {e}"
            ) from None
    elif ergonomics_cli:
        if has_base_dir != has_cand_dir:
            raise ErgonomicsError(
                "both --ergonomics-baseline-dir and --ergonomics-candidate-dir must be set together"
            )
        if has_base_arm != has_cand_arm:
            raise ErgonomicsError(
                "both --ergonomics-baseline-arm and --ergonomics-candidate-arm must be set together"
            )
        if has_base_dir and (has_input_dir or has_base_arm):
            raise ErgonomicsError(
                "cannot combine --ergonomics-baseline-dir/--ergonomics-candidate-dir "
                "with --ergonomics-dir or arm comparison flags"
            )
        if not has_base_dir and not has_input_dir:
            raise ErgonomicsError(
                "--ergonomics-dir or both --ergonomics-baseline-dir and --ergonomics-candidate-dir "
                "are required when --ergonomics-cli is set"
            )
        if timeout_s is None or timeout_s <= 0:
            raise ErgonomicsError(f"ergonomics CLI timeout must be positive, got {timeout_s!r}")
        fd, tmp_path = tempfile.mkstemp(prefix="ergonomics-", suffix=".json")
        os.close(fd)
        try:
            if has_base_dir:
                cmd = [
                    ergonomics_cli, "analyze",
                    "--baseline", ergonomics_baseline_dir,
                    "--candidate", ergonomics_candidate_dir,
                    "--format", "manvi",
                    "--json-out", tmp_path,
                ]
            else:
                cmd = [
                    ergonomics_cli, "analyze",
                    "--input", ergonomics_dir,
                    "--format", "manvi",
                    "--json-out", tmp_path,
                ]
                if has_base_arm:
                    cmd.extend([
                        "--baseline-arm", ergonomics_baseline_arm,
                        "--candidate-arm", ergonomics_candidate_arm,
                    ])
            try:
                p = subprocess.run(cmd, capture_output=True, text=True, timeout=timeout_s)
            except subprocess.TimeoutExpired:
                raise ErgonomicsError(f"ergonomics CLI timed out after {timeout_s:g}s") from None
            except OSError as e:
                raise ErgonomicsError(f"ergonomics CLI could not start: {e}") from None
            if p.returncode != 0:
                tail = (p.stderr or "").strip()[-300:]
                raise ErgonomicsError(f"ergonomics CLI exited {p.returncode}: {tail}")
            try:
                with open(tmp_path, encoding="utf-8") as f:
                    report = json.load(f)
            except (OSError, ValueError) as e:
                raise ErgonomicsError(f"ergonomics CLI wrote no readable JSON report: {e}") from None
            report = _require_report(report, ergonomics_cli)
        finally:
            if os.path.exists(tmp_path):
                os.remove(tmp_path)
    else:
        if has_base_json:
            raise ErgonomicsError(
                "--ergonomics-baseline-json requires --ergonomics-cli with --ergonomics-dir "
                "or --ergonomics-json"
            )
        return None

    if has_base_json and not (isinstance(report.get("comparison"), dict) and report["comparison"]):
        try:
            with open(ergonomics_baseline_json, encoding="utf-8") as f:
                baseline_doc = _require_report(json.load(f), ergonomics_baseline_json)
        except (OSError, ValueError) as e:
            raise ErgonomicsError(
                f"could not read --ergonomics-baseline-json {ergonomics_baseline_json}: {e}"
            ) from None
        report = dict(report)
        report["comparison"] = compare_ergonomics_reports(
            baseline_doc,
            report,
            baseline_label=os.path.basename(ergonomics_baseline_json),
            candidate_label="candidate",
        )
    return report


def _require_report(report, source):
    if not isinstance(report, dict) or not report:
        raise ErgonomicsError(f"ergonomics report from {source} is empty or not a JSON object")
    return report
