#!/usr/bin/env python3
"""Replay known-broken and harmless changes through the gates.

  replay.py setup                       link repositories and tuning truth into the work root
  replay.py prepare --repo NAME         held out: clean runs and broken changes; all: harmless changes
  replay.py truth --repo NAME [--shard I/N]
  replay.py harmless --repo NAME        run the full suite on every harmless change
  replay.py gates --repo NAME [--limit N]
  replay.py clean --repo NAME           repeat on the unchanged tree every command that failed

Broken changes, their executed truth and the test runners come from DevCouncil's
benchmarks/test-selection (ATG_ORACLE). Work root: ATG_WORK. See
docs/research/affected-tests-gate.md.
"""
import argparse
import collections
import hashlib
import json
import os
import pathlib
import random
import re
import resource
import shutil
import signal
import subprocess
import sys
import tempfile
import time

HERE = pathlib.Path(__file__).resolve().parent
ORACLE = pathlib.Path(os.environ.get("ATG_ORACLE", "/workspace/DevCouncil/benchmarks/test-selection"))
WORK = pathlib.Path(os.environ.get("ATG_WORK", "/workspace/atg"))
EARLIER = pathlib.Path(os.environ.get("ATG_EARLIER", "/workspace/rts"))
DEVMAP = os.environ.get("ATG_DEVMAP", "/workspace/DevCouncil/rust/target/release/devmap")
DCVERIFY = os.environ.get("ATG_DCVERIFY", "/workspace/DevCouncil/rust/target/release/dcverify")
DCTESTSELECT = os.environ.get("ATG_DCTESTSELECT", str(EARLIER / "dctestselect"))
os.environ["RTS_WORK"] = str(WORK)
sys.path.insert(0, str(ORACLE))
import arms      # noqa: E402
import mutate    # noqa: E402
import oracle    # noqa: E402

HARMLESS = {"held_out": 20, "tuning": 5}
TUNING_SAMPLE = 10
LIMIT_S = 300
CARGO = ("cargo", "test")

_corpus, _sh = oracle.corpus, oracle.sh
CORPUS_PATH = HERE / "corpus.json"


def set_corpus(path):
    global CORPUS_PATH
    CORPUS_PATH = pathlib.Path(path).resolve()


def corpus():
    return {**_corpus(), **{r["name"]: r for r in json.loads(CORPUS_PATH.read_text())["repositories"]}}


def sh(argv, cwd, *a, **k):
    """`cargo test --lib` is an error in a package that has no library."""
    if argv[:2] == ["cargo", "test"] and "--lib" in argv and not (pathlib.Path(cwd) / "src/lib.rs").exists() and not list(pathlib.Path(cwd).glob("*/*/src/lib.rs")):
        argv = [x for x in argv if x != "--lib"]
    return _sh(argv, cwd, *a, **k)


class Hangs(Exception):
    pass


def finish_go(root, repo, first, clean_tests, limit=180):
    """The earlier study's, except that a change whose files keep hanging is a
    timeout instead of two minutes for each of them."""
    start, run_go = time.time(), oracle.run_go

    def bounded(*a, **k):
        if time.time() - start > limit:
            raise Hangs
        return run_go(*a, **k)
    oracle.run_go = bounded
    try:
        _finish_go(root, repo, first, clean_tests)
    except Hangs:
        first.status = "timeout"
    finally:
        oracle.run_go = run_go


def run_rust(root, repo, only):
    """Support both legacy target/*/deps/<bin> and Cargo's target/*/build/.../out/<bin> paths."""
    kinds = ["--workspace", "--lib", "--bins", "--tests"]
    rc, out, late = sh(["cargo", "test", *kinds, "--no-run", "--message-format=json"], root, timeout=240)
    if late:
        return oracle.Result("timeout")
    if rc:
        r = oracle.Result("build_error" if '"level":"error"' in out else "crash")
        r.note = out[-300:]
        return r
    source = {}
    for line in out.splitlines():
        if line.startswith("{"):
            m = json.loads(line)
            if m.get("executable") and m.get("profile", {}).get("test"):
                source[os.path.basename(m["executable"])] = os.path.relpath(m["target"]["src_path"], root)
    rc, out, late = sh(["cargo", "test", *kinds, "--no-fail-fast"], root, memory=1)
    if late:
        return oracle.Result("timeout")
    r, target = oracle.Result("ok"), None
    for line in out.splitlines():
        m = re.match(r"\s+Running (?:unittests )?\S+ \(\S*/(?:deps|out)/([^)]+)\)", line)
        if m:
            target = source.get(m.group(1))
            continue
        m = re.match(r"test (\S+)(?: - should panic)? \.\.\. (ok|FAILED)", line)
        if m and target:
            r.add(oracle.rust_file(root, target, m.group(1)), m.group(1), m.group(2) == "ok")
    if not r.files:
        r.status, r.note = "crash", out[-400:]
    return r


