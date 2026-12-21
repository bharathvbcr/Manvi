"""Unit tests for bench/mh/gate.py (coverage, degeneracy, profiles, ergonomics)."""
import copy
import json
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import compare as cmp_mod  # noqa: E402
from mh import gate as gate_mod  # noqa: E402
from mh.checks import FAIL, PASS, check  # noqa: E402


def _make_report(
    cells=None,
    per_task=None,
    degenerate_intervals=None,
):
    if cells is None:
        cells = {
            "m|full": {
                "n_repeats": 3,
                "n": 12,
                "n_usable": 12,
                "n_starved": 0,
                "n_unserved": 0,
                "mean": 0.75,
                "lo": 0.50,
                "hi": 1.0,
            },
            "m|baseline": {
                "n_repeats": 3,
                "n": 12,
                "n_usable": 12,
                "n_starved": 0,
                "n_unserved": 0,
                "mean": 0.50,
                "lo": 0.25,
                "hi": 0.75,
            },
        }
    if per_task is None:
        per_task = {
            k: {
                "alpha": {"passed": 3, "n": 3},
                "beta": {"passed": 3, "n": 3},
                "gamma": {"passed": 2, "n": 3},
                "delta": {"passed": 1, "n": 3},
            }
            for k in cells
        }
    return {
        "cells": cells,
        "per_task": per_task,
        "provenance": {},
        "unserved_cells": {},
        "contrast_drift": [],
        "degenerate_intervals": dict(degenerate_intervals or {}),
    }


def _make_ergonomics(
    n_runs=12,
    bad_lines=0,
    calls=(2.0, [2.0, 2.0]),
    wrong=(0.0, [0.0, 0.0]),
    grep=(0.0, [0.0, 0.0]),
    tokens=(200.0, [180.0, 220.0]),
    tasks=("binsearch", "classfix", "intervals", "ttlcache"),
):
    runs = []
    for t in tasks:
        for rep in range(3):
            runs.append({"task_id": t, "rep": rep})
    return {
        "schema_version": "ergonomics.v1",
        "summary": {
            "n_runs": n_runs,
            "total_bad_lines": bad_lines,
            "calls_to_first_useful_answer": {
                "n": n_runs, "mean": calls[0], "median": calls[0], "ci95": list(calls[1]), "ci_level": 0.95,
            },
            "wrong_tool_rate": {
                "n": n_runs, "mean": wrong[0], "median": wrong[0], "ci95": list(wrong[1]), "ci_level": 0.95,
            },
            "grep_fallback_rate": {
                "n": n_runs, "mean": grep[0], "median": grep[0], "ci95": list(grep[1]), "ci_level": 0.95,
            },
            "tool_output_tokens": {
                "n": n_runs, "mean": tokens[0], "median": tokens[0], "ci95": list(tokens[1]), "ci_level": 0.95,
            },
        },
        "runs": runs,
    }


# ----------------------------------------------------------- re-export check
print("re-export contract")
check("compare.evaluate_regression_gate re-exports mh.gate.evaluate_regression_gate",
      cmp_mod.evaluate_regression_gate is gate_mod.evaluate_regression_gate)
check("compare.evaluate_ergonomics_gate re-exports mh.gate.evaluate_ergonomics_gate",
      cmp_mod.evaluate_ergonomics_gate is gate_mod.evaluate_ergonomics_gate)

# ----------------------------------------------------------- check_coverage
print("check_coverage")
base = _make_report()
cur_ok = copy.deepcopy(base)
cov_ok = gate_mod.check_coverage(cur_ok, base)
check("identical report passes check_coverage", cov_ok["passed"] is True, str(cov_ok))

# Dropped baseline cell
cur_dropped = copy.deepcopy(base)
del cur_dropped["cells"]["m|baseline"]
del cur_dropped["per_task"]["m|baseline"]
cov_dropped = gate_mod.check_coverage(cur_dropped, base)
check("dropped baseline cell fails check_coverage",
      cov_dropped["passed"] is False
      and "missing_candidate_cells" in cov_dropped["failure_reasons"]
      and cov_dropped["missing_candidate_cells"] == ["m|baseline"]
      and cov_dropped["dropped_baseline_cells"] == ["m|baseline"],
      str(cov_dropped))
g_dropped = gate_mod.evaluate_regression_gate(cur_dropped, base)
check("evaluate_regression_gate fails closed on dropped baseline cell",
      g_dropped["passed"] is False
      and "missing_candidate_cells" in g_dropped["failure_reasons"]
      and g_dropped["missing_candidate_cells"] == ["m|baseline"]
      and g_dropped["dropped_baseline_cells"] == ["m|baseline"],
      str(g_dropped))
