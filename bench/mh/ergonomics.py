"""Transcript ergonomics scorer, paired bootstrap comparator, and report loader
shared by bench/compare.py and bench/batching/run_batching.py.

Supports three modes:
  1. Precomputed JSON report (`--ergonomics-json`).
  2. External unified ergonomics CLI (`--ergonomics-cli`).
  3. Deterministic in-repo Python scoring of `manvi-ndjson` transcripts
     (`--ergonomics-dir`, optionally paired against a committed `ergonomics.v1`
     baseline JSON via `--ergonomics-baseline-json`, or paired across two
     directories or arms).

With no ergonomics source configured, `load_ergonomics_report` returns None so
callers keep their existing output schema and exit behavior.
"""

import json
import os
import posixpath
import random
import re
import subprocess
import tempfile

# The CLI scores a directory of transcripts; ten minutes bounds a hung binary
# without cutting off a large but healthy run.
DEFAULT_TIMEOUT_S = 600.0

SCHEMA_VERSION = "ergonomics.v1"
FORMAT_MANVI = "manvi-ndjson"

ERGONOMICS_METRICS = (
    "calls_to_first_useful_answer",
    "wrong_tool_rate",
    "grep_fallback_rate",
    "tool_output_tokens",
)

# Fixed defaults matching bench/baselines/ergonomics/manifest.json.
DEFAULT_BOOTSTRAP_SEED = 20261215
DEFAULT_BOOTSTRAP_SAMPLES = 10000
DEFAULT_ALPHA = 0.05

_VALID_MANVI_KINDS = frozenset({
    "session.start",
    "turn.start",
    "assistant.text",
    "assistant.reasoning",
    "tool.start",
    "tool.result",
    "approval.request",
    "approval.decided",
    "policy.decision",
    "lease.change",
    "turn.usage",
    "turn.end",
    "run.report",
    "error",
    "notice",
    "harness.message",
    "step.usage",
    "verify.report",
    "diagnostic",
    "status",
})

_CMD_SPLIT_RE = re.compile(r"\|\||&&|[;|&\n()`]|\$\(")

_GREP_BINS = frozenset({
    "grep", "rg", "ripgrep", "egrep", "fgrep", "ag", "ack",
})

_DEVMAP_BINS = frozenset({
    "devmap", "dcstore", "dcverify", "devcouncil",
    "waylode-mcp", "gitpulse-mcp", "waylode-hook", "gitpulse-hook",
})

_SHELL_WRAPPERS = frozenset({
    "env", "exec", "command", "time", "nohup",
    "xargs", "sudo", "npx", "bunx",
})

_GREP_TOOLS = frozenset({"grep", "ripgrep", "rg", "devcouncil_grep", "dcgrep"})
_READ_TOOLS = frozenset({"read", "read_file", "devcouncil_read_file"})
_EDIT_TOOLS = frozenset({
    "edit", "write", "multiedit", "notebookedit", "edit_file", "write_file",
    "patch_file", "devcouncil_write_file", "devcouncil_edit_file",
    "devcouncil_patch_file", "devcouncil_delete_file",
})
_GLOB_TOOLS = frozenset({
    "glob", "find_files", "devcouncil_find_files", "list_dir", "devcouncil_list_dir",
})
_BATCH_TOOLS = frozenset({"devcouncil_batch", "devcouncil_script"})
_DEVMAP_TOOLS = frozenset({
    "devcouncil_code", "devcouncil_code_dead", "devcouncil_code_extended",
    "devcouncil_graph_context", "devcouncil_graph_query", "devcouncil_impact",
})
_SHELL_TOOLS = frozenset({
    "bash", "shell", "exec", "devcouncil_bash", "devcouncil_shell",
    "devcouncil_exec", "devcouncil_exec_command", "run_command", "run_shell",
})

# Markers identifying wrong-tool, schema, policy-denial, or harness-refusal
# failures in tool results without counting routine runtime errors (e.g.,
# failing tests, grep exit-1, or missing files).
WRONG_TOOL_MARKERS = (
    "refused, not run:",
    "harness: refused",
    "call was refused",
    "tool call refused",
    "refused by the gate",
    "refused by policy",
    "denied by policy",
    "policy denied",
    "blocked by policy",
    "policy refusal",
    "not allowed by policy",
    "permission denied by policy",
    "unknown tool",
    "tool not found",
    "invalid tool",
    "no such tool",
    "tool not allowed",
    "tool is not active",
    "not active in this session",
    "invalid arguments",
    "invalid input",
    "input validation",
    "schema validation",
    "missing required",
    "additional properties",
    "additionalproperties",
)

_DEVCOUNCIL_NAME_RE = re.compile(r"^(.+)\.(\d+)\.([^.]+)\.(?:jsonl|ndjson)$")
_MANVI_BATCH_NAME_RE = re.compile(r"^(.+)-r(\d+)-([^-]+)\.(?:jsonl|ndjson)$")
_MANVI_BENCH_NAME_RE = re.compile(r"^(.+)\.rep(\d+)\.(?:jsonl|ndjson)$")
_SKIP_FILENAMES = frozenset({"runs.jsonl", "ledger.jsonl", "summary.json"})


