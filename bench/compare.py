"""Summarise and compare benchmark runs.

Reads results/*/summary.json. Prints a per-task matrix, then bootstrap 95%
CIs on pass rates and ablation deltas. The headline test is whether
Δ_weak > Δ_strong.
"""
import argparse
import json
import math
import os
import random
import sys
from collections import OrderedDict

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from mh.stats import (aligned_interaction, bootstrap_ci,
                      bootstrap_coverage, capability_arms_detail,
                      ci_degeneracy, deltas_by_repeat, denominators_of,
                      interaction, is_infra_failure, metric_means_by_repeat,
                      multiplicity_report, pass_counts_by_repeat, pearson_r,
                      rates_of, role_of, sensitivity_rows, sidak_alpha,
                      usable_rows)
from mh.pool import (V4_PROTOCOL_KEYS, arms_drift, contrast_conflicts,
                     contrast_drift, merge_conflicts, pooled_drift,
                     protocol_drift, ragged_reps, rep_denominators, reps_of,
                     seed_conflicts, seed_reuse, unseeded_cells)
from mh.runtime import is_starved_episode, is_unserved_episode
from mh.ergonomics import (ERGONOMICS_METRICS, ErgonomicsError,
                           load_ergonomics_report)  # noqa: F401  (re-exported for callers)
from mh.telemetry import aggregate_tool_call_telemetry, tool_call_rates

HERE = os.path.dirname(os.path.abspath(__file__))
# Overridable so tests can build a throwaway grid instead of writing
# into the real results tree.
RESULTS = os.environ.get("MH_RESULTS") or os.path.join(HERE, "results")
ABLATIONS = ("baseline", "no-envboot", "no-verifygate",
             "no-checklist", "no-loopbreak", "no-outcap", "no-groundfs",
             "no-nativetools")
CELL_METRIC_KEYS = ("prompt_tokens", "output_tokens", "wall_s", "tool_errors")
RELATIVE_METRIC_KEYS = ("prompt_tokens", "output_tokens", "wall_s")
ABSOLUTE_METRIC_KEYS = ("tool_errors",)


class CellMergeError(RuntimeError):
    """Raised when directories cannot be soundly assembled into cells."""

    def __init__(self, problems):
        self.problems = list(problems)
        super().__init__(f"{len(self.problems)} cell-assembly conflict(s)")


def row_type_problems(rows):
    """Rows whose `rep` or `passed` cannot be scored as written, as strings.

    `rep` must be an int (not a bool): a string "1" is a different repeat from
    the integer 1 in every set operation downstream, and pairs with nothing.
    `passed` must be present and a bool: the string "false" is truthy and used
    to be counted as a pass, and an absent verdict used to be counted as a
    fail. Refused here, at the boundary, so no estimator has to guess.
    """
    out = []
    for i, r in enumerate(rows or []):
        rep = r.get("rep")
        if "rep" not in r or not isinstance(rep, int) or isinstance(rep, bool):
            out.append(f"row {i} ({r.get('task')!r}): rep is "
                       f"{'missing' if 'rep' not in r else repr(rep)}, "
                       f"not an integer")
        if not isinstance(r.get("passed"), bool):
            out.append(f"row {i} ({r.get('task')!r}): passed is "
                       f"{'missing' if 'passed' not in r else repr(r['passed'])}, "
                       f"not a bool")
    return out


def _is_head_to_head_aggregate(s):
    """A pre-flat-layout manvibench multi-harness summary.json.

    Before manvibench wrote each harness to a flat sibling directory
    (`<out-dir>__<harness>`), a multi-harness run wrote an aggregate
    summary.json with `rows: []` and nested `<out-dir>/<harness>/` cells.
    The aggregate is not a cell: loading it published an empty arm and hid
    the harness cells one directory down.
    """
    return (isinstance(s, dict) and "active_harnesses" in s
            and isinstance(s.get("rows"), list) and not s["rows"])


def _read_summary(label, path, problems):
    """One summary.json, validated, or None with the problem recorded."""
    try:
        with open(path, encoding="utf-8") as f:
            s = json.load(f)
    except (OSError, ValueError) as e:
        problems.append(f"{label}: summary.json is unreadable ({e})")
        return None
    if not isinstance(s, dict):
        problems.append(f"{label}: summary.json is a {type(s).__name__}, "
                        f"not an object")
        return None
    missing = [k for k in ("model", "config", "rows") if k not in s]
    if missing:
        problems.append(f"{label}: summary.json has no {', '.join(missing)}")
        return None
    if not isinstance(s["config"], dict):
        problems.append(f"{label}: config is a {type(s['config']).__name__}, "
                        f"not an object")
        return None
    if not isinstance(s["rows"], list):
        problems.append(f"{label}: rows is a {type(s['rows']).__name__}, "
                        f"not a list")
        return None
    bad = [i for i, r in enumerate(s["rows"]) if not isinstance(r, dict)]
    if bad:
        problems.append(f"{label}: {len(bad)} row(s) are not objects "
                        f"(first at index {bad[0]})")
        return None
    malformed = row_type_problems(s["rows"])
    if malformed:
        problems.append(f"{label}: {len(malformed)} row(s) with a malformed "
                        f"field; first: {malformed[0]}")
        return None
    s["dir"] = label
    return s


def load(filter_sub=None, tags=(), exclude=()):
    """Summaries to report on. `tags` selects; naming several pools them.

    Each cell is a directory directly under RESULTS. manvibench's
    multi-harness runs write one flat sibling directory per harness
    (`<model>__<config>__<harness>__<tag>`), which this reads like any other
    cell; the head-to-head directory itself holds head_to_head.json and no
    summary.json. A run written before that layout is read through its nested
    harness cells instead of its `rows: []` aggregate.
    """
    tags = tuple(t for t in (tags or ()) if t)
    runs, problems = [], []
    if not os.path.isdir(RESULTS):
        return runs
    for d in sorted(os.listdir(RESULTS)):
        p = os.path.join(RESULTS, d, "summary.json")
        if not os.path.isfile(p):
            continue
        if filter_sub and filter_sub not in d:
            continue
        if any(x and x in d for x in exclude):
            continue
        if tags and not any(d.endswith("__" + t) for t in tags):
            continue
        s = _read_summary(d, p, problems)
        if s is None:
            continue
        if _is_head_to_head_aggregate(s):
            for h in sorted(os.listdir(os.path.join(RESULTS, d))):
                hp = os.path.join(RESULTS, d, h, "summary.json")
                if os.path.isfile(hp):
                    hs = _read_summary(f"{d}/{h}", hp, problems)
                    if hs is not None:
                        runs.append(hs)
            continue
        runs.append(s)
    if problems:
        raise CellMergeError(problems)
    return runs


def short(run):
    m = run["model"].split("/")[-1]
    m = m.replace("-GGUF:Q8_0", "-Q8").replace(":27b-mlx", "-27B")
    m = m.replace(":27b", "-27B").replace(":e4b", "-E4B")
    return f"{m} [{run['config']['name']}]"


def _fmt_ci(trip, as_pct=True):
    m, lo, hi = trip
    if m != m:  # nan
        return "n/a"
    if as_pct:
        return f"{100 * m:5.1f}%  [{100 * lo:5.1f}, {100 * hi:5.1f}]"
    return f"{m:+.3f}  [{lo:+.3f}, {hi:+.3f}]"


def grouped(runs, allow_drift=False, reference_config="full"):
    """(model, config_name) -> merged rows, refusing an unsound merge.

    Two directories only pool into one cell when they agree on config flags
    and protocol, hold disjoint repeat indices, and score the same tasks.
    Anything else raises: a silent merge across protocols is the failure this
    whole path exists to prevent.
    """
    sources = OrderedDict()
    for r in runs:
        key = (r["model"], r["config"]["name"])
        sources.setdefault(key, []).append(
            {"dir": r["dir"], "protocol": r.get("protocol"),
             "config": r["config"], "rows": r["rows"], "summary": r})

    problems, out, prov = [], OrderedDict(), OrderedDict()
    for (model, cfg), srcs in sources.items():
        for c in merge_conflicts(srcs, allow_drift=allow_drift):
            problems.append(f"{model} [{cfg}]: {c}")
        rows = [row for s in srcs for row in s["rows"]]
        out[(model, cfg)] = {"model": model, "config": srcs[0]["config"],
                             "dir": srcs[0]["dir"], "rows": rows,
                             "summary": srcs[-1]["summary"]}
        prov[f"{model}|{cfg}"] = {
            "dirs": [s["dir"] for s in srcs],
            "pooled": len(srcs) > 1,
            "reps": reps_of(rows),
            "rep_denominators": rep_denominators(rows),
            "ragged_reps": ragged_reps(rows),
            "protocol": srcs[0].get("protocol"),
            "protocol_drift": pooled_drift(srcs),
            "protocol_drift_allowed": bool(allow_drift) and bool(pooled_drift(srcs)),
        }

    rows_by_cell = {k: v["rows"] for k, v in out.items()}
    for c in seed_conflicts(rows_by_cell):
        problems.append(f"seed/rep mismatch -- deltas pair by rep: {c}")
    for c in seed_reuse(rows_by_cell):
        problems.append(f"duplicated sample: {c}")
    for c in contrast_conflicts(rows_by_cell, reference_config=reference_config):
        problems.append(f"unpairable contrast: {c}")

    if problems:
        raise CellMergeError(problems)
    return out, prov


def json_safe(obj, path="report"):
    """(document, paths) with every non-finite float replaced by null.

    `json.dumps` writes bare `NaN` and `Infinity` for those, which is not JSON:
    strict parsers reject the file and permissive ones hand a downstream reader
    a float that quietly poisons any arithmetic it enters. A number we do not
    have has to read as absent, and the paths are returned so the absence gets
    named rather than silently substituted.
    """
    if isinstance(obj, float):
        return (obj, []) if math.isfinite(obj) else (None, [path])
    if isinstance(obj, dict):
        out, bad = {}, []
        for k, v in obj.items():
            clean, paths = json_safe(v, f"{path}.{k}")
            out[k] = clean
            bad.extend(paths)
        return out, bad
    if isinstance(obj, (list, tuple)):
        out, bad = [], []
        for i, v in enumerate(obj):
            clean, paths = json_safe(v, f"{path}[{i}]")
            out.append(clean)
            bad.extend(paths)
        return out, bad
    return obj, []


def write_report(report, path):
    """Write the stats JSON, refusing to emit anything that is not JSON."""
    doc, nonfinite = json_safe(report)
    if nonfinite:
        doc["nonfinite"] = sorted(nonfinite)
        print(f"\n## WARNING: {len(nonfinite)} non-finite value(s) written as "
              f"null (listed under `nonfinite` in the report)\n")
        for p in sorted(nonfinite)[:20]:
            print(f"  {p}")
    with open(path, "w", encoding="utf-8") as f:
        # allow_nan=False so a value that escaped json_safe fails here rather
        # than shipping a file that is not JSON.
        json.dump(doc, f, indent=2, default=str, allow_nan=False)
    return doc


def _modal(values, default=None):
    """Most common value; ties break to the larger, so a short cell is the
    outlier rather than the standard."""
    counts = {}
    for v in values:
        counts[v] = counts.get(v, 0) + 1
    if not counts:
        return default
    return max(counts, key=lambda v: (counts[v], v))


def _median(values):
    xs = sorted(values)
    if not xs:
        return float("nan")
    mid = len(xs) // 2
    return xs[mid] if len(xs) % 2 else (xs[mid - 1] + xs[mid]) / 2.0


def interval_reliability(report, shape, trials=5000, n_boot=10000,
                         skip_reason=None, ladder_shapes=None):
    """Coverage and multiplicity blocks for the ladder this report just built.

    Both answer questions the tables cannot: a "95%" interval built from five
    points does not cover 95% of the time, and sixteen of them exclude zero
    somewhere far more often than 5% of the time. Neither number appeared
    anywhere in the code or the writeup, so "the only interval excluding zero"
    read as a finding.

    Coverage depends on the interval's shape. `ladder_shapes` maps each ladder
    interval to its (n_repeats, n_tasks); when they do not all agree, each
    distinct shape is audited on its own and the family-wise rate is
    1 - Π coverage_i over the intervals. One modal coverage applied to a
    ladder of 5- and 20-repeat intervals stated the family-wise rate of a
    ladder nobody ran. A single-shape ladder keeps the scalar block exactly.
    """
    ladder = report.get("deltas", {})
    n_excl = sum(1 for v in ladder.values()
                 if (v["lo"] > 0) or (v["hi"] < 0))
    distinct = sorted(set((ladder_shapes or {}).values()))
    if skip_reason:
        # A check that could not run must never read as one that ran and
        # passed, so the block is present and says so.
        coverage = {"skipped": True, "reason": skip_reason,
                    "nominal": 0.95, "measured": None}
        if len(distinct) > 1:
            coverage["shapes"] = [list(s) for s in distinct]
        measured = None
    elif len(distinct) > 1:
        provenance = ("p_source", "cell_mean_range")
        by_shape, per_shape = [], {}
        for n_rep, n_tasks in distinct:
            c = bootstrap_coverage(n_repeats=n_rep, n_tasks=n_tasks,
                                   p=shape["p"], trials=trials, n_boot=n_boot)
            c["n_intervals"] = sum(1 for s in ladder_shapes.values()
                                   if s == (n_rep, n_tasks))
            c["intervals"] = sorted(k for k, s in ladder_shapes.items()
                                    if s == (n_rep, n_tasks))
            per_shape[(n_rep, n_tasks)] = c["measured"]
            by_shape.append(c)
        coverage = {"nominal": 0.95, "measured": None, "mixed_shapes": True,
                    "by_shape": by_shape, "p": shape["p"], "trials": trials,
                    "n_boot": n_boot,
                    "note": ("The ladder mixes interval shapes, so there is no "
                             "single per-interval coverage. Each (n_repeats, "
                             "n_tasks) shape is audited against the same p; "
                             "the family-wise rate multiplies each interval's "
                             "own coverage.")}
        coverage.update({k: shape[k] for k in provenance if k in shape})
        return coverage, multiplicity_report(
            len(ladder), n_excl,
            interval_coverages=[per_shape[ladder_shapes[k]] for k in ladder])
    else:
        # `p_source` and `cell_mean_range` describe where the audited shape
        # came from; they travel with the number but are not settings.
        provenance = ("p_source", "cell_mean_range")
        coverage = bootstrap_coverage(
            trials=trials, n_boot=n_boot,
            **{k: v for k, v in shape.items() if k not in provenance})
        coverage.update({k: shape[k] for k in provenance if k in shape})
        measured = coverage["measured"]
    return coverage, multiplicity_report(len(ladder), n_excl,
                                         measured_coverage=measured)


