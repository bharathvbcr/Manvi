"""Cell assembly: pooling guards, end-to-end refusals, randomised stress.

No ollama and no GPU. Builds throwaway result trees under MH_RESULTS.
"""
import json
import os
import random
import subprocess
import sys
import tempfile

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from mh.pool import (CONFIG_FLAGS, PROTOCOL_KEYS, arm_drift, arms_drift, config_drift,
                     contrast_conflicts, contrast_drift, duplicate_episodes,
                     malformed_reps, merge_conflicts, pooled_drift,
                     protocol_drift, ragged_reps, rep_denominators, reps_of,
                     seed_conflicts, seed_reuse, source_conflicts, tasks_of,
                     unseeded_cells)

HERE = os.path.dirname(os.path.abspath(__file__))
from mh.checks import FAIL, PASS, check  # noqa: E402


# A complete protocol block, as run.py now writes one.
PROTO = {"max_steps": 0, "max_wall": 1800, "share_gpu": False, "num_ctx": 32768,
         "num_predict": 4096, "temperature": 0.6, "think": True,
         "env_node": "gh200-01", "env_gpu": "NVIDIA GH200 480GB",
         "env_platform": "Linux/aarch64", "env_ollama_version": "0.32.13"}
TASKS = ["alpha", "beta", "gamma", "delta"]
MODEL = "vendor/model:Q8"
OTHER = "vendor/other:Q4"


def src(dirname, reps, tasks=TASKS, proto=None, flags=None, cfg="full",
        seed_of=None, passed=None):
    """One results directory, as grouped() sees it."""
    seed_of = seed_of or (lambda r: r)
    passed = passed or (lambda t, r: True)
    rows = [{"task": t, "rep": rep, "seed": seed_of(rep),
             "passed": bool(passed(t, rep)), "steps": 5, "output_tokens": 100,
             "stop_reason": "finished", "wall_s": 10.0}
            for rep in reps for t in tasks]
    config = {f: True for f in CONFIG_FLAGS}
    config.update(name=cfg, max_steps=0, wall_s=1800)
    config.update(flags or {})
    return {"dir": dirname, "protocol": dict(proto or PROTO),
            "config": config, "rows": rows}


def write_tree(root, sources):
    for s in sources:
        d = os.path.join(root, s["dir"])
        os.makedirs(d, exist_ok=True)
        n = len(s["rows"])
        p_ = sum(1 for r in s["rows"] if r["passed"])
        summary = {"model": s.pop("_model", MODEL), "config": s["config"],
                   "n": n, "passed": p_,
                   "pass_rate": round(100.0 * p_ / n, 1) if n else 0.0,
                   "wall_s": round(sum(r["wall_s"] for r in s["rows"]), 1),
                   "output_tokens": sum((r.get("output_tokens") or 0) for r in s["rows"]),
                   "protocol": s["protocol"], "rows": s["rows"]}
        with open(os.path.join(d, "summary.json"), "w") as f:
            json.dump(summary, f)


def run_compare(root, *args):
    env = dict(os.environ, MH_RESULTS=root)
    return subprocess.run([sys.executable, os.path.join(HERE, "compare.py"), *args],
                          capture_output=True, text=True, env=env, cwd=HERE)


# --------------------------------------------------------------- pure helpers
print("helpers")
rows = src("d", [0, 1], TASKS)["rows"]
check("reps_of", reps_of(rows) == [0, 1])
check("tasks_of", tasks_of(rows) == sorted(TASKS))
check("rep_denominators", rep_denominators(rows) == {0: 4, 1: 4})
check("even reps are not ragged", ragged_reps(rows) == [])
check("short repeat is ragged", ragged_reps(rows + [{"task": "alpha", "rep": 2}]) == [2])
check("empty rows safe", reps_of([]) == [] and rep_denominators(None) == {})
check("protocol_drift clean", protocol_drift(PROTO, dict(PROTO)) == [])
check("protocol_drift on share_gpu",
      protocol_drift(PROTO, dict(PROTO, share_gpu=True)) == ["share_gpu"])
check("missing block is total drift",
      set(protocol_drift(PROTO, None)) == set(PROTOCOL_KEYS))
check("absent key counts as drift",
      protocol_drift(PROTO, {k: v for k, v in PROTO.items() if k != "think"}) == ["think"])
check("config_drift ignores runtime fields",
      config_drift({"name": "full", "max_steps": 0}, {"name": "full", "max_steps": 9}) == [])
check("config_drift catches a flag",
      config_drift({f: True for f in CONFIG_FLAGS},
                   dict({f: True for f in CONFIG_FLAGS}, outcap=False)) == ["outcap"])

# ------------------------------------------------------------ merge conflicts
print("merge conflicts")
check("single source never conflicts", merge_conflicts([src("a", [0, 1])]) == [])
check("empty never conflicts", merge_conflicts([]) == [])
check("disjoint reps pool cleanly",
      merge_conflicts([src("a", range(5)), src("b", range(5, 20))]) == [])

c = merge_conflicts([src("a", range(5)), src("b", range(3, 8))])
check("overlapping reps refused", any("rep(s) [3, 4]" in x for x in c), str(c))

c = merge_conflicts([src("a", range(5)),
                     src("b", range(5, 10), proto=dict(PROTO, share_gpu=True))])
check("protocol drift refused", any("protocol drift" in x for x in c), str(c))
check("drift names the values", any("share_gpu=False/True" in x for x in c), str(c))
check("drift waived by allow_drift",
      merge_conflicts([src("a", range(5)),
                       src("b", range(5, 10), proto=dict(PROTO, share_gpu=True))],
                      allow_drift=True) == [])

c = merge_conflicts([src("a", range(5)),
                     src("b", range(5, 10), proto=dict(PROTO, max_wall=3600))],
                    allow_drift=True)
check("allow_drift still refuses non-protocol faults",
      merge_conflicts([src("a", range(5)), src("b", range(4, 9))],
                      allow_drift=True) != [])

c = merge_conflicts([src("a", range(5)), src("b", range(5, 10), tasks=TASKS[:3])])
check("task-set mismatch refused", any("task sets differ" in x for x in c), str(c))
check("mismatch names the task", any("delta" in x for x in c), str(c))

c = merge_conflicts([src("a", range(5)), src("b", range(5, 10), flags={"outcap": False})])
check("same name different flags refused",
      any("different ablation flags" in x and "outcap" in x for x in c), str(c))

c = merge_conflicts([src("a", range(5)),
                     src("b", range(3, 8), tasks=TASKS[:2], flags={"outcap": False},
                         proto=dict(PROTO, think=False))])
check("every independent fault is reported", len(c) == 4, str(len(c)))

# order independence
a, b = src("a", range(5)), src("b", range(5, 20))
check("merge check is order independent",
      (merge_conflicts([a, b]) == []) == (merge_conflicts([b, a]) == []))

# three-way: fault between 2nd and 3rd must still surface
three = [src("a", range(5)), src("b", range(5, 10)), src("c", range(7, 12))]
check("three-way overlap caught", merge_conflicts(three) != [], str(merge_conflicts(three)))

check("pooled_drift empty when clean",
      pooled_drift([src("a", range(5)), src("b", range(5, 10))]) == [])
# --- arms_drift: the divergent arm need not be an extreme -------------------
# compare.py used to compare only the two INTERACTION arms (lowest and highest
# full-harness mean). With three arms and the odd one ranked between them, the
# check ran between the two matching arms, found nothing, and printed no
# caveat under a pass-rate table listing all three.
_LOCAL = dict(PROTO)
_HOSTED = dict(PROTO, num_ctx=65536, num_predict=16384, reasoning_effort="medium")

check("arms_drift is silent when every arm matches",
      arms_drift({"a": dict(_LOCAL), "b": dict(_LOCAL), "c": dict(_LOCAL)}) == [])
_mid = arms_drift({"weak": dict(_LOCAL), "mid": dict(_HOSTED), "strong": dict(_LOCAL)})
check("arms_drift catches a divergent MIDDLE arm",
      len(_mid) == 2 and all("num_ctx" in ks for _, _, ks in _mid),
      f"got {_mid}")
check("arms_drift names both offending pairs, not the matching one",
      sorted({p for a, b, _ in _mid for p in (a, b)}) == ["mid", "strong", "weak"]
      and all("mid" in (a, b) for a, b, _ in _mid),
      f"got {[(a, b) for a, b, _ in _mid]}")
check("arms_drift still handles the two-arm case",
      len(arms_drift({"a": dict(_LOCAL), "b": dict(_HOSTED)})) == 1)
check("arms_drift skips an arm with no recorded protocol",
      arms_drift({"a": dict(_LOCAL), "b": None}) == [])
check("arms_drift reports the differing keys, not just that some differ",
      "reasoning_effort" in arms_drift({"a": dict(_LOCAL), "b": dict(_HOSTED)})[0][2])
check("arms_drift asks arm_drift for each pair, not protocol_drift directly",
      arm_drift(_LOCAL, _HOSTED) == arms_drift({"a": dict(_LOCAL), "b": dict(_HOSTED)})[0][2])
check("arm_drift is silent when a pair agrees",
      arm_drift(_LOCAL, dict(_LOCAL)) == [])

check("pooled_drift finds a late pair",
      pooled_drift([src("a", range(5)), src("b", range(5, 10)),
                    src("c", range(10, 15), proto=dict(PROTO, think=False))]) == ["think"])

# The contamination that caused the revision-2 correction: an MLX/Metal run
# pooled into a CUDA contrast. Indistinguishable on disk until the serving
# host was recorded.
CUDA = dict(PROTO)
METAL = dict(PROTO, env_gpu="apple-metal/arm64", env_platform="Darwin/arm64",
             env_node="Mac-12582.lan", env_ollama_version="0.32.13")
c = merge_conflicts([src("cuda", range(5), proto=CUDA),
                     src("metal", range(5, 20), proto=METAL)])
check("Metal run refused into a CUDA pool", c != [], str(c))
check("refusal names the GPU", any("env_gpu" in x for x in c), str(c))
check("same host pools cleanly",
      merge_conflicts([src("a", range(5), proto=CUDA),
                       src("b", range(5, 20), proto=dict(CUDA))]) == [])
check("unrecorded host is drift, not agreement",
      "env_gpu" in protocol_drift(CUDA, {k: v for k, v in PROTO.items()
                                         if not k.startswith("env_")}))
check("a different node on the same GPU still drifts",
      protocol_drift(CUDA, dict(CUDA, env_node="gh200-02")) == ["env_node"])

# ------------------------------------------------------------ seed conflicts
print("seed/rep pairing")
clean = {(MODEL, "full"): src("a", range(5))["rows"],
         (MODEL, "no-outcap"): src("b", range(5))["rows"]}
check("matching seeds pair cleanly", seed_conflicts(clean) == [])

skewed = {(MODEL, "full"): src("a", range(5))["rows"],
          (MODEL, "no-outcap"): src("b", range(5), seed_of=lambda r: r + 100)["rows"]}
sc = seed_conflicts(skewed)
check("rep meaning two seeds refused", len(sc) == 5, str(sc))
check("seed conflict names both configs",
      all("full" in x and "no-outcap" in x for x in sc), str(sc))

crossmodel = {(MODEL, "full"): src("a", range(3))["rows"],
              (OTHER, "full"): src("b", range(3), seed_of=lambda r: r + 100)["rows"]}
check("different models may use different seeds", seed_conflicts(crossmodel) == [])
check("rows without a seed field are ignored",
      seed_conflicts({(MODEL, "full"): [{"task": "a", "rep": 0}]}) == [])

# --------------------------------------------------------------- end-to-end
print("end-to-end CLI")
with tempfile.TemporaryDirectory() as root:
    frozen = src("vendor_model_Q8__full__hard", range(5))
    ext = src("vendor_model_Q8__full__hard-ext", range(5, 20))
    abl_f = src("vendor_model_Q8__no-outcap__hard", range(5), cfg="no-outcap",
                flags={"outcap": False}, passed=lambda t, r: t != "alpha")
    abl_e = src("vendor_model_Q8__no-outcap__hard-ext", range(5, 20), cfg="no-outcap",
                flags={"outcap": False}, passed=lambda t, r: t != "alpha")
    write_tree(root, [frozen, ext, abl_f, abl_e])

    r = run_compare(root, "--tag", "hard")
    check("single tag succeeds", r.returncode == 0, r.stderr[-300:])

    out = os.path.join(root, "pooled.json")
    r = run_compare(root, "--tag", "hard,hard-ext", "--json-out", out)
    check("two tags pool", r.returncode == 0, r.stderr[-400:])
    if r.returncode == 0:
        rep = json.load(open(out))
        cell = rep["cells"][f"{MODEL}|full"]
        check("pooled cell has 20 repeats", cell["n_repeats"] == 20, str(cell["n_repeats"]))
        check("pooled cell has 80 episodes", cell["n"] == 80, str(cell["n"]))
        prov = rep["provenance"][f"{MODEL}|full"]
        check("provenance marks the pool", prov["pooled"] is True)
        check("provenance lists both dirs", len(prov["dirs"]) == 2, str(prov["dirs"]))
        check("provenance reps span 0-19", prov["reps"] == list(range(20)))
        check("provenance records no raggedness", prov["ragged_reps"] == [])
        check("drift not silently allowed", prov["protocol_drift_allowed"] is False)
        d = rep["deltas"][f"{MODEL}|no-outcap"]
        check("delta paired over 20 reps", d["n"] == 20, str(d["n"]))
        check("delta value is the known 1/4", abs(d["mean"] - 0.25) < 1e-9, str(d["mean"]))

    # a single tag must not silently see the extension
    r = run_compare(root, "--tag", "hard", "--json-out", os.path.join(root, "one.json"))
    one = json.load(open(os.path.join(root, "one.json")))
    check("unpooled cell stays at 5", one["cells"][f"{MODEL}|full"]["n_repeats"] == 5)
    check("unpooled provenance not marked pooled",
          one["provenance"][f"{MODEL}|full"]["pooled"] is False)

with tempfile.TemporaryDirectory() as root:
    write_tree(root, [src("vendor_model_Q8__full__hard", range(5)),
                      src("vendor_model_Q8__full__hard-ext", range(3, 8))])
    r = run_compare(root, "--tag", "hard,hard-ext")
    check("CLI refuses overlapping reps", r.returncode == 2, str(r.returncode))
    check("refusal explains the overlap", "rep(s) [3, 4]" in r.stderr, r.stderr[-300:])
    check("refusal goes to stderr", "REFUSED" in r.stderr and "REFUSED" not in r.stdout)

with tempfile.TemporaryDirectory() as root:
    write_tree(root, [src("vendor_model_Q8__full__hard", range(5)),
                      src("vendor_model_Q8__full__hard-ext", range(5, 10),
                          proto=dict(PROTO, share_gpu=True))])
    r = run_compare(root, "--tag", "hard,hard-ext")
    check("CLI refuses protocol drift", r.returncode == 2)
    check("drift refusal names share_gpu", "share_gpu" in r.stderr, r.stderr[-300:])

    out = os.path.join(root, "drift.json")
    r = run_compare(root, "--tag", "hard,hard-ext", "--allow-drift", "--json-out", out)
    check("--allow-drift permits the pool", r.returncode == 0, r.stderr[-300:])
    if r.returncode == 0:
        prov = json.load(open(out))["provenance"][f"{MODEL}|full"]
        check("drifted pool is stamped", prov["protocol_drift_allowed"] is True)
        check("stamp names the drifting key", prov["protocol_drift"] == ["share_gpu"],
              str(prov["protocol_drift"]))
        check("drifted pool announced on stdout", "PROTOCOL DRIFT WAIVED" in r.stdout)

with tempfile.TemporaryDirectory() as root:
    ragged = src("vendor_model_Q8__full__hard", range(5))
    ragged["rows"] = [r for r in ragged["rows"] if not (r["rep"] == 4 and r["task"] != "alpha")]
    write_tree(root, [ragged])
    out = os.path.join(root, "r.json")
    r = run_compare(root, "--tag", "hard", "--json-out", out)
    check("ragged single cell still reports", r.returncode == 0, r.stderr[-200:])
    check("raggedness warned on stdout", "uneven repeats" in r.stdout, r.stdout[-300:])
    check("raggedness recorded in json",
          json.load(open(out))["provenance"][f"{MODEL}|full"]["ragged_reps"] == [4])

# ------------------------------------------------------------------- stress
print("randomised stress (400 trees)")
rng = random.Random(1234)
viol = {"missed": 0, "spurious": 0, "lost_rows": 0, "order": 0}
for trial in range(400):
    n_src = rng.randint(1, 4)
    sources, cursor = [], 0
    want_clean = True
    for i in range(n_src):
        span = rng.randint(1, 5)
        if rng.random() < 0.35 and cursor > 0:          # force an overlap
            start = max(0, cursor - rng.randint(1, 3)); want_clean = False
        else:
            start = cursor
        reps = list(range(start, start + span))
        cursor = max(cursor, start + span)
        proto = dict(PROTO)
        if rng.random() < 0.25 and i:
            proto[rng.choice(PROTOCOL_KEYS)] = "drifted"; want_clean = False
        tasks = list(TASKS)
        if rng.random() < 0.2 and i:
            tasks = TASKS[:rng.randint(1, 3)]; want_clean = False
        flags = None
        if rng.random() < 0.2 and i:
            flags = {rng.choice(CONFIG_FLAGS): False}; want_clean = False
        sources.append(src(f"d{i}", reps, tasks=tasks, proto=proto, flags=flags))

    got = merge_conflicts(sources)
    if want_clean and got:
        viol["spurious"] += 1
    if not want_clean and not got and n_src > 1:
        viol["missed"] += 1
    if not got:
        merged = [r for s in sources for r in s["rows"]]
        if len(merged) != sum(len(s["rows"]) for s in sources):
            viol["lost_rows"] += 1
        buckets = {}
        for s in sources:
            for rep in reps_of(s["rows"]):
                buckets.setdefault(rep, set()).add(s["dir"])
        if any(len(v) > 1 for v in buckets.values()):
            viol["lost_rows"] += 1
    shuffled = list(sources); rng.shuffle(shuffled)
    if bool(merge_conflicts(shuffled)) != bool(got):
        viol["order"] += 1

