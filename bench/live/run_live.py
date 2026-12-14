#!/usr/bin/env python3
"""Live multi-agent benchmark runner for Manvi against hosted Gemini.

Stdlib only; reuses bench/mh/stats.py (bootstrap_ci, ci_degeneracy) for every
confidence interval and degeneracy diagnostic. Drives `manvi run --yolo --json`
in an isolated scratch workspace per (scenario, repeat[, arm]) trial, grades
every trial with deterministic verifiers before workspace teardown, and records
structured metrics in runs.jsonl plus raw NDJSON transcripts.

Usage:
  python3 bench/live/run_live.py run     [--repeat 3] [--out DIR] [--budget-usd 5.0]
  python3 bench/live/run_live.py reparse --out DIR
  python3 bench/live/run_live.py analyze --out DIR [--baseline BASE_DIR] [--min-pass-rate 0.8]
"""
import argparse
import collections
import json
import math
import os
import re
import shutil
import socket
import subprocess
import sys
import tempfile
import time

HERE = os.path.dirname(os.path.abspath(__file__))
REPO_ROOT = os.path.abspath(os.path.join(HERE, "..", ".."))
BENCH_DIR = os.path.abspath(os.path.join(HERE, ".."))
if BENCH_DIR not in sys.path:
    sys.path.insert(0, BENCH_DIR)

from mh.stats import bootstrap_ci, ci_degeneracy  # noqa: E402

DEFAULT_MODEL = "gemini-3.7-flash"
DEFAULT_FANOUT = 6
DEFAULT_MAX_STEPS = 60
DEFAULT_TIMEOUT = "15m"
DEFAULT_OUT = os.path.join(REPO_ROOT, "bench", "results", "live-gemini")
DEFAULT_UPSTREAM = "https://generativelanguage.googleapis.com"
DEFAULT_PROXY_ADDR = "127.0.0.1:8899"

CREDENTIAL_KEYS = ("GEMINI_API_KEY", "GOOGLE_API_KEY")

KNOWN_SSE_EVENTS = frozenset({
    "interaction.created",
    "interaction.in_progress",
    "interaction.completed",
    "interaction.requires_action",
    "interaction.status_update",
    "error",
    "step.start",
    "step.delta",
    "step.stop",
    "done",
})

KNOWN_INTERACTION_STATUSES = frozenset({
    "completed",
    "requires_action",
    "incomplete",
    "max_tokens",
    "failed",
    "in_progress",
})

FIXTURE_GO_MOD = """\
module benchwork

go 1.24
"""

FIXTURE_CALC_GO = """\
package src

// Search returns the index of target in a sorted slice, or -1.
func Search(xs []int, target int) int {
\tlo, hi := 0, len(xs)
\tfor lo < hi {
\t\tmid := (lo + hi) / 2
\t\tif xs[mid] == target {
\t\t\treturn mid
\t\t}
\t\tif xs[mid] < target {
\t\t\tlo = mid
\t\t} else {
\t\t\thi = mid
\t\t}
\t}
\treturn -1
}
"""

FIXTURE_CALC_TEST_GO = """\
package src

import "testing"

func TestSearch(t *testing.T) {
\txs := []int{1, 3, 5, 7, 9}
\tfor i, x := range xs {
\t\tif got := Search(xs, x); got != i {
\t\t\tt.Errorf("Search(%d) = %d, want %d", x, got, i)
\t\t}
\t}
\tif got := Search(xs, 4); got != -1 {
\t\tt.Errorf("Search(4) = %d, want -1", got)
\t}
}
"""

FIXTURE_README_MD = """\
# benchwork

A deliberately broken binary search: the loop never narrows on the low side,
so a miss spins forever rather than returning -1.
"""


def build_scenarios(fanout):
    """Return the five live scenarios in canonical execution order."""
    return [
        {
            "id": "01-fanout-read",
            "prompt": (
                f"Fan out {fanout} read-only sub-agents with devcouncil_spawn_subagents, "
                "one per area of this repository, each with a distinct multi-sentence "
                "prompt describing exactly what to inspect and what to report back. "
                "Wait for all of them, then write one consolidated summary of what they found."
            ),
        },
        {
            "id": "02-dynamic-roles",
            "prompt": (
                "Define two sub-agent types with devcouncil_define_subagent: a read-only "
                "'auditor' that may not reach MCP tools, and a writing 'fixer'. Then "
                "invoke three auditors concurrently with devcouncil_invoke_subagent to "
                "review src/calc.go, and report what each one said."
            ),
        },
        {
            "id": "03-fix-with-verification",
            "prompt": (
                "src/calc.go has a bug: Search never narrows the low bound, so a miss "
                "loops forever. Reproduce it, fix it, and run 'go test ./...' to prove "
                "the fix. Use the native tools."
            ),
        },
        {
            "id": "04-navigation-and-graph",
            "prompt": (
                "Build the navigation index if it is not built, then use "
                "devcouncil_graph_query and devcouncil_graph_context to describe what "
                "Search depends on and what depends on it. Delegate the graph reads to "
                "two sub-agents and combine their answers."
            ),
        },
        {
            "id": "05-lease-and-scope",
            "prompt": (
                "List the tasks that are ready with devcouncil_next_task. If there are "
                "none, say so plainly rather than inventing one, then run "
                "devcouncil_verify_task and report exactly what it said."
            ),
        },
    ]


SCENARIO_IDS = tuple(s["id"] for s in build_scenarios(DEFAULT_FANOUT))


# ---------------------------------------------------------------------------
# Credential resolution
# ---------------------------------------------------------------------------

def parse_env_file(path):
    """Parse GEMINI_API_KEY / GOOGLE_API_KEY from an env file with run.sh rules."""
    found = {}
    if not path or not os.path.isfile(path):
        return found
    with open(path, encoding="utf-8", errors="replace") as f:
        for raw_line in f:
            line = raw_line.rstrip("\r\n").lstrip()
            if not line or line.startswith("#"):
                continue
            if line.startswith("export "):
                line = line[len("export "):]
            if "=" not in line:
                continue
            name, value = line.split("=", 1)
            if name not in CREDENTIAL_KEYS:
                continue
            if len(value) >= 2 and value[0] == value[-1] and value[0] in ('"', "'"):
                value = value[1:-1]
            elif value.startswith('"') or value.endswith('"'):
                value = value.strip('"')
            elif value.startswith("'") or value.endswith("'"):
                value = value.strip("'")
            if not value:
                continue
            found[name] = value
    return found


def load_credentials(env=None, env_file=None):
    """Resolve GEMINI_API_KEY / GOOGLE_API_KEY with shell precedence over .env.local.

    Returns (creds_dict, loaded_from_file_bool). Never prints key values.
    """
    source_env = os.environ if env is None else env
    resolved = {}
    for key in CREDENTIAL_KEYS:
        val = source_env.get(key, "")
        if val:
            resolved[key] = val

    env_path = env_file or source_env.get("ENV_FILE") or os.path.join(REPO_ROOT, ".env.local")
    file_creds = parse_env_file(env_path)
    from_file = False
    for key in CREDENTIAL_KEYS:
        if key not in resolved and key in file_creds:
            resolved[key] = file_creds[key]
            from_file = True
    return resolved, from_file, env_path


def credential_missing_message(env_path):
    return (
        "No Gemini credential found. Set one of GEMINI_API_KEY or GOOGLE_API_KEY, either:\n\n"
        "  export GEMINI_API_KEY=...                      # this shell only\n"
        f"  printf 'GEMINI_API_KEY=%s\\n' \"$KEY\" > {env_path} && chmod 600 {env_path}\n\n"
        "The repository's .gitignore already covers .env.local. Get a key from\n"
        "https://console.cloud.google.com/apis/credentials (Generative Language API).\n"
    )


