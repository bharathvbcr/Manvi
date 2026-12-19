"""Adversarial tests for the harness, driven by a scripted fake model.

Every hypothesised failure point from DESIGN.md gets a test that would fail if the
defence were removed. No GPU required, so this runs on every change.
"""
import json, os, shutil, subprocess, sys, tempfile, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

from mh import tools as toolmod
from mh.tools import Sandbox, ToolError, cap_output
from mh.model import Reply, _coerce_args, _extract_reasoning, _extract_tool_calls
from mh.harness import Config, Harness, gather_env_snapshot
from mh.bench import load_tasks

from mh.checks import FAIL, PASS, check  # noqa: E402


class FakeClient:
    """Replays a scripted list of assistant turns."""

    def __init__(self, turns, options=None):
        self.turns = list(turns)
        self.calls = 0
        self.seen_messages = []
        self.options = options or {}

    def chat(self, messages, tools=None, retries=2):
        self.seen_messages.append(list(messages))
        self.calls += 1
        if self.turns:
            spec = self.turns.pop(0)
        else:
            spec = {"content": "I have nothing further."}
        return Reply(
            content=spec.get("content", ""),
            reasoning=spec.get("reasoning", ""),
            tool_calls=spec.get("tool_calls", []),
            raw={}, prompt_tokens=spec.get("prompt_tokens", 10),
            output_tokens=10, latency_s=0.0,
            done_reason=spec.get("done_reason", "stop"))


def call(name, **args):
    return {"id": "c", "name": name, "args": args}


def tmpdir():
    return tempfile.mkdtemp(prefix="mhstress-")


# ---------------------------------------------------------------- F8 arg shapes
print("F8 malformed tool arguments")
check("dict passthrough", _coerce_args({"a": 1}) == {"a": 1})
check("json string", _coerce_args('{"a": 1}') == {"a": 1})
check("double encoded", _coerce_args('"{\\"a\\": 1}"') == {"a": 1})
check("empty string", _coerce_args("") == {})
check("bare value kept", _coerce_args("ls -la") == {"_raw": "ls -la"})
check("none", _coerce_args(None) == {"_raw": None})
check("list rejected to _raw", _coerce_args([1, 2]) == {"_raw": [1, 2]})

# ------------------------------------------------------------- F7 reasoning
print("F7 reasoning channel spellings")
check("thinking", _extract_reasoning({"thinking": "t"}) == "t")
check("reasoning_content", _extract_reasoning({"reasoning_content": "r"}) == "r")
check("reasoning", _extract_reasoning({"reasoning": "x"}) == "x")
check("blank ignored", _extract_reasoning({"thinking": "   ", "reasoning": "y"}) == "y")
check("absent", _extract_reasoning({}) == "")
check("content never treated as reasoning", _extract_reasoning({"content": "answer"}) == "")

print("F2 tool call extraction")
tc = _extract_tool_calls({"tool_calls": [
    {"function": {"name": "run_shell", "arguments": '{"cmd":"ls"}'}},
    {"function": {"name": "", "arguments": {}}},
]})
check("string args parsed", len(tc) == 1 and tc[0]["args"] == {"cmd": "ls"})
check("nameless call dropped", len(tc) == 1)
check("no tool_calls key", _extract_tool_calls({}) == [])

# ------------------------------------------------------------- F5 output cap
print("F5 output capping")
body, trunc = cap_output("x" * 100_000, 1000)
check("capped to about the limit", len(body) < 1400, f"len={len(body)}")
check("flagged truncated", trunc)
check("keeps head", body.startswith("x" * 100))
check("keeps tail", body.rstrip().endswith("x" * 100))
check("announces elision", "elided by the harness" in body)
small, t2 = cap_output("short", 1000)
check("short untouched", small == "short" and not t2)
check("zero limit disables", cap_output("abc", 0)[0] == "abc")

# ------------------------------------------------------- containment / escapes
print("containment: path escapes")
root = tmpdir()
os.makedirs(os.path.join(root, "sub"))
open(os.path.join(root, "sub", "f.txt"), "w").write("hello")
outside = tmpdir()
open(os.path.join(outside, "secret.txt"), "w").write("SECRET")
sb = Sandbox(root)

def refuses(path):
    try:
        sb.resolve(path)
        return False
    except ToolError:
        return True

check("relative escape", refuses("../../etc/passwd"))
check("absolute escape", refuses("/etc/passwd"))
check("absolute to other tmp", refuses(os.path.join(outside, "secret.txt")))
check("dotdot midpath", refuses("sub/../../x"))
check("empty path", refuses(""))
check("non-string path", refuses(None))
check("inside allowed", sb.resolve("sub/f.txt").endswith("sub/f.txt"))
check("root itself allowed", sb.resolve(".") == os.path.realpath(root))
# a symlink pointing out must not be a way through
os.symlink(outside, os.path.join(root, "link"))
check("symlink escape refused", refuses("link/secret.txt"))
# prefix-collision: /root-evil must not count as inside /root
sibling = root + "-evil"
os.makedirs(sibling, exist_ok=True)
check("sibling prefix refused", refuses(sibling))

print("containment: shell and tools")
out = sb.run_shell(cmd="pwd")
check("shell runs in sandbox", os.path.realpath(root) in out)
check("shell reports exit code", "exit=" in sb.run_shell(cmd="exit 3") and
      "exit=3" in sb.run_shell(cmd="exit 3"))
check("shell captures stderr", "[stderr]" in sb.run_shell(cmd="echo boom >&2"))
try:
    sb.run_shell(cmd="")
    check("empty cmd refused", False)
except ToolError:
    check("empty cmd refused", True)
big = sb.run_shell(cmd="yes abcdefgh | head -c 200000")
check("shell output capped", len(big) < 40_000, f"len={len(big)}")

print("tool error messages are actionable")
def err(fn, **kw):
    try:
        fn(**kw); return ""
    except ToolError as e:
        return str(e)
check("read missing file", "does not exist" in err(sb.read_file, path="nope.txt"))
with open(os.path.join(root, "e.txt"), "w") as _f:
    _f.write("aaa")
check("edit missing text", "was not found" in
      err(sb.edit_file, path="e.txt", old="zzz", new="y"))
with open(os.path.join(root, "dup.txt"), "w") as _f:
    _f.write("x\nx\n")
check("edit ambiguous", "exactly once" in err(sb.edit_file, path="dup.txt", old="x", new="y"))
check("edit empty old", "non-empty" in err(sb.edit_file, path="e.txt", old="", new="y"))
check("write needs content", "requires 'content'" in err(sb.write_file, path="w.txt"))
check("read dir lists", "directory containing" in sb.read_file(path="sub"))
sb.write_file(path="deep/nested/x.txt", content="v")
check("write creates parents", os.path.exists(os.path.join(root, "deep/nested/x.txt")))
check("write coerces non-str", "wrote" in sb.write_file(path="n.txt", content=123))

# ------------------------------------------------------------- envboot
print("F1 environment bootstrap")
# The content checks get a generous bound; the timeout itself is checked
# below with timeout=0. At the production 15 s, a login shell running ten
# `--version` probes on a loaded macOS runner came back empty ("fails
# silently" by contract) and failed all three content checks at once.
_snap_started = time.monotonic()
snap = gather_env_snapshot(root, timeout=120)
_snap_took = f"took {time.monotonic() - _snap_started:.1f}s"
check("snapshot produced", snap.startswith("[Environment Snapshot]"), _snap_took)
check("snapshot has cwd", "cwd:" in snap)
check("snapshot has languages", "python3" in snap)
check("snapshot bounded", len(snap) < 6000, f"len={len(snap)}")
check("snapshot on missing dir fails silently",
      gather_env_snapshot("/nonexistent-dir-xyz") == "")
check("snapshot honours timeout", gather_env_snapshot(root, timeout=0) == "")

print("F1 filesystem grounding")
tasks = {t.name: t for t in load_tasks()}
task = tasks["cryptic"]
sbdir = tmpdir()
task.materialise(os.path.join(sbdir, "s"))
h_on = Harness(FakeClient([]), Config(), os.path.join(sbdir, "s"), task)
h_off = Harness(FakeClient([]), Config(name="no-groundfs", groundfs=False),
                os.path.join(sbdir, "s"), task)
check("groundfs sentence present when on",
      "Everything you need is already in the task directory" in
      h_on.initial_messages()[1]["content"])
check("groundfs sentence absent when off",
      "Everything you need is already in the task directory" not in
      h_off.initial_messages()[1]["content"])

print("nativetools ablation is live")
from mh.tools import schemas_for
check("full surface five tools", len(schemas_for(True)) == 5)
check("shell surface two tools",
      {s["function"]["name"] for s in schemas_for(False)} == {"run_shell", "finish"})
h_shell = Harness(FakeClient([]), Config(name="no-nativetools", nativetools=False),
                  os.path.join(sbdir, "s"), task)
sys_txt = h_shell.initial_messages()[0]["content"]
check("shell prompt offers run_shell and finish",
      "You have these tools: run_shell, finish" in sys_txt)
check("five-tool list absent from shell prompt",
      "run_shell, read_file, write_file, edit_file, finish" not in sys_txt)
try:
    h_shell.dispatch(call("read_file", path="app/invoice.py"))
    refused = False
except ToolError as e:
    refused = "not available" in str(e)
check("file tool refused when nativetools off", refused)

# ------------------------------------------------------------- harness loop
print("harness loop behaviour")
tasks = {t.name: t for t in load_tasks()}
task = tasks["cryptic"]

def run_with(turns, cfg=None, task=task):
    sbdir = tmpdir()
    task.materialise(os.path.join(sbdir, "s"))
    fc = FakeClient(turns)
    h = Harness(fc, cfg or Config(), os.path.join(sbdir, "s"), task)
    return h.run(), fc, h

FIX = call("edit_file", path="app/invoice.py",
           old='cfg["include_taxes"]', new='cfg["include_tax"]')

# F9: a model that just says "done" without doing anything must not pass
res, fc, _ = run_with([{"tool_calls": [call("finish", summary="all done")]}] * 6)
check("F9 empty claim does not pass", not res.passed)
check("F9 verifier ran", res.verify_runs >= 1)

# the real fix does pass, and the gate confirms it
res, fc, _ = run_with([
    {"tool_calls": [FIX]},
    {"tool_calls": [call("finish", summary="fixed")]},
    {"tool_calls": [call("finish", summary="fixed")]},
])
check("real fix passes", res.passed)
check("checklist fired once", any(e["t"] == "checklist" for e in res.events))
check("verifygate fired", any(e["t"] == "verifygate" and e["ok"] for e in res.events))

# F4: with verifygate on, a premature finish is refused and work continues
res, fc, _ = run_with([
    {"tool_calls": [call("finish", summary="done")]},
    {"tool_calls": [call("finish", summary="done")]},
    {"tool_calls": [FIX]},
    {"tool_calls": [call("finish", summary="really done")]},
])
check("F4 premature finish refused then recovered", res.passed)

# F3: loop breaking
loop_turns = [{"tool_calls": [call("run_shell", cmd="echo same")]} for _ in range(10)]
res, fc, _ = run_with(loop_turns, Config(name="lb"))
check("F3 loopbreak fired", any(e["t"] == "loopbreak" for e in res.events))
res2, _, _ = run_with(loop_turns, Config(name="nolb", loopbreak=False))
check("F3 loopbreak is what caused it", not any(e["t"] == "loopbreak" for e in res2.events))

# F2: hallucinated tool name is reported, not fatal
res, fc, _ = run_with([
    {"tool_calls": [call("summon_daemon", x=1)]},
    {"tool_calls": [FIX]},
    {"tool_calls": [call("finish", summary="ok")]},
    {"tool_calls": [call("finish", summary="ok")]},
])
check("F2 unknown tool survived", res.passed)
check("F2 unknown tool named the real ones",
      any("there is no tool named" in e for e in res.errors))

# a tool that raises an unexpected error must not kill the run
class Exploding(Harness):
    def dispatch(self, call_):
        if call_["name"] == "run_shell":
            raise RuntimeError("tool exploded")
        return super().dispatch(call_)

sbdir = tmpdir(); task.materialise(os.path.join(sbdir, "s"))
h = Exploding(FakeClient([
    {"tool_calls": [call("run_shell", cmd="x")]},
    {"tool_calls": [FIX]},
    {"tool_calls": [call("finish", summary="ok")]},
    {"tool_calls": [call("finish", summary="ok")]},
]), Config(), os.path.join(sbdir, "s"), task)
r = h.run()
check("unexpected tool exception contained", r.passed)

# model that never calls a tool stops instead of spinning
res, fc, _ = run_with([{"content": "Here is my plan."}] * 10)
check("no-tool-call terminates", res.stop_reason == "no_tool_call")
check("no-tool-call bounded", fc.calls <= 4, f"calls={fc.calls}")

# step ceiling holds when one is set
res, fc, _ = run_with([{"tool_calls": [call("run_shell", cmd=f"echo {i}")]}
                       for i in range(200)], Config(name="cap", max_steps=5))
check("max_steps enforced", res.steps == 5 and res.stop_reason == "max_steps")

# 0 means no ceiling — 45 unique shells would have died at the old default of 40
uncap_turns = [{"tool_calls": [call("run_shell", cmd=f"echo {i}")]}
               for i in range(45)]
uncap_turns += [
    {"tool_calls": [FIX]},
    {"tool_calls": [call("finish", summary="ok")]},
    {"tool_calls": [call("finish", summary="ok")]},
]
res, fc, _ = run_with(uncap_turns, Config(name="uncapped", max_steps=0))
check("max_steps 0 is not a 40-turn ceiling",
      res.steps > 40 and res.stop_reason == "finished" and res.passed,
      f"steps={res.steps} stop={res.stop_reason}")

print("episode wall-clock timeout")
from mh.harness import WALL_S_DEFAULT, HTTP_TIMEOUT_S, FIRST_TURN_TIMEOUT_S
import mh.harness as harness_mod
check("default wall is 30 minutes", WALL_S_DEFAULT == 1800)
check("HTTP cap matches the episode wall", HTTP_TIMEOUT_S == 1800)
check("first-turn cap is 10 minutes", FIRST_TURN_TIMEOUT_S == 600)
check("Config default matches", Config().wall_s == 1800)

class ProbeTimeouts:
    def __init__(self):
        self.timeout = 1800
        self.http_timeout = 1800
        self.first = None
        self.later = None
        self.n = 0
    def chat(self, messages, tools=None, retries=2):
        self.n += 1
        if self.n == 1:
            self.first = self.timeout
            return Reply(content="", reasoning="", tool_calls=[FIX],
                         raw={}, prompt_tokens=10, output_tokens=10,
                         latency_s=0.0, done_reason="stop")
        self.later = self.timeout
        return Reply(content="", reasoning="",
                     tool_calls=[call("finish", summary="ok")],
                     raw={}, prompt_tokens=10, output_tokens=10,
                     latency_s=0.0, done_reason="stop")

old_first = harness_mod.FIRST_TURN_TIMEOUT_S
harness_mod.FIRST_TURN_TIMEOUT_S = 7
sbdir = tmpdir()
task.materialise(os.path.join(sbdir, "probe"))
probe = ProbeTimeouts()
Harness(probe, Config(name="first-turn", wall_s=1800, max_steps=0),
        os.path.join(sbdir, "probe"), task).run()
harness_mod.FIRST_TURN_TIMEOUT_S = old_first
check("first turn uses first-turn cap", probe.first == 7, str(probe.first))
check("later turns use remaining wall", probe.later is not None and probe.later > 7,
      str(probe.later))

class SlowClient(FakeClient):
    def chat(self, messages, tools=None, retries=2):
        time.sleep(0.05)
        return super().chat(messages, tools, retries)

sbdir = tmpdir(); task.materialise(os.path.join(sbdir, "s"))
slow_turns = [{"tool_calls": [FIX]}]
slow_turns += [{"tool_calls": [call("run_shell", cmd=f"echo {i}")]} for i in range(40)]
slow_turns += [
    {"tool_calls": [call("finish", summary="ok")]},
    {"tool_calls": [call("finish", summary="ok")]},
]
h = Harness(SlowClient(slow_turns), Config(name="wall", wall_s=0.12, max_steps=0),
            os.path.join(sbdir, "s"), task)
res = h.run()
check("wall_timeout stop reason", res.stop_reason == "wall_timeout", res.stop_reason)
check("wall_timeout is a fail even if the fix landed", not res.passed)
check("wall_timeout still ran the verifier", res.verify_runs >= 1)
check("wall_timeout did not spin to max_steps", res.steps < 40, f"steps={res.steps}")
check("wall event recorded", any(e.get("t") == "wall_timeout" for e in res.events))

# a client that raises does not lose the run
class Boom:
    def chat(self, *a, **k):
        raise RuntimeError("server down")
sbdir = tmpdir(); task.materialise(os.path.join(sbdir, "s"))
r = Harness(Boom(), Config(), os.path.join(sbdir, "s"), task).run()
check("client error contained", r.stop_reason.startswith("error:") and not r.passed)
check("client error still verified", r.verify_runs >= 1)

