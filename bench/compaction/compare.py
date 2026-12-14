#!/usr/bin/env python3
"""Compare local compaction benchmark reports across servers, models, and seeds.

Aligns metrics by (server_kind, model, seed) and explicitly flags missing server
cache or timing telemetry rather than printing zeros.
"""
import argparse
import json
import os
import sys

_HERE = os.path.dirname(os.path.abspath(__file__))
if _HERE not in sys.path:
    sys.path.insert(0, _HERE)

from metrics import summarize_report  # noqa: E402


def _fmt_cell(metric, pct=False, unit=""):
    if not metric or not metric.get("reported"):
        return "UNREPORTED"
    v = metric["mean"]
    lo = metric["ci_lo"]
    hi = metric["ci_hi"]
    if pct:
        return f"{v * 100:5.1f}% [{lo * 100:.1f},{hi * 100:.1f}]"
    return f"{v:6.1f}{unit} [{lo:.1f},{hi:.1f}]"


def load_report(path):
    with open(path, encoding="utf-8") as f:
        data = json.load(f)
    if "summary" not in data and "trials" in data:
        data["summary"] = summarize_report(data["trials"])
    return data


def build_comparison_rows(reports):
    rows = []
    for rep in reports:
        p = rep.get("protocol", {})
        s = rep.get("summary", {})
        rows.append({
            "server_kind": p.get("server_kind", "unknown"),
            "model": p.get("model", "unknown"),
            "seed": p.get("seed"),
            "repeat": p.get("repeat"),
            "context_window": p.get("context_window"),
            "manvi_commit": p.get("manvi_commit", "unknown"),
            "compactions": s.get("total_compactions", 0),
            "overflows": s.get("total_overflows", 0),
            "pass_rate": s.get("pass_rate"),
            "post_compaction_pass_rate": s.get("post_compaction_pass_rate"),
            "warm_cache_reuse_ratio": s.get("warm_cache_reuse_ratio"),
            "cold_prefill_ms": s.get("cold_prefill_ms"),
            "warm_prefill_ms": s.get("warm_prefill_ms"),
            "warm_to_cold_prefill_ratio": s.get("warm_to_cold_prefill_ratio"),
            "missing_telemetry": s.get("missing_telemetry", {}),
        })
    rows.sort(key=lambda r: (str(r["server_kind"]), str(r["model"]), r["seed"] or 0))
    return rows


def format_table(rows):
    header = (
        f"{'Server':<12} {'Model':<22} {'Seed':>4} {'Comp':>4} "
        f"{'Pass%':<20} {'WarmCache':<20} {'WarmMS':<19} {'Warm/Cold':<18}"
    )
    lines = [header, "-" * len(header)]
    for r in rows:
        lines.append(
            f"{str(r['server_kind']):<12} {str(r['model'])[:22]:<22} "
            f"{str(r['seed']):>4} {int(r['compactions']):>4} "
            f"{_fmt_cell(r['post_compaction_pass_rate'], pct=True):<20} "
            f"{_fmt_cell(r['warm_cache_reuse_ratio'], pct=True):<20} "
            f"{_fmt_cell(r['warm_prefill_ms'], unit='ms'):<19} "
            f"{_fmt_cell(r['warm_to_cold_prefill_ratio'], unit='x'):<18}"
        )
        mt = r.get("missing_telemetry") or {}
        if mt.get("cache_missing_trials") or mt.get("timing_missing_trials"):
            lines.append(
                f"  ^ missing telemetry: cache={mt.get('cache_missing_trials', 0)} trial(s), "
                f"timing={mt.get('timing_missing_trials', 0)} trial(s)"
            )
    return "\n".join(lines)


def main(argv=None):
    ap = argparse.ArgumentParser(
        description="Compare local compaction benchmark reports aligned by server, model, and seed."
    )
    ap.add_argument("reports", nargs="+", help="JSON report paths produced by run.py.")
    ap.add_argument("--json-out", default="", help="Optional path to write comparison JSON.")
    args = ap.parse_args(argv)

    loaded = [load_report(p) for p in args.reports]
    rows = build_comparison_rows(loaded)
    print(format_table(rows))
    if args.json_out:
        with open(args.json_out, "w", encoding="utf-8") as f:
            json.dump({"rows": rows}, f, indent=2, sort_keys=True)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