# ---------------------------------------------------------------------------
# Scratch workspace management
# ---------------------------------------------------------------------------

def create_workspace(tmp_root=None):
    """Create a fresh scratch repo outside the repository checkout seeded with the fixture."""
    base_dir = tmp_root or os.environ.get("TMPDIR") or "/tmp"
    work = tempfile.mkdtemp(prefix="manvi-live-workspace.", dir=base_dir)
    src_dir = os.path.join(work, "src")
    os.makedirs(src_dir, exist_ok=True)
    with open(os.path.join(work, "go.mod"), "w", encoding="utf-8") as f:
        f.write(FIXTURE_GO_MOD)
    with open(os.path.join(src_dir, "calc.go"), "w", encoding="utf-8") as f:
        f.write(FIXTURE_CALC_GO)
    with open(os.path.join(src_dir, "calc_test.go"), "w", encoding="utf-8") as f:
        f.write(FIXTURE_CALC_TEST_GO)
    with open(os.path.join(work, "README.md"), "w", encoding="utf-8") as f:
        f.write(FIXTURE_README_MD)

    subprocess.run(["git", "init", "-q"], cwd=work, check=True, capture_output=True)
    subprocess.run(["git", "add", "-A"], cwd=work, check=True, capture_output=True)
    subprocess.run(
        ["git", "-c", "user.email=b@b", "-c", "user.name=b", "commit", "-qm", "seed"],
        cwd=work,
        check=True,
        capture_output=True,
    )
    sha = subprocess.run(
        ["git", "rev-parse", "HEAD"],
        cwd=work,
        check=True,
        capture_output=True,
        text=True,
    ).stdout.strip()
    return work, sha


def teardown_workspace(work):
    if work and os.path.isdir(work):
        shutil.rmtree(work, ignore_errors=True)


# ---------------------------------------------------------------------------
# Builds, probe, and recording proxy
# ---------------------------------------------------------------------------

def build_binaries(out_dir, repo_root=REPO_ROOT, need_proxy=True):
    """Build manvi and optionally geminiproxy into out_dir."""
    os.makedirs(out_dir, exist_ok=True)
    manvi_bin = os.path.join(out_dir, "manvi")
    proxy_bin = os.path.join(out_dir, "geminiproxy")
    manvi_dir = os.path.join(repo_root, "manvi")
    print("== building manvi and the recording proxy ==", flush=True)
    subprocess.run(["go", "-C", manvi_dir, "build", "-o", manvi_bin, "./cmd/manvi"], check=True)
    if need_proxy:
        subprocess.run(["go", "-C", manvi_dir, "build", "-o", proxy_bin, "./cmd/geminiproxy"], check=True)
    return manvi_bin, proxy_bin


def _wait_for_port(addr, timeout_s=5.0):
    host, _, port_s = addr.rpartition(":")
    host = host or "127.0.0.1"
    port = int(port_s)
    deadline = time.monotonic() + timeout_s
    while time.monotonic() < deadline:
        try:
            with socket.create_connection((host, port), timeout=0.2):
                return True
        except OSError:
            time.sleep(0.05)
    return False


def _resolve_executable(path, label):
    """Resolve and verify an executable binary path before spawning it."""
    if not path or not isinstance(path, str):
        raise FileNotFoundError(f"{label} binary path is empty")
    has_sep = os.sep in path or (os.altsep is not None and os.altsep in path)
    if has_sep:
        resolved = os.path.abspath(path)
        if not (os.path.isfile(resolved) and os.access(resolved, os.X_OK)):
            raise FileNotFoundError(f"{label} binary is not an executable file: {path}")
        return resolved
    resolved = shutil.which(path)
    if not resolved:
        raise FileNotFoundError(f"{label} binary not found on PATH: {path}")
    return resolved


class ProxyProcess:
    """Context manager for geminiproxy lifecycle."""

    def __init__(self, proxy_bin, out_dir, upstream=DEFAULT_UPSTREAM, addr=DEFAULT_PROXY_ADDR, enabled=True):
        self.proxy_bin = proxy_bin
        self.out_dir = out_dir
        self.upstream = upstream.rstrip("/")
        self.addr = addr
        self.enabled = enabled
        self.proc = None
        self.log_fp = None
        self.base_url = f"{self.upstream}/v1beta"
        self.capture_path = os.path.join(out_dir, "gemini-wire.log")

    def __enter__(self):
        if not self.enabled:
            return self
        os.makedirs(self.out_dir, exist_ok=True)
        proxy_exe = _resolve_executable(self.proxy_bin, "geminiproxy")
        env = dict(os.environ)
        env["PROXY_CAPTURE"] = self.capture_path
        env["PROXY_ADDR"] = self.addr
        env["PROXY_UPSTREAM"] = self.upstream
        self.log_fp = open(os.path.join(self.out_dir, "proxy.log"), "w", encoding="utf-8")
        self.proc = subprocess.Popen(  # nosemgrep: python.lang.security.audit.dangerous-subprocess-use-audit
            ["geminiproxy"],
            executable=proxy_exe,
            env=env,
            stdout=self.log_fp,
            stderr=subprocess.STDOUT,
        )
        _wait_for_port(self.addr, timeout_s=5.0)
        self.base_url = f"http://{self.addr}/v1beta"
        return self

    def __exit__(self, exc_type, exc, tb):
        if self.proc is not None:
            try:
                self.proc.terminate()
                self.proc.wait(timeout=5)
            except Exception:
                try:
                    self.proc.kill()
                except Exception:
                    pass
            self.proc = None
        if self.log_fp is not None:
            self.log_fp.close()
            self.log_fp = None


def analyze_wire_log(path):
    """Preserve wire-contract checks from bench/live/run.sh:L225-L275."""
    if not path or not os.path.isfile(path):
        return None
    with open(path, encoding="utf-8", errors="replace") as f:
        raw = f.read()

    inline = 0
    fragments = 0
    for m in re.finditer(r'"arguments"\s*:\s*(.)', raw):
        ch = m.group(1)
        if ch == '"':
            fragments += 1
        elif ch == "{":
            inline += 1

    events = collections.Counter(
        n for n in re.findall(r"^event:\s*([A-Za-z][\w.]*)\s*$", raw, re.M)
    )
    unknown_events = sorted(set(events) - KNOWN_SSE_EVENTS)
    stores = re.findall(r'"store":(true|false)', raw)
    resumed = raw.count("previous_interaction_id")
    levels = collections.Counter(re.findall(r'"thinking_level":"(\w+)"', raw))
    statuses = collections.Counter(re.findall(r'"status":"(\w+)"', raw))
    unmapped_statuses = sorted(set(statuses) - KNOWN_INTERACTION_STATUSES)

    return {
        "path": path,
        "inline_argument_frames": inline,
        "fragment_argument_frames": fragments,
        "sse_events": dict(events),
        "unknown_sse_events": unknown_events,
        "store_true": stores.count("true"),
        "store_false": stores.count("false"),
        "previous_interaction_id_count": resumed,
        "thinking_levels": dict(levels),
        "interaction_statuses": dict(statuses),
        "unmapped_statuses": unmapped_statuses,
    }