g_partial_ok = gate_mod.evaluate_regression_gate(
    cur_dropped, base, allow_partial_cells=True
)
check("evaluate_regression_gate allows dropped baseline cell when allow_partial_cells=True",
      g_partial_ok["passed"] is True
      and g_partial_ok["partial_cells_allowed"] is True
      and g_partial_ok["missing_candidate_cells"] == ["m|baseline"],
      str(g_partial_ok))

# Dropped task in per_task
cur_missing_task = copy.deepcopy(base)
del cur_missing_task["per_task"]["m|full"]["delta"]
cov_task = gate_mod.check_coverage(cur_missing_task, base)
check("dropped task fails check_coverage",
      cov_task["passed"] is False
      and "task_set_mismatch" in cov_task["failure_reasons"]
      and cov_task["task_mismatches"][0]["missing_tasks"] == ["delta"],
      str(cov_task))
g_task = gate_mod.evaluate_regression_gate(cur_missing_task, base)
check("evaluate_regression_gate fails closed on dropped task",
      g_task["passed"] is False
      and "task_set_mismatch" in g_task["failure_reasons"],
      str(g_task))

# Extra task in per_task
cur_extra_task = copy.deepcopy(base)
cur_extra_task["per_task"]["m|full"]["epsilon"] = {"passed": 3, "n": 3}
cov_extra_task = gate_mod.check_coverage(cur_extra_task, base)
check("extra task fails check_coverage",
      cov_extra_task["passed"] is False
      and "task_set_mismatch" in cov_extra_task["failure_reasons"]
      and cov_extra_task["task_mismatches"][0]["extra_tasks"] == ["epsilon"],
      str(cov_extra_task))

# Underrepresented task in per_task
cur_short_task = copy.deepcopy(base)
cur_short_task["per_task"]["m|full"]["delta"]["n"] = 2
cov_short_task = gate_mod.check_coverage(cur_short_task, base)
check("underrepresented task fails check_coverage",
      cov_short_task["passed"] is False
      and "task_set_mismatch" in cov_short_task["failure_reasons"]
      and cov_short_task["task_set_mismatches"][0]["underrepresented_tasks"] == [
          {"task": "delta", "expected_n": 3, "actual_n": 2}
      ],
      str(cov_short_task))

# Reduced repeat count (cur < base)
cur_fewer_reps = copy.deepcopy(base)
cur_fewer_reps["cells"]["m|full"]["n_repeats"] = 2
cov_reps = gate_mod.check_coverage(cur_fewer_reps, base)
check("reduced repeat count fails check_coverage",
      cov_reps["passed"] is False
      and "insufficient_repeats" in cov_reps["failure_reasons"]
      and cov_reps["insufficient_repeats"][0]["required"] == 3
      and cov_reps["insufficient_repeats"][0]["baseline_n_repeats"] == 3
      and cov_reps["insufficient_repeats"][0]["current_n_repeats"] == 2,
      str(cov_reps))

# n_repeats < 2 even when baseline had n_repeats=1 fails closed via degenerate_interval
base_rep1 = copy.deepcopy(base)
base_rep1["cells"]["m|full"]["n_repeats"] = 1
cur_rep1 = copy.deepcopy(base_rep1)
g_rep1 = gate_mod.evaluate_regression_gate(cur_rep1, base_rep1)
check("n_repeats < 2 fails closed with degenerate_interval even when baseline had n_repeats=1",
      g_rep1["passed"] is False
      and "degenerate_interval" in g_rep1["failure_reasons"]
      and "insufficient_repeats" not in g_rep1["failure_reasons"]
      and g_rep1["cells"]["m|full"]["status"] == "degenerate_interval",
      str(g_rep1))

# Reduced n_usable
cur_fewer_usable = copy.deepcopy(base)
cur_fewer_usable["cells"]["m|full"]["n_usable"] = 10
cov_usable = gate_mod.check_coverage(cur_fewer_usable, base)
check("reduced n_usable fails check_coverage",
      cov_usable["passed"] is False
      and "insufficient_usable" in cov_usable["failure_reasons"],
      str(cov_usable))
g_usable = gate_mod.evaluate_regression_gate(cur_fewer_usable, base)
check("evaluate_regression_gate fails closed on reduced n_usable",
      g_usable["passed"] is False
      and "insufficient_usable" in g_usable["failure_reasons"],
      str(g_usable))