# The confirmatory tests, and only these. Everything else on the ladder is H3
# and is exploratory by declaration, reported at 95% with the family-wise
# number beside it.
#
# The family is every (hypothesis, model) pair below that the grid holds, so
# H1 AND H2 are each tested once per model: with the registered two-model
# pair that is k=4 and 98.7% intervals, which is what stats-v2.json and the
# paper report. Preregistration §5 registered k=3 (H1 on both models, H2 as
# ONE test) at 98.3%. k=4 is the more conservative family and no verdict in
# stats-v2.json depends on the difference, but it is a departure from the
# registration and belongs in DEVIATIONS; test_stats.py pins k=4 so the family
# cannot change size silently in either direction.
CONFIRMATORY = (("H1", "baseline", "full harness beats all-off baseline"),
                ("H2", "no-outcap", "the output cap does not hurt"))


def _decide(deltas, lo, hi):
    """(supported, degenerate_reason) for one confirmatory interval.

    Preregistration §4: supported iff the interval excludes zero in the stated
    direction, which is lo > 0 -- not lo >= 0, which declared a [0, 0] interval
    "supported". And an interval with no width is not an interval: twenty
    identical per-repeat deltas resample to a point, which `ci_degeneracy`
    flags as carrying no information, so it cannot support a claim either way.
    `hi` is accepted so the rule reads against the whole interval.
    """
    why = ci_degeneracy(deltas)
    return (bool(lo > 0 and hi >= lo and why is None), why)


def _confirmatory(delta_by_rep, pair_weights):
    """The confirmatory family as {key: entry}, plus (k, alpha, level).

    Pure: the primary analysis and the §7 sensitivity pass both run it, so the
    two decisions are taken by one rule at one family size.
    """
    models = sorted({m for (m, _abl) in delta_by_rep})
    tests = [(h, abl, why, m) for (h, abl, why) in CONFIRMATORY
             for m in models if (m, abl) in delta_by_rep]
    if not tests:
        return {}, (0, None, None)
    k = len(tests)
    alpha = sidak_alpha(k, 0.05)
    level = 100.0 * (1.0 - alpha)
    out = {}
    for h, abl, why, model in tests:
        by_rep = delta_by_rep[(model, abl)]
        keys = sorted(by_rep)
        deltas = [by_rep[x] for x in keys]
        w = pair_weights(model, abl, keys)
        m_, lo, hi = bootstrap_ci(deltas, alpha=alpha, weights=w)
        m95, lo95, hi95 = bootstrap_ci(deltas, weights=w)
        supported, degenerate = _decide(deltas, lo, hi)
        # A claim that clears 95% but not the corrected level is the case this
        # block exists for, so it is named rather than merely not-supported.
        marginal = (lo95 > 0 or hi95 < 0) and not (lo > 0 or hi < 0)
        entry = {
            "hypothesis": h, "claim": why, "model": model, "ablation": abl,
            "n": len(deltas), "delta": m_, "lo": lo, "hi": hi,
            "level": level, "sidak_alpha": alpha, "n_tests": k,
            "ci95": [lo95, hi95], "supported": supported,
            "clears_95_only": bool(marginal),
        }
        if degenerate:
            # Only present when it bites, so a published entry without it is
            # unchanged.
            entry["degenerate"] = degenerate
        out[f"{h}|{model}|{abl}"] = entry
    return out, (k, alpha, level)


def _print_confirmatory(out, k, alpha, level, title):
    print(f"\n## {title}  ({k} test(s), Šidák α={alpha:.4f}, i.e. "
          f"{level:.1f}% intervals)\n")
    print(f"{'':<4} {'model':<30} {'contrast':<14} {'Δ':>7}  "
          f"{level:.1f}% CI{'':<8} verdict")
    print("-" * 104)
    for v in out.values():
        # An interval wholly below zero is §10's falsification case, not a
        # null, and must not print as "not detected".
        verdict = ("supported" if v["supported"] else
                   "NOT supported (zero-width interval: " + v["degenerate"] + ")"
                   if v.get("degenerate") else
                   "REVERSED (interval below zero: falsified, §10)"
                   if v["hi"] < 0 else
                   "NOT supported (clears 95% but not the corrected level)"
                   if v["clears_95_only"] else "not detected at this n")
        print(f"{v['hypothesis']:<4} {v['model']:<30} full−{v['ablation']:<9} "
              f"{v['delta']:+7.3f}  [{v['lo']:+.3f}, {v['hi']:+.3f}]      "
              f"{verdict}")


def _confirmatory_block(report, delta_by_rep, pair_weights, cell_denoms):
    """Preregistered claims at their Šidák-corrected level, not at 95%.

    The ladder above prints 95% intervals for everything, which is correct for
    the exploratory family and wrong for a confirmatory claim: §5 of the
    registration splits alpha across the confirmatory tests, so H1 and H2 are
    decided on Šidák-corrected intervals (98.7% for the four-test family this
    file builds on the registered pair; see CONFIRMATORY) and NOT on the 95%
    ones printed above. Nothing in this file used to say so, and a reader with
    the 95% table in front of them had no way to know which rows were the
    registered claims or that those rows are decided at a different width.
    That is how a marginal delta gets quoted as confirmed.

    The corrected interval is computed here rather than left as an exercise --
    a claim whose decision rule is documented but never evaluated is not a
    decision rule.
    """
    out, (k, alpha, level) = _confirmatory(delta_by_rep, pair_weights)
    if not out:
        return
    _print_confirmatory(out, k, alpha, level, "Preregistered confirmatory tests")
    report["confirmatory"] = out
    print("  H3 (every other ablation) is exploratory: read it at 95% above, "
          "with the family-wise number in the reliability block.")


def _finish(report, degenerate, cell_denoms, coverage_trials,
            coverage_skip_reason, unserved_cells=None, ladder_shapes=None):
    """Sections every report carries, however far the interaction got.

    Split out so the "not enough models to rank arms" exit cannot skip
    the degeneracy, coverage and multiplicity blocks: a report missing
    them reads as a report whose intervals were fine.
    """
    unserved_cells = unserved_cells or {}
    report["unserved_cells"] = dict(unserved_cells)
    if unserved_cells:
        total = sum(unserved_cells.values())
        print("\n## REFUSING TO CERTIFY: episodes the provider never served\n")
        print(f"  {total} episode(s) across {len(unserved_cells)} cell(s) ended "
              f"in an account refusal (HTTP 401/402/403). They are NOT excluded "
              f"from any denominator -- the registered exclusion rule is "
              f"timeouts only -- so every rate and delta above counts them as "
              f"model failures.")
        for k, n in sorted(unserved_cells.items()):
            print(f"      {k}: {n}")
        print("  These are not measurements. Re-run the affected cells (they "
              "are first-turn failures, so no --force is needed) before "
              "reporting anything here.")
    report["degenerate_intervals"] = degenerate
    if degenerate:
        print("\n## WARNING: intervals that carry no width, and why\n")
        for k, why in sorted(degenerate.items()):
            print(f"  {k}\n      {why}")

    paired_rows = [(k, v) for k, v in report["interaction_paired"].items()
                   if not k.startswith("_")]
    if paired_rows:
        print("\n## Interaction, seed-paired  (the scheme the protocol "
              "describes)\n")
        print(f"{'ablation':<16} {'n':>2} {'Δw−Δs':>8}  95% CI"
              f"              {'r':>6}  width vs unpaired")
        print("-" * 78)
        for abl, v in paired_rows:
            ratio = v["width_ratio_unpaired_over_paired"]
            ratio_s = f"{ratio:5.2f}x" if ratio == ratio else "  n/a"
            r_s = (f"{v['pair_correlation']:+6.3f}"
                   if v["pair_correlation"] == v["pair_correlation"] else "   n/a")
            print(f"{abl:<16} {v['n']:>2} "
                  f"{v['delta_weak_minus_strong']:+8.3f}  "
                  f"[{v['lo']:+.3f}, {v['hi']:+.3f}]  {r_s}  {ratio_s}")
        print("\nThe paper cites the UNPAIRED block. These two intervals come "
              "from\ndifferent procedures; publishing one alongside a power "
              "analysis computed\nunder the other is the contradiction this "
              "section exists to expose.")

    # The audited shape is read off this grid rather than written down, so it
    # cannot drift away from the data the way a literal in a caption does.
    # p is the weaker arm's full-harness mean when the arms were ranked -- the
    # cell the paper's power discussion is about -- and the median cell mean
    # otherwise. Coverage depends on p, so the audited value and the range it
    # sits in are both reported.
    cell_means = sorted(c["mean"] for c in report["cells"].values()
                        if c["mean"] == c["mean"])
    arms = report.get("interaction_paired", {}).get("_arms") or {}
    p = arms.get("weaker_full_mean")
    p_source = "weaker arm's full-harness mean"
    if p is None or p != p:
        p, p_source = _median(cell_means), "median cell mean"
    # The shape the ladder's intervals actually have. With one shape across
    # the ladder it is that shape; with none (no paired contrast) it falls
    # back to the cells' modal shape, as it always did; with several, each is
    # audited separately (interval_reliability).
    distinct = sorted(set((ladder_shapes or {}).values()))
    if len(distinct) == 1:
        n_rep, n_tasks = distinct[0]
    else:
        n_rep = _modal([c["n_repeats"] for c in report["cells"].values()], 5) or 5
        n_tasks = _modal([n for d in cell_denoms.values()
                          for n in d.values()], 8) or 8
    shape = {"n_repeats": n_rep, "n_tasks": n_tasks,
             "p": p, "p_source": p_source,
             "cell_mean_range": [cell_means[0], cell_means[-1]]
                                if cell_means else []}
    skip = coverage_skip_reason
    if skip is None and not (math.isfinite(shape["p"]) and 0.0 < shape["p"] < 1.0):
        # No measurable cell means: there is no truth to check coverage
        # against. Say that, rather than auditing against a meaningless p and
        # reporting the resulting number as a coverage measurement.
        skip = (f"no usable cell mean to audit against (p={shape['p']!r} from "
                f"the {shape['p_source']})")
    coverage, multiplicity = interval_reliability(
        report, shape, trials=coverage_trials, skip_reason=skip,
        ladder_shapes=ladder_shapes)
    report["coverage"] = coverage
    report["multiplicity"] = multiplicity

    print("\n## Interval reliability\n")
    if coverage.get("skipped"):
        print(f"  coverage audit SKIPPED: {coverage['reason']}")
        print("  the reported intervals are 95% by construction, unmeasured")
    elif coverage.get("mixed_shapes"):
        rng_ = coverage.get("cell_mean_range") or [float("nan")] * 2
        print(f"  the ladder mixes interval shapes; each audited at "
              f"p={coverage['p']:.3f} ({coverage['p_source']}; cells span "
              f"{rng_[0]:.3f}-{rng_[-1]:.3f})")
        for c in coverage["by_shape"]:
            print(f"  {c['n_intervals']:>3} interval(s) at {c['n_repeats']} "
                  f"repeats x {c['n_tasks']} tasks: measured coverage "
                  f"{100 * c['measured']:5.1f}%  (+/- "
                  f"{100 * c['mc_stderr']:.1f}; nominal 95.0%)")
    else:
        rng_ = coverage.get("cell_mean_range") or [float("nan")] * 2
        print(f"  cell shape audited: {coverage['n_repeats']} repeats x "
              f"{coverage['n_tasks']} Bernoulli tasks, p={coverage['p']:.3f} "
              f"({coverage['p_source']}; cells span "
              f"{rng_[0]:.3f}-{rng_[-1]:.3f})")
        print(f"  nominal coverage   {100 * coverage['nominal']:5.1f}%")
        print(f"  measured coverage  {100 * coverage['measured']:5.1f}%  "
              f"(+/- {100 * coverage['mc_stderr']:.1f} over "
              f"{coverage['trials']} Monte-Carlo trials)")
        print(f"  zero-width intervals in {100 * coverage['zero_width_fraction']:.1f}% "
              f"of trials")
    n_int = multiplicity["n_intervals"]
    print(f"  {n_int} ladder intervals, {multiplicity['n_excluding_zero']} "
          f"excluding zero")
    print(f"  P(>=1 excludes zero | global null) = "
          f"{100 * multiplicity['fwer_at_nominal_coverage']:.0f}% at nominal "
          f"coverage", end="")
    if "fwer_at_measured_coverage" in multiplicity:
        print(f", {100 * multiplicity['fwer_at_measured_coverage']:.0f}% at "
              f"measured coverage")
    else:
        print()
    print(f"  no correction is applied; Sidak alpha for a 5% family-wise rate "
          f"would be {multiplicity['sidak_alpha_for_fwer']:.4f}")

    print()
    print("A CI that includes 0 is not a failed experiment; n=5 with ~15 tasks")
    print("is a small sample. 'We could not detect it at this n' is the claim.")
    return report


def _cell_estimate(rows, sensitivity=False):
    """(rates, denominators, (mean, lo, hi)) for one cell's rows.

    The one place a cell's rate and interval are computed, for the primary
    analysis and the §7 sensitivity pass alike. Weighting by each repeat's
    scored-episode count is what stops a one-task repeat from counting as much
    as an eight-task one; with equal denominators the weighted estimator is
    the unweighted one.
    """
    counts = pass_counts_by_repeat(sensitivity_rows(rows) if sensitivity
                                   else rows)
    rates = rates_of(counts)
    dens = denominators_of(counts)
    ci = bootstrap_ci(list(rates.values()), weights=[dens[r] for r in rates])
    return rates, dens, ci


def _cell_metric_estimates(rows):
    """Per-repeat means and weighted 95% bootstrap CIs for non-pass metrics.

    Each metric in CELL_METRIC_KEYS is summarised per usable episode within
    each repeat and weighted by that repeat's usable episode count, matching
    `_cell_estimate`. Missing or invalid values are stored as None (not NaN or
    fabricated zeros) so legacy reports stay clean while enabled metric gates
    fail closed.
    """
    out = {}
    for metric in CELL_METRIC_KEYS:
        try:
            by_rep = metric_means_by_repeat(rows, metric)
        except ValueError as e:
            out[metric] = {
                "n_repeats": 0,
                "n_usable": 0,
                "by_repeat": {},
                "mean": None,
                "lo": None,
                "hi": None,
                "error": str(e),
            }
            continue
        if not by_rep:
            out[metric] = {
                "n_repeats": 0,
                "n_usable": 0,
                "by_repeat": {},
                "mean": None,
                "lo": None,
                "hi": None,
            }
            continue
        means = {rep: m for rep, (m, _n) in by_rep.items()}
        weights = [n for _m, n in by_rep.values()]
        ci = bootstrap_ci(list(means.values()), weights=weights)
        out[metric] = {
            "n_repeats": len(means),
            "n_usable": sum(weights),
            "by_repeat": means,
            "mean": ci[0],
            "lo": ci[1],
            "hi": ci[2],
        }
    return out


