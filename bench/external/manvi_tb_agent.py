#!/usr/bin/env python3
"""Terminal-Bench agent adapter for MANVI (stdlib-only).

Invokes `manvi run --json` non-interactively inside Terminal-Bench trials (or
standalone for reproducible local smoke runs), maps every `manvi run` exit code
and NDJSON session event stream into Terminal-Bench trajectory and verdict
artifacts, and supports both cloud providers and local OpenAI-compatible
endpoints.

Usage with Terminal-Bench (`terminal-bench==0.2.18`):
    tb run \\
        --dataset-name terminal-bench-core \\
        --dataset-version 0.1.1 \\
        --agent-import-path bench.external.manvi_tb_agent:ManviTerminalBenchAgent \\
        --model-name anthropic/claude-sonnet-4-20250514 \\
        --output-path /tmp/tb-manvi

Usage for local reproducible smoke validation:
    python3 bench/external/manvi_tb_agent.py --smoke --out /tmp/tb-smoke-manvi
"""

import argparse
from dataclasses import dataclass, field
from datetime import datetime, timezone
import io
import json
import os
from pathlib import Path
import shlex
import shutil
import subprocess
import sys
import tarfile
import tempfile
import time
from typing import Any, Dict, List, Optional, Tuple

DEFAULT_SUITE_NAME = "terminal-bench"
DEFAULT_SUITE_VERSION = "0.2.18"
DEFAULT_SPLIT_ID = "terminal-bench-core==0.1.1"
SMOKE_SPLIT_ID = "tb-smoke-v1"
ADAPTER_VERSION = "0.1.0"

# Canonical mapping of `manvi run` exit codes (documented in manvi/cmd/manvi/run.go
# and docs/COMPARISON.md) to Terminal-Bench failure modes and bench/ stop reasons.
MANVI_EXIT_CODES: Dict[int, Tuple[str, str]] = {
    0: ("none", "finished"),
    1: ("unknown_agent_error", "error:manvi_exit_1"),
    2: ("agent_timeout", "step_ceiling"),
    3: ("context_length_exceeded", "output_cap"),
    4: ("unknown_agent_error", "no_answer"),
    5: ("unknown_agent_error", "unfinished"),
    10: ("unknown_agent_error", "verify_failed"),
    11: ("none", "verify_not_run"),
}

# The settings `manvi` actually reads for routing, as documented in
# docs/CLI_AND_CONFIGURATION.md (llm.provider.default, llm.local.base_url,
# llm.local.model, max_steps; MANVI_MODEL is read directly). The adapter used to
# set MANVI_PROVIDER and MANVI_LOCAL_BASE_URL, which manvi never reads: a run
# asked to use a local endpoint silently went to the default provider while its
# trajectory recorded the local routing.
ENV_PROVIDER = "MANVI_LLM_PROVIDER_DEFAULT"
ENV_LOCAL_BASE_URL = "MANVI_LLM_LOCAL_BASE_URL"
ENV_LOCAL_MODEL = "MANVI_LLM_LOCAL_MODEL"
ENV_MODEL = "MANVI_MODEL"
ENV_MAX_STEPS = "MANVI_MAX_STEPS"
ROUTING_ENV = (ENV_PROVIDER, ENV_MODEL, ENV_LOCAL_BASE_URL, ENV_LOCAL_MODEL,
               ENV_MAX_STEPS)

# Environment variable names that may carry secrets and must never be recorded
# into trajectory or metadata artifacts.
_SECRET_ENV_PATTERNS = ("KEY", "TOKEN", "SECRET", "PASSWORD", "CREDENTIAL", "AUTH")

try:
    from terminal_bench.agents.base_agent import (  # type: ignore[import-not-found]
        AgentResult as _TBBaseAgentResult,
        BaseAgent as _TBBaseAgent,
    )
    from terminal_bench.agents.failure_mode import (  # type: ignore[import-not-found]
        FailureMode as _TBFailureMode,
    )
    HAS_TERMINAL_BENCH = True
except ImportError:
    _TBBaseAgent = object
    _TBBaseAgentResult = None
    _TBFailureMode = None
    HAS_TERMINAL_BENCH = False


def _utc_now_iso() -> str:
    return datetime.now(timezone.utc).isoformat()


def map_exit_code(exit_code: int, timed_out: bool = False) -> Tuple[str, str]:
    """Return (terminal_bench_failure_mode, bench_stop_reason) for a process exit."""
    if timed_out:
        return ("agent_timeout", "wall_timeout")
    if exit_code in MANVI_EXIT_CODES:
        return MANVI_EXIT_CODES[exit_code]
    return ("unknown_agent_error", f"error:manvi_exit_{exit_code}")


def _to_tb_failure_mode(mode_name: str) -> Any:
    """Convert a string failure mode to terminal_bench FailureMode when installed."""
    if _TBFailureMode is None:
        return mode_name
    upper = mode_name.upper()
    if hasattr(_TBFailureMode, upper):
        return getattr(_TBFailureMode, upper)
    for member in _TBFailureMode:
        if getattr(member, "value", None) == mode_name:
            return member
    return getattr(_TBFailureMode, "UNKNOWN_AGENT_ERROR", mode_name)