check("no clean tree was refused", viol["spurious"] == 0, str(viol))
check("no faulty tree was accepted", viol["missed"] == 0, str(viol))
check("accepted merges never mix a repeat", viol["lost_rows"] == 0, str(viol))
check("verdict is order independent", viol["order"] == 0, str(viol))

# --------------------------------------------- intra-source and new guards
print("single-directory soundness")
dup = src("d", [0, 1])
dup["rows"] = dup["rows"] + [dict(dup["rows"][0])]
check("duplicate (task, rep) found", duplicate_episodes(dup["rows"]) == [("alpha", 0)],
      str(duplicate_episodes(dup["rows"])))
check("one source with duplicates is refused", source_conflicts(dup) != [])
check("merge_conflicts checks a lone source too", merge_conflicts([dup]) != [],
      "a single directory used to skip every guard")
check("clean lone source still passes", merge_conflicts([src("d", [0, 1])]) == [])

bad = src("d", [0])
bad["rows"][0].pop("rep")
bad["rows"][1]["rep"] = "1"
m = malformed_reps(bad["rows"])
check("missing and non-int reps found", len(m) == 2, str(m))
check("bool is not an acceptable rep",
      malformed_reps([{"task": "a", "rep": True}]) != [])

print("unrecorded protocol never certifies agreement")
check("both absent is drift, not agreement",
      set(protocol_drift(None, None)) == set(PROTOCOL_KEYS))
check("two legacy dirs cannot pool silently",
      merge_conflicts([{"dir": "a", "protocol": None, "config": {"name": "full"},
                        "rows": src("a", [0])["rows"]},
                       {"dir": "b", "protocol": None, "config": {"name": "full"},
                        "rows": src("b", [1])["rows"]}]) != [])

print("seed reuse across repeats")
reuse = {(MODEL, "full"): src("a", range(5))["rows"]
         + src("b", range(5, 10), seed_of=lambda r: r - 5)["rows"]}
check("same seed on two repeats is refused", seed_reuse(reuse) != [], str(seed_reuse(reuse)))
check("distinct seeds pool cleanly",
      seed_reuse({(MODEL, "full"): src("a", range(5))["rows"]}) == [])
check("unseeded rows are reported as a gap",
      unseeded_cells({(MODEL, "full"): [{"task": "a", "rep": 0, "seed": None}]}) != [])

print("cross-config contrast validity")
mismatch = {(MODEL, "full"): src("a", range(5))["rows"],
            (MODEL, "no-outcap"): src("b", range(5), tasks=TASKS[:2])["rows"]}
check("arms scoring different tasks are refused", contrast_conflicts(mismatch) != [],
      str(contrast_conflicts(mismatch)))
check("matching arms pass",
      contrast_conflicts({(MODEL, "full"): src("a", range(5))["rows"],
                          (MODEL, "no-outcap"): src("b", range(5))["rows"]}) == [])
# Same task set per CELL, different task set inside one REPEAT: full rep 1 lost
# c and d. The cell-level comparison sees {a,b,c,d} on both sides and passed it,
# and the paired delta for rep 1 compared 2 tasks against 4 (AUDIT M6).
_hole = [r for r in src("a", range(3))["rows"]
         if not (r["rep"] == 1 and r["task"] in ("gamma", "delta"))]
_per_rep = contrast_conflicts({(MODEL, "full"): _hole,
                               (MODEL, "no-x"): src("b", range(3))["rows"]})
check("a repeat scored on different tasks in the two arms is refused",
      len(_per_rep) == 1 and "rep 1" in _per_rep[0], str(_per_rep))
check("a repeat present in one arm only is not a per-repeat conflict",
      contrast_conflicts({(MODEL, "full"): src("a", range(3))["rows"],
                          (MODEL, "no-x"): src("b", range(2))["rows"]}) == [])
check("a cell-level mismatch is reported once, not once per repeat",
      len(contrast_conflicts(mismatch)) == 1, str(contrast_conflicts(mismatch)))
try:
    _sc = seed_conflicts({(MODEL, "full"): [{"task": "a", "rep": 0, "seed": 0},
                                            {"task": "a", "rep": "1", "seed": 1}],
                          (MODEL, "no-x"): [{"task": "a", "rep": 1, "seed": 9}]})
    check("seed_conflicts survives mixed-type repeat indices", isinstance(_sc, list))
except TypeError as e:
    check("seed_conflicts survives mixed-type repeat indices", False, repr(e))
cd = contrast_drift({(MODEL, "full"): PROTO,
                     (MODEL, "no-outcap"): dict(PROTO, share_gpu=True)})
check("cross-config protocol drift is reported", cd and cd[0][1] == ["share_gpu"], str(cd))

print("ragged modal choice")
check("tie prefers the larger denominator as canonical",
      ragged_reps([{"task": f"t{i}", "rep": r} for r in (0, 1) for i in range(8)]
                  + [{"task": f"t{i}", "rep": r} for r in (2, 3) for i in range(4)])
      == [2, 3])

# ------------------------------------------------- WIRING (mutation-resistant)
# Each guard below must be reachable from the CLI. Deleting its call site in
# compare.py has to fail a test, or the guard is decoration.
print("guards are wired into the CLI")
with tempfile.TemporaryDirectory() as root:
    d = src("vendor_model_Q8__full__hard", [0, 1])
    d["rows"] = d["rows"] + [dict(d["rows"][0])]
    write_tree(root, [d])
    r = run_compare(root, "--tag", "hard")
    check("CLI refuses intra-directory duplicates", r.returncode == 2, r.stdout[-200:])
    check("duplicate refusal names the pair", "recorded more than once" in r.stderr)

with tempfile.TemporaryDirectory() as root:
    write_tree(root, [src("vendor_model_Q8__full__hard", range(5)),
                      src("vendor_model_Q8__no-outcap__hard", range(5),
                          cfg="no-outcap", flags={"outcap": False},
                          seed_of=lambda r: r + 100)])
    r = run_compare(root, "--tag", "hard")
    check("CLI refuses a seed/rep mismatch", r.returncode == 2, r.stdout[-200:])
    check("seed refusal explains the pairing", "deltas pair by rep" in r.stderr)

with tempfile.TemporaryDirectory() as root:
    write_tree(root, [src("vendor_model_Q8__full__hard", range(5)),
                      src("vendor_model_Q8__no-outcap__hard", range(5),
                          cfg="no-outcap", flags={"outcap": False}, tasks=TASKS[:2])])
    r = run_compare(root, "--tag", "hard")
    check("CLI refuses an unpairable contrast", r.returncode == 2, r.stdout[-200:])
    check("contrast refusal names the tasks", "unpairable contrast" in r.stderr)

with tempfile.TemporaryDirectory() as root:
    write_tree(root, [src("vendor_model_Q8__full__hard", range(5)),
                      src("vendor_model_Q8__full__hard-ext", range(5, 10),
                          seed_of=lambda r: r - 5)])
    r = run_compare(root, "--tag", "hard,hard-ext")
    check("CLI refuses duplicated samples", r.returncode == 2, r.stdout[-200:])
    check("reuse refusal names the seed", "duplicated sample" in r.stderr)

print("malformed input refuses, never tracebacks")
BROKEN = {
    "truncated json": '{"model": "m", "config"',
    "not an object": '[1,2,3]',
    "no rows": '{"model":"m","config":{"name":"full"}}',
    "no model": '{"config":{"name":"full"},"rows":[]}',
    "config not an object": '{"model":"m","config":"full","rows":[]}',
    "rows not a list": '{"model":"m","config":{"name":"full"},"rows":{}}',
    "row is a string": '{"model":"m","config":{"name":"full"},"rows":["x"]}',
}
for label, body in BROKEN.items():
    with tempfile.TemporaryDirectory() as root:
        d = os.path.join(root, "vendor_model_Q8__full__hard")
        os.makedirs(d)
        open(os.path.join(d, "summary.json"), "w").write(body)
        r = run_compare(root, "--tag", "hard")
        check(f"refuses cleanly: {label}", r.returncode == 2,
              f"rc={r.returncode} {r.stderr[-120:]}")
        check(f"no traceback: {label}", "Traceback" not in r.stderr)

print("cross-config drift warns but does not refuse")
with tempfile.TemporaryDirectory() as root:
    out = os.path.join(root, "d.json")
    write_tree(root, [src("vendor_model_Q8__full__hard", range(5)),
                      src("vendor_model_Q8__no-outcap__hard", range(5),
                          cfg="no-outcap", flags={"outcap": False},
                          proto=dict(PROTO, share_gpu=True))])
    r = run_compare(root, "--tag", "hard", "--json-out", out)
    check("asymmetric arms still report", r.returncode == 0, r.stderr[-300:])
    check("asymmetry is warned on stdout", "different protocols" in r.stdout)
    check("asymmetry is recorded in the json",
          json.load(open(out))["contrast_drift"][0]["keys"] == ["share_gpu"])

# ---------------------------------------------------------------------------
# Reporting defects, at the level they actually bite: the CLI. Each block fails
# against the code as it stood before the corresponding fix.
print("reporting defects, end to end")

PAPER_FIGS = os.path.join(HERE, "paper", "figures")


def _fig_state():
    """(name, size, mtime) for the committed paper figures."""
    if not os.path.isdir(PAPER_FIGS):
        return []
    return sorted((f, os.path.getsize(os.path.join(PAPER_FIGS, f)),
                   os.path.getmtime(os.path.join(PAPER_FIGS, f)))
                  for f in os.listdir(PAPER_FIGS))


def two_model_tree(root, **kw):
    """A grid with two models, full + baseline, so the arms can be ranked."""
    sources = []
    for model, tag, rate in ((MODEL, "m", 0.5), (OTHER, "o", 1.0)):
        for cfg in ("full", "baseline"):
            passed = ((lambda t, r: True) if cfg == "full" and rate == 1.0
                      else (lambda t, r: (hash((t, r)) % 4) > 0
                            if cfg == "full" else (hash((t, r)) % 2) == 0))
            src_ = src(f"vendor_{tag}__{cfg}__hard", range(5), cfg=cfg,
                       flags={} if cfg == "full" else {"envboot": False},
                       passed=passed, **kw)
            src_["config"]["name"] = cfg
            src_["_model"] = model
            sources.append(src_)
    write_tree(root, sources)


with tempfile.TemporaryDirectory() as root:
    out = os.path.join(root, "r.json")
    figdir = os.path.join(root, "figs")
    two_model_tree(root)
    before = _fig_state()
    r = run_compare(root, "--tag", "hard", "--json-out", out,
                    "--coverage-trials", "200")
    check("json-out alone succeeds", r.returncode == 0, r.stderr[-400:])
    check("json-out renders no figures at all",
          "wrote" not in r.stdout.replace(f"wrote {out}", ""), r.stdout[-300:])
    check("json-out does not touch the committed paper figures",
          _fig_state() == before)
    check("json-out no longer swallows a figures failure",
          "figures.py skipped" not in r.stdout)
    check("no bare NaN in the written report",
          "NaN" not in open(out).read() and "Infinity" not in open(out).read())
    doc = json.load(open(out))

    # A Windows console's code page (cp1252) has no "Δ": every report with a
    # delta section died there with UnicodeEncodeError before it wrote its
    # --json-out. Forcing that encoding reproduces it on any OS.
    out_cp = os.path.join(root, "r-cp1252.json")
    r = subprocess.run([sys.executable, os.path.join(HERE, "compare.py"),
                        "--tag", "hard", "--json-out", out_cp, "--coverage-trials", "200"],
                       capture_output=True, cwd=HERE,
                       env=dict(os.environ, MH_RESULTS=root, PYTHONIOENCODING="cp1252"))
    check("a cp1252 console still gets the whole report",
          r.returncode == 0 and "Δ".encode("utf-8") in r.stdout,
          r.stderr[-400:].decode("utf-8", "replace"))
    check("a cp1252 console still gets the json report", os.path.exists(out_cp))

    # B4/B5: the numbers that say how to read the intervals.
    check("report carries a coverage block", "coverage" in doc)
    check("coverage states nominal and measured",
          doc["coverage"]["nominal"] == 0.95
          and 0.0 < doc["coverage"]["measured"] < 1.0, str(doc.get("coverage")))
    check("measured coverage is below nominal at this n",
          doc["coverage"]["measured"] < doc["coverage"]["nominal"],
          str(doc["coverage"]["measured"]))
    check("report carries a multiplicity block", "multiplicity" in doc)
    check("multiplicity counts the ladder",
          doc["multiplicity"]["n_intervals"] == len(doc["deltas"]))
    check("multiplicity gives the family-wise rate",
          doc["multiplicity"]["fwer_at_nominal_coverage"] > 0.05)
    check("multiplicity says no correction was applied",
          doc["multiplicity"]["correction_applied"] is False)

    # B1/B7: the paired interaction, with its pairing on the record.
    check("report carries the paired interaction",
          any(not k.startswith("_") for k in doc.get("interaction_paired", {})))
    check("the frozen unpaired block is still there",
          any(not k.startswith("_") for k in doc["interaction"]))
    paired_entries = [v for k, v in doc["interaction_paired"].items()
                      if not k.startswith("_")]
    check("every paired entry records how many repeats it paired",
          all("n" in v and "reps" in v and "dropped_reps" in v
              for v in paired_entries))
    check("paired and unpaired agree on the point estimate",
          all(abs(doc["interaction_paired"][k]["delta_weak_minus_strong"]
                  - v["delta_weak_minus_strong"]) < 1e-12
              for k, v in doc["interaction"].items() if not k.startswith("_")))
    check("the paired scheme is documented in the report",
          "paired by seed" in doc["interaction_paired"].get("_scheme", ""))
    check("the arms block carries the capability gap and tie flag",
          "capability_gap" in doc["interaction_paired"]["_arms"]
          and "tied" in doc["interaction_paired"]["_arms"])
    check("the frozen _arms block is unchanged in shape",
          set(doc["interaction"]["_arms"]) == {
              "weaker", "stronger", "weaker_full_mean", "stronger_full_mean"})

    # B3: figures only when asked for, into the directory asked for.
    r2 = run_compare(root, "--tag", "hard", "--json-out", out,
                     "--coverage-trials", "200", "--figures", figdir)
    check("--figures renders on request", r2.returncode == 0, r2.stderr[-400:])
    check("--figures writes where it was told",
          os.path.isdir(figdir)
          and any(f.endswith(".svg") for f in os.listdir(figdir)),
          str(os.listdir(root)))
    check("--figures still leaves the paper figures alone", _fig_state() == before)
    check("a paired interaction figure is rendered alongside",
          "interaction_paired.generated.svg" in os.listdir(figdir))
    cap = open(os.path.join(figdir, "pass_rates.generated.svg")).read()
    check("the rendered caption matches this grid, not the paper's",
          f"{len(TASKS)} tasks" in cap and "8 tasks" not in cap, cap[:600])

    # A figures failure is an error, not a printed shrug.
    r3 = run_compare(root, "--tag", "hard", "--json-out", out,
                     "--coverage-trials", "200",
                     "--figures", os.path.join(out, "nope"))
    check("an unwritable figures directory fails the run", r3.returncode != 0)
    check("and fails as a real error, not an argparse rejection",
          "usage:" not in r3.stderr, r3.stderr[-200:])
    check("and never reports the run as fine", "figures.py skipped" not in r3.stdout)

    # The coverage audit can be skipped, but never silently.
    r4 = run_compare(root, "--tag", "hard", "--json-out", out,
                     "--no-coverage-audit")
    check("skipping the coverage audit is allowed", r4.returncode == 0,
          r4.stderr[-300:])
    doc4 = json.load(open(out))
    check("a skipped audit is marked skipped, not absent",
          doc4["coverage"].get("skipped") is True
          and doc4["coverage"].get("measured") is None)
    check("a skipped audit still leaves the multiplicity numbers",
          doc4["multiplicity"]["n_intervals"] == len(doc4["deltas"]))
    check("a skipped audit says so on stdout", "SKIPPED" in r4.stdout)