def _pair_weights(cell_denoms, reference_config="full"):
    """pair_weights(model, abl, reps) over these per-cell denominators."""
    def pair_weights(model, abl, reps):
        """Episodes behind each paired repeat: the thinner arm bounds the pair.

        `contrast_conflicts` refuses arms that scored different tasks in a
        shared repeat, so these agree for the primary analysis; taking the
        minimum keeps a pair no stronger than its weaker half when they do
        not, which the §7 sensitivity pass (rows removed per arm) produces.
        """
        f = cell_denoms.get(f"{model}|{reference_config}", {})
        a = cell_denoms.get(f"{model}|{abl}", {})
        return [min(f.get(r, 0), a.get(r, 0)) for r in reps]
    return pair_weights


def _comparators_for(cfgs, reference_config="full"):
    """Ordered comparator config names present in `cfgs` for `reference_config`.

    When `reference_config` is `full`, the eight internal `ABLATIONS` keep
    their canonical order so frozen paper reports are bit-identical, followed
    by any additional non-reference configs sorted alphabetically. For any
    other reference config (e.g. `manvi` against external harnesses), all
    non-reference configs are discovered dynamically in sorted order.
    """
    if reference_config == "full":
        ordered = [a for a in ABLATIONS if a in cfgs and a != reference_config]
        seen = set(ordered)
        extras = sorted(c for c in cfgs if c != reference_config and c not in seen)
        return ordered + extras
    return sorted(c for c in cfgs if c != reference_config)


def _delta_ladder(by_model, pair_weights, reference_config="full"):
    """Yield (model, abl, by_rep, keys, deltas, ci) for every paired contrast."""
    for model, cfgs in by_model.items():
        ref = cfgs.get(reference_config)
        if not ref:
            continue
        for abl in _comparators_for(cfgs, reference_config=reference_config):
            other = cfgs.get(abl)
            if not other:
                continue
            by_rep = deltas_by_repeat(ref, other)
            keys = sorted(by_rep)
            deltas = [by_rep[k] for k in keys]
            ci = bootstrap_ci(deltas, weights=pair_weights(model, abl, keys))
            yield model, abl, by_rep, keys, deltas, ci


SENSITIVITY_RULE = (
    "Preregistration §7 dual report. `cells.*` is the primary analysis "
    "(serving errors scored as failures). This section re-estimates every "
    "cell, paired delta and confirmatory test with non-timeout `error:*` "
    "episodes removed (mh.stats.is_infra_failure: stop_reason error:*, no "
    "timeout named in the stop reason or error text, not already excluded "
    "as starved). `infra_failure_rate` is n_infra / n_usable. Errored "
    "episodes are NOT assumed failed: the final verifier runs after an "
    "error, so `n_infra_passed` of them passed and are removed with the "
    "rest. Same estimator, same weights rule, same Šidák family as the "
    "primary analysis.")


def _sensitivity(cells, report, reference_config="full"):
    """The §7 sensitivity section, beside (never instead of) the primary one."""
    out_cells, sdens, by_model = {}, {}, {}
    for (model, cfg), cell in cells.items():
        key = f"{model}|{cfg}"
        usable = usable_rows(cell["rows"])
        infra = [r for r in usable if is_infra_failure(r)]
        rates, dens, ci = _cell_estimate(cell["rows"], sensitivity=True)
        sdens[key] = dens
        by_model.setdefault(model, {})[cfg] = rates
        primary = report["cells"][key]["mean"]
        entry = {
            "n_usable": len(usable),
            "n_infra": len(infra),
            "n_infra_passed": sum(1 for r in infra if r.get("passed") is True),
            "infra_failure_rate": (len(infra) / len(usable)) if usable else None,
            "n_scored": len(usable) - len(infra),
            "n_repeats": len(rates),
            "rates": rates,
            "mean": ci[0], "lo": ci[1], "hi": ci[2],
            "primary_mean": primary,
            "shift": ci[0] - primary,
        }
        why = ci_degeneracy(list(rates.values()))
        if why:
            entry["degenerate"] = why
        out_cells[key] = entry

    pw = _pair_weights(sdens, reference_config=reference_config)
    out_deltas, delta_by_rep = {}, {}
    for model, abl, by_rep, keys, deltas, ci in _delta_ladder(
            by_model, pw, reference_config=reference_config):
        key = f"{model}|{abl}"
        delta_by_rep[(model, abl)] = by_rep
        out_deltas[key] = {"n": len(deltas), "reps": keys,
                           "mean": ci[0], "lo": ci[1], "hi": ci[2],
                           "primary_mean": report["deltas"][key]["mean"],
                           "sign_flipped": (ci[0] * report["deltas"][key]["mean"]) < 0}
    if reference_config == "full":
        conf, (k, alpha, level) = _confirmatory(delta_by_rep, pw)
        primary_conf = report.get("confirmatory") or {}
        for key, v in conf.items():
            was = primary_conf.get(key, {}).get("supported")
            v["primary_supported"] = was
            v["verdict_changed"] = (was is not None and was != v["supported"])
    else:
        conf, (k, alpha, level) = {}, (0, None, None)

    affected = {k_: v for k_, v in out_cells.items() if v["n_infra"]}
    print("\n## §7 sensitivity: non-timeout serving errors removed\n")
    if not affected:
        print("  no cell holds a non-timeout serving error; the sensitivity "
              "analysis equals the primary one")
    for key, v in affected.items():
        print(f"  {key:<56} infra {v['n_infra']:>3}/{v['n_usable']:<3} "
              f"({100 * v['infra_failure_rate']:4.1f}%, {v['n_infra_passed']} "
              f"passed)  {100 * v['primary_mean']:5.1f}% -> "
              f"{_fmt_ci((v['mean'], v['lo'], v['hi']))}")
    for key, v in out_deltas.items():
        if v["sign_flipped"]:
            print(f"  SIGN FLIP {key}: Δ {v['primary_mean']:+.3f} -> {v['mean']:+.3f}")
    if conf:
        _print_confirmatory(conf, k, alpha, level,
                            "Confirmatory tests under the §7 sensitivity rule")
        for key, v in conf.items():
            if v["verdict_changed"]:
                print(f"  VERDICT CHANGED {key}: "
                      f"{'supported' if v['primary_supported'] else 'not supported'}"
                      f" -> {'supported' if v['supported'] else 'not supported'}")
    return {"_rule": SENSITIVITY_RULE, "cells": out_cells,
            "deltas": out_deltas, "confirmatory": conf}