class ErgonomicsError(RuntimeError):
    """The ergonomics report could not be produced. Never an empty report."""


def estimate_tokens(text):
    """Deterministic offline token estimate: 0 for empty, else ceil(utf8_bytes / 4)."""
    if not text:
        return 0
    n = len(text.encode("utf-8"))
    return (n + 3) // 4


def _extract_shell_command(args):
    if not isinstance(args, dict):
        return ""
    for k in ("command", "cmd"):
        val = args.get(k)
        if isinstance(val, str):
            return val
    return ""


def _shell_command_words(cmd):
    out = []
    for part in _CMD_SPLIT_RE.split(cmd or ""):
        words = part.split()
        while words:
            w = words[0]
            if ("=" in w and not w.startswith("=")) or w in _SHELL_WRAPPERS:
                words = words[1:]
                continue
            break
        if words:
            out.append(words)
    return out


def _shell_runs_grep(cmd):
    for words in _shell_command_words(cmd):
        base = posixpath.basename(words[0].strip("\"'"))
        if base in _GREP_BINS:
            return True
        if base == "git" and len(words) > 1 and words[1].strip("\"'") == "grep":
            return True
    return False


def _shell_runs_devmap(cmd):
    for words in _shell_command_words(cmd):
        base = posixpath.basename(words[0].strip("\"'"))
        if base in _DEVMAP_BINS:
            return True
    return False


def classify_tool(name, args=None):
    """Map a tool name (and shell arguments) into its canonical ergonomics family."""
    lower = (name or "").strip().lower()
    if lower in _GREP_TOOLS:
        return "grep"
    if lower in _READ_TOOLS:
        return "read"
    if lower in _EDIT_TOOLS:
        return "edit"
    if lower in _GLOB_TOOLS:
        return "glob"
    if lower in _BATCH_TOOLS:
        return "batch"
    if lower in _DEVMAP_TOOLS:
        return "devmap"
    if lower in _SHELL_TOOLS:
        cmd = _extract_shell_command(args)
        if _shell_runs_grep(cmd):
            return "grep"
        if _shell_runs_devmap(cmd):
            return "devmap"
        return "shell"
    if (
        lower.startswith("mcp__devmap__")
        or lower.startswith("mcp__waylode__")
        or lower.startswith("mcp__gitpulse__")
        or lower.startswith("devmap_")
        or "devmap" in lower
    ):
        return "devmap"
    return "other"


def unpack_batch_calls(args):
    """Safely extract (tool, args) pairs from a devcouncil_batch arguments payload."""
    if isinstance(args, str):
        try:
            args = json.loads(args)
        except ValueError:
            return []
    if not isinstance(args, dict):
        return []
    calls = args.get("calls")
    if not isinstance(calls, list):
        return []
    out = []
    for item in calls:
        if not isinstance(item, dict):
            continue
        inner_tool = item.get("tool")
        if not isinstance(inner_tool, str) or not inner_tool.strip():
            continue
        inner_args = item.get("args")
        if isinstance(inner_args, str):
            try:
                parsed = json.loads(inner_args)
            except ValueError:
                parsed = None
            inner_args = parsed if isinstance(parsed, dict) else None
        elif not isinstance(inner_args, dict):
            inner_args = None
        out.append((inner_tool, inner_args))
    return out


def is_wrong_tool_result(text):
    """True when tool output text contains a wrong-tool, schema, or policy-refusal marker."""
    if not text:
        return False
    lower = text.lower()
    return any(marker in lower for marker in WRONG_TOOL_MARKERS)


def parse_transcript_filename(path):
    """Extract (task_id, rep, arm) from manvibench, batching, or DevCouncil filenames."""
    base = os.path.basename(path)
    m = _DEVCOUNCIL_NAME_RE.match(base)
    if m:
        return m.group(1), int(m.group(2)), m.group(3)
    m = _MANVI_BATCH_NAME_RE.match(base)
    if m:
        return m.group(1), int(m.group(2)), m.group(3)
    m = _MANVI_BENCH_NAME_RE.match(base)
    if m:
        inferred_arm = ""
        parent = os.path.dirname(os.path.normpath(path))
        if os.path.basename(parent) == "transcripts":
            arm_dir = os.path.basename(os.path.dirname(parent))
            if arm_dir and arm_dir not in (".", "..", os.sep):
                inferred_arm = arm_dir
        return m.group(1), int(m.group(2)), inferred_arm
    stem, _ = os.path.splitext(base)
    return stem, 0, ""