@dataclass
class ManviAgentResult:
    """Stdlib-compatible mirror of terminal_bench.agents.base_agent.AgentResult."""

    total_input_tokens: int = 0
    total_output_tokens: int = 0
    failure_mode: Any = "none"
    timestamped_markers: List[Tuple[float, str]] = field(default_factory=list)
    exit_code: int = 0
    stop_reason: str = "finished"
    wall_s: float = 0.0
    steps: int = 0
    tool_calls: int = 0
    tool_errors: int = 0
    tool_call_telemetry: Dict[str, Any] = field(default_factory=dict)
    session_id: Optional[str] = None
    trajectory_path: Optional[str] = None

    def to_tb_result(self) -> Any:
        if _TBBaseAgentResult is not None:
            return _TBBaseAgentResult(
                total_input_tokens=self.total_input_tokens,
                total_output_tokens=self.total_output_tokens,
                failure_mode=_to_tb_failure_mode(str(self.failure_mode)),
                timestamped_markers=list(self.timestamped_markers),
            )
        return self


def _empty_tool_call_telemetry() -> Dict[str, Any]:
    """Return a zeroed tool_call_telemetry dict matching bench/mh/telemetry.py."""
    return {
        "malformed_calls": 0,
        "fallback_parses": 0,
        "arguments_repaired": 0,
        "duplicate_ids_refused": 0,
        "reasoning_reclassified": 0,
        "prefill_disproved": 0,
        "unknown_kinds": 0,
        "unknown_tool_errors": 0,
        "disabled_tool_errors": 0,
        "invalid_arg_errors": 0,
        "execution_errors": 0,
        "panicked": 0,
        "malformed_exhausted": False,
        "malformed_exhausted_reason": "",
        "tool_surface_narrowed": False,
        "fallback_formats": {},
        "malformed_reasons": {},
    }


def _nonneg_int(val: Any) -> int:
    if isinstance(val, bool) or not isinstance(val, (int, float)):
        return 0
    n = int(val)
    return n if n > 0 else 0