# Budgeted starvation within max_starved_fraction passes coverage, dropped episodes still fail
cur_starved_ok = copy.deepcopy(base)
cur_starved_ok["cells"]["m|full"]["n_usable"] = 11
cur_starved_ok["cells"]["m|full"]["n_starved"] = 1
cov_starved_ok = gate_mod.check_coverage(cur_starved_ok, base, max_starved_fraction=0.25)
check("budgeted starvation within max_starved_fraction passes check_coverage",
      cov_starved_ok["passed"] is True, str(cov_starved_ok))
cur_starved_dropped = copy.deepcopy(base)
cur_starved_dropped["cells"]["m|full"]["n_usable"] = 10
cur_starved_dropped["cells"]["m|full"]["n_starved"] = 1
cov_starved_dropped = gate_mod.check_coverage(cur_starved_dropped, base, max_starved_fraction=0.25)
check("dropped episodes still fail check_coverage even with max_starved_fraction",
      cov_starved_dropped["passed"] is False
      and "insufficient_usable" in cov_starved_dropped["failure_reasons"],
      str(cov_starved_dropped))

# ----------------------------------------------------------- check_degeneracy & profiles
print("check_degeneracy and gate profiles")
deg_msg = "no observed variance across 2 repeats (every repeat 1): zero-width"
base_deg = _make_report(degenerate_intervals={"cells:m|full": deg_msg})
cur_deg = copy.deepcopy(base_deg)

d_stoch = gate_mod.check_degeneracy(cur_deg, baseline=base_deg, profile="stochastic")
check("stochastic profile rejects documented degenerate intervals",
      d_stoch["passed"] is False
      and "degenerate_interval" in d_stoch["failure_reasons"]
      and "cells:m|full" in d_stoch["blocking_degenerate_intervals"],
      str(d_stoch))

d_replay = gate_mod.check_degeneracy(cur_deg, baseline=base_deg, profile="replay")
check("replay profile permits baseline-documented saturated intervals when n_repeats >= 2",
      d_replay["passed"] is True
      and d_replay["blocking_degenerate_intervals"] == {}
      and "cells:m|full" in d_replay["allowed_degenerate_intervals"],
      str(d_replay))

cur_new_deg = copy.deepcopy(base_deg)
cur_new_deg["degenerate_intervals"]["cells:m|baseline"] = deg_msg
d_replay_new = gate_mod.check_degeneracy(cur_new_deg, baseline=base_deg, profile="replay")
check("replay profile fails closed on newly degenerate cells",
      d_replay_new["passed"] is False
      and "degenerate_interval" in d_replay_new["failure_reasons"]
      and "cells:m|baseline" in d_replay_new["blocking_degenerate_intervals"]
      and "cells:m|full" in d_replay_new["allowed_degenerate_intervals"],
      str(d_replay_new))

cur_replay_rep1 = copy.deepcopy(base_deg)
cur_replay_rep1["cells"]["m|full"]["n_repeats"] = 1
d_replay_rep1 = gate_mod.check_degeneracy(cur_replay_rep1, baseline=base_deg, profile="replay")
check("replay profile fails closed on n_repeats < 2 even for baseline-documented cell",
      d_replay_rep1["passed"] is False
      and "degenerate_interval" in d_replay_rep1["failure_reasons"]
      and "cells:m|full" in d_replay_rep1["blocking_degenerate_intervals"],
      str(d_replay_rep1))

bad_profile_rejected = False
try:
    gate_mod.check_degeneracy(cur_ok, profile="bogus")
except ValueError:
    bad_profile_rejected = True
check("check_degeneracy rejects unknown gate_profile", bad_profile_rejected)

# Replay baseline JSON self-check under stochastic vs replay profiles
replay_base_path = os.path.join(HERE, "ci", "replay-baseline.json")
with open(replay_base_path, encoding="utf-8") as f:
    replay_doc = json.load(f)
g_replay_stoch = gate_mod.evaluate_regression_gate(replay_doc, replay_doc, gate_profile="stochastic")
check("replay-baseline.json fails closed under default stochastic profile",
      g_replay_stoch["passed"] is False
      and "degenerate_interval" in g_replay_stoch["failure_reasons"],
      str(g_replay_stoch))
g_replay_ok = gate_mod.evaluate_regression_gate(replay_doc, replay_doc, gate_profile="replay")
check("replay-baseline.json passes under replay profile",
      g_replay_ok["passed"] is True
      and bool(g_replay_ok["allowed_degenerate_intervals"]),
      str(g_replay_ok))

