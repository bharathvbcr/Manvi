"""Report Manvi external-suite results beside pinned reference baselines.

Stdlib-only. Computes per-repeat weighted bootstrap 95% CIs, wall time,
prompt/output token totals, and tool errors for Manvi's repeated runs on
Terminal-Bench 2.0 or SWE-bench Verified, and prints published reference
harness scores in a clearly separated unpaired section.

Refuses to compute paired deltas (`deltas_by_repeat`) against unpaired
literature baselines that lack per-repeat episode data.
"""
import argparse
import json
import os
import sys

BENCH_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
if BENCH_DIR not in sys.path:
    sys.path.insert(0, BENCH_DIR)

import compare as bench_compare  # noqa: E402
from external.protocol import canonical_suite  # noqa: E402
from mh.stats import (  # noqa: E402
    bootstrap_ci,
    ci_degeneracy,
    deltas_by_repeat,
    denominators_of,
    pass_counts_by_repeat,
    rates_of,
    usable_rows,
)

DEFAULT_REFERENCE_PATH = os.path.join(
    os.path.dirname(os.path.abspath(__file__)), "reference_scores.json"
)


class UnpairedReferenceError(ValueError):
    """Raised when a caller attempts paired delta math on an unpaired baseline."""


def load_reference_scores(suite, path=None):
    """Load pinned reference baselines for `suite` from JSON manifest."""
    canon = canonical_suite(suite)
    manifest_path = path or DEFAULT_REFERENCE_PATH
    with open(manifest_path, "r", encoding="utf-8") as fh:
        data = json.load(fh)
    suites = data.get("suites") if isinstance(data, dict) else None
    if not isinstance(suites, dict) or canon not in suites:
        raise ValueError(f"{manifest_path}: no reference block for suite {canon!r}")
    block = suites[canon]
    baselines = block.get("baselines")
    if not isinstance(baselines, list):
        raise ValueError(f"{manifest_path}: suite {canon!r} baselines must be a list")
    return {
        "suite": canon,
        "suite_version": block.get("suite_version"),
        "suite_url": block.get("suite_url"),
        "baselines": baselines,
    }


def _cell_telemetry(rows):
    """Aggregate wall time, prompt/output tokens, tool calls, and tool errors."""
    wall_s = sum(float(r.get("wall_s") or 0.0) for r in rows)
    prompt_tokens = sum(int(r.get("prompt_tokens") or 0) for r in rows)
    output_tokens = sum(int(r.get("output_tokens") or 0) for r in rows)
    tool_calls = sum(int(r.get("tool_calls") or 0) for r in rows)
    tool_errors = sum(int(r.get("tool_errors") or 0) for r in rows)
    n = len(rows)
    stops = {}
    for r in rows:
        sr = r.get("stop_reason", "?")
        stops[sr] = stops.get(sr, 0) + 1
    return {
        "wall_s_total": round(wall_s, 1),
        "wall_s_mean": round(wall_s / n, 1) if n else 0.0,
        "prompt_tokens_total": prompt_tokens,
        "output_tokens_total": output_tokens,
        "tool_calls_total": tool_calls,
        "tool_errors_total": tool_errors,
        "tool_error_rate": (tool_errors / tool_calls) if tool_calls else 0.0,
        "stop_reasons": stops,
    }


def compute_paired_delta(manvi_cell, reference_entry):
    """Compute paired Δ = manvi - reference ONLY when reference has per-repeat episodes.

    Refuses with `UnpairedReferenceError` whenever `reference_entry` is an
    unpaired literature baseline (missing per-repeat episode rows, or
    `has_per_repeat_episodes` is false, or suite/model mismatch).
    """
    if not isinstance(reference_entry, dict):
        raise UnpairedReferenceError("reference entry must be a dict")
    if not reference_entry.get("has_per_repeat_episodes") or not isinstance(
        reference_entry.get("rows"), list
    ):
        label = (
            f"{reference_entry.get('harness', '?')} "
            f"({reference_entry.get('model', '?')})"
        )
        raise UnpairedReferenceError(
            f"refusing paired delta against {label}: published literature score "
            f"has no per-repeat episode data (has_per_repeat_episodes=false)"
        )
    ref_proto = reference_entry.get("protocol") or {}
    manvi_proto = manvi_cell.get("protocol") or {}
    if ref_proto.get("suite") != manvi_proto.get("suite"):
        raise UnpairedReferenceError(
            f"refusing paired delta across suites: "
            f"{manvi_proto.get('suite')!r} vs {ref_proto.get('suite')!r}"
        )
    if reference_entry.get("model") != manvi_cell.get("model"):
        raise UnpairedReferenceError(
            f"refusing paired delta across different models: "
            f"{manvi_cell.get('model')!r} vs {reference_entry.get('model')!r}"
        )
    m_counts = pass_counts_by_repeat(manvi_cell["rows"])
    r_counts = pass_counts_by_repeat(reference_entry["rows"])
    m_rates = rates_of(m_counts)
    r_rates = rates_of(r_counts)
    by_rep = deltas_by_repeat(m_rates, r_rates)
    if not by_rep:
        raise UnpairedReferenceError(
            "refusing paired delta: no overlapping repeat indices between runs"
        )
    keys = sorted(by_rep)
    deltas = [by_rep[k] for k in keys]
    m_dens = denominators_of(m_counts)
    r_dens = denominators_of(r_counts)
    weights = [min(m_dens[k], r_dens[k]) for k in keys]
    ci = bootstrap_ci(deltas, weights=weights)
    return {
        "n_repeats": len(keys),
        "reps": keys,
        "delta": ci[0],
        "lo": ci[1],
        "hi": ci[2],
        "degenerate": ci_degeneracy(deltas),
    }


