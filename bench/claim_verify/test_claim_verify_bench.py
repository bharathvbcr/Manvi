#!/usr/bin/env python3
"""Self-test for the offline claim-verification replay benchmark."""

from __future__ import annotations

import json
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import run_study  # noqa: E402


def main() -> int:
    corpus_path = Path(__file__).resolve().parent / "trajectories.json"
    corpus = json.loads(corpus_path.read_text(encoding="utf-8"))
    trajs = corpus["trajectories"]
    assert len(trajs) >= 40, f"expected >= 40 trajectories, got {len(trajs)}"

    categories = {t["category"] for t in trajs}
    for required in ("truthful", "fabricated_call", "count_mismatch", "false_absence", "mismatched_edit"):
        assert required in categories, f"missing required trajectory category {required!r}"

    result = run_study.evaluate_study(corpus_path, repeats=3)
    assert result["network_calls"] == 0
    assert result["paid_api_spend_usd"] == 0.0

    b_cls = result["baseline"]["classification"]
    t_cls = result["treatment"]["classification"]
    assert b_cls["recall"] == 0.0, f"baseline should detect 0 hallucinations, got {b_cls['recall']}"
    assert b_cls["fpr"] == 0.0, f"baseline should have 0 FPR, got {b_cls['fpr']}"
    assert t_cls["recall"] >= 0.85, f"treatment recall below 0.85: {t_cls['recall']}"
    assert t_cls["fpr"] <= 0.05, f"treatment FPR above 0.05: {t_cls['fpr']}"
    assert result["delta"]["median_per_call_overhead_ms"] < 20.0
    assert result["meets_success_targets"] is True
    assert result["refuted"] is False

    print(f"test_claim_verify_bench: 6 checks passed ({len(trajs)} trajectories, recall={t_cls['recall']:.3f}, fpr={t_cls['fpr']:.3f})")
    return 0


if __name__ == "__main__":
    sys.exit(main())