def parse_manvi_ndjson(raw_stdout: str) -> Dict[str, Any]:
    """Parse `manvi run --json` NDJSON stdout into structured trajectory data.

    Tolerates blank lines and non-JSON diagnostic lines (recording them under
    `unparsed_lines`) so a crash or banner line never breaks trajectory capture.
    """
    events: List[Dict[str, Any]] = []
    unparsed: List[str] = []
    trajectory_steps: List[Dict[str, Any]] = []
    errors: List[str] = []
    verify_reports: List[Dict[str, Any]] = []
    policy_decisions: List[Dict[str, Any]] = []

    session_id: Optional[str] = None
    model: Optional[str] = None
    posture: Optional[str] = None

    turn_usage_input = 0
    turn_usage_output = 0
    step_usage_input = 0
    step_usage_output = 0
    reasoning_tokens = 0
    cache_read_tokens = 0
    cache_write_tokens = 0
    has_turn_usage = False

    step_count = 0
    tool_calls = 0
    tool_errors = 0

    summary_tel = _empty_tool_call_telemetry()
    diag_tel = _empty_tool_call_telemetry()
    fallback_call_ids: set = set()

    for line in (raw_stdout or "").splitlines():
        stripped = line.strip()
        if not stripped:
            continue
        try:
            ev = json.loads(stripped)
        except ValueError:
            unparsed.append(stripped)
            continue
        if not isinstance(ev, dict):
            unparsed.append(stripped)
            continue

        events.append(ev)
        kind = str(ev.get("kind") or "")
        at = ev.get("at")

        if kind == "session.start":
            if ev.get("session_id"):
                session_id = str(ev["session_id"])
            if ev.get("model"):
                model = str(ev["model"])
            if ev.get("posture"):
                posture = str(ev["posture"])
        elif kind == "assistant.text":
            trajectory_steps.append({
                "timestamp": at,
                "source": "agent",
                "event_kind": kind,
                "message": ev.get("text", ""),
            })
        elif kind == "assistant.reasoning":
            trajectory_steps.append({
                "timestamp": at,
                "source": "agent",
                "event_kind": kind,
                "reasoning": ev.get("text", ""),
            })
        elif kind == "tool.start":
            tool_calls += 1
            cid = str(ev.get("call_id") or "")
            if cid.startswith("call_fallback_"):
                fallback_call_ids.add(cid)
            trajectory_steps.append({
                "timestamp": at,
                "source": "agent",
                "event_kind": kind,
                "call_id": ev.get("call_id"),
                "tool": ev.get("tool"),
                "arguments": ev.get("arguments"),
            })
        elif kind == "tool.result":
            is_err = bool(ev.get("is_error"))
            if is_err:
                tool_errors += 1
            cid = str(ev.get("call_id") or "")
            if cid.startswith("call_fallback_"):
                fallback_call_ids.add(cid)
            trajectory_steps.append({
                "timestamp": at,
                "source": "tool",
                "event_kind": kind,
                "call_id": ev.get("call_id"),
                "tool": ev.get("tool"),
                "is_error": is_err,
                "observation": ev.get("text", ""),
                "detail": ev.get("detail"),
            })
        elif kind == "policy.decision":
            policy_decisions.append({
                "timestamp": at,
                "rule": ev.get("rule"),
                "severity": ev.get("severity"),
                "path": ev.get("path"),
                "subject": ev.get("subject"),
                "demoted": ev.get("demoted"),
                "degraded": ev.get("degraded"),
            })
        elif kind == "step.usage":
            step_count += 1
            step_usage_input += int(ev.get("input_tokens") or 0)
            step_usage_output += int(ev.get("output_tokens") or 0)
            reasoning_tokens += int(ev.get("reasoning_tokens") or 0)
            cache_read_tokens += int(ev.get("cache_read_tokens") or 0)
            cache_write_tokens += int(ev.get("cache_write_tokens") or 0)
        elif kind == "turn.usage":
            has_turn_usage = True
            turn_usage_input += int(ev.get("input_tokens") or 0)
            turn_usage_output += int(ev.get("output_tokens") or 0)
        elif kind == "verify.report":
            verify_reports.append({
                "timestamp": at,
                "verdict": ev.get("verdict"),
                "source": ev.get("source"),
                "paths": ev.get("paths") or [],
                "findings": ev.get("findings") or [],
                "degraded": ev.get("degraded") or [],
                "bounce": ev.get("bounce", 0),
            })
        elif kind == "diagnostic":
            diag_type = str(ev.get("type") or "")
            data = ev.get("data")
            if isinstance(data, dict):
                if diag_type == "tool/malformed":
                    diag_tel["malformed_calls"] += 1
                    reason = str(data.get("reason") or "").strip() or "malformed"
                    diag_tel["malformed_reasons"][reason] = (
                        diag_tel["malformed_reasons"].get(reason, 0) + 1
                    )
                elif diag_type == "tool/malformed_recovery":
                    action = str(data.get("action") or "").strip()
                    if action == "narrow_tool_surface":
                        diag_tel["tool_surface_narrowed"] = True
                    elif action == "exhausted":
                        diag_tel["malformed_exhausted"] = True
                        if data.get("reason") and not diag_tel["malformed_exhausted_reason"]:
                            diag_tel["malformed_exhausted_reason"] = str(data["reason"])
                elif diag_type == "llm/decoding_compensated":
                    fmt = str(data.get("fallback_format") or "").strip()
                    if fmt:
                        diag_tel["fallback_parses"] += 1
                        diag_tel["fallback_formats"][fmt] = (
                            diag_tel["fallback_formats"].get(fmt, 0) + 1
                        )
                    if data.get("arguments_repaired"):
                        diag_tel["arguments_repaired"] += 1
                    if data.get("duplicate_ids_refused"):
                        diag_tel["duplicate_ids_refused"] += 1
                    if data.get("reasoning_reclassified"):
                        diag_tel["reasoning_reclassified"] += 1
                    if data.get("prefill_disproved"):
                        diag_tel["prefill_disproved"] += 1
                    unk = data.get("unknown_kinds")
                    unk_n = len(unk) if isinstance(unk, list) else 0
                    diag_tel["unknown_kinds"] += unk_n + _nonneg_int(data.get("unknown_kinds_more"))
        elif kind == "run.summary":
            for key in (
                "malformed_calls",
                "fallback_parses",
                "arguments_repaired",
                "duplicate_ids_refused",
                "reasoning_reclassified",
                "prefill_disproved",
                "unknown_kinds",
                "panicked",
            ):
                summary_tel[key] = max(summary_tel[key], _nonneg_int(ev.get(key)))
            if ev.get("malformed_exhausted"):
                summary_tel["malformed_exhausted"] = True
            if ev.get("malformed_exhausted_reason") and not summary_tel["malformed_exhausted_reason"]:
                summary_tel["malformed_exhausted_reason"] = str(ev["malformed_exhausted_reason"])
            if ev.get("tool_surface_narrowed"):
                summary_tel["tool_surface_narrowed"] = True
            for map_key in ("malformed_reasons", "fallback_formats"):
                raw_map = ev.get(map_key)
                if isinstance(raw_map, dict):
                    for mk, mv in raw_map.items():
                        n = _nonneg_int(mv)
                        if n:
                            summary_tel[map_key][str(mk)] = max(
                                summary_tel[map_key].get(str(mk), 0), n
                            )
        elif kind == "error":
            msg = str(ev.get("text") or ev.get("detail") or "unknown error")
            errors.append(msg)
            trajectory_steps.append({
                "timestamp": at,
                "source": "system",
                "event_kind": kind,
                "error": msg,
            })

    tool_call_telemetry = _empty_tool_call_telemetry()
    for key in (
        "malformed_calls",
        "arguments_repaired",
        "duplicate_ids_refused",
        "reasoning_reclassified",
        "prefill_disproved",
        "unknown_kinds",
        "panicked",
    ):
        tool_call_telemetry[key] = max(summary_tel[key], diag_tel[key])
    tool_call_telemetry["fallback_parses"] = max(
        summary_tel["fallback_parses"],
        diag_tel["fallback_parses"],
        len(fallback_call_ids),
    )
    tool_call_telemetry["malformed_exhausted"] = bool(
        summary_tel["malformed_exhausted"] or diag_tel["malformed_exhausted"]
    )
    tool_call_telemetry["malformed_exhausted_reason"] = (
        summary_tel["malformed_exhausted_reason"] or diag_tel["malformed_exhausted_reason"]
    )
    tool_call_telemetry["tool_surface_narrowed"] = bool(
        summary_tel["tool_surface_narrowed"] or diag_tel["tool_surface_narrowed"]
    )
    tool_call_telemetry["malformed_reasons"] = dict(
        summary_tel["malformed_reasons"] or diag_tel["malformed_reasons"]
    )
    tool_call_telemetry["fallback_formats"] = dict(
        summary_tel["fallback_formats"] or diag_tel["fallback_formats"]
    )

    # Prefer turn.usage when emitted (manvi/ui/event.go: turn.usage is the
    # turn-level total, while step.usage is per-step; never sum both).
    total_input = turn_usage_input if has_turn_usage else step_usage_input
    total_output = turn_usage_output if has_turn_usage else step_usage_output
    if step_count == 0 and (tool_calls > 0 or trajectory_steps):
        step_count = max(1, tool_calls)

    return {
        "schema_version": "manvi-tb-trajectory/v1",
        "session_id": session_id,
        "model": model,
        "posture": posture,
        "steps_count": step_count,
        "tool_calls": tool_calls,
        "tool_errors": tool_errors,
        "tool_call_telemetry": tool_call_telemetry,
        "total_input_tokens": total_input,
        "total_output_tokens": total_output,
        "reasoning_tokens": reasoning_tokens,
        "cache_read_tokens": cache_read_tokens,
        "cache_write_tokens": cache_write_tokens,
        "errors": errors,
        "verify_reports": verify_reports,
        "policy_decisions": policy_decisions,
        "steps": trajectory_steps,
        "raw_event_count": len(events),
        "unparsed_lines": unparsed,
    }


