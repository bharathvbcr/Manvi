#!/usr/bin/env python3
"""Zero-spend offline replay benchmark for MANVI_EXP_CLAIM_VERIFY.

Compiles the Go `manvi/tools` test binary once and executes the pinned
trajectory corpus (`bench/claim_verify/trajectories.json`) across repeated
deterministic runs with `MANVI_EXP_CLAIM_VERIFY=0` (baseline) and
`MANVI_EXP_CLAIM_VERIFY=1` (treatment), with zero network calls or API spend.

Outputs paired precision, recall, F1, false-positive rate (FPR), per-category
recall, median/p95/IQR per-call latency (ms), and a stated baseline noise floor.
"""

from __future__ import annotations

import argparse
import json
import os
import statistics
import subprocess
import sys
import tempfile
from pathlib import Path


REPO_ROOT = Path(__file__).resolve().parents[2]
MANVI_GO_DIR = REPO_ROOT / "manvi"
DEFAULT_CORPUS = Path(__file__).resolve().parent / "transcript_corpus.json"


def percentile(sorted_vals: list[float], p: float) -> float:
    if not sorted_vals:
        return 0.0
    if len(sorted_vals) == 1:
        return sorted_vals[0]
    idx = (len(sorted_vals) - 1) * p
    lo = int(idx)
    hi = min(lo + 1, len(sorted_vals) - 1)
    frac = idx - lo
    return sorted_vals[lo] * (1.0 - frac) + sorted_vals[hi] * frac


def compute_classification_metrics(cases: list[dict]) -> dict:
    tp = fp = fn = tn = 0
    by_cat: dict[str, dict[str, int]] = {}
    for c in cases:
        is_halluc = c["label"] == "hallucinated"
        flagged = bool(c["flagged"])
        cat = c["category"]
        if is_halluc:
            bucket = by_cat.setdefault(cat, {"tp": 0, "fn": 0})
            if flagged:
                tp += 1
                bucket["tp"] += 1
            else:
                fn += 1
                bucket["fn"] += 1
        else:
            if flagged:
                fp += 1
            else:
                tn += 1

    precision = tp / (tp + fp) if (tp + fp) > 0 else 0.0
    recall = tp / (tp + fn) if (tp + fn) > 0 else 0.0
    f1 = (2 * precision * recall / (precision + recall)) if (precision + recall) > 0 else 0.0
    fpr = fp / (fp + tn) if (fp + tn) > 0 else 0.0

    cat_recall = {}
    for cat, counts in sorted(by_cat.items()):
        total = counts["tp"] + counts["fn"]
        cat_recall[cat] = {
            "detected": counts["tp"],
            "total": total,
            "recall": counts["tp"] / total if total > 0 else 0.0,
        }

    return {
        "tp": tp,
        "fp": fp,
        "fn": fn,
        "tn": tn,
        "precision": precision,
        "recall": recall,
        "f1": f1,
        "fpr": fpr,
        "per_category": cat_recall,
    }


def compile_replay_binary(out_bin: Path) -> None:
    env = os.environ.copy()
    env["CGO_ENABLED"] = "0"
    cmd = ["go", "test", "-c", "./tools", "-o", str(out_bin)]
    proc = subprocess.run(cmd, cwd=MANVI_GO_DIR, env=env, capture_output=True, text=True)
    if proc.returncode == 0:
        return
    if "updates to go.mod needed" in proc.stderr:
        # Compile against a temporary go.mod copy so the repository's pinned
        # `go 1.27.0` + `toolchain go1.27.5` split in manvi/go.mod stays untouched.
        tmp_mod = out_bin.parent / "go.mod"
        tmp_sum = out_bin.parent / "go.sum"
        tmp_mod.write_text((MANVI_GO_DIR / "go.mod").read_text(encoding="utf-8"), encoding="utf-8")
        tmp_sum.write_text((MANVI_GO_DIR / "go.sum").read_text(encoding="utf-8"), encoding="utf-8")
        cmd_mod = ["go", "test", "-mod=mod", f"-modfile={tmp_mod}", "-c", "./tools", "-o", str(out_bin)]
        proc2 = subprocess.run(cmd_mod, cwd=MANVI_GO_DIR, env=env, capture_output=True, text=True)
        if proc2.returncode == 0:
            return
        raise RuntimeError(f"failed to compile Go replay binary:\n{proc2.stdout}\n{proc2.stderr}")
    raise RuntimeError(f"failed to compile Go replay binary:\n{proc.stdout}\n{proc.stderr}")