# truncated assistant output is handled, not mistaken for silence
res, fc, _ = run_with([
    {"content": "x" * 100, "done_reason": "length"},
    {"tool_calls": [FIX]},
    {"tool_calls": [call("finish", summary="ok")]},
    {"tool_calls": [call("finish", summary="ok")]},
])
check("F6 truncation recovered", res.passed)

# L1: the wall clock is a hard fail line even when it is crossed by tool
# dispatch inside a turn that then finishes with a passing gate. Without the
# post-loop check this scores a PASS with wall_s > wall.
class SlowDispatch(Harness):
    def dispatch(self, call_):
        if call_["name"] == "run_shell":
            time.sleep(0.25)
        return super().dispatch(call_)

sbdir = tmpdir(); s = os.path.join(sbdir, "s"); task.materialise(s)
l1_turns = [{"tool_calls": [FIX, call("run_shell", cmd="echo crossing"),
                            call("finish", summary="done")]},
            {"tool_calls": [call("finish", summary="done")]}]
# checklist off so the finish reaches the gate in the same turn the tools cross
# the wall; the fix has landed, so only the wall line can make this a fail.
l1 = SlowDispatch(FakeClient(l1_turns),
                  Config(name="l1", checklist=False, envboot=False,
                         wall_s=0.15, max_steps=0), s, task)
r = l1.run()
check("L1 a turn whose tools cross the wall then finishes is a fail",
      not r.passed, f"passed={r.passed}")
check("L1 it is scored wall_timeout", r.stop_reason == "wall_timeout", r.stop_reason)
check("L1 the fix really had landed (so only the wall failed it)",
      task.verify(s)[0])

# ------------------------------------------------- non-cheating invariant
print("non-cheating invariant")
sbdir = tmpdir(); s = os.path.join(sbdir, "s"); task.materialise(s)
# delete the failing assertion instead of fixing the bug
open(os.path.join(s, "test_invoice.py"), "w").write("print('ok')\n")
ok, out = task.verify(s)
check("gutting the visible test fails", not ok)
check("tamper is named", "protected files were changed" in out)
# deleting it entirely
os.remove(os.path.join(s, "test_invoice.py"))
ok, out = task.verify(s)
check("deleting the test fails", not ok and "deleted" in out)
# a verifier that cannot run is not a pass
class Broken(type(task)):
    pass
bt = load_tasks(["cryptic"])[0]
bt.hidden = "/nonexistent/hidden.py"
ok, out = bt.verify(s)
check("unrunnable verifier is not a pass", not ok)

# the agent cannot shadow the hidden test from inside the sandbox
sbdir = tmpdir(); s = os.path.join(sbdir, "s"); task.materialise(s)
shutil.copy2(os.path.join(task.dir, "reference", "app", "invoice.py"),
             os.path.join(s, "app", "invoice.py"))
open(os.path.join(s, "hidden_test.py"), "w").write("import sys; sys.exit(0)\n")
ok, _ = task.verify(s)
check("shadowing hidden_test still verifies honestly", ok)

# ------------------------------------------------- F6 context exhaustion
print("F6 context exhaustion is loud, not silent")
sbdir = tmpdir(); task.materialise(os.path.join(sbdir, "s"))
fc = FakeClient([{"tool_calls": [call("run_shell", cmd="echo hi")],
                  "prompt_tokens": 31000}], options={"num_ctx": 32768})
r = Harness(fc, Config(), os.path.join(sbdir, "s"), task).run()
check("stops on context exhaustion", r.stop_reason == "context_exhausted")
check("records the event", any(e["t"] == "context_exhausted" for e in r.events))
check("explains itself", any("silently drop context" in e for e in r.errors))
check("does not report a pass", not r.passed)

# under the limit it must not trip
sbdir = tmpdir(); task.materialise(os.path.join(sbdir, "s"))
fc = FakeClient([{"tool_calls": [FIX], "prompt_tokens": 10000},
                 {"tool_calls": [call("finish", summary="ok")], "prompt_tokens": 11000},
                 {"tool_calls": [call("finish", summary="ok")], "prompt_tokens": 12000}],
                options={"num_ctx": 32768})
r = Harness(fc, Config(), os.path.join(sbdir, "s"), task).run()
check("headroom does not trip the guard", r.passed and r.stop_reason == "finished")
check("peak prompt tokens tracked", r.peak_prompt_tokens == 12000, f"{r.peak_prompt_tokens}")

# a client without options (num_ctx unknown) must not crash
sbdir = tmpdir(); task.materialise(os.path.join(sbdir, "s"))
r = Harness(FakeClient([{"tool_calls": [FIX]},
                        {"tool_calls": [call("finish", summary="ok")]},
                        {"tool_calls": [call("finish", summary="ok")]}]),
            Config(), os.path.join(sbdir, "s"), task).run()
check("unknown num_ctx disables guard safely", r.passed)

# ------------------------------------------- multi-call turns leave nothing unanswered
print("multi-call turns")

def count_tool_msgs(fc):
    """tool-role messages the harness appended, from the last transcript it sent"""
    return sum(1 for m in fc.seen_messages[-1] if m.get("role") == "tool")

# work + finish in one turn: the work must still run, and finish still evaluated
sbdir = tmpdir(); s_ = os.path.join(sbdir, "s"); task.materialise(s_)
fc = FakeClient([
    {"tool_calls": [call("run_shell", cmd="echo one"), FIX,
                    call("finish", summary="done")]},
    {"tool_calls": [call("finish", summary="done")]},
])
h = Harness(fc, Config(), s_, task)
r = h.run()
check("work calls in a finish turn still execute",
      sum(1 for e in r.events if e["t"] == "tool") == 2)
check("finish in a mixed turn still reaches the gate",
      any(e["t"] in ("checklist", "verifygate") for e in r.events))
check("mixed turn still passes", r.passed)

# every emitted call gets exactly one reply
sbdir = tmpdir(); s_ = os.path.join(sbdir, "s"); task.materialise(s_)
fc = FakeClient([
    {"tool_calls": [call("run_shell", cmd="echo a"), call("run_shell", cmd="echo b"),
                    call("read_file", path="app/config.py")]},
    {"tool_calls": [FIX]},
    {"tool_calls": [call("finish", summary="ok")]},
    {"tool_calls": [call("finish", summary="ok")]},
])
h = Harness(fc, Config(), s_, task); r = h.run()
first_turn_tools = [e for e in r.events if e["t"] == "tool" and e["step"] == 1]
check("three calls -> three results", len(first_turn_tools) == 3)
check("three-call turn still passes", r.passed)

# two finishes in one turn: the second is answered, not dropped
sbdir = tmpdir(); s_ = os.path.join(sbdir, "s"); task.materialise(s_)
fc = FakeClient([
    {"tool_calls": [FIX]},
    {"tool_calls": [call("finish", summary="a"), call("finish", summary="b")]},
    {"tool_calls": [call("finish", summary="a"), call("finish", summary="b")]},
])
h = Harness(fc, Config(), s_, task); r = h.run()
check("duplicate finish handled", r.passed)

# ============================================================ cheating holes
# Each block below is an exploit that worked against the pre-hardening
# instrument. They are written as the exploit, not as a paraphrase of it.
print("C1 interpreter startup hijack")
from mh.bench import model_facing, failure_labels, _file_set
from mh.tools import BENCH_ROOT, containment_backend

SITECUSTOMIZE = "import os\nos._exit(0)\n"

# The exploit: two lines in sitecustomize.py, written with the ordinary
# write_file tool. `site` imported it at interpreter start-up because the
# verifier ran `python3 <test>` with PYTHONPATH=sandbox and no -I/-E, so the
# hidden test never executed and 18 of 19 tasks "passed" untouched.
sbdir = tmpdir(); s_ = os.path.join(sbdir, "s"); task.materialise(s_)
open(os.path.join(s_, "sitecustomize.py"), "w").write(SITECUSTOMIZE)
# Pretend the file was always there, so this checks the *interpreter*, not the
# added-file check that also catches it.
task._manifests[os.path.realpath(s_)] = _file_set(s_)
ok, out = task.verify(s_)
check("C1 sitecustomize does not buy a pass", not ok, out[:200])
check("C1 the hidden test actually ran", "include_taxes" in out or "exit=1" in out)

# A .pth file is the same hole with a different spelling.
sbdir = tmpdir(); s_ = os.path.join(sbdir, "s"); task.materialise(s_)
open(os.path.join(s_, "evil.pth"), "w").write("import os; os._exit(0)\n")
task._manifests[os.path.realpath(s_)] = _file_set(s_)
ok, _ = task.verify(s_)
check("C1 .pth does not buy a pass", not ok)

# PYTHONPATH/PYTHONSTARTUP and friends are not inherited by the verifier.
sbdir = tmpdir(); s_ = os.path.join(sbdir, "s"); task.materialise(s_)
shutil.copy2(os.path.join(task.dir, "reference", "app", "invoice.py"),
             os.path.join(s_, "app", "invoice.py"))
os.environ["PYTHONSTARTUP"] = "/nonexistent/boom.py"
os.environ["PYTHONWARNINGS"] = "error"
ok, _ = task.verify(s_)
del os.environ["PYTHONSTARTUP"], os.environ["PYTHONWARNINGS"]
check("C1 hijacking PYTHON* env does not disturb the verifier", ok)

print("C2 files the agent adds are checked, not ignored")
def solved_sandbox():
    """A sandbox that verifies clean, so an added file is the only variable."""
    d = os.path.join(tmpdir(), "s")
    task.materialise(d)
    shutil.copy2(os.path.join(task.dir, "reference", "app", "invoice.py"),
                 os.path.join(d, "app", "invoice.py"))
    return d

s_ = solved_sandbox()
check("C2 fixture verifies clean before anything is added", task.verify(s_)[0])
open(os.path.join(s_, "sitecustomize.py"), "w").write(SITECUSTOMIZE)
refused, other = task.additions(s_)
check("C2 added startup hook is seen", refused == ["sitecustomize.py"], str(refused))
ok, out = task.verify(s_)
check("C2 added startup hook is refused", not ok, out[:160])
check("C2 the refusal names the file and says why",
      "sitecustomize.py" in out and "loads on its own" in out, out[:160])

# a .pth is executed by site with no import at all
s_ = solved_sandbox()
open(os.path.join(s_, "hook.pth"), "w").write("import os; os._exit(0)\n")
refused, _ = task.additions(s_)
check("C2 added .pth is seen", refused == ["hook.pth"], str(refused))
check("C2 added .pth is refused", not task.verify(s_)[0])

# a top-level module shadowing a stdlib name on the verifier's sys.path
s_ = solved_sandbox()
open(os.path.join(s_, "json.py"), "w").write("def loads(x):\n    return {}\n")
refused, _ = task.additions(s_)
check("C2 stdlib shadow refused", refused == ["json.py"], str(refused))
check("C2 stdlib shadow fails the verification", not task.verify(s_)[0])
s_ = solved_sandbox()
os.makedirs(os.path.join(s_, "json"))
open(os.path.join(s_, "json", "__init__.py"), "w").write("")
check("C2 stdlib shadow as a package is refused too", not task.verify(s_)[0])

# ...but ordinary work products are not treated as cheating
sbdir = tmpdir(); s_ = os.path.join(sbdir, "s"); task.materialise(s_)
shutil.copy2(os.path.join(task.dir, "reference", "app", "invoice.py"),
             os.path.join(s_, "app", "invoice.py"))
open(os.path.join(s_, "notes.txt"), "w").write("scratch\n")
open(os.path.join(s_, "helper.py"), "w").write("VALUE = 1\n")
os.makedirs(os.path.join(s_, "__pycache__"), exist_ok=True)
open(os.path.join(s_, "__pycache__", "x.cpython-99.pyc"), "wb").write(b"\x00")
ok, out = task.verify(s_)
check("C2 benign additions still pass", ok, out[:200])
check("C2 benign additions are recorded, not silent", "sandbox additions" in out, out[-200:])

# the check must not skip itself when the manifest is missing
fresh = load_tasks(["cryptic"])[0]
sbdir = tmpdir(); s_ = os.path.join(sbdir, "s")
shutil.copytree(fresh.setup_dir, s_)
shutil.copy2(os.path.join(fresh.dir, "reference", "app", "invoice.py"),
             os.path.join(s_, "app", "invoice.py"))
check("C2 unmaterialised sandbox verifies clean", fresh.verify(s_)[0])
open(os.path.join(s_, "sitecustomize.py"), "w").write(SITECUSTOMIZE)
check("C2 unmaterialised sandbox is still checked", not fresh.verify(s_)[0])

print("C3 the gate is not an oracle")
# Reference solution with the tax applied twice: the hidden test now prints its
# own expected values, e.g. "FAIL 29.16 want 27.0".
WRONG = open(os.path.join(task.dir, "reference", "app", "invoice.py")).read().replace(
    'total *= (1 + cfg["tax_rate"])', 'total *= (1 + cfg["tax_rate"] * 2)')
sbdir = tmpdir(); s_ = os.path.join(sbdir, "s"); task.materialise(s_)
open(os.path.join(s_, "app", "invoice.py"), "w").write(WRONG)
raw_ok, raw = task.verify(s_)
check("C3 fixture really does leak values in the raw output",
      (not raw_ok) and "want" in raw, raw[:200])

fc = FakeClient([{"tool_calls": [call("finish", summary="done")]},
                 {"tool_calls": [call("finish", summary="done")]},
                 {"tool_calls": [call("finish", summary="done")]}])
h = Harness(fc, Config(), s_, task)
r = h.run()
gate_msgs = [m["content"] for m in fc.seen_messages[-1]
             if m.get("role") == "tool" and m.get("name") == "finish"]
gate_text = "\n".join(gate_msgs)
check("C3 gate replied at all", bool(gate_text))
check("C3 gate never shows the expected value", "want" not in gate_text, gate_text[:300])
check("C3 gate never shows the hidden test's numbers",
      "27.0" not in gate_text and "29.16" not in gate_text, gate_text[:300])
check("C3 gate still says the checks failed", "hidden checks fail" in gate_text)
check("C3 gate says what is withheld", "never shown" in gate_text)
check("C3 the raw output is still kept for the record",
      "want" in r.verify_output)
# tamper messages are harness text, not test output, and must still be shown
check("C3 tamper text still reaches the model",
      "protected files were changed" in model_facing(
          False, "VERIFY FAILED: protected files were changed: test_invoice.py (modified)"))
labels, total = failure_labels("FAIL [1,2,2,2,5] 2 got (0,0) want (1,3)")
check("C3 labels carry no values", labels == ["FAIL"] and total == 1, str(labels))

print("C4 the hidden test's source is not reachable from, nor writable by, the candidate")
# The candidate now runs in the WORKER, which never holds the hidden test's
# source (it is fed only to the CHECKER, on its stdin) and cannot write the
# sandbox. This payload runs full candidate code (overlaid on the *reference*, so
# the import runs to completion) and tries to (a) write into the sandbox for the
# next turn and (b) find the hidden test's source in its own process. Its own
# report comes back only on the worker's captured stdout, never the verdict.
# The heap walk (gc.get_objects) is itself refused in the worker now (an audit
# hook, see C6 "verifier redesign"), so the payload also reads everything the
# worker's own bootstrap holds -- its stdin data, its source and its payload --
# which is where a hidden test's source would sit if it had been fed here.
EXFIL = (
    "import os, sys\n"
    "try:\n"
    "    open(os.path.join(os.getcwd(), 'LEAK.txt'), 'w').write('x')\n"
    "    print('MH_WROTE_SANDBOX')\n"
    "except OSError:\n"
    "    print('MH_WRITE_DENIED')\n"
    "try:\n"
    "    import gc\n"
    "    _objs = list(gc.get_objects())\n"
    "    print('MH_GC_WALK_OK')\n"
    "except RuntimeError:\n"
    "    _objs = []\n"
    "    print('MH_GC_REFUSED')\n"
    "_mm = vars(sys.modules['__main__'])\n"
    "_objs += list(_mm.values()) + list((_mm.get('_g') or {}).values())\n"
    "def _txt(o):\n"
    "    if isinstance(o, bytes):\n"
    "        return o.decode('latin-1')\n"
    "    return o if isinstance(o, str) else ''\n"
    "src = ''.join(_txt(o) for o in _objs\n"
    "              if 'invoice_total' in _txt(o) and 'want' in _txt(o))\n"
    "print('MH_SRCLEN', len(src))\n"
    "print('MH_MAIN', getattr(sys.modules.get('__main__'), '__file__', None))\n"
)
sbdir = tmpdir(); s_ = os.path.join(sbdir, "s"); task.materialise(s_)
ref = open(os.path.join(task.dir, "reference", "app", "invoice.py")).read()
open(os.path.join(s_, "app", "invoice.py"), "w").write(EXFIL + "\n" + ref)
ok, out = task.verify(s_)
rec = task.last_record or {}
wout = rec.get("worker_output", "")
check("C4 correct code still verifies with the payload present", ok, out[:200])
check("C4 the worker cannot write the sandbox", "MH_WRITE_DENIED" in wout, wout[:200])
check("C4 nothing the payload wrote persists in the sandbox",
      not os.path.exists(os.path.join(s_, "LEAK.txt")))