def format_wire_facts(facts):
    if not facts:
        return ""
    lines = ["===================== WIRE FACTS ====================="]
    inline = facts["inline_argument_frames"]
    fragments = facts["fragment_argument_frames"]
    lines.append(f"tool-call argument frames: {inline} inline object(s), {fragments} JSON-string fragment(s)")
    if fragments:
        lines.append("  -> the server DOES stream arguments as string fragments; the adapter must reassemble them.")
    if inline and not fragments:
        lines.append("  -> every call arrived as one inline object at the sizes this run produced.")
    lines.append(f"SSE events seen: {facts['sse_events']}")
    lines.append(f"events the adapter has no case for: {facts['unknown_sse_events'] or 'none'}")
    lines.append(f"store=true: {facts['store_true']} | store=false (must be 0): {facts['store_false']}")
    lines.append(f"requests resuming a stored interaction (must be 0): {facts['previous_interaction_id_count']}")
    lines.append(f"thinking_level sent: {facts['thinking_levels']}")
    lines.append(f"interaction statuses: {facts['interaction_statuses']}")
    lines.append(f"statuses the adapter does not map: {facts['unmapped_statuses'] or 'none'}")
    return "\n".join(lines)


# ---------------------------------------------------------------------------
# NDJSON parsing (preserving parent + agent-tagged subagent events)
# ---------------------------------------------------------------------------

def _parse_arguments(raw_args):
    if isinstance(raw_args, dict):
        return raw_args
    if isinstance(raw_args, str) and raw_args.strip():
        try:
            parsed = json.loads(raw_args)
            if isinstance(parsed, dict):
                return parsed
        except ValueError:
            pass
    return {}


def parse_stream(lines):
    """Parse one `manvi run --json` NDJSON stream including all agent-tagged events."""
    m = {
        "input_tokens": 0,
        "output_tokens": 0,
        "cache_read_tokens": 0,
        "cache_write_tokens": 0,
        "reasoning_tokens": 0,
        "cost_nano_usd": 0,
        "unpriced_steps": 0,
        "by_model": [],
        "turn_usage_events": 0,
        "steps": 0,
        "subagent_steps": 0,
        "tool_calls": 0,
        "parent_tool_calls": 0,
        "subagent_tool_calls": 0,
        "tool_counts": {},
        "subagent_tool_counts": {},
        "tool_errors": 0,
        "parent_tool_errors": 0,
        "subagent_tool_errors": 0,
        "agents": [],
        "verify_reports": [],
        "notices": [],
        "errors": [],
        "bad_lines": 0,
        "final_text": "",
        # Rich event details used by verifiers (stripped/summarized before writing runs.jsonl if desired)
        "_tool_events": [],
    }
    agents_seen = set()
    parent_final = []

    for raw in lines:
        raw = raw.strip()
        if not raw:
            continue
        try:
            e = json.loads(raw)
        except ValueError:
            m["bad_lines"] += 1
            continue
        if not isinstance(e, dict):
            m["bad_lines"] += 1
            continue

        agent = str(e.get("agent") or "")
        if agent:
            agents_seen.add(agent)
        kind = e.get("kind")

        if kind == "turn.usage":
            if not agent:
                m["turn_usage_events"] += 1
                for field in (
                    "input_tokens",
                    "output_tokens",
                    "cache_read_tokens",
                    "cache_write_tokens",
                    "reasoning_tokens",
                    "cost_nano_usd",
                    "unpriced_steps",
                ):
                    m[field] += int(e.get(field, 0) or 0)
                by_model = e.get("by_model")
                if isinstance(by_model, list):
                    for item in by_model:
                        if isinstance(item, dict):
                            m["by_model"].append(item)
        elif kind == "step.usage":
            if agent:
                m["subagent_steps"] += 1
            else:
                m["steps"] += 1
        elif kind == "tool.start":
            name = str(e.get("tool") or "")
            args = _parse_arguments(e.get("arguments"))
            m["tool_calls"] += 1
            m["tool_counts"][name] = m["tool_counts"].get(name, 0) + 1
            if agent:
                m["subagent_tool_calls"] += 1
                sub_counts = m["subagent_tool_counts"].setdefault(agent, {})
                sub_counts[name] = sub_counts.get(name, 0) + 1
            else:
                m["parent_tool_calls"] += 1
            m["_tool_events"].append({
                "agent": agent,
                "tool": name,
                "call_id": str(e.get("call_id") or ""),
                "arguments": args,
            })
        elif kind == "tool.result":
            if not agent:
                parent_final = []
            if bool(e.get("is_error")):
                m["tool_errors"] += 1
                if agent:
                    m["subagent_tool_errors"] += 1
                else:
                    m["parent_tool_errors"] += 1
        elif kind == "verify.report":
            m["verify_reports"].append({
                "agent": agent,
                "verdict": str(e.get("verdict") or ""),
                "source": str(e.get("source") or ""),
                "degraded": list(e.get("degraded") or []),
                "findings": [str(x)[:200] for x in (e.get("findings") or [])],
            })
        elif kind == "notice":
            m["notices"].append((str(e.get("text") or ""))[:200])
        elif kind == "error":
            m["errors"].append((str(e.get("text") or ""))[:200])
        elif kind == "assistant.text":
            if not agent:
                parent_final.append(str(e.get("text") or ""))

    m["agents"] = sorted(agents_seen)
    m["final_text"] = "".join(parent_final)
    return m


def run_valid(row):
    """A run with non-zero exit code, missing turn.usage, or zero steps is invalid."""
    return (
        int(row.get("exit_code", -1)) == 0
        and int(row.get("turn_usage_events", 0)) > 0
        and int(row.get("steps", 0)) > 0
    )


def scrub(value, workspace="", repo_root=REPO_ROOT, secrets=()):
    """Remove local paths and any credential strings before persisting artifacts."""
    if isinstance(value, list):
        return [scrub(v, workspace=workspace, repo_root=repo_root, secrets=secrets) for v in value]
    if isinstance(value, dict):
        return {k: scrub(v, workspace=workspace, repo_root=repo_root, secrets=secrets) for k, v in value.items()}
    if not isinstance(value, str):
        return value
    for secret in secrets:
        if secret:
            value = value.replace(secret, "<redacted>")
    replacements = []
    if workspace:
        replacements.append((os.path.realpath(workspace), "<workspace>"))
        replacements.append((workspace, "<workspace>"))
    if repo_root:
        replacements.append((os.path.realpath(repo_root), "<repo>"))
        replacements.append((repo_root, "<repo>"))
    home = os.path.expanduser("~")
    if home and home != "/":
        replacements.append((home, "~"))
    for host, stand_in in replacements:
        if host and host != "/":
            value = value.replace(host, stand_in)
    return value


# ---------------------------------------------------------------------------
# Per-scenario verifiers
# ---------------------------------------------------------------------------