def _safe_env_snapshot(env: Dict[str, str]) -> Dict[str, str]:
    """Return non-secret MANVI_/OPENAI_ routing metadata for provenance logs."""
    out: Dict[str, str] = {}
    for k, v in sorted(env.items()):
        if not (k.startswith("MANVI_") or k.startswith("OPENAI_")):
            continue
        if any(pat in k.upper() for pat in _SECRET_ENV_PATTERNS):
            continue
        out[k] = v
    return out


class ManviTerminalBenchAgent(_TBBaseAgent):
    """Terminal-Bench agent adapter backed by headless `manvi run --json`.

    Supports both cloud providers (Anthropic, Gemini, xAI) and local
    OpenAI-compatible endpoints (Ollama, vLLM, LM Studio, llama.cpp).
    """

    def __init__(
        self,
        model_name: Optional[str] = None,
        manvi_bin: Optional[str] = None,
        max_steps: int = 100,
        timeout_s: int = 900,
        provider: Optional[str] = None,
        api_base: Optional[str] = None,
        extra_args: Optional[List[str]] = None,
        env_overrides: Optional[Dict[str, str]] = None,
        workdir: Optional[str] = None,
        **kwargs: Any,
    ) -> None:
        self.model_name = model_name or os.environ.get(ENV_MODEL) or ""
        self.manvi_bin = manvi_bin or os.environ.get("MANVI_BIN") or "manvi"
        self.max_steps = int(max_steps)
        self.timeout_s = int(timeout_s)
        self.provider = provider or os.environ.get(ENV_PROVIDER)
        self.api_base = api_base or os.environ.get(ENV_LOCAL_BASE_URL)
        self.extra_args = list(extra_args or [])
        self.env_overrides = dict(env_overrides or {})
        self.workdir = workdir
        self._extra_kwargs = dict(kwargs)

    @staticmethod
    def name() -> str:
        return "manvi"

    def version(self) -> str:
        return ADAPTER_VERSION

    def build_env(self, base_env: Optional[Dict[str, str]] = None) -> Dict[str, str]:
        """Build child environment supporting cloud and local OpenAI-compatible endpoints."""
        env = dict(os.environ if base_env is None else base_env)
        env[ENV_MAX_STEPS] = str(self.max_steps)

        if self.provider:
            env[ENV_PROVIDER] = self.provider

        if self.api_base:
            env[ENV_LOCAL_BASE_URL] = self.api_base
            if not self.provider:
                env[ENV_PROVIDER] = "local"

        if self.model_name:
            env[ENV_MODEL] = self.model_name
            if env.get(ENV_PROVIDER) == "local" or self.api_base:
                env[ENV_LOCAL_MODEL] = self.model_name

        for k, v in self.env_overrides.items():
            if v is not None:
                env[str(k)] = str(v)
        return env

    def build_command(self) -> List[str]:
        """Build the non-interactive `manvi run --json` command line."""
        cmd = [
            self.manvi_bin,
            "run",
            "--json",
            "--max-steps",
            str(self.max_steps),
            "--timeout",
            f"{self.timeout_s}s",
        ]
        cmd.extend(self.extra_args)
        return cmd

    def _read_container_file(self, session: Any, remote_path: str) -> str:
        """Read a UTF-8 file back from a Terminal-Bench container session."""
        if hasattr(session, "copy_from_container"):
            with tempfile.TemporaryDirectory() as tmpdir:
                dest = os.path.join(tmpdir, "file")
                try:
                    session.copy_from_container(remote_path, dest)
                    if os.path.isfile(dest):
                        with open(dest, encoding="utf-8", errors="replace") as f:
                            return f.read()
                except Exception:
                    return ""
        container = getattr(session, "container", None)
        if container is not None and hasattr(container, "get_archive"):
            try:
                stream, _stat = container.get_archive(remote_path)
                buf = io.BytesIO()
                for chunk in stream:
                    buf.write(chunk)
                buf.seek(0)
                with tarfile.open(fileobj=buf, mode="r:*") as tf:
                    for member in tf.getmembers():
                        if member.isfile():
                            extracted = tf.extractfile(member)
                            if extracted is not None:
                                return extracted.read().decode("utf-8", errors="replace")
            except Exception:
                return ""
        return ""

    def _run_in_session(
        self,
        instruction: str,
        session: Any,
        env: Dict[str, str],
    ) -> Tuple[int, str, str, bool]:
        """Execute `manvi run --json` inside a Terminal-Bench container session."""
        cmd = self.build_command()
        # If manvi_bin points to an existing host binary and the session supports
        # copy_to_container (standard Terminal-Bench TmuxSession), stage it into
        # /usr/local/bin/manvi inside the container so stock task images work.
        if (
            not hasattr(session, "exec_command")
            and hasattr(session, "copy_to_container")
            and os.path.isfile(self.manvi_bin)
        ):
            session.copy_to_container(
                paths=Path(self.manvi_bin),
                container_dir="/usr/local/bin",
                container_filename="manvi",
            )
            cmd = ["/usr/local/bin/manvi", *cmd[1:]]

        cmd_str = " ".join(shlex.quote(arg) for arg in cmd)
        env_exports = []
        for k in ROUTING_ENV:
            if k in env and env[k]:
                env_exports.append(f"{k}={shlex.quote(env[k])}")
        prefix = (" ".join(env_exports) + " ") if env_exports else ""

        # If the session exposes an exec-like method (used by Harbor / custom
        # container runners and unit tests), prefer direct process execution
        # with stdin so no tmux prompt-escaping issues occur.
        if hasattr(session, "exec_command"):
            res = session.exec_command(
                self.build_command(),
                input_text=instruction,
                env=env,
                timeout=self.timeout_s,
            )
            return (
                int(res.get("exit_code", 1)),
                str(res.get("stdout", "")),
                str(res.get("stderr", "")),
                bool(res.get("timed_out", False)),
            )

        # Standard Terminal-Bench TmuxSession path: write instruction to a file
        # inside the container, run manvi reading stdin from it, and capture
        # stdout, stderr, and exit code into files.
        marker = f"__MANVI_DONE_{int(time.time() * 1000)}__"
        prompt_b64 = __import__("base64").b64encode(
            instruction.encode("utf-8")
        ).decode("ascii")
        script = (
            f"printf '%s' {shlex.quote(prompt_b64)} | base64 -d > /tmp/manvi_prompt.txt && "
            f"{prefix}{cmd_str} < /tmp/manvi_prompt.txt "
            f"> /tmp/manvi_stdout.ndjson 2> /tmp/manvi_stderr.log; "
            f"printf '%s:%d\\n' {shlex.quote(marker)} $?"
        )
        exit_code = 1
        timed_out = True
        try:
            session.send_keys([script, "Enter"], block=True, max_timeout_sec=self.timeout_s)
            pane = str(session.capture_pane() or "")
            for line in reversed(pane.splitlines()):
                if line.strip().startswith(marker + ":"):
                    try:
                        exit_code = int(line.strip().split(":", 1)[1])
                        timed_out = False
                    except ValueError:
                        exit_code = 1
                    break
        except TimeoutError:
            exit_code = 124
            timed_out = True

        stdout = self._read_container_file(session, "/tmp/manvi_stdout.ndjson")
        stderr = self._read_container_file(session, "/tmp/manvi_stderr.log")
        return exit_code, stdout, stderr, timed_out

    def _run_local(
        self,
        instruction: str,
        env: Dict[str, str],
        cwd: Optional[str] = None,
    ) -> Tuple[int, str, str, bool]:
        """Execute `manvi run --json` locally via subprocess with stdin prompt."""
        cmd = self.build_command()
        try:
            proc = subprocess.run(
                cmd,
                input=instruction,
                capture_output=True,
                text=True,
                env=env,
                cwd=cwd or self.workdir,
                timeout=self.timeout_s,
            )
            return proc.returncode, proc.stdout or "", proc.stderr or "", False
        except subprocess.TimeoutExpired as exc:
            out = exc.stdout.decode("utf-8", errors="replace") if isinstance(exc.stdout, bytes) else (exc.stdout or "")
            err = exc.stderr.decode("utf-8", errors="replace") if isinstance(exc.stderr, bytes) else (exc.stderr or "")
            return 124, out, err, True
        except FileNotFoundError as exc:
            return 127, "", f"manvi binary not found: {exc}", False

    def perform_task(
        self,
        instruction: str,
        session: Any = None,
        logging_dir: Optional[Path] = None,
    ) -> Any:
        """Execute one Terminal-Bench task and write trajectory artifacts."""
        started_wall = time.monotonic()
        started_iso = _utc_now_iso()
        env = self.build_env()

        if session is not None:
            exit_code, stdout, stderr, timed_out = self._run_in_session(
                instruction, session, env
            )
        else:
            exit_code, stdout, stderr, timed_out = self._run_local(
                instruction, env
            )

        wall_s = round(time.monotonic() - started_wall, 3)
        ended_iso = _utc_now_iso()
        failure_mode, stop_reason = map_exit_code(exit_code, timed_out=timed_out)

        parsed = parse_manvi_ndjson(stdout)
        parsed.update({
            "agent_name": self.name(),
            "agent_version": self.version(),
            "requested_model": self.model_name or parsed.get("model"),
            "exit_code": exit_code,
            "timed_out": timed_out,
            "failure_mode": failure_mode,
            "stop_reason": stop_reason,
            "started_at": started_iso,
            "ended_at": ended_iso,
            "wall_s": wall_s,
            "stderr_tail": (stderr or "")[-4000:],
            "env_routing": _safe_env_snapshot(env),
        })

        traj_path_str: Optional[str] = None
        if logging_dir is not None:
            log_path = Path(logging_dir)
            log_path.mkdir(parents=True, exist_ok=True)
            traj_file = log_path / "trajectory.json"
            traj_file.write_text(json.dumps(parsed, indent=2) + "\n", encoding="utf-8")
            (log_path / "manvi_stdout.ndjson").write_text(stdout, encoding="utf-8")
            if stderr:
                (log_path / "manvi_stderr.log").write_text(stderr, encoding="utf-8")
            traj_path_str = str(traj_file)

        result = ManviAgentResult(
            total_input_tokens=int(parsed["total_input_tokens"]),
            total_output_tokens=int(parsed["total_output_tokens"]),
            failure_mode=failure_mode,
            timestamped_markers=[(wall_s, f"manvi:{stop_reason}")],
            exit_code=exit_code,
            stop_reason=stop_reason,
            wall_s=wall_s,
            steps=int(parsed["steps_count"]),
            tool_calls=int(parsed["tool_calls"]),
            tool_errors=int(parsed["tool_errors"]),
            tool_call_telemetry=dict(parsed["tool_call_telemetry"]),
            session_id=parsed.get("session_id"),
            trajectory_path=traj_path_str,
        )
        return result.to_tb_result() if HAS_TERMINAL_BENCH and session is not None else result


