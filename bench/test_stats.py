"""Unit tests for bootstrap CIs, paired deltas, and seed pinning. No GPU."""
import json
import os
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from mh.stats import (aligned_deltas, bootstrap_ci, capability_arms, interaction, mean,
                      pass_rates_by_repeat, role_of, usable_rows)
from run import seed_for_repeat

from mh.checks import FAIL, PASS, check  # noqa: E402


def _raises(fn, exc):
    """True when `fn` raises `exc`. Fail-closed: returning normally is a fail."""
    try:
        fn()
    except exc:
        return True
    return False



print("seed pinning")
check("base+rep", seed_for_repeat(0, 3, 5) == 3)
check("base 1000", seed_for_repeat(1000, 4, 5) == 1004)
check("multi unseeded pins index", seed_for_repeat(None, 2, 5) == 2)
check("single unseeded stays none", seed_for_repeat(None, 0, 1) is None)
check("single seeded uses base", seed_for_repeat(7, 0, 1) == 7)

print("bootstrap CI")
m, lo, hi = bootstrap_ci([0.5])
check("n=1 degenerate", (m, lo, hi) == (0.5, 0.5, 0.5))
m, lo, hi = bootstrap_ci([0.2, 0.2, 0.2, 0.2, 0.2])
check("identical samples", (m, lo, hi) == (0.2, 0.2, 0.2))
m, lo, hi = bootstrap_ci([0.0, 1.0, 0.0, 1.0, 0.0], rng_seed=1)
check("mean of mixed", abs(m - 0.4) < 1e-12, f"mean={m}")
check("interval around mean", lo <= m <= hi, f"[{lo}, {hi}] mean={m}")
check("empty is nan", bootstrap_ci([])[0] != bootstrap_ci([])[0])

print("pass rates and paired deltas")
rows = [
    {"task": "a", "rep": 0, "passed": True},
    {"task": "b", "rep": 0, "passed": False},
    {"task": "a", "rep": 1, "passed": True},
    {"task": "b", "rep": 1, "passed": True},
]
rates = pass_rates_by_repeat(rows)
check("rep0 1/2", abs(rates[0] - 0.5) < 1e-12)
check("rep1 2/2", abs(rates[1] - 1.0) < 1e-12)
full = {0: 0.75, 1: 0.50, 2: 0.25}
abl = {0: 0.25, 1: 0.50, 2: 0.00}
d, keys = aligned_deltas(full, abl)
check("paired keys", keys == [0, 1, 2])
check("paired values", d == [0.5, 0.0, 0.25])

print("starved rows excluded from pass rates")
# A genuine starved row carries the timeout evidence that defines it: the
# server never answered. Without that evidence it is an ordinary failure.
mixed = [
    {"task": "a", "rep": 0, "passed": True, "steps": 5, "output_tokens": 10,
     "stop_reason": "finished"},
    {"task": "b", "rep": 0, "passed": False, "steps": 1, "output_tokens": 0,
     "stop_reason": "error:ModelError",
     "errors": ["ModelError: TimeoutError: timed out"]},
]
check("usable drops starved", len(usable_rows(mixed)) == 1)
rates_u = pass_rates_by_repeat(mixed)
check("starved not in denominator", abs(rates_u[0] - 1.0) < 1e-12, str(rates_u))

# The guarantee that matters for a reported rate: a first-turn failure that is
# NOT a timeout is a real result and stays in the denominator. Dropping it
# would shrink the sample instead of scoring the failure.
real_fail = [
    {"task": "a", "rep": 0, "passed": True, "steps": 5, "output_tokens": 10,
     "stop_reason": "finished"},
    {"task": "b", "rep": 0, "passed": False, "steps": 1, "output_tokens": 0,
     "stop_reason": "error:ModelError",
     "errors": ["ModelError: HTTP 500: llama-server returned invalid tool "
                "call arguments"]},
]
check("non-timeout first-turn error is kept", len(usable_rows(real_fail)) == 2)
rates_r = pass_rates_by_repeat(real_fail)
check("non-timeout failure counts against the rate",
      abs(rates_r[0] - 0.5) < 1e-12, str(rates_r))
check("malformed-body failure is kept", len(usable_rows([
    {"task": "c", "rep": 0, "passed": False, "steps": 1, "output_tokens": 0,
     "stop_reason": "error:JSONDecodeError"}])) == 1)

print("interaction Δ_weak > Δ_strong")
# weak deltas sit well above strong deltas
inter = interaction([0.3, 0.4, 0.35, 0.5, 0.4],
                    [0.0, 0.05, -0.02, 0.01, 0.0], rng_seed=2)
check("positive point", inter["delta_weak_minus_strong"] > 0.2)
check("detectable", inter["detectable"] is True)
check("not underpowered when CI>0", inter["underpowered"] is False)
# overlapping: should include 0
inter0 = interaction([0.1, 0.0, 0.05, -0.05, 0.02],
                     [0.08, 0.02, 0.0, -0.02, 0.04], rng_seed=3)
check("overlap underpowered", inter0["underpowered"] is True)
check("overlap not detectable", inter0["detectable"] is False)

print("role mapping")
check("gemma weak", role_of("gemma4:e4b") == "weak")
check("qwen mid", role_of("qwen3.8:27b") == "mid")
check("ornith mid", role_of("hf.co/ornith-ai/Ornith-1.5-35B-A3B-GGUF:Q8_0") == "mid")
check("mean", abs(mean([1, 2, 3]) - 2) < 1e-12)

print("empirical capability arms")
pair = capability_arms({"gemma": 0.2, "qwen": 0.9})
check("weaker first", pair == ("gemma", "qwen"))
triple = capability_arms({"gemma": 0.1, "qwen": 0.9, "ornith": 0.5})
check("min vs max skips mid", triple == ("gemma", "qwen"))
check("one model none", capability_arms({"qwen": 0.9}) is None)
check("empty none", capability_arms({}) is None)

print("one-flag configs")
from run import CONFIGS
from mh.harness import Config
from mh.tools import FILE_TOOLS, schemas_for
ONE_OFF = {
    "no-envboot": "envboot",
    "no-verifygate": "verifygate",
    "no-checklist": "checklist",
    "no-loopbreak": "loopbreak",
    "no-outcap": "outcap",
    "no-groundfs": "groundfs",
    "no-nativetools": "nativetools",
}
check("every flag has a one-off",
      set(ONE_OFF.values()) == set(Config.FLAGS))
for name, flag in ONE_OFF.items():
    cfg = CONFIGS[name]()
    check(f"{name} turns {flag} off", getattr(cfg, flag) is False)
    for f in Config.FLAGS:
        if f != flag:
            check(f"{name} keeps {f}", getattr(cfg, f) is True)
check("full schemas are five", len(schemas_for(True)) == 5)
shell_names = [s["function"]["name"] for s in schemas_for(False)]
check("shell schemas drop file tools",
      set(shell_names) == {"run_shell", "finish"})
check("FILE_TOOLS named", set(FILE_TOOLS) == {"read_file", "write_file", "edit_file"})
check("default episode wall 1800s", Config().wall_s == 1800)
check("as_dict carries wall_s", CONFIGS["full"]().as_dict()["wall_s"] == 1800)

# ---------------------------------------------------------------------------
# Regression tests for the statistics defects found in the pre-submission audit.
# Each block fails against the code as it stood before the corresponding fix.
# `probe` turns an exception into a recorded failure so reverting one hunk shows
# up as one failing check rather than aborting the file.

def _need(name):
    """mh.stats.<name>, or a stub that fails whichever check reaches for it.

    Importing these at the top would abort the whole file when one is missing;
    a missing statistic should fail its own checks and leave the rest readable.
    """
    import mh.stats
    fn = getattr(mh.stats, name, None)
    if fn is not None:
        return fn

    def absent(*_a, **_k):
        raise AttributeError(f"mh.stats.{name} does not exist")
    return absent