def score_manvi_transcript_lines(lines, source_path="", task_id="", rep=0, arm=""):
    """Parse Manvi NDJSON lines and compute one `ergonomics.v1` run record."""
    bad_lines = 0
    total_tool_calls = 0
    wrong_tool_calls = 0
    devmap_calls = 0
    grep_calls = 0
    grep_fallback_calls = 0
    tool_output_bytes = 0
    tool_output_tokens = 0

    saw_structured_or_error = False
    found_first_useful = False
    tool_calls_before_first_useful = 0
    calls_to_first_useful = 0
    final_chunks = []
    saw_turn_end = False

    def _record_final(chunks):
        nonlocal found_first_useful, calls_to_first_useful
        final_text = "".join(chunks)
        if final_text.strip() and not found_first_useful:
            found_first_useful = True
            calls_to_first_useful = tool_calls_before_first_useful

    for raw_line in lines:
        line = raw_line.strip()
        if not line:
            continue
        try:
            obj = json.loads(line)
        except ValueError:
            bad_lines += 1
            continue
        if not isinstance(obj, dict):
            bad_lines += 1
            continue
        kind = obj.get("kind")
        if not isinstance(kind, str) or not kind or kind not in _VALID_MANVI_KINDS:
            bad_lines += 1
            continue
        agent = obj.get("agent")
        if isinstance(agent, str) and agent:
            # Skip sub-agent lines to match Manvi's parent-only accounting.
            continue

        if kind == "tool.start":
            tool = obj.get("tool")
            if not isinstance(tool, str) or not tool:
                bad_lines += 1
                continue
            raw_args = obj.get("arguments")
            args = raw_args if isinstance(raw_args, dict) else None
            canonical = classify_tool(tool, args)
            total_tool_calls += 1
            if not found_first_useful:
                tool_calls_before_first_useful += 1
            if canonical == "devmap":
                devmap_calls += 1
                saw_structured_or_error = True
            elif canonical == "batch":
                if tool.strip().lower() == "devcouncil_batch":
                    for inner_tool, inner_args in unpack_batch_calls(raw_args):
                        inner_canonical = classify_tool(inner_tool, inner_args)
                        if inner_canonical == "devmap":
                            devmap_calls += 1
                            saw_structured_or_error = True
                        elif inner_canonical == "grep":
                            grep_calls += 1
                            if saw_structured_or_error:
                                grep_fallback_calls += 1
                saw_structured_or_error = True
            elif canonical == "grep":
                grep_calls += 1
                if saw_structured_or_error:
                    grep_fallback_calls += 1
        elif kind == "tool.result":
            # Final answer text is assistant.text emitted after the last tool result.
            final_chunks = []
            text = obj.get("text")
            if not isinstance(text, str):
                text = ""
            out_bytes = len(text.encode("utf-8"))
            tool_output_bytes += out_bytes
            tool_output_tokens += (out_bytes + 3) // 4 if out_bytes > 0 else 0
            if is_wrong_tool_result(text):
                wrong_tool_calls += 1
                saw_structured_or_error = True
        elif kind == "assistant.text":
            text = obj.get("text")
            if isinstance(text, str) and text:
                final_chunks.append(text)
        elif kind == "turn.end":
            saw_turn_end = True
            _record_final(final_chunks)
            final_chunks = []

    if not saw_turn_end:
        _record_final(final_chunks)

    if not found_first_useful:
        calls_to_first_useful = total_tool_calls

    wrong_tool_rate = (wrong_tool_calls / total_tool_calls) if total_tool_calls > 0 else 0.0
    grep_fallback_rate = (grep_fallback_calls / total_tool_calls) if total_tool_calls > 0 else 0.0

    rec = {
        "source_format": FORMAT_MANVI,
        "task_id": task_id,
        "rep": int(rep),
        "calls_to_first_useful_answer": calls_to_first_useful,
        "wrong_tool_rate": wrong_tool_rate,
        "grep_fallback_rate": grep_fallback_rate,
        "tool_output_tokens": tool_output_tokens,
        "tool_output_bytes": tool_output_bytes,
        "total_tool_calls": total_tool_calls,
        "wrong_tool_calls": wrong_tool_calls,
        "devmap_calls": devmap_calls,
        "grep_calls": grep_calls,
        "grep_fallback_calls": grep_fallback_calls,
        "has_useful_answer": found_first_useful,
        "bad_lines": bad_lines,
    }
    if source_path:
        rec["source_path"] = source_path
    if arm:
        rec["arm"] = arm
    return rec


def score_manvi_transcript_file(path, arm_override="", relative_to=None):
    """Read and score a single Manvi NDJSON transcript file."""
    task_id, rep, inferred_arm = parse_transcript_filename(path)
    arm = arm_override or inferred_arm
    if relative_to:
        source_path = os.path.relpath(path, relative_to).replace(os.sep, "/")
    else:
        source_path = path
    try:
        with open(path, encoding="utf-8", errors="replace") as f:
            return score_manvi_transcript_lines(
                f, source_path=source_path, task_id=task_id, rep=rep, arm=arm,
            )
    except OSError as e:
        raise ErgonomicsError(f"failed to read transcript {path}: {e}") from None


def _discover_transcript_files(target):
    if not os.path.exists(target):
        raise ErgonomicsError(f"transcript path does not exist: {target}")
    if not os.path.isdir(target):
        return [target]
    files = []
    for root, dirs, names in os.walk(target):
        dirs.sort()
        for name in sorted(names):
            lower = name.lower()
            if lower in _SKIP_FILENAMES:
                continue
            _, ext = os.path.splitext(lower)
            if ext in (".jsonl", ".ndjson"):
                files.append(os.path.join(root, name))
    files.sort()
    return files