# ---------------------------------------------------------------------------
# Reproducible local smoke subset (`tb-smoke-v1`)
# ---------------------------------------------------------------------------
# Three lightweight tasks that exercise end-to-end execution, independent
# grading, and non-zero `manvi run` exit-code handling without requiring Docker
# or paid cloud credentials.

SMOKE_TASKS: List[Dict[str, Any]] = [
    {
        "task_id": "tb-smoke-hello-file",
        "instruction": "Create a file named answer.txt containing exactly '42\\n'.",
        "setup_files": {},
        "verify_py": (
            "from pathlib import Path\n"
            "p = Path('answer.txt')\n"
            "assert p.is_file() and p.read_text() == '42\\n', 'answer.txt mismatch'\n"
        ),
    },
    {
        "task_id": "tb-smoke-fix-math",
        "instruction": "Fix bug in calc.py so add(2, 3) returns 5.",
        "setup_files": {"calc.py": "def add(a, b):\n    return a - b\n"},
        "verify_py": (
            "import calc\n"
            "assert calc.add(2, 3) == 5 and calc.add(-1, 4) == 3\n"
        ),
    },
    {
        "task_id": "tb-smoke-json-normalize",
        "instruction": "Write sorted keys JSON {'a': 1, 'b': 2} to out.json.",
        "setup_files": {},
        "verify_py": (
            "import json\n"
            "from pathlib import Path\n"
            "data = json.loads(Path('out.json').read_text())\n"
            "assert data == {'a': 1, 'b': 2}\n"
        ),
    },
]