def stats_report(runs, allow_drift=False, coverage_trials=5000,
                 coverage_skip_reason=None, reference_config="full"):
    cells, prov = grouped(runs, allow_drift=allow_drift,
                          reference_config=reference_config)
    if not cells:
        return {}
    # `cells`, `deltas`, `interaction`, `per_task` and `stops` are the sections
    # paper/stats-hard.json froze; their contents and key order are a
    # reproduction contract. New findings go in new sections.
    report = {"cells": {}, "deltas": {}, "interaction": {}, "per_task": {},
              "stops": {}, "provenance": prov,
              "interaction_paired": {}, "degenerate_intervals": {},
              "cell_metrics": {}}
    if reference_config != "full":
        report["reference_config"] = reference_config

    pooled = [k for k, v in prov.items() if v["pooled"]]
    if pooled:
        print(f"\n## Pooled cells ({len(pooled)})\n")
        for k in pooled:
            v = prov[k]
            drift = (f"   PROTOCOL DRIFT WAIVED on {', '.join(v['protocol_drift'])}"
                     if v["protocol_drift_allowed"] else "")
            print(f"  {k}\n      dirs {', '.join(v['dirs'])}\n"
                  f"      reps {v['reps']}{drift}")
    drift = contrast_drift({(m, c): prov[f"{m}|{c}"]["protocol"]
                            for (m, c) in cells},
                           reference_config=reference_config)
    if drift:
        print("\n## WARNING: the two arms of a paired contrast ran under "
              "different protocols\n")
        for label, keys in drift:
            print(f"  {label}: {', '.join(keys)}")
        report["contrast_drift"] = [{"contrast": l, "keys": k} for l, k in drift]
    unseeded = unseeded_cells({k: v["rows"] for k, v in cells.items()})
    if unseeded:
        print("\n## WARNING: seed pairing is unverifiable for some cells\n")
        for u in unseeded:
            print(f"  {u}")
        report["unseeded"] = unseeded

    ragged = {k: v["ragged_reps"] for k, v in prov.items() if v["ragged_reps"]}
    if ragged:
        print("\n## WARNING: uneven repeats (rates use different denominators)\n")
        for k, reps in ragged.items():
            print(f"  {k}  reps {reps} of {prov[k]['rep_denominators']}")

    print("\n## Pass rates with 95% bootstrap CI (per-repeat)\n")
    print(f"{'model':<42} {'config':<16} {'n':>3}  mean [95% CI]")
    print("-" * 88)
    degenerate = {}
    unserved_cells = {}
    cell_denoms = {}
    rates_by_cell = {}
    for (model, cfg), cell in cells.items():
        rates, dens, ci = _cell_estimate(cell["rows"])
        cell_denoms[f"{model}|{cfg}"] = dens
        rates_by_cell[(model, cfg)] = rates
        xs = list(rates.values())
        n_starved = sum(1 for r in cell["rows"] if is_starved_episode(r))
        # An episode the provider refused (401/402/403) is not a measurement,
        # and unlike a starved one it is NOT excluded from the denominator --
        # the registered exclusion rule is timeouts only. So it is scored as a
        # failure, and a cell full of them reports 0.0% exactly as an ablation
        # that destroys the model would. That happened: 160 refusals published
        # 0.0% and nothing in this file could see it. Counted here so the rate
        # is never printed without the fact beside it.
        n_unserved = sum(1 for r in cell["rows"] if is_unserved_episode(r))
        usable = usable_rows(cell["rows"])
        n_cell_rows = len(cell["rows"])
        # A row that says prompt_tokens/tool_calls/tool_errors: null recorded
        # nothing; a total that counted it as 0 would publish a sum nobody
        # measured. A row without the key predates the field and keeps counting
        # as before.
        cell_prompt_tokens = (
            None if any("prompt_tokens" in r and r["prompt_tokens"] is None
                        for r in cell["rows"])
            else sum(r.get("prompt_tokens", 0) or 0 for r in cell["rows"]))
        cell_tool_calls = (
            None if any("tool_calls" in r and r["tool_calls"] is None
                        for r in cell["rows"])
            else sum(r.get("tool_calls", 0) or 0 for r in cell["rows"]))
        cell_tool_errors = (
            None if any("tool_errors" in r and r["tool_errors"] is None
                        for r in cell["rows"])
            else sum(r.get("tool_errors", 0) or 0 for r in cell["rows"]))
        cell_infra_errors = sum(r.get("infra_errors", 0) or 0 for r in cell["rows"])
        cell_tc_tel_missing = any(
            "tool_call_telemetry" in r and r["tool_call_telemetry"] is None
            for r in cell["rows"])
        cell_tc_tel = (
            None if cell_tc_tel_missing
            else aggregate_tool_call_telemetry(cell["rows"]))
        cell_tc_rates = (
            {
                "malformed_rate_per_call": None,
                "fallback_rate_per_call": None,
                "repair_rate_per_call": None,
            }
            if cell_tc_tel is None
            else tool_call_rates(cell_tool_calls, cell_tc_tel))
        report["cells"][f"{model}|{cfg}"] = {
            "role": role_of(model),
            "n_repeats": len(xs),
            "n": n_cell_rows,
            "n_usable": len(usable),
            "n_starved": n_starved,
            "n_unserved": n_unserved,
            "prompt_tokens": cell_prompt_tokens,
            "tool_calls": cell_tool_calls,
            "tool_errors": cell_tool_errors,
            "infra_errors": cell_infra_errors,
            "tool_error_rate_per_episode": (
                (cell_tool_errors / n_cell_rows)
                if (n_cell_rows and cell_tool_errors is not None) else None),
            "tool_error_rate_per_call": (
                (cell_tool_errors / cell_tool_calls)
                if (cell_tool_errors is not None and cell_tool_calls) else None),
            "tool_call_telemetry": cell_tc_tel,
            "malformed_rate_per_call": cell_tc_rates["malformed_rate_per_call"],
            "fallback_rate_per_call": cell_tc_rates["fallback_rate_per_call"],
            "repair_rate_per_call": cell_tc_rates["repair_rate_per_call"],
            "rates": rates,
            "mean": ci[0], "lo": ci[1], "hi": ci[2],
        }
        report["cell_metrics"][f"{model}|{cfg}"] = _cell_metric_estimates(cell["rows"])
        if n_unserved:
            unserved_cells[f"{model}|{cfg}"] = n_unserved
        why = ci_degeneracy(xs)
        if why:
            degenerate[f"cells:{model}|{cfg}"] = why
        warn = f"  STARVED={n_starved} excluded" if n_starved else ""
        if n_unserved:
            warn += f"  UNSERVED={n_unserved} SCORED AS FAILURES"
        if why:
            warn += "  DEGENERATE INTERVAL"
        print(f"{model:<42} {cfg:<16} {len(xs):>3}  {_fmt_ci(ci)}{warn}")

    for (model, cfg), cell in cells.items():
        key = f"{model}|{cfg}"
        by = {}
        stops = {}
        for r in cell["rows"]:
            t = r.get("task", "?")
            rec = by.setdefault(t, [0, 0])
            rec[1] += 1
            rec[0] += int(bool(r.get("passed")))
            sr = r.get("stop_reason", "?")
            stops[sr] = stops.get(sr, 0) + 1
        report["per_task"][key] = {t: {"passed": p, "n": n} for t, (p, n) in by.items()}
        report["stops"][key] = stops
        # How often the model closed the episode through the `finish` tool
        # rather than trailing off. This is not decoration: the verify gate can
        # only fire on a `finish`, so a cell where the model finishes half the
        # time is one where the gate was exercised half the time, and the
        # measured value of `verifygate` on that cell is a floor rather than an
        # estimate. Measured on gpt-oss-120b: baseline finished 145/160 while
        # the full harness finished 72/160, so the number moves with the very
        # flags being ablated and cannot be assumed constant across a ladder.
        n_rows = sum(stops.values())
        n_fin = stops.get("finished", 0)
        report["cells"][key]["finished"] = n_fin
        report["cells"][key]["finish_rate"] = (n_fin / n_rows) if n_rows else None

    if reference_config == "full":
        print("\n## Ablation deltas  Δ = full − ablation  (paired by repeat)\n")
        print(f"{'model':<42} {'ablation':<16} {'n':>3}  Δ mean [95% CI]")
    else:
        print(f"\n## Paired deltas  Δ = {reference_config} − comparator  "
              "(paired by repeat)\n")
        print(f"{'model':<42} {'comparator':<16} {'n':>3}  Δ mean [95% CI]")
    print("-" * 88)
    by_model = {}
    for (model, cfg), rates in rates_by_cell.items():
        by_model.setdefault(model, {})[cfg] = rates

    pair_weights = _pair_weights(cell_denoms, reference_config=reference_config)
    delta_by_rep = {}
    ladder_shapes = {}
    for model, abl, by_rep, keys, deltas, ci in _delta_ladder(
            by_model, pair_weights, reference_config=reference_config):
        delta_by_rep[(model, abl)] = by_rep
        ladder_shapes[f"{model}|{abl}"] = (
            len(deltas), _modal(pair_weights(model, abl, keys), 8) or 8)
        report["deltas"][f"{model}|{abl}"] = {
            "role": role_of(model),
            "n": len(deltas), "reps": keys,
            "mean": ci[0], "lo": ci[1], "hi": ci[2],
        }
        why = ci_degeneracy(deltas)
        if why:
            degenerate[f"deltas:{model}|{abl}"] = why
        flag = "  DEGENERATE INTERVAL" if why else ""
        print(f"{model:<42} {abl:<16} {len(deltas):>3}  "
              f"{_fmt_ci(ci, as_pct=False)}{flag}")

    if reference_config == "full":
        _confirmatory_block(report, delta_by_rep, pair_weights, cell_denoms)
    report["sensitivity"] = _sensitivity(cells, report,
                                         reference_config=reference_config)
    devmap_lift = evaluate_devmap_lift(cells)
    if devmap_lift:
        report["devmap_lift"] = devmap_lift
        _print_devmap_lift(devmap_lift)

    if reference_config == "full":
        print("\n## Interaction  Δ_weaker > Δ_stronger  (empirical full-harness means)\n")
        print(f"{'ablation':<16} {'Δw−Δs':>8}  95% CI                verdict")
    else:
        print(f"\n## Interaction  Δ_weaker > Δ_stronger  "
              f"(empirical {reference_config} means)\n")
        print(f"{'comparator':<16} {'Δw−Δs':>8}  95% CI                verdict")
    print("-" * 70)
    # Ranked by the cell's own weighted mean -- the number the pass-rate table
    # prints for that cell -- not by an unweighted mean of its per-repeat
    # rates. The two agree on a complete cell and disagree on a ragged one,
    # where the unweighted mean let a one-task repeat decide which arm was
    # "weaker".
    full_means = {}
    for model, cfgs in by_model.items():
        if reference_config == "full":
            if "full" in cfgs and "baseline" in cfgs:
                full_means[model] = report["cells"][f"{model}|full"]["mean"]
        else:
            if (reference_config in cfgs
                    and any(c != reference_config for c in cfgs)):
                full_means[model] = report["cells"][
                    f"{model}|{reference_config}"]["mean"]
    detail = capability_arms_detail(full_means)
    if not detail:
        if reference_config == "full":
            print("need ≥2 models with both full and baseline in this tag")
            print("arms are ranked by full-harness mean, not parameter count")
            report["interaction"]["_note"] = "need two models with full+baseline"
            report["interaction_paired"]["_note"] = (
                "need two models with full+baseline")
        else:
            print(f"need ≥2 models with {reference_config} and a comparator in this tag")
            print(f"arms are ranked by {reference_config} mean, not parameter count")
            note = f"need two models with {reference_config}+comparator"
            report["interaction"]["_note"] = note
            report["interaction_paired"]["_note"] = note
        return _finish(report, degenerate, cell_denoms, coverage_trials,
                       coverage_skip_reason, unserved_cells, ladder_shapes)
    weak, strong = detail["weaker"], detail["stronger"]
    # Two arms may legitimately run under different protocols -- that is the
    # normal case once one of them is API-served. The interaction stays valid
    # (each Δ is seed-paired within one arm) but the difference has to be
    # declared, and the pass-rate table above must not be read across arms.
    # Every arm in the pool, not just the two the interaction happens to pick.
    # Comparing only (weak, strong) missed a divergent arm ranked between them.
    protos = {m: prov.get(f"{m}|{reference_config}", {}).get("protocol")
              for m in by_model
              if prov.get(f"{m}|{reference_config}", {}).get("protocol")}
    pairs = arms_drift(protos)
    arm_keys = sorted({k for _, _, ks in pairs for k in ks})
    report["arm_protocol_drift"] = arm_keys
    report["arm_protocol_drift_pairs"] = [
        {"a": a, "b": b, "keys": ks} for a, b, ks in pairs]
    if pairs:
        print("\n## NOTE: arms in this pool ran under different protocols\n")
        for a, b, ks in pairs:
            print(f"  {a}\n  {b}\n  differ on: {', '.join(ks)}\n")
        print("  Each Δ below is seed-paired inside ONE arm under ONE "
              "protocol, so the interaction remains valid across these "
              "differences. The pass rates above are NOT comparable between "
              "the arms named here and must not be quoted as a capability "
              "comparison.\n")
    # The frozen `_arms` block carries four keys and nothing else; the gap,
    # the tie flag and the models dropped for a non-finite mean go in the
    # paired section, which is not under a reproduction contract.
    report["interaction"]["_arms"] = {
        "weaker": weak, "stronger": strong,
        "weaker_full_mean": full_means[weak],
        "stronger_full_mean": full_means[strong],
    }
    report["interaction_paired"]["_arms"] = detail
    report["interaction_paired"]["_scheme"] = (
        "One bootstrap index vector per resample, applied to both arms: "
        "repeat r pins seed r in both, so the arms are paired by seed. The "
        "`interaction` section above uses independent index streams per arm, "
        "which is what the published intervals were computed with and what "
        "this file therefore keeps reproducing. Where the arms correlate, the "
        "unpaired interval is the wider one and the paired one is correct.")
    print(f"weaker={weak}  ({reference_config} mean {full_means[weak]:.3f})")
    print(f"stronger={strong}  ({reference_config} mean {full_means[strong]:.3f})")
    if detail["tied"]:
        print("\n## WARNING: the two arms have identical measured capability "
              f"({detail['capability_gap']:+.3f} gap); an interaction across "
              "no capability difference tests nothing\n")
    for note in detail["ignored"]:
        print(f"  arm dropped, not ranked: {note}")

    if reference_config == "full":
        inter_comparators = _comparators_for(
            set(by_model.get(weak, {})) | set(by_model.get(strong, {})),
            reference_config="full")
    else:
        inter_comparators = sorted(
            (set(by_model.get(weak, {})) & set(by_model.get(strong, {})))
            - {reference_config})

    for abl in inter_comparators:
        dw = report["deltas"].get(f"{weak}|{abl}")
        ds = report["deltas"].get(f"{strong}|{abl}")
        if not (dw and ds):
            continue
        w_by_rep = delta_by_rep[(weak, abl)]
        s_by_rep = delta_by_rep[(strong, abl)]
        # Unpaired, on each arm's own repeats: the published statistic.
        inter = interaction(list(w_by_rep.values()), list(s_by_rep.values()))
        report["interaction"][abl] = inter
        # Paired, on the repeats both arms hold. Keeping the keys is the whole
        # point: a contrast that paired 2 of 5 repeats and one that paired all
        # 5 are otherwise indistinguishable in the output.
        w_d, s_d, reps, dropped = aligned_interaction(w_by_rep, s_by_rep)
        if reps:
            ws = [min(a, b) for a, b in zip(pair_weights(weak, abl, reps),
                                            pair_weights(strong, abl, reps))]
            paired = interaction(w_d, s_d, paired=True, weights=ws)
        else:
            paired = interaction([], [])
        paired.update({
            "n": len(reps), "reps": reps, "dropped_reps": dropped,
            "weak_reps": sorted(w_by_rep), "strong_reps": sorted(s_by_rep),
            "pair_correlation": pearson_r(w_d, s_d),
            "paired_width": paired["hi"] - paired["lo"],
            "unpaired_width": inter["hi"] - inter["lo"],
        })
        pw, uw = paired["paired_width"], paired["unpaired_width"]
        paired["width_ratio_unpaired_over_paired"] = (
            uw / pw if pw and pw == pw else float("nan"))
        report["interaction_paired"][abl] = paired
        if dropped:
            print(f"  WARNING {abl}: paired on {len(reps)} repeat(s) "
                  f"{reps}; repeat(s) {dropped} are in one arm only")
        if inter["detectable"]:
            verdict = "detectable (CI > 0)"
        elif inter["hi"] < 0:
            verdict = "reversed (CI < 0)"
        else:
            verdict = "underpowered / not detected at this n"
        print(f"{abl:<16} {inter['delta_weak_minus_strong']:+8.3f}  "
              f"[{inter['lo']:+.3f}, {inter['hi']:+.3f}]  {verdict}")

    return _finish(report, degenerate, cell_denoms, coverage_trials,
                   coverage_skip_reason, unserved_cells, ladder_shapes)


def _finite_number(val):
    """Return float(val) when finite (and not a bool), else None."""
    if isinstance(val, bool) or not isinstance(val, (int, float)):
        return None
    x = float(val)
    return x if math.isfinite(x) else None


def bootstrap_ratio_ci(num_xs, den_xs, n_boot=10000, alpha=0.05, rng_seed=0):
    """Paired percentile bootstrap CI for sum(num_xs) / sum(den_xs).

    Returns (ratio, lo, hi). Resamples paired repeat indices together so
    on/off measurements from the same repeat stay coupled.
    """
    if len(num_xs) != len(den_xs):
        raise ValueError(f"paired ratio requires equal lengths, got {len(num_xs)} vs {len(den_xs)}")
    n = len(num_xs)
    if n == 0:
        return (float("nan"), float("nan"), float("nan"))
    nums = [float(x) for x in num_xs]
    dens = [float(x) for x in den_xs]
    total_den = sum(dens)
    if total_den <= 0.0:
        return (float("nan"), float("nan"), float("nan"))
    ratio = sum(nums) / total_den
    if n == 1:
        return (ratio, ratio, ratio)
    rng = random.Random(rng_seed)
    getrandbits = rng.getrandbits
    k = n.bit_length()
    boots = []
    for _ in range(n_boot):
        s_num = 0.0
        s_den = 0.0
        for _ in range(n):
            i = getrandbits(k)
            while i >= n:
                i = getrandbits(k)
            s_num += nums[i]
            s_den += dens[i]
        boots.append(s_num / s_den if s_den > 0.0 else float("nan"))
    finite_boots = sorted(b for b in boots if math.isfinite(b))
    if not finite_boots:
        return (ratio, float("nan"), float("nan"))
    lo_i = int((alpha / 2.0) * len(finite_boots))
    hi_i = min(int((1.0 - alpha / 2.0) * len(finite_boots)), len(finite_boots) - 1)
    return (ratio, finite_boots[lo_i], finite_boots[hi_i])


def _sample_cv(xs):
    """Sample coefficient of variation (std / mean), or None if undefined."""
    vals = [float(x) for x in xs if isinstance(x, (int, float)) and math.isfinite(x)]
    if len(vals) < 2:
        return None
    m = sum(vals) / len(vals)
    if m <= 0.0:
        return None
    var = sum((x - m) ** 2 for x in vals) / (len(vals) - 1)
    return math.sqrt(var) / m


def _devmap_arm_of(cfg_name, config):
    """Return 'on', 'off', or None for a cell's DevMap arm."""
    mode = str((config or {}).get("devmap_mode") or "").strip().lower()
    if mode in ("on", "off"):
        return mode
    low = str(cfg_name or "").strip().lower()
    if low in ("devmap-on", "devmap_on"):
        return "on"
    if low in ("devmap-off", "devmap_off"):
        return "off"
    return None


def _row_tokens(row):
    return float((row.get("prompt_tokens") or 0) + (row.get("output_tokens") or 0))


def _row_wall_s(row):
    v = _finite_number(row.get("wall_s"))
    return v if v is not None else 0.0


def _row_cost(row):
    return _finite_number(row.get("cost_usd"))