def probe(name, fn, detail=""):
    try:
        ok = bool(fn())
    except Exception as e:                                  # noqa: BLE001
        check(name, False, f"{type(e).__name__}: {e}")
        return None
    if callable(detail):
        try:
            detail = str(detail())
        except Exception as e:                              # noqa: BLE001
            detail = f"{type(e).__name__}: {e}"
    check(name, ok, detail)
    return ok


print("B1 interaction: seed-paired resampling")
_inter = _need("interaction")
aligned_interaction = _need("aligned_interaction")

# Arms whose per-repeat difference is a constant 0.1. Under the paired scheme
# every resample draws the same index for both arms, so every bootstrap replicate
# has difference exactly 0.1 and the interval has no width. Under the unpaired
# scheme the two arms are resampled independently, the shared per-seed variation
# never cancels, and the interval is wide. This is the whole defect in one case.
W = [0.50, 0.40, 0.30, 0.20, 0.10]
S = [0.40, 0.30, 0.20, 0.10, 0.00]
probe("paired keeps the seed pairing",
      lambda: abs(_inter(W, S, paired=True, rng_seed=4)["lo"] - 0.1) < 1e-12
      and abs(_inter(W, S, paired=True, rng_seed=4)["hi"] - 0.1) < 1e-12)
probe("unpaired discards it and is wide",
      lambda: (_inter(W, S, rng_seed=4)["hi"]
               - _inter(W, S, rng_seed=4)["lo"]) > 0.15)
probe("both schemes agree on the point estimate",
      lambda: abs(_inter(W, S, paired=True, rng_seed=4)["delta_weak_minus_strong"]
                  - _inter(W, S, rng_seed=4)["delta_weak_minus_strong"]) < 1e-12)
# Correlated but not perfectly: paired must still be the narrower interval.
WC = [0.30, 0.42, 0.35, 0.50, 0.40]
SC = [0.10, 0.20, 0.16, 0.27, 0.19]
probe("paired is narrower whenever the arms correlate",
      lambda: (_inter(WC, SC, paired=True, rng_seed=7)["hi"]
               - _inter(WC, SC, paired=True, rng_seed=7)["lo"])
      < (_inter(WC, SC, rng_seed=7)["hi"] - _inter(WC, SC, rng_seed=7)["lo"]))
probe("paired refuses arms that are not index-aligned",
      lambda: _raises(lambda: _inter([0.1, 0.2], [0.1], paired=True), ValueError))
probe("paired is deterministic in the seed",
      lambda: _inter(WC, SC, paired=True, rng_seed=1)
      == _inter(WC, SC, paired=True, rng_seed=1))
probe("weights are rejected on the unpaired scheme",
      lambda: _raises(lambda: _inter(W, S, weights=[1, 1, 1, 1, 1]), ValueError))

print("B7 interaction alignment keeps its repeat keys")
probe("aligned_interaction pairs on the shared repeats",
      lambda: aligned_interaction({0: 0.1, 1: 0.2, 4: 0.3},
                                  {0: 0.0, 1: 0.1, 5: 0.9})
      == ([0.1, 0.2], [0.0, 0.1], [0, 1], [4, 5]))
probe("a 2-of-5 pairing names the repeats it dropped",
      lambda: aligned_interaction({r: 0.1 for r in range(5)},
                                  {0: 0.0, 3: 0.0})[3] == [1, 2, 4])
probe("a complete pairing drops nothing",
      lambda: aligned_interaction({r: 0.1 for r in range(5)},
                                  {r: 0.0 for r in range(5)})[3] == [])

print("B6 denominators survive the rate")
denominators_of = _need("denominators_of")
pass_counts_by_repeat = _need("pass_counts_by_repeat")
RAGGED = ([{"task": f"t{i}", "rep": 0, "passed": i < 4} for i in range(8)]
          + [{"task": "t0", "rep": 1, "passed": True}])
probe("counts carry passed and scored",
      lambda: pass_counts_by_repeat(RAGGED) == {0: (4, 8), 1: (1, 1)})
probe("denominators_of reads them off",
      lambda: denominators_of(pass_counts_by_repeat(RAGGED)) == {0: 8, 1: 1})
probe("rates still look identical, which is the problem",
      lambda: pass_rates_by_repeat(RAGGED) == {0: 0.5, 1: 1.0})
# A one-task repeat carrying the same weight as an eight-task one moves the
# headline mean by 19.4 points here.
probe("unweighted mean over-counts the thin repeat",
      lambda: abs(bootstrap_ci([0.5, 1.0])[0] - 0.75) < 1e-12)
probe("weighted mean is the pooled rate",
      lambda: abs(bootstrap_ci([0.5, 1.0], weights=[8, 1])[0] - 5.0 / 9.0) < 1e-12)
probe("equal weights change nothing at all",
      lambda: bootstrap_ci([0.0, 1.0, 0.0, 1.0, 0.0], rng_seed=1)
      == bootstrap_ci([0.0, 1.0, 0.0, 1.0, 0.0], rng_seed=1, weights=[3, 3, 3, 3, 3]))
probe("weighted resampling moves the interval, not just the point",
      lambda: bootstrap_ci([0.5, 0.5, 0.5, 0.5, 1.0],
                           weights=[8, 8, 8, 8, 1])[2]
      < bootstrap_ci([0.5, 0.5, 0.5, 0.5, 1.0])[2])
probe("a negative weight is refused",
      lambda: _raises(lambda: bootstrap_ci([0.5, 1.0], weights=[-1, 1]), ValueError))
probe("a mis-sized weight vector is refused",
      lambda: _raises(lambda: bootstrap_ci([0.5, 1.0], weights=[1]), ValueError))

print("B8 an interval with no width says so")
ci_degeneracy = _need("ci_degeneracy")
probe("saturated cell is flagged",
      lambda: "no observed variance" in (ci_degeneracy([1.0] * 5) or ""))
probe("saturated cell really does render as zero width",
      lambda: bootstrap_ci([1.0] * 5)[1] == bootstrap_ci([1.0] * 5)[2])
probe("n=1 is flagged as not a bootstrap",
      lambda: "single repeat" in (ci_degeneracy([0.5]) or ""))
probe("n=0 is flagged",
      lambda: ci_degeneracy([]) is not None)
probe("a cell with spread is not flagged",
      lambda: ci_degeneracy([0.5, 0.625, 0.5]) is None)
probe("a replicated zero-variance cell is distinguishable from n=1",
      lambda: ci_degeneracy([1.0] * 5) != ci_degeneracy([1.0]))

print("B4 measured coverage of the 95% interval")
bootstrap_coverage = _need("bootstrap_coverage")
try:
    COV = bootstrap_coverage(n_repeats=5, n_tasks=8, p=0.65, trials=600,
                             n_boot=2000)
except Exception as _e:                                          # noqa: BLE001
    COV, _COV_ERR = {}, _e
probe("the audit runs at all", lambda: bool(COV))
probe("nominal is stated", lambda: COV["nominal"] == 0.95)
probe("measured is far below nominal",
      lambda: 0.70 < COV["measured"] < 0.93, lambda: COV["measured"])
probe("the measurement carries its own error bar",
      lambda: 0.0 < COV["mc_stderr"] < 0.05)
probe("zero-width intervals are counted, not assumed away",
      lambda: 0.0 <= COV["zero_width_fraction"] < 0.2)
probe("the settings travel with the number",
      lambda: (COV["trials"], COV["n_repeats"], COV["n_tasks"], COV["p"])
      == (600, 5, 8, 0.65))