def _write_mock_manvi_script(path: Path) -> Path:
    """Create a deterministic mock `manvi` CLI script for offline smoke tests.

    Solves the first two smoke tasks (exit 0) and exits with code 2 (step
    ceiling) on the third task so both passing and non-zero exit paths are
    exercised end-to-end.
    """
    script = '''#!/usr/bin/env python3
import json
import os
import sys
from pathlib import Path

prompt = sys.stdin.read()
model = os.environ.get("MANVI_MODEL", "smoke-mock-model")

def emit(obj):
    print(json.dumps(obj), flush=True)

emit({"kind": "session.start", "session_id": "smoke-sess-1", "model": model, "posture": "dev"})
emit({"kind": "turn.start"})

if "answer.txt" in prompt:
    emit({"kind": "tool.start", "call_id": "c1", "tool": "write_file", "arguments": {"path": "answer.txt"}})
    Path("answer.txt").write_text("42\\n", encoding="utf-8")
    emit({"kind": "tool.result", "call_id": "c1", "tool": "write_file", "is_error": False, "text": "wrote answer.txt"})
    emit({"kind": "step.usage", "input_tokens": 120, "output_tokens": 45})
    emit({"kind": "assistant.text", "text": "Created answer.txt."})
    emit({"kind": "turn.usage", "input_tokens": 120, "output_tokens": 45})
    emit({"kind": "turn.end"})
    sys.exit(0)

if "calc.py" in prompt:
    emit({"kind": "tool.start", "call_id": "c1", "tool": "write_file", "arguments": {"path": "calc.py"}})
    Path("calc.py").write_text("def add(a, b):\\n    return a + b\\n", encoding="utf-8")
    emit({"kind": "tool.result", "call_id": "c1", "tool": "write_file", "is_error": False, "text": "updated calc.py"})
    emit({"kind": "step.usage", "input_tokens": 150, "output_tokens": 60})
    emit({"kind": "assistant.text", "text": "Fixed calc.py."})
    emit({"kind": "turn.usage", "input_tokens": 150, "output_tokens": 60})
    emit({"kind": "turn.end"})
    sys.exit(0)

# Simulate hitting step ceiling (exit code 2) on the third task.
emit({"kind": "tool.start", "call_id": "c1", "tool": "run_shell", "arguments": {"command": "ls"}})
emit({"kind": "tool.result", "call_id": "c1", "tool": "run_shell", "is_error": True, "text": "simulated error"})
emit({"kind": "step.usage", "input_tokens": 200, "output_tokens": 80})
emit({"kind": "error", "text": "step ceiling reached"})
emit({"kind": "turn.usage", "input_tokens": 200, "output_tokens": 80})
emit({"kind": "turn.end"})
sys.exit(2)
'''
    path.write_text(script, encoding="utf-8")
    path.chmod(0o755)
    return path


