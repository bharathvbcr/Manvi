#!/usr/bin/env python3
"""Score the gates and apply the pre-stated rules of affected-tests-gate.

  analyze.py --split tuning|held_out [--json OUT]
"""
import argparse
import collections
import json
import pathlib
import random
import subprocess

import replay
import oracle      # noqa: E402  (replay puts it on the path)

RESAMPLES = 10_000
GATES = ["dctestselect", "tests_sandboxed", "tests_open", "fix_sandboxed", "fix_open", "fix_serve", "fix_default", "dcverify", "flagged_open", "tests_prototype", "fix_prototype", "package", "full"]
JUDGED = ["dctestselect", "tests_sandboxed", "tests_open", "fix_sandboxed", "fix_open", "fix_serve", "tests_prototype", "fix_prototype"]
SHIPPED_CAP = 64


def crate_dirs(root):
    meta = json.loads(subprocess.run(["cargo", "metadata", "--no-deps", "--offline", "--format-version", "1"], cwd=root,
                                     capture_output=True, text=True, check=True).stdout)
    return {p["name"]: str(pathlib.Path(p["manifest_path"]).parent.relative_to(root)) for p in meta["packages"]}


class Share:
    """Which of a repository's test files a command executes."""

    def __init__(self, repo, root, tests):
        self.repo, self.root, self.tests, self.lang = repo, root, tests, repo["language"]
        if self.lang == "rust":
            self.dirs = crate_dirs(root)
            order = sorted(self.dirs.items(), key=lambda x: 0 if x[1] == "." else len(x[1]), reverse=True)
            self.owner = {t: next(n for n, d in order if d == "." or t.startswith(d + "/")) for t in tests}
        elif self.lang == "go":
            self.module = next(line.split()[1] for line in (root / "go.mod").read_text().splitlines() if line.startswith("module "))

    def files(self, argv, cwd):
        if argv[0] == "sh":      # the prototype runs Node programs by path
            argv = ["npx", "--no-install", *argv[3:]]
        if self.lang == "rust":
            if "--workspace" in argv:
                return set(self.tests)
            names = {argv[i + 1] for i, a in enumerate(argv) if a == "-p"}
            return {t for t in self.tests if self.owner[t] in names}
        valued = ("--project", "--exclude", "--config", "--root", "-p")
        argv = [a for i, a in enumerate(argv) if i == 0 or argv[i - 1] not in valued or self.lang == "go"]
        args = [a for a in argv[2 if self.lang == "go" else 1:] if not a.startswith("-") and a != "no:cacheprovider"]
        here = pathlib.PurePosixPath(cwd)
        if self.lang == "go":
            if "./..." in args:
                return {t for t in self.tests if here in pathlib.PurePosixPath(t).parents}
            dirs = {str(here / a) if a.startswith(".") else (a[len(self.module):].strip("/") or ".") for a in args}
            return {t for t in self.tests if str(pathlib.PurePosixPath(t).parent) in dirs}
        paths = [str(here / a) for a in args if a not in ("--no-install", "vitest", "run")]
        if not paths:
            return set(self.tests)
        return {t for t in self.tests if any(t == p or t.startswith(p.rstrip("/") + "/") for p in paths)}

    def of(self, commands, dirs):
        got = set().union(*[self.files(a, d) for a, d in zip(commands, dirs)]) if commands else set()
        return len(got) / len(self.tests)


def together(changes):
    """id -> cluster: changes that share a file, directly or through another."""
    parent = {}

    def find(x):
        while parent.setdefault(x, x) != x:
            x = parent[x]
        return x
    for x in changes:
        for p in x["paths"]:
            parent[find(p)] = find(x["paths"][0])
    return {x["id"]: find(x["paths"][0]) for x in changes}


def red_anyway(got, arm):
    """Every command that is red on the change is red with nothing changed."""
    red = [replay.run_key(c) for c in got["runs"] if c["arm"] == arm and c["exit"] > 0]
    return bool(red) and set(red) <= set((got["on_clean"] or {}).get("red", []))


def reached_tests(got):
    """An auto-fix check that an earlier check stopped ran no test."""
    return got["fix"] == "pass" or got["fix_error"].startswith("affected test check")


def no_test_red(got):
    return got["fix"] == "fail" and not any(c["arm"] == "fix" and c["exit"] > 0 for c in got["runs"])