probe("deterministic in its seed",
      lambda: bootstrap_coverage(trials=200, n_boot=500, rng_seed=3)["measured"]
      == bootstrap_coverage(trials=200, n_boot=500, rng_seed=3)["measured"])
probe("zero trials is refused",
      lambda: _raises(lambda: bootstrap_coverage(trials=0), ValueError))

print("B5 family-wise error across the ladder")
family_wise_error = _need("family_wise_error")
multiplicity_report = _need("multiplicity_report")
sidak_alpha = _need("sidak_alpha")
probe("16 nominal intervals exclude zero somewhere 56% of the time",
      lambda: abs(family_wise_error(16, 0.95) - 0.5599) < 5e-4,
      lambda: family_wise_error(16, 0.95))
probe("at the measured coverage it is 88%",
      lambda: abs(family_wise_error(16, 0.876) - 0.8798) < 5e-4,
      lambda: family_wise_error(16, 0.876))
probe("one interval is just alpha",
      lambda: abs(family_wise_error(1, 0.95) - 0.05) < 1e-12)
probe("no intervals is zero", lambda: family_wise_error(0) == 0.0)
probe("sidak alpha for 16 intervals",
      lambda: abs(sidak_alpha(16, 0.05) - 0.0032) < 5e-5, lambda: sidak_alpha(16))
probe("a coverage outside [0,1] is refused",
      lambda: _raises(lambda: family_wise_error(4, 1.5), ValueError))
try:
    MR = multiplicity_report(16, 1, measured_coverage=0.876)
except Exception:                                          # noqa: BLE001
    MR = {}
probe("the report names how many excluded zero",
      lambda: MR["n_excluding_zero"] == 1 and MR["n_intervals"] == 16)
probe("the report carries both family-wise rates",
      lambda: MR["fwer_at_nominal_coverage"] < MR["fwer_at_measured_coverage"])
probe("and states that no correction was applied",
      lambda: MR["correction_applied"] is False)
probe("measured coverage is optional but its absence is visible",
      lambda: "fwer_at_measured_coverage" not in multiplicity_report(16, 1))

print("B9 capability arms")
capability_arms_detail = _need("capability_arms_detail")
probe("an infinite mean is not a capability",
      lambda: capability_arms({"a": 0.5, "b": float("inf")}) is None)
probe("negative infinity is dropped too",
      lambda: capability_arms({"a": 0.5, "b": float("-inf")}) is None)
probe("a non-finite arm is named, not silently dropped",
      lambda: any("not finite" in x for x in capability_arms_detail(
          {"a": 0.5, "b": 0.7, "c": float("inf")})["ignored"]))
probe("two arms of identical capability are flagged",
      lambda: capability_arms_detail({"a": 0.5, "b": 0.5})["tied"] is True)
probe("a real gap is not flagged",
      lambda: capability_arms_detail({"a": 0.2, "b": 0.9})["tied"] is False)
probe("the gap itself is reported",
      lambda: abs(capability_arms_detail({"a": 0.2, "b": 0.9})["capability_gap"]
                  - 0.7) < 1e-12)
probe("the thin accessor still returns the pair",
      lambda: capability_arms({"gemma": 0.2, "qwen": 0.9}) == ("gemma", "qwen"))

print("B2 figure captions are derived, not written down")
import figures
REPORT_A = {
    "cells": {"m|full": {"n": 40, "n_repeats": 5, "n_starved": 0,
                         "mean": 0.9, "lo": 0.8, "hi": 1.0,
                         "rates": {"0": 0.9}}},
    "per_task": {"m|full": {f"t{i}": {"passed": 1, "n": 5} for i in range(8)}},
    "interaction": {"a": {"delta_weak_minus_strong": 0.3, "lo": 0.1, "hi": 0.5},
                    "b": {"delta_weak_minus_strong": 0.0, "lo": -0.2, "hi": 0.2}},
}
REPORT_B = {
    "cells": {"m|full": {"n": 12, "n_repeats": 3, "n_starved": 2,
                         "mean": 0.5, "lo": 0.2, "hi": 0.8,
                         "rates": {"0": 0.5}}},
    "per_task": {"m|full": {f"t{i}": {"passed": 1, "n": 3} for i in range(4)}},
    "interaction": {"b": {"delta_weak_minus_strong": 0.0, "lo": -0.2, "hi": 0.2}},
}
probe("episode caption reads the real shape",
      lambda: figures.episode_caption(REPORT_A).startswith(
          "40 episodes per cell (8 tasks &#215; 5 pinned seeds)"),
      lambda: figures.episode_caption(REPORT_A))
probe("a different shape relabels itself",
      lambda: figures.episode_caption(REPORT_B).startswith(
          "12 episodes per cell (4 tasks &#215; 3 pinned seeds)"),
      lambda: figures.episode_caption(REPORT_B))
probe("excluded episodes are named in the caption",
      lambda: "2 starved episodes excluded" in figures.episode_caption(REPORT_B))
probe("a ragged grid is captioned as a range",
      lambda: "32–40 episodes" in figures.episode_caption({
          "cells": {"a": {"n": 40, "n_repeats": 5, "n_starved": 0},
                    "b": {"n": 32, "n_repeats": 4, "n_starved": 0}},
          "per_task": {}}))
probe("an interaction that excludes zero is not captioned as crossing it",
      lambda: "cross zero" not in figures.interaction_caption(
          REPORT_A, sorted(REPORT_A["interaction"].items())))
probe("the caption counts the intervals that exclude zero",
      lambda: "1 of 2 intervals excludes zero" in figures.interaction_caption(
          REPORT_A, sorted(REPORT_A["interaction"].items())),
      lambda: figures.interaction_caption(
          REPORT_A, sorted(REPORT_A["interaction"].items())))
probe("all-crossing is stated as all-crossing",
      lambda: "All 1 intervals cross zero." in figures.interaction_caption(
          REPORT_B, sorted(REPORT_B["interaction"].items()))
      or "The interval crosses zero." in figures.interaction_caption(
          REPORT_B, sorted(REPORT_B["interaction"].items())))
probe("an empty ladder says so",
      lambda: "No interaction" in figures.interaction_caption(REPORT_A, []))

import re
import tempfile as _tf


def _render_interaction(report):
    with _tf.TemporaryDirectory() as d:
        path = os.path.join(d, "i.svg")
        figures.interaction_svg(report, path)
        return open(path).read()


probe("the rendered SVG does not carry the old literal caption",
      lambda: "Every interval crosses zero" not in _render_interaction(REPORT_A))
probe("the rendered SVG counts what it drew",
      lambda: "1 of 2 intervals excludes zero" in _render_interaction(REPORT_A))


def _render_interaction_via_report(report, source):
    with _tf.TemporaryDirectory() as d:
        figures.from_report(report, d, source=source)
        return open(os.path.join(d, "interaction.generated.svg")).read()


# The paper says every generated figure names the report it was drawn from.
# The interaction figure used to be the one that did not.
probe("the interaction figure names its source report",
      lambda: "Generated from stats-all3.json." in _render_interaction_via_report(
          REPORT_A, "stats-all3.json"))


def _render_deltas(nrep):
    """Render repeat_deltas for a grid with `nrep` repeats and return the SVG."""
    rates_full = {str(r): (0.5 if r % 2 else 1.0) for r in range(nrep)}
    rates_base = {str(r): 0.0 for r in range(nrep)}
    report = {"cells": {"qwen3.8:27b|full": {"rates": rates_full},
                        "qwen3.8:27b|baseline": {"rates": rates_base},
                        "hf.co/x/Ornith-1.5-35B-A3B-GGUF:Q8_0|full": {"rates": rates_full},
                        "hf.co/x/Ornith-1.5-35B-A3B-GGUF:Q8_0|baseline": {"rates": rates_base}}}
    with _tf.TemporaryDirectory() as d:
        path = os.path.join(d, "d.svg")
        figures.repeat_deltas_svg(report, path, source="stats-v2.json")
        return open(path).read()