_finish_go = oracle.finish_go
oracle.corpus, oracle.sh, oracle.finish_go = corpus, sh, finish_go
oracle.run_rust = run_rust
oracle.RUN["rust"] = run_rust


def split_of(repo):
    return "held_out" if repo["name"] in {r["name"] for r in json.loads(CORPUS_PATH.read_text())["repositories"]} else "tuning"


def git(root, *args, **k):
    return subprocess.run(["git", "-c", "user.name=replay", "-c", "user.email=replay@localhost", "-c", "commit.gpgsign=false", *args],
                          cwd=root, check=True, capture_output=True, text=True, **k).stdout


def setup():
    for d in ("repos", "data", "copies", "logs"):
        (WORK / d).mkdir(parents=True, exist_ok=True)
    for name, repo in corpus().items():
        for sub in (f"repos/{name}", f"venv-{name}"):
            if (EARLIER / sub).exists() and not (WORK / sub).exists():
                if sub.startswith("repos"):
                    subprocess.run(["cp", "-a", str(EARLIER / sub), str(WORK / sub)], check=True)
                else:
                    (WORK / sub).symlink_to(EARLIER / sub)
        if split_of(repo) == "tuning" and (EARLIER / "data" / name).exists() and not (WORK / "data" / name).exists():
            (WORK / "data" / name).mkdir()
            for f in (EARLIER / "data" / name).iterdir():
                if f.name in ("clean.json", "faults.json") or f.name.startswith("truth-"):
                    shutil.copy2(f, WORK / "data" / name / f.name)


# ---- harmless changes ------------------------------------------------------------

UNUSED = {
    "rust": "\n#[allow(dead_code)]\nfn atg_unused_{n}() -> usize {{\n    {n}\n}}\n",
    "go": "\nfunc atgUnused{n}() int {{\n\treturn {n}\n}}\n",
    "python": "\n\ndef _atg_unused_{n}():\n    return {n}\n",
    "typescript": "\nfunction atgUnused{n}(): number {{\n  return {n}\n}}\n",
}