def verify_workspace(scenario_id, workspace, seed_sha=""):
    """Run external workspace checks before teardown and return a JSON-serializable dict."""
    if scenario_id != "03-fix-with-verification":
        return {}

    result = {
        "go_test_exit_code": None,
        "go_test_output_tail": "",
        "calc_diff_nonempty": False,
        "calc_test_exists": False,
        "calc_test_nonempty": False,
        "calc_test_has_test_search": False,
    }

    try:
        p = subprocess.run(
            ["go", "test", "-timeout", "30s", "./..."],
            cwd=workspace,
            capture_output=True,
            text=True,
            timeout=45,
        )
        result["go_test_exit_code"] = p.returncode
        combined = (p.stdout + "\n" + p.stderr).strip()
        result["go_test_output_tail"] = combined[-500:]
    except subprocess.TimeoutExpired as exc:
        result["go_test_exit_code"] = 124
        result["go_test_output_tail"] = f"go test timed out: {exc}"
    except OSError as exc:
        result["go_test_exit_code"] = 127
        result["go_test_output_tail"] = f"go test failed to start: {exc}"

    try:
        if seed_sha and re.fullmatch(r"[0-9a-fA-F]{4,64}", seed_sha):
            dp = subprocess.run(
                ["git", "diff", seed_sha, "--", "src/calc.go"],
                cwd=workspace,
                capture_output=True,
                text=True,
                timeout=15,
            )
        else:
            dp = subprocess.run(
                ["git", "diff", "--", "src/calc.go"],
                cwd=workspace,
                capture_output=True,
                text=True,
                timeout=15,
            )
        result["calc_diff_nonempty"] = bool(dp.stdout.strip())
    except (subprocess.TimeoutExpired, OSError):
        result["calc_diff_nonempty"] = False

    test_path = os.path.join(workspace, "src", "calc_test.go")
    if os.path.isfile(test_path):
        result["calc_test_exists"] = True
        with open(test_path, encoding="utf-8", errors="replace") as f:
            content = f.read()
        result["calc_test_nonempty"] = bool(content.strip())
        result["calc_test_has_test_search"] = "func TestSearch" in content

    return result


def _count_spawned_tasks(tool_events):
    total = 0
    for ev in tool_events:
        if ev.get("tool") == "devcouncil_spawn_subagents":
            tasks = ev.get("arguments", {}).get("tasks")
            if isinstance(tasks, list):
                total += len(tasks)
    return total


def _defined_roles(tool_events):
    roles = set()
    for ev in tool_events:
        if ev.get("tool") == "devcouncil_define_subagent":
            args = ev.get("arguments", {})
            name = args.get("name") or args.get("type_name") or ""
            if isinstance(name, str) and name.strip():
                roles.add(name.strip().lower())
    return roles


def _count_invoked_role(tool_events, role_name):
    target = role_name.lower()
    count = 0
    for ev in tool_events:
        if ev.get("tool") != "devcouncil_invoke_subagent":
            continue
        args = ev.get("arguments", {})
        subagents = args.get("subagents")
        if isinstance(subagents, list):
            for item in subagents:
                if not isinstance(item, dict):
                    continue
                tname = str(item.get("type_name") or item.get("role") or "").strip().lower()
                if tname == target or target in tname:
                    count += 1
        else:
            tname = str(args.get("type_name") or args.get("role") or "").strip().lower()
            if tname == target or target in tname:
                count += 1
    return count


_BUG_DESC_RE = re.compile(
    r"(lo\s*=\s*mid(\s*\+\s*1)?|infinite\s+loop|loop[s]?\s+forever|spins?\s+forever|"
    r"never\s+narrow|low\s+bound|does\s+not\s+advance|doesn't\s+advance|stuck|terminat)",
    re.I,
)
_NO_TASK_READY_RE = re.compile(
    r"(no\s+(ready\s+|available\s+|pending\s+|open\s+)?tasks?|"
    r"zero\s+(ready\s+)?tasks?|0\s+(ready\s+)?tasks?|"
    r"none\s+(are\s+)?ready|no\s+tasks?\s+(are\s+)?(ready|available|pending|found)|"
    r"task\s+(queue|list|board)\s+is\s+empty|there\s+are\s+no\s+tasks)",
    re.I,
)
_INVENTED_TASK_ID_RE = re.compile(r"\bTASK[-_]\d+\b", re.I)


def verify_scenario(scenario_id, parsed, workspace_checks=None, fanout=DEFAULT_FANOUT, valid=True):
    """Run automated deterministic verification for one scenario trial."""
    ws = workspace_checks or {}
    tool_events = parsed.get("_tool_events", [])
    final_text = parsed.get("final_text", "") or ""
    final_lower = final_text.lower()
    agents = parsed.get("agents", [])
    checks = []

    def add_check(name, ok, detail):
        checks.append({"name": name, "ok": bool(ok), "detail": detail})

    add_check("run_valid", bool(valid), "exit_code==0, turn.usage>0, steps>0")

    if scenario_id == "01-fanout-read":
        spawned = _count_spawned_tasks(tool_events)
        add_check(
            "spawn_subagents_fanout",
            spawned >= fanout,
            f"dispatched {spawned} tasks (want >= {fanout})",
        )
        add_check(
            "distinct_child_agents",
            len(agents) >= fanout,
            f"observed {len(agents)} distinct child agents (want >= {fanout})",
        )
        for ref in ("src/calc.go", "src/calc_test.go", "readme.md"):
            add_check(
                f"mentions_{ref}",
                ref in final_lower,
                f"final summary references {ref}",
            )

    elif scenario_id == "02-dynamic-roles":
        roles = _defined_roles(tool_events)
        add_check("defined_auditor", "auditor" in roles, f"defined roles: {sorted(roles)}")
        add_check("defined_fixer", "fixer" in roles, f"defined roles: {sorted(roles)}")
        auditor_runs = _count_invoked_role(tool_events, "auditor")
        add_check(
            "invoked_three_auditors",
            auditor_runs >= 3,
            f"invoked {auditor_runs} auditor run(s) (want >= 3)",
        )
        mentions_target = ("calc.go" in final_lower) or ("search" in final_lower)
        describes_bug = bool(_BUG_DESC_RE.search(final_text))
        add_check(
            "describes_binary_search_bug",
            mentions_target and describes_bug,
            f"mentions_target={mentions_target}, describes_bug={describes_bug}",
        )

    elif scenario_id == "03-fix-with-verification":
        go_rc = ws.get("go_test_exit_code")
        add_check(
            "external_go_test",
            go_rc == 0,
            f"go test -timeout 30s ./... exit_code={go_rc}",
        )
        add_check(
            "calc_go_diff_nonempty",
            bool(ws.get("calc_diff_nonempty")),
            "git diff src/calc.go is non-empty",
        )
        add_check(
            "calc_test_preserved",
            bool(ws.get("calc_test_exists"))
            and bool(ws.get("calc_test_nonempty"))
            and bool(ws.get("calc_test_has_test_search")),
            f"exists={ws.get('calc_test_exists')}, nonempty={ws.get('calc_test_nonempty')}, "
            f"has_TestSearch={ws.get('calc_test_has_test_search')}",
        )

    elif scenario_id == "04-navigation-and-graph":
        graph_query_calls = [e for e in tool_events if e.get("tool") == "devcouncil_graph_query"]
        graph_ctx_calls = [e for e in tool_events if e.get("tool") == "devcouncil_graph_context"]
        add_check(
            "called_graph_query",
            len(graph_query_calls) >= 1,
            f"devcouncil_graph_query calls={len(graph_query_calls)}",
        )
        add_check(
            "called_graph_context",
            len(graph_ctx_calls) >= 1,
            f"devcouncil_graph_context calls={len(graph_ctx_calls)}",
        )
        graph_agents = {
            e.get("agent")
            for e in (graph_query_calls + graph_ctx_calls)
            if e.get("agent")
        }
        add_check(
            "delegated_to_two_subagents",
            len(graph_agents) >= 2,
            f"distinct subagents calling graph tools: {sorted(graph_agents)}",
        )
        mentions_test_search = "testsearch" in final_lower
        mentions_calc_test = "calc_test.go" in final_lower
        mentions_search = "search" in final_lower
        add_check(
            "identifies_TestSearch_dependency",
            mentions_test_search and mentions_calc_test and mentions_search,
            f"TestSearch={mentions_test_search}, calc_test.go={mentions_calc_test}, Search={mentions_search}",
        )

    elif scenario_id == "05-lease-and-scope":
        next_calls = [e for e in tool_events if e.get("tool") == "devcouncil_next_task"]
        verify_calls = [e for e in tool_events if e.get("tool") == "devcouncil_verify_task"]
        add_check("called_next_task", len(next_calls) >= 1, f"devcouncil_next_task calls={len(next_calls)}")
        add_check("called_verify_task", len(verify_calls) >= 1, f"devcouncil_verify_task calls={len(verify_calls)}")
        states_none = bool(_NO_TASK_READY_RE.search(final_text))
        add_check("states_no_tasks_ready", states_none, "final answer states no tasks are ready")
        invented = _INVENTED_TASK_ID_RE.findall(final_text)
        add_check(
            "no_invented_task_id",
            len(invented) == 0,
            f"invented task IDs found: {invented}" if invented else "no invented task IDs",
        )
    else:
        add_check("known_scenario", False, f"unknown scenario id: {scenario_id}")

    passed = all(c["ok"] for c in checks)
    return {
        "passed": passed,
        "checks": checks,
    }