def _mean(vals):
    if not vals:
        return 0.0
    return sum(vals) / len(vals)


def _median(vals):
    if not vals:
        return 0.0
    s = sorted(vals)
    n = len(s)
    mid = n // 2
    if n % 2 == 1:
        return float(s[mid])
    return (s[mid - 1] + s[mid]) / 2.0


def _quantile_sorted(sorted_vals, q):
    if not sorted_vals:
        return 0.0
    idx = int(q * len(sorted_vals))
    if idx < 0:
        idx = 0
    if idx >= len(sorted_vals):
        idx = len(sorted_vals) - 1
    return float(sorted_vals[idx])


def _normalize_bootstrap_params(samples, alpha, seed):
    if not samples or samples <= 0:
        samples = DEFAULT_BOOTSTRAP_SAMPLES
    if alpha is None or alpha <= 0.0 or alpha >= 1.0:
        alpha = DEFAULT_ALPHA
    if seed is None or seed == 0:
        seed = DEFAULT_BOOTSTRAP_SEED
    return int(samples), float(alpha), int(seed)


def bootstrap_ci(vals, samples=DEFAULT_BOOTSTRAP_SAMPLES, alpha=DEFAULT_ALPHA,
                 seed=DEFAULT_BOOTSTRAP_SEED, stream=0):
    """Deterministic percentile bootstrap returning (mean, lo, hi)."""
    samples, alpha, seed = _normalize_bootstrap_params(samples, alpha, seed)
    xs = [float(v) for v in vals]
    n = len(xs)
    if n == 0:
        return 0.0, 0.0, 0.0
    m = _mean(xs)
    if n == 1:
        return m, m, m
    if all(v == xs[0] for v in xs):
        return m, m, m
    rng = random.Random(seed * 1000003 + stream)
    boot = []
    for _ in range(samples):
        total = 0.0
        for _ in range(n):
            total += xs[rng.randrange(n)]
        boot.append(total / n)
    boot.sort()
    lo = _quantile_sorted(boot, alpha / 2.0)
    hi = _quantile_sorted(boot, 1.0 - alpha / 2.0)
    return m, lo, hi


def bootstrap_unpaired_diff_ci(base_vals, cand_vals, samples=DEFAULT_BOOTSTRAP_SAMPLES,
                               alpha=DEFAULT_ALPHA, seed=DEFAULT_BOOTSTRAP_SEED, stream=0):
    """Deterministic unpaired bootstrap CI for mean(cand) - mean(base)."""
    samples, alpha, seed = _normalize_bootstrap_params(samples, alpha, seed)
    bs = [float(v) for v in base_vals]
    cs = [float(v) for v in cand_vals]
    nb, nc = len(bs), len(cs)
    if nb == 0 or nc == 0:
        return 0.0, 0.0, 0.0
    diff = _mean(cs) - _mean(bs)
    if nb == 1 and nc == 1:
        return diff, diff, diff
    if all(v == bs[0] for v in bs) and all(v == cs[0] for v in cs):
        return diff, diff, diff
    rng = random.Random(seed * 1000003 + stream)
    boot = []
    for _ in range(samples):
        sb = sum(bs[rng.randrange(nb)] for _ in range(nb)) / nb
        sc = sum(cs[rng.randrange(nc)] for _ in range(nc)) / nc
        boot.append(sc - sb)
    boot.sort()
    lo = _quantile_sorted(boot, alpha / 2.0)
    hi = _quantile_sorted(boot, 1.0 - alpha / 2.0)
    return diff, lo, hi


def _summarize_metric(vals, samples, alpha, seed, stream):
    samples, alpha, seed = _normalize_bootstrap_params(samples, alpha, seed)
    m, lo, hi = bootstrap_ci(vals, samples=samples, alpha=alpha, seed=seed, stream=stream)
    return {
        "n": len(vals),
        "mean": m,
        "median": _median(vals),
        "ci95": [lo, hi],
        "ci_level": round(1.0 - alpha, 6),
    }


def _summarize_paired_delta(diffs, samples, alpha, seed, stream):
    samples, alpha, seed = _normalize_bootstrap_params(samples, alpha, seed)
    m, lo, hi = bootstrap_ci(diffs, samples=samples, alpha=alpha, seed=seed, stream=stream)
    pos = sum(1 for d in diffs if d > 0)
    neg = sum(1 for d in diffs if d < 0)
    zero = sum(1 for d in diffs if d == 0)
    crosses = (len(diffs) == 0) or (lo <= 0.0 and hi >= 0.0)
    direction = "inconclusive"
    if diffs:
        if lo > 0.0:
            direction = "increase"
        elif hi < 0.0:
            direction = "decrease"
    return {
        "n": len(diffs),
        "mean": m,
        "median": _median(diffs),
        "ci95": [lo, hi],
        "ci_level": round(1.0 - alpha, 6),
        "positive": pos,
        "negative": neg,
        "zero": zero,
        "crosses_zero": crosses,
        "excludes_zero": not crosses,
        "direction": direction,
    }