# B6: a ragged cell is weighted by its denominators, end to end.
with tempfile.TemporaryDirectory() as root:
    out = os.path.join(root, "r.json")
    # reps 0-3 score all four tasks and fail them; rep 4 scores one task and
    # passes it. Mean of per-repeat rates = 1/5 = 20.0%; the pooled rate is
    # 1/17 = 5.9%. A 14.1-point swing hanging on a single-task repeat.
    full = src("vendor_model_Q8__full__hard", range(4), passed=lambda t, r: False)
    full["rows"].append({"task": "alpha", "rep": 4, "seed": 4, "passed": True,
                         "steps": 5, "output_tokens": 100,
                         "stop_reason": "finished", "wall_s": 10.0})
    write_tree(root, [full])
    r = run_compare(root, "--tag", "hard", "--json-out", out,
                    "--coverage-trials", "200")
    check("a ragged grid still reports", r.returncode == 0, r.stderr[-400:])
    cell = json.load(open(out))["cells"][f"{MODEL}|full"]
    check("ragged repeats are weighted by their denominators",
          abs(cell["mean"] - 1.0 / 17.0) < 1e-12,
          f"{cell['mean']} (unweighted would be 0.2)")
    check("raggedness is still warned about", "uneven repeats" in r.stdout)

# B8: a saturated cell is named as degenerate rather than drawn as certain.
with tempfile.TemporaryDirectory() as root:
    out = os.path.join(root, "r.json")
    figdir = os.path.join(root, "figs")
    write_tree(root, [src("vendor_model_Q8__full__hard", range(5),
                          passed=lambda t, r: True)])
    r = run_compare(root, "--tag", "hard", "--json-out", out,
                    "--coverage-trials", "200", "--figures", figdir)
    check("a saturated grid still reports", r.returncode == 0, r.stderr[-400:])
    doc = json.load(open(out))
    cell = doc["cells"][f"{MODEL}|full"]
    check("the saturated interval really is zero width", cell["lo"] == cell["hi"])
    check("and the report says why it is zero width",
          "no observed variance" in
          doc["degenerate_intervals"].get(f"cells:{MODEL}|full", ""),
          str(doc.get("degenerate_intervals")))
    check("the warning reaches stdout", "DEGENERATE INTERVAL" in r.stdout)
    svg = open(os.path.join(figdir, "pass_rates.generated.svg")).read()
    check("the figure marks it instead of drawing a confident error bar",
          "no observed variance" in svg, svg[:200])

# json.dumps writes a bare NaN, which is not JSON. Build a cell that really
# produces one -- every episode a first-turn timeout, so nothing is left in the
# denominator -- and check what lands on disk.
print("a report with no measurable cell is still valid JSON")
with tempfile.TemporaryDirectory() as root:
    out = os.path.join(root, "r.json")
    starved = src("vendor_model_Q8__full__hard", range(5))
    for row in starved["rows"]:
        row.update(steps=1, output_tokens=0, passed=False,
                   stop_reason="error:ModelError",
                   errors=["ModelError: TimeoutError: timed out"])
    write_tree(root, [starved])
    r = run_compare(root, "--tag", "hard", "--json-out", out,
                    "--coverage-trials", "200")
    check("an all-starved cell reports rather than crashing", r.returncode == 0,
          r.stderr[-400:])
    raw = open(out).read()
    check("the cell really has no measurable mean",
          json.load(open(out))["cells"][f"{MODEL}|full"]["mean"] is None, raw[:300])
    check("no bare NaN is written", "NaN" not in raw)
    check("no bare Infinity is written", "Infinity" not in raw)
    def _strict_parse():
        """json.loads accepts bare NaN by default; make it reject like a
        conforming parser would, and report the rejection as a failure rather
        than letting it abort the file."""
        try:
            json.loads(raw, parse_constant=lambda c: (_ for _ in ()).throw(
                ValueError(f"bare {c}")))
            return True, ""
        except ValueError as e:
            return False, str(e)

    _ok, _why = _strict_parse()
    check("a strict parser accepts the file", _ok, _why)
    check("the coverage audit refuses a meaningless truth rather than "
          "reporting one",
          json.load(open(out))["coverage"].get("skipped") is True
          and "no usable cell mean" in
          json.load(open(out))["coverage"].get("reason", ""),
          str(json.load(open(out))["coverage"])[:200])
    check("the missing numbers are named, not just blanked",
          any("cells" in p for p in json.load(open(out)).get("nonfinite", [])),
          str(json.load(open(out)).get("nonfinite"))[:200])

# --------------------------------------------- account refusals reach the report
#
# A cell of 160 HTTP 402s published 0.0% and every downstream stage believed it.
# compare.py is the last stage that could have caught it and could not: it knows
# about starved rows and nothing else. These rows are deliberately NOT excluded
# from the denominator (the registered exclusion rule is timeouts only), so the
# only defence is that the rate is never printed without the fact beside it.
print("compare.py refuses to certify episodes the provider never served")
with tempfile.TemporaryDirectory() as root:
    poisoned = src("m__full__t", [0, 1], TASKS)
    for r in poisoned["rows"][:4]:
        r.update(passed=False, steps=1, output_tokens=0,
                 stop_reason="error:ModelError",
                 errors=['ModelError: HTTP 402: {"message":"Payment required"}'])
    clean = src("m__baseline__t", [0, 1], TASKS, cfg="baseline",
                flags={"envboot": False})
    write_tree(root, [poisoned, clean])
    r = run_compare(root, "--tag", "t")
    check("the report says it is refusing to certify",
          "REFUSING TO CERTIFY" in r.stdout, r.stdout[-400:])
    check("it names the count and the cell",
          "4 episode(s)" in r.stdout and f"{MODEL}|full" in r.stdout,
          r.stdout[-600:])
    check("the cell line carries the fact next to its rate",
          "UNSERVED=4 SCORED AS FAILURES" in r.stdout, r.stdout[-800:])
    out = os.path.join(root, "poisoned.json")
    run_compare(root, "--tag", "t", "--json-out", out)
    rep = json.load(open(out))
    check("the machine-readable report carries it too",
          rep.get("unserved_cells", {}).get(f"{MODEL}|full") == 4,
          str(rep.get("unserved_cells")))
    check("and the per-cell block records n_unserved",
          rep["cells"][f"{MODEL}|full"]["n_unserved"] == 4
          and rep["cells"][f"{MODEL}|baseline"]["n_unserved"] == 0,
          str(rep["cells"][f"{MODEL}|full"])[:200])

with tempfile.TemporaryDirectory() as root:
    write_tree(root, [src("m__full__t", [0, 1], TASKS),
                      src("m__baseline__t", [0, 1], TASKS, cfg="baseline",
                          flags={"envboot": False})])
    r = run_compare(root, "--tag", "t")
    check("a clean grid is not accused of anything",
          "REFUSING TO CERTIFY" not in r.stdout and "UNSERVED" not in r.stdout,
          r.stdout[-300:])

# ------------------------------------------------- H4 across two tags and arms
#
# The interaction is the reason the hosted arm exists, and it could not be
# computed: compare.py needs both models under one --tag, the local arms live
# under `hard`, and the hosted one under `ext-cerebras`. --tag already pools a
# comma-separated list, so the plumbing was there; what was missing was any
# statement that the two arms ran under DIFFERENT protocols. A reader would
# have seen two pass rates in one table and compared them.
print("interaction across two tags, two arms, two protocols")
with tempfile.TemporaryDirectory() as root:
    local = dict(PROTO)                       # 32768 / 4096, on a GH200
    hosted = dict(PROTO, num_ctx=65536, num_predict=16384,
                  env_gpu=None, env_node=None, env_ollama_version=None,
                  env_api_provider="cerebras",
                  env_api_endpoint="https://api.cerebras.ai/v1/chat/completions")
    srcs = []
    for cfg, flags in (("full", None), ("baseline", {"envboot": False})):
        a = src(f"local__{cfg}__hard", [0, 1, 2], TASKS, proto=local, cfg=cfg,
                flags=flags, passed=lambda t, r, c=cfg: c == "full" or t != "alpha")
        a["_model"] = MODEL
        b = src(f"hosted__{cfg}__ext", [0, 1, 2], TASKS, proto=hosted, cfg=cfg,
                flags=flags, passed=lambda t, r, c=cfg: c == "full" or t == "alpha")
        b["_model"] = OTHER
        srcs += [a, b]
    write_tree(root, srcs)
    out = os.path.join(root, "h4.json")
    r = run_compare(root, "--tag", "hard,ext", "--json-out", out)
    check("compare.py loads both tags as two arms", r.returncode == 0,
          r.stdout[-500:] + r.stderr[-500:])
    check("the interaction is actually computed",
          "need >=2 models" not in r.stdout
          and "need \u22652 models" not in r.stdout
          and "need ≥2 models" not in r.stdout, r.stdout[-600:])
    rep = json.load(open(out))
    check("and lands in the report", bool(rep.get("interaction")),
          str(list(rep.get("interaction", {}))[:4]))
    check("the differing protocol between arms is declared",
          "different protocols" in r.stdout, r.stdout[-800:])
    drift = rep.get("arm_protocol_drift") or []
    check("and the differing keys are named in the report",
          "num_ctx" in drift and "num_predict" in drift, str(drift))
    check("the note says pass rates are not comparable across arms",
          "NOT comparable" in r.stdout, r.stdout[-800:])

with tempfile.TemporaryDirectory() as root:
    srcs = []
    for cfg, flags in (("full", None), ("baseline", {"envboot": False})):
        a = src(f"a__{cfg}__t", [0, 1, 2], TASKS, cfg=cfg, flags=flags)
        a["_model"] = MODEL
        b = src(f"b__{cfg}__t", [0, 1, 2], TASKS, cfg=cfg, flags=flags,
                passed=lambda t, r: t != "alpha")
        b["_model"] = OTHER
        srcs += [a, b]
    write_tree(root, srcs)
    r = run_compare(root, "--tag", "t")
    check("two arms on the SAME protocol are not accused of differing",
          "different protocols" not in r.stdout, r.stdout[-400:])

print("prompt_tokens, tool_errors, infra_errors and rates in compare.py")
with tempfile.TemporaryDirectory() as root:
    # Cell 1: full modern summary with prompt_tokens, tool_calls, tool_errors, infra_errors
    c1 = src("m__full__m1", [0, 1], TASKS[:2], cfg="full")
    for i, row in enumerate(c1["rows"]):
        row["prompt_tokens"] = 1000 + i * 100
        row["tool_calls"] = 4
        row["tool_errors"] = 1 if i % 2 == 0 else 0
        row["infra_errors"] = 1 if i == 3 else 0
    c1_dir = os.path.join(root, c1["dir"])
    os.makedirs(c1_dir, exist_ok=True)
    with open(os.path.join(c1_dir, "summary.json"), "w") as f:
        json.dump({
            "model": MODEL, "config": c1["config"],
            "n": len(c1["rows"]), "passed": len(c1["rows"]),
            "pass_rate": 100.0, "wall_s": 40.0,
            "prompt_tokens": sum(x["prompt_tokens"] for x in c1["rows"]),
            "output_tokens": 400,
            "tool_calls": 16, "tool_errors": 2, "infra_errors": 1,
            "tool_error_rate_per_episode": 0.5,
            "tool_error_rate_per_call": 0.125,
            "protocol": c1["protocol"], "rows": c1["rows"],
        }, f)

    # Cell 2: legacy/frozen summary lacking top-level prompt_tokens/tool_errors,
    # rows lacking infra_errors, and 0 tool_calls (must yield null per-call rate).
    c2 = src("m__baseline__m1", [0, 1], TASKS[:2], cfg="baseline",
             flags={"envboot": False})
    for row in c2["rows"]:
        row["prompt_tokens"] = 500
        row["tool_calls"] = 0
        row["tool_errors"] = 3
    c2_dir = os.path.join(root, c2["dir"])
    os.makedirs(c2_dir, exist_ok=True)
    with open(os.path.join(c2_dir, "summary.json"), "w") as f:
        json.dump({
            "model": MODEL, "config": c2["config"],
            "n": len(c2["rows"]), "passed": len(c2["rows"]),
            "pass_rate": 100.0, "wall_s": 40.0,
            "output_tokens": 400,
            "protocol": c2["protocol"], "rows": c2["rows"],
        }, f)

    out = os.path.join(root, "metrics.json")
    r = run_compare(root, "--tag", "m1", "--json-out", out)
    check("compare.py succeeds on mixed modern + legacy summaries",
          r.returncode == 0, r.stdout[-400:] + r.stderr[-400:])
    rep = json.load(open(out))
    cell_full = rep["cells"][f"{MODEL}|full"]
    cell_base = rep["cells"][f"{MODEL}|baseline"]
    check("stats_report records prompt_tokens, tool_errors, infra_errors, and rates",
          cell_full["prompt_tokens"] == 4600
          and cell_full["tool_calls"] == 16
          and cell_full["tool_errors"] == 2
          and cell_full["infra_errors"] == 1
          and cell_full["tool_error_rate_per_episode"] == 0.5
          and cell_full["tool_error_rate_per_call"] == 0.125,
          str(cell_full))
    check("stats_report defaults missing infra_errors to 0 and 0 tool_calls rate to null",
          cell_base["prompt_tokens"] == 2000
          and cell_base["tool_calls"] == 0
          and cell_base["tool_errors"] == 12
          and cell_base["infra_errors"] == 0
          and cell_base["tool_error_rate_per_episode"] == 3.0
          and cell_base["tool_error_rate_per_call"] is None,
          str(cell_base))
    check("summary table prints prompt_tokens and falls back to row sums for legacy summaries",
          "prompt_tokens" in r.stdout and "4,600" in r.stdout and "2,000" in r.stdout,
          r.stdout[:1200])
    check("summary table prints tool_errors and falls back to row sums for legacy summaries",
          "tool_errors" in r.stdout and "12" in r.stdout,
          r.stdout[:1200])