def usable(rows, gate):
    """Undecided on at most 20% of broken (mutants and reverts) and of harmless changes."""
    part = [line(gate, [r for r in rows if r["executed"] and r["broken"] == b], False) for b in (True, False)]
    return all(p and p["undecided_rate"] <= .20 for p in part)


def load(repo):
    data, root = replay.WORK / "data" / repo["name"], replay.WORK / "repos" / repo["name"]
    ran = json.loads((data / "clean.json").read_text())["runs"][0]["files"]
    tests = {f for f in ran if not f.startswith(tuple(repo.get("not_tests", ())))}
    share = Share(repo, root, tests) if repo["language"] != "java" else None
    gate_root = replay.WORK / "copies" / f"{repo['name']}-gate"
    bad = {}
    if (data / "clean-commands.jsonl").exists():
        bad = {r["key"]: r["exit"] > 0 for r in map(json.loads, (data / "clean-commands.jsonl").read_text().splitlines())}
    rows, group = [], together([json.loads(line) for line in (data / "gates.jsonl").read_text().splitlines()])
    path, proto = data / "prototype.jsonl", {}
    if path.exists():
        proto = {x["id"]: x for x in map(json.loads, path.read_text().splitlines())}
    for x in map(json.loads, (data / "gates.jsonl").read_text().splitlines()):
        r = {"id": x["id"], "repo": repo["name"], "kind": x["kind"], "how": x.get("how"), "broken": x["broken"], "executed": x["executed"],
             "cluster": group[x["id"]], "paths": x["paths"], "v": {}, "share": {}, "ms": {}, "empty": not x["manvi"]["paths"], "complete": x["manvi"]["complete"],
             "over_cap": len(x["manvi"]["paths"]) > SHIPPED_CAP}
        red = {replay.command_key(c, gate_root): bad.get(replay.command_key(c, gate_root)) for c in x["runs"] if c["exit"] > 0}
        r["red_when_clean"] = sorted(k for k, v in red.items() if v)
        r["unchecked"] = sorted(k for k, v in red.items() if v is None)
        m, f = x["manvi"], x["manvi_flagged"]
        r["v"]["fix_default"], r["v"]["fix_serve"] = m["default"], m["serve"]
        r["v"]["dcverify"] = {"passed": "pass", "failed": "fail"}.get(m["dcverify"], "undecided")
        if x["executed"]:
            r["v"].update(tests_open=m["open"]["tests"], tests_sandboxed=m["sandboxed"]["tests"], fix_open=m["open"]["fix"], fix_sandboxed=m["sandboxed"]["fix"],
                          flagged_open=f["open"]["tests"], package=x["package"]["verdict"], full="fail" if x["broken"] else "pass")
            r["ms"].update(tests_open=m["open"]["ms"], flagged_open=f["open"]["ms"], package=x["package"]["ms"], tests_sandboxed=m["sandboxed"]["ms"])
            if "dctestselect" in x:
                r["v"]["dctestselect"], r["ms"]["dctestselect"] = x["dctestselect"]["verdict"], x["dctestselect"]["ms"]

            def real(commands, dirs):      # every red command of this gate is red on the clean tree too
                keys = [replay.command_key({"cwd": str(gate_root / d), "argv": a}, gate_root) for a, d in zip(commands, dirs)]
                hit = [k for k in keys if k in red]
                return bool(hit) and all(red[k] for k in hit)

            r["hollow"] = {"tests_open": real(m["commands"], m["dirs"]), "flagged_open": real(f["commands"], f["dirs"]), "package": real(x["package"]["commands"], ["."])}
            r["hollow"]["fix_open"] = r["hollow"]["tests_open"] and reached_tests(m["open"])
            r["hollow"].update(tests_sandboxed=red_anyway(m["sandboxed"], "tests"), fix_sandboxed=red_anyway(m["sandboxed"], "fix"))
            r["no_test_red"] = {"fix_open": m["open"]["fix"] == "fail" and not reached_tests(m["open"]), "fix_sandboxed": no_test_red(m["sandboxed"])}
            again = m["sandboxed"].get("again") or {}
            r["once"] = {"tests_sandboxed": again.get("tests", "fail") != "fail", "fix_sandboxed": again.get("fix", "fail") != "fail"}
            r["flaky_open"] = sum(c["exit"] != 0 and c.get("again") == 0 for c in x["runs"])
            if "dctestselect" in x:
                r["hollow"]["dctestselect"] = real(x["dctestselect"]["commands"], ["."] * len(x["dctestselect"]["commands"]))
        if share:
            r["share"].update(tests_open=share.of(m["commands"], m["dirs"]), flagged_open=share.of(f["commands"], f["dirs"]), package=share.of(x["package"]["commands"], ["."]), full=1.0)
            r["share"].update(tests_sandboxed=r["share"]["tests_open"], **{f"fix_{a}": r["share"]["tests_open"] if x["executed"] and reached_tests(m[a]) else 0.0 for a in ("open", "sandboxed")}, fix_default=0.0, fix_serve=0.0)
            if "dctestselect" in x:
                r["share"]["dctestselect"] = share.of(x["dctestselect"]["commands"], ["."] * len(x["dctestselect"]["commands"]))
        if x["id"] in proto:
            new = proto[x["id"]]
            got, again = new["sandboxed"], new["sandboxed"].get("again") or {}
            for arm in ("tests", "fix"):
                name = arm + "_prototype"
                r["v"][name] = got[arm]
                r["hollow"][name] = red_anyway(got, arm)
                r["once"][name] = again.get(arm, "fail") != "fail"
                if share:
                    r["share"][name] = share.of(new[arm]["commands"], new[arm]["dirs"])
            r["ms"]["tests_prototype"], r["no_test_red"]["fix_prototype"] = got["ms"], no_test_red(got)
        r["dct_full"] = x.get("dctestselect", {}).get("full")
        rows.append(r)
    return rows