def evaluate_devmap_lift(cells, n_boot=10000):
    """Compute paired DevMap-on vs DevMap-off lift statistics and enforce the
    identical-repeat noise-floor gate for every model with both arms.
    """
    by_model = OrderedDict()
    for (model, cfg), cell in cells.items():
        arm = _devmap_arm_of(cfg, cell.get("config"))
        if arm is None:
            continue
        by_model.setdefault(model, {})[arm] = cell

    out = OrderedDict()
    for model, arms in by_model.items():
        if "on" not in arms or "off" not in arms:
            continue
        on_rows = usable_rows(arms["on"]["rows"])
        off_rows = usable_rows(arms["off"]["rows"])

        on_by_rep = {}
        for r in on_rows:
            on_by_rep.setdefault(r.get("rep", 0), {})[r.get("task")] = r
        off_by_rep = {}
        for r in off_rows:
            off_by_rep.setdefault(r.get("rep", 0), {})[r.get("task")] = r

        shared_reps = sorted(set(on_by_rep) & set(off_by_rep))
        if not shared_reps:
            continue

        pass_on_rates, pass_off_rates, pass_deltas = [], [], []
        wall_on_reps, wall_off_reps = [], []
        tok_on_reps, tok_off_reps = [], []
        cost_on_reps, cost_off_reps = [], []
        has_cost = True
        pair_weights = []
        n_paired_episodes = 0

        for rep in shared_reps:
            shared_tasks = sorted(set(on_by_rep[rep]) & set(off_by_rep[rep]))
            if not shared_tasks:
                continue
            p_on = sum(1 for t in shared_tasks if on_by_rep[rep][t].get("passed") is True)
            p_off = sum(1 for t in shared_tasks if off_by_rep[rep][t].get("passed") is True)
            n_t = len(shared_tasks)
            n_paired_episodes += n_t
            pair_weights.append(n_t)
            pass_on_rates.append(p_on / n_t)
            pass_off_rates.append(p_off / n_t)
            pass_deltas.append((p_on - p_off) / n_t)
            wall_on_reps.append(sum(_row_wall_s(on_by_rep[rep][t]) for t in shared_tasks))
            wall_off_reps.append(sum(_row_wall_s(off_by_rep[rep][t]) for t in shared_tasks))
            tok_on_reps.append(sum(_row_tokens(on_by_rep[rep][t]) for t in shared_tasks))
            tok_off_reps.append(sum(_row_tokens(off_by_rep[rep][t]) for t in shared_tasks))
            c_on = [_row_cost(on_by_rep[rep][t]) for t in shared_tasks]
            c_off = [_row_cost(off_by_rep[rep][t]) for t in shared_tasks]
            if any(v is None for v in c_on) or any(v is None for v in c_off):
                has_cost = False
            else:
                cost_on_reps.append(sum(c_on))
                cost_off_reps.append(sum(c_off))

        n_rep = len(pair_weights)
        if n_rep == 0:
            continue

        pass_delta_ci = bootstrap_ci(pass_deltas, n_boot=n_boot, weights=pair_weights)
        pass_ratio_ci = bootstrap_ratio_ci(pass_on_rates, pass_off_rates, n_boot=n_boot)
        wall_ratio_ci = bootstrap_ratio_ci(wall_on_reps, wall_off_reps, n_boot=n_boot)
        tok_ratio_ci = bootstrap_ratio_ci(tok_on_reps, tok_off_reps, n_boot=n_boot)
        cost_ratio_ci = (
            bootstrap_ratio_ci(cost_on_reps, cost_off_reps, n_boot=n_boot)
            if has_cost and len(cost_on_reps) == n_rep
            else None
        )

        # Identical-repeat noise-floor gate:
        # 1. Require >= 2 repeats so resampling is meaningful.
        # 2. Flag zero-variance identical repeats (degenerate zero-width CIs).
        # 3. Compute within-arm control repeat CV (noise floor) for wall_s and tokens.
        # 4. Refuse if control arm recorded any DevMap invocations.
        degenerate_metrics = {}
        if why := ci_degeneracy(pass_deltas):
            degenerate_metrics["pass_rate_delta"] = why
        wall_per_rep_ratios = [
            (a / b) for a, b in zip(wall_on_reps, wall_off_reps) if b > 0.0
        ]
        if wall_per_rep_ratios:
            if why := ci_degeneracy(wall_per_rep_ratios):
                degenerate_metrics["wall_s_ratio"] = why
        tok_per_rep_ratios = [
            (a / b) for a, b in zip(tok_on_reps, tok_off_reps) if b > 0.0
        ]
        if tok_per_rep_ratios:
            if why := ci_degeneracy(tok_per_rep_ratios):
                degenerate_metrics["tokens_ratio"] = why

        ctrl_wall_cv = _sample_cv(wall_off_reps)
        ctrl_tok_cv = _sample_cv(tok_off_reps)

        inv_on = sum(int(r.get("devmap_invocations") or 0) for r in on_rows)
        ex_on = sum(1 for r in on_rows if int(r.get("devmap_invocations") or 0) > 0)
        inv_off = sum(int(r.get("devmap_invocations") or 0) for r in off_rows)

        gate_reasons = []
        if n_rep < 2:
            gate_reasons.append("insufficient_repeats")
        if degenerate_metrics:
            gate_reasons.append("identical_repeats_zero_variance")
        if inv_off > 0:
            gate_reasons.append("control_arm_contaminated")

        def _clears_ratio(ci_trip, noise_cv, metric_name):
            r, lo, hi = ci_trip
            if metric_name in degenerate_metrics or not (math.isfinite(r) and math.isfinite(lo) and math.isfinite(hi)):
                return False
            excludes_one = (hi < 1.0) or (lo > 1.0)
            floor = noise_cv if noise_cv is not None else 0.0
            return bool(excludes_one and abs(1.0 - r) > floor)

        pass_clears = bool(
            "pass_rate_delta" not in degenerate_metrics
            and math.isfinite(pass_delta_ci[1])
            and math.isfinite(pass_delta_ci[2])
            and (pass_delta_ci[1] > 0.0 or pass_delta_ci[2] < 0.0)
        )

        gate = {
            "passed": len(gate_reasons) == 0,
            "reasons": gate_reasons,
            "n_repeats": n_rep,
            "control_wall_s_cv": ctrl_wall_cv,
            "control_tokens_cv": ctrl_tok_cv,
            "degenerate_metrics": degenerate_metrics,
            "above_noise_floor": {
                "pass_rate": pass_clears,
                "wall_s": _clears_ratio(wall_ratio_ci, ctrl_wall_cv, "wall_s_ratio"),
                "tokens": _clears_ratio(tok_ratio_ci, ctrl_tok_cv, "tokens_ratio"),
            },
        }

        out[model] = {
            "n_repeats": n_rep,
            "reps": shared_reps,
            "n_paired_episodes": n_paired_episodes,
            "pass_rate_on": sum(pass_on_rates) / n_rep,
            "pass_rate_off": sum(pass_off_rates) / n_rep,
            "pass_rate_delta": {
                "mean": pass_delta_ci[0],
                "lo": pass_delta_ci[1],
                "hi": pass_delta_ci[2],
            },
            "pass_rate_ratio": {
                "ratio": pass_ratio_ci[0],
                "lo": pass_ratio_ci[1],
                "hi": pass_ratio_ci[2],
            },
            "wall_s_ratio": {
                "ratio": wall_ratio_ci[0],
                "lo": wall_ratio_ci[1],
                "hi": wall_ratio_ci[2],
                "total_on": sum(wall_on_reps),
                "total_off": sum(wall_off_reps),
            },
            "tokens_ratio": {
                "ratio": tok_ratio_ci[0],
                "lo": tok_ratio_ci[1],
                "hi": tok_ratio_ci[2],
                "total_on": sum(tok_on_reps),
                "total_off": sum(tok_off_reps),
            },
            "cost_ratio": (
                {
                    "ratio": cost_ratio_ci[0],
                    "lo": cost_ratio_ci[1],
                    "hi": cost_ratio_ci[2],
                    "total_on": sum(cost_on_reps),
                    "total_off": sum(cost_off_reps),
                }
                if cost_ratio_ci is not None
                else None
            ),
            "adoption": {
                "devmap_invocations_on": inv_on,
                "devmap_exercised_on": ex_on,
                "n_on": len(on_rows),
                "adoption_rate_on": (ex_on / len(on_rows)) if on_rows else 0.0,
                "devmap_invocations_off": inv_off,
            },
            "noise_floor_gate": gate,
        }
    return out


def _fmt_ratio(entry):
    if not entry:
        return "n/a"
    r, lo, hi = entry.get("ratio"), entry.get("lo"), entry.get("hi")
    if r is None or lo is None or hi is None or not (math.isfinite(r) and math.isfinite(lo) and math.isfinite(hi)):
        return "n/a"
    return f"{r:5.3f}x [{lo:.3f}, {hi:.3f}]"


def _print_devmap_lift(lift):
    print("\n## DevMap lift comparison (on vs off, paired by repeat)\n")
    print(f"{'model':<28} {'n':>2}  {'Δpass [95% CI]':<22} {'tokens on/off':<22} {'wall_s on/off':<22} gate")
    print("-" * 112)
    for model, v in lift.items():
        pd = v["pass_rate_delta"]
        pd_s = _fmt_ci((pd["mean"], pd["lo"], pd["hi"]), as_pct=False)
        tok_s = _fmt_ratio(v["tokens_ratio"])
        wall_s = _fmt_ratio(v["wall_s_ratio"])
        gate = v["noise_floor_gate"]
        gate_s = "PASS" if gate["passed"] else "FAIL(" + ",".join(gate["reasons"]) + ")"
        print(f"{model:<28} {v['n_repeats']:>2}  {pd_s:<22} {tok_s:<22} {wall_s:<22} {gate_s}")
        ad = v["adoption"]
        print(f"  adoption: {ad['devmap_exercised_on']}/{ad['n_on']} episodes "
              f"({ad['devmap_invocations_on']} calls on, {ad['devmap_invocations_off']} calls off)")
        if v.get("cost_ratio"):
            print(f"  cost on/off: {_fmt_ratio(v['cost_ratio'])}")


ERGONOMICS_METRIC_KEYS = (
    "calls_to_first_useful_answer",
    "wrong_tool_rate",
    "grep_fallback_rate",
    "tool_output_tokens",
)


def _int_or_none(val):
    if isinstance(val, bool):
        return None
    if isinstance(val, int):
        return val
    if isinstance(val, float) and math.isfinite(val):
        return int(val)
    return None


def _ci_pair(val):
    if isinstance(val, (list, tuple)) and len(val) == 2:
        lo = _finite_number(val[0])
        hi = _finite_number(val[1])
        if lo is not None and hi is not None:
            return lo, hi
    return None, None


def load_ergonomics_baseline(path):
    """Load and validate a committed ergonomics.v1 JSON report used as a baseline."""
    try:
        with open(path, encoding="utf-8") as f:
            doc = json.load(f)
    except (OSError, ValueError) as e:
        raise ValueError(f"ergonomics baseline {path!r} is unreadable: {e}")
    if not isinstance(doc, dict):
        raise ValueError(
            f"ergonomics baseline {path!r} is a {type(doc).__name__}, not a JSON object"
        )
    summary = doc.get("summary")
    if not isinstance(summary, dict):
        raise ValueError(f"ergonomics baseline {path!r} has no 'summary' object")
    return doc


def _evaluate_ergonomics_gate(
    ergonomics,
    ergonomics_baseline=None,
    require_ergonomics=False,
    ergonomics_thresholds=None,
    eps=1e-12,
):
    """Evaluate transcript ergonomics metrics for statistically confirmed regressions.

    All four ergonomics metrics (calls_to_first_useful_answer, wrong_tool_rate,
    grep_fallback_rate, tool_output_tokens) are lower-is-better: a statistically
    confirmed regression occurs when the 95% CI of (candidate - baseline) lies
    strictly above the allowed tolerance (default 0.0, i.e. delta_ci_lo > eps).
    """
    active_thresholds = {}
    for metric, val in (ergonomics_thresholds or {}).items():
        if metric not in ERGONOMICS_METRICS:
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
                ci_lo, ci_hi = _ci_pair(d.get("ci95")) if isinstance(d, dict) else (None, None)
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
            b_lo, b_hi = _ci_pair(bm.get("ci95")) if isinstance(bm, dict) else (None, None)
            c_mean = _finite_number(cm.get("mean")) if isinstance(cm, dict) else None
            c_lo, c_hi = _ci_pair(cm.get("ci95")) if isinstance(cm, dict) else (None, None)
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


def load_baseline(path):
    """Load and validate a committed compare.py JSON report used as a baseline."""
    try:
        with open(path, encoding="utf-8") as f:
            doc = json.load(f)
    except (OSError, ValueError) as e:
        raise ValueError(f"baseline {path!r} is unreadable: {e}")
    if not isinstance(doc, dict):
        raise ValueError(f"baseline {path!r} is a {type(doc).__name__}, not a JSON object")
    cells = doc.get("cells")
    if not isinstance(cells, dict):
        raise ValueError(f"baseline {path!r} has no 'cells' object")
    return doc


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