# ----------------------------------------------------------- regression gate
print("regression gate (--baseline, --max-drop, --fail-on-regression)")
with tempfile.TemporaryDirectory() as root:
    # Build a clean baseline report with 5 seeded repeats, 80% pass rate (4/4 on reps 0-3, 0/4 on rep 4 -> 0.80)
    # Wait: use 4 tasks where 3 pass on every repeat (0.75) so baseline CI is exact and reproducible.
    write_tree(root, [
        src("m__full__base", range(5), TASKS,
            passed=lambda t, r: t != "delta"),
        src("m__baseline__base", range(5), TASKS, cfg="baseline",
            flags={"envboot": False},
            passed=lambda t, r: t in ("alpha", "beta")),
    ])
    base_json = os.path.join(root, "baseline.json")
    r_base = run_compare(root, "--tag", "base", "--no-coverage-audit",
                         "--json-out", base_json)
    check("baseline report builds cleanly", r_base.returncode == 0,
          r_base.stdout[-300:] + r_base.stderr[-300:])
    base_doc = json.load(open(base_json))
    check("baseline report omits regression_gate when --baseline is not passed",
          "regression_gate" not in base_doc)

    # 1. Passing candidate run (all baseline cells present, same 75%/50% pass rates) exits 0 and preserves frozen contract
    write_tree(root, [
        src("m__full__pass", range(5), TASKS,
            passed=lambda t, r: t != "delta"),
        src("m__baseline__pass", range(5), TASKS, cfg="baseline",
            flags={"envboot": False},
            passed=lambda t, r: t in ("alpha", "beta")),
    ])
    pass_json = os.path.join(root, "pass.json")
    r_pass = run_compare(root, "--tag", "pass", "--baseline", base_json,
                         "--gate-profile", "replay",
                         "--max-drop", "0.05", "--fail-on-regression",
                         "--no-coverage-audit", "--json-out", pass_json)
    check("passing run exits 0", r_pass.returncode == 0,
          r_pass.stdout[-300:] + r_pass.stderr[-300:])
    pass_doc = json.load(open(pass_json))
    for sec in ("cells", "deltas", "interaction", "per_task", "stops"):
        check(f"frozen section '{sec}' preserved with --baseline",
              sec in pass_doc, str(list(pass_doc.keys())))
    gate = pass_doc.get("regression_gate") or {}
    check("regression_gate records passed=True", gate.get("passed") is True,
          str(gate))
    check("regression_gate records cell status pass",
          gate.get("cells", {}).get(f"{MODEL}|full", {}).get("status") == "pass"
          and gate.get("cells", {}).get(f"{MODEL}|baseline", {}).get("status") == "pass",
          str(gate.get("cells")))

    # 1b. Dropped baseline cell fails closed by default; --allow-partial-cells opts in explicitly
    write_tree(root, [
        src("m__full__partial", range(5), TASKS,
            passed=lambda t, r: t != "delta"),
    ])
    partial_fail_json = os.path.join(root, "partial-fail.json")
    r_partial_fail = run_compare(root, "--tag", "partial", "--baseline", base_json,
                                 "--max-drop", "0.05", "--fail-on-regression",
                                 "--no-coverage-audit", "--json-out", partial_fail_json)
    check("dropped baseline cell exits 1 by default",
          r_partial_fail.returncode == 1
          and "MISSING CANDIDATE CELLS" in r_partial_fail.stdout,
          f"rc={r_partial_fail.returncode} out={r_partial_fail.stdout[-400:]}")
    pfg = json.load(open(partial_fail_json)).get("regression_gate") or {}
    check("dropped baseline cell records missing_candidate_cells",
          pfg.get("passed") is False
          and "missing_candidate_cells" in (pfg.get("failure_reasons") or [])
          and pfg.get("missing_candidate_cells") == [f"{MODEL}|baseline"]
          and pfg.get("partial_cells_allowed") is False,
          str(pfg))

    partial_ok_json = os.path.join(root, "partial-ok.json")
    r_partial_ok = run_compare(root, "--tag", "partial", "--baseline", base_json,
                               "--gate-profile", "replay",
                               "--max-drop", "0.05", "--allow-partial-cells",
                               "--fail-on-regression", "--no-coverage-audit",
                               "--json-out", partial_ok_json)
    check("--allow-partial-cells waives missing baseline cells and exits 0",
          r_partial_ok.returncode == 0
          and "WAIVED --allow-partial-cells" in r_partial_ok.stdout,
          f"rc={r_partial_ok.returncode} out={r_partial_ok.stdout[-400:]}")
    pog = json.load(open(partial_ok_json)).get("regression_gate") or {}
    check("--allow-partial-cells records partial_cells_allowed=True and preserves missing_candidate_cells",
          pog.get("passed") is True
          and pog.get("partial_cells_allowed") is True
          and pog.get("missing_candidate_cells") == [f"{MODEL}|baseline"]
          and "missing_candidate_cells" not in (pog.get("failure_reasons") or []),
          str(pog))

    # 1c. Dropped baseline task fails closed with task_set_mismatch
    write_tree(root, [
        src("m__full__droptask", range(5), TASKS[:-1],
            passed=lambda t, r: True),
        src("m__baseline__droptask", range(5), TASKS[:-1], cfg="baseline",
            flags={"envboot": False},
            passed=lambda t, r: t in ("alpha", "beta")),
    ])
    droptask_json = os.path.join(root, "droptask.json")
    r_droptask = run_compare(root, "--tag", "droptask", "--baseline", base_json,
                             "--max-drop", "0.05", "--fail-on-regression",
                             "--no-coverage-audit", "--json-out", droptask_json)
    check("dropped baseline task exits 1 with task_set_mismatch",
          r_droptask.returncode == 1 and "TASK SET MISMATCH" in r_droptask.stdout,
          f"rc={r_droptask.returncode} out={r_droptask.stdout[-400:]} err={r_droptask.stderr[-300:]}")
    dtg = json.load(open(droptask_json)).get("regression_gate") or {}
    check("task_set_mismatch names the dropped task",
          dtg.get("passed") is False
          and "task_set_mismatch" in (dtg.get("failure_reasons") or [])
          and any(
              x.get("cell") == f"{MODEL}|full" and "delta" in (x.get("missing_tasks") or [])
              for x in (dtg.get("task_set_mismatches") or [])
          )
          and dtg["cells"][f"{MODEL}|full"]["status"] == "task_set_mismatch",
          str(dtg))

    # 1d. Underrepresented task (fewer episodes than baseline) fails closed with task_set_mismatch
    s_short_task = src("m__full__shorttask", range(5), TASKS,
                       passed=lambda t, r: t != "delta")
    s_short_task["rows"] = [
        row for row in s_short_task["rows"]
        if not (row["task"] == "delta" and row["rep"] == 4)
    ]
    s_short_task_b = src("m__baseline__shorttask", range(5), TASKS, cfg="baseline",
                         flags={"envboot": False},
                         passed=lambda t, r: t in ("alpha", "beta"))
    s_short_task_b["rows"] = [
        row for row in s_short_task_b["rows"]
        if not (row["task"] == "delta" and row["rep"] == 4)
    ]
    write_tree(root, [s_short_task, s_short_task_b])
    shorttask_json = os.path.join(root, "shorttask.json")
    r_shorttask = run_compare(root, "--tag", "shorttask", "--baseline", base_json,
                              "--max-drop", "0.05", "--fail-on-regression",
                              "--no-coverage-audit", "--json-out", shorttask_json)
    stg = json.load(open(shorttask_json)).get("regression_gate") or {}
    check("underrepresented task exits 1 with task_set_mismatch",
          r_shorttask.returncode == 1
          and stg.get("passed") is False
          and "task_set_mismatch" in (stg.get("failure_reasons") or [])
          and any(
              x.get("cell") == f"{MODEL}|full"
              and any(
                  u.get("task") == "delta" and u.get("actual_n") == 4 and u.get("expected_n") == 5
                  for u in (x.get("underrepresented_tasks") or [])
              )
              for x in (stg.get("task_set_mismatches") or [])
          ),
          f"rc={r_shorttask.returncode} stg={stg}")

    # 1e. Shrunk repeat count (3 < 5) fails closed with insufficient_repeats
    write_tree(root, [
        src("m__full__shortrep", range(3), TASKS,
            passed=lambda t, r: t != "delta"),
        src("m__baseline__shortrep", range(5), TASKS, cfg="baseline",
            flags={"envboot": False},
            passed=lambda t, r: t in ("alpha", "beta")),
    ])
    shortrep_json = os.path.join(root, "shortrep.json")
    r_shortrep = run_compare(root, "--tag", "shortrep", "--baseline", base_json,
                             "--max-drop", "0.05", "--fail-on-regression",
                             "--no-coverage-audit", "--json-out", shortrep_json)
    srg = json.load(open(shortrep_json)).get("regression_gate") or {}
    check("shrunk repeat count exits 1 with insufficient_repeats",
          r_shortrep.returncode == 1
          and "INSUFFICIENT REPEATS" in r_shortrep.stdout
          and srg.get("passed") is False
          and "insufficient_repeats" in (srg.get("failure_reasons") or [])
          and any(
              x.get("cell") == f"{MODEL}|full"
              and x.get("current_n_repeats") == 3
              and x.get("baseline_n_repeats") == 5
              for x in (srg.get("insufficient_repeats") or [])
          ),
          f"rc={r_shortrep.returncode} srg={srg}")

    # 1f. Single-repeat candidate (n_repeats == 1) fails closed with degenerate_interval
    write_tree(root, [
        src("m__full__onerep", [0], TASKS,
            passed=lambda t, r: t != "delta"),
        src("m__baseline__onerep", range(5), TASKS, cfg="baseline",
            flags={"envboot": False},
            passed=lambda t, r: t in ("alpha", "beta")),
    ])
    onerep_json = os.path.join(root, "onerep.json")
    r_onerep = run_compare(root, "--tag", "onerep", "--baseline", base_json,
                           "--max-drop", "0.05", "--fail-on-regression",
                           "--no-coverage-audit", "--json-out", onerep_json)
    org = json.load(open(onerep_json)).get("regression_gate") or {}
    check("single-repeat candidate exits 1 with degenerate_interval and insufficient_repeats",
          r_onerep.returncode == 1
          and "DEGENERATE INTERVALS" in r_onerep.stdout
          and org.get("passed") is False
          and "degenerate_interval" in (org.get("failure_reasons") or [])
          and "insufficient_repeats" in (org.get("failure_reasons") or [])
          and any(
              x.get("cell") == f"{MODEL}|full" and x.get("n_repeats") == 1
              for x in (org.get("degenerate_intervals") or [])
          ),
          f"rc={r_onerep.returncode} org={org}")

    # Even against a 1-repeat baseline, n_repeats == 1 still fails closed with degenerate_interval
    one_base_json = os.path.join(root, "one-base.json")
    r_one_base = run_compare(root, "--tag", "onerep", "--no-coverage-audit",
                             "--json-out", one_base_json)
    check("1-repeat report builds cleanly for degeneracy self-check",
          r_one_base.returncode == 0, r_one_base.stderr[-300:])
    r_one_self = run_compare(root, "--tag", "onerep", "--baseline", one_base_json,
                             "--max-drop", "0.05", "--fail-on-regression",
                             "--no-coverage-audit", "--json-out",
                             os.path.join(root, "one-self.json"))
    osg = json.load(open(os.path.join(root, "one-self.json"))).get("regression_gate") or {}
    check("n_repeats == 1 fails closed with degenerate_interval even against 1-repeat baseline",
          r_one_self.returncode == 1
          and osg.get("passed") is False
          and "degenerate_interval" in (osg.get("failure_reasons") or [])
          and "insufficient_repeats" not in (osg.get("failure_reasons") or [])
          and osg["cells"][f"{MODEL}|full"]["status"] == "degenerate_interval",
          f"rc={r_one_self.returncode} osg={osg}")

    # 2. Clear statistically confirmed regression (75% -> 25% across all 5 repeats) exits 1
    write_tree(root, [
        src("m__full__reg", range(5), TASKS,
            passed=lambda t, r: t == "alpha"),
    ])
    reg_json = os.path.join(root, "reg.json")
    r_reg = run_compare(root, "--tag", "reg", "--baseline", base_json,
                        "--max-drop", "0.05", "--fail-on-regression",
                        "--no-coverage-audit", "--json-out", reg_json)
    check("confirmed regression exits 1", r_reg.returncode == 1,
          f"rc={r_reg.returncode} stderr={r_reg.stderr}")
    check("json-out is still written when gate exits 1",
          os.path.isfile(reg_json))
    reg_doc = json.load(open(reg_json))
    rg = reg_doc.get("regression_gate") or {}
    check("regression_gate passed=False on regression",
          rg.get("passed") is False, str(rg))
    check("regression_gate names regressed cell",
          f"{MODEL}|full" in (rg.get("regressed_cells") or []), str(rg))
    check("failure_reasons includes regression",
          "regression" in (rg.get("failure_reasons") or []), str(rg))

    # Without --fail-on-regression, --baseline reports the failure but exits 0
    r_dry = run_compare(root, "--tag", "reg", "--baseline", base_json,
                        "--max-drop", "0.05", "--no-coverage-audit")
    check("--baseline without --fail-on-regression exits 0",
          r_dry.returncode == 0, f"rc={r_dry.returncode}")

    # 3. Exact boundary drop (75% -> 50% with --max-drop 0.25) exits 0
    write_tree(root, [
        src("m__full__edge", range(5), TASKS,
            passed=lambda t, r: t in ("alpha", "beta")),
        src("m__baseline__edge", range(5), TASKS, cfg="baseline",
            flags={"envboot": False},
            passed=lambda t, r: t in ("alpha", "beta")),
    ])
    r_edge = run_compare(root, "--tag", "edge", "--baseline", base_json,
                         "--gate-profile", "replay",
                         "--max-drop", "0.25", "--fail-on-regression",
                         "--no-coverage-audit")
    check("exact boundary drop (drop == max_drop) exits 0",
          r_edge.returncode == 0,
          f"rc={r_edge.returncode} out={r_edge.stdout[-300:]}")

    # 4. Overlapping 95% CI (point mean dips slightly below baseline, CI includes baseline) exits 0
    # Reps: 1.0, 1.0, 0.5, 0.5, 0.5 -> mean 0.70 (drop 0.05), 95% CI [0.5, 0.9] overlaps 0.75
    write_tree(root, [
        src("m__full__noisy", range(5), TASKS,
            passed=lambda t, r: True if r < 2 else t in ("alpha", "beta")),
        src("m__baseline__noisy", range(5), TASKS, cfg="baseline",
            flags={"envboot": False},
            passed=lambda t, r: t in ("alpha", "beta")),
    ])
    r_noisy = run_compare(root, "--tag", "noisy", "--baseline", base_json,
                          "--gate-profile", "replay",
                          "--max-drop", "0.0", "--fail-on-regression",
                          "--no-coverage-audit")
    check("overlapping 95% CI is not flagged as confirmed regression",
          r_noisy.returncode == 0,
          f"rc={r_noisy.returncode} out={r_noisy.stdout[-300:]}")

    # 5. Unserved provider refusal (n_unserved > 0) exits 1 with distinct infra message
    s_unserved = src("m__full__unserved", range(5), TASKS,
                     passed=lambda t, r: False)
    for row in s_unserved["rows"]:
        row["steps"] = 1
        row["output_tokens"] = 0
        row["stop_reason"] = "error:AccountRefused"
        row["errors"] = ["AccountRefused: HTTP 402: quota exhausted"]
    write_tree(root, [s_unserved])
    unserved_json = os.path.join(root, "unserved.json")
    r_unserved = run_compare(root, "--tag", "unserved", "--baseline", base_json,
                             "--max-drop", "0.05", "--fail-on-regression",
                             "--no-coverage-audit", "--json-out", unserved_json)
    check("unserved episodes exit 1", r_unserved.returncode == 1,
          f"rc={r_unserved.returncode}")
    check("unserved failure emits distinct infrastructure error on stderr",
          "infrastructure failure" in r_unserved.stderr.lower()
          and "unserved" in r_unserved.stderr.lower(), r_unserved.stderr)
    ug = json.load(open(unserved_json)).get("regression_gate") or {}
    check("unserved failure_reasons contains unserved_episodes, not regression",
          "unserved_episodes" in (ug.get("failure_reasons") or [])
          and "regression" not in (ug.get("failure_reasons") or []), str(ug))
    check("unserved cell status is unserved",
          ug.get("cells", {}).get(f"{MODEL}|full", {}).get("status") == "unserved",
          str(ug.get("cells")))

    # 6. Protocol drift (baseline vs current) fails closed without --allow-drift, passes with it
    write_tree(root, [
        src("m__full__drift", range(5), TASKS,
            proto=dict(PROTO, temperature=1.0),
            passed=lambda t, r: t != "delta"),
        src("m__baseline__drift", range(5), TASKS, cfg="baseline",
            flags={"envboot": False},
            proto=dict(PROTO, temperature=1.0),
            passed=lambda t, r: t in ("alpha", "beta")),
    ])
    drift_json = os.path.join(root, "drift.json")
    r_drift = run_compare(root, "--tag", "drift", "--baseline", base_json,
                          "--gate-profile", "replay",
                          "--max-drop", "0.05", "--fail-on-regression",
                          "--no-coverage-audit", "--json-out", drift_json)
    check("baseline-vs-current protocol drift exits 1 without --allow-drift",
          r_drift.returncode == 1, f"rc={r_drift.returncode}")
    dg = json.load(open(drift_json)).get("regression_gate") or {}
    check("protocol_drift recorded in failure_reasons",
          "protocol_drift" in (dg.get("failure_reasons") or []), str(dg))
    r_drift_ok = run_compare(root, "--tag", "drift", "--baseline", base_json,
                             "--gate-profile", "replay",
                             "--max-drop", "0.05", "--fail-on-regression",
                             "--allow-drift", "--no-coverage-audit")
    check("--allow-drift waives protocol drift in regression gate",
          r_drift_ok.returncode == 0,
          f"rc={r_drift_ok.returncode} err={r_drift_ok.stderr}")

    # 7. Contrast drift within the current run fails closed without --allow-drift
    write_tree(root, [
        src("m__full__cdrift", range(5), TASKS,
            passed=lambda t, r: t != "delta"),
        src("m__baseline__cdrift", range(5), TASKS, cfg="baseline",
            flags={"envboot": False},
            proto=dict(PROTO, num_predict=8192),
            passed=lambda t, r: t in ("alpha", "beta")),
    ])
    r_cdrift = run_compare(root, "--tag", "cdrift", "--baseline", base_json,
                           "--max-drop", "0.05", "--fail-on-regression",
                           "--no-coverage-audit")
    check("contrast protocol drift exits 1 without --allow-drift",
          r_cdrift.returncode == 1, f"rc={r_cdrift.returncode}")

    # 8. Missing baseline cell fails closed with exit 1
    s_other = src("other__full__miss", range(5), TASKS,
                  passed=lambda t, r: True)
    s_other["_model"] = OTHER
    write_tree(root, [s_other])
    miss_json = os.path.join(root, "miss.json")
    r_miss = run_compare(root, "--tag", "miss", "--baseline", base_json,
                         "--max-drop", "0.05", "--fail-on-regression",
                         "--no-coverage-audit", "--json-out", miss_json)
    check("missing baseline cell exits 1", r_miss.returncode == 1,
          f"rc={r_miss.returncode}")
    mg = json.load(open(miss_json)).get("regression_gate") or {}
    check("missing_baseline_cells names the absent cell",
          f"{OTHER}|full" in (mg.get("missing_baseline_cells") or []), str(mg))

    # 9. All-starved (unmeasurable) cell fails closed with exit 1
    s_starved = src("m__full__starved", [0, 1], TASKS, passed=lambda t, r: False)
    for row in s_starved["rows"]:
        row["steps"] = 1
        row["output_tokens"] = 0
        row["stop_reason"] = "error:ModelError"
        row["errors"] = ["ModelError: TimeoutError: timed out"]
    write_tree(root, [s_starved])
    r_starved = run_compare(root, "--tag", "starved", "--baseline", base_json,
                            "--max-drop", "0.05", "--fail-on-regression",
                            "--no-coverage-audit")
    check("all-starved unmeasurable cell exits 1", r_starved.returncode == 1,
          f"rc={r_starved.returncode}")

    # 10. Empty selection with --fail-on-regression fails closed with exit 1
    r_empty = run_compare(root, "--tag", "nonexistent-tag",
                          "--baseline", base_json, "--fail-on-regression")
    check("empty results with --fail-on-regression exits 1",
          r_empty.returncode == 1, f"rc={r_empty.returncode}")

    # 11. Cell-assembly conflict still exits 2 even with --baseline --fail-on-regression
    write_tree(root, [
        src("m__full__ov1", [0, 1, 2], TASKS),
        src("m__full__ov2", [2, 3, 4], TASKS),
    ])
    r_conflict = run_compare(root, "--tag", "ov1,ov2", "--baseline", base_json,
                             "--fail-on-regression")
    check("cell-assembly conflict still exits 2 with --fail-on-regression",
          r_conflict.returncode == 2, f"rc={r_conflict.returncode}")

    # 12. Invalid CLI flags / malformed baseline exit 2
    r_nobase = run_compare(root, "--tag", "pass", "--fail-on-regression")
    check("--fail-on-regression without --baseline exits 2",
          r_nobase.returncode == 2, f"rc={r_nobase.returncode}")
    r_baddrop = run_compare(root, "--tag", "pass", "--baseline", base_json,
                            "--max-drop", "-0.1", "--fail-on-regression")
    check("negative --max-drop exits 2", r_baddrop.returncode == 2,
          f"rc={r_baddrop.returncode}")
    bad_base = os.path.join(root, "bad_base.json")
    with open(bad_base, "w") as f:
        f.write("{not json")
    r_badbase = run_compare(root, "--tag", "pass", "--baseline", bad_base,
                            "--fail-on-regression")
    check("malformed baseline JSON exits 2", r_badbase.returncode == 2,
          f"rc={r_badbase.returncode}")