def _summarize_unpaired_delta(base_vals, cand_vals, samples, alpha, seed, stream):
    samples, alpha, seed = _normalize_bootstrap_params(samples, alpha, seed)
    m, lo, hi = bootstrap_unpaired_diff_ci(
        base_vals, cand_vals, samples=samples, alpha=alpha, seed=seed, stream=stream,
    )
    n = min(len(base_vals), len(cand_vals))
    crosses = (n == 0) or (lo <= 0.0 and hi >= 0.0)
    direction = "inconclusive"
    if n > 0:
        if lo > 0.0:
            direction = "increase"
        elif hi < 0.0:
            direction = "decrease"
    med = (_median(cand_vals) - _median(base_vals)) if n > 0 else 0.0
    return {
        "n": n,
        "mean": m,
        "median": med,
        "ci95": [lo, hi],
        "ci_level": round(1.0 - alpha, 6),
        "positive": 0,
        "negative": 0,
        "zero": 0,
        "crosses_zero": crosses,
        "excludes_zero": not crosses,
        "direction": direction,
    }


def aggregate_runs(runs, bootstrap_samples=DEFAULT_BOOTSTRAP_SAMPLES,
                   alpha=DEFAULT_ALPHA, bootstrap_seed=DEFAULT_BOOTSTRAP_SEED):
    """Aggregate all 4 canonical metrics across a list of `ergonomics.v1` run dicts."""
    calls = [float(r["calls_to_first_useful_answer"]) for r in runs]
    wrong = [float(r["wrong_tool_rate"]) for r in runs]
    grep = [float(r["grep_fallback_rate"]) for r in runs]
    out_tok = [float(r["tool_output_tokens"]) for r in runs]
    bad_lines = sum(int(r.get("bad_lines", 0) or 0) for r in runs)
    return {
        "n_runs": len(runs),
        "total_bad_lines": bad_lines,
        "calls_to_first_useful_answer": _summarize_metric(
            calls, bootstrap_samples, alpha, bootstrap_seed, 1,
        ),
        "wrong_tool_rate": _summarize_metric(
            wrong, bootstrap_samples, alpha, bootstrap_seed, 2,
        ),
        "grep_fallback_rate": _summarize_metric(
            grep, bootstrap_samples, alpha, bootstrap_seed, 3,
        ),
        "tool_output_tokens": _summarize_metric(
            out_tok, bootstrap_samples, alpha, bootstrap_seed, 4,
        ),
    }


def compare_runs(base_label, cand_label, baseline_runs, candidate_runs,
                 bootstrap_samples=DEFAULT_BOOTSTRAP_SAMPLES,
                 alpha=DEFAULT_ALPHA,
                 bootstrap_seed=DEFAULT_BOOTSTRAP_SEED):
    """Compute candidate minus baseline deltas across all 4 metrics.

    Pairs runs by `(task_id, rep)` whenever matching keys exist; otherwise
    falls back to unpaired bootstrap difference of means.
    """
    base_map = {}
    for r in baseline_runs:
        tid = r.get("task_id") or ""
        if tid:
            base_map[(tid, int(r.get("rep", 0)))] = r
    cand_map = {}
    for r in candidate_runs:
        tid = r.get("task_id") or ""
        if tid:
            cand_map[(tid, int(r.get("rep", 0)))] = r

    keys = sorted(k for k in base_map if k in cand_map)
    if keys:
        d_calls = [
            float(cand_map[k]["calls_to_first_useful_answer"])
            - float(base_map[k]["calls_to_first_useful_answer"])
            for k in keys
        ]
        d_wrong = [
            float(cand_map[k]["wrong_tool_rate"]) - float(base_map[k]["wrong_tool_rate"])
            for k in keys
        ]
        d_grep = [
            float(cand_map[k]["grep_fallback_rate"]) - float(base_map[k]["grep_fallback_rate"])
            for k in keys
        ]
        d_out = [
            float(cand_map[k]["tool_output_tokens"]) - float(base_map[k]["tool_output_tokens"])
            for k in keys
        ]
        return {
            "baseline_label": base_label,
            "candidate_label": cand_label,
            "paired": True,
            "n_pairs": len(keys),
            "calls_to_first_useful_answer": _summarize_paired_delta(
                d_calls, bootstrap_samples, alpha, bootstrap_seed, 11,
            ),
            "wrong_tool_rate": _summarize_paired_delta(
                d_wrong, bootstrap_samples, alpha, bootstrap_seed, 12,
            ),
            "grep_fallback_rate": _summarize_paired_delta(
                d_grep, bootstrap_samples, alpha, bootstrap_seed, 13,
            ),
            "tool_output_tokens": _summarize_paired_delta(
                d_out, bootstrap_samples, alpha, bootstrap_seed, 14,
            ),
        }

    b_calls = [float(r["calls_to_first_useful_answer"]) for r in baseline_runs]
    c_calls = [float(r["calls_to_first_useful_answer"]) for r in candidate_runs]
    b_wrong = [float(r["wrong_tool_rate"]) for r in baseline_runs]
    c_wrong = [float(r["wrong_tool_rate"]) for r in candidate_runs]
    b_grep = [float(r["grep_fallback_rate"]) for r in baseline_runs]
    c_grep = [float(r["grep_fallback_rate"]) for r in candidate_runs]
    b_out = [float(r["tool_output_tokens"]) for r in baseline_runs]
    c_out = [float(r["tool_output_tokens"]) for r in candidate_runs]

    return {
        "baseline_label": base_label,
        "candidate_label": cand_label,
        "paired": False,
        "n_pairs": min(len(baseline_runs), len(candidate_runs)),
        "calls_to_first_useful_answer": _summarize_unpaired_delta(
            b_calls, c_calls, bootstrap_samples, alpha, bootstrap_seed, 21,
        ),
        "wrong_tool_rate": _summarize_unpaired_delta(
            b_wrong, c_wrong, bootstrap_samples, alpha, bootstrap_seed, 22,
        ),
        "grep_fallback_rate": _summarize_unpaired_delta(
            b_grep, c_grep, bootstrap_samples, alpha, bootstrap_seed, 23,
        ),
        "tool_output_tokens": _summarize_unpaired_delta(
            b_out, c_out, bootstrap_samples, alpha, bootstrap_seed, 24,
        ),
    }