THREE_ARMS = {"cells": {
    f"{m}|{c}": {"mean": 0.5, "lo": 0.4, "hi": 0.6,
                 "rates": {"0": (0.875 if c == "full" and "gpt" in m else 0.5),
                           "1": (0.0 if c == "full" and "gpt" in m else 0.5)}}
    for m in ("qwen3.8:27b", "hf.co/x/Ornith-1.5-35B-A3B-GGUF:Q8_0",
              "cerebras:gpt-oss-120b")
    for c in ("full", "baseline")}}
THREE_ARMS["cells"]["cerebras:gpt-oss-120b|baseline"]["rates"] = {"0": 0.0, "1": 0.375}


def _render_deltas_under_hashseed(seed):
    """Render Figure 4 in a fresh interpreter with a given PYTHONHASHSEED."""
    import subprocess
    code = ("import json, sys, figures; "
            "figures.repeat_deltas_svg(json.loads(sys.argv[1]), sys.argv[2])")
    with _tf.TemporaryDirectory() as d:
        path = os.path.join(d, "d.svg")
        subprocess.run([sys.executable, "-c", code, json.dumps(THREE_ARMS), path],
                       check=True, cwd=os.path.dirname(os.path.abspath(__file__)),
                       env={**os.environ, "PYTHONHASHSEED": str(seed)})
        return open(path).read()


# Arm order came from iterating a set, so which arm got which colour depended on
# the interpreter's hash seed: two builds of the same report could disagree.
probe("Figure 4 is byte-identical across hash seeds",
      lambda: len({_render_deltas_under_hashseed(s) for s in range(6)}) == 1)
probe("Figure 4 colours each arm as Figure 3 does",
      lambda: all(figures._colour_for(m, figures._arm_order(THREE_ARMS["cells"]))
                  == figures._colour_for(m, ["qwen3.8:27b", "cerebras:gpt-oss-120b",
                                             "hf.co/x/Ornith-1.5-35B-A3B-GGUF:Q8_0"])
                  for m in ("qwen3.8:27b", "cerebras:gpt-oss-120b",
                            "hf.co/x/Ornith-1.5-35B-A3B-GGUF:Q8_0")))
# A delta of +0.875 was drawn at y=-20, outside the canvas: the point existed
# in the file and nowhere on the page.
probe("every Figure 4 point lies on the canvas",
      lambda: all(0 <= float(v) <= 340 for v in re.findall(
          r'<circle cx="[-\d.]+" cy="([-\d.]+)"', _render_deltas_under_hashseed(0))),
      lambda: re.findall(r'cy="(-[\d.]+)"', _render_deltas_under_hashseed(0)))
probe("every Figure 4 point lies inside the plot area",
      lambda: all(70 <= float(v) <= 300 for v in re.findall(
          r'<circle cx="[-\d.]+" cy="([-\d.]+)"', _render_deltas_under_hashseed(0))))


def _render_all(report, source="r.json"):
    """Every generated figure for `report`, as {filename: svg}."""
    with _tf.TemporaryDirectory() as d:
        figures.from_report(report, d, source=source)
        return {f: open(os.path.join(d, f)).read() for f in sorted(os.listdir(d))}


_PAPER = os.path.join(os.path.dirname(os.path.abspath(__file__)), "paper")
for _name in ("stats-v2.json", "stats-all3.json"):
    _real = json.load(open(os.path.join(_PAPER, _name)))
    for _fig, _svg in _render_all(_real, _name).items():
        # Figure 3's one-line subtitle ran ~90 units past a 1,092-unit canvas.
        probe(f"{_fig} from {_name} fits its canvas with a margin",
              lambda s=_svg: figures.overflow(s, pad=4) == [],
              lambda s=_svg: figures.overflow(s, pad=4)[:3])

WIDE = {"interaction": {"no-extraordinarily-long-flag": {
    "delta_weak_minus_strong": -0.30, "lo": -0.55, "hi": 0.05}}, "cells": {}}
probe("an interaction interval wider than 0.40 stays on its axis",
      lambda: figures.overflow(_render_interaction(WIDE), pad=4) == []
      and not re.search(r'<line x1="-', _render_interaction(WIDE)),
      lambda: figures.overflow(_render_interaction(WIDE), pad=4))
probe("the axis reaches the widest endpoint",
      lambda: ">-60</text>" in _render_interaction(WIDE))
probe("Ornith has one colour across the two-arm and three-arm figures",
      lambda: figures._colour_for("hf.co/x/Ornith-1.5-35B-A3B-GGUF:Q8_0",
                                  ["qwen3.8:27b", "hf.co/x/Ornith-1.5-35B-A3B-GGUF:Q8_0"])
      == figures._colour_for("hf.co/x/Ornith-1.5-35B-A3B-GGUF:Q8_0",
                             ["qwen3.8:27b", "cerebras:gpt-oss-120b",
                              "hf.co/x/Ornith-1.5-35B-A3B-GGUF:Q8_0"]))
probe("an unknown arm does not take a studied arm's colour",
      lambda: figures._colour_for("llama:x", ["qwen3.8:27b", "llama:x"])
      not in {c for _, c in figures.ARM_COLOURS})


# Paper probes. The supplementary archive ships bench/ without the manuscript
# and without prepare_body.py, so these are registered first and run only when
# both are present; otherwise the block reports one SKIP line and counts none of
# them as passes. When the files ARE present, a prepare_body that fails to import
# is a failure, not a skip.
_PAPER_PROBES = []


def paper_probe(name, fn, detail=""):
    _PAPER_PROBES.append((name, fn, detail))


def _read(name):
    with open(os.path.join(_PAPER, name), encoding="utf-8") as f:
        return f.read()


# A hand-numbered citation: [n] or [n, locator] with n a reference number.
# CI intervals ([90.0, 98.8]) and data lists ([1175, 4250, ...]) are not.
_NUMERIC_CITE = re.compile(r"\[(\d{1,2})(?:, [A-Za-z§][^\]\n]*)?\](?!\()")


def _numeric_cites(text):
    return [m.group(0) for m in _NUMERIC_CITE.finditer(text) if 1 <= int(m.group(1)) <= 24]


_n_fig = lambda: len(re.findall(r"^\*\*Figure \d+\.\*\*", _MS, re.M))  # noqa: E731
_n_tab = lambda: len(re.findall(r"^\*\*Table \d+\.\*\*", _MS, re.M))   # noqa: E731
# Figure 1's caption was a loose paragraph and printed a page after its figure.
paper_probe("every Figure/Table caption is folded into its float",
            lambda: _pb.attach_captions(_MS)[1:] == (_n_fig(), _n_tab())
            and _n_fig() and _n_tab(),
            lambda: (_pb.attach_captions(_MS)[1:], _n_fig(), _n_tab()))
paper_probe("a caption with no float next to it fails the build",
            lambda: _raises(lambda: _pb.attach_captions("text\n\n**Figure 9.** orphan\n"),
                            _pb.BuildError))
paper_probe("the review body carries no commit hash",
            lambda: "82e453a" not in _pb.prepare(_MS, "tmlr-review"))
paper_probe("the preprint body keeps it",
            lambda: "82e453a" in _pb.prepare(_MS, "tmlr-preprint"))
paper_probe("the TMLR abstract is lifted out of the body",
            lambda: _pb.prepare(_MS, "tmlr-review").startswith("---\nabstract: |\n")
            and "## Abstract" not in _pb.prepare(_MS, "tmlr-review"))