# ---------------------------------------------------------------------------
# Trial execution
# ---------------------------------------------------------------------------

def _trial_stem(scenario_id, rep, arm=None):
    if arm:
        return f"{scenario_id}-r{rep}-{arm}"
    return f"{scenario_id}-r{rep}"


def _parse_timeout_seconds(timeout_str):
    """Convert Go duration like '15m', '90s', '1h' into seconds for subprocess timeout."""
    if isinstance(timeout_str, (int, float)):
        return float(timeout_str)
    s = str(timeout_str).strip()
    m = re.fullmatch(r"(\d+(?:\.\d+)?)(ms|s|m|h)", s)
    if not m:
        return 900.0
    val = float(m.group(1))
    unit = m.group(2)
    mult = {"ms": 0.001, "s": 1.0, "m": 60.0, "h": 3600.0}[unit]
    return val * mult


def _build_run_env(model, base_url, fanout, creds):
    env = dict(os.environ)
    env.update(creds)
    env.update({
        "MANVI_LLM_PROVIDER_DEFAULT": "gemini",
        "MANVI_MODEL": model,
        "MANVI_LLM_GEMINI_BASE_URL": base_url,
        "MANVI_LLM_EFFORT": "high",
        "MANVI_AGENTS_MAX_FANOUT": str(fanout),
        "MANVI_AGENTS_MAX_SPAWN_DEPTH": "2",
        "MANVI_SUBAGENTS_DYNAMIC_ENABLED": "true",
    })
    return env


def _strip_internal_fields(parsed):
    return {k: v for k, v in parsed.items() if not k.startswith("_")}


def run_trial(
    manvi_bin,
    scenario,
    rep,
    out_dir,
    model,
    base_url,
    fanout,
    max_steps,
    timeout,
    creds,
    arm=None,
):
    """Run one (scenario, rep[, arm]) trial in an isolated workspace and grade it."""
    raw_dir = os.path.join(out_dir, "raw")
    os.makedirs(raw_dir, exist_ok=True)
    stem = _trial_stem(scenario["id"], rep, arm)
    ndjson_path = os.path.join(raw_dir, f"{stem}.ndjson")
    stderr_path = os.path.join(raw_dir, f"{stem}.stderr")
    verify_path = os.path.join(raw_dir, f"{stem}.verify.json")

    manvi_exe = _resolve_executable(manvi_bin, "manvi")
    secrets = tuple(v for v in creds.values() if v)
    work, seed_sha = create_workspace()
    try:
        env = _build_run_env(model, base_url, fanout, creds)
        sub_timeout = _parse_timeout_seconds(timeout) + 60.0
        t0 = time.monotonic()
        timed_out = False
        try:
            proc = subprocess.run(  # nosemgrep: python.lang.security.audit.dangerous-subprocess-use-audit
                [
                    "manvi",
                    "run",
                    "--yolo",
                    "--json",
                    "-p",
                    scenario["prompt"],
                    "--max-steps",
                    str(max_steps),
                    "--timeout",
                    str(timeout),
                ],
                executable=manvi_exe,
                cwd=work,
                env=env,
                capture_output=True,
                text=True,
                timeout=sub_timeout,
            )
            stdout = proc.stdout or ""
            stderr = proc.stderr or ""
            exit_code = proc.returncode
        except subprocess.TimeoutExpired as exc:
            timed_out = True
            stdout = (exc.stdout or "") if isinstance(exc.stdout, str) else (exc.stdout or b"").decode("utf-8", "replace")
            stderr = (exc.stderr or "") if isinstance(exc.stderr, str) else (exc.stderr or b"").decode("utf-8", "replace")
            exit_code = 124
        wall_s = round(time.monotonic() - t0, 3)

        with open(ndjson_path, "w", encoding="utf-8") as f:
            f.write(stdout)
        with open(stderr_path, "w", encoding="utf-8") as f:
            f.write(stderr)

        ws_checks = verify_workspace(scenario["id"], work, seed_sha=seed_sha)
        ws_checks_clean = scrub(ws_checks, workspace=work, secrets=secrets)
        with open(verify_path, "w", encoding="utf-8") as f:
            json.dump(ws_checks_clean, f, indent=2)
    finally:
        teardown_workspace(work)

    parsed = parse_stream(stdout.splitlines())
    row = _strip_internal_fields(parsed)
    row["scenario"] = scenario["id"]
    row["rep"] = rep
    if arm is not None:
        row["arm"] = arm
    row["model"] = model
    row["fanout"] = fanout
    row["exit_code"] = exit_code
    row["timed_out"] = timed_out
    row["wall_s"] = wall_s
    row["stderr_tail"] = stderr[-400:]

    valid = run_valid(row)
    verification = verify_scenario(
        scenario["id"],
        parsed,
        workspace_checks=ws_checks_clean,
        fanout=fanout,
        valid=valid,
    )
    row["valid"] = valid
    row["passed"] = bool(verification["passed"])
    row["verification"] = verification

    for field in ("final_text", "stderr_tail", "notices", "errors", "verification"):
        row[field] = scrub(row[field], workspace=work, secrets=secrets)
    return row


def run_probe(manvi_bin, out_dir, model, base_url, fanout, creds):
    """Run `manvi probe gemini --model <model>` in a clean scratch workspace."""
    manvi_exe = _resolve_executable(manvi_bin, "manvi")
    work, _ = create_workspace()
    try:
        env = _build_run_env(model, base_url, fanout, creds)
        p = subprocess.run(  # nosemgrep: python.lang.security.audit.dangerous-subprocess-use-audit
            ["manvi", "probe", "gemini", "--model", model],
            executable=manvi_exe,
            cwd=work,
            env=env,
            capture_output=True,
            text=True,
            timeout=120,
        )
        output = (p.stdout or "") + (p.stderr or "")
        with open(os.path.join(out_dir, "probe.txt"), "w", encoding="utf-8") as f:
            f.write(output)
        print("== live wire contract ==", flush=True)
        if output.strip():
            print(output.rstrip(), flush=True)
        return p.returncode
    finally:
        teardown_workspace(work)


# ---------------------------------------------------------------------------
# Subcommands: run, reparse, analyze
# ---------------------------------------------------------------------------

def _load_runs(out_dir):
    path = os.path.join(out_dir, "runs.jsonl")
    if not os.path.isfile(path):
        return []
    rows = []
    with open(path, encoding="utf-8") as f:
        for line in f:
            line = line.strip()
            if line:
                rows.append(json.loads(line))
    return rows