def run_arm(bin_path: Path, corpus_path: Path, flag_value: str, repeats: int) -> dict:
    repeat_median_call_ms: list[float] = []
    all_call_ms: list[float] = []
    all_verify_ms: list[float] = []
    first_cases: list[dict] | None = None

    with tempfile.TemporaryDirectory(prefix="claim-verify-arm-") as tmp:
        report_path = Path(tmp) / "report.json"
        for _ in range(repeats):
            env = os.environ.copy()
            env["MANVI_EXP_CLAIM_VERIFY"] = flag_value
            env["CLAIM_VERIFY_CORPUS_PATH"] = str(corpus_path)
            env["CLAIM_VERIFY_REPORT_OUT"] = str(report_path)
            proc = subprocess.run(
                [str(bin_path), "-test.run=^TestClaimVerifyOfflineReplay$"],
                cwd=MANVI_GO_DIR,
                env=env,
                capture_output=True,
                text=True,
            )
            if proc.returncode != 0:
                raise RuntimeError(
                    f"replay failed (MANVI_EXP_CLAIM_VERIFY={flag_value}):\n{proc.stdout}\n{proc.stderr}"
                )
            data = json.loads(report_path.read_text(encoding="utf-8"))
            cases = data["cases"]
            if first_cases is None:
                first_cases = cases

            rep_calls = [ns / 1e6 for c in cases for ns in c.get("per_call_ns", [])]
            rep_verifies = [c.get("verify_duration_ns", 0) / 1e6 for c in cases]
            all_call_ms.extend(rep_calls)
            all_verify_ms.extend(rep_verifies)
            if rep_calls:
                repeat_median_call_ms.append(statistics.median(rep_calls))

    assert first_cases is not None
    sorted_calls = sorted(all_call_ms)
    sorted_rep_meds = sorted(repeat_median_call_ms)
    med_of_meds = statistics.median(sorted_rep_meds) if sorted_rep_meds else 0.0
    mad_ms = (
        statistics.median([abs(x - med_of_meds) for x in sorted_rep_meds])
        if sorted_rep_meds
        else 0.0
    )
    iqr_ms = percentile(sorted_rep_meds, 0.75) - percentile(sorted_rep_meds, 0.25)

    return {
        "flag_value": flag_value,
        "repeats": repeats,
        "trajectories": len(first_cases),
        "total_calls_measured": len(all_call_ms),
        "extracted_claims_total": sum(int(c.get("extracted_claims", 0)) for c in first_cases),
        "classification": compute_classification_metrics(first_cases),
        "latency_ms": {
            "median_per_call": statistics.median(sorted_calls) if sorted_calls else 0.0,
            "p95_per_call": percentile(sorted_calls, 0.95),
            "median_verify_claims": statistics.median(all_verify_ms) if all_verify_ms else 0.0,
            "repeat_median_iqr": iqr_ms,
            "repeat_median_mad": mad_ms,
        },
    }