# ----------------------------------------------------------- evaluate_ergonomics_gate
print("evaluate_ergonomics_gate")
erg_base = _make_ergonomics()
erg_cur = copy.deepcopy(erg_base)
eg_ok = gate_mod.evaluate_ergonomics_gate(erg_cur, baseline=erg_base)
check("identical ergonomics report passes baseline gate",
      eg_ok["passed"] is True and eg_ok["mode"] == "baseline", str(eg_ok))

for metric_name, patch in (
    ("calls_to_first_useful_answer", (3.0, [3.0, 3.0])),
    ("wrong_tool_rate", (0.25, [0.25, 0.25])),
    ("grep_fallback_rate", (0.20, [0.20, 0.20])),
    ("tool_output_tokens", (300.0, [260.0, 340.0])),
):
    reg_erg = copy.deepcopy(erg_base)
    reg_erg["summary"][metric_name]["mean"] = patch[0]
    reg_erg["summary"][metric_name]["ci95"] = list(patch[1])
    eg_reg = gate_mod.evaluate_ergonomics_gate(reg_erg, baseline=erg_base)
    check(f"ergonomics regression in {metric_name} fails closed",
          eg_reg["passed"] is False
          and "ergonomics_regression" in eg_reg["failure_reasons"]
          and metric_name in eg_reg["regressed_metrics"],
          str(eg_reg))

erg_bad_lines = _make_ergonomics(bad_lines=2)
eg_bad = gate_mod.evaluate_ergonomics_gate(erg_bad_lines, baseline=erg_base)
check("bad transcript lines fail ergonomics gate",
      eg_bad["passed"] is False and "bad_transcript_lines" in eg_bad["failure_reasons"],
      str(eg_bad))

erg_fewer = _make_ergonomics(n_runs=8)
eg_fewer = gate_mod.evaluate_ergonomics_gate(erg_fewer, baseline=erg_base)
check("reduced ergonomics n_runs fails closed",
      eg_fewer["passed"] is False and "insufficient_ergonomics_runs" in eg_fewer["failure_reasons"],
      str(eg_fewer))

erg_missing_task = _make_ergonomics(tasks=("binsearch", "classfix", "intervals"))
eg_mtask = gate_mod.evaluate_ergonomics_gate(erg_missing_task, baseline=erg_base)
check("dropped ergonomics task fails closed",
      eg_mtask["passed"] is False
      and "ergonomics_task_mismatch" in eg_mtask["failure_reasons"]
      and eg_mtask["task_mismatch"]["missing_tasks"] == ["ttlcache"],
      str(eg_mtask))

# Paired comparison mode
erg_cmp_ok = _make_ergonomics()
erg_cmp_ok["comparison"] = {
    "paired": True,
    "n_pairs": 4,
    "calls_to_first_useful_answer": {"mean": -1.0, "ci95": [-1.5, -0.5], "direction": "decrease"},
    "wrong_tool_rate": {"mean": 0.0, "ci95": [0.0, 0.0], "direction": "inconclusive"},
    "grep_fallback_rate": {"mean": -0.1, "ci95": [-0.2, 0.0], "direction": "inconclusive"},
    "tool_output_tokens": {"mean": -20.0, "ci95": [-30.0, -10.0], "direction": "decrease"},
}
eg_cmp_ok = gate_mod.evaluate_ergonomics_gate(erg_cmp_ok)
check("paired ergonomics comparison improvement passes",
      eg_cmp_ok["passed"] is True and eg_cmp_ok["mode"] == "comparison",
      str(eg_cmp_ok))

erg_cmp_reg = copy.deepcopy(erg_cmp_ok)
erg_cmp_reg["comparison"]["wrong_tool_rate"] = {
    "mean": 0.25, "ci95": [0.15, 0.35], "direction": "increase",
}
eg_cmp_reg = gate_mod.evaluate_ergonomics_gate(erg_cmp_reg)
check("paired ergonomics comparison regression fails closed",
      eg_cmp_reg["passed"] is False
      and "ergonomics_regression" in eg_cmp_reg["failure_reasons"]
      and eg_cmp_reg["regressed_metrics"] == ["wrong_tool_rate"],
      str(eg_cmp_reg))

