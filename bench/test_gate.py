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
g_replay_stoch = gate_mod.evaluate_regression_gate(replay_doc, replay_doc)
check("replay-baseline.json fails closed under default stochastic profile",
      g_replay_stoch["gate_profile"] == "stochastic"
      and g_replay_stoch["passed"] is False
      and "degenerate_interval" in g_replay_stoch["failure_reasons"],
      str(g_replay_stoch))
g_replay_strict = gate_mod.evaluate_regression_gate(
    replay_doc, replay_doc, gate_profile="replay", strict_degeneracy=True
)
check("strict_degeneracy=True overrides explicit gate_profile='replay' to stochastic",
      g_replay_strict["gate_profile"] == "stochastic"
      and g_replay_strict["passed"] is False
      and "degenerate_interval" in g_replay_strict["failure_reasons"],
      str(g_replay_strict))
g_replay_ok = gate_mod.evaluate_regression_gate(replay_doc, replay_doc, gate_profile="replay")
check("replay-baseline.json passes under replay profile",
      g_replay_ok["gate_profile"] == "replay"
      and g_replay_ok["passed"] is True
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
# scores 0.0% pass_rate (0/6 episodes) on qwen2.5-0.5b-instruct. Under
# gate_profile="stochastic" with max_drop=0.15, drop_ci_lo = base_mean - cur_hi
# can never exceed max_drop, hiding pass_rate regressions behind a silent
# "pass". evaluate_regression_gate must fail closed with
# unmeasurable_pass_rate_baseline unless explicitly waived for wire probes.
print("fail-closed baseline headroom gate (local-live-baseline.json / pass_rate vs max_drop) and wire_probe_only")
zero_base = _make_report(
    cells={
        "qwen2.5-0.5b-instruct|manvi": {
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
        "qwen2.5-0.5b-instruct|manvi": {
            "classfix": {"passed": 0, "n": 3},
            "parser": {"passed": 0, "n": 3},
        },
    },
)
zero_cur = copy.deepcopy(zero_base)
g_zero_stoch = gate_mod.evaluate_regression_gate(
    zero_cur, zero_base, max_drop=0.15, gate_profile="stochastic"
)
check("0.0% baseline with max_drop=0.15 fails closed under stochastic profile instead of status=pass",
      g_zero_stoch["passed"] is False
      and "unmeasurable_pass_rate_baseline" in g_zero_stoch["failure_reasons"]
      and g_zero_stoch["cells"]["qwen2.5-0.5b-instruct|manvi"]["status"] == "unmeasurable_pass_rate_baseline"
      and g_zero_stoch["unmeasurable_pass_rate_baseline_cells"] == ["qwen2.5-0.5b-instruct|manvi"]
      and g_zero_stoch.get("zero_pass_baseline_allowed") is False,
      str(g_zero_stoch))

g_zero_allow = gate_mod.evaluate_regression_gate(
    zero_cur, zero_base, max_drop=0.15, allow_zero_pass_baseline=True
)
check("evaluate_regression_gate with allow_zero_pass_baseline=True passes wire checks and records zero_pass_baseline_allowed",
      g_zero_allow["passed"] is True
      and g_zero_allow.get("zero_pass_baseline_allowed") is True
      and g_zero_allow["cells"]["qwen2.5-0.5b-instruct|manvi"].get("pass_rate_gating_disabled") is True,
      str(g_zero_allow))

# Also test directly against the committed frozen local-live-baseline.json
local_live_path = os.path.join(HERE, "baselines", "ci-live", "local-live-baseline.json")
with open(local_live_path, encoding="utf-8") as f:
    local_live_doc = json.load(f)
g_local_live_stoch = gate_mod.evaluate_regression_gate(
    local_live_doc, local_live_doc, max_drop=0.15, gate_profile="stochastic"
)
check("committed local-live-baseline.json fails closed with unmeasurable_pass_rate_baseline under stochastic profile",
      g_local_live_stoch["passed"] is False
      and "unmeasurable_pass_rate_baseline" in g_local_live_stoch["failure_reasons"]
      and len(g_local_live_stoch["unmeasurable_pass_rate_baseline_cells"]) == 2,
      str(g_local_live_stoch))

g_live_allow_ok = gate_mod.evaluate_regression_gate(
    local_live_doc, local_live_doc, max_drop=0.15, allow_drift=True, allow_zero_pass_baseline=True
)
check("local-live-baseline.json passes wire-probe mode when allow_zero_pass_baseline=True",
      g_live_allow_ok["passed"] is True
      and g_live_allow_ok.get("zero_pass_baseline_allowed") is True
      and not g_live_allow_ok.get("unmeasurable_pass_rate_baseline_cells"),
      str(g_live_allow_ok))

# Boundary check: base_mean == max_drop (0.15 == 0.15) has zero detectable drop headroom
boundary_base = copy.deepcopy(zero_base)
boundary_base["cells"]["qwen2.5-0.5b-instruct|manvi"].update({"mean": 0.15, "lo": 0.05, "hi": 0.25})
g_boundary = gate_mod.evaluate_regression_gate(
    copy.deepcopy(boundary_base), boundary_base, max_drop=0.15, gate_profile="stochastic"
)
check("stochastic profile fails closed when base_mean == max_drop (zero headroom)",
      g_boundary["passed"] is False
      and "unmeasurable_pass_rate_baseline" in g_boundary["failure_reasons"],
      str(g_boundary))

headroom_base = copy.deepcopy(zero_base)
headroom_base["cells"]["qwen2.5-0.5b-instruct|manvi"].update({"mean": 0.50, "lo": 0.25, "hi": 0.75})
g_headroom_ok = gate_mod.evaluate_regression_gate(
    copy.deepcopy(headroom_base), headroom_base, max_drop=0.15, gate_profile="stochastic"
)
check("evaluate_regression_gate passes when base_mean > max_drop (active pass_rate drop headroom)",
      g_headroom_ok["passed"] is True
      and "unmeasurable_pass_rate_baseline" not in g_headroom_ok["failure_reasons"],
      str(g_headroom_ok))

# wire_probe_only mode: allows 0.0% pass-rate CPU probe while keeping resource/decoding gates active
g_wire_ok = gate_mod.evaluate_regression_gate(
    local_live_doc,
    local_live_doc,
    allow_drift=True,
    metric_thresholds={"wall_s": 1.0, "tool_errors": 0.5},
    wall_s_abs_tolerance=30.0,
    wire_probe_only=True,
)
check("local-live-baseline.json passes under explicit wire_probe_only mode",
      g_wire_ok["passed"] is True
      and g_wire_ok["wire_probe_only"] is True
      and all(c["pass_rate_gated"] is False for c in g_wire_ok["cells"].values()),
      str(g_wire_ok))

wire_reg = copy.deepcopy(local_live_doc)
wire_reg["cell_metrics"]["qwen2.5-0.5b-instruct|manvi"]["wall_s"] = {
    "n": 5, "mean": 120.0, "lo": 110.0, "hi": 130.0,
}
g_wire_reg = gate_mod.evaluate_regression_gate(
    wire_reg,
    local_live_doc,
    metric_thresholds={"wall_s": 1.0, "tool_errors": 0.5},
    wall_s_abs_tolerance=30.0,
    wire_probe_only=True,
)
check("wire_probe_only still fails closed on wall_s metric regression",
      g_wire_reg["passed"] is False
      and "metric_regression" in g_wire_reg["failure_reasons"],
      str(g_wire_reg))

# ----------------------------------------------------------- 6-runtime/provider stochastic headroom fixtures
print("six runtime and provider stochastic headroom fixtures")
SIX_SCHEMAS = (
    ("ollama", "qwen2.5-coder:32b-instruct-q4_K_M", 0.05),
    ("vllm", "Qwen/Qwen2.5-Coder-32B-Instruct-AWQ", 0.05),
    ("lm-studio", "qwen2.5-coder-32b-instruct", 0.05),
    ("anthropic", "claude-sonnet-4-20250514", 0.05),
    ("gemini", "gemini-2.5-flash", 0.05),
    ("xai", "grok-3-mini", 0.05),
)
for schema_name, model_id, max_drop_val in SIX_SCHEMAS:
    cell_key = f"{model_id}|manvi"
    schema_base = _make_report(
        cells={
            cell_key: {
                "n_repeats": 5,
                "n": 20,
                "n_usable": 20,
                "n_starved": 0,
                "n_unserved": 0,
                "mean": 0.70,
                "lo": 0.55,
                "hi": 0.85,
            },
        },
        per_task={
            cell_key: {
                "binsearch": {"passed": 4, "n": 5},
                "classfix": {"passed": 4, "n": 5},
                "parser": {"passed": 3, "n": 5},
                "intervals": {"passed": 3, "n": 5},
            },
        },
    )
    g_ok = gate_mod.evaluate_regression_gate(
        copy.deepcopy(schema_base), schema_base, max_drop=max_drop_val, gate_profile="stochastic"
    )
    check(f"{schema_name}: non-zero 5-repeat fixture passes stochastic gate",
          g_ok["passed"] is True, str(g_ok))

    schema_reg = copy.deepcopy(schema_base)
    schema_reg["cells"][cell_key].update({"mean": 0.40, "lo": 0.25, "hi": 0.55})
    g_reg = gate_mod.evaluate_regression_gate(
        schema_reg, schema_base, max_drop=max_drop_val, gate_profile="stochastic"
    )
    check(f"{schema_name}: stochastic gate detects pass-rate regression",
          g_reg["passed"] is False and "regression" in g_reg["failure_reasons"],
          str(g_reg))

    schema_low_base = copy.deepcopy(schema_base)
    schema_low_base["cells"][cell_key].update({"mean": 0.05, "lo": 0.0, "hi": 0.10})
    g_low = gate_mod.evaluate_regression_gate(
        copy.deepcopy(schema_low_base), schema_low_base, max_drop=max_drop_val, gate_profile="stochastic"
    )
    check(f"{schema_name}: stochastic gate rejects insufficient headroom (base_mean <= max_drop)",
          g_low["passed"] is False
          and "unmeasurable_pass_rate_baseline" in g_low["failure_reasons"],
          str(g_low))

print()
print(f"{len(PASS)} passed, {len(FAIL)} failed")
if FAIL:
    sys.exit(1)