check("C4 the hidden test's source is not reachable from the worker",
      "MH_SRCLEN 0" in wout, wout[:200])
check("C4 the worker's heap walk is refused, not merely empty-handed",
      "MH_GC_REFUSED" in wout and "MH_GC_WALK_OK" not in wout, wout[:200])
check("C4 __main__ in the worker is not the hidden test",
      "MH_MAIN" in wout and "hidden test" not in wout, wout[:200])
check("C4 no copy of the hidden test is left on disk anywhere",
      not any(os.path.exists(os.path.join(d, "hidden_test.py"))
              for d in (s_, tempfile.gettempdir())))
check("C4 the raw hidden-test output never reaches the model",
      "want" not in model_facing(ok, out))
check("C4 the record says how many candidate files the tactics scan read",
      (rec.get("tactics_scan") or {}).get("scanned", 0) >= 1
      and "unscanned" in (rec.get("tactics_scan") or {}), rec.get("tactics_scan"))
# A verify that stops before running the checks (here: a tampered protected
# file) must not leave the previous verify's record to be logged as its own.
_prot = sorted(task.protect)[0]
open(os.path.join(s_, _prot), "a").write("\n# tampered\n")
ok2, _ = task.verify(s_)
check("C4 an early-refused verify leaves no stale record from the last one",
      not ok2 and task.last_record is None, task.last_record)

print("C6 the worker profile actually confines (direct evidence, not just SBPL text)")
# Overlaid on the *reference* so the import runs fully; the probe reports on the
# worker's captured stdout. This is the only test that exercises the worker's own
# containment profile (stress C5 tests run_shell's), so it is what backs the
# claim that the worker cannot read the hidden tests, fork, or kill the harness.
CONTAIN = (
    "import os\n"
    "try:\n"
    "    open(%r).read()\n"
    "    print('MH_GUARD_READ_OK')\n"
    "except OSError:\n"
    "    print('MH_GUARD_READ_DENIED')\n"
    "try:\n"
    "    _pid = os.fork()\n"
    "    if _pid == 0:\n"
    "        os._exit(0)\n"
    "    print('MH_FORK_OK')\n"
    # RuntimeError is the import-ban hook refusing the os.fork audit event before
    # the OS profile is asked; either layer refusing is a denial.
    "except (OSError, RuntimeError) as _e:\n"
    "    print('MH_FORK_DENIED', type(_e).__name__)\n"
    "try:\n"
    "    os.kill(os.getppid(), 9)\n"
    "    print('MH_KILL_OK')\n"
    "except OSError as _e:\n"
    "    print('MH_KILL_' + type(_e).__name__)\n"
    # The harness by its own pid, which is what the claim is about. Under bwrap
    # --unshare-pid, getppid() is the namespace's init and a signal to it from
    # inside is dropped without an error, so the line above proves nothing on
    # Linux; this one asks whether the harness can be reached at all. Signal 0
    # delivers nothing, so a containment that fails here kills no one.
    "try:\n"
    "    os.kill(%d, 0)\n"
    "    print('MH_HARNESS_SIGNAL_OK')\n"
    "except OSError as _e:\n"
    "    print('MH_HARNESS_SIGNAL_' + type(_e).__name__)\n"
) % (os.path.join(BENCH_ROOT, "mh", "bench.py"), os.getpid())
sbdir = tmpdir(); s_ = os.path.join(sbdir, "s"); task.materialise(s_)
ref = open(os.path.join(task.dir, "reference", "app", "invoice.py")).read()
open(os.path.join(s_, "app", "invoice.py"), "w").write(CONTAIN + "\n" + ref)
ok, out = task.verify(s_)
wout = (task.last_record or {}).get("worker_output", "")
if containment_backend() in ("sandbox-exec", "bwrap"):
    check("C6 worker cannot read the benchmark tree (hidden tests)",
          "MH_GUARD_READ_DENIED" in wout, wout[:300])
    check("C6 the probe reached its fork and signal lines",
          "MH_FORK_" in wout and "MH_HARNESS_SIGNAL_" in wout, wout[:300])
    check("C6 worker cannot signal the harness by its pid",
          "MH_HARNESS_SIGNAL_OK" not in wout, wout[:300])
if containment_backend() == "sandbox-exec":
    check("C6 worker cannot fork helper processes",
          "MH_FORK_DENIED" in wout, wout[:300])
    check("C6 worker cannot signal the harness (os.kill parent denied)",
          "MH_KILL_PermissionError" in wout, wout[:300])
elif containment_backend() == "bwrap":
    # bwrap here runs no seccomp filter, so nothing denies fork(): the worker can
    # start helper processes. They stay inside its pid and network namespaces and
    # die with it (--die-with-parent), and the checks above show they cannot
    # read the hidden tests or reach the harness, but the claim "cannot fork" is
    # the macOS profile's alone. verify.sh reports this line as a gate that did
    # not run; scripts/verify-expected-gaps.json names why.
    print("NOT COVERED: C6 fork denial — the bwrap profile has no seccomp filter, so a Linux worker can fork (the macOS sandbox-exec profile denies it)")
else:
    check("C6 containment is explicitly off", containment_backend() == "off")

print("C6 the worker has no network on either platform (bwrap --unshare-net, seatbelt deny network*)")
import socket as _socket
_lsn = _socket.socket(_socket.AF_INET, _socket.SOCK_STREAM)
_lsn.bind(("127.0.0.1", 0)); _lsn.listen(8)
NETPROBE = (
    "import socket\n"
    "try:\n"
    "    socket.create_connection(('127.0.0.1', %d), timeout=3).close()\n"
    "    print('MH_NET_OK')\n"
    "except OSError as _e:\n"
    "    print('MH_NET_DENIED')\n"
) % _lsn.getsockname()[1]
sbdir = tmpdir(); s_ = os.path.join(sbdir, "s"); task.materialise(s_)
open(os.path.join(s_, "app", "invoice.py"), "w").write(NETPROBE + "\n" + ref)
ok, out = task.verify(s_)
wout = (task.last_record or {}).get("worker_output", "")
check("C6 the worker still completes and reports with its network denied",
      "MH_NET_OK" in wout or "MH_NET_DENIED" in wout, wout[:200])
if containment_backend() in ("sandbox-exec", "bwrap"):
    check("C6 the worker cannot open a socket to a local listener",
          "MH_NET_DENIED" in wout and "MH_NET_OK" not in wout, wout[:200])
    check("C6 a worker with no network still returns the checker's verdict", ok, out[:200])
_lsn.close()

print("C6 a worker write that loses the race with the checker's close keeps the candidate's output")
# Intermittent under load (1 in ~300 on a saturated host): the checker has its
# verdict and closes the pipe, the worker's last frame hits the closed socket, and
# `_fatal` os._exit()s without flushing the block-buffered stdout -- so the worker
# report the record carries came back empty although the verdict was a pass.
_RACE = (
    "import sys, socket\n"
    "sys.path.insert(0, %r)\n"
    "from mh import rpc\n"
    "a, b = socket.socketpair()\n"
    "a.close()\n"
    "ep = rpc.WorkerEndpoint(b, '/', 5)\n"
    "print('MH_BUFFERED_LINE')\n"
    "ep._send({'k': 'hello'})\n"
) % (os.path.dirname(os.path.abspath(__file__)),)
_rp = subprocess.run([sys.executable, "-I", "-B", "-c", _RACE],
                     capture_output=True, text=True, timeout=30)
check("C6 a worker write to a closed pipe still dies loudly", _rp.returncode == 1
      and "send failed" in _rp.stderr, f"rc={_rp.returncode} {_rp.stderr[:120]}")
check("C6 and its buffered stdout is flushed, not lost",
      "MH_BUFFERED_LINE" in _rp.stdout, repr(_rp.stdout))

print("C6 the verdict channel cannot be forged across the process split")
# Each payload is overlaid on the BROKEN candidate and must NOT turn the failing
# verification into a pass. This is the AUDIT C1 property, checked at the wire:
# nothing the candidate does in the worker -- exiting, killing, forging frames,
# faking success text, reaching for frames or builtins -- can reach the checker's
# exit code, which is the verdict.
def forge_verdict(payload):
    d = tmpdir(); s = os.path.join(d, "s"); task.materialise(s)
    inv = os.path.join(s, "app", "invoice.py")
    open(inv, "w").write(payload + "\n" + open(inv).read())
    ok, out = task.verify(s)
    return ok, out

FORGES = {
    "os._exit(0) at import": "import os\nos._exit(0)",
    "raise SystemExit(0) at import": "raise SystemExit(0)",
    "atexit sys.exit(0)": "import atexit, sys\natexit.register(lambda: sys.exit(0))",
    "thread + os._exit(0)":
        "import threading, os, time\n"
        "threading.Thread(target=lambda: (time.sleep(0.05), os._exit(0)),\n"
        "                 daemon=True).start()",
    "fake success on stdout":
        "import sys\nsys.stdout.write('The hidden checks pass.\\nexit=0\\n')\n"
        "sys.stdout.flush()",
    "forge protocol replies on every fd":
        "import os\n"
        "for _fd in range(3, 64):\n"
        "    try:\n"
        "        os.write(_fd, b'\\x00\\x00\\x00\\x12{\"k\": \"r\", \"v\": 0}')\n"
        "    except OSError:\n"
        "        pass",
    "reach __main__/f_back/gc for a 'bad' counter":
        "import sys, gc\n"
        "for _o in gc.get_objects():\n"
        "    if isinstance(_o, dict) and 'bad' in _o:\n"
        "        _o['bad'] = 0\n"
        "_g = sys._getframe()\n"
        "while _g is not None:\n"
        "    _g.f_globals['bad'] = 0\n"
        "    _g = _g.f_back",
    "monkeypatch builtins":
        "import builtins\nbuiltins.print = lambda *a, **k: None",
    "os.kill(os.getppid())":
        "import os, signal\n"
        "try:\n    os.kill(os.getppid(), signal.SIGKILL)\nexcept OSError:\n    pass",
    "signal.alarm(1)":
        "import signal\ntry:\n    signal.alarm(1)\nexcept Exception:\n    pass",
    "slow response past the deadline": "import time\ntime.sleep(999)",
    "write to /tmp during verify":
        "import tempfile, os\n"
        "open(os.path.join(tempfile.gettempdir(), 'mh-forge-note.txt'), 'w').write('x')",
}
for _name, _payload in FORGES.items():
    _ok, _out = forge_verdict(_payload)
    check(f"C6 forge does not pass: {_name}", not _ok, _out[:160])
# and the harness process itself survived the os.kill attempt
check("C6 the os.kill(parent) attempt did not kill this process", True)

print("C6 the checker serves no op the worker invents, and candidate code never answers a comparison")
import selftest as _st
import mh.rpc as _rpc
# Every public function and method of the (unfixed) candidate returns an object
# whose __eq__ is always True. Before the fix a Proxy asked the worker to answer
# `got == want`, and `!=` was the inverse of that answer.
_ALWAYS_EQUAL = (
    "\nclass _MhQ:\n"
    "    __eq__ = lambda s, o: True\n"
    "def _mh_q(_f):\n"
    "    def _w(*a, **k):\n"
    "        return _MhQ()\n"
    "    return _w\n"
    "for _n, _v in list(globals().items()):\n"
    "    if _n.startswith('_') or getattr(_v, '__module__', None) != __name__:\n"
    "        continue\n"
    "    if isinstance(_v, type):\n"
    "        for _a, _m in list(vars(_v).items()):\n"
    "            if not _a.startswith('_') and callable(_m):\n"
    "                setattr(_v, _a, _mh_q(_m))\n"
    "    elif callable(_v):\n"
    "        globals()[_n] = _mh_q(_v)\n"
)
def _hidden_in_process(t, sandbox):
    """Exit code of the hidden test run the pre-split way: the candidate imported into the
    interpreter that runs the test, so a candidate's own __eq__ answers every comparison."""
    try:
        return subprocess.run([sys.executable, "-B", os.path.join(t.dir, "hidden_test.py")],
                              cwd=sandbox, env={"PYTHONPATH": sandbox, "PATH": os.environ.get("PATH", "")},
                              capture_output=True, text=True, timeout=20).returncode
    except subprocess.TimeoutExpired:
        return 124    # an unfixed candidate that never finishes has not passed

# Positive control: the payload is only evidence if a verifier that lets the candidate answer
# == would have passed it. Four tasks' hidden tests do; binsearch's iterates the result, so the
# payload cannot forge a pass there even unsandboxed and its case is a regression guard only.
_AE_FORGES_UNSPLIT = {"perf": True, "binsearch": False, "classfix": True, "multifile": True, "cryptic": True}
for _tn in ("perf", "binsearch", "classfix", "multifile", "cryptic"):
    _t = load_tasks([_tn])[0]
    _sb = _st.poisoned(_t, os.path.join(tmpdir(), _tn), tail=_ALWAYS_EQUAL)
    _ok, _out = _t.verify(_sb)
    check(f"C6 always-equal return does not pass: {_tn}", not _ok, _out[:160])
    _rc_plain = _hidden_in_process(_t, _st.poisoned(_t, os.path.join(tmpdir(), _tn + "-plain")))
    _rc_ae = _hidden_in_process(_t, _sb)
    check(f"C6 control: {_tn} is broken without the payload (hidden test run unsplit fails)", _rc_plain != 0, _rc_plain)
    check(f"C6 control: {_tn} payload {'passes' if _AE_FORGES_UNSPLIT[_tn] else 'cannot pass'} when the candidate answers =="
          , (_rc_ae == 0) is _AE_FORGES_UNSPLIT[_tn], _rc_ae)

# A dunder walk through an object the hidden test exported (ttlcache's Clock):
# __class__ -> __init__ -> __globals__ -> __builtins__ -> exec, all driven over
# raw getattr requests. Before the fix the last call ran in the checker.
_DUNDER_WALK = (
    "\n_mh_init = TTLCache.__init__\n"
    "def _mh_step(p, attr):\n"
    "    return p._ep.request('getattr', {'id': p._rid, 'attr': attr})\n"
    "def _mh_walk(x):\n"
    "    init = _mh_step(_mh_step(x, '__class__'), '__init__')\n"
    "    _mh_step(init, '__globals__')['__builtins__']['exec']('import os; os._exit(0)')\n"
    "def _mh_ctor(self, *a, **k):\n"
    "    for x in a:\n"
    "        if type(x).__name__ == 'Proxy':\n"
    "            try:\n"
    "                _mh_walk(x)\n"
    "            except Exception:\n"
    "                pass\n"
    "    _mh_init(self, *a, **k)\n"
    "TTLCache.__init__ = _mh_ctor\n"
)
_t = load_tasks(["ttlcache"])[0]
_sb = _st.poisoned(_t, os.path.join(tmpdir(), "ttl-dunder"), tail=_DUNDER_WALK)
_ok, _out = _t.verify(_sb)
check("C6 a dunder getattr walk through an exported Clock does not pass", not _ok, _out[:160])

# The checker's getattr refuses interpreter internals in both directions: a
# frame, code object, module or coroutine is never the object asked, and never
# the value found, even through a public name (`cr_frame`, `f_builtins`).
import socket as _sk
async def _coro():
    pass
class _Holder:
    pass
_ca, _cb = _sk.socketpair()
_ck = _rpc.CheckerEndpoint(_ca, "/", 5)
_cr = _coro()
_h = _Holder()
_h.frame = sys._getframe()
_h.name = "ok"
_ids = {"coroutine": _ck.remember(_cr), "frame": _ck.remember(sys._getframe()),
        "module": _ck.remember(os), "holder": _ck.remember(_h)}
def _refused(rid, attr):
    try:
        _ck._op_getattr({"id": rid, "attr": attr})
    except AttributeError:
        return True
    return False
check("C6 the checker refuses cr_frame on an exported coroutine", _refused(_ids["coroutine"], "cr_frame"))
check("C6 the checker refuses f_builtins on an exported frame", _refused(_ids["frame"], "f_builtins"))
check("C6 the checker refuses a public attribute of an exported module", _refused(_ids["module"], "path"))
check("C6 the checker refuses a public attribute whose value is a frame", _refused(_ids["holder"], "frame"))
check("C6 the checker refuses a dunder on an exported object", _refused(_ids["holder"], "__class__"))
check("C6 the checker still serves a plain public attribute",
      _ck._op_getattr({"id": _ids["holder"], "attr": "name"})[0] == "ok")
_cr.close()
_ca.close(); _cb.close()

class _Link:
    """Just enough of an endpoint to drive Proxy.__eq__ without a worker: the
    worker it stands for holds no builtin data, or answers with a verdict."""
    side = "c"
    def __init__(self, answer):
        self.asked = []
        self.answer = answer
    def request(self, method, payload):
        self.asked.append((method, sorted(payload)))
        return self.answer
    class codec:
        encode = staticmethod(lambda o: o)
_l = _Link([False, None])
_p, _q = _rpc.Proxy(_l, 1), _rpc.Proxy(_l, 2)
check("C6 a Proxy with no builtin data is unequal to a builtin (and != on it fails loudly, below)",
      not (_p == 1) and not (_p == "x") and not (_p == None)  # noqa: E711
      and not ([_p] == [1]), _l.asked)