paper_probe("the review body has no acknowledgments (TMLR: add after acceptance)",
            lambda: "## Acknowledgments" not in _pb.prepare(_MS, "tmlr-review")
            and "## Acknowledgments" in _pb.prepare(_MS, "tmlr-preprint"))
paper_probe("the review body does not point at 'this repository'",
            lambda: "this repository" not in _pb.prepare(_MS, "tmlr-review"))
# A standalone preprint PDF (arXiv, alphaXiv) has no "this repository".
for _named in ("article", "tmlr-preprint"):
    paper_probe(f"the {_named} body names the public repository by URL",
                lambda m=_named: _pb.REPO_URL in _pb.prepare(_MS, m)
                and "this repository" not in _pb.prepare(_MS, m))
paper_probe("the review body does not carry the repository URL",
            lambda: _pb.REPO_URL not in _pb.prepare(_MS, "tmlr-review"))
paper_probe("a second 'this repository' fails a standalone build",
            lambda: _raises(lambda: _pb.resolve_repository(
                _pb.CODE_PHRASE + ". See this repository."), _pb.BuildError))
paper_probe("an unanticipated hash occurrence fails the review build",
            lambda: _raises(lambda: _pb.withhold_hash("see 82e453a"), _pb.BuildError))

# Citations: hand-numbered [n] markers became BibTeX keys cited through natbib.
paper_probe("the manuscript carries no hand-numbered citation markers",
            lambda: _numeric_cites(_MS) == [], lambda: _numeric_cites(_MS)[:5])
paper_probe("the non-citation brackets survived the conversion",
            lambda: "[1175, 4250, 89900, 125000, 250000]" in _MS
            and "[90.0, 98.8]" in _MS and "[+0." in _MS)
paper_probe("references.bib is pure ASCII (TeX escapes for diacritics)",
            lambda: _read("references.bib").isascii(),
            lambda: sorted({c for c in _read("references.bib") if not c.isascii()}))
# The count is not fixed (the bibliography grows); what must hold is one entry
# per key, and exactly one Appendix B verification row per entry.
paper_probe("references.bib defines each key once",
            lambda: len(_pb.bib_keys(_read("references.bib")))
            == len(set(_pb.bib_keys(_read("references.bib")))),
            lambda: sorted(k for k in _pb.bib_keys(_read("references.bib"))
                           if _pb.bib_keys(_read("references.bib")).count(k) > 1))
paper_probe("every references.bib entry has exactly one Appendix B verification row",
            lambda: all(len(re.findall(rf"^\| @{re.escape(k)} \|", _MS, re.M)) == 1
                        for k in _pb.bib_keys(_read("references.bib"))),
            lambda: [k for k in _pb.bib_keys(_read("references.bib"))
                     if len(re.findall(rf"^\| @{re.escape(k)} \|", _MS, re.M)) != 1])
paper_probe("every cited key is defined in references.bib",
            lambda: _pb.cited_keys(_MS) - set(_pb.bib_keys(_read("references.bib"))) == set(),
            lambda: _pb.cited_keys(_MS) - set(_pb.bib_keys(_read("references.bib"))))
paper_probe("every references.bib entry is cited",
            lambda: set(_pb.bib_keys(_read("references.bib"))) - _pb.cited_keys(_MS) == set(),
            lambda: set(_pb.bib_keys(_read("references.bib"))) - _pb.cited_keys(_MS))
paper_probe("narrative citations survive as @key (natbib renders 'Lee et al. (2026)')",
            lambda: "reported by @lee2026metaharness [App. B.3]." in _MS
            and re.search(r"(?<![\[;] )(?<!\[)@ernst2023registered argue", _MS))
for _mode in ("article", "tmlr-review", "tmlr-preprint"):
    paper_probe(f"the {_mode} body has exactly one bibliography, before the appendices",
                lambda m=_mode: _pb.prepare(_MS, m).count("\\bibliography{") == 1
                and _pb.prepare(_MS, m).index("\\bibliography{references}")
                < _pb.prepare(_MS, m).index("## Appendix A"),
                lambda m=_mode: _pb.prepare(_MS, m).count("\\bibliography{"))
    paper_probe(f"the {_mode} body leaves the style to its template",
                lambda m=_mode: "\\bibliographystyle" not in _pb.prepare(_MS, m))
# pandoc --natbib drops a section sign from a narrative locator: `@k [§B.3]`
# became \citet[B.3]{k}, printed "Lee et al. (2026, B.3)".
paper_probe("no narrative citation carries a section-sign locator",
            lambda: not re.search(r"(?<!\[)@[\w:-]+ \[§", _MS),
            lambda: re.findall(r"(?<!\[)@[\w:-]+ \[§[^\]]*\]", _MS))
paper_probe("a surviving numeric marker fails the build",
            lambda: _raises(lambda: _pb.prepare(_MS + "\nsee [3].\n", "article"),
                            _pb.BuildError))
paper_probe("a second bibliography fails the build",
            lambda: _raises(lambda: _pb.prepare(
                _MS + "\n```{=latex}\n\\bibliography{references}\n```\n", "article"),
                _pb.BuildError))
paper_probe("a key missing from references.bib fails the build",
            lambda: _raises(lambda: _pb.check_citations("see @nobody1999x.",
                                                        _read("references.bib")),
                            _pb.BuildError))
paper_probe("an uncited references.bib entry fails the build",
            lambda: _raises(lambda: _pb.check_citations("see @lee2026metaharness.",
                                                        _read("references.bib")),
                            _pb.BuildError))
paper_probe("the TMLR template owns the tmlr style, once",
            lambda: _read("tmlr/template.tex").count("\\bibliographystyle{tmlr}") == 1
            and _read("tmlr/template.tex").count("\\bibliographystyle") == 1)
_sh_code = lambda: re.sub(r"(?m)^\s*#.*$", "", _read("build_pdf.sh"))  # noqa: E731
paper_probe("the article build names plainnat and never hands pandoc a bibliography",
            lambda: "biblio-style=plainnat" in _sh_code()
            and "--bibliography" not in _sh_code()
            and "--natbib" in _sh_code())
paper_probe("the build fails closed on undefined citations",
            lambda: "There were undefined references" in _read("build_pdf.sh")
            and "(?)" in _read("build_pdf.sh"))

print("the paper body is prepared for LaTeX without losing captions, identity or citations")
_PAPER_MISSING = [f for f in ("harness_architecture.md", "prepare_body.py")
                  if not os.path.exists(os.path.join(_PAPER, f))]
if _PAPER_MISSING:
    print(f"SKIP {len(_PAPER_PROBES)} paper probes: "
          f"{' and '.join(_PAPER_MISSING)} not present (supplementary archive)")
else:
    sys.path.insert(0, _PAPER)
    try:
        import prepare_body as _pb  # noqa: E402
    except Exception as _e:                                 # noqa: BLE001
        check("prepare_body imports", False, f"{type(_e).__name__}: {_e}")
    _MS = _read("harness_architecture.md").split("\n", 1)[1]
    for _name, _fn, _detail in _PAPER_PROBES:
        probe(_name, _fn, _detail)


def _legend_ys(svg):
    """y of every legend swatch: the <rect> elements that are not the canvas."""
    return [float(m) for m in re.findall(r'<rect x="[-\d.]+" y="([\d.]+)" width="10"', svg)]


probe("the delta figure no longer claims the superseded protocol in its title",
      lambda: "frozen protocol" not in _render_deltas(20),
      lambda: [l for l in _render_deltas(20).splitlines() if "Paired" in l])
probe("the legend sits above the plot area, not inside it",
      # plot top is y=70; a swatch at or below that overlaps the series, which
      # is what happened at 20 repeats when the legend was pinned to the right.
      lambda: _legend_ys(_render_deltas(20)) and
              all(y + 10 <= 70 for y in _legend_ys(_render_deltas(20))),
      lambda: _legend_ys(_render_deltas(20)))