def run_smoke_suite(
    out_dir: Path,
    manvi_bin: Optional[str] = None,
    model_name: str = "smoke-mock-model",
    repeats: int = 1,
    provider: Optional[str] = None,
    api_base: Optional[str] = None,
    max_steps: int = 20,
    timeout_s: int = 60,
    use_mock_when_missing: bool = True,
) -> Dict[str, Any]:
    """Run the pinned `tb-smoke-v1` subset end to end and write Terminal-Bench artifacts."""
    out_path = Path(out_dir)
    out_path.mkdir(parents=True, exist_ok=True)

    resolved_bin = manvi_bin
    tmp_mock_dir: Optional[Path] = None
    if not resolved_bin:
        found = shutil.which("manvi")
        if found and not use_mock_when_missing:
            resolved_bin = found
        elif use_mock_when_missing:
            tmp_mock_dir = Path(tempfile.mkdtemp(prefix="manvi-tb-mock-"))
            resolved_bin = str(_write_mock_manvi_script(tmp_mock_dir / "manvi"))
        else:
            raise FileNotFoundError("manvi binary not found on PATH and mock disabled")

    # Which binary ran is part of the result: with no --manvi-bin the suite
    # runs a scripted mock CLI that answers from the prompt text, so its
    # resolved count measures the adapter/importer plumbing, never a model.
    manvi_binary = "scripted-mock" if tmp_mock_dir is not None else str(resolved_bin)
    trials: List[Dict[str, Any]] = []
    run_id = datetime.now(timezone.utc).strftime("%Y-%m-%d__%H-%M-%S")
    try:
        for rep in range(repeats):
            for task in SMOKE_TASKS:
                task_id = task["task_id"]
                trial_name = f"{task_id}.{rep + 1}-of-{repeats}.{run_id}"
                trial_dir = out_path / task_id / trial_name
                agent_logs_dir = trial_dir / "agent-logs"
                agent_logs_dir.mkdir(parents=True, exist_ok=True)

                with tempfile.TemporaryDirectory(prefix=f"tb-work-{task_id}-") as work_tmp:
                    work_path = Path(work_tmp)
                    for rel_name, content in task["setup_files"].items():
                        target = work_path / rel_name
                        target.parent.mkdir(parents=True, exist_ok=True)
                        target.write_text(content, encoding="utf-8")

                    agent = ManviTerminalBenchAgent(
                        model_name=model_name,
                        manvi_bin=resolved_bin,
                        max_steps=max_steps,
                        timeout_s=timeout_s,
                        provider=provider,
                        api_base=api_base,
                        workdir=str(work_path),
                    )
                    started_iso = _utc_now_iso()
                    res = agent.perform_task(
                        task["instruction"],
                        session=None,
                        logging_dir=agent_logs_dir,
                    )
                    ended_iso = _utc_now_iso()

                    # Run independent verifier in the task workspace.
                    verify_proc = subprocess.run(
                        [sys.executable, "-c", task["verify_py"]],
                        cwd=str(work_path),
                        capture_output=True,
                        text=True,
                        timeout=30,
                    )
                    is_resolved = verify_proc.returncode == 0
                    trial_record = {
                        "id": f"{trial_name}",
                        "trial_name": trial_name,
                        "task_id": task_id,
                        "instruction": task["instruction"],
                        "is_resolved": is_resolved,
                        "failure_mode": str(res.failure_mode),
                        "stop_reason": res.stop_reason,
                        "exit_code": res.exit_code,
                        "parser_results": {
                            "smoke_verifier": "passed" if is_resolved else "failed"
                        },
                        "total_input_tokens": res.total_input_tokens,
                        "total_output_tokens": res.total_output_tokens,
                        "steps": res.steps,
                        "tool_calls": res.tool_calls,
                        "tool_errors": res.tool_errors,
                        "tool_call_telemetry": dict(res.tool_call_telemetry),
                        "wall_s": res.wall_s,
                        "agent_started_at": started_iso,
                        "agent_ended_at": ended_iso,
                        "rep": rep,
                        "seed": rep,
                        "dataset_name": DEFAULT_SUITE_NAME,
                        "dataset_version": SMOKE_SPLIT_ID,
                        "suite_version": DEFAULT_SUITE_VERSION,
                        "agent_name": agent.name(),
                        "agent_version": agent.version(),
                        "model_name": model_name,
                    }
                    (trial_dir / "results.json").write_text(
                        json.dumps(trial_record, indent=2) + "\n", encoding="utf-8"
                    )
                    trials.append(trial_record)
    finally:
        if tmp_mock_dir is not None:
            shutil.rmtree(tmp_mock_dir, ignore_errors=True)

    n_resolved = sum(1 for t in trials if t["is_resolved"])
    top_results = {
        "id": run_id,
        "suite": DEFAULT_SUITE_NAME,
        "suite_version": DEFAULT_SUITE_VERSION,
        "dataset_name": DEFAULT_SUITE_NAME,
        "dataset_version": SMOKE_SPLIT_ID,
        "agent_name": "manvi",
        "agent_version": ADAPTER_VERSION,
        "model_name": model_name,
        "n_resolved": n_resolved,
        "n_unresolved": len(trials) - n_resolved,
        "manvi_binary": manvi_binary,
        "plumbing_check": manvi_binary == "scripted-mock",
        "accuracy": (n_resolved / len(trials)) if trials else 0.0,
        "results": trials,
    }
    (out_path / "results.json").write_text(
        json.dumps(top_results, indent=2) + "\n", encoding="utf-8"
    )
    return top_results