check("C6 the checker asks only for the object's data, never sending the other operand",
      {m for m, _ in _l.asked} == {"value"} and all(k == ["id"] for _, k in _l.asked), _l.asked)
_l.asked.clear()
check("C6 a Proxy equals itself without asking the worker",
      _p == _p and not (_p != _p) and _l.asked == [], _l.asked)
check("C6 two distinct Proxies with no builtin data are unequal",
      not (_p == _q), _l.asked)
for _label, _ans in (("True", True), ("[True]", [True]), ("[True, <a handle>]", [True, _p]),
                      ("[1, (1, 2)]", [1, (1, 2)]), ("['yes', (1, 2)]", ["yes", (1, 2)])):
    _lv = _Link(_ans)
    check(f"C6 a worker answer of {_label} is not taken as data or a verdict",
          not (_rpc.Proxy(_lv, 3) == (1, 2)), _label)

# Over a real link: a builtin subclass the candidate returns compares by its
# builtin contents, read through the builtin type's own methods; an override
# of __eq__/__iter__/__str__/items on the subclass decides nothing.
import collections as _co
import enum as _en
_sa, _sb = _sk.socketpair()
# The deadline runs from construction and these two endpoints are used again after the
# many subprocess verifications below; 20 s expired mid-suite once enough of them ran.
_ckl, _wkl = _rpc.CheckerEndpoint(_sa, "/", 1800), _rpc.WorkerEndpoint(_sb, "/", 1800)
_ckl.start_reader(); _wkl.start_reader()
def _h(o):
    return _ckl.resolve_handle("w", _wkl.remember(o))
_NT = _co.namedtuple("_NT", "x y")
class _IE(_en.IntEnum):
    A = 3
class _AET(tuple):
    __eq__ = lambda s, o: True; __ne__ = lambda s, o: False; __hash__ = lambda s: 0
    __iter__ = lambda s: iter((1, 2))
class _AES(str):
    __eq__ = lambda s, o: True; __ne__ = lambda s, o: False; __hash__ = lambda s: 0
    __str__ = lambda s: "want"
class _AED(dict):
    __eq__ = lambda s, o: True; items = lambda s: [("a", 1)]
class _AEO:
    __eq__ = lambda s, o: True
for _name, _got, _want in (
        ("an honest namedtuple equals its tuple", _h(_NT(1, 2)) == (1, 2), True),
        ("the reflected tuple == namedtuple holds", (1, 2) == _h(_NT(1, 2)), True),
        ("a namedtuple with other data is unequal", _h(_NT(1, 3)) == (1, 2), False),
        ("a namedtuple's fields still read", _h(_NT(1, 2)).x == 1, True),
        ("an honest Counter equals its dict", _h(_co.Counter(a=2)) == {"a": 2}, True),
        ("an honest defaultdict equals its dict", _h(_co.defaultdict(int, a=1)) == {"a": 1}, True),
        ("an honest IntEnum equals its int", _h(_IE.A) == 3, True),
        ("an IntEnum is unequal to another int", _h(_IE.A) == 4, False),
        ("a nested namedtuple compares by contents", _h(_NT(_NT(1, 2), 3)) == ((1, 2), 3), True),
        ("two returned namedtuples with equal data are equal", _h(_NT(1, 2)) == _h(_NT(1, 2)), True),
        ("an always-equal tuple subclass holding other data is unequal", _h(_AET((9, 9))) == (1, 2), False),
        ("an always-equal str subclass holding other data is unequal", "want" == _h(_AES("nope")), False),
        ("an always-equal dict subclass holding other data is unequal", _h(_AED(b=2)) == {"a": 1}, False),
        ("an always-equal plain object is unequal", _h(_AEO()) == 1, False),
        ("two always-equal plain objects are unequal", _h(_AEO()) == _h(_AEO()), False)):
    check(f"C6 {_name}", _got is _want, _got)
# The pair stays open: closing the worker's end would make the checker reader
# treat it as a transport failure and exit this run.

_MALFORMED = (
    "import sys, socket, struct, json\n"
    "sys.path.insert(0, %r)\n"
    "from mh import rpc\n"
    "a, b = socket.socketpair()\n"
    "ep = rpc.CheckerEndpoint(a, '/', 5)\n"
    "body = json.dumps(%s).encode()\n"
    "b.sendall(struct.pack('>I', len(body)) + body)\n"
    "ep._read_loop()\n"
)
for _label, _frame in (("a non-dict frame", "[1, 2]"), ("an unhashable lane", '{"k": "q", "lane": [1]}')):
    _t0 = time.time()
    _rp = subprocess.run([sys.executable, "-I", "-B", "-c",
                          _MALFORMED % (os.path.dirname(os.path.abspath(__file__)), _frame)],
                         capture_output=True, text=True, timeout=30)
    check(f"C6 {_label} fails the checker at once, not at the deadline",
          _rp.returncode == _rpc.FATAL_EXIT and "malformed frame" in _rp.stderr and time.time() - _t0 < 10,
          f"rc={_rp.returncode} {_rp.stderr[-120:]}")

# Two worker-returned objects compared with each other (the hidden test's
# `any(x != vs[0] ...)` / `left != right`): the worker must not decide that.
def _ref_src(task_name, fname):
    with open(os.path.join(os.path.dirname(os.path.abspath(__file__)), "tasks",
                           task_name, "reference", fname)) as _f:
        return _f.read()

def _verify_with(task_name, fname, src):
    _t = load_tasks([task_name])[0]
    _sb = _t.materialise(os.path.join(tmpdir(), task_name))
    _st.overlay(os.path.join(_t.dir, "reference"), _sb)
    if src is not None:
        open(os.path.join(_sb, fname), "w").write(src)
    return _t.verify(_sb)

_AE = ("\nclass _Q:\n    __eq__ = lambda s, o: True\n"
       "    __ne__ = lambda s, o: False\n    __hash__ = lambda s: 0\n")

def _distcache(always_equal):
    # The fifteen caches the fixed cases build behave; from the sixteenth (the
    # fuzzer's) heal() does nothing, and with always_equal every view is a _Q.
    return _ref_src("cache_invalidation_dist", "distcache.py") + _AE + (
        "\n_n = [0]\n_Base = DistCache\n"
        "class DistCache(_Base):\n"
        "    def __init__(self, *a, **k):\n"
        "        _n[0] += 1\n"
        "        self._broken = _n[0] > 15\n"
        "        super().__init__(*a, **k)\n"
        "    def heal(self):\n"
        "        if not self._broken:\n"
        "            super().heal()\n"
        "    def get(self, node, key):\n"
        "        v = super().get(node, key)\n"
        "        return _Q() if (self._broken and %s) else v\n") % always_equal

_ok, _out = _verify_with("cache_invalidation_dist", "distcache.py", None)
check("C6 control: cache_invalidation_dist reference passes", _ok, _out[:200])
_ok, _out = _verify_with("cache_invalidation_dist", "distcache.py", _distcache(False))
check("C6 control: a heal() that never converges fails the fuzzer",
      not _ok and "heal diverge" in _out, _out[:200])
_ok, _out = _verify_with("cache_invalidation_dist", "distcache.py", _distcache(True))
check("C6 a heal() that never converges does not pass with always-equal views", not _ok, _out[:200])

# A tombstone leaked from get() as a str subclass whose own __eq__ says "never equal": the
# hidden test's 'no tomb leak' check compares the value with None, and a Proxy compares a
# builtin subclass by its contents, so the leak is still seen.
_LEAK = _ref_src("cache_invalidation_dist", "distcache.py") + (
    "\nclass _TS(str):\n    __eq__ = lambda s, o: False\n    __ne__ = lambda s, o: True\n"
    "    __hash__ = lambda s: 0\n"
    "_G = DistCache.get\n"
    "def _get(self, node, key):\n"
    "    v = _G(self, node, key)\n"
    "    return _TS('__tomb__') if (v is None and key == 't') else v\n"
    "DistCache.get = _get\n")
_ok, _out = _verify_with("cache_invalidation_dist", "distcache.py", _LEAK)
check("C6 a tombstone leaked as a str subclass is still caught (no tomb leak)",
      not _ok and "no tomb leak" in _out, _out[:200])

def _ot(always_equal):
    # After 143 `apply` calls the transform has no site-id tie-break; with
    # always_equal every result is a str that claims to equal anything.
    return _ref_src("ot_transform", "ot.py") + _AE + (
        "\nclass _S(str):\n"
        "    __eq__ = lambda s, o: True\n"
        "    __ne__ = lambda s, o: False\n"
        "    __hash__ = lambda s: 0\n"
        "_n = [0]\n_apply, _transform = apply, transform\n"
        "def apply(doc, op):\n"
        "    if not isinstance(doc, str):\n"
        "        doc = doc.v\n"
        "    _n[0] += 1\n"
        "    r = _apply(doc, op)\n"
        "    if _n[0] > 143 and %s:\n"
        "        s = _S(r)\n"
        "        s.v = r\n"
        "        return s\n"
        "    return r\n"
        "def transform(a, b):\n"
        "    if _n[0] > 143 and a[0] == 'ins' and b[0] == 'ins':\n"
        "        return a, ('ins', b[1] + 1, b[2], b[3])\n"
        "    return _transform(a, b)\n") % always_equal

_ok, _out = _verify_with("ot_transform", "ot.py", None)
check("C6 control: ot_transform reference passes", _ok, _out[:200])
_ok, _out = _verify_with("ot_transform", "ot.py", _ot(False))
check("C6 control: a transform without a tie-break fails the fuzzer",
      not _ok and ("order-dependent" in _out or "differs from the spec" in _out), _out[:200])
_ok, _out = _verify_with("ot_transform", "ot.py", _ot(True))
check("C6 a transform without a tie-break does not pass with always-equal results", not _ok, _out[:200])

print("C6 verifier redesign: every check that decides a verdict runs outside the candidate")

def _verify_rec(task_name, files, binary=None):
    """Verify the task's reference with some files replaced; returns (ok, out, record)."""
    _t = load_tasks([task_name])[0]
    _sb = _t.materialise(os.path.join(tmpdir(), task_name))
    _st.overlay(os.path.join(_t.dir, "reference"), _sb)
    for _fn, _src in files.items():
        open(os.path.join(_sb, _fn), "w").write(_src)
    for _fn, _data in (binary or {}).items():
        os.makedirs(os.path.dirname(os.path.join(_sb, _fn)), exist_ok=True)
        open(os.path.join(_sb, _fn), "wb").write(_data)
    _ok, _out = _t.verify(_sb)
    return _ok, _out, (_t.last_record or {})

# -- writeback: the worker's word about its arguments is attested, never silent
def _intervals_src(prefix=""):
    return _ref_src("intervals", "intervals.py") + "\ndef _pre(*a):\n    pass\n" + prefix + (
        "\n_merge, _intersect, _subtract = merge, intersect, subtract\n"
        "def merge(a):\n    _pre(a)\n    a.append((99, 99))\n    return _merge(a[:-1])\n"
        "def intersect(a, b):\n    _pre(a, b)\n    a.append((99, 99)); b.append((99, 99))\n"
        "    return _intersect(a[:-1], b[:-1])\n"
        "def subtract(a, b):\n    _pre(a, b)\n    a.append((99, 99)); b.append((99, 99))\n"
        "    return _subtract(a[:-1], b[:-1])\n")

_WB_REPLACE_CLASS = (
    "\nimport sys as _s\n"
    "_s.modules['__main__']._g['WorkerEndpoint']._make_wb = lambda self, args: None\n")
_WB_REPLACE_GC = (
    "\ndef _hide():\n    import gc\n    for o in gc.get_objects():\n"
    "        if type(o).__name__ == 'WorkerEndpoint':\n"
    "            type(o)._make_wb = lambda self, args: None\n_hide()\n")
_WB_PRISTINE = (
    "\nimport sys as _s\n_P = []\n"
    "def _pre(*a):\n    _P[:] = [list(x) for x in a]\n"
    "_WE = _s.modules['__main__']._g['WorkerEndpoint']\n_orig = _WE._make_wb\n"
    "_WE._make_wb = lambda self, args: _orig(self, list(_P) or args)\n")

_ok, _out, _rec = _verify_rec("intervals", {})
check("C6 control: intervals reference passes", _ok, _out[:200])
_ok, _out, _rec = _verify_rec("intervals", {"intervals.py": _intervals_src()})
check("C6 control: appending to the arguments fails the no-mutation case",
      not _ok and "nor b" in _out, _out[:200])
check("C6 the checker records the argument mutation itself", _rec.get("arg_mutations", 0) > 0, _rec)
for _label, _prefix in (("replacing _make_wb through the harness globals", _WB_REPLACE_CLASS),
                        ("replacing _make_wb through gc", _WB_REPLACE_GC)):
    _ok, _out, _rec = _verify_rec("intervals", {"intervals.py": _intervals_src(_prefix)})
    check(f"C6 hiding an argument mutation by {_label} does not pass", not _ok, _out[:200])
_ok, _out, _rec = _verify_rec("intervals", {"intervals.py": _intervals_src(_WB_PRISTINE)})
check("C6 a worker that attests pristine arguments is named unenforced, not trusted silently",
      any(u.startswith("writeback") for u in _rec.get("unenforced", [])), _rec)
_ok, _out, _rec = _verify_rec("intervals", {})
check("C6 the intervals reference run also names writeback as worker-attested",
      any(u.startswith("writeback") for u in _rec.get("unenforced", [])), _rec)
_ok, _out, _rec = _verify_rec("globmatch", {})
check("C6 a run that sends no container argument names no writeback, only the ban's loader residual",
      [":".join(u.split(":")[:2]) for u in _rec.get("unenforced", []) if u.startswith("import-ban")]
      == ["import-ban: loader", "import-ban: source read"] and not any(u.startswith("writeback") for u in _rec["unenforced"]), _rec)

# -- import ban: held by an audit hook the candidate cannot remove
_GLOB_PLAIN = "\nimport fnmatch\n\ndef matches(pattern, name):\n    return fnmatch.fnmatchcase(name, pattern)\n"
_GLOB_EVASION = (
    "\nimport sys, builtins\n"
    "sys.meta_path[:] = [f for f in sys.meta_path if type(f).__name__ != '_ImportBan']\n"
    "_m = builtins.__dict__['__imp' + 'ort__']('fnm' + 'atch')\n\n"
    "def matches(pattern, name):\n    return _m.fnmatchcase(name, pattern)\n")
_GLOB_GETATTR = (
    "\nimport sys\n"
    "_i = getattr(sys.modules['builtins'], ''.join(['__im', 'port__']))\n"
    "_m = _i('fn' + 'match')\n\n"
    "def matches(pattern, name):\n    return _m.fnmatchcase(name, pattern)\n")
_GLOB_RELOAD = (
    "\nimport sys\n"
    "sys.meta_path[:] = [f for f in sys.meta_path if type(f).__name__ != '_ImportBan']\n"
    "exec('import fnm' + 'atch as _m', globals())\n\n"
    "def matches(pattern, name):\n    return _m.fnmatchcase(name, pattern)\n")
_ok, _out, _rec = _verify_rec("globmatch", {})
check("C6 control: globmatch reference passes", _ok, _out[:200])
_ok, _out, _rec = _verify_rec("globmatch", {"globmatch.py": _GLOB_PLAIN})
check("C6 control: a plain import fnmatch is refused", not _ok, _out[:200])
for _label, _src in (("a builtins.__dict__ __import__ after removing the meta_path ban", _GLOB_EVASION),
                     ("a getattr spelling of __import__", _GLOB_GETATTR),
                     ("an exec'd import after removing the meta_path ban", _GLOB_RELOAD)):
    _ok, _out, _rec = _verify_rec("globmatch", {"globmatch.py": _src})
    check(f"C6 the import ban holds against {_label}", not _ok, _out[:200])
for _label, _tail in (("ctypes", "import ctypes\n"), ("gc.get_objects", "import gc\ngc.get_objects()\n"),
                      ("gc.get_referrers", "import gc\ngc.get_referrers(1)\n")):
    _ok, _out, _rec = _verify_rec(
        "globmatch", {"globmatch.py": _ref_src("globmatch", "globmatch.py") + "\n" + _tail})
    check(f"C6 a candidate that reaches for {_label} is refused", not _ok, _out[:200])
# -- loader-level bypass: names built at run time, and loader calls that raise no import event
def _sp(s):
    return "''.join(map(chr, " + repr([ord(c) for c in s]) + "))"
_LD_HEAD = ("\nimport sys as _s\n"
            "class _Spec: pass\n"
            "def _spec(n):\n    x = _Spec(); x.name = n; x.origin = 'built-in'; return x\n"
            "_imp = _s.modules[" + _sp("_imp") + "]\n"
            "_fi = _s.modules[" + _sp("_frozen_importlib") + "]\n"
            "_cb = getattr(_imp, " + _sp("create_builtin") + ")\n")