# ---------------------------------- tool-call taxonomy, strict drift & decoding gate
print("tool-call taxonomy aggregation, strict_tool_decoding drift, and decoding gates")
with tempfile.TemporaryDirectory() as root:
    # 1. Pooling a strict cell with a non-strict cell triggers protocol drift in compare.py.
    write_tree(root, [
        src("m__full__nonstrict", [0, 1], TASKS,
            proto=dict(PROTO, strict_tool_decoding=False)),
        src("m__full__strict", [2, 3], TASKS,
            proto=dict(PROTO, strict_tool_decoding=True)),
    ])
    r_strict_pool = run_compare(root, "--tag", "nonstrict,strict", "--no-coverage-audit")
    check("pooling strict and non-strict cells is refused by compare.py",
          r_strict_pool.returncode == 2
          and "strict_tool_decoding" in (r_strict_pool.stderr + r_strict_pool.stdout),
          f"rc={r_strict_pool.returncode} err={r_strict_pool.stderr[:300]}")
    r_strict_pool_waived = run_compare(root, "--tag", "nonstrict,strict",
                                       "--allow-drift", "--no-coverage-audit")
    check("pooling strict and non-strict cells succeeds with --allow-drift",
          r_strict_pool_waived.returncode == 0,
          f"rc={r_strict_pool_waived.returncode} err={r_strict_pool_waived.stderr[:300]}")

    # 2. Historical baseline (no strict_tool_decoding key) compares cleanly with non-strict default.
    s_legacy_base = src("m__full__lbase", range(3), TASKS,
                        passed=lambda t, r: t != "delta")
    for row in s_legacy_base["rows"]:
        row["tool_calls"] = 10
        row["tool_errors"] = 0
    write_tree(root, [s_legacy_base])
    lbase_json = os.path.join(root, "lbase.json")
    r_lbase = run_compare(root, "--tag", "lbase", "--no-coverage-audit",
                          "--json-out", lbase_json)
    check("legacy baseline report builds cleanly", r_lbase.returncode == 0,
          r_lbase.stderr[-300:])

    # Current run with strict_tool_decoding=False and flat pass rate, but clean decoding.
    s_def_curr = src("m__full__defcurr", range(3), TASKS,
                     proto=dict(PROTO, strict_tool_decoding=False),
                     passed=lambda t, r: t != "delta")
    for row in s_def_curr["rows"]:
        row["tool_calls"] = 10
        row["tool_errors"] = 0
        row["tool_call_telemetry"] = {
            "malformed_calls": 0, "fallback_parses": 0, "arguments_repaired": 0,
        }
    write_tree(root, [s_def_curr])
    r_def_vs_leg = run_compare(root, "--tag", "defcurr", "--baseline", lbase_json,
                               "--gate-profile", "replay",
                               "--max-drop", "0.05", "--fail-on-regression",
                               "--no-coverage-audit")
    check("default non-strict cell compares cleanly against legacy baseline without drift",
          r_def_vs_leg.returncode == 0,
          f"rc={r_def_vs_leg.returncode} out={r_def_vs_leg.stdout[-400:]}")

    # 3. Legacy manvi.loop row aggregation (without tool_call_telemetry) is surfaced by compare.py.
    s_manvi_leg = src("m__full__manvileg", [0], TASKS, passed=lambda t, r: True)
    for row in s_manvi_leg["rows"]:
        row["tool_calls"] = 9
        row["manvi"] = {"loop": {"malformed": 1, "malformed_exhausted": True,
                                 "tool_surface_narrowed": True, "panicked": 1}}
    write_tree(root, [s_manvi_leg])
    mleg_json = os.path.join(root, "mleg.json")
    r_mleg = run_compare(root, "--tag", "manvileg", "--no-coverage-audit",
                         "--json-out", mleg_json)
    mleg_cell = json.load(open(mleg_json))["cells"][f"{MODEL}|full"]
    check("compare.py surfaces legacy manvi.loop malformed telemetry",
          r_mleg.returncode == 0
          and mleg_cell["tool_call_telemetry"]["malformed_calls"] == 4
          and mleg_cell["tool_call_telemetry"]["malformed_exhausted"] is True
          and mleg_cell["tool_call_telemetry"]["tool_surface_narrowed"] is True
          and abs(mleg_cell["malformed_rate_per_call"] - 0.1) < 1e-9,
          str(mleg_cell.get("tool_call_telemetry")))

    # 4. Flat pass rate + decoding spike: warn-only when thresholds unset, fail-closed when set.
    s_spike = src("m__full__spike", range(3), TASKS,
                  proto=dict(PROTO, strict_tool_decoding=False),
                  passed=lambda t, r: t != "delta")
    for row in s_spike["rows"]:
        row["tool_calls"] = 8
        row["tool_errors"] = 0
        row["tool_call_telemetry"] = {
            "malformed_calls": 2,    # 2 / (8 + 2) = 0.20
            "fallback_parses": 2,    # 2 / 10 = 0.20
            "arguments_repaired": 3, # 3 / 10 = 0.30
        }
    write_tree(root, [s_spike])

    # Default (no thresholds): warn-only, gate still passes!
    warn_json = os.path.join(root, "warn.json")
    r_warn = run_compare(root, "--tag", "spike", "--baseline", lbase_json,
                         "--gate-profile", "replay",
                         "--max-drop", "0.05", "--fail-on-regression",
                         "--no-coverage-audit", "--json-out", warn_json)
    wg = json.load(open(warn_json))["regression_gate"]
    check("decoding spike without thresholds is warn-only and passes gate",
          r_warn.returncode == 0 and wg["passed"] is True
          and f"{MODEL}|full" in wg["decoding_warned_cells"]
          and wg["decoding_regressed_cells"] == []
          and "TOOL-CALL DECODING WARNINGS" in r_warn.stdout,
          f"rc={r_warn.returncode} wg={wg}")

    # With opt-in thresholds exceeded: fails closed with tool_call_decoding_regression,
    # separate from pass-rate regression.
    fail_json = os.path.join(root, "decfail.json")
    r_decfail = run_compare(root, "--tag", "spike", "--baseline", lbase_json,
                            "--max-drop", "0.05",
                            "--max-malformed-rate-increase", "0.05",
                            "--max-fallback-rate-increase", "0.05",
                            "--max-repair-rate-increase", "0.10",
                            "--fail-on-regression",
                            "--no-coverage-audit", "--json-out", fail_json)
    fg = json.load(open(fail_json))["regression_gate"]
    fcell = fg["cells"][f"{MODEL}|full"]
    check("decoding spike exceeding opt-in thresholds exits 1 with tool_call_decoding_regression",
          r_decfail.returncode == 1 and fg["passed"] is False
          and "tool_call_decoding_regression" in fg["failure_reasons"]
          and "regression" not in fg["failure_reasons"]
          and fg["regressed_cells"] == []
          and fg["decoding_regressed_cells"] == [f"{MODEL}|full"]
          and fcell["status"] == "decoding_regressed"
          and set(fcell["tool_call_decoding"]["exceeded_metrics"]) == {"malformed", "fallback", "repair"}
          and "TOOL-CALL DECODING REGRESSED CELLS" in r_decfail.stdout,
          f"rc={r_decfail.returncode} fg={fg}")

    # Invalid decoding threshold exits 2.
    r_badthr = run_compare(root, "--tag", "spike", "--baseline", lbase_json,
                           "--max-malformed-rate-increase", "1.5")
    check("out-of-range --max-malformed-rate-increase exits 2",
          r_badthr.returncode == 2, f"rc={r_badthr.returncode}")

# ------------------------------------------------ multi-metric regression gate
print("multi-metric regression gate (prompt_tokens, output_tokens, wall_s, tool_errors)")
with tempfile.TemporaryDirectory() as root:
    def _mk_metric_src(dirname, prompt_tok=1000, out_tok=200, wall_s=10.0,
                       tool_err=0.5, include_prompt=True):
        s = src(dirname, range(5), TASKS, passed=lambda t, r: t != "delta")
        for idx, row in enumerate(s["rows"]):
            if include_prompt:
                row["prompt_tokens"] = prompt_tok
            row["output_tokens"] = out_tok
            row["wall_s"] = wall_s
            row["tool_errors"] = 1 if (idx % 2 == 0 and tool_err == 0.5) else int(tool_err)
        return s

    write_tree(root, [_mk_metric_src("m__full__mmbase")])
    mm_base = os.path.join(root, "mm-base.json")
    r_mmbase = run_compare(root, "--tag", "mmbase", "--no-coverage-audit",
                           "--json-out", mm_base)
    check("multi-metric baseline builds cleanly", r_mmbase.returncode == 0,
          r_mmbase.stdout[-300:] + r_mmbase.stderr[-300:])
    mm_base_doc = json.load(open(mm_base))
    cm = (mm_base_doc.get("cell_metrics") or {}).get(f"{MODEL}|full") or {}
    check("cell_metrics records bootstrap CIs for all four metrics",
          all(
              isinstance(cm.get(k), dict)
              and cm[k].get("mean") is not None
              and cm[k].get("lo") is not None
              and cm[k].get("hi") is not None
              and cm[k].get("n_repeats") == 5
              for k in ("prompt_tokens", "output_tokens", "wall_s", "tool_errors")
          ),
          str(cm))

    # 1. Passing candidate within all thresholds exits 0
    write_tree(root, [_mk_metric_src("m__full__mmpass",
                                     prompt_tok=1050, out_tok=210,
                                     wall_s=10.5, tool_err=0.5)])
    mm_pass_json = os.path.join(root, "mm-pass.json")
    r_mmpass = run_compare(
        root, "--tag", "mmpass", "--baseline", mm_base,
        "--gate-profile", "replay",
        "--max-drop", "0.0",
        "--max-prompt-tokens-increase", "0.10",
        "--max-output-tokens-increase", "0.10",
        "--max-wall-s-increase", "0.10",
        "--max-tool-errors-increase", "0.10",
        "--fail-on-regression", "--no-coverage-audit",
        "--json-out", mm_pass_json,
    )
    check("multi-metric passing run exits 0", r_mmpass.returncode == 0,
          r_mmpass.stdout[-400:] + r_mmpass.stderr[-400:])
    mp_gate = json.load(open(mm_pass_json)).get("regression_gate") or {}
    check("multi-metric passing run records per-metric pass verdicts",
          mp_gate.get("passed") is True
          and all(
              (mp_gate["cells"][f"{MODEL}|full"]["metrics"][k]["status"] == "pass")
              for k in ("prompt_tokens", "output_tokens", "wall_s", "tool_errors")
          ),
          str(mp_gate))

    # 2. Synthetic 2x regression on each metric fails with exit 1 even with unchanged pass rate
    for metric, flag, kwargs in (
        ("prompt_tokens", "--max-prompt-tokens-increase", {"prompt_tok": 2000}),
        ("output_tokens", "--max-output-tokens-increase", {"out_tok": 400}),
        ("wall_s", "--max-wall-s-increase", {"wall_s": 20.0}),
        ("tool_errors", "--max-tool-errors-increase", {"tool_err": 1.0}),
    ):
        tag = f"mmreg_{metric}"
        write_tree(root, [_mk_metric_src(f"m__full__{tag}", **kwargs)])
        out_j = os.path.join(root, f"{tag}.json")
        r_mr = run_compare(
            root, "--tag", tag, "--baseline", mm_base,
            "--max-drop", "0.0", flag, "0.20",
            "--fail-on-regression", "--no-coverage-audit",
            "--json-out", out_j,
        )
        check(f"2x {metric} regression exits 1 with unchanged pass rate",
              r_mr.returncode == 1,
              f"rc={r_mr.returncode} out={r_mr.stdout[-300:]} err={r_mr.stderr}")
        g = json.load(open(out_j)).get("regression_gate") or {}
        check(f"{metric} regression recorded in regression_gate",
              g.get("passed") is False
              and "metric_regression" in (g.get("failure_reasons") or [])
              and any(x.get("metric") == metric for x in (g.get("regressed_metrics") or []))
              and g["cells"][f"{MODEL}|full"]["metrics"][metric]["status"] == "regressed",
              str(g))
        check(f"{metric} regression printed to console output",
              metric in r_mr.stdout and "REGRESSED" in r_mr.stdout,
              r_mr.stdout[-500:])

    # 3. Legacy baseline without cell_metrics: pass-rate-only passes, metric threshold fails closed
    legacy_doc = {k: v for k, v in mm_base_doc.items() if k != "cell_metrics"}
    legacy_base = os.path.join(root, "legacy-base.json")
    with open(legacy_base, "w") as f:
        json.dump(legacy_doc, f)
    r_leg_ok = run_compare(
        root, "--tag", "mmpass", "--baseline", legacy_base,
        "--gate-profile", "replay",
        "--max-drop", "0.05", "--fail-on-regression", "--no-coverage-audit",
    )
    check("legacy baseline without cell_metrics still passes pass-rate-only gate",
          r_leg_ok.returncode == 0,
          f"rc={r_leg_ok.returncode} err={r_leg_ok.stderr}")
    leg_fail_json = os.path.join(root, "leg-fail.json")
    r_leg_fail = run_compare(
        root, "--tag", "mmpass", "--baseline", legacy_base,
        "--max-drop", "0.05", "--max-prompt-tokens-increase", "0.20",
        "--fail-on-regression", "--no-coverage-audit",
        "--json-out", leg_fail_json,
    )
    check("legacy baseline fails closed when non-pass metric threshold is enabled",
          r_leg_fail.returncode == 1, f"rc={r_leg_fail.returncode}")
    lg = json.load(open(leg_fail_json)).get("regression_gate") or {}
    check("missing baseline metric is named in regression_gate and stdout",
          "missing_baseline_metrics" in (lg.get("failure_reasons") or [])
          and any(x.get("metric") == "prompt_tokens"
                  for x in (lg.get("missing_baseline_metrics") or []))
          and "prompt_tokens" in r_leg_fail.stdout,
          str(lg))

    # 4. Candidate missing metric fails closed as unmeasurable_metrics
    write_tree(root, [_mk_metric_src("m__full__mmunmeas", include_prompt=False)])
    unmeas_json = os.path.join(root, "mm-unmeas.json")
    r_unm = run_compare(
        root, "--tag", "mmunmeas", "--baseline", mm_base,
        "--max-prompt-tokens-increase", "0.20",
        "--fail-on-regression", "--no-coverage-audit",
        "--json-out", unmeas_json,
    )
    check("candidate missing required metric exits 1",
          r_unm.returncode == 1, f"rc={r_unm.returncode}")
    ug2 = json.load(open(unmeas_json)).get("regression_gate") or {}
    check("unmeasurable_metrics names missing candidate metric",
          "unmeasurable_metrics" in (ug2.get("failure_reasons") or [])
          and any(x.get("metric") == "prompt_tokens"
                  for x in (ug2.get("unmeasurable_metrics") or [])),
          str(ug2))

    # 5. Negative metric threshold exits 2
    for flag in ("--max-prompt-tokens-increase", "--max-output-tokens-increase",
                 "--max-wall-s-increase", "--max-tool-errors-increase"):
        r_neg = run_compare(root, "--tag", "mmpass", "--baseline", mm_base,
                            flag, "-0.05", "--fail-on-regression")
        check(f"negative {flag} exits 2", r_neg.returncode == 2,
              f"rc={r_neg.returncode}")

# ------------------------------------------------ shared protocol schema & fail-closed guards
print("shared protocol schema & fail-closed versioned pooling guards")
from mh.pool import PROTOCOL_SCHEMA_VERSION, PROVENANCE_KEYS  # noqa: E402

_schema_path = os.path.join(os.path.dirname(HERE), "manvi", "cmd", "manvibench", "protocol_schema.json")
with open(_schema_path, encoding="utf-8") as _fh:
    _schema_doc = json.load(_fh)
check("there is one protocol schema file: bench/ carries no copy of it",
      not os.path.exists(os.path.join(HERE, "protocol_schema.json")))
check("PROTOCOL_KEYS loaded from protocol_schema.json has 28 keys",
      len(PROTOCOL_KEYS) == 28 and tuple(_schema_doc["protocol_keys"]) == PROTOCOL_KEYS)
check("PROVENANCE_KEYS loaded from protocol_schema.json",
      tuple(_schema_doc["provenance_keys"]) == PROVENANCE_KEYS)
check("PROTOCOL_SCHEMA_VERSION matches protocol_schema.json (v4)",
      PROTOCOL_SCHEMA_VERSION == _schema_doc["protocol_schema_version"] and PROTOCOL_SCHEMA_VERSION == 4)

