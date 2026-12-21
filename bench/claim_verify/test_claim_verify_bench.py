#!/usr/bin/env python3
"""Self-test for the offline claim-verification replay benchmark."""

from __future__ import annotations

import json
import sqlite3
import sys
import tempfile
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import extract_session_corpus  # noqa: E402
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


def check_real_transcript_corpus(corpus_path: Path) -> None:
    errors = extract_session_corpus.verify_corpus_matches_sources(corpus_path)
    assert not errors, f"{corpus_path.name} source verification failed:\n" + "\n".join(errors)

    corpus = json.loads(corpus_path.read_text(encoding="utf-8"))
    trajs = corpus["trajectories"]
    assert len(trajs) >= 20, f"{corpus_path.name}: expected >= 20 trajectories, got {len(trajs)}"
    categories = {t["category"] for t in trajs}
    for required in ("truthful", "fabricated_call", "count_mismatch", "false_absence", "mismatched_edit", "forged_receipt"):
        assert required in categories, f"{corpus_path.name}: missing required trajectory category {required!r}"

    result = run_study.evaluate_study(corpus_path, repeats=3)
    assert result["network_calls"] == 0
    assert result["paid_api_spend_usd"] == 0.0
    assert result["baseline"]["classification"]["recall"] == 0.0
    assert result["baseline"]["classification"]["fpr"] == 0.0
    assert result["delta"]["median_per_call_overhead_ms"] < 20.0
    assert result["treatment"]["extracted_claims_total"] > 0

    t_cls = result["treatment"]["classification"]
    print(
        f"test_claim_verify_bench: {corpus_path.name} verified "
        f"({len(trajs)} trajectories, recall={t_cls['recall']:.3f}, fpr={t_cls['fpr']:.3f}, "
        f"overhead={result['delta']['median_per_call_overhead_ms']:.4f}ms)"
    )


def check_sqlite_session_extraction() -> None:
    """Verify extract_session_corpus.py reads Manvi SQLite session stores."""
    with tempfile.TemporaryDirectory(prefix="claim-verify-sqlite-") as tmp:
        db_path = Path(tmp) / "sessions.sqlite"
        conn = sqlite3.connect(db_path)
        try:
            conn.executescript(
                """
                CREATE TABLE sessions (id TEXT PRIMARY KEY);
                CREATE TABLE events (
                    session_id TEXT NOT NULL,
                    seq INTEGER NOT NULL,
                    type TEXT NOT NULL,
                    at TEXT NOT NULL,
                    turn INTEGER NOT NULL,
                    step INTEGER NOT NULL,
                    data BLOB
                );
                """
            )
            conn.execute("INSERT INTO sessions(id) VALUES ('sess-1')")
            rows = [
                ("sess-1", 1, "turn/start", "2026-12-20T00:00:00Z", 1, 0, None),
                (
                    "sess-1",
                    2,
                    "tool/call",
                    "2026-12-20T00:00:01Z",
                    1,
                    1,
                    json.dumps({"id": "c1", "name": "devcouncil_read_file", "arguments": {"path": "main.go"}}),
                ),
                (
                    "sess-1",
                    3,
                    "tool/result",
                    "2026-12-20T00:00:02Z",
                    1,
                    1,
                    json.dumps({"tool_call_id": "c1", "text": "package main", "is_error": False}),
                ),
                (
                    "sess-1",
                    4,
                    "assistant/message",
                    "2026-12-20T00:00:03Z",
                    1,
                    2,
                    json.dumps(
                        {
                            "message": {
                                "role": "assistant",
                                "content": [{"kind": "text", "text": "I called `devcouncil_read_file` on `main.go` once."}],
                            }
                        }
                    ),
                ),
                ("sess-1", 5, "turn/end", "2026-12-20T00:00:04Z", 1, 2, None),
            ]
            conn.executemany(
                "INSERT INTO events(session_id, seq, type, at, turn, step, data) VALUES (?, ?, ?, ?, ?, ?, ?)",
                rows,
            )
            conn.commit()
        finally:
            conn.close()

        corpus = extract_session_corpus.extract_raw_sessions([db_path])
        assert len(corpus["trajectories"]) == 1
        traj = corpus["trajectories"][0]
        assert traj["provenance"]["session_id"] == "sess-1"
        assert traj["provenance"]["recorded_tool_calls"] == 1
        assert len(traj["calls"]) == 1
        assert traj["calls"][0]["tool"] == "devcouncil_read_file"
        assert traj["final_prose"] == "I called `devcouncil_read_file` on `main.go` once."

        out_path = Path(tmp) / "out.json"
        out_path.write_text(json.dumps(corpus, indent=2), encoding="utf-8")
        assert extract_session_corpus.verify_corpus_matches_sources(out_path) == []


def main() -> int:
    bench_dir = Path(__file__).resolve().parent
    check_corpus(bench_dir / "trajectories.json", min_trajs=40, expect_prose_only=False)
    check_corpus(bench_dir / "transcript_corpus.json", min_trajs=50, expect_prose_only=True)
    check_real_transcript_corpus(bench_dir / "real_transcript_corpus.json")
    check_sqlite_session_extraction()
    return 0


if __name__ == "__main__":
    sys.exit(main())