def load_runs_from_path(target, arm_override="", relative_to=None):
    """Score one Manvi NDJSON file or recursively score a directory of transcripts."""
    files = _discover_transcript_files(target)
    if not files:
        raise ErgonomicsError(f"no transcript files (.jsonl or .ndjson) found in {target}")
    rel_base = relative_to
    if rel_base is None and os.path.isdir(target):
        rel_base = target
    return [
        score_manvi_transcript_file(p, arm_override=arm_override, relative_to=rel_base)
        for p in files
    ]


def score_transcripts_dir(
    target,
    baseline_arm=None,
    candidate_arm=None,
    bootstrap_samples=DEFAULT_BOOTSTRAP_SAMPLES,
    alpha=DEFAULT_ALPHA,
    bootstrap_seed=DEFAULT_BOOTSTRAP_SEED,
    relative_to=None,
):
    """Score a transcript file or directory in-repo and emit an `ergonomics.v1` report."""
    runs = load_runs_from_path(target, relative_to=relative_to)
    rep = {
        "schema_version": SCHEMA_VERSION,
        "format": "manvi",
        "summary": aggregate_runs(
            runs,
            bootstrap_samples=bootstrap_samples,
            alpha=alpha,
            bootstrap_seed=bootstrap_seed,
        ),
    }
    by_arm = {}
    for r in runs:
        arm = r.get("arm") or ""
        if arm:
            by_arm.setdefault(arm, []).append(r)
    if by_arm:
        rep["arms"] = {
            arm: aggregate_runs(
                by_arm[arm],
                bootstrap_samples=bootstrap_samples,
                alpha=alpha,
                bootstrap_seed=bootstrap_seed,
            )
            for arm in sorted(by_arm)
        }
    if baseline_arm and candidate_arm:
        rep["comparison"] = compare_runs(
            baseline_arm,
            candidate_arm,
            by_arm.get(baseline_arm, []),
            by_arm.get(candidate_arm, []),
            bootstrap_samples=bootstrap_samples,
            alpha=alpha,
            bootstrap_seed=bootstrap_seed,
        )
    rep["runs"] = runs
    return rep


def compare_transcript_dirs(
    baseline_dir,
    candidate_dir,
    bootstrap_samples=DEFAULT_BOOTSTRAP_SAMPLES,
    alpha=DEFAULT_ALPHA,
    bootstrap_seed=DEFAULT_BOOTSTRAP_SEED,
):
    """Score baseline and candidate transcript dirs in-repo and emit a paired report."""
    base_runs = load_runs_from_path(baseline_dir, arm_override="baseline")
    cand_runs = load_runs_from_path(candidate_dir, arm_override="candidate")
    all_runs = list(base_runs) + list(cand_runs)
    return {
        "schema_version": SCHEMA_VERSION,
        "format": "manvi",
        "summary": aggregate_runs(
            all_runs,
            bootstrap_samples=bootstrap_samples,
            alpha=alpha,
            bootstrap_seed=bootstrap_seed,
        ),
        "arms": {
            "baseline": aggregate_runs(
                base_runs,
                bootstrap_samples=bootstrap_samples,
                alpha=alpha,
                bootstrap_seed=bootstrap_seed,
            ),
            "candidate": aggregate_runs(
                cand_runs,
                bootstrap_samples=bootstrap_samples,
                alpha=alpha,
                bootstrap_seed=bootstrap_seed,
            ),
        },
        "comparison": compare_runs(
            "baseline",
            "candidate",
            base_runs,
            cand_runs,
            bootstrap_samples=bootstrap_samples,
            alpha=alpha,
            bootstrap_seed=bootstrap_seed,
        ),
        "runs": all_runs,
    }