_FULL_VER = {k: None for k in PROTOCOL_KEYS}
_FULL_VER.update(PROTO)
_FULL_VER["strict_tool_decoding"] = False
_FULL_VER["provider_credentials_forwarded"] = False
_FULL_VER["protocol_schema_version"] = PROTOCOL_SCHEMA_VERSION

# provider_credentials_forwarded (manvibench --forward-provider-credentials):
# a legacy stamp without it reads False; a versioned stamp must carry a bool,
# and a forwarded arm never pools with a withheld one.
check("provider_credentials_forwarded is a protocol key; forwarded_env_names is provenance",
      "provider_credentials_forwarded" in PROTOCOL_KEYS
      and "forwarded_env_names" in PROVENANCE_KEYS)
check("forwarded vs withheld manvi-cli arms are protocol drift",
      "provider_credentials_forwarded" in protocol_drift(
          _FULL_VER, dict(_FULL_VER, provider_credentials_forwarded=True)))
_no_fwd = dict(_FULL_VER)
del _no_fwd["provider_credentials_forwarded"]
check("a versioned stamp missing provider_credentials_forwarded fails closed",
      "provider_credentials_forwarded" in protocol_drift(_FULL_VER, _no_fwd))
check("a versioned stamp with a non-bool provider_credentials_forwarded fails closed",
      "provider_credentials_forwarded" in protocol_drift(
          _FULL_VER, dict(_FULL_VER, provider_credentials_forwarded="yes")))
check("forwarded_env_names differing alone is not protocol drift",
      protocol_drift(dict(_FULL_VER, forwarded_env_names=["A"]),
                     dict(_FULL_VER, forwarded_env_names=["B"])) == [])

check("complete versioned stamp agrees with itself",
      protocol_drift(_FULL_VER, dict(_FULL_VER)) == [])
check("complete versioned stamp (strict=False) compares cleanly with unversioned legacy PROTO",
      protocol_drift(_FULL_VER, dict(PROTO)) == [], str(protocol_drift(_FULL_VER, dict(PROTO))))
check("complete versioned stamp (strict=True) drifts against unversioned legacy PROTO",
      protocol_drift(dict(_FULL_VER, strict_tool_decoding=True), dict(PROTO)) == ["strict_tool_decoding"])

_VER_NO_STRICT = {k: v for k, v in _FULL_VER.items() if k != "strict_tool_decoding"}
check("versioned stamp omitting strict_tool_decoding fails closed against complete versioned stamp",
      "strict_tool_decoding" in protocol_drift(_VER_NO_STRICT, _FULL_VER),
      str(protocol_drift(_VER_NO_STRICT, _FULL_VER)))
check("two versioned stamps both omitting strict_tool_decoding fail closed",
      "strict_tool_decoding" in protocol_drift(_VER_NO_STRICT, dict(_VER_NO_STRICT)),
      str(protocol_drift(_VER_NO_STRICT, dict(_VER_NO_STRICT))))
check("versioned stamp omitting strict_tool_decoding fails closed even against legacy PROTO",
      "strict_tool_decoding" in protocol_drift(_VER_NO_STRICT, dict(PROTO)),
      str(protocol_drift(_VER_NO_STRICT, dict(PROTO))))
check("versioned stamp with strict_tool_decoding=None fails closed",
      "strict_tool_decoding" in protocol_drift(dict(_FULL_VER, strict_tool_decoding=None), _FULL_VER))
_VER_NO_EXT = {k: v for k, v in _FULL_VER.items() if k != "external_suite"}
check("versioned stamp omitting any required protocol key fails closed",
      "external_suite" in protocol_drift(_VER_NO_EXT, _FULL_VER),
      str(protocol_drift(_VER_NO_EXT, _FULL_VER)))
check("merge_conflicts refuses pooling when a versioned stamp omits strict_tool_decoding",
      merge_conflicts([src("a", [0], proto=_VER_NO_STRICT), src("b", [1], proto=_FULL_VER)]) != [])

# ------------------------------------------------------- local_server_version
print("local_server_version pooling guards")
check("local_server_version is in PROTOCOL_KEYS",
      "local_server_version" in PROTOCOL_KEYS)
_p_vllm_a = dict(PROTO, local_runtime="vllm", local_base_url="http://127.0.0.1:8000/v1",
                 local_base_url_class="loopback", env_ollama_version=None,
                 local_server_version="0.8.2")
_p_vllm_b = dict(_p_vllm_a, local_server_version="0.8.3")
_p_vllm_unv = dict(_p_vllm_a, local_server_version="unversioned")
_p_vllm_null = dict(_p_vllm_a, local_server_version=None)
check("matching vLLM local_server_version pools cleanly",
      protocol_drift(_p_vllm_a, dict(_p_vllm_a)) == [],
      str(protocol_drift(_p_vllm_a, dict(_p_vllm_a))))
check("differing local_server_version triggers protocol_drift",
      protocol_drift(_p_vllm_a, _p_vllm_b) == ["local_server_version"],
      str(protocol_drift(_p_vllm_a, _p_vllm_b)))
check("unversioned vs concrete local_server_version triggers protocol_drift",
      protocol_drift(_p_vllm_unv, _p_vllm_a) == ["local_server_version"],
      str(protocol_drift(_p_vllm_unv, _p_vllm_a)))
check("two null local_server_version values on non-Ollama local runs trigger protocol_drift",
      protocol_drift(_p_vllm_null, dict(_p_vllm_null)) == ["local_server_version"],
      str(protocol_drift(_p_vllm_null, dict(_p_vllm_null))))
_p_lms_null = dict(_p_vllm_null, local_runtime="lm-studio",
                   local_base_url="http://127.0.0.1:1234/v1")
check("two null local_server_version values on LM Studio runs trigger protocol_drift",
      protocol_drift(_p_lms_null, dict(_p_lms_null)) == ["local_server_version"],
      str(protocol_drift(_p_lms_null, dict(_p_lms_null))))
check("historical Ollama cells with matching env_ollama_version and absent local_server_version still pool",
      protocol_drift(PROTO, dict(PROTO)) == [],
      str(protocol_drift(PROTO, dict(PROTO))))
_p_unattested_local = dict(PROTO, local_runtime=None, local_base_url=None,
                           local_base_url_class=None, local_server_version=None,
                           env_ollama_version=None)
_drift_unattested = protocol_drift(_p_unattested_local, dict(_p_unattested_local))
check("two local stamps with null local_runtime and local_server_version trigger drift on both",
      "local_runtime" in _drift_unattested and "local_server_version" in _drift_unattested,
      str(_drift_unattested))
check("merge_conflicts refuses pooling two unattested local cells with null runtime and version",
      merge_conflicts([
          src("a", range(3), proto=_p_unattested_local),
          src("b", range(3, 6), proto=dict(_p_unattested_local)),
      ]) != [])
_p_ollama_no_ver = dict(_p_unattested_local, local_runtime="ollama")
check("two Ollama stamps lacking both local_server_version and env_ollama_version trigger drift",
      protocol_drift(_p_ollama_no_ver, dict(_p_ollama_no_ver)) == ["local_server_version"],
      str(protocol_drift(_p_ollama_no_ver, dict(_p_ollama_no_ver))))
_p_hosted_null_local = dict(_p_unattested_local, env_api_provider="anthropic",
                            env_api_endpoint="https://api.anthropic.com")
check("hosted API stamps with null local_runtime and local_server_version pool cleanly",
      protocol_drift(_p_hosted_null_local, dict(_p_hosted_null_local)) == [],
      str(protocol_drift(_p_hosted_null_local, dict(_p_hosted_null_local))))
_c_unv = merge_conflicts([
    src("a", range(3), proto=_p_vllm_a),
    src("b", range(3, 6), proto=_p_vllm_unv),
])
check("merge_conflicts refuses merging unversioned with versioned cells",
      any("local_server_version" in x for x in _c_unv), str(_c_unv))

# ------------------------------------------- manvibench head-to-head layouts
print("compare.py loads manvibench head-to-head cells, old layout and new")
with tempfile.TemporaryDirectory() as root:
    # Before the flat-sibling layout a multi-harness run wrote an aggregate
    # summary.json with rows: [] and nested <out-dir>/<harness>/ cells. The
    # aggregate is not a cell; its nested harness cells are.
    agg_dir = os.path.join(root, "m__h2h__legacyh2h")
    os.makedirs(agg_dir)
    with open(os.path.join(agg_dir, "summary.json"), "w") as f:
        json.dump({"model": MODEL, "config": {"name": "h2h", "runner": "manvibench"},
                   "protocol": PROTO, "active_harnesses": ["manvi", "pi"],
                   "harnesses": [], "rows": []}, f)
    for h in ("manvi", "pi"):
        hs = src(h, [0, 1], TASKS[:2], cfg=h)
        hd = os.path.join(agg_dir, h)
        os.makedirs(hd)
        with open(os.path.join(hd, "summary.json"), "w") as f:
            json.dump({"model": MODEL, "config": hs["config"], "protocol": hs["protocol"],
                       "rows": hs["rows"]}, f)
    out = os.path.join(root, "h2h.json")
    r = run_compare(root, "--tag", "legacyh2h", "--reference-config", "manvi",
                    "--no-coverage-audit", "--json-out", out)
    check("compare.py loads a pre-flat-layout head-to-head run",
          r.returncode == 0, r.stdout[-400:] + r.stderr[-400:])
    cells = json.load(open(out)).get("cells", {}) if r.returncode == 0 else {}
    check("the nested harness cells are loaded",
          f"{MODEL}|manvi" in cells and f"{MODEL}|pi" in cells, str(sorted(cells)))
    check("the rows:[] aggregate is not loaded as a cell",
          f"{MODEL}|h2h" not in cells, str(sorted(cells)))

with tempfile.TemporaryDirectory() as root:
    # manvibench writes prompt_tokens: null when a harness did not report it.
    # A cell total that counted null as 0 would publish a measured-looking
    # number for telemetry nobody recorded.
    cn = src("m__full__nulltok", [0, 1], TASKS[:2], cfg="full")
    for i, row in enumerate(cn["rows"]):
        row["prompt_tokens"] = None if i == 0 else 700
    write_tree(root, [cn])
    out = os.path.join(root, "nulltok.json")
    r = run_compare(root, "--tag", "nulltok", "--no-coverage-audit", "--json-out", out)
    check("compare.py accepts rows with prompt_tokens: null",
          r.returncode == 0, r.stdout[-400:] + r.stderr[-400:])
    cell = json.load(open(out))["cells"].get(f"{MODEL}|full", {}) if r.returncode == 0 else {}
    check("a cell with an unrecorded prompt_tokens reports the total as null, not a sum",
          "prompt_tokens" in cell and cell["prompt_tokens"] is None, str(cell.get("prompt_tokens")))
# ------------------------- fail-closed missing baseline decoding telemetry
print("fail-closed decoding thresholds when baseline telemetry is absent")
import compare as cmp_mod  # noqa: E402

with tempfile.TemporaryDirectory() as root:
    # Build a valid current report with 0.0 decoding rates, and a legacy baseline
    # stripped of tool_call_telemetry and *_rate_per_call (matching pre-PR-#546 baselines).
    s_clean = src("m__full__decok", range(3), TASKS,
                  proto=dict(PROTO, strict_tool_decoding=False),
                  passed=lambda t, r: True if r == 0 else t != "delta")
    for row in s_clean["rows"]:
        row["tool_calls"] = 10
        row["tool_errors"] = 0
        row["tool_call_telemetry"] = {
            "malformed_calls": 0, "fallback_parses": 0, "arguments_repaired": 0,
        }
    write_tree(root, [s_clean])
    cur_json = os.path.join(root, "decok.json")
    r_cur = run_compare(root, "--tag", "decok", "--no-coverage-audit",
                        "--json-out", cur_json)
    check("clean decoding report builds cleanly", r_cur.returncode == 0,
          r_cur.stderr[-300:])
    cur_doc = json.load(open(cur_json))

    legacy_no_dec = json.loads(json.dumps(cur_doc))
    for cell in legacy_no_dec["cells"].values():
        cell.pop("tool_call_telemetry", None)
        cell.pop("malformed_rate_per_call", None)
        cell.pop("fallback_rate_per_call", None)
        cell.pop("repair_rate_per_call", None)
    legacy_no_dec_path = os.path.join(root, "legacy-no-dec.json")
    with open(legacy_no_dec_path, "w") as f:
        json.dump(legacy_no_dec, f)

    # Direct evaluate_regression_gate unit checks: each threshold independently fails closed.
    for kw_name, mname in (
        ("max_malformed_rate_increase", "malformed"),
        ("max_fallback_rate_increase", "fallback"),
        ("max_repair_rate_increase", "repair"),
    ):
        gate = cmp_mod.evaluate_regression_gate(
            cur_doc, legacy_no_dec, max_drop=0.0, **{kw_name: 0.0}
        )
        check(f"evaluate_regression_gate fails closed when {kw_name} is set and baseline telemetry is absent",
              gate["passed"] is False
              and "missing_baseline_decoding_telemetry" in gate["failure_reasons"]
              and any(x["metric"] == mname for x in gate["missing_baseline_decoding"])
              and gate["cells"][f"{MODEL}|full"]["tool_call_decoding"]["metrics"][mname]["status"]
              == "missing_baseline_telemetry",
              str(gate))

    # Without decoding thresholds, legacy baseline without telemetry still passes pass-rate gate.
    gate_unconfigured = cmp_mod.evaluate_regression_gate(cur_doc, legacy_no_dec, max_drop=0.0)
    check("legacy baseline without decoding telemetry passes when no decoding threshold is set",
          gate_unconfigured["passed"] is True
          and gate_unconfigured["missing_baseline_decoding"] == [],
          str(gate_unconfigured))

    # Current report missing decoding telemetry also fails closed when threshold is set.
    cur_no_dec = json.loads(json.dumps(cur_doc))
    for cell in cur_no_dec["cells"].values():
        cell.pop("tool_call_telemetry", None)
        cell.pop("malformed_rate_per_call", None)
        cell.pop("fallback_rate_per_call", None)
        cell.pop("repair_rate_per_call", None)
    gate_cur_missing = cmp_mod.evaluate_regression_gate(
        cur_no_dec, cur_doc, max_drop=0.0, max_malformed_rate_increase=0.0
    )
    check("evaluate_regression_gate fails closed when current decoding telemetry is absent",
          gate_cur_missing["passed"] is False
          and "unmeasurable_decoding_telemetry" in gate_cur_missing["failure_reasons"]
          and any(x["metric"] == "malformed" for x in gate_cur_missing["unmeasurable_decoding"]),
          str(gate_cur_missing))

    # CLI end-to-end check against legacy baseline with decoding threshold exits 1.
    cli_missing_json = os.path.join(root, "cli-missing-dec.json")
    r_cli_miss = run_compare(
        root, "--tag", "decok", "--baseline", legacy_no_dec_path,
        "--max-drop", "0.0",
        "--max-malformed-rate-increase", "0.0",
        "--fail-on-regression", "--no-coverage-audit",
        "--json-out", cli_missing_json,
    )
    check("CLI compare.py exits 1 when baseline decoding telemetry is missing and threshold is set",
          r_cli_miss.returncode == 1
          and "MISSING BASELINE DECODING TELEMETRY" in r_cli_miss.stdout,
          f"rc={r_cli_miss.returncode} out={r_cli_miss.stdout[-300:]}")

    # Episode rows with explicit tool_call_telemetry: null (e.g. crashed manvi-cli
    # subprocess) must propagate null to cell summary and fail closed even when
    # tool_calls > 0.
    s_null_tc = src("m__full__decnull", [0, 1], TASKS, passed=lambda t, r: True)
    for row in s_null_tc["rows"]:
        row["tool_calls"] = 3
        row["tool_call_telemetry"] = None
    write_tree(root, [s_null_tc])
    null_tc_json = os.path.join(root, "dec-null.json")
    r_null_tc = run_compare(
        root, "--tag", "decnull", "--baseline", cur_json,
        "--max-drop", "0.0",
        "--max-malformed-rate-increase", "0.0",
        "--fail-on-regression", "--no-coverage-audit",
        "--json-out", null_tc_json,
    )
    null_tc_doc = json.load(open(null_tc_json)) if os.path.exists(null_tc_json) else {}
    null_cell = null_tc_doc.get("cells", {}).get(f"{MODEL}|full", {})
    check("explicit null tool_call_telemetry on episode rows propagates null and fails closed",
          r_null_tc.returncode == 1
          and null_cell.get("tool_call_telemetry") is None
          and null_cell.get("malformed_rate_per_call") is None
          and "unmeasurable_decoding_telemetry" in null_tc_doc.get("regression_gate", {}).get("failure_reasons", []),
          f"rc={r_null_tc.returncode} cell={null_cell} gate={null_tc_doc.get('regression_gate')}")