def boot(rows, fn, seed=oracle.SEED):
    """95% interval of mean fn(row), resampling source files within repository."""
    by = collections.defaultdict(lambda: collections.defaultdict(list))
    for r in rows:
        by[r["repo"]][r["cluster"]].append(float(fn(r)))
    strata = [[(sum(v), len(v)) for v in c.values()] for c in by.values()]
    rng, out = random.Random(seed), []
    for _ in range(RESAMPLES):
        s = k = 0
        for c in strata:
            for a, b in rng.choices(c, k=len(c)):
                s, k = s + a, k + b
        out.append(s / k)
    out.sort()
    return out[int(.025 * RESAMPLES)], out[int(.975 * RESAMPLES) - 1]


def bound(rows, fn):
    """The preregistered interval, or an exact limit over clusters where the
    bootstrap has nothing to vary (no event, or only events)."""
    hits, k = sum(bool(fn(r)) for r in rows), len({(r["repo"], r["cluster"]) for r in rows})
    if hits == 0:
        return 0.0, 1 - .025 ** (1 / k)
    if hits == len(rows):
        return .025 ** (1 / k), 1.0
    return boot(rows, fn)


def line(gate, rows, intervals=True):
    rows = [r for r in rows if gate in r["v"]]
    if not rows:
        return None
    n = len(rows)
    c = collections.Counter(r["v"][gate] for r in rows)
    is_ = lambda what: lambda r: r["v"][gate] == what      # noqa: E731
    hollow = sum(r["v"][gate] == "fail" and r.get("hollow", {}).get(gate, False) for r in rows)
    shares = [r["share"][gate] for r in rows if gate in r["share"]]
    ms = sorted(r["ms"][gate] for r in rows if gate in r["ms"])
    out = {"n": n, "pass": c["pass"], "fail": c["fail"], "undecided": c["undecided"], "red_when_clean": hollow, "caught": c["fail"] - hollow,
           "pass_rate": c["pass"] / n, "fail_rate": c["fail"] / n, "undecided_rate": c["undecided"] / n, "caught_rate": (c["fail"] - hollow) / n,
           "share": sum(shares) / len(shares) if shares else None, "median_s": ms[len(ms) // 2] / 1000 if ms else None,
           "did_not_repeat": sum(r.get("once", {}).get(gate, False) and r["v"][gate] == "fail" for r in rows)}
    if intervals:
        out.update(pass_ci=bound(rows, is_("pass")), fail_ci=bound(rows, is_("fail")))
    return out


def show(title, rows):
    print(f"\n## {title}")
    print("gate                n  pass  fail undec | caught red-when-clean | passed% [95%]          failed% [95%]          undec%  share  med s")
    out = {}
    num = lambda v: "    -" if v is None else f"{v:5.2f}"      # noqa: E731
    for g in GATES:
        x = line(g, rows)
        if x:
            out[g] = x
            ci = lambda k: f"{100 * x[k + '_rate']:5.1f} [{100 * x[k + '_ci'][0]:4.1f},{100 * x[k + '_ci'][1]:5.1f}]"      # noqa: B023, E731
            print(f"{g:16}{x['n']:5}{x['pass']:6}{x['fail']:6}{x['undecided']:6} | {x['caught']:6}{x['red_when_clean']:15} | {ci('pass')}     {ci('fail')}     "
                  f"{100 * x['undecided_rate']:5.1f}  {num(x['share'])}  {num(x['median_s'])}")
    return out


def judge(rows):
    """The pre-stated rules, one line per gate."""
    mutants, harmless = [r for r in rows if r["kind"] == "mutant" and r["executed"]], [r for r in rows if not r["broken"]]
    out = {}
    print("\n## Rules")
    for g in JUDGED:
        b, h = line(g, mutants), line(g, harmless)
        if not b or not h:
            continue
        per = {n: line(g, [r for r in harmless if r["repo"] == n], False) for n in sorted({r["repo"] for r in harmless})}
        fit = usable(rows, g)
        always_red = [n for n, x in per.items() if x and x["fail_rate"] > .5]
        h1 = "refuted" if b["pass_rate"] > .05 else "no credit" if h["fail_rate"] > .5 else "unresolved" if b["pass_ci"][1] > .05 else "supported"
        h2 = "refuted" if h["fail_rate"] > .02 else "unresolved" if h["fail_ci"][1] > .02 else "supported"
        mine = [r for r in mutants if g in r["v"]]
        p = line("package", mine)
        h3 = "n/a" if g in ("fix_serve",) else "refuted" if p["pass_rate"] <= b["pass_rate"] and p["share"] <= b["share"] else "not claimed" if not fit or h1 == "no credit" else "supported"
        out[g] = {"usable": fit, "red_on_most_harmless_changes_in": always_red, "H1": h1, "H2": h2, "H3": h3,
                  "package_on_the_same_changes": {k: p[k] for k in ("n", "pass_rate", "caught_rate", "share", "median_s")}}
        print(f"{g:16} usable={fit!s:5} H1={h1:10} H2={h2:10} H3={h3:11} package on the same {p['n']}: passed {100 * p['pass_rate']:.1f}% share {p['share']:.2f}"
              f" (gate {100 * b['pass_rate']:.1f}%, {b['share']:.2f})  red on most harmless changes in: {always_red or '-'}")
    return out


def missing(repos):
    """Changes without a verdict. A judgement on part of a run is no judgement."""
    out = {}
    for repo in repos:
        data = replay.WORK / "data" / repo["name"]
        want = replay.expected(repo) if (data / "harmless-truth.jsonl").exists() else {"(harmless changes not run)"}
        planned = {f["id"] for name in ("faults", "harmless") if (data / f"{name}.json").exists() for f in json.loads((data / f"{name}.json").read_text())}
        known = {json.loads(line)["id"] for p in [*data.glob("truth-*.jsonl"), *data.glob("harmless-truth.jsonl")] for line in p.read_text().splitlines()}
        if planned - known:
            out[f"{repo['name']} truth"] = sorted(planned - known)
        for name in ("gates", "prototype"):
            path = data / f"{name}.jsonl"
            have = {json.loads(line)["id"] for line in path.read_text().splitlines()} if path.exists() else set()
            if want - have:
                out[f"{repo['name']} {name}"] = sorted(want - have)
    return out


def adoption(rows, gaps):
    """The prototype's own rule: sandboxed, all four parts, for each arm."""
    out = {}
    for g in ("tests_prototype", "fix_prototype"):
        m, r, h = (line(g, [x for x in rows if keep(x)]) for keep in (lambda x: x["kind"] == "mutant" and x["executed"], lambda x: x["kind"] == "revert" and x["executed"],
                                                                      lambda x: not x["broken"]))
        if not (m and h):
            continue
        parts = {"missed at most 5%": m["pass_rate"] <= .05, "false alarms at most 2%": h["fail_rate"] <= .02,
                 "undecided at most 20%": max(m["undecided_rate"], h["undecided_rate"]) <= .20 and usable(rows, g),
                 "reverts do not contradict": r is not None and (r["pass_rate"] <= .05 or r["pass_ci"][0] <= .05), "every change has a verdict": not gaps}
        out[g] = dict(parts, adopt=all(parts.values()))
        print(g, out[g])
    return out


def truth_quality(repos):
    """The void rule: changes with a first-run failure of which nothing repeated."""
    out = {}
    for repo in repos:
        data = replay.WORK / "data" / repo["name"]
        rows = [json.loads(line) for p in sorted(data.glob("truth-*.jsonl")) for line in p.read_text().splitlines()]
        ids = {f["id"]: f["kind"] for f in json.loads((data / "faults.json").read_text())}
        rows = [r for r in rows if r["id"] in ids]
        first = [r for r in rows if r["failing_tests"] or r["unconfirmed_tests"] or r["status"].startswith("unconfirmable")]
        lost = [r for r in first if not r["failing_tests"]]
        path = data / "harmless-truth.jsonl"
        again = [r for r in map(json.loads, path.read_text().splitlines()) if r["reruns"]] if path.exists() else []
        first, lost = first + again, lost + [r for r in again if r["harmless"]]
        out[repo["name"]] = {"changes_failing_first": len(first), "none_repeated": len(lost), "tests_first": sum(r["failing_tests"] + r["unconfirmed_tests"] for r in rows),
                             "tests_not_repeated": sum(r["unconfirmed_tests"] for r in rows), "placebo_failing": sum(r["kind"] == "placebo" and bool(r["failing_files"]) for r in rows),
                             "status": dict(collections.Counter("usable" if r["status"] == "ok" and r["failing_files"] else "no failing test" if r["status"] == "ok" else r["status"]
                                                                for r in rows if r["kind"] != "placebo"))}
    a, b = sum(x["none_repeated"] for x in out.values()), sum(x["changes_failing_first"] for x in out.values())
    out["void"] = a / b > .02 if b else None
    print(f"\nfirst-run failures that did not repeat: {a} of {b} changes ({100 * a / max(b, 1):.1f}%), void={out['void']}")
    for n, x in out.items():
        if n != "void":
            print(" ", n, x)
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--corpus", default=str(replay.HERE / "corpus.json"))
    ap.add_argument("--split", choices=["tuning", "held_out"], required=True)
    ap.add_argument("--json")
    a = ap.parse_args()
    replay.set_corpus(a.corpus)
    everything = [r for r in replay.corpus().values() if replay.split_of(r) == a.split and r["language"] != "java"]
    gaps = missing(everything)
    for name, ids in gaps.items():
        print(f"INCOMPLETE {name}: {len(ids)} changes have no verdict, e.g. {ids[0]}")
    repos = [r for r in replay.corpus().values() if replay.split_of(r) == a.split and (replay.WORK / "data" / r["name"] / "gates.jsonl").exists()]
    rows = [x for r in repos for x in load(r)]
    kinds = {"broken mutants": lambda r: r["kind"] == "mutant" and r["executed"], "broken reverts": lambda r: r["kind"] == "revert" and r["executed"],
             "harmless": lambda r: not r["broken"] and r["executed"]}
    out = {"missing": gaps, "truth": truth_quality(repos)}
    for title, keep in kinds.items():
        part = [r for r in rows if keep(r)]
        names = sorted({r["repo"] for r in part})
        out[title] = show(title, part)
        out[title + " by repository"] = {n: show(f"{title}: {n}", [r for r in part if r["repo"] == n]) for n in names}
        out[title + " without"] = {n: {g: line(g, [r for r in part if r["repo"] != n], False) for g in GATES} for n in names}
        print(f"\n{title}, passed% / failed% / undecided% with one repository left out")
        for n, x in out[title + " without"].items():
            print(f"  without {n:10}", {g: f"{100 * v['pass_rate']:.0f}/{100 * v['fail_rate']:.0f}/{100 * v['undecided_rate']:.0f}" for g, v in x.items() if v})
    out["rules"], out["adoption"] = judge(rows), adoption(rows, gaps)
    planned = [r for r in rows if r["broken"]]
    print("\nbroken changes with an empty Manvi list:", sum(r["empty"] for r in planned), "of", len(planned), "| over the path cap:", sum(r["over_cap"] for r in planned),
          "| blast complete:", sum(r["complete"] for r in planned), "| dctestselect sent to the full suite:", sum(bool(r["dct_full"]) for r in planned), "of",
          sum(r["dct_full"] is not None for r in planned), "| fixes red without a red test:", {g: sum(r.get("no_test_red", {}).get(g, False) for r in rows) for g in ("fix_open", "fix_sandboxed", "fix_prototype")}, "| red commands not checked on the clean tree:", sum(bool(r["unchecked"]) for r in rows),
          "| open failures on harmless changes that did not repeat:", sum(r.get("flaky_open", 0) for r in rows if not r["broken"]))
    if a.json:
        pathlib.Path(a.json).write_text(json.dumps({"summary": out, "rows": rows}, indent=1))


if __name__ == "__main__":
    main()