def main() -> None:
    ap = argparse.ArgumentParser(
        description="Manvi Terminal-Bench adapter & reproducible smoke runner."
    )
    ap.add_argument("--smoke", action="store_true",
                    help="run the pinned tb-smoke-v1 subset end to end")
    ap.add_argument("--out", default="", metavar="DIR",
                    help="output directory for Terminal-Bench artifacts")
    ap.add_argument("--manvi-bin", default="", metavar="PATH",
                    help="path to manvi binary (defaults to mock in --smoke mode)")
    ap.add_argument("--model", default="smoke-mock-model",
                    help="model identifier to stamp and pass to manvi")
    ap.add_argument("--provider", default="",
                    help="optional provider override, written to "
                         "MANVI_LLM_PROVIDER_DEFAULT (e.g. anthropic, local)")
    ap.add_argument("--api-base", default="",
                    help="optional OpenAI-compatible local endpoint URL")
    ap.add_argument("--repeats", type=int, default=1,
                    help="number of repeats per smoke task (default: 1)")
    ap.add_argument("--max-steps", type=int, default=20,
                    help="step ceiling passed to manvi run (default: 20)")
    ap.add_argument("--timeout", type=int, default=60,
                    help="per-task wall timeout in seconds (default: 60)")
    args = ap.parse_args()

    if not args.smoke:
        ap.error("pass --smoke to execute the local smoke subset, or import "
                 "ManviTerminalBenchAgent via `tb run --agent-import-path`.")
    if not args.out:
        ap.error("--smoke requires --out DIR")
    if args.repeats <= 0:
        ap.error("--repeats must be >= 1")

    res = run_smoke_suite(
        out_dir=Path(args.out),
        manvi_bin=args.manvi_bin or None,
        model_name=args.model,
        repeats=args.repeats,
        provider=args.provider or None,
        api_base=args.api_base or None,
        max_steps=args.max_steps,
        timeout_s=args.timeout,
        use_mock_when_missing=not bool(args.manvi_bin),
    )
    label = (" -- scripted mock manvi CLI: a plumbing check of the adapter "
             "and importer, not a score" if res["plumbing_check"] else "")
    print(
        f"smoke complete: {res['n_resolved']}/{len(res['results'])} resolved "
        f"(split={res['dataset_version']}, out={args.out}){label}"
    )


if __name__ == "__main__":
    main()