# ----------------------------------------------------------- fail-closed baseline headroom gate
# Hidden pass-rate regression: bench/baselines/ci-live/local-live-baseline.json
# scores 0.0% pass_rate across all episodes, so drop_ci_lo = base_mean - cur_hi
# can never exceed max_drop (0.15). Before the fail-closed headroom gate,
# evaluate_regression_gate silently passed a 0.0% baseline against max_drop=0.15.
print("fail-closed baseline headroom gate (local-live-baseline.json / pass_rate vs max_drop)")
zero_pass_base = _make_report(
    cells={
        "m|manvi": {
            "n_repeats": 3,
            "n": 6,
            "n_usable": 6,
            "n_starved": 0,
            "n_unserved": 0,
            "mean": 0.0,
            "lo": 0.0,
            "hi": 0.0,
        },
    },
    per_task={
        "m|manvi": {
            "classfix": {"passed": 0, "n": 3},
            "parser": {"passed": 0, "n": 3},
        },
    },
)
zero_pass_cur = copy.deepcopy(zero_pass_base)
g_zero_fail = gate_mod.evaluate_regression_gate(zero_pass_cur, zero_pass_base, max_drop=0.15)
check("evaluate_regression_gate fails closed with unmeasurable_pass_rate_baseline when base_mean=0.0 and max_drop=0.15",
      g_zero_fail["passed"] is False
      and "unmeasurable_pass_rate_baseline" in g_zero_fail["failure_reasons"]
      and g_zero_fail["cells"]["m|manvi"]["status"] == "unmeasurable_pass_rate_baseline"
      and g_zero_fail.get("zero_pass_baseline_allowed") is False,
      str(g_zero_fail))

g_zero_wire = gate_mod.evaluate_regression_gate(
    zero_pass_cur, zero_pass_base, max_drop=0.15, allow_zero_pass_baseline=True
)
check("evaluate_regression_gate with allow_zero_pass_baseline=True passes wire checks and records zero_pass_baseline_allowed",
      g_zero_wire["passed"] is True
      and g_zero_wire.get("zero_pass_baseline_allowed") is True
      and g_zero_wire["cells"]["m|manvi"].get("pass_rate_gating_disabled") is True,
      str(g_zero_wire))

# Boundary check: base_mean == max_drop has zero headroom; base_mean > max_drop is measurable.
edge_base = copy.deepcopy(zero_pass_base)
edge_base["cells"]["m|manvi"]["mean"] = 0.15
edge_base["cells"]["m|manvi"]["lo"] = 0.05
edge_base["cells"]["m|manvi"]["hi"] = 0.25
g_edge_fail = gate_mod.evaluate_regression_gate(copy.deepcopy(edge_base), edge_base, max_drop=0.15)
check("evaluate_regression_gate fails closed when base_mean == max_drop (zero pass_rate drop headroom)",
      g_edge_fail["passed"] is False
      and "unmeasurable_pass_rate_baseline" in g_edge_fail["failure_reasons"],
      str(g_edge_fail))

headroom_base = copy.deepcopy(zero_pass_base)
headroom_base["cells"]["m|manvi"]["mean"] = 0.50
headroom_base["cells"]["m|manvi"]["lo"] = 0.25
headroom_base["cells"]["m|manvi"]["hi"] = 0.75
g_headroom_ok = gate_mod.evaluate_regression_gate(copy.deepcopy(headroom_base), headroom_base, max_drop=0.15)
check("evaluate_regression_gate passes when base_mean > max_drop (active pass_rate drop headroom)",
      g_headroom_ok["passed"] is True
      and "unmeasurable_pass_rate_baseline" not in g_headroom_ok["failure_reasons"],
      str(g_headroom_ok))

# Real frozen baseline file: bench/baselines/ci-live/local-live-baseline.json
live_base_path = os.path.join(HERE, "baselines", "ci-live", "local-live-baseline.json")
with open(live_base_path, encoding="utf-8") as f:
    live_base_doc = json.load(f)
g_live_hidden_reg = gate_mod.evaluate_regression_gate(
    live_base_doc, live_base_doc, max_drop=0.15, allow_drift=True
)
check("local-live-baseline.json fails closed against max_drop=0.15 instead of silently masking pass_rate drops",
      g_live_hidden_reg["passed"] is False
      and g_live_hidden_reg["failure_reasons"] == ["unmeasurable_pass_rate_baseline"],
      str(g_live_hidden_reg))
g_live_wire_ok = gate_mod.evaluate_regression_gate(
    live_base_doc, live_base_doc, max_drop=0.15, allow_drift=True, allow_zero_pass_baseline=True
)
check("local-live-baseline.json passes wire-probe mode when allow_zero_pass_baseline=True",
      g_live_wire_ok["passed"] is True
      and g_live_wire_ok.get("zero_pass_baseline_allowed") is True
      and not g_live_wire_ok.get("unmeasurable_pass_rate_baseline_cells"),
      str(g_live_wire_ok))

print()
print(f"{len(PASS)} passed, {len(FAIL)} failed")
if FAIL:
    sys.exit(1)