def _nonneg_int(val):
    if isinstance(val, bool) or val is None:
        return None
    if isinstance(val, int):
        return val if val >= 0 else None
    if isinstance(val, float) and math.isfinite(val) and val.is_integer() and val >= 0:
        return int(val)
    return None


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
    ergonomics=None,
    ergonomics_baseline=None,
    require_ergonomics=False,
    ergonomics_thresholds=None,
):
    """Evaluate a compare.py report against a baseline report, failing closed.

    Every gated cell uses the per-cell pass rate and weighted bootstrap 95% CI
    already computed in `report['cells']` (via `mh.stats.pass_counts_by_repeat`,
    `rates_of`, `denominators_of`, and `bootstrap_ci`). A cell regresses beyond
    `max_drop` when its upper 95% CI bound sits strictly below
    `baseline_mean - max_drop` (i.e. `drop_ci_lo = baseline_mean - cur_hi > max_drop`).

    When `metric_thresholds` is provided (mapping metric names from
    `CELL_METRIC_KEYS` to non-negative maximum allowed increases), each enabled
    metric is checked against `baseline['cell_metrics']` and
    `report['cell_metrics']`:
      - `prompt_tokens`, `output_tokens`, `wall_s`: relative fractional increase
        (`cur_lo > base_mean * (1 + max_increase)`, or `cur_lo > 0` if `base_mean == 0`).
      - `tool_errors`: absolute per-episode increase
        (`cur_lo - base_mean > max_increase`).

    Optional tool-call decoding thresholds (`max_malformed_rate_increase`,
    `max_fallback_rate_increase`, `max_repair_rate_increase`) compare current vs
    baseline per-call rates. When configured, exceeding a threshold fails closed
    with `tool_call_decoding_regression` (separate from pass-rate `regression`);
    when unset (`None`), increases are surfaced as warn-only diagnostics.

    Fails closed when:
      - any cell has `n_unserved > 0` (distinct infrastructure refusal failure),
      - protocol drift is detected without `allow_drift` (either contrast drift
        within this run or baseline-vs-current cell protocol drift),
      - any current cell is missing from the baseline (or no cells were scored),
      - any baseline cell is absent from the candidate without `allow_partial_cells`,
      - any matched cell omits a baseline task or has fewer episodes for a task
        than the baseline when `baseline['per_task']` is present,
      - any matched cell runs fewer repeats than the baseline (`cur < base`),
      - any matched cell has a zero-repeat or single-repeat degenerate interval
        (`n_repeats < 2`; multi-repeat zero-variance cells remain allowed),
      - any gated cell has a non-finite current or baseline estimate,
      - any enabled metric is missing from the baseline or unmeasurable in current,
      - any gated cell regresses beyond `max_drop` or any enabled metric threshold,
      - any gated cell exceeds a configured tool-call decoding rate threshold, or
      - any cell exceeds `max_starved_fraction` when configured (shrinking the
        scoring denominator beyond the allowed starvation budget).
    """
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

    base_cells = baseline.get("cells") or {}
    base_prov = baseline.get("provenance") or {}
    base_per_task_map = baseline.get("per_task")
    base_cell_metrics = baseline.get("cell_metrics")
    base_degenerate = baseline.get("degenerate_intervals") or {}
    cur_cells = report.get("cells") or {}
    cur_prov = report.get("provenance") or {}
    cur_per_task_map = report.get("per_task") or {}
    cur_cell_metrics = report.get("cell_metrics") or {}
    cur_degenerate = report.get("degenerate_intervals") or {}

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

    unserved = dict(report.get("unserved_cells") or {})
    contrast_drifts = list(report.get("contrast_drift") or [])
    baseline_drifts = []
    missing_baseline = []
    missing_candidate_cells = sorted(
        k for k, v in base_cells.items()
        if isinstance(v, dict) and k not in cur_cells
    )
    dropped_baseline_cells = list(missing_candidate_cells)
    task_set_mismatches = []
    dropped_tasks = {}
    insufficient_repeats = []
    insufficient_repeat_cells = []
    shrunk_sample_cells = []
    degenerate_intervals = []
    degenerate_cells = []
    failed_degenerate_cells = []
    unmeasurable = []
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

        base_n_repeats = _nonneg_int(base.get("n_repeats"))
        cur_n_repeats = _nonneg_int(cur.get("n_repeats"))
        cell_insufficient_repeats = bool(
            base_n_repeats is not None
            and (cur_n_repeats is None or cur_n_repeats < base_n_repeats)
        )
        if cell_insufficient_repeats:
            insufficient_repeats.append({
                "cell": key,
                "baseline_n_repeats": base_n_repeats,
                "current_n_repeats": cur_n_repeats,
            })
            insufficient_repeat_cells.append(key)

        cur_n_usable = _int_or_none(cur.get("n_usable"))
        base_n_usable = _int_or_none(base.get("n_usable"))
        base_n_starved = int(base.get("n_starved", 0) or 0)
        cell_shrunk_sample = False
        if base_n_usable is not None:
            if cur_n_usable is None:
                cell_shrunk_sample = True
            elif cur_n_usable < base_n_usable:
                if max_starved_frac is not None and not starved_exceeded:
                    budgeted_starved = max(0, n_starved - base_n_starved)
                    cell_shrunk_sample = (cur_n_usable + budgeted_starved) < base_n_usable
                else:
                    cell_shrunk_sample = True
        if cell_shrunk_sample:
            shrunk_sample_cells.append(key)

        cur_degen_reason = (
            (cur_degenerate.get(f"cells:{key}") or cur_degenerate.get(key))
            if isinstance(cur_degenerate, dict) else None
        )
        base_degen_reason = (
            (base_degenerate.get(f"cells:{key}") or base_degenerate.get(key))
            if isinstance(base_degenerate, dict) else None
        )
        is_degenerate_interval = bool(
            cur_n_repeats is None
            or cur_n_repeats < 2
            or (
                isinstance(cur_degen_reason, str)
                and (
                    cur_degen_reason.startswith("no repeats:")
                    or cur_degen_reason.startswith("single repeat:")
                )
            )
        )
        if is_degenerate_interval:
            if isinstance(cur_degen_reason, str) and cur_degen_reason:
                degen_reason = cur_degen_reason
            elif cur_n_repeats == 0:
                degen_reason = "no repeats: there is no interval"
            elif cur_n_repeats == 1:
                degen_reason = (
                    "single repeat: lo and hi are the point estimate, not a "
                    "bootstrap interval"
                )
            else:
                degen_reason = "missing repeat count: cannot verify bootstrap interval"
            degenerate_intervals.append({
                "cell": key,
                "n_repeats": cur_n_repeats,
                "reason": degen_reason,
            })

        cell_newly_degenerate = bool(cur_degen_reason and not base_degen_reason)
        cell_degeneracy_failed = bool(
            cur_degen_reason and (cell_newly_degenerate or strict_degeneracy)
        )
        if cur_degen_reason:
            degenerate_cells.append(key)
        if cell_degeneracy_failed:
            failed_degenerate_cells.append(key)

        cell_task_mismatch = None
        cell_dropped_tasks = []
        if isinstance(base_cell_per_task, dict) and base_cell_per_task:
            base_tasks = base_cell_per_task
            cur_tasks = cur_cell_per_task if isinstance(cur_cell_per_task, dict) else {}
            missing_tasks = []
            short_tasks = []
            for task_name, base_rec in sorted(base_tasks.items()):
                expected_n = (
                    _nonneg_int(base_rec.get("n"))
                    if isinstance(base_rec, dict) else None
                )
                expected_n = expected_n if expected_n is not None else 0
                cur_rec = cur_tasks.get(task_name)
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
            if missing_tasks:
                cell_dropped_tasks = list(missing_tasks)
                dropped_tasks[key] = cell_dropped_tasks
            if missing_tasks or short_tasks:
                cell_task_mismatch = {
                    "cell": key,
                    "missing_tasks": missing_tasks,
                    "underrepresented_tasks": short_tasks,
                }
                task_set_mismatches.append(cell_task_mismatch)

        base_mean = _finite_number(base.get("mean"))
        base_lo = _finite_number(base.get("lo"))
        base_hi = _finite_number(base.get("hi"))
        cur_mean = _finite_number(cur.get("mean"))
        cur_lo = _finite_number(cur.get("lo"))
        cur_hi = _finite_number(cur.get("hi"))
        n_unserved = int(cur.get("n_unserved", 0) or 0)

        base_has_dec = _cell_has_decoding_telemetry(base)
        base_dec = _cell_decoding_rates(base, allow_legacy_zero=False)
        base_dec_warn = _cell_decoding_rates(base, allow_legacy_zero=True)
        cur_dec = _cell_decoding_rates(cur, allow_legacy_zero=False)
        dec_metrics = {}
        exceeded_metrics = []
        warned_metrics = []
        missing_dec_metrics = []
        unmeasurable_dec_metrics = []
        for mname in ("malformed", "fallback", "repair"):
            max_inc = thresholds[mname]
            c_rate = cur_dec[mname]
            if max_inc is not None:
                b_rate = base_dec[mname]
                if not base_has_dec or b_rate is None:
                    missing_dec_metrics.append(mname)
                    missing_baseline_decoding.append({"cell": key, "metric": mname})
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
                    unmeasurable_decoding.append({"cell": key, "metric": mname})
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
        is_dec_regressed = bool(exceeded_metrics)
        is_dec_warned = bool(warned_metrics)
        any_dec_missing = bool(missing_dec_metrics)
        any_dec_unmeasurable = bool(unmeasurable_dec_metrics)
        dec_diag = {
            "regressed": is_dec_regressed,
            "warned": is_dec_warned,
            "exceeded_metrics": exceeded_metrics,
            "warned_metrics": warned_metrics,
            "missing_baseline_metrics": missing_dec_metrics,
            "unmeasurable_metrics": unmeasurable_dec_metrics,
            "metrics": dec_metrics,
        }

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
                "task_set_mismatch": bool(cell_task_mismatch),
                "degenerate_interval": is_degenerate_interval,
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
        pass_regressed = bool(drop_ci_lo > max_drop + eps)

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
            for metric, max_inc in active_thresholds.items():
                mode = "relative" if metric in RELATIVE_METRIC_KEYS else "absolute"
                bm = (base_m_map.get(metric)
                      if isinstance(base_m_map, dict) else None)
                cm = (cur_m_map.get(metric)
                      if isinstance(cur_m_map, dict) else None)
                b_mean = _finite_number(bm.get("mean")) if isinstance(bm, dict) else None
                b_lo = _finite_number(bm.get("lo")) if isinstance(bm, dict) else None
                b_hi = _finite_number(bm.get("hi")) if isinstance(bm, dict) else None
                c_mean = _finite_number(cm.get("mean")) if isinstance(cm, dict) else None
                c_lo = _finite_number(cm.get("lo")) if isinstance(cm, dict) else None
                c_hi = _finite_number(cm.get("hi")) if isinstance(cm, dict) else None

                if b_mean is None:
                    any_metric_missing = True
                    missing_baseline_metrics.append({"cell": key, "metric": metric})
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
                    unmeasurable_metrics.append({"cell": key, "metric": metric})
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
                    regressed_metrics.append({"cell": key, "metric": metric})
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

        is_regressed = pass_regressed or any_metric_regressed
        if n_unserved > 0:
            status = "unserved"
        elif is_regressed:
            status = "regressed"
            if pass_regressed:
                regressed.append(key)
        elif is_dec_regressed:
            status = "decoding_regressed"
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
        elif is_degenerate_interval or cell_degeneracy_failed:
            status = "degenerate_interval"
        elif cell_shrunk_sample:
            status = "shrunk_sample_size"
        else:
            status = "pass"

        entry = {
            "status": status,
            "regressed": is_regressed,
            "pass_rate_regressed": pass_regressed,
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
            "task_set_mismatch": bool(cell_task_mismatch),
            "degenerate_interval": is_degenerate_interval,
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
    if not cur_cells:
        failure_reasons.append("no_cells")
    if unserved:
        failure_reasons.append("unserved_episodes")
    if has_drift and not allow_drift:
        failure_reasons.append("protocol_drift")
    if missing_baseline:
        failure_reasons.append("missing_baseline_cells")
    waive_missing_cells = bool(allow_partial_cells or allow_dropped_cells)
    if missing_candidate_cells and not waive_missing_cells:
        failure_reasons.append("missing_candidate_cells")
        failure_reasons.append("dropped_baseline_cells")
    if task_set_mismatches:
        failure_reasons.append("task_set_mismatch")
    if dropped_tasks:
        failure_reasons.append("dropped_tasks")
    if insufficient_repeats:
        failure_reasons.append("insufficient_repeats")
    if shrunk_sample_cells:
        failure_reasons.append("shrunk_sample_size")
    if degenerate_intervals:
        failure_reasons.append("degenerate_interval")
    if failed_degenerate_cells:
        failure_reasons.append("degenerate_intervals")
    if unmeasurable:
        failure_reasons.append("unmeasurable_cells")
    if missing_baseline_metrics:
        failure_reasons.append("missing_baseline_metrics")
    if unmeasurable_metrics:
        failure_reasons.append("unmeasurable_metrics")
    if missing_baseline_decoding:
        failure_reasons.append("missing_baseline_decoding_telemetry")
    if unmeasurable_decoding:
        failure_reasons.append("unmeasurable_decoding_telemetry")
    if regressed:
        failure_reasons.append("regression")
    if regressed_metrics:
        failure_reasons.append("metric_regression")
    if decoding_regressed:
        failure_reasons.append("tool_call_decoding_regression")
    if starved_exceeded_cells:
        failure_reasons.append("excessive_starvation")
    for reason in ergonomics_gate.get("failure_reasons") or []:
        failure_reasons.append(reason)

    result = {
        "passed": len(failure_reasons) == 0,
        "max_drop": float(max_drop),
        "max_starved_fraction": max_starved_frac,
        "metric_thresholds": active_thresholds,
        "allow_drift": bool(allow_drift),
        "allow_partial_cells": waive_missing_cells,
        "partial_cells_allowed": waive_missing_cells,
        "allow_dropped_cells": waive_missing_cells,
        "dropped_cells_allowed": waive_missing_cells and bool(dropped_baseline_cells),
        "strict_degeneracy": bool(strict_degeneracy),
        "tool_call_thresholds": {
            "max_malformed_rate_increase": thresholds["malformed"],
            "max_fallback_rate_increase": thresholds["fallback"],
            "max_repair_rate_increase": thresholds["repair"],
        },
        "failure_reasons": failure_reasons,
        "unserved_cells": unserved,
        "starved_exceeded_cells": starved_exceeded_cells,
        "protocol_drift": {
            "contrast": contrast_drifts,
            "baseline": baseline_drifts,
        },
        "protocol_drift_allowed": bool(allow_drift) and has_drift,
        "missing_baseline_cells": missing_baseline,
        "missing_candidate_cells": missing_candidate_cells,
        "dropped_baseline_cells": dropped_baseline_cells,
        "task_set_mismatches": task_set_mismatches,
        "dropped_tasks": dropped_tasks,
        "insufficient_repeats": insufficient_repeats,
        "insufficient_repeat_cells": insufficient_repeat_cells,
        "shrunk_sample_cells": shrunk_sample_cells,
        "degenerate_intervals": degenerate_intervals,
        "degenerate_cells": degenerate_cells,
        "failed_degenerate_cells": failed_degenerate_cells,
        "unmeasurable_cells": unmeasurable,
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
    return result


def _fmt_rate_delta(metric):
    b = metric.get("baseline_rate")
    c = metric.get("current_rate")
    inc = metric.get("increase")
    mx = metric.get("max_increase")
    b_s = f"{100 * b:.1f}%" if b is not None else "n/a"
    c_s = f"{100 * c:.1f}%" if c is not None else "n/a"
    i_s = f"{100 * inc:+.1f}%" if inc is not None else "n/a"
    if mx is not None:
        return f"{b_s}->{c_s} ({i_s}, max {100 * mx:+.1f}%)"
    return f"{b_s}->{c_s} ({i_s})"


def _fmt_metric_val(metric, val):
    if val is None:
        return "n/a"
    if metric in ("prompt_tokens", "output_tokens"):
        return f"{val:,.1f}"
    if metric == "wall_s":
        return f"{val:.2f}s"
    return f"{val:.3f}"


def _print_regression_gate(gate):
    """Print human-readable regression gate table and verdict."""
    print(f"\n## Regression gate  (max_drop={100 * gate['max_drop']:.1f}%)\n")
    print(f"{'cell':<46} {'base':>6} {'curr [95% CI]':<24} {'drop':>7}  status")
    print("-" * 102)
    for key, c in gate["cells"].items():
        base_s = (f"{100 * c['baseline_mean']:5.1f}%"
                  if c.get("baseline_mean") is not None else "   n/a")
        if c.get("current_mean") is not None and c.get("current_lo") is not None:
            curr_s = _fmt_ci((c["current_mean"], c["current_lo"], c["current_hi"]))
        else:
            curr_s = "n/a"
        drop_s = (f"{100 * c['drop']:+6.1f}%"
                  if c.get("drop") is not None else "    n/a")
        print(f"{key:<46} {base_s:>6} {curr_s:<24} {drop_s:>7}  {c['status'].upper()}")
        for metric, m in (c.get("metrics") or {}).items():
            mb = _fmt_metric_val(metric, m.get("baseline_mean"))
            if m.get("current_mean") is not None and m.get("current_lo") is not None:
                mc = (f"{_fmt_metric_val(metric, m['current_mean'])} "
                      f"[{_fmt_metric_val(metric, m['current_lo'])}, "
                      f"{_fmt_metric_val(metric, m['current_hi'])}]")
            else:
                mc = "n/a"
            if m.get("mode") == "relative":
                lim = f"+{100 * m['max_increase']:.1f}%"
            else:
                lim = f"+{m['max_increase']:.3f}"
            print(f"    metric {metric:<16} base={mb:<10} curr={mc:<32} "
                  f"limit={lim:<8} {m['status'].upper()}")
    if gate["unserved_cells"]:
        total = sum(gate["unserved_cells"].values())
        print(f"\n  INFRASTRUCTURE FAILURE: {total} unserved episode(s) across "
              f"{len(gate['unserved_cells'])} cell(s) (provider refusal, not a "
              f"measured pass-rate drop): "
              + ", ".join(f"{k}={n}" for k, n in sorted(gate["unserved_cells"].items())))
    if gate["protocol_drift"]["contrast"] or gate["protocol_drift"]["baseline"]:
        tag = "WAIVED (--allow-drift)" if gate["protocol_drift_allowed"] else "BLOCKED"
        print(f"\n  PROTOCOL DRIFT ({tag}):")
        for item in gate["protocol_drift"]["contrast"]:
            print(f"    contrast {item['contrast']}: {', '.join(item['keys'])}")
        for item in gate["protocol_drift"]["baseline"]:
            print(f"    baseline vs current {item['cell']}: {', '.join(item['keys'])}")
    if gate["missing_baseline_cells"]:
        print("\n  MISSING BASELINE CELLS: "
              + ", ".join(gate["missing_baseline_cells"]))
    missing_cells = gate.get("missing_candidate_cells") or gate.get("dropped_baseline_cells")
    if missing_cells:
        tag = (" (WAIVED --allow-partial-cells)"
               if (gate.get("partial_cells_allowed") or gate.get("dropped_cells_allowed"))
               else " (BLOCKED)")
        print(f"\n  MISSING CANDIDATE CELLS / DROPPED BASELINE CELLS{tag}: "
              + ", ".join(missing_cells))
    if gate.get("task_set_mismatches"):
        print("\n  TASK SET MISMATCH:")
        for item in gate["task_set_mismatches"]:
            parts = []
            if item.get("missing_tasks"):
                parts.append("missing=" + ",".join(item["missing_tasks"]))
            if item.get("underrepresented_tasks"):
                parts.append(
                    "underrepresented=" + ",".join(
                        f"{t['task']}({t['actual_n']}/{t['expected_n']})"
                        for t in item["underrepresented_tasks"]
                    )
                )
            print(f"    {item['cell']}: {'; '.join(parts)}")
    if gate.get("insufficient_repeats"):
        print("\n  INSUFFICIENT REPEATS: "
              + ", ".join(
                  f"{x['cell']}({x['current_n_repeats']}<{x['baseline_n_repeats']})"
                  for x in gate["insufficient_repeats"]
              ))
    if gate.get("shrunk_sample_cells"):
        parts = []
        for key in gate["shrunk_sample_cells"]:
            c = gate["cells"].get(key) or {}
            parts.append(
                f"{key} (cur_usable={c.get('n_usable')}, base_usable={c.get('baseline_n_usable')})"
            )
        print("\n  SHRUNK SAMPLE SIZE: " + ", ".join(parts))
    if gate.get("degenerate_intervals"):
        print("\n  DEGENERATE INTERVALS:")
        for item in gate["degenerate_intervals"]:
            print(f"    {item['cell']} (n_repeats={item['n_repeats']}): {item['reason']}")
    elif gate.get("degenerate_cells"):
        tag = "BLOCKED" if gate.get("failed_degenerate_cells") else "MATCHED BASELINE"
        print(f"\n  DEGENERATE INTERVALS ({tag}):")
        for key in gate["degenerate_cells"]:
            c = gate["cells"].get(key) or {}
            why = c.get("degenerate_interval_reason") or "zero-width interval"
            state = ("NEWLY DEGENERATE" if c.get("newly_degenerate")
                     else "STRICT" if c.get("degeneracy_failed")
                     else "matched baseline")
            print(f"    {key} [{state}]: {why}")
    if gate["unmeasurable_cells"]:
        print("\n  UNMEASURABLE CELLS: "
              + ", ".join(gate["unmeasurable_cells"]))
    if gate.get("missing_baseline_metrics"):
        print("\n  MISSING BASELINE METRICS: "
              + ", ".join(f"{x['cell']}:{x['metric']}"
                          for x in gate["missing_baseline_metrics"]))
    if gate.get("unmeasurable_metrics"):
        print("\n  UNMEASURABLE METRICS: "
              + ", ".join(f"{x['cell']}:{x['metric']}"
                          for x in gate["unmeasurable_metrics"]))
    if gate["regressed_cells"]:
        print("\n  PASS-RATE REGRESSED CELLS: " + ", ".join(gate["regressed_cells"]))
    if gate.get("regressed_metrics"):
        print("\n  REGRESSED METRICS: "
              + ", ".join(f"{x['cell']}:{x['metric']}"
                          for x in gate["regressed_metrics"]))
    if gate.get("missing_baseline_decoding"):
        print("\n  MISSING BASELINE DECODING TELEMETRY: "
              + ", ".join(f"{x['cell']}:{x['metric']}"
                          for x in gate["missing_baseline_decoding"]))
    if gate.get("unmeasurable_decoding"):
        print("\n  UNMEASURABLE DECODING TELEMETRY: "
              + ", ".join(f"{x['cell']}:{x['metric']}"
                          for x in gate["unmeasurable_decoding"]))
    if gate.get("decoding_regressed_cells"):
        print("\n  TOOL-CALL DECODING REGRESSED CELLS:")
        for key in gate["decoding_regressed_cells"]:
            dec = (gate["cells"].get(key) or {}).get("tool_call_decoding") or {}
            metrics = dec.get("metrics") or {}
            parts = [
                f"{m}={_fmt_rate_delta(metrics[m])}"
                for m in dec.get("exceeded_metrics") or []
                if m in metrics
            ]
            print(f"    {key}: {', '.join(parts)}")
    if gate.get("decoding_warned_cells"):
        print("\n  TOOL-CALL DECODING WARNINGS (warn-only, no threshold set):")
        for key in gate["decoding_warned_cells"]:
            dec = (gate["cells"].get(key) or {}).get("tool_call_decoding") or {}
            metrics = dec.get("metrics") or {}
            parts = [
                f"{m}={_fmt_rate_delta(metrics[m])}"
                for m in dec.get("warned_metrics") or []
                if m in metrics
            ]
            print(f"    {key}: {', '.join(parts)}")
    if gate.get("starved_exceeded_cells"):
        lim = gate.get("max_starved_fraction")
        lim_s = f"{100 * lim:.1f}%" if lim is not None else "n/a"
        parts = []
        for key in gate["starved_exceeded_cells"]:
            c = gate["cells"].get(key) or {}
            frac = c.get("starved_fraction")
            frac_s = f"{100 * frac:.1f}%" if frac is not None else "n/a"
            parts.append(f"{key}={frac_s} (n_starved={c.get('n_starved', 0)})")
        print(f"\n  EXCESSIVE STARVATION (limit {lim_s}): " + ", ".join(parts))
    erg_gate = gate.get("ergonomics") or {}
    if erg_gate.get("status") not in (None, "not_configured"):
        print(f"\n  ERGONOMICS GATE ({erg_gate['status'].upper()}, "
              f"mode={erg_gate.get('mode') or 'unknown'}):")
        if erg_gate.get("mode") == "missing_baseline":
            print("    missing ergonomics baseline or paired comparison block")
        elif erg_gate.get("mode") == "missing_report":
            print("    --ergonomics-baseline supplied without an ergonomics report")
        for metric, m in (erg_gate.get("metrics") or {}).items():
            dm = m.get("delta_mean")
            lo = m.get("delta_ci_lo")
            hi = m.get("delta_ci_hi")
            tol = m.get("max_delta", 0.0)
            tol_s = f" (tol {tol:+.4f})" if tol else ""
            if dm is not None and lo is not None and hi is not None:
                print(f"    {metric:<30} delta={dm:+.4f}  95% CI [{lo:+.4f}, {hi:+.4f}]{tol_s}  "
                      f"{m['status'].upper()}")
            else:
                print(f"    {metric:<30} delta=n/a  {m['status'].upper()}")
    verdict = "PASS" if gate["passed"] else f"FAIL ({', '.join(gate['failure_reasons'])})"
    print(f"\n  verdict: {verdict}")


def _refuse(err):
    """Print a cell-assembly refusal and exit 2. Never returns."""
    print("\n## REFUSED: these directories cannot be assembled into cells\n",
          file=sys.stderr)
    shown = err.problems[:20]
    for prob in shown:
        print(f"  - {prob}", file=sys.stderr)
    if len(err.problems) > len(shown):
        print(f"  ... and {len(err.problems) - len(shown)} more "
              f"({len(err.problems)} conflicts total)", file=sys.stderr)
    print("\nNarrow the selection with --tag, or pool only tags that agree.\n"
          "--allow-drift overrides a protocol mismatch and stamps the report.",
          file=sys.stderr)
    raise SystemExit(2)


def main():
    # The report is UTF-8 ("Δ", "−", "≥"). A Windows console's code page,
    # cp1252, has none of them, and the first delta section raised
    # UnicodeEncodeError there before --json-out was written.
    for stream in (sys.stdout, sys.stderr):
        stream.reconfigure(encoding="utf-8")
    ap = argparse.ArgumentParser()
    ap.add_argument("filter", nargs="?", default=None,
                    help="substring of the results directory name")
    ap.add_argument("--tag", default="",
                    help="only directories ending in __TAG. Comma-separate to "
                         "pool several tags into one cell (e.g. hard,hard-ext); "
                         "the merge is refused unless the tags agree on config "
                         "and protocol and hold disjoint repeats.")
    ap.add_argument("--allow-drift", action="store_true",
                    help="pool tags whose protocol blocks disagree. Recorded in "
                         "the report as protocol_drift_allowed -- a drifted pool "
                         "must never read as a clean one.")
    ap.add_argument("--json-out", default="",
                    help="write the stats report as JSON. Writes that file and "
                         "nothing else -- figures are a separate, explicit "
                         "request (--figures).")
    ap.add_argument("--figures", default="", metavar="DIR",
                    help="ALSO render the SVG figures into DIR. Off by "
                         "default: this used to run on every --json-out and "
                         "overwrite the committed paper/figures from whatever "
                         "filtered or exploratory selection happened to be in "
                         "hand. DIR is overwritten in place, and a failure "
                         "here is an error, not a printed shrug.")
    ap.add_argument("--coverage-trials", type=int, default=5000, metavar="N",
                    help="Monte-Carlo trials for the interval-coverage audit "
                         "(default 5000). Raise for a tighter measurement.")
    ap.add_argument("--no-coverage-audit", action="store_true",
                    help="skip measuring what the 95%% intervals actually "
                         "cover. The report still carries the coverage block, "
                         "marked skipped -- an unmeasured interval must not "
                         "read like a measured one.")
    ap.add_argument("--exclude", action="append", default=[], metavar="SUBSTR",
                    help="skip result directories containing SUBSTR; repeatable. "
                         "An arm excluded from a reported grid must be declared in "
                         "the writeup -- silently dropping one is how a capped "
                         "sample gets presented as complete coverage.")
    ap.add_argument("--reference-config", default="full", metavar="CONFIG",
                    help="reference config name for paired deltas, contrast "
                         "validation, and protocol-drift checks (default: "
                         "'full'). Pass e.g. 'manvi' when comparing imported "
                         "external-agent cells against Manvi.")
    ap.add_argument("--baseline", default="", metavar="PATH",
                    help="compare per-cell pass rates and weighted bootstrap CIs "
                         "against a committed compare.py JSON report; records "
                         "results under the top-level `regression_gate` section.")
    ap.add_argument("--max-drop", type=float, default=0.0, metavar="FLOAT",
                    help="maximum allowed pass-rate drop (fraction in [0.0, 1.0], "
                         "default 0.0) before a statistically confirmed drop fails "
                         "the regression gate.")
    ap.add_argument("--max-prompt-tokens-increase", type=float, default=None,
                    metavar="FLOAT",
                    help="maximum allowed relative fractional increase in mean "
                         "prompt_tokens per episode (>= 0.0, e.g. 0.15 for +15%%).")
    ap.add_argument("--max-output-tokens-increase", type=float, default=None,
                    metavar="FLOAT",
                    help="maximum allowed relative fractional increase in mean "
                         "output_tokens per episode (>= 0.0, e.g. 0.15 for +15%%).")
    ap.add_argument("--max-wall-s-increase", type=float, default=None,
                    metavar="FLOAT",
                    help="maximum allowed relative fractional increase in mean "
                         "wall_s per episode (>= 0.0, e.g. 0.25 for +25%%).")
    ap.add_argument("--max-wall-s-abs", type=float, default=0.0,
                    metavar="FLOAT",
                    help="minimum absolute wall_s increase tolerance in seconds "
                         "(>= 0.0, default 0.0) applied as a floor alongside "
                         "--max-wall-s-increase for fast sub-second replay runs.")
    ap.add_argument("--max-tool-errors-increase", type=float, default=None,
                    metavar="FLOAT",
                    help="maximum allowed absolute increase in mean tool_errors "
                         "per episode (>= 0.0, e.g. 0.0 or 0.1).")
    ap.add_argument("--max-malformed-rate-increase", type=float, default=None,
                    metavar="FLOAT",
                    help="opt-in maximum allowed increase in per-call malformed "
                         "tool-call rate relative to baseline (fraction in [0.0, 1.0]). "
                         "When unset, increases are warn-only.")
    ap.add_argument("--max-fallback-rate-increase", type=float, default=None,
                    metavar="FLOAT",
                    help="opt-in maximum allowed increase in per-call fallback-parse "
                         "rate relative to baseline (fraction in [0.0, 1.0]). "
                         "When unset, increases are warn-only.")
    ap.add_argument("--max-repair-rate-increase", type=float, default=None,
                    metavar="FLOAT",
                    help="opt-in maximum allowed increase in per-call argument-repair "
                         "rate relative to baseline (fraction in [0.0, 1.0]). "
                         "When unset, increases are warn-only.")
    ap.add_argument("--max-starved-fraction", type=float, default=None,
                    metavar="FLOAT",
                    help="optional maximum allowed fraction of starved episodes per "
                         "cell (fraction in [0.0, 1.0]) before the regression gate "
                         "fails closed with excessive_starvation.")
    ap.add_argument("--allow-partial-cells", action="store_true",
                    help="allow a candidate sweep that omits one or more baseline "
                         "cells (e.g. targeted local single-cell runs). Recorded in "
                         "regression_gate as partial_cells_allowed.")
    ap.add_argument("--allow-dropped-cells", action="store_true",
                    help="alias for --allow-partial-cells: waive baseline cells "
                         "absent from the current run in the regression gate.")
    ap.add_argument("--strict-degeneracy", action="store_true",
                    help="fail the regression gate on any degenerate cell interval, "
                         "even when the baseline cell was also degenerate.")
    ap.add_argument("--fail-on-regression", action="store_true",
                    help="exit 1 when the regression gate fails (confirmed drop "
                         "beyond --max-drop, metric or tool-call decoding increase "
                         "beyond configured thresholds, n_unserved > 0, protocol "
                         "drift without --allow-drift, missing or dropped baseline "
                         "cells/tasks/metrics, insufficient repeats, shrunk usable "
                         "sample size, degenerate intervals, ergonomics regression, "
                         "or empty results). Requires --baseline.")
    ap.add_argument("--ergonomics-cli", default="", metavar="PATH",
                    help="optional path to unified ergonomics CLI binary to score raw transcripts.")
    ap.add_argument("--ergonomics-dir", default="", metavar="DIR",
                    help="raw transcript directory to score in-repo or with --ergonomics-cli.")
    ap.add_argument("--ergonomics-baseline", default="", metavar="PATH",
                    help="optional committed ergonomics.v1 JSON baseline report to gate "
                         "transcript ergonomics metrics inside the regression gate.")
    ap.add_argument("--ergonomics-baseline-dir", default="", metavar="DIR",
                    help="baseline transcript directory for paired ergonomics A/B comparison.")
    ap.add_argument("--ergonomics-candidate-dir", default="", metavar="DIR",
                    help="candidate transcript directory for paired ergonomics A/B comparison.")
    ap.add_argument("--ergonomics-baseline-arm", default="", metavar="ARM",
                    help="baseline arm label within --ergonomics-dir for paired comparison.")
    ap.add_argument("--ergonomics-candidate-arm", default="", metavar="ARM",
                    help="candidate arm label within --ergonomics-dir for paired comparison.")
    ap.add_argument("--ergonomics-baseline-json", default="", metavar="PATH",
                    help="committed ergonomics.v1 baseline JSON to compare paired against "
                         "transcripts scored in-repo or with --ergonomics-cli from --ergonomics-dir.")
    ap.add_argument("--ergonomics-json", default="", metavar="PATH",
                    help="optional precomputed ergonomics JSON report to merge into report['ergonomics'].")
    ap.add_argument("--ergonomics-timeout", type=float, default=600.0, metavar="SECONDS",
                    help="wall-clock bound on --ergonomics-cli (default 600); a timeout or non-zero exit fails the run.")
    ap.add_argument("--require-ergonomics", action="store_true",
                    help="fail the regression gate closed (missing_ergonomics_baseline) "
                         "unless a paired ergonomics comparison is loaded and passes.")
    ap.add_argument("--max-calls-to-first-useful-increase", type=float, default=None,
                    metavar="FLOAT",
                    help="optional maximum allowed paired delta increase in "
                         "calls_to_first_useful_answer (default 0.0 when gated).")
    ap.add_argument("--max-wrong-tool-rate-increase", type=float, default=None,
                    metavar="FLOAT",
                    help="optional maximum allowed paired delta increase in "
                         "wrong_tool_rate in [0.0, 1.0] (default 0.0 when gated).")
    ap.add_argument("--max-grep-fallback-rate-increase", type=float, default=None,
                    metavar="FLOAT",
                    help="optional maximum allowed paired delta increase in "
                         "grep_fallback_rate in [0.0, 1.0] (default 0.0 when gated).")
    ap.add_argument("--max-tool-output-tokens-increase", type=float, default=None,
                    metavar="FLOAT",
                    help="optional maximum allowed paired delta increase in "
                         "tool_output_tokens (default 0.0 when gated).")
    ap.add_argument("--fail-on-noise-floor", action="store_true",
                    help="exit 1 when any DevMap lift comparison fails the "
                         "identical-repeat noise-floor gate.")
    args = ap.parse_args()
    ref_cfg = (args.reference_config or "").strip()
    if not ref_cfg:
        print("--reference-config must be a non-empty config name",
              file=sys.stderr)
        raise SystemExit(2)
    if not math.isfinite(args.max_drop) or not (0.0 <= args.max_drop <= 1.0):
        print("--max-drop must be a finite number in [0.0, 1.0]", file=sys.stderr)
        raise SystemExit(2)
    metric_thresholds = {}
    for flag, metric, val in (
        ("--max-prompt-tokens-increase", "prompt_tokens", args.max_prompt_tokens_increase),
        ("--max-output-tokens-increase", "output_tokens", args.max_output_tokens_increase),
        ("--max-wall-s-increase", "wall_s", args.max_wall_s_increase),
        ("--max-tool-errors-increase", "tool_errors", args.max_tool_errors_increase),
    ):
        if val is not None:
            if not math.isfinite(val) or val < 0.0:
                print(f"{flag} must be a finite number >= 0.0", file=sys.stderr)
                raise SystemExit(2)
            metric_thresholds[metric] = val
    if not math.isfinite(args.max_wall_s_abs) or args.max_wall_s_abs < 0.0:
        print("--max-wall-s-abs must be a finite number >= 0.0", file=sys.stderr)
        raise SystemExit(2)
    for flag_name, flag_val in (
        ("--max-malformed-rate-increase", args.max_malformed_rate_increase),
        ("--max-fallback-rate-increase", args.max_fallback_rate_increase),
        ("--max-repair-rate-increase", args.max_repair_rate_increase),
        ("--max-starved-fraction", args.max_starved_fraction),
    ):
        if flag_val is not None and (not math.isfinite(flag_val) or not (0.0 <= flag_val <= 1.0)):
            print(f"{flag_name} must be a finite number in [0.0, 1.0]", file=sys.stderr)
            raise SystemExit(2)
    ergonomics_thresholds = {}
    for flag, metric, val, upper in (
        ("--max-calls-to-first-useful-increase", "calls_to_first_useful_answer",
         args.max_calls_to_first_useful_increase, None),
        ("--max-wrong-tool-rate-increase", "wrong_tool_rate",
         args.max_wrong_tool_rate_increase, 1.0),
        ("--max-grep-fallback-rate-increase", "grep_fallback_rate",
         args.max_grep_fallback_rate_increase, 1.0),
        ("--max-tool-output-tokens-increase", "tool_output_tokens",
         args.max_tool_output_tokens_increase, None),
    ):
        if val is not None:
            if not math.isfinite(val) or val < 0.0 or (upper is not None and val > upper):
                bound = f"[0.0, {upper}]" if upper is not None else ">= 0.0"
                print(f"{flag} must be a finite number {bound}", file=sys.stderr)
                raise SystemExit(2)
            ergonomics_thresholds[metric] = val
    if args.fail_on_regression and not args.baseline:
        print("--fail-on-regression requires --baseline <path>", file=sys.stderr)
        raise SystemExit(2)
    if args.ergonomics_baseline and not args.baseline:
        print("--ergonomics-baseline requires --baseline <path>", file=sys.stderr)
        raise SystemExit(2)
    baseline = None
    if args.baseline:
        try:
            baseline = load_baseline(args.baseline)
        except ValueError as e:
            print(f"error: {e}", file=sys.stderr)
            raise SystemExit(2)
    ergonomics_baseline = None
    if args.ergonomics_baseline:
        try:
            ergonomics_baseline = load_ergonomics_baseline(args.ergonomics_baseline)
        except ValueError as e:
            print(f"error: {e}", file=sys.stderr)
            raise SystemExit(2)
    tags = tuple(t.strip() for t in args.tag.split(",") if t.strip())
    try:
        runs = load(args.filter, tags, tuple(args.exclude))
    except CellMergeError as e:
        _refuse(e)
    if not runs:
        print("no results yet")
        if args.fail_on_regression:
            print("error: regression gate failed: no results found",
                  file=sys.stderr)
            raise SystemExit(1)
        return
    tasks = OrderedDict()
    for r in runs:
        for row in r["rows"]:
            tasks.setdefault(row["task"], None)

    labels = [short(r) for r in runs]
    w = max(len(l) for l in labels) + 2
    print("(cell shows verdict and step count)\n")
    print(f"{'task':<24}" + "".join(f"{l:<{w}}" for l in labels))
    print("-" * (24 + w * len(labels)))
    for t in tasks:
        line = f"{t:<24}"
        for r in runs:
            rows = [x for x in r["rows"] if x["task"] == t]
            if not rows:
                cell = "-"
            else:
                p = sum(1 for x in rows if x.get("passed"))
                cell = ("PASS" if p == len(rows) else
                        "fail" if p == 0 else f"{p}/{len(rows)}")
                st = rows[0].get("steps")
                cell += f" ({st})" if st is not None else ""
            line += f"{cell:<{w}}"
        print(line)
    print("-" * (24 + w * len(labels)))
    run_tels = [
        None if any("tool_call_telemetry" in row and row["tool_call_telemetry"] is None
                    for row in r.get("rows", []))
        else aggregate_tool_call_telemetry(r.get("rows", []))
        for r in runs
    ]
    for key, fmt in (("pass_rate", "{:.1f}%"), ("wall_s", "{:.0f}s"),
                     ("prompt_tokens", "{:,}"), ("output_tokens", "{:,}"),
                     ("tool_errors", "{:,}"),
                     ("malformed_calls", "{:,}"),
                     ("fallback_parses", "{:,}"),
                     ("arguments_repaired", "{:,}")):
        line = f"{key:<24}"
        for r, tel in zip(runs, run_tels):
            if key in ("malformed_calls", "fallback_parses", "arguments_repaired"):
                v = tel.get(key, 0) if isinstance(tel, dict) else None
            else:
                v = r.get(key)
                if key not in r and key in ("prompt_tokens", "tool_errors"):
                    rows_list = r.get("rows", [])
                    if any(key in row and row[key] is None for row in rows_list):
                        v = None
                    else:
                        v = sum(row.get(key, 0) or 0 for row in rows_list)
            line += f"{(fmt.format(v) if isinstance(v, (int, float)) else 'n/a'):<{w}}"
        print(line)
    print()
    for r in runs:
        stops = {}
        for row in r["rows"]:
            stops[row.get("stop_reason", "?")] = stops.get(row.get("stop_reason", "?"), 0) + 1
        n_rows = sum(stops.values())
        fin = stops.get("finished", 0)
        # The gate can only fire on a `finish`, so this rate bounds how much of
        # `verifygate` was ever exercised in this cell.
        rate = f"  finish_rate={100.0 * fin / n_rows:.0f}%" if n_rows else ""
        print(f"{short(r):<42} {r.get('passed', '?')}/{r.get('n', '?')}  "
              f"stop_reasons={stops}{rate}")

    if args.coverage_trials <= 0:
        print("--coverage-trials must be positive", file=sys.stderr)
        raise SystemExit(2)
    try:
        report = stats_report(
            runs, allow_drift=args.allow_drift,
            coverage_trials=args.coverage_trials,
            coverage_skip_reason=("--no-coverage-audit was passed"
                                  if args.no_coverage_audit else None),
            reference_config=ref_cfg)
    except CellMergeError as e:
        _refuse(e)
    try:
        ergonomics = load_ergonomics_report(
            ergonomics_cli=args.ergonomics_cli,
            ergonomics_dir=args.ergonomics_dir,
            ergonomics_json=args.ergonomics_json,
            timeout_s=args.ergonomics_timeout,
            ergonomics_baseline_dir=args.ergonomics_baseline_dir,
            ergonomics_candidate_dir=args.ergonomics_candidate_dir,
            ergonomics_baseline_arm=args.ergonomics_baseline_arm,
            ergonomics_candidate_arm=args.ergonomics_candidate_arm,
            ergonomics_baseline_json=args.ergonomics_baseline_json,
        )
    except ErgonomicsError as e:
        raise SystemExit(f"error: {e}")
    if ergonomics is not None:
        report["ergonomics"] = ergonomics
        _print_ergonomics_summary(ergonomics)
    gate = None
    if baseline is not None:
        gate = evaluate_regression_gate(
            report, baseline, max_drop=args.max_drop,
            allow_drift=args.allow_drift,
            allow_partial_cells=args.allow_partial_cells,
            metric_thresholds=metric_thresholds,
            wall_s_abs_tolerance=args.max_wall_s_abs,
            max_malformed_rate_increase=args.max_malformed_rate_increase,
            max_fallback_rate_increase=args.max_fallback_rate_increase,
            max_repair_rate_increase=args.max_repair_rate_increase,
            max_starved_fraction=args.max_starved_fraction,
            allow_dropped_cells=args.allow_dropped_cells,
            strict_degeneracy=args.strict_degeneracy,
            ergonomics=ergonomics,
            ergonomics_baseline=ergonomics_baseline,
            require_ergonomics=args.require_ergonomics,
            ergonomics_thresholds=ergonomics_thresholds)
        report["regression_gate"] = gate
        _print_regression_gate(gate)
    if args.json_out:
        write_report(report, args.json_out)
        print(f"\nwrote {args.json_out}")
    if args.figures:
        # Explicit, loud, and not wrapped in a try: a figure that failed to
        # render must not leave the previous one in place looking current.
        from figures import from_report
        outdir = os.path.abspath(args.figures)
        if outdir == os.path.abspath(os.path.join(HERE, "paper", "figures")):
            print(f"\n## overwriting the COMMITTED paper figures in {outdir}\n")
        else:
            print(f"\n## rendering figures into {outdir}\n")
        from_report(report, outdir,
                    source=os.path.basename(args.json_out) or None)
    if args.fail_on_regression and gate is not None and not gate["passed"]:
        if gate["unserved_cells"]:
            total = sum(gate["unserved_cells"].values())
            print(f"error: infrastructure failure — {total} unserved episode(s) "
                  f"were refused by the provider ({gate['unserved_cells']}); "
                  f"re-run once serving recovers", file=sys.stderr)
        else:
            print("error: regression gate failed ("
                  + ", ".join(gate["failure_reasons"]) + ")", file=sys.stderr)
        raise SystemExit(1)
    if args.fail_on_noise_floor:
        lift = report.get("devmap_lift") or {}
        failed_models = [
            f"{m} ({','.join(v['noise_floor_gate']['reasons'])})"
            for m, v in lift.items()
            if not v["noise_floor_gate"]["passed"]
        ]
        if failed_models:
            print("error: DevMap identical-repeat noise-floor gate failed: "
                  + "; ".join(failed_models), file=sys.stderr)
            raise SystemExit(1)


def _print_ergonomics_summary(erg):
    s = erg.get("summary") or {}
    print(f"\n## Transcript ergonomics (schema={erg.get('schema_version', '?')}, "
          f"n={s.get('n_runs', 0)}, bad_lines={s.get('total_bad_lines', 0)})\n")
    for key in ("calls_to_first_useful_answer", "wrong_tool_rate",
                "grep_fallback_rate", "tool_output_tokens"):
        m = s.get(key) or {}
        ci = m.get("ci95") or [0.0, 0.0]
        print(f"  {key:<30} mean={m.get('mean', 0.0):.4f}  median={m.get('median', 0.0):.4f}  "
              f"95% CI [{ci[0]:.4f}, {ci[1]:.4f}]")
    cmp_block = erg.get("comparison")
    if isinstance(cmp_block, dict) and cmp_block:
        mode = "paired" if cmp_block.get("paired") else "unpaired"
        cand = cmp_block.get("candidate_label", "candidate")
        base = cmp_block.get("baseline_label", "baseline")
        n_pairs = cmp_block.get("n_pairs", 0)
        print(f"\n### Ergonomics comparison: {cand} minus {base} ({mode}, n={n_pairs})\n")
        for key in ("calls_to_first_useful_answer", "wrong_tool_rate",
                    "grep_fallback_rate", "tool_output_tokens"):
            d = cmp_block.get(key) or {}
            ci = d.get("ci95") or [0.0, 0.0]
            direction = d.get("direction", "inconclusive")
            crosses = d.get("crosses_zero", True)
            print(f"  {key:<30} delta_mean={d.get('mean', 0.0):+.4f}  "
                  f"delta_median={d.get('median', 0.0):+.4f}  "
                  f"95% CI [{ci[0]:+.4f}, {ci[1]:+.4f}]  "
                  f"crosses_zero={crosses}  verdict={direction}")


if __name__ == "__main__":
    main()