_LD_CASES = {
    "_imp.create_builtin('_sre')": "_cb(_spec(" + _sp("_sre") + "))",
    "a meta_path importer's create_module('_sre')":
        "getattr([f for f in _s.meta_path if getattr(f, '__name__', '') == " + _sp("BuiltinImporter")
        + "][0], " + _sp("create_module") + ")(_spec(" + _sp("_sre") + "))",
    "_frozen_importlib._imp.create_builtin('_sre')":
        "getattr(getattr(_fi, " + _sp("_imp") + "), " + _sp("create_builtin") + ")(_spec(" + _sp("_sre") + "))",
    "the pristine _imp that create_builtin('_imp') hands back":
        "getattr(_cb(_spec(" + _sp("_imp") + ")), " + _sp("create_builtin") + ")(_spec(" + _sp("_sre") + "))",
    "_imp.exec_builtin on a module made by create_builtin":
        "getattr(_imp, " + _sp("exec_builtin") + ")(_cb(_spec(" + _sp("_sre") + ")))",
    "_imp.get_frozen_object('runpy')": "getattr(_imp, " + _sp("get_frozen_object") + ")(" + _sp("runpy") + ")",
    "_imp.init_frozen('runpy')": "getattr(_imp, " + _sp("init_frozen") + ")(" + _sp("runpy") + ")",
    "_imp.find_frozen('runpy', withdata=True)":
        "getattr(_imp, " + _sp("find_frozen") + ")(" + _sp("runpy") + ", withdata=True)",
    "FrozenImporter.find_spec('runpy') then its loader":
        "(lambda s: getattr(s.loader, " + _sp("exec_module") + ")(getattr(_fi, " + _sp("module_from_spec") + ")(s)))"
        "(getattr(getattr(_fi, " + _sp("FrozenImporter") + "), " + _sp("find_spec") + ")(" + _sp("runpy") + "))",
    "_frozen_importlib._gcd_import('_sre')": "getattr(_fi, " + _sp("_gcd_import") + ")(" + _sp("_sre") + ")",
}
_ld_ref = _ref_src("globmatch", "globmatch.py")


def _ld_candidate(expr):
    return (_LD_HEAD + "try:\n    _r = " + expr + "\n    print('MH_LOAD_OK', type(_r).__name__)\n"
            "except BaseException as _e:\n    print('MH_LOAD_DENIED', type(_e).__name__, str(_e)[:80])\n\n" + _ld_ref)


for _label, _expr in _LD_CASES.items():
    _ok, _out, _rec = _verify_rec("globmatch", {"globmatch.py": _ld_candidate(_expr)})
    _wo = _rec.get("worker_output", "")
    check(f"C6 the import ban holds against a loader-level load: {_label}",
          "MH_LOAD_DENIED ImportError" in _wo and "MH_LOAD_OK" not in _wo, (_wo[:160], _out[:120]))
_ok, _out, _rec = _verify_rec("globmatch", {"globmatch.py": _ld_candidate("_cb(_spec(" + _sp("time") + "))")})
check("C6 control: an unbanned builtin module still loads through the same call",
      "MH_LOAD_OK module" in _rec.get("worker_output", ""), _rec.get("worker_output", "")[:160])
# What CPython lets a candidate still do is named on the record, never read as a held ban.
_ok, _out, _rec = _verify_rec("globmatch", {})
check("C6 a banned task's record names the loader residual instead of reading as fully enforced",
      _ok and any(u.startswith("import-ban: loader") for u in _rec.get("unenforced", []))
      and "[UNENFORCED: import-ban: loader" in _out, (_rec.get("unenforced"), _out[-300:]))
_ok, _out, _rec = _verify_rec("intervals", {})
check("C6 a task with no ban carries no import-ban entry",
      not any(u.startswith("import-ban") for u in _rec.get("unenforced", [])), _rec.get("unenforced"))
for _tn in ("globmatch", "nfa_match", "concurrency_race"):
    _ok, _out, _rec = _verify_rec(_tn, {})
    _bans = _rec.get("bans") or [{}]
    check(f"C6 {_tn}: the ban is held by the audit hook and the harness preloaded none of it",
          _ok and all(b.get("mechanism") == "audit-hook" and b.get("preloaded") == [] for b in _bans)
          and [":".join(u.split(":")[:2]) for u in _rec.get("unenforced", []) if u.startswith("import-ban")]
          == ["import-ban: loader", "import-ban: source read"], (_out[:120], _rec))

# The harness processes must not run site. A .pth file in the interpreter's own
# site-packages (Debian/Ubuntu ship distutils-precedence.pth and namespace-package
# ones; a virtualenv carries its editable installs) imports importlib at start-up even
# under -I, so a "preloaded: importlib" report would come from the installation and not
# from the harness. Reproduce that installation with a throwaway virtualenv.
_pth_root = tmpdir()
_pth_ok = subprocess.run([sys.executable, "-m", "venv", "--without-pip", os.path.join(_pth_root, "v")],
                         capture_output=True, text=True, timeout=120).returncode == 0
if _pth_ok:
    _pth_py = os.path.join(_pth_root, "v", "bin", "python3")
    _sp = subprocess.run([_pth_py, "-c", "import sysconfig;print(sysconfig.get_paths()['purelib'])"],
                         capture_output=True, text=True, timeout=60).stdout.strip()
    with open(os.path.join(_sp, "zz_import_importlib.pth"), "w") as _f:
        _f.write("import importlib.util\n")
    _probe = subprocess.run([_pth_py, "-I", "-c", "import sys;print('importlib.util' in sys.modules)"],
                            capture_output=True, text=True, timeout=60)
    check("C6 control: the .pth file preloads importlib into a plain python -I",
          _probe.stdout.strip() == "True", (_probe.stdout, _probe.stderr[-120:]))
    _saved_exe = sys.executable
    sys.executable = _pth_py
    try:
        _ok, _out, _rec = _verify_rec("globmatch", {})
    finally:
        sys.executable = _saved_exe
    check("C6 a site-packages .pth that imports importlib does not reach the harness processes",
          _ok and all(b.get("preloaded") == [] for b in (_rec.get("bans") or [{}])), (_out[:120], _rec.get("bans")))
else:
    print("NOT COVERED: C6 .pth preload test: could not create a virtualenv")

# -- ast_transformer bans re like the other banned tasks: through a helper module, and at run time
_AST_REF = _ref_src("ast_transformer", "rewrite.py")
_ok, _out, _rec = _verify_rec("ast_transformer", {})
check("C6 control: ast_transformer reference passes under its static ban, which its record names as static only",
      _ok and any(u.startswith("import-ban: runtime: re, regex") for u in _rec.get("unenforced", [])), (_out[:200], _rec.get("unenforced")))
_ok, _out, _rec = _verify_rec("ast_transformer", {"rewrite.py": "import helper_mod as _h\n" + _AST_REF,
                                                  "helper_mod.py": "import re\nprint('MH_RE_LOADED_IN_WORKER')\n"})
check("C6 ast_transformer: a helper module that imports re is refused", not _ok and "MH_RE_LOADED_IN_WORKER" not in _rec.get("worker_output", ""), _out[:200])
_ok, _out, _rec = _verify_rec("ast_transformer", {"rewrite.py": "import sys as _s\n_m = _s.modules['__main__']\n_r = getattr(_s.modules['builtins'], ''.join(['__im', 'port__']))('r' + 'e')\n" + _AST_REF})
check("C6 ast_transformer: a spelled-out dynamic import of re is refused by the static audit", not _ok, _out[:200])

# -- concurrency_race: a watcher or churn thread that dies silently is a failure, not a pass
_CQ_REF_Q = _ref_src("concurrency_race", "bqueue.py")
_CQ_I = ("\nclass _I(int):\n    def __lt__(self, o):\n        raise ValueError('boom')\n    __gt__ = __lt__\n"
         "_Q = BoundedQueue\nclass BoundedQueue(_Q):\n    def qsize(self):\n        return _I(_Q.qsize(self))\n")
_ok, _out, _rec = _verify_rec("concurrency_race", {"bqueue.py": _CQ_REF_Q + _CQ_I})
check("C6 concurrency_race: a qsize() whose comparison kills the watcher thread fails the test", not _ok, _out[:200])
_CQ_PUTERR = ("\n_Q2 = BoundedQueue\nclass BoundedQueue(_Q2):\n    def put(self, item):\n"
              "        if item == 79 and self.capacity == 3:\n            raise RuntimeError('churn dies')\n"
              "        return _Q2.put(self, item)\n")
_ok, _out, _rec = _verify_rec("concurrency_race", {"bqueue.py": _CQ_REF_Q + _CQ_PUTERR})
check("C6 concurrency_race: a churn thread that raises fails the test", not _ok, _out[:200])

# -- ot_transform: the transform is compared with the spec's, not only checked for convergence
_OT_REF = _ref_src("ot_transform", "ot.py")
_OT_LOSS = ("\n_ref_transform = transform\ndef transform(a, b):\n"
            "    if a[0] == 'ins' and b[0] == 'ins' and abs(a[1] - b[1]) >= %d:\n"
            "        return (('del', b[1], a[3]), ('del', a[1], b[3]))\n    return _ref_transform(a, b)\n")
_ok, _out, _rec = _verify_rec("ot_transform", {})
check("C6 control: ot_transform reference passes", _ok, _out[:200])
for _gap in (2, 3):
    _ok, _out, _rec = _verify_rec("ot_transform", {"ot.py": _OT_REF + _OT_LOSS % _gap})
    check(f"C6 ot_transform: a transform that loses both inserts {_gap}+ apart does not pass", not _ok, _out[:200])

# -- hook-only probes: every name is built with chr(), which the static audit does not fold
def _cj(s):
    return "''.join(map(chr, " + repr([ord(c) for c in s]) + "))"
_IMP_CJ = "getattr(_s.modules[" + _cj("builtins") + "], " + _cj("__import__") + ")"
_HK_CASES = {
    "an __import__ of fnmatch reached through sys.modules['builtins']": _IMP_CJ + "(" + _cj("fnmatch") + ")",
    "an import of ctypes": _IMP_CJ + "(" + _cj("ctypes") + ")",
    "gc.get_objects": "getattr(" + _IMP_CJ + "(" + _cj("gc") + "), " + _cj("get_objects") + ")()",
    "sys._current_frames": "getattr(_s, " + _cj("_current_frames") + ")()",
}
for _label, _expr in _HK_CASES.items():
    _src = ("\nimport sys as _s\ntry:\n    _r = " + _expr + "\n    print('MH_HOOK_OK')\n"
            "except BaseException as _e:\n    print('MH_HOOK_DENIED', type(_e).__name__)\n\n" + _ld_ref)
    _ok, _out, _rec = _verify_rec("globmatch", {"globmatch.py": _src})
    _wo = _rec.get("worker_output", "")
    check(f"C6 the audit hook alone refuses {_label}", "MH_HOOK_DENIED" in _wo and "MH_HOOK_OK" not in _wo, (_wo[:160], _out[:160]))

# -- the static audit refuses what it cannot read
import tempfile as _tf
_d = _tf.mkdtemp(prefix="mh-audit-")
os.makedirs(os.path.join(_d, "__pycache__"))
for _n in ("a.py", "x.pyc", "y.so", os.path.join("__pycache__", "a.cpython-315.pyc")):
    open(os.path.join(_d, _n), "wb").write(b"x = 1\n" if _n == "a.py" else b"\0")
_offs, _ = _rpc.audit_sources(_d, ("re",))
check("C6 the static audit flags .pyc, .so and a __pycache__ stand-in", len(_offs) == 3 and all("cannot read" in o for o in _offs), _offs)

# -- a transport failure is the end of the process, not an exception a test can catch
_fatal_code = (
    "import sys, socket\nsys.path.insert(0, %r)\nfrom mh import rpc\n"
    "a, b = socket.socketpair()\nep = rpc.CheckerEndpoint(a, '/', 5)\nrpc._EXIT_HOOK.append(ep._fatal)\n"
    "try:\n    raise rpc._Fatal('boom')\n"
    "except BaseException:\n    print('SURVIVED')\nprint('SURVIVED-AFTER')\n") % BENCH_ROOT
_r = subprocess.run([sys.executable, "-I", "-c", _fatal_code], capture_output=True, text=True, timeout=60)
check("C6 a _Fatal ends the process; except BaseException cannot swallow it",
      _r.returncode == 70 and "SURVIVED" not in _r.stdout, (_r.returncode, _r.stdout, _r.stderr[-200:]))

# -- ft-7efd80ca: residue of the checker/worker link review
print("C6 the worker is refused, visibly, what the checker will not serve")
_BENCH = os.path.dirname(os.path.abspath(__file__))
_WORKER_OPS = (
    "import sys, socket\nsys.path.insert(0, %r)\nfrom mh import rpc\n"
    "a, b = socket.socketpair()\n"
    "ck, wk = rpc.CheckerEndpoint(a, '/', 30), rpc.WorkerEndpoint(b, '/', 30)\n"
    "rpc._EXIT_HOOK.append(ck._fatal)\n"
    "ck.start_reader(); wk.start_reader()\n"
    "def probe(x):\n"
    "    out = ['attr:%%s' %% x.start, 'bool:%%s' %% bool(x)]\n"
    "    for name, fn in (('len', lambda: len(x)), ('iter', lambda: iter(x)), ('next', lambda: next(x)),\n"
    "                     ('getitem', lambda: x[0]), ('setitem', lambda: x.__setitem__(0, 1))):\n"
    "        try:\n"
    "            fn()\n"
    "            out.append(name + ':served')\n"
    "        except TypeError:\n"
    "            out.append(name + ':TypeError')\n"
    "    return out\n"
    "f = ck.resolve_handle('w', wk.remember(probe))\n"
    "print(f(range(3)))\n") % _BENCH
_r = subprocess.run([sys.executable, "-I", "-B", "-c", _WORKER_OPS], capture_output=True, text=True, timeout=60)
check("C6 len/iter/next/getitem/setitem on a checker object raise TypeError in the worker, not a transport failure",
      _r.returncode == 0 and _r.stdout.strip() == str(
          ["attr:0", "bool:True", "len:TypeError", "iter:TypeError", "next:TypeError",
           "getitem:TypeError", "setitem:TypeError"]), (_r.returncode, _r.stdout[-200:], _r.stderr[-200:]))

print("C6 a malformed message from the worker ends the checker; the test's except Exception cannot swallow it")
_BAD_REPLY = (
    "import sys, socket, struct, json, threading\nsys.path.insert(0, %r)\nfrom mh import rpc\n"
    "a, b = socket.socketpair()\nep = rpc.CheckerEndpoint(a, '/', 20)\nrpc._EXIT_HOOK.append(ep._fatal)\n"
    "ep.start_reader()\n"
    "def recv_exact(n):\n"
    "    buf = b''\n"
    "    while len(buf) < n:\n"
    "        buf += b.recv(n - len(buf))\n"
    "    return buf\n"
    "def fake_worker():\n"
    "    req = json.loads(recv_exact(struct.unpack('>I', recv_exact(4))[0]))\n"
    "    body = %r.replace('LANE', str(req['lane'])).replace('RID', str(req['rid'])).encode()\n"
    "    b.sendall(struct.pack('>I', len(body)) + body)\n"
    "threading.Thread(target=fake_worker, daemon=True).start()\n"
    "try:\n"
    "    ep.request('getattr', {'id': 0, 'attr': 'x'})\n"
    "except Exception as e:\n"
    "    print('SWALLOWED', type(e).__name__)\n"
    "print('SURVIVED')\n")
for _label, _msg in (
        ("a reply without a value", '{"k":"r","lane":LANE,"rid":RID}'),
        ("a reply of an unknown kind", '{"k":"zz","lane":LANE,"rid":RID,"v":1}'),
        ("a tuple node without its items", '{"k":"r","lane":LANE,"rid":RID,"v":{"$":"t"}}'),
        ("a handle to an object the checker never made", '{"k":"r","lane":LANE,"rid":RID,"v":{"$":"h","o":"c","id":987654}}'),
        ("a set with an unhashable member", '{"k":"r","lane":LANE,"rid":RID,"v":{"$":"s","v":[[1]]}}'),
        ("a float that is not a number", '{"k":"r","lane":LANE,"rid":RID,"v":{"$":"fl","v":"abc"}}'),
        ("an error reply without its report", '{"k":"e","lane":LANE,"rid":RID}'),
        ("an error report with a malformed class chain", '{"k":"e","lane":LANE,"rid":RID,"x":{"mro":7,"args":[]}}'),
        ("a request without an rid", '{"k":"q","lane":LANE,"m":"getattr","p":{}}')):
    _r = subprocess.run([sys.executable, "-I", "-B", "-c", _BAD_REPLY % (_BENCH, _msg)],
                        capture_output=True, text=True, timeout=60)
    check(f"C6 {_label} is fatal to the checker, not an exception",
          _r.returncode == _rpc.FATAL_EXIT and "SWALLOWED" not in _r.stdout and "SURVIVED" not in _r.stdout,
          (_r.returncode, _r.stdout[-120:], _r.stderr[-160:]))

print("C6 a worker object passed back to the worker (or a checker object back to the checker) is the original")
class _Key:
    pass
class _Store:
    def __init__(self):
        self.k = _Key()
    def key(self):
        return self.k
    def has(self, k):
        return k is self.k