def evaluate_study(corpus_path: Path, repeats: int) -> dict:
    with tempfile.TemporaryDirectory(prefix="claim-verify-bin-") as tmp:
        bin_path = Path(tmp) / "tools.test"
        compile_replay_binary(bin_path)
        baseline = run_arm(bin_path, corpus_path, "0", repeats)
        treatment = run_arm(bin_path, corpus_path, "1", repeats)

    overhead_ms = (
        treatment["latency_ms"]["median_per_call"]
        - baseline["latency_ms"]["median_per_call"]
    )
    noise_floor_ms = max(
        baseline["latency_ms"]["repeat_median_iqr"],
        baseline["latency_ms"]["repeat_median_mad"],
    )

    cls_on = treatment["classification"]
    meets_targets = (
        cls_on["recall"] >= 0.85
        and cls_on["fpr"] <= 0.05
        and overhead_ms < 20.0
    )
    refuted = (
        cls_on["recall"] < 0.70
        or cls_on["fpr"] > 0.10
        or overhead_ms > 50.0
    )

    return {
        "study_id": "claim-verification",
        "flag_name": "MANVI_EXP_CLAIM_VERIFY",
        "corpus": str(corpus_path.relative_to(REPO_ROOT))
        if corpus_path.is_relative_to(REPO_ROOT)
        else str(corpus_path),
        "repeats": repeats,
        "network_calls": 0,
        "paid_api_spend_usd": 0.0,
        "baseline": baseline,
        "treatment": treatment,
        "delta": {
            "precision_gain": treatment["classification"]["precision"]
            - baseline["classification"]["precision"],
            "recall_gain": treatment["classification"]["recall"]
            - baseline["classification"]["recall"],
            "fpr_delta": treatment["classification"]["fpr"]
            - baseline["classification"]["fpr"],
            "median_per_call_overhead_ms": overhead_ms,
            "noise_floor_ms": noise_floor_ms,
        },
        "meets_success_targets": meets_targets,
        "refuted": refuted,
    }


def print_summary(result: dict) -> None:
    b = result["baseline"]
    t = result["treatment"]
    d = result["delta"]
    print(f"Study: {result['study_id']} ({result['flag_name']})")
    print(f"Corpus: {result['corpus']} ({b['trajectories']} trajectories, {result['repeats']} repeats, 0 network calls)")
    print()
    print("| Arm | Precision | Recall | F1 | FPR | Median / call (ms) | p95 / call (ms) |")
    print("|---|---:|---:|---:|---:|---:|---:|")
    for label, arm in [("Baseline (0)", b), ("Treatment (1)", t)]:
        c = arm["classification"]
        lat = arm["latency_ms"]
        print(
            f"| {label} | {c['precision']:.4f} | {c['recall']:.4f} | {c['f1']:.4f} | "
            f"{c['fpr']:.4f} | {lat['median_per_call']:.4f} | {lat['p95_per_call']:.4f} |"
        )
    print()
    print("Per-category recall (Treatment):")
    for cat, stats in t["classification"]["per_category"].items():
        print(f"  - {cat}: {stats['detected']}/{stats['total']} ({stats['recall']:.1%})")
    print()
    print(f"Median per-call overhead: {d['median_per_call_overhead_ms']:.4f} ms (target < 20.0 ms)")
    print(f"Median verify/extract latency (Treatment): {t['latency_ms']['median_verify_claims']:.4f} ms ({t['extracted_claims_total']} claims extracted)")
    print(f"Baseline noise floor (max(IQR, MAD) of repeat medians): {d['noise_floor_ms']:.4f} ms")
    print(f"Meets success targets: {result['meets_success_targets']} | Refuted: {result['refuted']}")


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Run offline claim-verification study")
    parser.add_argument("--corpus", type=Path, default=DEFAULT_CORPUS, help="Path to trajectories.json")
    parser.add_argument("--repeats", type=int, default=15, help="Number of timed repeats per arm")
    parser.add_argument("--json-out", type=Path, default=None, help="Optional path to write JSON report")
    args = parser.parse_args(argv)

    result = evaluate_study(args.corpus.resolve(), args.repeats)
    print_summary(result)
    if args.json_out is not None:
        args.json_out.parent.mkdir(parents=True, exist_ok=True)
        args.json_out.write_text(json.dumps(result, indent=2) + "\n", encoding="utf-8")
    return 0


if __name__ == "__main__":
    sys.exit(main())