probe("the legend clears the plot at 5 repeats too",
      lambda: all(y + 10 <= 70 for y in _legend_ys(_render_deltas(5))),
      lambda: _legend_ys(_render_deltas(5)))
probe("both series are named in the legend",
      lambda: "qwen3.8" in _render_deltas(20) and "Ornith" in _render_deltas(20))
probe("the model name is not truncated mid-token",
      lambda: "Ornith-1.5-35B-A3B" in _render_deltas(20),
      lambda: re.findall(r">(Ornith[^<]*)<", _render_deltas(20)))
probe("the delta figure names the report it was rendered from",
      lambda: "stats-v2.json" in _render_deltas(20))
probe("a ladder that all crosses zero is rendered as such",
      lambda: "crosses zero" in _render_interaction(REPORT_B)
      or "cross zero" in _render_interaction(REPORT_B))


def _render_pass_rates(report):
    with _tf.TemporaryDirectory() as d:
        figures.from_report(report, d)
        return open(os.path.join(d, "pass_rates.generated.svg")).read()


probe("the rendered pass-rate SVG does not carry the old literal shape",
      lambda: "40 episodes per cell (8 tasks &#215; 5 pinned seeds)"
      not in _render_pass_rates(REPORT_B))
probe("it carries this report's shape instead",
      lambda: "12 episodes per cell (4 tasks &#215; 3 pinned seeds)"
      in _render_pass_rates(REPORT_B))

print("B3 figures never render by accident")
import inspect
probe("from_report has no default output directory",
      lambda: inspect.signature(figures.from_report)
      .parameters["outdir"].default is inspect.Parameter.empty)
probe("an empty output directory is refused",
      lambda: _raises(lambda: figures.from_report(REPORT_A, ""), ValueError))
probe("compare.py exposes an explicit --figures flag",
      lambda: "--figures" in __import__("compare").main.__doc__ if
      __import__("compare").main.__doc__ else
      "--figures" in inspect.getsource(__import__("compare").main))
probe("compare.py's json-out path no longer imports figures",
      lambda: "from figures import from_report"
      not in inspect.getsource(__import__("compare").main).split("--figures")[0])

print("json output is always valid JSON")
import compare as _cmp
probe("a nan becomes null and is named",
      lambda: _cmp.json_safe({"a": float("nan"), "b": 1.0})
      == ({"a": None, "b": 1.0}, ["report.a"]))
probe("infinities are caught too",
      lambda: _cmp.json_safe([float("inf"), float("-inf")])[0] == [None, None])
probe("nested paths are reported",
      lambda: _cmp.json_safe({"x": {"y": [1.0, float("nan")]}})[1]
      == ["report.x.y[1]"])
probe("clean documents are untouched",
      lambda: _cmp.json_safe({"a": [1, "s", True, None]})
      == ({"a": [1, "s", True, None]}, []))
probe("the cleaned document survives allow_nan=False",
      lambda: json.dumps(_cmp.json_safe(
          {"a": float("nan"), "b": [float("inf")]})[0], allow_nan=False)
      == '{"a": null, "b": [null]}')
probe("an uncleaned document would not have",
      lambda: _raises(lambda: json.dumps({"a": float("nan")}, allow_nan=False),
                      ValueError))

# ---------------------------------------------------------------------------
# Audit findings H1, M1, M3, M6, L2, L3, L6 (bench/paper/AUDIT.md). Every block
# below failed against the code as it stood when the audit was written.
import contextlib as _ctx
import io as _io

_FLAGS = {f: True for f in ("envboot", "nativetools", "outcap", "checklist",
                            "verifygate", "loopbreak", "groundfs")}
_PROTO = {"max_steps": 0, "max_wall": 1800, "num_ctx": 32768}


def _row(task, rep, passed, stop="finished", errors=None, steps=5, tokens=100):
    return {"task": task, "rep": rep, "seed": rep, "passed": passed,
            "stop_reason": stop, "errors": errors or [], "steps": steps,
            "output_tokens": tokens}


def _cell_run(model, cfg, rows):
    return {"dir": f"{model}__{cfg}__t", "model": model,
            "config": dict(_FLAGS, name=cfg), "protocol": dict(_PROTO),
            "rows": rows}


def _grid(model, cfg, reps, tasks, passed):
    """One cell: every (rep, task) scored, `passed(task, rep)` decides."""
    return _cell_run(model, cfg, [_row(t, r, bool(passed(t, r)))
                                  for r in range(reps) for t in tasks])


def _report(runs, trials=40):
    """stats_report, quietly. The printed tables are not under test here."""
    with _ctx.redirect_stdout(_io.StringIO()):
        return _cmp.stats_report(runs, coverage_trials=trials)


_T4 = ["a", "b", "c", "d"]

print("H1 §7 infrastructure-failure dual report")
is_infra_failure = _need("is_infra_failure")
probe("a non-timeout serving error is an infrastructure failure",
      lambda: is_infra_failure(_row("a", 0, False, "error:ModelError",
                                    ["ModelError: HTTP 500"])))
probe("an account refusal is one too",
      lambda: is_infra_failure(_row("a", 0, False, "error:AccountRefused")))
probe("a timeout named in the error text is not (it stays, per §6/§7)",
      lambda: not is_infra_failure(_row("a", 0, False, "error:ModelError",
                                        ["ModelError: timed out"])))
probe("a starved first-turn timeout is not (it is already excluded)",
      lambda: not is_infra_failure(_row("a", 0, False, "error:ModelError",
                                        ["TimeoutError: timed out"],
                                        steps=1, tokens=0)))
probe("an ordinary stop is not",
      lambda: not is_infra_failure(_row("a", 0, False, "context_exhausted")))

_H1_FULL = [_row(t, r, t in ("a", "b")) for r in range(3) for t in _T4]
_H1_FULL[3] = _row("d", 0, False, "error:ModelError", ["ModelError: HTTP 500"])
# An errored episode can still pass: the final verifier always runs.
_H1_FULL[6] = _row("c", 1, True, "error:ModelError", ["ModelError: bad body"])
_H1_FULL[7] = _row("d", 1, False, "error:ModelError", ["ModelError: timed out"])
_H1_BASE = [_row(t, r, t == "a") for r in range(3) for t in _T4]
try:
    _H1R = _report([_cell_run("m", "full", _H1_FULL),
                    _cell_run("m", "baseline", _H1_BASE)])
except Exception as _e:                                     # noqa: BLE001
    _H1R = {"_error": repr(_e)}
_sens = lambda: _H1R["sensitivity"]["cells"]["m|full"]      # noqa: E731
probe("the report carries a sensitivity section", lambda: "sensitivity" in _H1R,
      lambda: sorted(_H1R))
probe("the infrastructure-failure rate is per cell and counts only non-timeout errors",
      lambda: _sens()["n_infra"] == 2 and abs(_sens()["infra_failure_rate"] - 2 / 12) < 1e-12,
      lambda: _sens())
probe("errored rows that passed are counted, not assumed failed",
      lambda: _sens()["n_infra_passed"] == 1, lambda: _sens())
probe("the sensitivity rate is passes/(n - infra) and differs from the primary",
      lambda: abs(_sens()["mean"] - 6 / 10) < 1e-12
      and abs(_H1R["cells"]["m|full"]["mean"] - 7 / 12) < 1e-12,
      lambda: (_sens(), _H1R["cells"]["m|full"]["mean"]))
probe("the sensitivity rate has its own interval",
      lambda: _sens()["lo"] <= _sens()["mean"] <= _sens()["hi"])