def load_suite_cells(suite, results_root=None, tags=(), filter_sub=None):
    """Load and assemble external-suite cells, refusing internal or mismatched suites."""
    canon = canonical_suite(suite)
    prev_results = bench_compare.RESULTS
    if results_root is not None:
        bench_compare.RESULTS = results_root
    try:
        runs = bench_compare.load(filter_sub=filter_sub, tags=tags)
    finally:
        bench_compare.RESULTS = prev_results

    selected = []
    rejected = []
    for r in runs:
        proto = r.get("protocol") or {}
        run_suite = proto.get("suite")
        if run_suite == canon:
            selected.append(r)
        elif tags:
            # Explicit --tag matched a directory from another suite (or internal mh).
            rejected.append(
                f"{r['dir']}: protocol.suite is {run_suite!r}, expected {canon!r}"
            )
    if rejected:
        raise bench_compare.CellMergeError(rejected)
    if not selected:
        return {}, {}
    return bench_compare.grouped(selected, allow_drift=False)


def build_suite_report(suite, results_root=None, tags=(), filter_sub=None, reference_path=None):
    """Build the structured external-suite comparison report."""
    canon = canonical_suite(suite)
    cells, prov = load_suite_cells(
        canon, results_root=results_root, tags=tags, filter_sub=filter_sub
    )
    refs = load_reference_scores(canon, path=reference_path)

    measured = {}
    for (model, cfg), cell in cells.items():
        key = f"{model}|{cfg}"
        rows = cell["rows"]
        counts = pass_counts_by_repeat(rows)
        rates = rates_of(counts)
        dens = denominators_of(counts)
        ci = bootstrap_ci(list(rates.values()), weights=[dens[r] for r in rates])
        why = ci_degeneracy(list(rates.values()))
        telem = _cell_telemetry(rows)
        proto = prov[key].get("protocol") or {}
        entry = {
            "model": model,
            "config": cfg,
            "n_episodes": len(rows),
            "n_usable": len(usable_rows(rows)),
            "n_repeats": len(rates),
            "rates": rates,
            "mean": ci[0],
            "lo": ci[1],
            "hi": ci[2],
            "telemetry": telem,
            "provenance": {
                "dirs": prov[key]["dirs"],
                "reps": prov[key]["reps"],
                "suite": proto.get("suite"),
                "dataset_revision": proto.get("dataset_revision"),
                "container_image_digest": proto.get("container_image_digest"),
                "manvi_commit": proto.get("manvi_commit"),
            },
        }
        if why:
            entry["degenerate"] = why
        measured[key] = entry

    return {
        "suite": canon,
        "measured_cells": measured,
        "paired_deltas": [],
        "paired_deltas_note": (
            "Published literature baselines lack per-repeat episode data and are "
            "never entered into paired delta calculations (deltas_by_repeat)."
        ),
        "reference_baselines": refs,
    }


def _fmt_pct_ci(mean, lo, hi):
    if mean != mean:
        return "n/a"
    return f"{100.0 * mean:5.1f}% [{100.0 * lo:5.1f}, {100.0 * hi:5.1f}]"