def harmless(repo, root):
    lang, count = repo["language"], HARMLESS[split_of(repo)]
    if lang not in UNUSED:
        return []
    files = oracle.source_files(repo, root)
    rng = random.Random(f"{oracle.SEED}:{repo['name']}:harmless")
    where = []
    for f in sorted(files):
        masked = mutate.mask(files[f], lang)
        tests = mutate.rust_test_spans(masked) if lang == "rust" else []
        starts = [0]
        for line in masked.split("\n"):
            starts.append(starts[-1] + len(line) + 1)
        for _, line, _ in arms.definitions(files[f], masked, lang):
            if not any(a <= starts[line - 1] < b for a, b in tests):
                where.append((f, line))
    where = sorted(set(where))
    rng.shuffle(where)
    out = []
    mark = "#" if lang == "python" else "//"
    for f, line in where[:count - count // 2]:
        lines = files[f].split("\n")
        indent = re.match(r"\s*", lines[line - 1]).group()
        lines.insert(line - 1, f"{indent}{mark} atg: a comment that changes nothing")
        out.append({"how": "comment", "path": f, "line": line, "text": "\n".join(lines)})
    pool = sorted(f for f in files if files[f].strip())
    for n, f in enumerate(rng.sample(pool, min(count // 2, len(pool)))):
        out.append({"how": "unused", "path": f, "line": files[f].count("\n") + 1, "text": files[f].rstrip("\n") + "\n" + UNUSED[lang].format(n=n)})
    return [{"id": f"harmless{i}", "kind": "harmless", "how": o["how"], "locations": [[o["path"], o["line"], o["line"]]],
             "paths": [o["path"]], "texts": {o["path"]: o["text"]}} for i, o in enumerate(out)]


def prepare(repo):
    data = WORK / "data" / repo["name"]
    if split_of(repo) == "held_out" and not (data / "faults.json").exists():
        oracle.prepare(repo)
    rows = harmless(repo, oracle.workcopy(repo, "0"))
    (data / "harmless.json").write_text(json.dumps(rows, indent=1))
    print(repo["name"], len(rows), "harmless changes")


def harmless_truth(repo):
    data, root = WORK / "data" / repo["name"], oracle.workcopy(repo, "0")
    clean = json.loads((data / "clean.json").read_text())
    ever, files = set(clean["ever_failing"]), set(clean["runs"][0]["files"])
    path = data / "harmless-truth.jsonl"
    done = {json.loads(l)["id"] for l in path.read_text().splitlines()} if path.exists() else set()
    for c in json.loads((data / "harmless.json").read_text()):
        if c["id"] in done:
            continue
        for p, text in c["texts"].items():
            (root / p).write_text(text)
        try:
            runs = [oracle.RUN[repo["language"]](root, repo, None)]
            if runs[0].status != "ok" or runs[0].failed - ever:
                runs.append(oracle.RUN[repo["language"]](root, repo, None))
        finally:
            git(root, "checkout", "-q", "--", ".")
        r = runs[-1]
        bad = sorted(r.failed - ever)
        row = {"id": c["id"], "how": c["how"], "status": r.status, "harmless": r.status == "ok" and not bad and not files - set(r.files),
               "failed": bad[:5], "note": r.note[-200:], "reruns": len(runs) - 1}
        with path.open("a") as h:
            h.write(json.dumps(row) + "\n")
        print(repo["name"], c["id"], c["how"], row["harmless"], row["status"], flush=True)


# ---- commands ---------------------------------------------------------------------

def run_env(repo, root):
    e = dict(os.environ, GOPROXY="off", CARGO_NET_OFFLINE="true", CARGO_BUILD_JOBS="2", CARGO_TERM_COLOR="never", GOMAXPROCS="2",
             CI="1", USER="root", XDG_RUNTIME_DIR="/tmp", PYTHONDONTWRITEBYTECODE="1", GOTOOLCHAIN="local")
    for k in ("ATG_JOB", "ATG_ANSWER"):
        e.pop(k, None)
    if repo["language"] == "python":
        venv = (WORK / f"venv-{repo['name']}").resolve()
        e["PATH"] = f"{venv}/bin:{e['PATH']}"
        e["PYTHONPATH"] = f"{root}/src"
    return e


def execute(argv, cwd, env):
    t = time.time()
    p = subprocess.Popen(argv, cwd=cwd, env=env, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, errors="replace",
                         start_new_session=True, preexec_fn=lambda: resource.setrlimit(resource.RLIMIT_DATA, (6 << 30, 6 << 30)))
    late = False
    try:
        out, _ = p.communicate(timeout=LIMIT_S)
    except subprocess.TimeoutExpired:
        os.killpg(p.pid, signal.SIGKILL)
        out, _ = p.communicate()
        late = True
    return {"exit": p.returncode, "timed_out": late, "ms": int((time.time() - t) * 1000), "tail": out[-600:]}


def same_tests(argv):
    """Commands that differ only in how they report run the same tests."""
    keep = [a for a in argv if a not in ("--no-fail-fast", "-json")]
    if tuple(keep[:2]) == CARGO and "-p" in keep:
        names = sorted(keep[i + 1] for i, a in enumerate(keep) if a == "-p")
        rest = [a for i, a in enumerate(keep) if a != "-p" and (i == 0 or keep[i - 1] != "-p")]
        keep = rest + [x for n in names for x in ("-p", n)]
    elif keep[:2] == ["go", "test"]:
        keep = keep[:2] + sorted(keep[2:])
    return tuple(keep)


class Commands:
    """Each distinct command runs once per change."""

    def __init__(self, env, enabled, repeat):
        self.env, self.enabled, self.repeat, self.done = env, enabled, repeat, {}

    def run(self, argv, cwd):
        key = (str(cwd), same_tests(argv))
        if key not in self.done:
            self.done[key] = dict(execute(argv, cwd, self.env), argv=argv, cwd=str(cwd))
            if self.repeat and self.done[key]["exit"]:
                self.done[key]["again"] = execute(argv, cwd, self.env)["exit"]
        return self.done[key]


# ---- gates ------------------------------------------------------------------------

def expected(repo):
    """The ids that need a verdict before anything is judged."""
    return {c["id"] for c in changes(repo) if c["execute"]}


def index(root, env=None):
    subprocess.run([DEVMAP, "--root", str(root), "--no-daemon", "--progress", "never", "build"], check=True, capture_output=True, cwd=root,
                   env=dict(os.environ, **(env or {})))


def blast(root, base, changed, env=None):
    p = subprocess.run([DEVMAP, "--root", str(root), "--no-daemon", "--json", "blast", "--since", base, "--depth", "3"], cwd=root,
                       capture_output=True, text=True, env=dict(os.environ, **(env or {})))
    if p.returncode:
        raise SystemExit(f"blast: {p.returncode} {p.stdout[-300:]} {p.stderr[-600:]}")
    v = json.loads(p.stdout)
    if sorted(f["path"] for f in v["changed_files"]) != sorted(changed):
        raise SystemExit(f"blast did not read the change to {sorted(changed)}: {json.dumps(v['unavailable'])[:600]}")
    return v


FLAG = "MANVI_EXP_AFFECTED_TESTS_GATE"


def manvi(job, scratch, env):
    (scratch / "job.json").write_text(json.dumps(job))
    (scratch / "answer.json").unlink(missing_ok=True)
    p = subprocess.run([str(WORK / ("serve-prototype.test" if env.get(FLAG) == "1" else "serve.test")), "-test.run", "^TestAffectedTestsGateReplay$", "-test.timeout", "30m"], cwd=scratch,
                       env=dict(env, ATG_JOB=str(scratch / "job.json"), ATG_ANSWER=str(scratch / "answer.json")), capture_output=True, text=True)
    if p.returncode or not (scratch / "answer.json").exists():
        raise SystemExit(f"manvi {job['mode']}: {p.returncode}\n{p.stdout[-2000:]}\n{p.stderr[-2000:]}")
    return json.loads((scratch / "answer.json").read_text())


def tests_verdict(checks):
    status = [c["status"] for c in checks if c["kind"] == "affected_tests"]
    return "fail" if "failed" in status else "pass" if status and set(status) == {"passed"} else "undecided"


def fix_verdict(verified, error, summary):
    """A check that could not decide is not a red. Manvi says so in the error or
    in the summary, depending on the check."""
    if verified:
        return "pass"
    if re.match(r"affected test check \S+ failed: |devmap preview .* detected \d+ broken call", error):
        return "fail"      # whatever another check says it could not decide
    said = f"{error} {summary}"
    return "undecided" if any(w in said for w in ("not_run", "disabled", "degraded", "incomplete", "unavailable", "unverified")) else "fail"


def run_key(r):
    return json.dumps([r["arm"], r["rel"], r["argv"]])


class Sandbox:
    """Manvi's own runner. The checkout is the reviewed one; the auto-fix is
    verified where Manvi puts it, in a fresh git worktree under /tmp."""

    def __init__(self, repo, root, scratch, env, warm=True):
        self.repo, self.root, self.scratch, self.on_clean = repo, root, scratch, {}
        self.env = dict(env)
        if warm and repo["language"] == "go":      # a cache that knows the pinned tree and never the change
            self.env["GOCACHE"] = str(WORK / "copies" / f"{repo['name']}-gocache")
            execute(["go", "test", "-count=1", "./..."], root, self.env)
            for mod in subprocess.run(["git", "ls-files", "**/go.mod"], cwd=root, capture_output=True, text=True).stdout.split():
                execute(["go", "test", "-count=1", "./..."], root / os.path.dirname(mod), self.env)

    def once(self, job, texts, extra):
        parent = pathlib.Path(tempfile.mkdtemp(prefix="manvi-autofix-wt-", dir="/tmp"))
        wt = parent / "wt"
        git(self.root, "worktree", "add", "-q", "--detach", str(wt), self.repo["commit"])
        try:
            for p, text in (texts or {}).items():
                (wt / p).write_text(text)
            for d in (self.root, wt):
                age(self.repo, d, texts or {})
            env = {k: v for k, v in {**self.env, **extra}.items() if v is not None}
            ans = manvi(dict(job, mode="sandboxed", fix_dir=str(wt)), self.scratch, env)
        finally:
            git(self.root, "worktree", "remove", "--force", str(wt))
            shutil.rmtree(parent, ignore_errors=True)
        def place(d):
            base = str(wt) if d.startswith(str(wt)) else str(self.root)
            return {"arm": "fix" if base == str(wt) else "tests", "rel": os.path.relpath(d, base)}
        return {"tests": tests_verdict(ans["checks"] or []), "fix": fix_verdict(ans["fix_verified"], ans["fix_error"], ans["fix_summary"]), "fix_error": ans["fix_error"],
                "fix_summary": ans["fix_summary"],
                "backend": ans.get("backend"), "ms": sum(c["ms"] for c in ans["commands"] or [] if c["dir"].startswith(job["dir"])),
                "runs": [{**place(c["dir"]), "argv": c["argv"], "exit": c["exit"], "ms": c["ms"], "output": c.get("output", "")[-300:]} for c in ans["commands"] or []]}

    def run(self, job, texts, commands, repeat, extra):
        out = self.once(job, texts, extra)
        if repeat and "fail" in (out["tests"], out["fix"]):
            again = self.once(job, texts, extra)
            out["again"] = {"tests": again["tests"], "fix": again["fix"]}
        key = json.dumps([commands, sorted(extra.items())])
        if commands and key not in self.on_clean:      # the same commands with nothing changed
            now = {p: (self.root / p).read_text() for p in texts}
            git(self.root, "checkout", "-q", "--", ".")
            try:
                got = self.once(dict(job, clean=True), None, extra)
            finally:
                for p, text in now.items():
                    (self.root / p).write_text(text)
            self.on_clean[key] = {"tests": got["tests"], "fix": got["fix"], "red": sorted(run_key(r) for r in got["runs"] if r["exit"] > 0)}
        out["on_clean"] = self.on_clean.get(key)
        return out


def age(repo, root, texts):
    """Go treats a file younger than two seconds differently, and a reviewed
    checkout is older. Cargo compares times, so Rust files keep theirs."""
    if repo["language"] == "go":
        for p in texts:
            os.utime(root / p, (time.time() - 3600,) * 2)


def manvi_gate(job, cmds, scratch, env, sandbox=None, texts=None, repeat=False, extra=None):
    """Manvi's verdicts, open and sandboxed, for one blast answer."""
    extra = extra or {}
    env = dict(env, **extra)
    plan = manvi(dict(job, mode="plan"), scratch, env)
    plan["commands"], plan["paths"], plan["checks"] = plan["commands"] or [], plan["paths"] or [], plan["checks"] or []
    out = {"paths": plan["paths"], "complete": plan["blast_complete"], "commands": [c["argv"] for c in plan["commands"]],
           "dirs": [os.path.relpath(c["dir"], job["dir"]) for c in plan["commands"]], "dcverify": plan["dcverify"], "dcverify_why": plan["dcverify_why"],
           "default": fix_verdict(plan["default_verified"], plan["default_error"], ""), "default_error": plan["default_error"],
           "serve": fix_verdict(plan["serve_verified"], plan["serve_error"], ""), "planned_checks": [(c["name"], c["status"]) for c in plan["checks"]]}
    if not cmds.enabled:
        return out
    if sandbox:      # first, while no open run has compiled the change
        out["sandboxed"] = sandbox.run(job, texts, out["commands"], repeat, extra)
    got = {}
    for c in plan["commands"]:
        r = cmds.run(c["argv"], c["dir"])
        got["\0".join([c["dir"], *c["argv"]])] = {k: r[k] for k in ("exit", "timed_out", "ms")}
    ans = manvi(dict(job, mode="open", results=got), scratch, env)
    out["open"] = {"tests": tests_verdict(ans["checks"] or []), "fix": fix_verdict(ans["fix_verified"], ans["fix_error"], ans["fix_summary"]), "fix_error": ans["fix_error"],
                   "ms": sum(r["ms"] for r in got.values())}
    return out


LAYOUT = {"rust": "rust", "go": "backend/go_orchestrator"}


def wrapper(repo, root):
    """The repository in DevCouncil's layout, with a stub for the other language."""
    dst = WORK / "copies" / f"{repo['name']}-wrap"
    if dst.exists():
        return dst
    home = dst / LAYOUT[repo["language"]]
    home.mkdir(parents=True)
    tree = subprocess.run(["git", "archive", "--format=tar", "HEAD"], cwd=root, check=True, capture_output=True).stdout
    subprocess.run(["tar", "-x", "-C", str(home)], input=tree, check=True)
    engine = dst / "rust/gusset-engine"
    engine.mkdir(parents=True)
    (engine / "Cargo.toml").write_text('[dependencies]\nstub = { path = "../atg-stub" }\n')
    if repo["language"] == "rust":
        other = dst / LAYOUT["go"]
        other.mkdir(parents=True)
        (other / "go.mod").write_text("module stub\n\ngo 1.27\n")
        (other / "stub.go").write_text("package stub\n")
    else:
        stub = dst / "rust/atg-stub"
        (stub / "src").mkdir(parents=True)
        (stub / "src/lib.rs").write_text("")
        (stub / "Cargo.toml").write_text('[package]\nname = "atg-stub"\nversion = "0.0.0"\nedition = "2021"\n')
        (dst / "rust/Cargo.toml").write_text('[workspace]\nmembers = ["atg-stub"]\nresolver = "2"\n')
        subprocess.run(["cargo", "generate-lockfile", "--offline"], cwd=dst / "rust", check=True, capture_output=True)
    (dst / ".gitignore").write_text(".devcouncil/\n.devmap/\ntarget/\n")
    git(dst, "init", "-q")
    git(dst, "add", "-A", "-f", LAYOUT["rust"], LAYOUT["go"], ".gitignore")
    git(dst, "commit", "-q", "-m", "pin")
    git(dst, "tag", "atg-pin")
    return dst


def dctestselect(repo, wrap, root, cmds, scratch):
    """plan, then scope; the selection if scope accepts it, else the full suite."""
    home = LAYOUT[repo["language"]]
    plan = scratch / "plan.json"
    p = subprocess.run([DCTESTSELECT, "plan", "--repo", str(wrap), "--devmap", DEVMAP, "--base", git(wrap, "rev-parse", "atg-pin").strip(),
                        "--event", "pull_request", "--exclude", "atg-none", "--out", str(plan)], capture_output=True, text=True, env=cmds.env)
    if p.returncode:
        raise SystemExit(f"dctestselect plan: {p.returncode} {p.stdout[-500:]} {p.stderr[-800:]}")
    s = subprocess.run([DCTESTSELECT, "scope", "--plan", str(plan)], capture_output=True, text=True, env=cmds.env)
    if s.returncode not in (0, 1):
        raise SystemExit(f"dctestselect scope: {s.returncode} {s.stderr[-500:]}")
    v = json.loads(plan.read_text())
    chosen = v["selected"] if s.returncode == 0 else v["full"]
    chosen = [c for c in chosen if c["dir"] == home]
    argvs = [[a for i, a in enumerate(c["argv"]) if a not in ("--exclude", "atg-none")] for c in chosen]
    out = {"full": s.returncode == 1, "why": s.stdout.strip()[-300:], "commands": argvs, "widened": [w["reason"][:200] for w in v["widened"]]}
    if cmds.enabled:
        res = [cmds.run(a, root) for a in argvs]
        out["verdict"] = verdict(res)
        out["ms"] = sum(r["ms"] for r in res)
    return out


def verdict(results):
    if any(r["exit"] != 0 and not r["timed_out"] for r in results):
        return "fail"
    return "undecided" if not results or any(r["timed_out"] for r in results) else "pass"


class Package:
    """The changed package and everything that depends on it, without DevMap."""

    def __init__(self, repo, root):
        self.repo, self.lang, self.users, self.dirs = repo, repo["language"], collections.defaultdict(set), {}
        if self.lang == "rust":
            meta = json.loads(subprocess.run(["cargo", "metadata", "--no-deps", "--offline", "--format-version", "1"], cwd=root,
                                             capture_output=True, text=True, check=True).stdout)
            self.dirs = {p["name"]: os.path.relpath(os.path.dirname(p["manifest_path"]), root) for p in meta["packages"]}
            for p in meta["packages"]:
                for d in p["dependencies"]:
                    if d["name"] in self.dirs and d.get("path"):
                        self.users[d["name"]].add(p["name"])
        elif self.lang == "go":
            raw = subprocess.run(["go", "list", "-f", '{{.ImportPath}}\t{{.Dir}}\t{{join .Imports ","}},{{join .TestImports ","}},{{join .XTestImports ","}}', "./..."],
                                 cwd=root, capture_output=True, text=True, check=True, env=dict(os.environ, GOFLAGS="-mod=mod", GOPROXY="off")).stdout
            rows = [l.split("\t") for l in raw.splitlines()]
            self.dirs = {r[0]: os.path.relpath(r[1], root) for r in rows}
            for r in rows:
                for i in r[2].split(","):
                    if i in self.dirs:
                        self.users[i].add(r[0])

    def owner(self, path):
        if self.lang == "go":
            return next(n for n, d in self.dirs.items() if d == (os.path.dirname(path) or "."))
        return max((n for n, d in self.dirs.items() if d == "." or path.startswith(d + "/")), key=lambda n: 0 if self.dirs[n] == "." else len(self.dirs[n]))

    def argv(self, paths):
        if self.lang == "python":
            return ["pytest", "-p", "no:cacheprovider"]
        if self.lang == "typescript":
            return ["npx", "--no-install", "vitest", *self.repo["runner"][2:]]
        todo = [self.owner(p) for p in paths]
        seen = set(todo)
        while todo:
            for u in self.users[todo.pop()] - seen:
                seen.add(u)
                todo.append(u)
        if self.lang == "go":
            return ["go", "test", "-count=1", *sorted(seen)]
        return ["cargo", "test", "--locked", *[x for n in sorted(seen) for x in ("-p", n)]]


def changes(repo):
    """Every change the study counts, with its kind and what is known about it."""
    data = WORK / "data" / repo["name"]
    truth = {}
    for p in sorted(data.glob("truth-*.jsonl")):
        truth.update({r["id"]: r for r in map(json.loads, p.read_text().splitlines())})
    out = []
    for f in json.loads((data / "faults.json").read_text()):
        t = truth.get(f["id"])
        if f["kind"] != "placebo" and t and t["status"] == "ok" and t["failing_files"]:
            out.append(dict(f, broken=True))
    ok = data / "harmless-truth.jsonl"
    good = {r["id"] for r in map(json.loads, ok.read_text().splitlines()) if r["harmless"]} if ok.exists() else set()
    out += [dict(f, broken=False) for f in json.loads((data / "harmless.json").read_text()) if f["id"] in good]
    first = sorted((f["id"] for f in out if f["broken"]), key=lambda i: hashlib.sha256(i.encode()).hexdigest())[:TUNING_SAMPLE]
    for f in out:
        f["execute"] = repo["language"] != "java" and (split_of(repo) == "held_out" or repo["language"] == "rust" or not f["broken"] or f["id"] in first)
    return out


def edit(change, root):
    if "texts" in change:
        return dict(change["texts"])
    return {change["path"]: mutate.apply((root / change["path"]).read_text(), change)}


def ordinary(root):
    """Make a partial clone an ordinary one. DevMap refuses to read a change in a
    partial clone with an older git. Everything the pinned commit needs is here;
    only older file contents are not, and nothing reads those."""
    if subprocess.run(["git", "config", "remote.origin.promisor"], cwd=root, capture_output=True).returncode:
        return
    lacking = subprocess.run(["git", "rev-list", "--objects", "--missing=print", "--no-walk", "HEAD"], cwd=root, capture_output=True, text=True, check=True,
                             env=dict(os.environ, GIT_NO_LAZY_FETCH="1")).stdout
    if any(line.startswith("?") for line in lacking.splitlines()):
        raise SystemExit(f"{root}: the pinned commit is not complete")
    git(root, "config", "--unset", "remote.origin.promisor")
    git(root, "config", "--unset", "remote.origin.partialclonefilter")


def checkout(repo, tag):
    """A working copy with an index of its own: DevMap refuses a copied one."""
    new = not (WORK / "copies" / f"{repo['name']}-{tag}").exists()
    root = oracle.workcopy(repo, tag)
    if new:
        shutil.rmtree(root / ".devmap", ignore_errors=True)
    ordinary(root)
    ordinary(WORK / "repos" / repo["name"])
    return root


def gates(repo, limit=None, only=None):
    name, data = repo["name"], WORK / "data" / repo["name"]
    root = checkout(repo, "gate")
    pin = repo["commit"]
    base = WORK / "repos" / name
    index(base)
    git(root, "reset", "-q", "--hard", pin)
    index(root)
    env, scratch = run_env(repo, root), WORK / "copies" / f"{name}-scratch"
    scratch.mkdir(exist_ok=True)
    wrap = wrapper(repo, root) if repo["language"] in LAYOUT else None
    package = Package(repo, root) if repo["language"] != "java" else None
    out = data / "gates.jsonl"
    done = {json.loads(l)["id"] for l in out.read_text().splitlines()} if out.exists() else set()
    todo = [c for c in changes(repo) if c["id"] not in done and (only is None or c["id"] in only)][:limit]
    if package and any(c["execute"] for c in todo):      # warm the build, so the first change is not charged for it
        execute(package.argv([p for c in todo for p in edit(c, root)]), root, env)
        git(root, "reset", "-q", "--hard", pin)
    sandbox = Sandbox(repo, root, scratch, env) if any(c["execute"] for c in todo) else None
    for c in todo:
        t = time.time()
        texts = edit(c, root)
        cmds = Commands(env, c["execute"], not c["broken"])
        row = {"id": c["id"], "repo": name, "kind": c["kind"], "how": c.get("how"), "broken": c["broken"], "executed": c["execute"], "paths": sorted(texts)}
        try:
            for p, text in texts.items():
                (root / p).write_text(text)
            git(root, "commit", "-q", "--no-verify", "-am", "change")
            index(root)
            job = {"dir": str(root), "base_dir": str(base), "changed": sorted(texts), "verifier": DCVERIFY, "devmap": DEVMAP}
            narrow, wide = blast(root, pin, texts), blast(root, pin, texts, {"DEVMAP_EXP_TEST_SELECTION": "1"})
            git(root, "reset", "-q", "--mixed", pin)      # an auto-fix is an uncommitted edit when it is verified
            row["manvi"] = manvi_gate(dict(job, blast=narrow), cmds, scratch, env, sandbox, texts, not c["broken"])
            row["manvi_flagged"] = manvi_gate(dict(job, blast=wide), cmds, scratch, env)
            if wrap:
                for p, text in texts.items():
                    (wrap / LAYOUT[repo["language"]] / p).write_text(text)
                git(wrap, "commit", "-q", "--no-verify", "-am", "change")
                index(wrap)
                row["dctestselect"] = dctestselect(repo, wrap, root, cmds, scratch)
            if package:
                argv = package.argv(sorted(texts))
                row["package"] = {"commands": [argv]}
                if cmds.enabled:
                    r = cmds.run(argv, root)
                    row["package"].update(verdict=verdict([r]), ms=r["ms"])
            row["runs"] = [{k: v for k, v in r.items() if k != "tail" or r["exit"]} for r in cmds.done.values()]
        finally:
            git(root, "reset", "-q", "--hard", pin)
            if wrap:
                git(wrap, "reset", "-q", "--hard", "atg-pin")
        row["wall_s"] = round(time.time() - t, 1)
        with out.open("a") as h:
            h.write(json.dumps(row) + "\n")
        print(name, c["id"], c["kind"], "open", row["manvi"].get("open", {}).get("tests"), "sandboxed", row["manvi"].get("sandboxed", {}).get("tests"),
              "dct", row.get("dctestselect", {}).get("verdict"), "package", row.get("package", {}).get("verdict"), f"{row['wall_s']}s", flush=True)


def prototype(repo, limit=None, only=None):
    """The same changes through the prototype, in Manvi's sandbox only."""
    name, pin = repo["name"], repo["commit"]
    root, scratch = checkout(repo, "prototype"), WORK / "copies" / f"{repo['name']}-prototype-scratch"
    git(root, "reset", "-q", "--hard", pin)
    index(root)
    index(WORK / "repos" / name)
    scratch.mkdir(exist_ok=True)
    env, extra = run_env(repo, root), {FLAG: "1"}
    out = WORK / "data" / name / "prototype.jsonl"
    done = {json.loads(l)["id"] for l in out.read_text().splitlines()} if out.exists() else set()
    todo = [c for c in changes(repo) if c["execute"] and c["id"] not in done and (only is None or c["id"] in only)][:limit]
    sandbox = Sandbox(repo, root, scratch, env, warm=False)      # the prototype brings its own cache
    for c in todo:
        t, texts = time.time(), edit(c, root)
        try:
            for p, text in texts.items():
                (root / p).write_text(text)
            git(root, "commit", "-q", "--no-verify", "-am", "change")
            index(root)
            job = {"dir": str(root), "base_dir": str(WORK / "repos" / name), "changed": sorted(texts), "verifier": DCVERIFY, "devmap": DEVMAP,
                   "blast": blast(root, pin, texts)}
            git(root, "reset", "-q", "--mixed", pin)
            plan = manvi(dict(job, mode="plan"), scratch, dict(env, **extra))
            row = {"id": c["id"], "repo": name, "kind": c["kind"], "broken": c["broken"], "paths": sorted(texts)}
            for arm in ("tests", "fix"):
                asked = plan[arm + "_commands"] or []
                row[arm] = {"commands": [x["argv"] for x in asked], "dirs": [os.path.relpath(x["dir"], root) for x in asked]}
            row["sandboxed"] = sandbox.run(job, texts, [row["tests"], row["fix"]], not c["broken"], extra)
        finally:
            git(root, "reset", "-q", "--hard", pin)
        row["wall_s"] = round(time.time() - t, 1)
        with out.open("a") as h:
            h.write(json.dumps(row) + "\n")
        print(name, c["id"], c["kind"], "prototype", row["sandboxed"]["tests"], row["sandboxed"]["fix"], f"{row['wall_s']}s", flush=True)


def clean(repo):
    """Run on the unchanged tree every command that failed on a change: one that
    fails there too was not caught by its tests."""
    data, root = WORK / "data" / repo["name"], oracle.workcopy(repo, "gate")
    path = data / "clean-commands.jsonl"
    seen = {json.loads(l)["key"] for l in path.read_text().splitlines()} if path.exists() else set()
    env = run_env(repo, root)
    for line in (data / "gates.jsonl").read_text().splitlines():
        for r in json.loads(line)["runs"]:
            key = command_key(r, root)
            if r["exit"] == 0 or key in seen:
                continue
            seen.add(key)
            got = execute(r["argv"], r["cwd"], env)
            with path.open("a") as h:
                h.write(json.dumps({"key": key, "exit": got["exit"], "ms": got["ms"], "tail": got["tail"] if got["exit"] else ""}) + "\n")
    print(repo["name"], len(seen), "commands checked on the clean tree")


def command_key(run, root):
    return " ".join([os.path.relpath(run["cwd"], root), *same_tests(run["argv"])])


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("cmd", choices=["setup", "prepare", "truth", "harmless", "gates", "clean", "prototype"])
    ap.add_argument("--corpus", default=str(HERE / "corpus.json"))
    ap.add_argument("--repo")
    ap.add_argument("--shard", default="0/1")
    ap.add_argument("--limit", type=int)
    ap.add_argument("--only")
    a = ap.parse_args()
    set_corpus(a.corpus)
    if a.cmd == "setup":
        return setup()
    repo = corpus()[a.repo]
    if a.cmd == "prepare":
        prepare(repo)
    elif a.cmd == "truth":
        if split_of(repo) == "tuning":
            sys.exit("the tuning truth is the earlier study's")
        i, n = a.shard.split("/")
        oracle.run(repo, int(i), int(n))
    elif a.cmd == "harmless":
        harmless_truth(repo)
    elif a.cmd == "clean":
        clean(repo)
    else:
        (prototype if a.cmd == "prototype" else gates)(repo, a.limit, set(a.only.split(",")) if a.only else None)


if __name__ == "__main__":
    main()