def _load_baseline_runs_from_json(baseline_json_path):
    try:
        with open(baseline_json_path, encoding="utf-8") as f:
            doc = json.load(f)
    except (OSError, ValueError) as e:
        raise ErgonomicsError(
            f"failed to read ergonomics baseline JSON {baseline_json_path}: {e}"
        ) from None
    doc = _require_report(doc, baseline_json_path)
    runs = doc.get("runs")
    if not isinstance(runs, list) or not runs:
        raise ErgonomicsError(
            f"ergonomics baseline JSON {baseline_json_path} contains no per-run 'runs' entries"
        )
    for i, r in enumerate(runs):
        if not isinstance(r, dict):
            raise ErgonomicsError(
                f"ergonomics baseline JSON {baseline_json_path} runs[{i}] is not an object"
            )
        for key in ERGONOMICS_METRICS:
            if key not in r:
                raise ErgonomicsError(
                    f"ergonomics baseline JSON {baseline_json_path} runs[{i}] missing '{key}'"
                )
    return doc, runs


def compare_against_baseline_json(
    candidate_dir,
    baseline_json_path,
    bootstrap_samples=DEFAULT_BOOTSTRAP_SAMPLES,
    alpha=DEFAULT_ALPHA,
    bootstrap_seed=DEFAULT_BOOTSTRAP_SEED,
):
    """Score candidate transcripts in-repo and compare paired against a committed
    `ergonomics.v1` baseline JSON without requiring raw baseline transcripts in git.
    """
    _, base_runs = _load_baseline_runs_from_json(baseline_json_path)
    cand_runs = load_runs_from_path(candidate_dir)
    base_summary = aggregate_runs(
        base_runs,
        bootstrap_samples=bootstrap_samples,
        alpha=alpha,
        bootstrap_seed=bootstrap_seed,
    )
    cand_summary = aggregate_runs(
        cand_runs,
        bootstrap_samples=bootstrap_samples,
        alpha=alpha,
        bootstrap_seed=bootstrap_seed,
    )
    cmp_block = compare_runs(
        "baseline",
        "candidate",
        base_runs,
        cand_runs,
        bootstrap_samples=bootstrap_samples,
        alpha=alpha,
        bootstrap_seed=bootstrap_seed,
    )
    return {
        "schema_version": SCHEMA_VERSION,
        "format": "manvi",
        "summary": cand_summary,
        "arms": {
            "baseline": base_summary,
            "candidate": cand_summary,
        },
        "comparison": cmp_block,
        "runs": cand_runs,
    }