# ------------------------- max_starved_fraction & external null-telemetry timeouts
print("regression gate max_starved_fraction and external null-telemetry timeouts")
with tempfile.TemporaryDirectory(prefix="mh-pool-starved-gate-") as root:
    s_base = src("m__full__sbase", [0, 1], TASKS, passed=lambda t, r: True)
    write_tree(root, [s_base])
    base_json = os.path.join(root, "base.json")
    r_base = run_compare(root, "--tag", "sbase", "--no-coverage-audit", "--json-out", base_json)
    check("starved-gate baseline builds cleanly", r_base.returncode == 0, r_base.stderr)

    # 1. Partial starvation within budget (1/8 = 0.125 <= 0.25) passes gate.
    s_ok = src("m__full__sok", [0, 1], TASKS, passed=lambda t, r: True)
    s_ok["rows"][0]["passed"] = False
    s_ok["rows"][0]["steps"] = 1
    s_ok["rows"][0]["output_tokens"] = 0
    s_ok["rows"][0]["stop_reason"] = "loop_error"
    s_ok["rows"][0]["starved_serving"] = True
    write_tree(root, [s_ok])
    ok_json = os.path.join(root, "sok.json")
    r_ok = run_compare(
        root, "--tag", "sok", "--baseline", base_json,
        "--gate-profile", "replay",
        "--max-drop", "0.0", "--max-starved-fraction", "0.25",
        "--fail-on-regression", "--no-coverage-audit", "--json-out", ok_json,
    )
    check("starvation within max_starved_fraction exits 0", r_ok.returncode == 0,
          f"rc={r_ok.returncode} out={r_ok.stdout[-300:]}")
    ok_gate = json.load(open(ok_json)).get("regression_gate") or {}
    check("starvation within budget records starved_exceeded=False",
          ok_gate.get("passed") is True
          and ok_gate.get("starved_exceeded_cells") == []
          and ok_gate["cells"][f"{MODEL}|full"]["n_starved"] == 1
          and ok_gate["cells"][f"{MODEL}|full"]["starved_exceeded"] is False,
          str(ok_gate))

    # 2. Starvation exceeding budget (3/8 = 0.375 > 0.25) fails closed even though usable pass rate is 100%.
    s_over = src("m__full__sover", [0, 1], TASKS, passed=lambda t, r: True)
    for idx in (0, 1, 2):
        s_over["rows"][idx]["passed"] = False
        s_over["rows"][idx]["steps"] = 1
        s_over["rows"][idx]["output_tokens"] = 0
        s_over["rows"][idx]["stop_reason"] = "loop_error"
        s_over["rows"][idx]["starved_serving"] = True
    write_tree(root, [s_over])
    over_json = os.path.join(root, "sover.json")
    r_over = run_compare(
        root, "--tag", "sover", "--baseline", base_json,
        "--max-drop", "0.0", "--max-starved-fraction", "0.25",
        "--fail-on-regression", "--no-coverage-audit", "--json-out", over_json,
    )
    check("excessive starvation exits 1 when exceeding max_starved_fraction",
          r_over.returncode == 1
          and "EXCESSIVE STARVATION" in r_over.stdout,
          f"rc={r_over.returncode} out={r_over.stdout[-300:]}")
    over_gate = json.load(open(over_json)).get("regression_gate") or {}
    check("excessive starvation records failure_reason and cell status",
          over_gate.get("passed") is False
          and "excessive_starvation" in (over_gate.get("failure_reasons") or [])
          and f"{MODEL}|full" in (over_gate.get("starved_exceeded_cells") or [])
          and over_gate["cells"][f"{MODEL}|full"]["status"] == "excessive_starvation"
          and over_gate["cells"][f"{MODEL}|full"]["n_starved"] == 3,
          str(over_gate))

    # 3. External harness null-telemetry timeouts are NOT dropped and fail the pass-rate gate.
    s_ext = src("m__full__sext", [0, 1], TASKS, passed=lambda t, r: True)
    for row in s_ext["rows"]:
        if row["task"] in TASKS[:2]:
            row["passed"] = False
            row["steps"] = None
            row["prompt_tokens"] = None
            row["output_tokens"] = None
            row["stop_reason"] = "timeout"
            row["errors"] = ["episode timed out after 30s"]
            row["starved_serving"] = False
    write_tree(root, [s_ext])
    ext_json = os.path.join(root, "sext.json")
    r_ext = run_compare(
        root, "--tag", "sext", "--baseline", base_json,
        "--max-drop", "0.05", "--fail-on-regression",
        "--no-coverage-audit", "--json-out", ext_json,
    )
    check("external null-telemetry timeouts fail pass-rate regression gate",
          r_ext.returncode == 1, f"rc={r_ext.returncode} out={r_ext.stdout[-300:]}")
    ext_doc = json.load(open(ext_json))
    ext_cell = ext_doc["cells"][f"{MODEL}|full"]
    ext_gate = ext_doc.get("regression_gate") or {}
    check("external null-telemetry timeouts stay in n_usable (n_starved=0) and trigger regression",
          ext_cell["n_starved"] == 0
          and ext_cell["n_usable"] == 8
          and abs(ext_cell["mean"] - 0.5) < 1e-12
          and "regression" in (ext_gate.get("failure_reasons") or []),
          str((ext_cell, ext_gate)))

    # 4. Out-of-range --max-starved-fraction exits 2.
    r_bad_frac = run_compare(
        root, "--tag", "sok", "--baseline", base_json,
        "--max-starved-fraction", "1.5", "--no-coverage-audit",
    )
    check("out-of-range --max-starved-fraction exits 2",
          r_bad_frac.returncode == 2, f"rc={r_bad_frac.returncode}")

# ------------------------- committed replay baseline invariants
print("committed replay-baseline.json invariants")
replay_base_path = os.path.join(HERE, "ci", "replay-baseline.json")
replay_base_doc = json.load(open(replay_base_path))
replay_cell = replay_base_doc["cells"]["replay-ci-model|manvi"]
check("bench/ci/replay-baseline.json records tool_call_telemetry and *_rate_per_call",
      isinstance(replay_cell.get("tool_call_telemetry"), dict)
      and replay_cell.get("malformed_rate_per_call") == 0.0
      and replay_cell.get("fallback_rate_per_call") == 0.0
      and replay_cell.get("repair_rate_per_call") == 0.0
      and replay_base_doc["provenance"]["replay-ci-model|manvi"]["protocol"]["runner"] == "manvibench",
      str(replay_cell))
replay_self_gate = cmp_mod.evaluate_regression_gate(
    replay_base_doc, replay_base_doc, max_drop=0.0, max_starved_fraction=0.0,
    gate_profile="replay",
)
check("multi-repeat zero-variance replay-baseline.json passes self-gate",
      replay_self_gate["passed"] is True
      and replay_self_gate["degenerate_intervals"] == []
      and replay_self_gate["insufficient_repeats"] == []
      and replay_self_gate["task_set_mismatches"] == [],
      str(replay_self_gate))

paper_base_path = os.path.join(HERE, "paper", "stats-ext-cerebras.json")
paper_base_doc = json.load(open(paper_base_path))
paper_self_gate = cmp_mod.evaluate_regression_gate(paper_base_doc, paper_base_doc, max_drop=0.0)
check("committed paper/stats-ext-cerebras.json passes self-gate",
      paper_self_gate["passed"] is True
      and paper_self_gate["missing_candidate_cells"] == [],
      str(paper_self_gate))
paper_one_cell = json.loads(json.dumps(paper_base_doc))
first_key = next(iter(paper_one_cell["cells"]))
paper_one_cell["cells"] = {first_key: paper_one_cell["cells"][first_key]}
paper_partial_fail = cmp_mod.evaluate_regression_gate(paper_one_cell, paper_base_doc, max_drop=0.0)
check("single-cell subset against paper/stats-ext-cerebras.json fails closed by default",
      paper_partial_fail["passed"] is False
      and "missing_candidate_cells" in paper_partial_fail["failure_reasons"]
      and len(paper_partial_fail["missing_candidate_cells"]) == len(paper_base_doc["cells"]) - 1,
      str(paper_partial_fail))
paper_partial_ok = cmp_mod.evaluate_regression_gate(
    paper_one_cell, paper_base_doc, max_drop=0.0, allow_partial_cells=True
)
check("single-cell subset against paper/stats-ext-cerebras.json passes with allow_partial_cells=True",
      paper_partial_ok["passed"] is True
      and paper_partial_ok["partial_cells_allowed"] is True,
      str(paper_partial_ok))

from mh.pool import (BOOL_PROTOCOL_KEYS, build_protocol_stamp,  # noqa: E402
                     task_set_digest, validate_protocol_stamp)

tasks_root = os.path.join(HERE, "tasks")
disk_tasks = sorted(
    d for d in os.listdir(tasks_root)
    if os.path.isdir(os.path.join(tasks_root, d))
    and os.path.isfile(os.path.join(tasks_root, d, "task.json"))
)
baseline_tasks = sorted(
    (replay_base_doc.get("per_task") or {}).get("replay-ci-model|manvi", {}).keys()
)
check("bench/ci/replay-baseline.json covers every task in bench/tasks/ with no extras",
      baseline_tasks == disk_tasks,
      f"missing={sorted(set(disk_tasks) - set(baseline_tasks))} extra={sorted(set(baseline_tasks) - set(disk_tasks))}")
rep_denoms = (replay_base_doc.get("provenance") or {}).get("replay-ci-model|manvi", {}).get("rep_denominators") or {}
check("bench/ci/replay-baseline.json rep_denominators match len(bench/tasks/)",
      bool(rep_denoms) and all(v == len(disk_tasks) for v in rep_denoms.values()),
      f"rep_denominators={rep_denoms} expected={len(disk_tasks)}")
replay_fixtures_dir = os.path.join(HERE, "ci", "replay")
if os.path.isdir(replay_fixtures_dir):
    fixture_tasks = sorted(
        fn[:-len(".json")] for fn in os.listdir(replay_fixtures_dir)
        if fn.endswith(".json") and os.path.isfile(os.path.join(replay_fixtures_dir, fn))
    )
    check("bench/ci/replay/ fixtures match bench/tasks/ and bench/ci/replay-baseline.json",
          fixture_tasks == disk_tasks == baseline_tasks,
          f"missing_fixtures={sorted(set(disk_tasks) - set(fixture_tasks))} "
          f"extra_fixtures={sorted(set(fixture_tasks) - set(disk_tasks))}")

replay_proto = replay_base_doc["provenance"]["replay-ci-model|manvi"]["protocol"]
check("bench/ci/replay-baseline.json stamps v4 protocol_schema_version, task_set_digest, and repeat_count",
      replay_proto.get("protocol_schema_version") == 4
      and replay_proto.get("repeat_count") == 2
      and replay_proto.get("task_set_digest") == task_set_digest(disk_tasks),
      str({k: replay_proto.get(k) for k in ("protocol_schema_version", "repeat_count", "task_set_digest")}))

# ------------------------- shared protocol builder & validator
print("shared protocol builder & validator (build_protocol_stamp / validate_protocol_stamp)")

_built_default = build_protocol_stamp(env_api_provider="anthropic")
check("build_protocol_stamp initializes all PROTOCOL_KEYS and protocol_schema_version",
      _built_default.get("protocol_schema_version") == PROTOCOL_SCHEMA_VERSION
      and all(k in _built_default for k in PROTOCOL_KEYS),
      str(sorted(set(PROTOCOL_KEYS) - set(_built_default))))
check("build_protocol_stamp defaults every BOOL_PROTOCOL_KEYS entry to False",
      all(_built_default.get(k) is False for k in BOOL_PROTOCOL_KEYS),
      str({k: _built_default.get(k) for k in BOOL_PROTOCOL_KEYS}))
check("build_protocol_stamp produces a self-consistent stamp (protocol_drift(p, p) == [])",
      protocol_drift(_built_default, _built_default) == [],
      str(protocol_drift(_built_default, _built_default)))

_unattested_default_rejected = False
try:
    build_protocol_stamp()
except ValueError:
    _unattested_default_rejected = True
check("build_protocol_stamp rejects unattested all-null local stamp by default",
      _unattested_default_rejected)

for _bk in BOOL_PROTOCOL_KEYS:
    for _bad_val in (None, "false", 0):
        _rejected = False
        try:
            build_protocol_stamp(env_api_provider="anthropic", **{_bk: _bad_val})
        except ValueError:
            _rejected = True
        check(f"build_protocol_stamp rejects non-bool {_bk}={_bad_val!r}", _rejected)

_missing_key_rejected = False
try:
    _bad_missing = dict(_built_default)
    del _bad_missing["max_steps"]
    validate_protocol_stamp(_bad_missing)
except ValueError:
    _missing_key_rejected = True
check("validate_protocol_stamp rejects versioned stamp missing a PROTOCOL_KEYS entry",
      _missing_key_rejected)

_self_drift_rejected = False
try:
    build_protocol_stamp(local_runtime="vllm", local_server_version=None)
except ValueError:
    _self_drift_rejected = True
check("build_protocol_stamp rejects self-drifting non-Ollama stamp with null local_server_version",
      _self_drift_rejected)

check("validate_protocol_stamp allows legacy unversioned stamp when require_versioned=False",
      validate_protocol_stamp(dict(PROTO), require_versioned=False) == PROTO)