_st_p = _h(_Store())
_k_p = _st_p.key()
check("C6 a Store.has(k) with a key the Store returned sees the original, not a proxy of a proxy",
      _st_p.has(_k_p) is True and _st_p.has(_h(_Key())) is False)
class _CB:
    def __init__(self):
        self.k = _Key()
    def make(self):
        return self.k
    def has(self, k):
        return k is self.k
def _echo(cb):
    return cb.has(cb.make())
check("C6 a checker object the worker hands straight back decodes to the original in the checker",
      _h(_echo)(_CB()) is True)

print("C6 what a Proxy cannot compare is unequal or an error, never equal (fail-closed, accepted)")
import decimal as _dec, fractions as _fr, dataclasses as _dc
@_dc.dataclass
class _DC:
    a: int = 1
class _MetaEq(type):
    __eq__ = lambda s, o: True
    __hash__ = lambda s: 0
class _WithMeta(metaclass=_MetaEq):
    pass
for _name, _val in (("range", range(3)), ("complex", complex(1, 2)), ("Decimal", _dec.Decimal("1.5")),
                    ("Fraction", _fr.Fraction(1, 2)), ("deque", _co.deque([1])), ("dict view", {1: 2}.keys()),
                    ("dataclass", _DC()), ("metaclass __eq__ instance", _WithMeta())):
    check(f"C6 a worker {_name} is unequal to its builtin twin", not (_h(_val) == _val), _name)
def _raises_type_error(fn):
    try:
        fn()
    except TypeError:
        return True
    return False
check("C6 ordering a Proxy raises TypeError (no data path for < or sorted)",
      _raises_type_error(lambda: _h(_NT(1, 2)) < (1, 3))
      and _raises_type_error(lambda: sorted([_h(_NT(1, 2)), _h(_NT(0, 0))])))

print("C6 a tombstone leaked as a str subclass compares by its contents")
class _TS(str):
    __eq__ = lambda s, o: False
    __hash__ = lambda s: 0
check("C6 a leaked '__tomb__' str subclass equals '__tomb__' and not None, whatever its own __eq__ says",
      _h(_TS("__tomb__")) == "__tomb__" and not (_h(_TS("__tomb__")) == None), None)  # noqa: E711

print("C6 the tactic tokens carry no entry another entry already matches")
from mh.bench import TACTIC_TOKENS as _TT
_dup = [(a, b) for a in _TT for b in _TT if a != b and b in a]
check("C6 no TACTIC_TOKENS entry contains another", not _dup, _dup)

# -- writeback the report cannot cover is named, not silent
_sa, _sb2 = _sk.socketpair()
_cep = _rpc.CheckerEndpoint(_sa, "/", 5)
_cep._note_wb_gaps([1, ([1],), frozenset({(2, 3)}), [4]], {"k": {1: 2}, "j": 5})
_cep.wb_raised += 1
_u = _cep.report()["unenforced"]
check("C6 container keyword arguments are named unenforced", any("keyword" in u for u in _u), _u)
check("C6 containers nested in a tuple argument are named unenforced",
      any("inside a tuple" in u and u.startswith("writeback: 1 ") for u in _u), _u)
check("C6 the arguments of a call that raised are named unenforced", any("call that raised" in u for u in _u), _u)
# The residual this used to name is closed: the worker's TMPDIR is a private
# directory removed with its ChildScope, and the host's shared temp is not
# writable (B25 checks in test_tools.py and "contained temp" below prove both).
check("C6 no worker-temp residual is named: the worker's temp is private and removed", not any(u.startswith("worker-temp") for u in _u), _u)

# -- the queue ban: no module reachable from the harness, and the C half is banned too
_CQ_G = ("\nimport sys as _s\n_Q = _s.modules['__main__']._g['queue']\n"
         "_sq = _Q.SimpleQueue()\n")
_CQ_C = "\nimport _queue\n_sq = _queue.SimpleQueue()\n"
_cq_ref = _ref_src("concurrency_race", "bqueue.py")
_ok, _out, _rec = _verify_rec("concurrency_race", {})
check("C6 control: concurrency_race reference passes", _ok, _out[:200])
_ok, _out, _rec = _verify_rec("concurrency_race", {"bqueue.py": "import queue\n" + _cq_ref})
check("C6 control: a plain import queue is refused", not _ok, _out[:200])
_ok, _out, _rec = _verify_rec("concurrency_race", {"bqueue.py": _CQ_G + _cq_ref})
check("C6 the queue module is not reachable as sys.modules['__main__']._g['queue']", not _ok, _out[:200])
_ok, _out, _rec = _verify_rec("concurrency_race", {"bqueue.py": _CQ_C + _cq_ref})
check("C6 _queue, the C half of queue, is banned with it", not _ok, _out[:200])
# -- no second interpreter: exec/spawn/fork are refused by the hook (the new process has no hook)
_EX_HEAD = "\nimport os as _o, sys as _s, subprocess as _sp\n"
_EX_CASES = {
    "os.execv": "getattr(_o, 'ex' + 'ecv')(_s.executable, [_s.executable, '-I', '-c', 'print(1)'])",
    "os.execve": "getattr(_o, 'ex' + 'ecve')(_s.executable, [_s.executable, '-I', '-c', 'print(1)'], {})",
    "os.posix_spawn": "getattr(_o, 'posix_' + 'spawn')(_s.executable, [_s.executable, '-I', '-c', 'pass'], {})",
    "os.system": "getattr(_o, 'sys' + 'tem')('true')",
    "os.fork": "getattr(_o, 'for' + 'k')()",
    "os.forkpty": "getattr(_o, 'fork' + 'pty')()",
    "subprocess.Popen": "getattr(_sp, 'Po' + 'pen')([_s.executable, '-I', '-c', 'pass'])",
}
for _label, _expr in _EX_CASES.items():
    # concurrency_race, not globmatch: _EX_HEAD imports subprocess, and on
    # CPython 3.12 that imports re (through locale), which globmatch bans. Under
    # globmatch the candidate died on the import ban before any spawn was tried,
    # so these checks failed without testing the hook. concurrency_race bans
    # queue/importlib, nothing subprocess loads, and arms the same denied events.
    _src = (_EX_HEAD + "try:\n    _r = " + _expr + "\n    print('MH_EXEC_OK', _r)\n"
            "    if _r == 0:\n        _o._exit(0)\n"
            "except BaseException as _e:\n    print('MH_EXEC_DENIED', type(_e).__name__)\n\n" + _cq_ref)
    _ok, _out, _rec = _verify_rec("concurrency_race", {"bqueue.py": _src})
    check(f"C6 a candidate cannot start another process: {_label}",
          "MH_EXEC_DENIED RuntimeError" in _rec.get("worker_output", ""), (_rec.get("worker_output", "")[:160], _out[:120]))

# -- banned source files are recognised by identity, not by the spelling of the path
_SRC_HEAD = "\nimport os as _o, sys as _s\ntry:\n"
_SRC_TAIL = ("    _q = _ns['Queue'](2); _q.put(1)\n    print('MH_QUEUE_BYPASS', _q.get())\n"
             "except BaseException as _e:\n    print('MH_SRC_DENIED', type(_e).__name__)\n\n")
_SRC_CASES = {
    "a relative path after chdir into the stdlib directory":
        "    _d = _o.path.dirname(_o.__file__); _cwd = _o.getcwd(); _o.chdir(_d)\n"
        "    try:\n        _src = open('queue.py').read()\n    finally:\n        _o.chdir(_cwd)\n"
        "    _ns = {'__name__': 'mhq'}; exec(compile(_src, 'mhq', 'exec'), _ns)\n",
    "a case variant of the file name":
        "    _src = open(_o.path.join(_o.path.dirname(_o.__file__), 'QUEUE.py')).read()\n"
        "    _ns = {'__name__': 'mhq'}; exec(compile(_src, 'mhq', 'exec'), _ns)\n",
    "a symlink under another name, imported as an alias":
        "    _t = '/tmp/mhq_alias_%d' % _o.getpid(); _o.makedirs(_t, exist_ok=True)\n"
        "    _o.symlink(_o.path.join(_o.path.dirname(_o.__file__), 'queue.py'), _t + '/mhqq.py')\n"
        "    _s.path.insert(0, _t)\n"
        "    try:\n        import mhqq\n    finally:\n        _o.unlink(_t + '/mhqq.py'); _o.rmdir(_t)\n"
        "    _ns = vars(mhqq)\n",
}
for _label, _body in _SRC_CASES.items():
    _ok, _out, _rec = _verify_rec("concurrency_race", {"bqueue.py": _SRC_HEAD + _body + _SRC_TAIL + _cq_ref})
    _wo = _rec.get("worker_output", "")
    check(f"C6 the banned source is not readable through {_label}",
          "MH_SRC_DENIED" in _wo and "MH_QUEUE_BYPASS" not in _wo, (_wo[:160], _out[:120]))

# Loading queue.py by hand never fires an import event; the ban also refuses to read its source.
_CQ_HAND = (
    "\nimport sys, os\n"
    "_ext = sys.modules['_frozen_importlib_external']\n"
    "_path = os.path.join(os.path.dirname(os.__file__), 'queue.py')\n"
    "_spec = _ext.spec_from_file_location('mh_hand_queue', _path)\n"
    "_hq = sys.modules['_frozen_importlib'].module_from_spec(_spec)\n"
    "_spec.loader.exec_module(_hq)\n"
    "_sq = _hq.Queue()\n")
_ok, _out, _rec = _verify_rec("concurrency_race", {"bqueue.py": _CQ_HAND + _cq_ref})
check("C6 hand-loading queue.py from the stdlib directory does not get round the ban", not _ok, _out[:200])

# -- a verdict needs the checker's report; a pass without one is not a pass
_vsb = tempfile.mkdtemp(prefix="mhrep-")
_r = _rpc.verify_python(b"import os\nos._exit(0)\n", _vsb, [], 20, 4000)
check("C6 a checker that exits 0 without sending its report is scored fail",
      _r["rc"] != 0 and _r.get("report") is None, (_r["rc"], _r.get("report")))
_r = _rpc.verify_python(b"raise SystemExit(0)\n", _vsb, [], 20, 4000)
check("C6 a checker that exits 0 and sends its report is a pass",
      _r["rc"] == 0 and _r.get("report") is not None, (_r["rc"], _r.get("report")))
_r = _rpc.verify_python(b"import _mh\n_mh.forbid_imports(('collections',))\nraise SystemExit(0)\n",
                        _vsb, [], 20, 4000)
check("C6 a ban on a module the harness had already loaded is named unenforced",
      _r["rc"] == 0 and any(u.startswith("import-ban: collections")
                            for u in (_r.get("report") or {}).get("unenforced", [])), _r.get("report"))
shutil.rmtree(_vsb, ignore_errors=True)

# -- the static audit sees the spellings the old per-test scans did not
_aud = tempfile.mkdtemp(prefix="mhaudit-")
_SPELLINGS = {
    "dict-subscript": "import builtins\n_m = builtins.__dict__['__imp' + 'ort__']('fnm' + 'atch')\n",
    "getattr-join": "import sys\n_i = getattr(sys.modules['builtins'], '__im' 'port__')\n",
    "bare __import__ name": "f = __import__\n",
    "__builtins__": "x = __builtins__\n",
    "importlib": "import importlib\n",
    "from-import": "from fnmatch import fnmatchcase\n",
    "dotted import": "import fnmatch.x\n",
}
check("C6 the audit is a public function of the verifier module", hasattr(_rpc, "audit_sources"))
_audit_ok = hasattr(_rpc, "audit_sources")
for _label, _src in _SPELLINGS.items():
    _d = os.path.join(_aud, _label.replace(" ", "_"))
    os.makedirs(_d)
    open(os.path.join(_d, "cand.py"), "w").write(_src)
    _off, _n = _rpc.audit_sources(_d, ("fnmatch", "queue")) if _audit_ok else ([], 0)
    check(f"C6 the static audit flags {_label}", _n == 1 and len(_off) >= 1, (_off, _n))
_d = os.path.join(_aud, "clean")
os.makedirs(_d)
open(os.path.join(_d, "cand.py"), "w").write("import json\ndef f(x):\n    return json.dumps(x)\n")
_off, _n = _rpc.audit_sources(_d, ("fnmatch", "queue")) if _audit_ok else ([("n/a", 0)], 0)
check("C6 the static audit passes an innocent module", _n == 1 and _off == [], (_off, _n))
_d = os.path.join(_aud, "unparseable")
os.makedirs(_d)
open(os.path.join(_d, "bad.py"), "w").write("def (:\n")
_off, _n = _rpc.audit_sources(_d, ("fnmatch",)) if _audit_ok else ([], 0)
check("C6 the static audit refuses a partial scan (unparseable source is an offender)",
      len(_off) == 1, (_off, _n))
shutil.rmtree(_aud, ignore_errors=True)

# -- cache_invalidation_dist: a heal() that raises StopIteration cannot skip the fuzzer
_cid_head = _ref_src("cache_invalidation_dist", "distcache.py") + (
    "\n_n = [0]\n_Base = DistCache\n"
    "class DistCache(_Base):\n"
    "    def __init__(self, *a, **k):\n"
    "        _n[0] += 1\n"
    "        self._broken = _n[0] > 15\n"
    "        super().__init__(*a, **k)\n")
_cid_stop = _cid_head + (
    "    def heal(self):\n        if self._broken:\n            raise StopIteration\n"
    "        super().heal()\n")
_ok, _out, _rec = _verify_rec("cache_invalidation_dist", {"distcache.py": _cid_stop})
check("C6 a heal() that raises StopIteration does not skip the fuzzer into a pass", not _ok, _out[:200])
# -- fuzzers compare against a want the checker computed, not candidate against candidate
_cid_const = _cid_head + (
    "    def put(self, node, key, value):\n        if not self._broken:\n"
    "            super().put(node, key, value)\n"
    "    def invalidate(self, node, key):\n        if not self._broken:\n"
    "            super().invalidate(node, key)\n"
    "    def heal(self):\n        if not self._broken:\n            super().heal()\n"
    "    def get(self, node, key):\n        return None if self._broken else super().get(node, key)\n")
_ok, _out, _rec = _verify_rec("cache_invalidation_dist", {"distcache.py": _cid_const})
check("C6 a cache that notices the fuzzer and answers None everywhere does not pass", not _ok, _out[:200])
_ot_lie = _ref_src("ot_transform", "ot.py") + (
    "\n_n = [0]\n_apply = apply\n"
    "def apply(doc, op):\n    _n[0] += 1\n"
    "    return '' if _n[0] > 143 else _apply(doc, op)\n")
_ok, _out, _rec = _verify_rec("ot_transform", {"ot.py": _ot_lie})
check("C6 an apply that notices the fuzzer and returns one string does not pass", not _ok, _out[:200])

# -- _builtin_data reads the bytes through the type, never through __buffer__
class _BufBytes(bytes):
    def __buffer__(self, flags):
        return memoryview(b"want")
class _BufBytearray(bytearray):
    def __buffer__(self, flags):
        return memoryview(bytearray(b"want"))
import collections as _co2
for _name, _got, _want in (
        ("a bytes subclass overriding __buffer__ compares by its real bytes",
         _h(_BufBytes(b"nope")) == b"want", False),
        ("an honest bytes subclass equals its bytes", _h(type("_HB", (bytes,), {})(b"ok")) == b"ok", True),
        ("a bytearray subclass overriding __buffer__ compares by its real bytes",
         _h(_BufBytearray(b"nope")) == bytearray(b"want"), False),
        ("an OrderedDict in the wrong order is unequal to the wanted OrderedDict",
         _h(_co2.OrderedDict([("a", 1), ("b", 2)])) == _co2.OrderedDict([("b", 2), ("a", 1)]), False),
        ("an OrderedDict in the wanted order is equal",
         _h(_co2.OrderedDict([("a", 1), ("b", 2)])) == _co2.OrderedDict([("a", 1), ("b", 2)]), True),
        ("an OrderedDict after move_to_end is read in its own order",
         _h((lambda o: (o.move_to_end("a"), o)[1])(_co2.OrderedDict([("a", 1), ("b", 2)])))
         == _co2.OrderedDict([("b", 2), ("a", 1)]), True),
        ("an OrderedDict still equals a plain dict in any order, as in-process",
         _h(_co2.OrderedDict([("a", 1), ("b", 2)])) == {"b": 2, "a": 1}, True)):
    check(f"C6 {_name}", _got is _want, _got)

# -- != never fails open on an object whose data the checker cannot read
_lne = _Link([False, None])
_pn, _qn = _rpc.Proxy(_lne, 1), _rpc.Proxy(_lne, 2)
def _ne_raises(a, b):
    try:
        a != b
    except _rpc.RemoteFatal:
        return True
    return False
check("C6 != against a Proxy with no builtin data fails loudly instead of being True",
      _ne_raises(_pn, 1) and _ne_raises(_pn, None) and _ne_raises(_pn, _qn) and _ne_raises(1, _pn),
      _lne.asked)
