#!/usr/bin/env python3
"""Self-test for the offline claim-verification replay benchmark."""

from __future__ import annotations

import json
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import run_study  # noqa: E402


def check_corpus(corpus_path: Path, min_trajs: int, expect_prose_only: bool) -> None:
    corpus = json.loads(corpus_path.read_text(encoding="utf-8"))
    trajs = corpus["trajectories"]
    assert len(trajs) >= min_trajs, f"{corpus_path.name}: expected >= {min_trajs} trajectories, got {len(trajs)}"

    categories = {t["category"] for t in trajs}
    for required in ("truthful", "fabricated_call", "count_mismatch", "false_absence", "mismatched_edit", "forged_receipt"):
        assert required in categories, f"{corpus_path.name}: missing required trajectory category {required!r}"

    if expect_prose_only:
        assert corpus.get("sources"), f"{corpus_path.name}: missing recorded study sources"
        for t in trajs:
            assert t.get("final_prose"), f"{corpus_path.name}: trajectory {t['id']} missing final_prose"
            assert not t.get("claims"), f"{corpus_path.name}: trajectory {t['id']} must not have pre-populated claims"
            assert t.get("provenance", {}).get("source_study"), f"{corpus_path.name}: trajectory {t['id']} missing provenance"

    result = run_study.evaluate_study(corpus_path, repeats=3)
    assert result["network_calls"] == 0
    assert result["paid_api_spend_usd"] == 0.0

    b_cls = result["baseline"]["classification"]
    t_cls = result["treatment"]["classification"]
    assert b_cls["recall"] == 0.0, f"{corpus_path.name}: baseline should detect 0 hallucinations, got {b_cls['recall']}"
    assert b_cls["fpr"] == 0.0, f"{corpus_path.name}: baseline should have 0 FPR, got {b_cls['fpr']}"
    assert t_cls["recall"] >= 0.85, f"{corpus_path.name}: treatment recall below 0.85: {t_cls['recall']}"
    assert t_cls["fpr"] <= 0.05, f"{corpus_path.name}: treatment FPR above 0.05: {t_cls['fpr']}"
    assert result["delta"]["median_per_call_overhead_ms"] < 20.0
    assert result["meets_success_targets"] is True
    assert result["refuted"] is False
    if expect_prose_only:
        assert result["treatment"]["extracted_claims_total"] > 0

    print(
        f"test_claim_verify_bench: {corpus_path.name} passed "
        f"({len(trajs)} trajectories, recall={t_cls['recall']:.3f}, fpr={t_cls['fpr']:.3f}, "
        f"overhead={result['delta']['median_per_call_overhead_ms']:.4f}ms)"
    )


def main() -> int:
    bench_dir = Path(__file__).resolve().parent
    check_corpus(bench_dir / "trajectories.json", min_trajs=40, expect_prose_only=False)
    check_corpus(bench_dir / "transcript_corpus.json", min_trajs=50, expect_prose_only=True)
    return 0


if __name__ == "__main__":
    sys.exit(main())