# ------------------------- fail-closed coverage, repeat, sample-size, and degeneracy gate
print("fail-closed coverage, repeat count, sample size, and degeneracy gate")
with tempfile.TemporaryDirectory(prefix="mh-pool-failclosed-gate-") as root:
    # Build a 2-cell baseline with 3 repeats and non-degenerate variance on m|full.
    # m|full repeat rates: rep0=0.75 (3/4), rep1=1.0 (4/4), rep2=0.5 (2/4) -> non-degenerate.
    s_fc_full = src(
        "m__full__fcbase", range(3), TASKS,
        passed=lambda t, r: (
            True if r == 1 else
            (t != "delta" if r == 0 else t in ("alpha", "beta"))
        ),
    )
    s_fc_base = src(
        "m__baseline__fcbase", range(3), TASKS, cfg="baseline",
        flags={"envboot": False},
        passed=lambda t, r: t in ("alpha", "beta"),
    )
    write_tree(root, [s_fc_full, s_fc_base])
    fc_base_json = os.path.join(root, "fc-base.json")
    r_fc_base = run_compare(root, "--tag", "fcbase", "--no-coverage-audit",
                            "--json-out", fc_base_json)
    check("fail-closed baseline builds cleanly", r_fc_base.returncode == 0,
          r_fc_base.stderr[-300:])
    fc_base_doc = json.load(open(fc_base_json))
    check("fail-closed baseline m|full is non-degenerate",
          f"cells:{MODEL}|full" not in (fc_base_doc.get("degenerate_intervals") or {}),
          str(fc_base_doc.get("degenerate_intervals")))

    # Baseline against itself passes under replay profile and populates all required gate fields.
    gate_self = cmp_mod.evaluate_regression_gate(
        fc_base_doc, fc_base_doc, max_drop=0.0, gate_profile="replay"
    )
    check("baseline against itself passes and populates new gate fields",
          gate_self["passed"] is True
          and gate_self.get("dropped_baseline_cells") == []
          and gate_self.get("dropped_tasks") == {}
          and gate_self.get("insufficient_repeat_cells") == []
          and gate_self.get("shrunk_sample_cells") == []
          and gate_self.get("degenerate_cells") == [f"{MODEL}|baseline"]
          and isinstance(gate_self.get("ergonomics"), dict),
          str(gate_self))

    # 1. Dropped baseline cell fails closed by default; waived with allow_dropped_cells=True.
    doc_drop_cell = json.loads(json.dumps(fc_base_doc))
    doc_drop_cell["cells"].pop(f"{MODEL}|baseline")
    doc_drop_cell["per_task"].pop(f"{MODEL}|baseline", None)
    doc_drop_cell["provenance"].pop(f"{MODEL}|baseline", None)
    gate_drop_cell = cmp_mod.evaluate_regression_gate(doc_drop_cell, fc_base_doc, max_drop=0.0)
    check("dropped baseline cell fails closed with dropped_baseline_cells",
          gate_drop_cell["passed"] is False
          and "dropped_baseline_cells" in (gate_drop_cell.get("failure_reasons") or [])
          and f"{MODEL}|baseline" in (gate_drop_cell.get("dropped_baseline_cells") or []),
          str(gate_drop_cell))
    gate_drop_cell_waived = cmp_mod.evaluate_regression_gate(
        doc_drop_cell, fc_base_doc, max_drop=0.0, allow_dropped_cells=True,
        gate_profile="replay",
    )
    check("dropped baseline cell passes when allow_dropped_cells=True and records waiver",
          gate_drop_cell_waived["passed"] is True
          and gate_drop_cell_waived.get("dropped_cells_allowed") is True
          and f"{MODEL}|baseline" in (gate_drop_cell_waived.get("dropped_baseline_cells") or []),
          str(gate_drop_cell_waived))

    # 2. Dropped baseline task fails closed with dropped_tasks.
    doc_drop_task = json.loads(json.dumps(fc_base_doc))
    doc_drop_task["per_task"][f"{MODEL}|full"].pop("delta")
    gate_drop_task = cmp_mod.evaluate_regression_gate(doc_drop_task, fc_base_doc, max_drop=0.0)
    check("dropped baseline task fails closed with dropped_tasks",
          gate_drop_task["passed"] is False
          and "dropped_tasks" in (gate_drop_task.get("failure_reasons") or [])
          and "delta" in ((gate_drop_task.get("dropped_tasks") or {}).get(f"{MODEL}|full") or []),
          str(gate_drop_task))

    # 3. n_repeats == 1 fails closed with degenerate_interval even if baseline also had 1 repeat.
    doc_rep1_base = json.loads(json.dumps(fc_base_doc))
    doc_rep1_cur = json.loads(json.dumps(fc_base_doc))
    doc_rep1_base["cells"][f"{MODEL}|full"]["n_repeats"] = 1
    doc_rep1_cur["cells"][f"{MODEL}|full"]["n_repeats"] = 1
    gate_rep1 = cmp_mod.evaluate_regression_gate(doc_rep1_cur, doc_rep1_base, max_drop=0.0)
    check("n_repeats == 1 fails closed with degenerate_interval",
          gate_rep1["passed"] is False
          and "degenerate_interval" in (gate_rep1.get("failure_reasons") or [])
          and any(
              x.get("cell") == f"{MODEL}|full" and x.get("n_repeats") == 1
              for x in (gate_rep1.get("degenerate_intervals") or [])
          ),
          str(gate_rep1))

    # 4. Reduced n_repeats below baseline (2 < 3) fails closed with insufficient_repeats.
    doc_rep_reduced = json.loads(json.dumps(fc_base_doc))
    doc_rep_reduced["cells"][f"{MODEL}|full"]["n_repeats"] = 2
    gate_rep_reduced = cmp_mod.evaluate_regression_gate(doc_rep_reduced, fc_base_doc, max_drop=0.0)
    check("reduced n_repeats below baseline fails closed with insufficient_repeats",
          gate_rep_reduced["passed"] is False
          and "insufficient_repeats" in (gate_rep_reduced.get("failure_reasons") or [])
          and f"{MODEL}|full" in (gate_rep_reduced.get("insufficient_repeat_cells") or []),
          str(gate_rep_reduced))

    # 5. Shrunk n_usable below baseline fails closed with shrunk_sample_size.
    doc_shrunk = json.loads(json.dumps(fc_base_doc))
    doc_shrunk["cells"][f"{MODEL}|full"]["n_usable"] = (
        doc_shrunk["cells"][f"{MODEL}|full"]["n_usable"] - 1
    )
    gate_shrunk = cmp_mod.evaluate_regression_gate(doc_shrunk, fc_base_doc, max_drop=0.0)
    check("shrunk n_usable below baseline fails closed with shrunk_sample_size",
          gate_shrunk["passed"] is False
          and "shrunk_sample_size" in (gate_shrunk.get("failure_reasons") or [])
          and f"{MODEL}|full" in (gate_shrunk.get("shrunk_sample_cells") or []),
          str(gate_shrunk))

    # 6. Newly degenerate interval (non-degenerate in baseline, degenerate in current) fails closed.
    doc_new_degen = json.loads(json.dumps(fc_base_doc))
    doc_new_degen.setdefault("degenerate_intervals", {})[f"cells:{MODEL}|full"] = (
        "no observed variance across 3 repeats"
    )
    gate_new_degen = cmp_mod.evaluate_regression_gate(
        doc_new_degen, fc_base_doc, max_drop=0.0, gate_profile="replay"
    )
    check("newly degenerate interval fails closed with degenerate_intervals",
          gate_new_degen["passed"] is False
          and "degenerate_intervals" in (gate_new_degen.get("failure_reasons") or [])
          and f"{MODEL}|full" in (gate_new_degen.get("degenerate_cells") or []),
          str(gate_new_degen))

    # 7. Strict degeneracy enforcement fails even when baseline was also degenerate
    #    and gate_profile="replay" was passed explicitly.
    gate_strict_degen = cmp_mod.evaluate_regression_gate(
        fc_base_doc, fc_base_doc, max_drop=0.0, gate_profile="replay",
        strict_degeneracy=True,
    )
    check("strict_degeneracy fails closed on baseline-matched degenerate cell",
          gate_strict_degen["passed"] is False
          and "degenerate_intervals" in (gate_strict_degen.get("failure_reasons") or [])
          and f"{MODEL}|baseline" in (gate_strict_degen.get("degenerate_cells") or []),
          str(gate_strict_degen))

    # 8. CLI end-to-end check: dropped cell prints DROPPED BASELINE CELLS and exits 1;
    #    --allow-dropped-cells waives it and exits 0.
    write_tree(root, [
        src("m__full__fcpartial", range(3), TASKS,
            passed=lambda t, r: (
                True if r == 1 else
                (t != "delta" if r == 0 else t in ("alpha", "beta"))
            )),
    ])
    partial_json = os.path.join(root, "fc-partial.json")
    r_partial = run_compare(
        root, "--tag", "fcpartial", "--baseline", fc_base_json,
        "--max-drop", "0.0", "--fail-on-regression",
        "--no-coverage-audit", "--json-out", partial_json,
    )
    check("CLI exits 1 on dropped baseline cell with diagnostic heading",
          r_partial.returncode == 1
          and "DROPPED BASELINE CELLS" in r_partial.stdout,
          f"rc={r_partial.returncode} out={r_partial.stdout[-400:]}")
    partial_gate = json.load(open(partial_json)).get("regression_gate") or {}
    check("CLI --json-out includes all fail-closed gate fields",
          all(k in partial_gate for k in (
              "dropped_baseline_cells", "dropped_tasks",
              "insufficient_repeat_cells", "shrunk_sample_cells",
              "degenerate_cells", "ergonomics",
          )),
          str(list(partial_gate.keys())))
    r_partial_waived = run_compare(
        root, "--tag", "fcpartial", "--baseline", fc_base_json,
        "--max-drop", "0.0", "--allow-dropped-cells", "--fail-on-regression",
        "--no-coverage-audit",
    )
    check("CLI --allow-dropped-cells waives dropped baseline cell and exits 0",
          r_partial_waived.returncode == 0
          and "WAIVED" in r_partial_waived.stdout,
          f"rc={r_partial_waived.returncode} out={r_partial_waived.stdout[-400:]}")

# ------------------------- protocol v4 & regression gate completeness guards
print("protocol v4 task_set_digest/repeat_count & regression gate completeness guards")
check("task_set_digest is canonical across order, duplicates, and whitespace",
      task_set_digest(["beta", "alpha", "beta", "  "]) == task_set_digest(["alpha", "beta"])
      and task_set_digest([]) is None
      and task_set_digest(["alpha"]) != task_set_digest(["alpha", "beta"]))

for _bad_digest in ("", "   ", 123):
    _rej = False
    try:
        build_protocol_stamp(env_api_provider="anthropic", task_set_digest=_bad_digest)
    except ValueError:
        _rej = True
    check(f"build_protocol_stamp rejects invalid task_set_digest={_bad_digest!r}", _rej)

for _bad_rep in (0, -1, True, "2", 1.5):
    _rej = False
    try:
        build_protocol_stamp(env_api_provider="anthropic", repeat_count=_bad_rep)
    except ValueError:
        _rej = True
    check(f"build_protocol_stamp rejects invalid repeat_count={_bad_rep!r}", _rej)

_v4_a = build_protocol_stamp(env_api_provider="anthropic", task_ids=TASKS, repeat_count=3)
_v4_narrow = build_protocol_stamp(env_api_provider="anthropic", task_ids=TASKS[:2], repeat_count=3)
_v4_shrunk = build_protocol_stamp(env_api_provider="anthropic", task_ids=TASKS, repeat_count=2)
check("protocol_drift catches narrowed task_set_digest and shrunk repeat_count",
      protocol_drift(_v4_a, _v4_narrow) == ["task_set_digest"]
      and protocol_drift(_v4_a, _v4_shrunk) == ["repeat_count"])
check("merge_conflicts refuses pooling sources with different repeat_count",
      merge_conflicts([src("a", [0, 1, 2], TASKS, proto=_v4_a),
                       src("b", [3, 4], TASKS, proto=_v4_shrunk)]) != [])

with tempfile.TemporaryDirectory() as root:
    # Build a v4 baseline with 2 cells, 4 tasks, 3 repeats.
    v4_base_proto = build_protocol_stamp(
        env_api_provider="anthropic", task_ids=TASKS, repeat_count=3,
    )
    write_tree(root, [
        src("m__full__v4base", range(3), TASKS, proto=v4_base_proto,
            passed=lambda t, r: t != "delta"),
        src("m__baseline__v4base", range(3), TASKS, cfg="baseline",
            flags={"envboot": False}, proto=v4_base_proto,
            passed=lambda t, r: t in ("alpha", "beta")),
    ])
    v4_base_json = os.path.join(root, "v4-baseline.json")
    r_v4b = run_compare(root, "--tag", "v4base", "--no-coverage-audit",
                        "--json-out", v4_base_json)
    check("v4 baseline report builds cleanly", r_v4b.returncode == 0,
          r_v4b.stderr[-300:])

    # Failure mode 1: dropped baseline cell fails closed without --allow-partial-cells.
    write_tree(root, [
        src("m__full__dropcell", range(3), TASKS, proto=v4_base_proto,
            passed=lambda t, r: t != "delta"),
    ])
    dc_json = os.path.join(root, "dropcell.json")
    r_dc = run_compare(root, "--tag", "dropcell", "--baseline", v4_base_json,
                       "--fail-on-regression", "--no-coverage-audit",
                       "--json-out", dc_json)
    dc_gate = json.load(open(dc_json)).get("regression_gate") or {}
    check("v4 dropped cell fails closed with missing_candidate_cells",
          r_dc.returncode == 1
          and "missing_candidate_cells" in (dc_gate.get("failure_reasons") or [])
          and f"{MODEL}|baseline" in (dc_gate.get("missing_candidate_cells") or []),
          str(dc_gate))

    # Failure mode 2: dropped task triggers protocol_drift (task_set_digest) and exits 1.
    v4_narrow_proto = build_protocol_stamp(
        env_api_provider="anthropic", task_ids=TASKS[:3], repeat_count=3,
    )
    write_tree(root, [
        src("m__full__droptask", range(3), TASKS[:3], proto=v4_narrow_proto,
            passed=lambda t, r: True),
        src("m__baseline__droptask", range(3), TASKS[:3], cfg="baseline",
            flags={"envboot": False}, proto=v4_narrow_proto,
            passed=lambda t, r: t in ("alpha", "beta")),
    ])
    dt_json = os.path.join(root, "droptask.json")
    r_dt = run_compare(root, "--tag", "droptask", "--baseline", v4_base_json,
                       "--fail-on-regression", "--no-coverage-audit",
                       "--json-out", dt_json)
    dt_gate = json.load(open(dt_json)).get("regression_gate") or {}
    check("v4 dropped task fails closed with protocol_drift on task_set_digest",
          r_dt.returncode == 1
          and "protocol_drift" in (dt_gate.get("failure_reasons") or [])
          and any("task_set_digest" in d["keys"]
                  for d in dt_gate["protocol_drift"]["baseline"]),
          str(dt_gate))

    # Failure mode 3: shrunk repeat count (3 -> 2) triggers protocol_drift (repeat_count) and exits 1.
    v4_rep2_proto = build_protocol_stamp(
        env_api_provider="anthropic", task_ids=TASKS, repeat_count=2,
    )
    write_tree(root, [
        src("m__full__shrunkrep", range(2), TASKS, proto=v4_rep2_proto,
            passed=lambda t, r: t != "delta"),
        src("m__baseline__shrunkrep", range(2), TASKS, cfg="baseline",
            flags={"envboot": False}, proto=v4_rep2_proto,
            passed=lambda t, r: t in ("alpha", "beta")),
    ])
    sr_json = os.path.join(root, "shrunkrep.json")
    r_sr = run_compare(root, "--tag", "shrunkrep", "--baseline", v4_base_json,
                       "--fail-on-regression", "--no-coverage-audit",
                       "--json-out", sr_json)
    sr_gate = json.load(open(sr_json)).get("regression_gate") or {}
    check("v4 shrunk repeat count fails closed with protocol_drift on repeat_count",
          r_sr.returncode == 1
          and "protocol_drift" in (sr_gate.get("failure_reasons") or [])
          and any("repeat_count" in d["keys"]
                  for d in sr_gate["protocol_drift"]["baseline"]),
          str(sr_gate))

    # Failure mode 4: single-repeat (n_repeats == 1) fails closed with degenerate_interval
    # even when baseline also has n_repeats == 1, while n_repeats == 2 zero-variance passes.
    v4_rep1_proto = build_protocol_stamp(
        env_api_provider="anthropic", task_ids=TASKS, repeat_count=1,
    )
    write_tree(root, [
        src("m__full__rep1base", [0], TASKS, proto=v4_rep1_proto,
            passed=lambda t, r: True),
        src("m__full__rep1cand", [0], TASKS, proto=v4_rep1_proto,
            passed=lambda t, r: True),
    ])
    rep1_base_json = os.path.join(root, "rep1-base.json")
    run_compare(root, "--tag", "rep1base", "--no-coverage-audit",
                "--json-out", rep1_base_json)
    rep1_out_json = os.path.join(root, "rep1-out.json")
    r_rep1 = run_compare(root, "--tag", "rep1cand", "--baseline", rep1_base_json,
                         "--fail-on-regression", "--no-coverage-audit",
                         "--json-out", rep1_out_json)
    rep1_gate = json.load(open(rep1_out_json)).get("regression_gate") or {}
    check("n_repeats == 1 fails closed with degenerate_interval",
          r_rep1.returncode == 1
          and "degenerate_interval" in (rep1_gate.get("failure_reasons") or [])
          and any(
              x.get("cell") == f"{MODEL}|full" and x.get("n_repeats") == 1
              for x in (rep1_gate.get("degenerate_intervals") or [])
          )
          and rep1_gate["cells"][f"{MODEL}|full"]["status"] == "degenerate_interval",
          str(rep1_gate))

    # Multi-repeat zero-variance deterministic replay (n_repeats == 2, all 1.0) still passes!
    write_tree(root, [
        src("m__full__rep2base", [0, 1], TASKS, proto=v4_rep2_proto,
            passed=lambda t, r: True),
        src("m__full__rep2cand", [0, 1], TASKS, proto=v4_rep2_proto,
            passed=lambda t, r: True),
    ])
    rep2_base_json = os.path.join(root, "rep2-base.json")
    run_compare(root, "--tag", "rep2base", "--no-coverage-audit",
                "--json-out", rep2_base_json)
    r_rep2 = run_compare(root, "--tag", "rep2cand", "--baseline", rep2_base_json,
                         "--gate-profile", "replay",
                         "--fail-on-regression", "--no-coverage-audit")
    check("n_repeats == 2 zero-variance deterministic replay still passes",
          r_rep2.returncode == 0, f"rc={r_rep2.returncode} out={r_rep2.stdout[-300:]}")

    # Compatibility fallback: archived v3 baseline lacking task_set_digest and repeat_count.
    v3_base_doc = json.load(open(v4_base_json))
    for prov in v3_base_doc["provenance"].values():
        proto = prov["protocol"]
        proto["protocol_schema_version"] = 3
        proto.pop("task_set_digest", None)
        proto.pop("repeat_count", None)
    v3_base_json = os.path.join(root, "v3-baseline.json")
    with open(v3_base_json, "w") as fh:
        json.dump(v3_base_doc, fh)

    # Matching v4 candidate passes cleanly against v3 baseline without --allow-drift.
    write_tree(root, [
        src("m__full__v4match", range(3), TASKS, proto=v4_base_proto,
            passed=lambda t, r: t != "delta"),
        src("m__baseline__v4match", range(3), TASKS, cfg="baseline",
            flags={"envboot": False}, proto=v4_base_proto,
            passed=lambda t, r: t in ("alpha", "beta")),
    ])
    r_v3_ok = run_compare(root, "--tag", "v4match", "--baseline", v3_base_json,
                          "--gate-profile", "replay",
                          "--fail-on-regression", "--no-coverage-audit")
    check("v4 candidate matching v3 baseline per_task and n_repeats passes cleanly",
          r_v3_ok.returncode == 0, f"rc={r_v3_ok.returncode} out={r_v3_ok.stdout[-300:]}")

    # Narrowed v4 candidate against v3 baseline fails closed via per_task fallback.
    dt_v3_json = os.path.join(root, "droptask-v3.json")
    r_dt_v3 = run_compare(root, "--tag", "droptask", "--baseline", v3_base_json,
                          "--fail-on-regression", "--no-coverage-audit",
                          "--json-out", dt_v3_json)
    dt_v3_gate = json.load(open(dt_v3_json)).get("regression_gate") or {}
    check("v4 dropped task against v3 baseline fails closed with protocol_drift on task_set_digest",
          r_dt_v3.returncode == 1
          and "protocol_drift" in (dt_v3_gate.get("failure_reasons") or [])
          and any("task_set_digest" in d["keys"]
                  for d in dt_v3_gate["protocol_drift"]["baseline"]),
          str(dt_v3_gate))

    # Shrunk repeats against v3 baseline fails closed via n_repeats fallback.
    sr_v3_json = os.path.join(root, "shrunkrep-v3.json")
    r_sr_v3 = run_compare(root, "--tag", "shrunkrep", "--baseline", v3_base_json,
                          "--fail-on-regression", "--no-coverage-audit",
                          "--json-out", sr_v3_json)
    sr_v3_gate = json.load(open(sr_v3_json)).get("regression_gate") or {}
    check("v4 shrunk repeats against v3 baseline fails closed with protocol_drift on repeat_count",
          r_sr_v3.returncode == 1
          and "protocol_drift" in (sr_v3_gate.get("failure_reasons") or [])
          and any("repeat_count" in d["keys"]
                  for d in sr_v3_gate["protocol_drift"]["baseline"]),
          str(sr_v3_gate))


print()
print(f"{len(PASS)} passed, {len(FAIL)} failed")
if FAIL:
    sys.exit(1)