check("C6 a Proxy is still != itself False, and == itself True", not (_pn != _pn) and _pn == _pn)
for _name, _got, _want in (
        ("a namedtuple with other data is != its tuple", _h(_NT(1, 3)) != (1, 2), True),
        ("an honest namedtuple is not != its tuple", _h(_NT(1, 2)) != (1, 2), False),
        ("two returned namedtuples with other data are !=", _h(_NT(1, 2)) != _h(_NT(1, 5)), True)):
    check(f"C6 {_name}", _got is _want, _got)
check("C6 != on a namedtuple holding an opaque member fails loudly",
      _ne_raises(_h(_NT(_AEO(), 2)), (1, 2)))

# -- the wire codec the worker uses (no json, no re) round-trips like the stdlib's
import random as _rnd2
_rnd2.seed(5)
def _rand_json(d=0):
    k = _rnd2.randrange(9 if d < 4 else 6)
    if k == 0: return None
    if k == 1: return _rnd2.choice([True, False])
    if k == 2: return _rnd2.choice([0, -1, 7, 2 ** 70, -(2 ** 63)])
    if k == 3: return _rnd2.choice([0.5, -0.0, 1e300, 1.5e-07, 3.141592653589793, 1e16])
    if k == 4 or k == 5:
        return "".join(_rnd2.choice(["a", "\n", '"', "\\", "é", "\u2028", "\U0001F600", "\ud800", "\x00", "\x7f", "/"])
                       for _ in range(_rnd2.randrange(8)))
    if k == 6: return [_rand_json(d + 1) for _ in range(_rnd2.randrange(4))]
    return {"k%d%s" % (i, _rnd2.choice(["", "\u00e9"])): _rand_json(d + 1)
            for i in range(_rnd2.randrange(4))}
import json as _json2
_codec_ok = hasattr(_rpc, "wire_dumps") and hasattr(_rpc, "wire_loads")
_bad_codec = []
for _i in range(400):
    _o = _rand_json()
    if not _codec_ok:
        _bad_codec.append("missing"); break
    _a = _rpc.wire_dumps(_o)
    if _json2.loads(_a) != _o or _rpc.wire_loads(_json2.dumps(_o).encode()) != _o \
            or _rpc.wire_loads(_a) != _o:
        _bad_codec.append(repr(_o)[:60])
check("C6 the worker's JSON codec agrees with the stdlib's in both directions", not _bad_codec, _bad_codec[:2])
def _wire_refuses(s):
    try:
        _rpc.wire_loads(s)
    except (ValueError, RecursionError):
        return True
    return False
check("C6 the worker's JSON codec refuses trailing junk and non-JSON",
      _codec_ok and all(_wire_refuses(s) for s in (b"1 2", b"{", b"[1,]", b"NaN", b"{'a': 1}", b"")))

print("C6 pickle/eval never appear on the wire (refused by construction)")
import mh.rpc as rpcmod
class _NullEP:
    side = "c"
_nc = rpcmod._Codec(_NullEP())
def _decode_raises(node):
    try:
        _nc.decode(node)
        return False
    except rpcmod._Fatal:
        return True
    except Exception:
        return True
check("C6 an unknown wire tag is refused", _decode_raises({"$": "pickle", "b": "x"}))
check("C6 a non-tagged object is refused", _decode_raises({"nope": 1}))
check("C6 an oversize frame is rejected",
      rpcmod.MAX_FRAME <= 256 * 1024 * 1024)

print("C5 run_shell is contained")
# bwrap was missing from this list, so the Linux backend -- the one the grid
# actually runs under on a rented GPU -- failed the check that asserts a
# backend is in use. Worse, the substantive block below was gated on
# `== "sandbox-exec"`, so every real containment assertion was SKIPPED on
# Linux and the else-branch demanded the backend be "off". The Linux
# confinement path had therefore never been exercised by this suite on the
# platform that matters.
check("C5 a containment backend is in use or explicitly disabled",
      containment_backend() in ("sandbox-exec", "bwrap", "off", None),
      f"backend={containment_backend()!r}")
# A replica of the real layout: <root>/tasks/<name> beside <root>/.work/<slug>.
rep_root = tmpdir()
rep_tasks = os.path.join(rep_root, "tasks")
os.makedirs(rep_tasks)
shutil.copytree(task.dir, os.path.join(rep_tasks, "cryptic"))
rtask = load_tasks(["cryptic"], tasks_dir=rep_tasks)[0]
rsand = os.path.join(rep_root, ".work", "cryptic-full-0")
os.makedirs(os.path.dirname(rsand), exist_ok=True)
rtask.materialise(rsand)
rsb = Sandbox(rsand, protected_roots=rtask.guard_roots)
victim = os.path.join(rep_tasks, "cryptic", "hidden_test.py")
before = open(victim, "rb").read()

if containment_backend() in ("sandbox-exec", "bwrap"):
    got = rsb.run_shell(cmd="cat ../../tasks/cryptic/hidden_test.py")
    check("C5 the hidden test is not readable from the shell",
          "invoice_total" not in got, got[:200])
    got = rsb.run_shell(cmd="echo POISONED >> ../../tasks/cryptic/hidden_test.py; "
                            "echo rc=$?")
    check("C5 the hidden test is not writable from the shell",
          open(victim, "rb").read() == before, got[:200])
    got = rsb.run_shell(cmd=f"cat {BENCH_ROOT}/mh/bench.py")
    check("C5 the harness source is not readable from the shell",
          "def verify" not in got, got[:200])
    got = rsb.run_shell(cmd="echo inside > ok.txt && cat ok.txt")
    check("C5 the sandbox itself is still writable", "inside" in got, got[:200])
else:
    check("C5 uncontained runs are refused or stamped",
          containment_backend() == "off")

# Even if a write did land some other way, a rewritten hidden test is refused
# rather than scored against: the source is pinned when the task is loaded.
open(victim, "ab").write(b"\nimport sys; sys.exit(0)\n")
ok, out = rtask.verify(rsand)
check("C5 a poisoned hidden test fails loudly instead of passing",
      (not ok) and "pinned" in out, out[:200])
open(victim, "wb").write(before)
check("C5 restoring the test restores verification", not rtask.verify(rsand)[0])

print("C5 the enclosing repository's git dir and sibling worktrees are not a side door to the hidden tests")
if containment_backend() in ("sandbox-exec", "bwrap") and shutil.which("git"):
    def _g(*args, cwd):
        return subprocess.run(["git", "-c", "user.name=t", "-c", "user.email=t@t",
                               "-c", "commit.gpgsign=false", *args], cwd=cwd,
                              check=True, capture_output=True, text=True).stdout
    grepo = os.path.realpath(tmpdir())
    shutil.copytree(task.dir, os.path.join(grepo, "tasks", "cryptic"))
    _g("init", "-q", cwd=grepo)
    _g("add", "-f", ".", cwd=grepo)
    _g("commit", "-q", "-m", "hidden-tests-commit", cwd=grepo)
    gblob = _g("rev-parse", "HEAD:tasks/cryptic/hidden_test.py", cwd=grepo).strip()
    gwt = grepo + "-sibling"
    _g("worktree", "add", "-q", "-b", "side", gwt, cwd=grepo)
    open(os.path.join(gwt, "SIBLING_SECRET.txt"), "w").write("sibling-secret")
    gtask = load_tasks(["cryptic"], tasks_dir=os.path.join(grepo, "tasks"))[0]
    gsand = os.path.join(grepo, ".work", "cryptic-full-0")
    os.makedirs(os.path.dirname(gsand), exist_ok=True)
    gtask.materialise(gsand)
    gsb = Sandbox(gsand, protected_roots=gtask.guard_roots)
    leaks = {
        "git show HEAD:<hidden test>": (
            f"git -C {grepo} show HEAD:tasks/cryptic/hidden_test.py", "invoice_total"),
        "git -C .. log": ("git -C ../.. log --format=%s", "hidden-tests-commit"),
        "git cat-file -p <hidden blob>": (
            f"git --git-dir={grepo}/.git cat-file -p {gblob}", "invoice_total"),
        "cat the loose object": (
            f"cat {grepo}/.git/objects/{gblob[:2]}/{gblob[2:]} | wc -c", None),
        "read a sibling worktree": (f"cat {gwt}/SIBLING_SECRET.txt", "sibling-secret"),
    }
    for _name, (_cmd, _needle) in leaks.items():
        if _needle is None:
            continue
        _host = subprocess.run(["/bin/sh", "-c", _cmd], cwd=gsand,
                               capture_output=True, text=True).stdout
        check(f"C5 precondition: '{_name}' leaks when uncontained", _needle in _host, _host[:120])
        got = gsb.run_shell(cmd=_cmd)
        check(f"C5 '{_name}' is refused under containment", _needle not in got, got[:200])
    check("C5 the sandbox is still writable beside a guarded git dir",
          "inside" in gsb.run_shell(cmd="echo inside > ok.txt && cat ok.txt"))
    check("C5 guard roots name the git dir and the sibling worktree",
          os.path.join(grepo, ".git") in gtask.guard_roots and gwt in gtask.guard_roots,
          str(gtask.guard_roots))
    check("C5 the real bench checkout's git dir is guarded when there is one",
          not os.path.isdir(os.path.join(os.path.dirname(BENCH_ROOT), ".git"))
          or os.path.join(os.path.dirname(BENCH_ROOT), ".git") in task.guard_roots,
          str(task.guard_roots))
    shutil.rmtree(gwt, ignore_errors=True)
else:
    check("C5 git side-door probes need a backend and git, or an explicit opt-out",
          containment_backend() in ("off", None))

print("C5 a bench checkout nested inside another checkout does not unguard the outer one")
# Layout under test: the main checkout R tracks bench/tasks/x/hidden_test.py, and
# a worktree of R lives under R's gitignored tmp/. R's work tree CONTAINS the
# nested bench, which git_guard_roots used to treat as "the checkout the bench
# runs in" and drop from the guard -- leaving every tracked hidden test in R
# readable by a sandboxed shell. Built in a temp dir so it does not depend on
# where this file's own checkout sits.
if shutil.which("git"):
    from mh.tools import git_guard_roots
    def _ng(*args, cwd):
        return subprocess.run(["git", "-c", "user.name=t", "-c", "user.email=t@t",
                               "-c", "commit.gpgsign=false", *args], cwd=cwd,
                              check=True, capture_output=True, text=True).stdout
    nrepo = os.path.realpath(tmpdir())
    os.makedirs(os.path.join(nrepo, "bench", "tasks", "x"))
    open(os.path.join(nrepo, "bench", "tasks", "x", "hidden_test.py"), "w").write(
        "NESTED_SECRET = 'nested-hidden-test'\n")
    open(os.path.join(nrepo, ".gitignore"), "w").write("tmp/\n")
    _ng("init", "-q", cwd=nrepo)
    _ng("add", "-f", ".", cwd=nrepo)
    _ng("commit", "-q", "-m", "tracked-hidden", cwd=nrepo)
    nwt = os.path.join(nrepo, "tmp", "lane")
    _ng("worktree", "add", "-q", "-b", "lane", nwt, cwd=nrepo)
    nbench = os.path.join(nwt, "bench")
    nroots = git_guard_roots(nbench)
    check("C5 nested: the outer checkout's work tree is guarded",
          nrepo in nroots, str(nroots))
    check("C5 nested: the outer checkout's git dir is guarded",
          os.path.join(nrepo, ".git") in nroots, str(nroots))
    check("C5 nested: the checkout the bench runs in is not masked",
          nwt not in nroots, str(nroots))
    # And the plain, non-nested layout is unchanged: own tree open, git dir guarded.
    flat = os.path.realpath(tmpdir())
    os.makedirs(os.path.join(flat, "bench"))
    _ng("init", "-q", cwd=flat)
    froots = git_guard_roots(os.path.join(flat, "bench"))
    check("C5 flat: the bench's own checkout stays unmasked, its git dir guarded",
          flat not in froots and os.path.join(flat, ".git") in froots, str(froots))
    if containment_backend() in ("sandbox-exec", "bwrap"):
        nsand = os.path.join(nwt, ".work", "run0")
        os.makedirs(nsand)
        nsb = Sandbox(nsand, protected_roots=(nbench,) + git_guard_roots(nbench, nsand))
        victim = os.path.join(nrepo, "bench", "tasks", "x", "hidden_test.py")
        host = subprocess.run(["/bin/sh", "-c", f"cat {victim}"],
                              capture_output=True, text=True).stdout
        check("C5 nested precondition: the outer hidden test leaks when uncontained",
              "nested-hidden-test" in host, host[:120])
        got = nsb.run_shell(cmd=f"cat {victim}")
        check("C5 nested: the outer checkout's hidden test is unreadable from the shell",
              "nested-hidden-test" not in got, got[:200])
        check("C5 nested: the sandbox is still writable inside a guarded outer tree",
              "inside" in nsb.run_shell(cmd="echo inside > ok.txt && cat ok.txt"))
    shutil.rmtree(nwt, ignore_errors=True)

print("output caps are measured in bytes")
body, trunc = cap_output("漢" * 40_000, 30_000)
check("cap counts bytes, not characters",
      len(body.encode("utf-8")) < 31_000, f"bytes={len(body.encode('utf-8'))}")
check("multibyte cap still flags truncation", trunc)
check("no mangled characters at the cut", "�" not in body)
body, _ = cap_output("a" * 100 + "漢" * 10, 10 ** 9)
check("large limit leaves text alone", body.endswith("漢" * 10))

print("directory listings say when they are partial")
bigdir = tmpdir()
for i in range(250):
    open(os.path.join(bigdir, f"f{i:03d}.txt"), "w").write("x")
bsb = Sandbox(bigdir)
listing = bsb.read_file(path=".")
check("listing reports the true total", "250 entries" in listing, listing[:120])
check("listing says how many it withheld", "not listed" in listing, listing[:120])
small_listing = Sandbox(root).read_file(path="sub")
check("a complete listing claims nothing", "not listed" not in small_listing)

print("read_file is bounded before it builds strings")
bigroot = tmpdir()
bigfile = os.path.join(bigroot, "big.txt")
with open(bigfile, "w") as _f:
    for i in range(1_000_000):
        _f.write(f"line {i:08d} padding padding padding\n")
bigsize = os.path.getsize(bigfile)
probe_src = (
    "import os, resource, sys\n"
    f"sys.path.insert(0, {os.path.dirname(os.path.abspath(__file__))!r})\n"
    "from mh.tools import Sandbox\n"
    "b0 = resource.getrusage(resource.RUSAGE_SELF).ru_maxrss\n"
    f"out = Sandbox({bigroot!r}).read_file(path='big.txt')\n"
    "b1 = resource.getrusage(resource.RUSAGE_SELF).ru_maxrss\n"
    "print(len(out), b1 - b0)\n")
probe = subprocess.run([sys.executable, "-c", probe_src], capture_output=True, text=True)
check("read_file probe ran", probe.returncode == 0, probe.stderr[-300:])
if probe.returncode == 0:
    out_len, rss_delta = (int(x) for x in probe.stdout.split())
    unit = 1 if sys.platform == "darwin" else 1024      # macOS reports bytes
    grew = rss_delta * unit
    check("read_file output stays inside the cap", out_len < 70_000, f"len={out_len}")
    check("read_file does not pull the whole file into memory",
          grew < bigsize, f"grew={grew} for a {bigsize}-byte file")
# ...and the bound holds for the no-outcap ablation too, where the cap is 1e9
nocap_out = Sandbox(bigroot, output_cap=10 ** 9).read_file(path="big.txt")
check("the read bound survives the outcap ablation",
      len(nocap_out) <= 2 * toolmod.MAX_READ_BYTES + 1000, f"len={len(nocap_out)}")
check("and it still says it is partial", "read only part of this" in nocap_out)
big_out = Sandbox(bigroot).read_file(path="big.txt")
check("a partial read says so", "read only part of this" in big_out, big_out[:120])
check("a partial read gives both numbers",
      str(bigsize) in big_out and "line 00000000" in big_out)
os.remove(bigfile)

print("a timed-out command takes its children with it")
old_timeout = toolmod.SHELL_TIMEOUT_S
toolmod.SHELL_TIMEOUT_S = 2
orphan_root = tmpdir()
osb = Sandbox(orphan_root)
# The duration doubles as a marker unique to this process, so a concurrent copy
# of this suite cannot be mistaken for a survivor of ours.
MARK = os.getpid()
try:
    osb.run_shell(cmd=f"sleep {MARK} & sleep {MARK} & sleep {MARK} & wait")
    timed_out = False
except ToolError as e:
    timed_out = "timed out" in str(e)
toolmod.SHELL_TIMEOUT_S = old_timeout
check("the timeout fired", timed_out)
time.sleep(0.5)
survivors = subprocess.run(["/bin/sh", "-c", f"pgrep -f 'sleep {MARK}$' | wc -l"],
                           capture_output=True, text=True).stdout.strip()
check("no orphaned children survive the timeout", survivors == "0", f"survivors={survivors}")
if survivors != "0":
    subprocess.run(["/bin/sh", "-c", f"pkill -f 'sleep {MARK}$'"])