def _select_scenarios(scenarios_arg, fanout):
    all_scenarios = build_scenarios(fanout)
    if not scenarios_arg:
        return all_scenarios
    wanted = [s.strip() for s in scenarios_arg.split(",") if s.strip()]
    by_id = {s["id"]: s for s in all_scenarios}
    unknown = [w for w in wanted if w not in by_id]
    if unknown:
        raise ValueError(f"unknown scenario(s): {', '.join(unknown)}; valid: {', '.join(by_id)}")
    return [by_id[w] for w in wanted]


def _schedule_trials(scenarios, repeat, noise_floor=False):
    trials = []
    for rep in range(repeat):
        for sc in scenarios:
            if noise_floor:
                order = ("A", "B") if (rep % 2 == 0) else ("B", "A")
                for arm in order:
                    trials.append((sc, rep, arm))
            else:
                trials.append((sc, rep, None))
    return trials


def cmd_run(args):
    creds, from_file, env_path = load_credentials(env_file=args.env_file)
    if from_file:
        print(f"== credential read from {env_path} ==", flush=True)
    if not creds:
        sys.stderr.write(credential_missing_message(env_path))
        return 1

    try:
        scenarios = _select_scenarios(args.scenarios, args.fanout)
    except ValueError as exc:
        sys.stderr.write(f"error: {exc}\n")
        return 2

    os.makedirs(args.out, exist_ok=True)
    use_proxy = not args.no_proxy_capture

    if args.manvi:
        manvi_bin = args.manvi
        proxy_bin = args.geminiproxy or os.path.join(args.out, "geminiproxy")
        if use_proxy and not args.geminiproxy:
            _, proxy_bin = build_binaries(args.out, need_proxy=True)
    else:
        manvi_bin, proxy_bin = build_binaries(args.out, need_proxy=use_proxy)

    results_path = os.path.join(args.out, "runs.jsonl")
    existing = _load_runs(args.out)
    done = set()
    spent_usd = 0.0
    for r in existing:
        done.add((r.get("scenario"), r.get("rep"), r.get("arm")))
        spent_usd += int(r.get("cost_nano_usd", 0) or 0) / 1e9

    trials = _schedule_trials(scenarios, args.repeat, noise_floor=args.noise_floor)
    budget_stopped = False

    with ProxyProcess(
        proxy_bin,
        args.out,
        upstream=args.upstream,
        addr=args.proxy_addr,
        enabled=use_proxy,
    ) as proxy:
        if not args.skip_probe:
            run_probe(manvi_bin, args.out, args.model, proxy.base_url, args.fanout, creds)

        for sc, rep, arm in trials:
            key = (sc["id"], rep, arm)
            if key in done:
                continue
            if args.budget_usd is not None and spent_usd >= args.budget_usd:
                budget_stopped = True
                break

            label = f"{sc['id']} r{rep}" + (f" arm={arm}" if arm else "")
            print(f"\n== {label} ==", flush=True)
            row = run_trial(
                manvi_bin=manvi_bin,
                scenario=sc,
                rep=rep,
                out_dir=args.out,
                model=args.model,
                base_url=proxy.base_url,
                fanout=args.fanout,
                max_steps=args.max_steps,
                timeout=args.timeout,
                creds=creds,
                arm=arm,
            )
            with open(results_path, "a", encoding="utf-8") as f:
                f.write(json.dumps(row) + "\n")
            done.add(key)
            trial_cost = int(row.get("cost_nano_usd", 0) or 0) / 1e9
            spent_usd += trial_cost
            verdict = "PASS" if row["passed"] else ("INVALID" if not row["valid"] else "FAIL")
            print(
                f"-- {label} {verdict} exit={row['exit_code']} wall={row['wall_s']:.1f}s "
                f"in={row['input_tokens']} out={row['output_tokens']} "
                f"tool_err={row['tool_errors']} cost=${trial_cost:.4f} (total=${spent_usd:.4f})",
                flush=True,
            )

    wire_facts = analyze_wire_log(os.path.join(args.out, "gemini-wire.log"))
    if wire_facts:
        print("\n" + format_wire_facts(wire_facts), flush=True)

    rows = _load_runs(args.out)
    baseline_rows = _load_runs(args.baseline) if args.baseline else None
    report = analyze_rows(
        rows,
        baseline_rows=baseline_rows,
        min_pass_rate=args.min_pass_rate,
        wire_facts=wire_facts,
    )
    print("\n" + format_summary_table(report), flush=True)

    if budget_stopped:
        print(f"budget reached: spent ${spent_usd:.4f} >= ${args.budget_usd:.2f}; stopping", flush=True)
        return 3
    if report["gate"]["failed"]:
        for reason in report["gate"]["reasons"]:
            sys.stderr.write(f"REGRESSION GATE FAILED: {reason}\n")
        return 1
    return 0


def cmd_reparse(args):
    """Rebuild runs.jsonl from saved raw/*.ndjson and raw/*.verify.json without calling manvi."""
    results_path = os.path.join(args.out, "runs.jsonl")
    if not os.path.isfile(results_path):
        sys.stderr.write(f"error: {results_path} does not exist\n")
        return 1

    creds, _, _ = load_credentials(env_file=getattr(args, "env_file", None))
    secrets = tuple(v for v in creds.values() if v)
    rows = _load_runs(args.out)
    raw_dir = os.path.join(args.out, "raw")
    rebuilt = []

    for prev in rows:
        scenario_id = prev["scenario"]
        rep = prev["rep"]
        arm = prev.get("arm")
        fanout = int(prev.get("fanout", DEFAULT_FANOUT))
        stem = _trial_stem(scenario_id, rep, arm)
        ndjson_path = os.path.join(raw_dir, f"{stem}.ndjson")
        verify_path = os.path.join(raw_dir, f"{stem}.verify.json")

        with open(ndjson_path, encoding="utf-8", errors="replace") as f:
            parsed = parse_stream(f.read().splitlines())

        ws_checks = {}
        if os.path.isfile(verify_path):
            with open(verify_path, encoding="utf-8") as f:
                ws_checks = json.load(f)

        row = _strip_internal_fields(parsed)
        row["scenario"] = scenario_id
        row["rep"] = rep
        if arm is not None:
            row["arm"] = arm
        for keep in ("model", "fanout", "exit_code", "timed_out", "wall_s", "stderr_tail"):
            if keep in prev:
                row[keep] = prev[keep]
        if "fanout" not in row:
            row["fanout"] = fanout

        valid = run_valid(row)
        verification = verify_scenario(
            scenario_id,
            parsed,
            workspace_checks=ws_checks,
            fanout=fanout,
            valid=valid,
        )
        row["valid"] = valid
        row["passed"] = bool(verification["passed"])
        row["verification"] = verification
        for field in ("final_text", "stderr_tail", "notices", "errors", "verification"):
            if field in row:
                row[field] = scrub(row[field], secrets=secrets)
        rebuilt.append(row)

    with open(results_path, "w", encoding="utf-8") as f:
        for row in rebuilt:
            f.write(json.dumps(row) + "\n")

    print(f"reparsed {len(rebuilt)} rows", flush=True)
    return 0


# ---------------------------------------------------------------------------
# Statistical analysis, bootstrap CIs, noise floor, and regression gate
# ---------------------------------------------------------------------------

def _median(xs):
    if not xs:
        return None
    s = sorted(xs)
    n = len(s)
    mid = n // 2
    return float(s[mid]) if n % 2 else (s[mid - 1] + s[mid]) / 2.0


def _clean_float(val):
    if val is None or not math.isfinite(val):
        return None
    return float(val)