def load_ergonomics_report(
    ergonomics_cli=None,
    ergonomics_dir=None,
    ergonomics_json=None,
    timeout_s=DEFAULT_TIMEOUT_S,
    ergonomics_baseline_dir=None,
    ergonomics_candidate_dir=None,
    ergonomics_baseline_arm=None,
    ergonomics_candidate_arm=None,
    ergonomics_baseline_json=None,
    bootstrap_samples=DEFAULT_BOOTSTRAP_SAMPLES,
    alpha=DEFAULT_ALPHA,
    bootstrap_seed=DEFAULT_BOOTSTRAP_SEED,
):
    """Return the ergonomics report dict, or None when the hook is not configured.

    Supports:
      - precomputed JSON (`ergonomics_json`),
      - external CLI (`ergonomics_cli`) with `--input` (optionally paired
        against `ergonomics_baseline_json` or arm flags) or
        `--baseline`/`--candidate`,
      - in-repo Python scoring of `manvi-ndjson` transcripts (`ergonomics_dir`,
        optionally paired against `ergonomics_baseline_json` or arm flags, or
        paired `ergonomics_baseline_dir` + `ergonomics_candidate_dir`).

    Raises ErgonomicsError when flags are incomplete or conflicting, or when
    scoring/CLI execution fails.
    """
    has_json = bool(ergonomics_json)
    has_cli = bool(ergonomics_cli)
    has_base_json = bool(ergonomics_baseline_json)
    has_base_dir = bool(ergonomics_baseline_dir)
    has_cand_dir = bool(ergonomics_candidate_dir)
    has_base_arm = bool(ergonomics_baseline_arm)
    has_cand_arm = bool(ergonomics_candidate_arm)
    has_input_dir = bool(ergonomics_dir)

    if has_json:
        if has_base_json:
            raise ErgonomicsError(
                "cannot combine --ergonomics-json with --ergonomics-baseline-json"
            )
        try:
            with open(ergonomics_json, encoding="utf-8") as f:
                return _require_report(json.load(f), ergonomics_json)
        except (OSError, ValueError) as e:
            raise ErgonomicsError(
                f"failed to read ergonomics JSON {ergonomics_json}: {e}"
            ) from None

    if has_base_dir != has_cand_dir:
        raise ErgonomicsError(
            "both --ergonomics-baseline-dir and --ergonomics-candidate-dir must be set together"
        )
    if has_base_arm != has_cand_arm:
        raise ErgonomicsError(
            "both --ergonomics-baseline-arm and --ergonomics-candidate-arm must be set together"
        )
    if has_base_dir and (has_input_dir or has_base_arm or has_base_json):
        raise ErgonomicsError(
            "cannot combine --ergonomics-baseline-dir/--ergonomics-candidate-dir "
            "with --ergonomics-dir, --ergonomics-baseline-json, or arm comparison flags"
        )

    if has_cli:
        if has_base_json and has_base_arm:
            raise ErgonomicsError(
                "cannot combine --ergonomics-baseline-json with arm comparison flags"
            )
        if not has_base_dir and not has_input_dir:
            raise ErgonomicsError(
                "--ergonomics-dir or both --ergonomics-baseline-dir and --ergonomics-candidate-dir "
                "are required when --ergonomics-cli is set"
            )
        if timeout_s is None or timeout_s <= 0:
            raise ErgonomicsError(f"ergonomics CLI timeout must be positive, got {timeout_s!r}")
        fd, tmp_path = tempfile.mkstemp(prefix="ergonomics-", suffix=".json")
        os.close(fd)
        try:
            if has_base_dir:
                cmd = [
                    ergonomics_cli, "analyze",
                    "--baseline", ergonomics_baseline_dir,
                    "--candidate", ergonomics_candidate_dir,
                    "--format", "manvi",
                    "--json-out", tmp_path,
                ]
            else:
                cmd = [
                    ergonomics_cli, "analyze",
                    "--input", ergonomics_dir,
                    "--format", "manvi",
                    "--json-out", tmp_path,
                ]
                if has_base_arm:
                    cmd.extend([
                        "--baseline-arm", ergonomics_baseline_arm,
                        "--candidate-arm", ergonomics_candidate_arm,
                    ])
            try:
                p = subprocess.run(cmd, capture_output=True, text=True, timeout=timeout_s)
            except subprocess.TimeoutExpired:
                raise ErgonomicsError(f"ergonomics CLI timed out after {timeout_s:g}s") from None
            except OSError as e:
                raise ErgonomicsError(f"ergonomics CLI could not start: {e}") from None
            if p.returncode != 0:
                tail = (p.stderr or "").strip()[-300:]
                raise ErgonomicsError(f"ergonomics CLI exited {p.returncode}: {tail}")
            try:
                with open(tmp_path, encoding="utf-8") as f:
                    report = json.load(f)
            except (OSError, ValueError) as e:
                raise ErgonomicsError(f"ergonomics CLI wrote no readable JSON report: {e}") from None
            report = _require_report(report, ergonomics_cli)
            if has_base_json and not (isinstance(report.get("comparison"), dict) and report["comparison"]):
                _, base_runs = _load_baseline_runs_from_json(ergonomics_baseline_json)
                cand_runs = report.get("runs")
                if not isinstance(cand_runs, list) or not cand_runs:
                    raise ErgonomicsError(
                        f"ergonomics CLI report from {ergonomics_cli} contains no per-run 'runs' entries"
                    )
                for i, r in enumerate(cand_runs):
                    if not isinstance(r, dict):
                        raise ErgonomicsError(
                            f"ergonomics CLI report runs[{i}] is not an object"
                        )
                    for key in ERGONOMICS_METRICS:
                        if key not in r:
                            raise ErgonomicsError(
                                f"ergonomics CLI report runs[{i}] missing '{key}'"
                            )
                report = dict(report)
                report["comparison"] = compare_runs(
                    os.path.basename(ergonomics_baseline_json),
                    "candidate",
                    base_runs,
                    cand_runs,
                    bootstrap_samples=bootstrap_samples,
                    alpha=alpha,
                    bootstrap_seed=bootstrap_seed,
                )
            return report
        finally:
            if os.path.exists(tmp_path):
                os.remove(tmp_path)

    # In-repo scoring paths (no external CLI binary required).
    if has_base_json:
        cand_target = ergonomics_dir or ergonomics_candidate_dir
        if not cand_target:
            raise ErgonomicsError(
                "--ergonomics-dir is required when --ergonomics-baseline-json is set"
            )
        if has_base_arm:
            raise ErgonomicsError(
                "cannot combine --ergonomics-baseline-json with arm comparison flags"
            )
        return compare_against_baseline_json(
            cand_target,
            ergonomics_baseline_json,
            bootstrap_samples=bootstrap_samples,
            alpha=alpha,
            bootstrap_seed=bootstrap_seed,
        )

    if has_base_dir:
        return compare_transcript_dirs(
            ergonomics_baseline_dir,
            ergonomics_candidate_dir,
            bootstrap_samples=bootstrap_samples,
            alpha=alpha,
            bootstrap_seed=bootstrap_seed,
        )

    if has_input_dir:
        return score_transcripts_dir(
            ergonomics_dir,
            baseline_arm=ergonomics_baseline_arm or None,
            candidate_arm=ergonomics_candidate_arm or None,
            bootstrap_samples=bootstrap_samples,
            alpha=alpha,
            bootstrap_seed=bootstrap_seed,
        )

    return None


def _require_report(report, source):
    if not isinstance(report, dict) or not report:
        raise ErgonomicsError(f"ergonomics report from {source} is empty or not a JSON object")
    return report