probe("a cell with no infrastructure failure is unchanged by the sensitivity pass",
      lambda: _H1R["sensitivity"]["cells"]["m|baseline"]["mean"]
      == _H1R["cells"]["m|baseline"]["mean"]
      and _H1R["sensitivity"]["cells"]["m|baseline"]["n_infra"] == 0)
probe("the full-vs-baseline delta is re-derived under the sensitivity rule",
      lambda: "m|baseline" in _H1R["sensitivity"]["deltas"],
      lambda: _H1R["sensitivity"].get("deltas"))
probe("and the confirmatory decision is re-taken at the same corrected level",
      lambda: _H1R["sensitivity"]["confirmatory"]["H1|m|baseline"]["level"]
      == _H1R["confirmatory"]["H1|m|baseline"]["level"])
probe("the primary analysis is untouched by the sensitivity pass",
      lambda: _H1R["cells"]["m|full"]["n_usable"] == 12)

print("M1 the confirmatory family size is pinned")
_M1 = ([_grid(m, "full", 5, _T4, lambda t, r: t != "d" or r % 2)
        for m in ("qwen3.8:27b", "hf.co/x/Ornith")]
       + [_grid(m, "baseline", 5, _T4, lambda t, r: t in ("a", "b"))
          for m in ("qwen3.8:27b", "hf.co/x/Ornith")]
       + [_grid(m, "no-outcap", 5, _T4, lambda t, r: t != "c")
          for m in ("qwen3.8:27b", "hf.co/x/Ornith")])
try:
    _M1R = _report(_M1)
except Exception as _e:                                     # noqa: BLE001
    _M1R = {"_error": repr(_e)}
# Preregistration §5 registered k=3 (H1 x 2 models + ONE H2 test). The code,
# the paper and stats-v2.json test H2 on every model: k=4 at 98.7%. That is a
# recorded deviation (more conservative, no verdict moves); this pins the
# published behaviour so it cannot drift silently in either direction.
probe("the registered model pair yields a 4-test family",
      lambda: {v["n_tests"] for v in _M1R["confirmatory"].values()} == {4}
      and len(_M1R["confirmatory"]) == 4,
      lambda: {k: v["n_tests"] for k, v in _M1R.get("confirmatory", {}).items()})
probe("decided at the 98.7% Šidák level the paper states",
      lambda: all(abs(v["level"] - 98.72585449014338) < 1e-9
                  for v in _M1R["confirmatory"].values()))

print("L2 a confirmatory claim needs lo > 0 and a real interval")
_L2 = [_grid("m", "full", 5, _T4, lambda t, r: t in ("a", "b")),
       _grid("m", "baseline", 5, _T4, lambda t, r: t == "a"),
       _grid("m", "no-outcap", 5, _T4, lambda t, r: t in ("a", "b"))]
try:
    _L2R = _report(_L2)
except Exception as _e:                                     # noqa: BLE001
    _L2R = {"_error": repr(_e)}
probe("a zero-width [0, 0] H2 interval is not 'supported'",
      lambda: _L2R["confirmatory"]["H2|m|no-outcap"]["supported"] is False,
      lambda: _L2R.get("confirmatory", {}).get("H2|m|no-outcap"))
probe("nor is a zero-width interval above zero for H1",
      lambda: _L2R["confirmatory"]["H1|m|baseline"]["supported"] is False
      and _L2R["confirmatory"]["H1|m|baseline"]["lo"] > 0,
      lambda: _L2R.get("confirmatory", {}).get("H1|m|baseline"))
probe("and the verdict says why",
      lambda: "no observed variance" in (
          _L2R["confirmatory"]["H1|m|baseline"].get("degenerate") or ""))
def stats_supported_probe():
    """What compare decides for 20 zero deltas, via the same decision helper."""
    decide = getattr(_cmp, "_decide", None)
    if decide is None:
        raise AttributeError("compare._decide does not exist")
    return decide([0.0] * 20, 0.0, 0.0)[0] is False


probe("the probe's case: 20 identical deltas at the k=4 level",
      lambda: stats_supported_probe())


print("M3 coverage is audited per interval shape")
family_wise_error_over = _need("family_wise_error_over")
probe("a mixed family multiplies per-interval coverages",
      lambda: abs(family_wise_error_over([0.823] * 12 + [0.941] * 4)
                  - (1 - 0.823 ** 12 * 0.941 ** 4)) < 1e-12)
probe("a uniform family agrees with family_wise_error",
      lambda: abs(family_wise_error_over([0.823] * 16)
                  - family_wise_error(16, 0.823)) < 1e-12)
probe("a coverage outside [0,1] is refused in a mixed family too",
      lambda: _raises(lambda: family_wise_error_over([0.9, 1.2]), ValueError))
# 12 five-rep and 12 twenty-rep cells, the shape of stats-all3.json in miniature.
_M3 = ([_grid("five", c, 5, _T4, lambda t, r: t != "d" or r % 2)
        for c in ("full", "baseline", "no-outcap")]
       + [_grid("twenty", c, 20, _T4, lambda t, r: (t, r % 3) != ("d", 0))
          for c in ("full", "baseline", "no-outcap")])
try:
    _M3R = _report(_M3, trials=30)
except Exception as _e:                                     # noqa: BLE001
    _M3R = {"_error": repr(_e)}
probe("a mixed ladder does not report one coverage for every interval",
      lambda: _M3R["coverage"]["measured"] is None
      and "measured_per_interval_coverage" not in _M3R["multiplicity"],
      lambda: {k: _M3R.get("coverage", {}).get(k) for k in ("measured", "n_repeats")})
probe("it audits each distinct (n_repeats, n_tasks) shape",
      lambda: sorted((s["n_repeats"], s["n_tasks"], s["n_intervals"])
                     for s in _M3R["coverage"]["by_shape"])
      == [(5, 4, 2), (20, 4, 2)],
      lambda: _M3R.get("coverage", {}).get("by_shape"))
probe("and the family-wise rate is 1 - prod(coverage_i) over intervals",
      lambda: abs(_M3R["multiplicity"]["fwer_at_measured_coverage"]
                  - family_wise_error_over(
                      [s["measured"] for s in _M3R["coverage"]["by_shape"]
                       for _ in range(s["n_intervals"])])) < 1e-12)
_M3S = _report(_M3[:3], trials=30)
probe("a single-shape ladder keeps the scalar coverage block",
      lambda: _M3S["coverage"]["measured"] is not None
      and "by_shape" not in _M3S["coverage"]
      and _M3S["multiplicity"]["fwer_at_measured_coverage"]
      == family_wise_error(2, _M3S["coverage"]["measured"]),
      lambda: _M3S["coverage"])

def _grouped_problems(runs):
    try:
        _cmp.grouped(runs)
    except _cmp.CellMergeError as e:
        return e.problems
    return []


print("M6 paired deltas align (rep, task) inside every repeat")
_M6_FULL = [_row(t, r, True) for r in range(3) for t in _T4
            if not (r == 1 and t in ("c", "d"))]
_M6_ABL = [_row(t, r, t in ("a", "b")) for r in range(3) for t in _T4]
probe("a repeat scored on different tasks in the two arms is refused",
      lambda: _raises(lambda: _cmp.grouped([_cell_run("m", "full", _M6_FULL),
                                            _cell_run("m", "no-x", _M6_ABL)]),
                      _cmp.CellMergeError))
probe("and the refusal names the repeat",
      lambda: any("rep 1" in p for p in _grouped_problems(
          [_cell_run("m", "full", _M6_FULL), _cell_run("m", "no-x", _M6_ABL)])))


print("L3 malformed rows are refused, not counted")
probe("pass_counts refuses a string 'false' rather than scoring it a pass",
      lambda: _raises(lambda: pass_counts_by_repeat(
          [{"task": "a", "rep": 0, "passed": "false"}]), ValueError))