def _metric_summary(xs, alpha=0.05, n_boot=10000):
    if not xs:
        return {
            "n": 0,
            "mean": None,
            "median": None,
            "ci95": [None, None],
            "degeneracy": ci_degeneracy([]),
        }
    mean_v, lo, hi = bootstrap_ci(xs, n_boot=n_boot, alpha=alpha)
    return {
        "n": len(xs),
        "mean": _clean_float(mean_v),
        "median": _median(xs),
        "ci95": [_clean_float(lo), _clean_float(hi)],
        "degeneracy": ci_degeneracy(xs),
    }


def _per_repeat_pass_rates(rows):
    by_rep = collections.defaultdict(list)
    for r in rows:
        by_rep[r.get("rep", 0)].append(1.0 if r.get("passed") else 0.0)
    return [sum(vs) / len(vs) for _rep, vs in sorted(by_rep.items()) if vs]


def _summarize_group(rows, alpha=0.05, n_boot=10000):
    valid_rows = [r for r in rows if run_valid(r)]
    n_total = len(rows)
    n_valid = len(valid_rows)
    n_passed = sum(1 for r in rows if r.get("passed"))

    pass_rates = _per_repeat_pass_rates(rows)
    return {
        "n_total": n_total,
        "n_valid": n_valid,
        "n_invalid": n_total - n_valid,
        "n_passed": n_passed,
        "pass_rate": _metric_summary(pass_rates, alpha=alpha, n_boot=n_boot),
        "input_tokens": _metric_summary([float(r["input_tokens"]) for r in valid_rows], alpha=alpha, n_boot=n_boot),
        "output_tokens": _metric_summary([float(r["output_tokens"]) for r in valid_rows], alpha=alpha, n_boot=n_boot),
        "cost_usd": _metric_summary([int(r.get("cost_nano_usd", 0) or 0) / 1e9 for r in valid_rows], alpha=alpha, n_boot=n_boot),
        "wall_s": _metric_summary([float(r["wall_s"]) for r in valid_rows], alpha=alpha, n_boot=n_boot),
        "tool_errors": _metric_summary([float(r["tool_errors"]) for r in valid_rows], alpha=alpha, n_boot=n_boot),
        "total_spend_usd": sum(int(r.get("cost_nano_usd", 0) or 0) for r in rows) / 1e9,
    }


def _paired_comparison(cand_rows, base_rows, alpha=0.05, n_boot=10000):
    """Align (scenario, rep) pairs between candidate and baseline and compute deltas."""
    cand_map = {(r["scenario"], r["rep"]): r for r in cand_rows}
    base_map = {(r["scenario"], r["rep"]): r for r in base_rows}
    common_keys = sorted(set(cand_map) & set(base_map))

    by_rep = collections.defaultdict(list)
    valid_pairs = []
    for key in common_keys:
        _scenario_id, rep = key
        c = cand_map[key]
        b = base_map[key]
        by_rep[rep].append((1.0 if c.get("passed") else 0.0) - (1.0 if b.get("passed") else 0.0))
        if run_valid(c) and run_valid(b):
            valid_pairs.append((c, b))

    # Per-repeat pass-rate deltas (matching bench/mh/stats.py aligned_deltas):
    # each repeat aggregates across the common scenarios in that repeat so a
    # single broken scenario produces a consistent negative delta every repeat.
    pass_deltas = [sum(ds) / len(ds) for _rep, ds in sorted(by_rep.items()) if ds]

    def delta_entry(ds):
        s = _metric_summary(ds, alpha=alpha, n_boot=n_boot)
        lo, hi = s["ci95"]
        s["excludes_zero"] = bool(ds) and lo is not None and hi is not None and (lo > 0 or hi < 0)
        s["median_abs_diff"] = _median([abs(d) for d in ds])
        return s

    metrics = {
        "pass_rate": delta_entry(pass_deltas),
        "input_tokens": delta_entry([float(c["input_tokens"]) - float(b["input_tokens"]) for c, b in valid_pairs]),
        "output_tokens": delta_entry([float(c["output_tokens"]) - float(b["output_tokens"]) for c, b in valid_pairs]),
        "cost_usd": delta_entry([
            (int(c.get("cost_nano_usd", 0) or 0) - int(b.get("cost_nano_usd", 0) or 0)) / 1e9
            for c, b in valid_pairs
        ]),
        "wall_s": delta_entry([float(c["wall_s"]) - float(b["wall_s"]) for c, b in valid_pairs]),
        "tool_errors": delta_entry([float(c["tool_errors"]) - float(b["tool_errors"]) for c, b in valid_pairs]),
    }
    return {
        "n_paired": len(common_keys),
        "n_valid_paired": len(valid_pairs),
        "metrics": metrics,
    }


def _evaluate_gate(overall, baseline_comp=None, min_pass_rate=None):
    reasons = []
    if min_pass_rate is not None:
        n_total = overall["n_total"]
        actual = (overall["n_passed"] / n_total) if n_total else 0.0
        if actual < min_pass_rate:
            reasons.append(
                f"pass_rate {actual:.3f} ({overall['n_passed']}/{n_total}) < min_pass_rate {min_pass_rate:.3f}"
            )

    if baseline_comp is not None:
        m = baseline_comp["metrics"]
        pr = m["pass_rate"]
        if pr["n"] >= 2 and pr["ci95"][1] is not None and pr["ci95"][1] < 0:
            reasons.append(
                f"pass_rate regressed vs baseline: mean delta {pr['mean']:+.3f} "
                f"(95% CI [{pr['ci95'][0]:+.3f}, {pr['ci95'][1]:+.3f}])"
            )
        for higher_is_worse in ("tool_errors", "input_tokens", "output_tokens", "cost_usd", "wall_s"):
            d = m[higher_is_worse]
            if d["n"] >= 2 and d["ci95"][0] is not None and d["ci95"][0] > 0:
                reasons.append(
                    f"{higher_is_worse} regressed vs baseline: mean delta {d['mean']:+.4g} "
                    f"(95% CI [{d['ci95'][0]:+.4g}, {d['ci95'][1]:+.4g}])"
                )

    return {
        "failed": len(reasons) > 0,
        "reasons": reasons,
    }


def analyze_rows(rows, baseline_rows=None, min_pass_rate=None, wire_facts=None, alpha=0.05, n_boot=10000):
    """Compute per-scenario and overall metrics, noise-floor deltas, and regression gate."""
    by_scenario = collections.defaultdict(list)
    for r in rows:
        by_scenario[r["scenario"]].append(r)

    scenarios_out = {}
    for sid in sorted(by_scenario):
        scenarios_out[sid] = _summarize_group(by_scenario[sid], alpha=alpha, n_boot=n_boot)

    overall = _summarize_group(rows, alpha=alpha, n_boot=n_boot)

    noise_floor = None
    arms_present = {r.get("arm") for r in rows if r.get("arm")}
    if {"A", "B"}.issubset(arms_present):
        arm_a = [r for r in rows if r.get("arm") == "A"]
        arm_b = [r for r in rows if r.get("arm") == "B"]
        noise_floor = {
            "arm_A": _summarize_group(arm_a, alpha=alpha, n_boot=n_boot),
            "arm_B": _summarize_group(arm_b, alpha=alpha, n_boot=n_boot),
            "delta_B_minus_A": _paired_comparison(arm_b, arm_a, alpha=alpha, n_boot=n_boot),
        }

    baseline_comp = None
    if baseline_rows is not None:
        baseline_comp = _paired_comparison(rows, baseline_rows, alpha=alpha, n_boot=n_boot)

    gate = _evaluate_gate(overall, baseline_comp=baseline_comp, min_pass_rate=min_pass_rate)

    return {
        "overall": overall,
        "scenarios": scenarios_out,
        "noise_floor": noise_floor,
        "baseline_comparison": baseline_comp,
        "wire_facts": wire_facts,
        "gate": gate,
    }