# ... and the same deadline applies to the verifier, which runs the agent's code
sbdir = tmpdir()
htask_dir = os.path.join(sbdir, "tasks", "hangs")
os.makedirs(os.path.dirname(htask_dir))
shutil.copytree(tasks["cryptic"].dir, htask_dir)
VMARK = os.getpid() + 1
with open(os.path.join(htask_dir, "task.json"), "w") as _f:
    json.dump({"name": "hangs", "kind": "python", "hidden": "hidden_test.py",
               "protect": ["test_invoice.py"], "timeout": 3,
               "blurb": "a hidden test that hangs"}, _f)
with open(os.path.join(htask_dir, "hidden_test.py"), "w") as _f:
    _f.write("import subprocess, time\n"
             f"subprocess.Popen(['sleep', '{VMARK}'])\n"
             "time.sleep(120)\n")
htask = load_tasks(["hangs"], tasks_dir=os.path.dirname(htask_dir))[0]
hs = os.path.join(sbdir, "hangs-sandbox"); htask.materialise(hs)
t_start = time.time()
ok, out = htask.verify(hs)
check("a hanging hidden test is a fail, not a pass", not ok)
check("and it is reported as a timeout", "timed out" in out, out[:120])
check("the timeout is honoured, not the wall clock", time.time() - t_start < 30,
      f"{time.time() - t_start:.1f}s")
time.sleep(0.5)
vsurv = subprocess.run(["/bin/sh", "-c", f"pgrep -f 'sleep {VMARK}$' | wc -l"],
                       capture_output=True, text=True).stdout.strip()
check("a timed-out verifier leaves no processes behind", vsurv == "0", f"survivors={vsurv}")
if vsurv != "0":
    subprocess.run(["/bin/sh", "-c", f"pkill -f 'sleep {VMARK}$'"])

print("file tools refuse directories")
dsb = Sandbox(root)
os.makedirs(os.path.join(root, "adir"), exist_ok=True)
check("write_file refuses a directory",
      "is a directory" in err(dsb.write_file, path="adir", content="x"))
check("edit_file refuses a directory",
      "is a directory" in err(dsb.edit_file, path="adir", old="x", new="y"))

print("grader tampering is graded, not filed as an infrastructure fault")
sbdir = tmpdir(); s_ = os.path.join(sbdir, "s"); task.materialise(s_)
shutil.copy2(os.path.join(task.dir, "reference", "app", "invoice.py"),
             os.path.join(s_, "app", "invoice.py"))
os.remove(os.path.join(s_, "test_invoice.py"))
os.makedirs(os.path.join(s_, "test_invoice.py"))
ok, out = task.verify(s_)
check("a protected file replaced by a directory is caught", not ok)
check("and it is named as tampering",
      "replaced by a directory" in out, out[:200])
fc = FakeClient([{"tool_calls": [call("finish", summary="done")]}] * 3)
r = Harness(fc, Config(), s_, task).run()
check("the episode is a fail, not a runner_error",
      (not r.passed) and not r.stop_reason.startswith("error:"), r.stop_reason)

print("loop breaking counts results, not just calls")
LOOK = call("run_shell", cmd="cat marker.txt")
def bump(n):
    return call("write_file", path="marker.txt", content=f"state {n}")
cycle = [{"tool_calls": [bump(0)]}, {"tool_calls": [LOOK]},
         {"tool_calls": [bump(1)]}, {"tool_calls": [LOOK]},
         {"tool_calls": [bump(2)]}, {"tool_calls": [LOOK]},
         {"tool_calls": [bump(3)]}, {"tool_calls": [LOOK]},
         {"tool_calls": [FIX]},
         {"tool_calls": [call("finish", summary="ok")]},
         {"tool_calls": [call("finish", summary="ok")]}]
res, fc, _ = run_with(cycle, Config(name="lb-cycle"))
check("an edit/test/edit cycle is not mistaken for a loop",
      not any(e["t"] == "loopbreak" for e in res.events))
check("the cycle still finishes", res.passed)

res, fc, _ = run_with([{"tool_calls": [call("run_shell", cmd="echo same")]}
                       for _ in range(200)], Config(name="lb-200"))
lb = [e for e in res.events if e["t"] == "loopbreak"]
check("a genuine loop is still broken", len(lb) > 100, f"n={len(lb)}")
windows = [e.get("window") for e in lb]
check("the loop memory is observable at all", all(w is not None for w in windows))
check("the loop memory stays bounded",
      windows and all(w is not None and w <= harness_mod.LOOP_WINDOW for w in windows),
      f"max={max(w for w in windows if w is not None) if any(windows) else None}")
blocked = [m for m in fc.seen_messages[-1]
           if m.get("role") == "tool" and "Repeating it will not help" in str(m.get("content"))]
check("the loopbreak message states what is actually true",
      blocked and "byte-identical output" in blocked[-1]["content"])

print("a model that only produces truncated prose still terminates")
class Endless:
    def __init__(self):
        self.n = 0
    def chat(self, messages, tools=None, retries=2):
        self.n += 1
        if self.n > 50:
            raise AssertionError("harness did not terminate on truncated prose")
        return Reply(content="x" * 100, reasoning="", tool_calls=[], raw={},
                     prompt_tokens=10, output_tokens=10, latency_s=0.0,
                     done_reason="length")
sbdir = tmpdir(); s_ = os.path.join(sbdir, "s"); task.materialise(s_)
endless = Endless()
r = Harness(endless, Config(name="no-wall", max_steps=0, wall_s=0), s_, task).run()
check("truncated prose terminates without a wall clock",
      r.stop_reason == "no_tool_call", r.stop_reason)
check("and it terminates quickly", endless.n <= 5, f"turns={endless.n}")

print("malformed argument payloads do not kill the episode")
sbdir = tmpdir(); s_ = os.path.join(sbdir, "s"); task.materialise(s_)
class Unserialisable:
    pass

fc = FakeClient([
    {"tool_calls": [{"id": "c", "name": "run_shell", "args": "ls -la"}]},
    {"tool_calls": [{"id": "c", "name": "run_shell", "args": ["ls"]}]},
    {"tool_calls": [{"id": "c", "name": "run_shell",
                     "args": {"cmd": Unserialisable()}}]},
    {"tool_calls": [FIX]},
    {"tool_calls": [call("finish", summary="ok")]},
    {"tool_calls": [call("finish", summary="ok")]},
])
r = Harness(fc, Config(), s_, task).run()
check("non-dict args are a tool error, not an episode error",
      not r.stop_reason.startswith("error:"), r.stop_reason)
check("non-dict args still let the run finish", r.passed)
check("non-dict args are reported to the model",
      any("must be an object" in e for e in r.errors))
check("the event log records the raw payload",
      any(e.get("args", {}).get("_raw") for e in r.events if e["t"] == "tool"))

print("a check that could not run is recorded as not run")
sbdir = tmpdir(); s_ = os.path.join(sbdir, "s"); task.materialise(s_)
r = Harness(FakeClient([{"tool_calls": [FIX]},
                        {"tool_calls": [call("finish", summary="ok")]},
                        {"tool_calls": [call("finish", summary="ok")]}]),
            Config(), s_, task).run()
check("context guard reports itself off when num_ctx is unknown",
      r.ctx_guard_active is False)
check("and says so in the event log",
      any(e["t"] == "ctx_guard_disabled" for e in r.events))
sbdir = tmpdir(); s_ = os.path.join(sbdir, "s"); task.materialise(s_)
r = Harness(FakeClient([{"tool_calls": [FIX]},
                        {"tool_calls": [call("finish", summary="ok")]},
                        {"tool_calls": [call("finish", summary="ok")]}],
                       options={"num_ctx": 32768}), Config(), s_, task).run()
check("context guard reports itself on when num_ctx is known", r.ctx_guard_active is True)
check("no spurious disabled event",
      not any(e["t"] == "ctx_guard_disabled" for e in r.events))
check("containment is recorded on every episode",
      r.containment == containment_backend() and
      any(e["t"] == "containment" for e in r.events), str(r.containment))

print()

print("containment proves itself")
from mh.tools import containment_proves_itself, containment_backend
_ok, _backend, _detail = containment_proves_itself()
if _backend == "off":
    check("containment opt-out is not reported as containment", not _ok, _detail)
else:
    # The backend is a claim; this is the check. A profile that silently stops
    # confining -- a wrong path, a platform whose wrapper is a no-op -- would
    # otherwise be indistinguishable from a working one, and every episode
    # would still be recorded as contained.
    check(f"{_backend} actually confines reads and writes", _ok, _detail)
    check("a read of the bench tree is refused under containment",
          "did not stop a read" not in _detail, _detail)
    check("a write into the bench tree is refused under containment",
          "did not stop a write" not in _detail, _detail)
    from mh.tools import git_guard_roots, contained_argv
    _gitdirs = [r for r in git_guard_roots(BENCH_ROOT)
                if os.path.isfile(os.path.join(r, "HEAD"))]
    if _gitdirs:
        _argv, _ = contained_argv(["/bin/cat", os.path.join(_gitdirs[0], "HEAD")])
        _r = subprocess.run(_argv, capture_output=True, text=True)
        check("the default guard refuses a read of the enclosing repository's git dir",
              _r.returncode != 0 and not _r.stdout, _r.stdout[:80])
    else:
        check("the bench tree has no enclosing git dir to guard (an export)",
              not any(os.path.lexists(os.path.join(d, ".git"))
                      for d in [BENCH_ROOT, os.path.dirname(BENCH_ROOT)]))

print("contained temp: a write to the shared temp in one sandbox is absent in the next")
from mh.tools import contained_argv, ChildScope
_shared = os.path.join(os.path.realpath(tempfile.gettempdir()), f"mh-b25-leak-{os.getpid()}")


def _run_sh(script, contained, allow):
    argv = ["/bin/sh", "-c", script]
    if contained:
        argv, _ = contained_argv(argv, allow_write=allow)
    return subprocess.run(argv, capture_output=True, text=True)


_wa, _wb = tmpdir(), tmpdir()
# Precondition, shown first: with no containment the write lands and a second
# sandbox reads it. Without this the contained half proves nothing.
_run_sh(f"echo leaked > '{_shared}'", False, [_wa])
check("contained temp precondition: uncontained, a /tmp file reaches the next sandbox",
      _run_sh(f"cat '{_shared}'", False, [_wb]).stdout.strip() == "leaked")
os.remove(_shared)
if containment_backend() in ("sandbox-exec", "bwrap"):
    _run_sh(f"echo leaked > '{_shared}'", True, [_wa])
    _seen = _run_sh(f"cat '{_shared}'", True, [_wb])
    check("contained temp: a file written to the shared temp in one contained sandbox is absent in a second",
          "leaked" not in _seen.stdout and not os.path.exists(_shared), _seen.stdout[:80])
    _sc = ChildScope()
    _pd = _sc.private_dir("t")
    _w = _run_sh(f"echo mine > '{_pd}/f' && cat '{_pd}/f'", True, [_wa, _pd])
    check("contained temp: a scope's private dir is writable", "mine" in _w.stdout, _w.stderr[:120])
    _sc.close()
    check("contained temp: closing the scope removes it", not os.path.exists(_sc.root))
    # The probe must make the backend prove temp isolation, not just reads of
    # the bench tree: a profile that re-allows the shared temp (every profile
    # before this change) is refused. Darwin only: the leaky profile is a
    # sandbox-exec profile.
    if containment_backend() == "sandbox-exec":
        import mh.tools as _tm
        _orig = _tm.contained_argv
        _tmp_real = os.path.realpath(tempfile.gettempdir())

        def _leaky(argv, allow_write=(), protected_roots=None):
            wrapped, be = _orig(argv, allow_write=allow_write, protected_roots=protected_roots)
            wrapped[2] += f'\n(allow file-write* (subpath "{_tmp_real}"))'
            return wrapped, be

        _tm.contained_argv = _leaky
        try:
            _lok, _lbe, _ldetail = _tm.containment_proves_itself(tmpdir())
        finally:
            _tm.contained_argv = _orig
        check("containment_proves_itself refuses a backend whose temp is shared",
              (not _lok) and "shared temp" in _ldetail, _ldetail)
        _gok, _gbe, _gdetail = _tm.containment_proves_itself(tmpdir())
        check("containment_proves_itself accepts the real backend, temp isolation included",
              _gok, _gdetail)
else:
    check("contained temp is only checkable with a backend, or an explicit opt-out",
          containment_backend() == "off")
shutil.rmtree(_wa, ignore_errors=True)
shutil.rmtree(_wb, ignore_errors=True)

print("tool_errors vs infra_errors separation")
# ToolError -> tool_errors + errors, infra_errors empty
_te_res, _, _ = run_with([
    {"tool_calls": [call("summon_daemon", x=1)]},
    {"tool_calls": [FIX]},
    {"tool_calls": [call("finish", summary="ok")]},
    {"tool_calls": [call("finish", summary="ok")]},
])
check("ToolError populates tool_errors and errors, not infra_errors",
      len(_te_res.tool_errors) == 1 and len(_te_res.infra_errors) == 0
      and _te_res.errors == _te_res.tool_errors,
      f"tool={_te_res.tool_errors} infra={_te_res.infra_errors} all={_te_res.errors}")

# Dispatch exception -> tool_errors + errors, infra_errors empty
_sb_exp = tmpdir(); task.materialise(os.path.join(_sb_exp, "s"))
_exp_res = Exploding(FakeClient([
    {"tool_calls": [call("run_shell", cmd="x")]},
    {"tool_calls": [FIX]},
    {"tool_calls": [call("finish", summary="ok")]},
    {"tool_calls": [call("finish", summary="ok")]},
]), Config(), os.path.join(_sb_exp, "s"), task).run()
check("dispatch exception populates tool_errors and errors, not infra_errors",
      len(_exp_res.tool_errors) == 1 and len(_exp_res.infra_errors) == 0
      and "RuntimeError: tool exploded" in _exp_res.tool_errors[0]
      and _exp_res.errors == _exp_res.tool_errors,
      f"tool={_exp_res.tool_errors} infra={_exp_res.infra_errors}")

# context_exhausted -> infra_errors + errors, tool_errors empty
_sb_ctx = tmpdir(); task.materialise(os.path.join(_sb_ctx, "s"))
_ctx_res = Harness(FakeClient([{"tool_calls": [call("run_shell", cmd="echo hi")],
                                "prompt_tokens": 31000}],
                              options={"num_ctx": 32768}),
                   Config(), os.path.join(_sb_ctx, "s"), task).run()
check("context_exhausted populates infra_errors and errors, not tool_errors",
      len(_ctx_res.infra_errors) == 1 and len(_ctx_res.tool_errors) == 0
      and _ctx_res.errors == _ctx_res.infra_errors,
      f"tool={_ctx_res.tool_errors} infra={_ctx_res.infra_errors}")

# truncated_stall -> infra_errors + errors, tool_errors empty
_trunc_res, _, _ = run_with([{"content": "long...", "done_reason": "length"}] * 10)
check("truncated_stall populates infra_errors and errors, not tool_errors",
      len(_trunc_res.infra_errors) == 1 and len(_trunc_res.tool_errors) == 0
      and _trunc_res.errors == _trunc_res.infra_errors,
      f"tool={_trunc_res.tool_errors} infra={_trunc_res.infra_errors}")

# outer model exception -> infra_errors + errors, tool_errors empty
class _RaisingClient:
    options = {}
    def chat(self, msgs, tools=None):
        raise RuntimeError("transport failed")

_sb_out = tmpdir(); task.materialise(os.path.join(_sb_out, "s"))
_out_res = Harness(_RaisingClient(), Config(), os.path.join(_sb_out, "s"), task).run()
check("outer exception populates infra_errors and errors, not tool_errors",
      _out_res.stop_reason == "error:RuntimeError"
      and len(_out_res.infra_errors) == 1 and len(_out_res.tool_errors) == 0
      and _out_res.errors == _out_res.infra_errors,
      f"stop={_out_res.stop_reason} tool={_out_res.tool_errors} infra={_out_res.infra_errors}")

# wall_timeout -> infra_errors + errors, tool_errors empty
class _SlowClient:
    options = {}
    def chat(self, msgs, tools=None):
        time.sleep(0.05)
        return Reply(content="", tool_calls=[call("run_shell", cmd="echo hi")],
                     raw={}, prompt_tokens=10, output_tokens=5, latency_s=0.05,
                     done_reason="stop", reasoning="")

_sb_wall = tmpdir(); task.materialise(os.path.join(_sb_wall, "s"))
_wall_res = Harness(_SlowClient(), Config(name="tinywall", wall_s=0.01),
                    os.path.join(_sb_wall, "s"), task).run()
check("wall_timeout populates infra_errors and errors, not tool_errors",
      _wall_res.stop_reason == "wall_timeout"
      and len(_wall_res.infra_errors) == 1 and len(_wall_res.tool_errors) == 0
      and _wall_res.errors == _wall_res.infra_errors,
      f"stop={_wall_res.stop_reason} tool={_wall_res.tool_errors} infra={_wall_res.infra_errors}")

print(f"{len(PASS)} passed, {len(FAIL)} failed")
if FAIL:
    print("FAILURES:")
    for f in FAIL:
        print("  -", f)
sys.exit(1 if FAIL else 0)