probe("grouped() refuses mixed '1'/1 repeat indices instead of a TypeError",
      lambda: _raises(lambda: _cmp.grouped([
          _cell_run("m", "full", [_row("a", 0, True), dict(_row("a", 1, True), rep="1")]),
          _cell_run("m", "no-x", [_row("a", 0, False), _row("a", 1, False)])]),
          _cmp.CellMergeError))
_nan = float("nan")
probe("bootstrap_ci refuses a NaN sample",
      lambda: _raises(lambda: bootstrap_ci([0.5, _nan, 0.7, 0.6, 0.4], n_boot=200),
                      ValueError))
probe("bootstrap_ci refuses an infinite sample",
      lambda: _raises(lambda: bootstrap_ci([0.5, float("inf")], n_boot=200), ValueError))
probe("ci_degeneracy refuses NaN rather than returning None",
      lambda: _raises(lambda: ci_degeneracy([_nan] * 5), ValueError))
probe("interaction refuses NaN",
      lambda: _raises(lambda: _inter([0.1, _nan], [0.0, 0.1], n_boot=50), ValueError))
probe("an empty sample is still an honest nan, not an error",
      lambda: bootstrap_ci([])[0] != bootstrap_ci([])[0])


def _load_one(rows):
    """compare.load over a throwaway results tree holding one summary."""
    with _tf.TemporaryDirectory() as d:
        os.makedirs(os.path.join(d, "m__full__t"))
        with open(os.path.join(d, "m__full__t", "summary.json"), "w") as f:
            json.dump({"model": "m", "config": dict(_FLAGS, name="full"),
                       "rows": rows}, f)
        old, _cmp.RESULTS = _cmp.RESULTS, d
        try:
            return _cmp.load()
        finally:
            _cmp.RESULTS = old


probe("load refuses a string repeat index",
      lambda: _raises(lambda: _load_one([_row("a", "1", True)]), _cmp.CellMergeError))
probe("load refuses passed='false'",
      lambda: _raises(lambda: _load_one([_row("a", 0, "false")]), _cmp.CellMergeError))
probe("load refuses a row with no verdict",
      lambda: _raises(lambda: _load_one([{"task": "a", "rep": 0}]), _cmp.CellMergeError))
probe("load refuses a boolean repeat index",
      lambda: _raises(lambda: _load_one([_row("a", True, True)]), _cmp.CellMergeError))
probe("load accepts a well-formed row",
      lambda: len(_load_one([_row("a", 0, True)])) == 1)

print("L6 arms are ranked by the weighted cell mean")
# Arm A's full cell is ragged: rep 0 scored 8 tasks (1 pass), rep 1 scored one
# (a pass). Unweighted mean of rates 0.5625 > B's 0.5; the weighted cell mean
# is 2/9, so A is the weaker arm.
_T8 = [f"t{i}" for i in range(8)]
_L6 = []
for _c in ("full", "baseline"):
    _L6.append(_cell_run("A", _c, [_row(t, 0, t == "t0") for t in _T8]
                         + [_row("t0", 1, _c == "full")]))
    _L6.append(_cell_run("B", _c, [_row(t, r, _T8.index(t) % 2 == 0)
                                   for r in range(2) for t in _T8]))
try:
    _L6R = _report(_L6, trials=20)
except Exception as _e:                                     # noqa: BLE001
    _L6R = {"_error": repr(_e)}
probe("the ragged arm's weighted mean ranks it weaker",
      lambda: _L6R["interaction"]["_arms"]["weaker"] == "A",
      lambda: _L6R.get("interaction", {}).get("_arms", _L6R.get("_error")))
probe("and the arm mean reported is the cell mean",
      lambda: _L6R["interaction"]["_arms"]["weaker_full_mean"]
      == _L6R["cells"]["A|full"]["mean"])

print()
print("inlined bootstrap draws are bit-identical to the randrange form")
import random as _random
from mh.stats_reference import ref_bootstrap_ci as _ref_bootstrap_ci
from mh.stats_reference import ref_interaction as _ref_interaction


_gen = _random.Random(20261010)
_same_ci = _same_inter = 0
_cases = 0
for _n in (2, 3, 4, 5, 7, 8, 9, 16, 17, 31, 33, 40):
    for _seed in (0, 1, 7, 12345):
        for _weighted in (False, True):
            _xs = [_gen.choice((0.0, 0.25, 1 / 3, 0.5, 0.9, 1.0)) for _ in range(_n)]
            _ys = [_gen.random() - 0.5 for _ in range(_n)]
            _w = [float(_gen.randint(1, 9)) for _ in range(_n)] if _weighted else None
            _cases += 1
            _got = bootstrap_ci(_xs, n_boot=300, rng_seed=_seed, weights=_w)
            _same_ci += _got == _ref_bootstrap_ci(_xs, 300, 0.05, _seed, _w)
            for _paired in (False, True):
                if _weighted and not _paired:
                    continue
                _r = interaction(_xs, _ys, n_boot=300, rng_seed=_seed,
                                 paired=_paired, weights=_w)
                _same_inter += ((_r["delta_weak_minus_strong"], _r["lo"], _r["hi"])
                                == _ref_interaction(_xs, _ys, 300, _seed, _paired, _w))
check("bootstrap_ci equals the randrange form over the grid",
      _same_ci == _cases, f"{_same_ci}/{_cases}")
check("interaction (paired and unpaired) equals the randrange form over the grid",
      _same_inter == _cases * 2 - _cases // 2, f"{_same_inter}")
_a, _b = [0.1, 0.4, 0.2], [0.0, 0.3, 0.1, 0.2, 0.5]
_ri = interaction(_a, _b, n_boot=300, rng_seed=3)
check("unequal arm lengths (unpaired) equal the randrange form",
      (_ri["delta_weak_minus_strong"], _ri["lo"], _ri["hi"])
      == _ref_interaction(_a, _b, 300, 3, False, None))

print()
print("explicit starved_serving classification & strict non-null legacy fallback")
from mh.runtime import is_starved_episode as _is_starved
check("explicit starved_serving=True is starved without timeout error text",
      _is_starved({"starved_serving": True, "steps": 1, "output_tokens": 0,
                   "stop_reason": "loop_error"}))
check("explicit starved_serving=False is NOT starved despite timeout text & zero tokens",
      not _is_starved({"starved_serving": False, "steps": 1, "output_tokens": 0,
                       "stop_reason": "wall_timeout",
                       "errors": ["episode timed out after 30s"]}))
check("legacy null-telemetry timeout is NOT starved (never dropped)",
      not _is_starved({"steps": None, "output_tokens": None,
                       "stop_reason": "timeout",
                       "errors": ["episode timed out after 30s"]}))
check("legacy partial-null telemetry timeout is NOT starved",
      not _is_starved({"steps": 1, "output_tokens": None,
                       "stop_reason": "wall_timeout"}))
_ext_rows = [
    {"task": "a", "rep": 0, "passed": True, "steps": None, "output_tokens": None,
     "stop_reason": "end_turn", "starved_serving": False},
    {"task": "b", "rep": 0, "passed": False, "steps": None, "output_tokens": None,
     "stop_reason": "timeout", "errors": ["episode timed out after 30s"],
     "starved_serving": False},
]
check("usable_rows retains external null-telemetry timeouts",
      len(usable_rows(_ext_rows)) == 2)
_ext_rates = pass_rates_by_repeat(_ext_rows)
check("external null-telemetry timeout counts as failure in pass_rates_by_repeat",
      abs(_ext_rates[0] - 0.5) < 1e-12, str(_ext_rates))

if FAIL:
    print(f"FAIL {len(FAIL)}/{len(PASS)+len(FAIL)}")
    sys.exit(1)
print(f"ok {len(PASS)} stats tests")
sys.exit(0)