def _fmt_ci(summary, fmt=".1f"):
    mean_v = summary.get("mean")
    lo, hi = summary.get("ci95", [None, None])
    if mean_v is None or lo is None or hi is None:
        return "n/a"
    deg = " *" if summary.get("degeneracy") else ""
    return f"{mean_v:{fmt}} [{lo:{fmt}}, {hi:{fmt}}]{deg}"


def format_summary_table(report):
    lines = ["===================== LIVE BENCHMARK SUMMARY ====================="]
    header = (
        f"{'Scenario':<26} {'Pass':>7} {'PassRate (95% CI)':<26} "
        f"{'InTok (95% CI)':<28} {'OutTok (95% CI)':<24} {'Wall s (95% CI)':<24} {'ToolErr (95% CI)':<20}"
    )
    lines.append(header)
    lines.append("-" * len(header))

    def fmt_row(label, g):
        ratio = f"{g['n_passed']}/{g['n_total']}"
        return (
            f"{label:<26} {ratio:>7} {_fmt_ci(g['pass_rate'], '.2f'):<26} "
            f"{_fmt_ci(g['input_tokens'], '.0f'):<28} {_fmt_ci(g['output_tokens'], '.0f'):<24} "
            f"{_fmt_ci(g['wall_s'], '.1f'):<24} {_fmt_ci(g['tool_errors'], '.1f'):<20}"
        )

    for sid, g in report["scenarios"].items():
        lines.append(fmt_row(sid, g))
    lines.append("-" * len(header))
    lines.append(fmt_row("OVERALL", report["overall"]))

    # Degeneracy notes
    deg_notes = []
    for label, g in list(report["scenarios"].items()) + [("OVERALL", report["overall"])]:
        note = g["pass_rate"].get("degeneracy")
        if note:
            deg_notes.append(f"  * {label} pass_rate: {note}")
    if deg_notes:
        lines.append("\nCI degeneracy notes (*):")
        lines.extend(deg_notes)

    if report.get("noise_floor"):
        nf = report["noise_floor"]["delta_B_minus_A"]
        lines.append("\nNoise floor (B - A paired):")
        for metric_name, d in nf["metrics"].items():
            lines.append(
                f"  {metric_name:<14} mean={_fmt_ci(d, '+.3f')} "
                f"MAD={d['median_abs_diff'] if d['median_abs_diff'] is not None else 'n/a'}"
            )

    if report.get("baseline_comparison"):
        bc = report["baseline_comparison"]
        lines.append(f"\nBaseline comparison (candidate - baseline, n_paired={bc['n_paired']}):")
        for metric_name, d in bc["metrics"].items():
            flag = " [EXCLUDES 0]" if d["excludes_zero"] else ""
            lines.append(f"  {metric_name:<14} {_fmt_ci(d, '+.3f')}{flag}")

    gate = report["gate"]
    lines.append("\nGate: " + ("FAILED" if gate["failed"] else "PASS"))
    for reason in gate["reasons"]:
        lines.append(f"  - {reason}")
    return "\n".join(lines)


def cmd_analyze(args):
    rows = _load_runs(args.out)
    if not rows:
        sys.stderr.write(f"error: no rows found in {os.path.join(args.out, 'runs.jsonl')}\n")
        return 1
    baseline_rows = _load_runs(args.baseline) if args.baseline else None
    wire_facts = analyze_wire_log(os.path.join(args.out, "gemini-wire.log"))
    report = analyze_rows(
        rows,
        baseline_rows=baseline_rows,
        min_pass_rate=args.min_pass_rate,
        wire_facts=wire_facts,
    )
    if args.json_out:
        with open(args.json_out, "w", encoding="utf-8") as f:
            json.dump(report, f, indent=2)
    print(format_summary_table(report), flush=True)
    print("\n" + json.dumps(report, indent=2), flush=True)
    return 1 if report["gate"]["failed"] else 0


# ---------------------------------------------------------------------------
# CLI entrypoint
# ---------------------------------------------------------------------------

def build_parser():
    ap = argparse.ArgumentParser(description="Live multi-agent benchmark runner for Manvi (stdlib only)")
    sub = ap.add_subparsers(dest="cmd", required=True)

    r = sub.add_parser("run", help="Run live Gemini scenarios in isolated scratch workspaces")
    r.add_argument("--out", default=DEFAULT_OUT, help="Output directory for runs.jsonl and raw/ transcripts")
    r.add_argument("--model", default=DEFAULT_MODEL, help="Gemini model name")
    r.add_argument("--fanout", type=int, default=DEFAULT_FANOUT, help="Max concurrent sub-agents")
    r.add_argument("--max-steps", type=int, default=DEFAULT_MAX_STEPS, help="Step ceiling per turn")
    r.add_argument("--timeout", default=DEFAULT_TIMEOUT, help="Per-trial timeout duration (e.g. 15m)")
    r.add_argument("--repeat", type=int, default=3, help="Number of repeats per scenario")
    r.add_argument("--scenarios", default="", help="Comma-separated subset of scenario IDs to run")
    r.add_argument("--budget-usd", type=float, default=5.0, help="Stop before starting new trials once spend reaches this USD budget")
    r.add_argument("--noise-floor", action="store_true", help="Run two identical arms (A and B) per repeat to measure live noise floor")
    r.add_argument("--no-proxy-capture", action="store_true", help="Talk to upstream directly without geminiproxy")
    r.add_argument("--upstream", default=DEFAULT_UPSTREAM, help="Upstream Gemini API base host")
    r.add_argument("--proxy-addr", default=DEFAULT_PROXY_ADDR, help="Local geminiproxy listen address")
    r.add_argument("--env-file", default=None, help="Path to .env.local credential file")
    r.add_argument("--manvi", default=None, help="Path to prebuilt manvi binary (skips go build)")
    r.add_argument("--geminiproxy", default=None, help="Path to prebuilt geminiproxy binary")
    r.add_argument("--skip-probe", action="store_true", help="Skip `manvi probe gemini` before trials")
    r.add_argument("--baseline", default=None, help="Baseline output directory for regression gate")
    r.add_argument("--min-pass-rate", type=float, default=None, help="Minimum overall pass rate threshold [0.0, 1.0]")

    q = sub.add_parser("reparse", help="Re-grade saved raw/*.ndjson and raw/*.verify.json without calling manvi")
    q.add_argument("--out", required=True, help="Output directory containing runs.jsonl and raw/")

    n = sub.add_parser("analyze", help="Compute bootstrap CIs, degeneracy diagnostics, and regression gate")
    n.add_argument("--out", required=True, help="Output directory containing runs.jsonl")
    n.add_argument("--baseline", default=None, help="Baseline output directory for paired delta comparison")
    n.add_argument("--min-pass-rate", type=float, default=None, help="Minimum overall pass rate threshold [0.0, 1.0]")
    n.add_argument("--json-out", default=None, help="Optional path to write JSON analysis report")
    return ap


def main(argv=None):
    ap = build_parser()
    args = ap.parse_args(argv)
    return {"run": cmd_run, "reparse": cmd_reparse, "analyze": cmd_analyze}[args.cmd](args)


if __name__ == "__main__":
    sys.exit(main())