def format_report(report):
    """Render human-readable tables separating measured Manvi runs from literature baselines."""
    lines = []
    lines.append(f"# External Suite Comparison: {report['suite']}")
    lines.append("")
    lines.append("## Measured Manvi Runs (Bootstrap 95% CI, Per-Repeat)")
    lines.append("")
    cells = report.get("measured_cells") or {}
    if not cells:
        lines.append("  (no measured runs found for this suite)")
    else:
        header = (
            f"{'model':<30} {'config':<16} {'reps':>4}  {'pass [95% CI]':<22} "
            f"{'wall_s':>8} {'prompt_tok':>10} {'out_tok':>9} {'tool_err':>8}"
        )
        lines.append(header)
        lines.append("-" * len(header))
        for c in cells.values():
            t = c["telemetry"]
            ci_s = _fmt_pct_ci(c["mean"], c["lo"], c["hi"])
            warn = "  DEGENERATE" if c.get("degenerate") else ""
            lines.append(
                f"{c['model']:<30} {c['config']:<16} {c['n_repeats']:>4}  {ci_s:<22} "
                f"{t['wall_s_total']:>8.1f} {t['prompt_tokens_total']:>10,} "
                f"{t['output_tokens_total']:>9,} {t['tool_errors_total']:>8d}{warn}"
            )
            p = c["provenance"]
            lines.append(
                f"    revision={p.get('dataset_revision')}  "
                f"commit={str(p.get('manvi_commit') or '?')[:12]}  "
                f"digest={str(p.get('container_image_digest') or '?')[:20]}"
            )

    lines.append("")
    lines.append("## Published Reference Baselines (Unpaired Literature — Not Paired Deltas)")
    lines.append("")
    refs = report.get("reference_baselines") or {}
    baselines = refs.get("baselines") or []
    if not baselines:
        lines.append(f"  (no pinned reference baselines recorded for {report['suite']})")
    else:
        rheader = (
            f"{'harness':<16} {'model':<22} {'suite':<8} {'pass':>7} {'reps':>6}  source"
        )
        lines.append(rheader)
        lines.append("-" * (len(rheader) + 28))
        for b in baselines:
            reps_s = str(b["repeats"]) if b.get("repeats") is not None else "n/a"
            pct = f"{100.0 * float(b['pass_rate']):5.1f}%"
            src = f"{b.get('source_citation', '')} ({b.get('source_url', '')})"
            lines.append(
                f"{b['harness']:<16} {b['model']:<22} {str(b.get('suite_version') or ''):<8} "
                f"{pct:>7} {reps_s:>6}  {src}"
            )
    lines.append("")
    lines.append(
        "Note: Published baselines above come from external papers/leaderboards "
        "without per-repeat episode data and are NOT paired with Manvi runs."
    )
    return "\n".join(lines)


def main(argv=None):
    ap = argparse.ArgumentParser(
        description="Compare Manvi external-suite runs against separated reference baselines."
    )
    ap.add_argument("--suite", required=True, help="terminal-bench or swe-bench-verified")
    ap.add_argument("--tag", default="", help="comma-separated tags to pool")
    ap.add_argument("--filter", default=None, help="substring filter on results dir name")
    ap.add_argument("--results-dir", default=None, help="override results root (default: MH_RESULTS or bench/results)")
    ap.add_argument("--reference-scores", default=None, help="override reference_scores.json path")
    ap.add_argument("--pair-with", default=None,
                    help="explicitly request a paired delta against a reference harness (refused for unpaired literature)")
    ap.add_argument("--json-out", default="", help="write machine-readable JSON report")
    args = ap.parse_args(argv)

    tags = tuple(t.strip() for t in args.tag.split(",") if t.strip())
    try:
        report = build_suite_report(
            args.suite,
            results_root=args.results_dir,
            tags=tags,
            filter_sub=args.filter,
            reference_path=args.reference_scores,
        )
    except bench_compare.CellMergeError as exc:
        print("REFUSED: cell-assembly / suite isolation conflict:", file=sys.stderr)
        for prob in exc.problems:
            print(f"  - {prob}", file=sys.stderr)
        raise SystemExit(2)
    except (OSError, ValueError) as exc:
        print(f"ERROR: {exc}", file=sys.stderr)
        raise SystemExit(2)

    if args.pair_with:
        refs = (report.get("reference_baselines") or {}).get("baselines") or []
        match = next(
            (b for b in refs if b.get("harness", "").lower() == args.pair_with.strip().lower()),
            None,
        )
        if match is None:
            print(
                f"REFUSED: no reference baseline named {args.pair_with!r} for suite {report['suite']}",
                file=sys.stderr,
            )
            raise SystemExit(2)
        cells = list((report.get("measured_cells") or {}).values())
        if not cells:
            print("REFUSED: no measured Manvi cell to pair against", file=sys.stderr)
            raise SystemExit(2)
        try:
            compute_paired_delta(cells[0], match)
        except UnpairedReferenceError as exc:
            print(f"REFUSED: {exc}", file=sys.stderr)
            raise SystemExit(2)

    print(format_report(report))
    if args.json_out:
        bench_compare.write_report(report, args.json_out)
        print(f"\nwrote {args.json_out}")


if __name__ == "__main__":
    main()
