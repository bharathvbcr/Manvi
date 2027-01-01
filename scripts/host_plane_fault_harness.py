#!/usr/bin/env python3
"""Standalone black-box fault-injection and soak harness for `manvi serve`.

Exercises compiled `manvi` binaries against real `manvi serve` processes in
stdio and Unix socket (`--listen`) modes across all seven Host Plane fault
classes:
  1. kill        - SIGKILL crash, stale-socket cleanup, restart recovery, 0 orphans
  2. disconnect  - abrupt controller drop, FIFO handover, explicit serve.takeover
  3. restart     - clean SIGTERM restart, persisted state intact, bounded recovery
  4. slow_client - unread socket buffer stall, non-blocking status, clean takeover
  5. two_writers - concurrent socket clients + external SQLite WAL writer
  6. full_disk   - RLIMIT_FSIZE enforcement, clean E_STORE_ERROR, daemon survival
  7. sleep_wake  - SIGSTOP/SIGCONT pause, prompt wake status, overdue schedule

Usage:
  python3 scripts/host_plane_fault_harness.py <manvi-binary> [options]
  MANVI_FAULT_BIN=/path/to/manvi python3 scripts/host_plane_fault_harness.py
"""

from __future__ import annotations

import argparse
import atexit
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass, field
from datetime import datetime, timezone
import errno
import json
import os
from pathlib import Path
import platform
import re
import resource
import shutil
import signal
import socket
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
from typing import Any


SUPPORTED_PLATFORMS = {"linux", "darwin"}
DEFAULT_BUDGETS_PATH = Path(__file__).resolve().parent / "fault-harness-budgets.env"

# Track active subprocesses and temp dirs for guaranteed cleanup on any exit.
_ACTIVE_PROCS: set[subprocess.Popen[Any]] = set()
_ACTIVE_DIRS: set[str] = set()
_CLEANUP_LOCK = threading.Lock()


def _register_proc(proc: subprocess.Popen[Any]) -> None:
    with _CLEANUP_LOCK:
        _ACTIVE_PROCS.add(proc)


def _unregister_proc(proc: subprocess.Popen[Any]) -> None:
    with _CLEANUP_LOCK:
        _ACTIVE_PROCS.discard(proc)


def _register_dir(path: str) -> None:
    with _CLEANUP_LOCK:
        _ACTIVE_DIRS.add(path)


def _unregister_dir(path: str) -> None:
    with _CLEANUP_LOCK:
        _ACTIVE_DIRS.discard(path)


def _kill_proc(proc: subprocess.Popen[Any], grace_s: float = 2.0) -> None:
    if proc.poll() is None:
        try:
            proc.terminate()
            proc.wait(timeout=grace_s)
        except Exception:
            try:
                proc.kill()
                proc.wait(timeout=2.0)
            except Exception:
                pass
    for stream in (proc.stdin, proc.stdout, proc.stderr):
        if stream is not None:
            try:
                stream.close()
            except Exception:
                pass
    _unregister_proc(proc)


def _cleanup_all() -> None:
    with _CLEANUP_LOCK:
        procs = list(_ACTIVE_PROCS)
        dirs = list(_ACTIVE_DIRS)
    for proc in procs:
        _kill_proc(proc, grace_s=0.5)
    for d in dirs:
        shutil.rmtree(d, ignore_errors=True)
        _unregister_dir(d)


atexit.register(_cleanup_all)


def detect_platform(
    platform_override: str | None = None,
    arch_override: str | None = None,
) -> tuple[str, str]:
    raw_os = (platform_override or sys.platform).strip().lower()
    if raw_os.startswith("linux"):
        os_name = "linux"
    elif raw_os == "darwin":
        os_name = "darwin"
    else:
        os_name = raw_os

    raw_arch = (arch_override or platform.machine()).strip().lower()
    arch_map = {
        "x86_64": "amd64",
        "amd64": "amd64",
        "aarch64": "arm64",
        "arm64": "arm64",
    }
    arch_name = arch_map.get(raw_arch, raw_arch)
    return os_name, arch_name


def platform_key(os_name: str, arch_name: str) -> str:
    return f"{os_name}_{arch_name}".upper()


def parse_budgets_env(path: Path) -> dict[str, float]:
    """Parse KEY=VALUE numeric entries from a shell-compatible .env file."""
    budgets: dict[str, float] = {}
    if not path.is_file():
        return budgets
    for raw in path.read_text(encoding="utf-8").splitlines():
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        if "=" not in line:
            continue
        key, val = line.split("=", 1)
        key = key.strip()
        val = val.split("#", 1)[0].strip().strip("'\"")
        if not re.match(r"^[A-Z0-9_]+$", key):
            continue
        try:
            budgets[key] = float(val)
        except ValueError:
            continue
    return budgets


# ---------------------------------------------------------------------------
# Native Linux & macOS telemetry probes
# ---------------------------------------------------------------------------


def probe_rss_kib(pid: int, os_name: str) -> int | None:
    """Return resident set size in KiB for `pid` using native OS probes."""
    if os_name == "linux":
        try:
            status = Path(f"/proc/{pid}/status").read_text(encoding="utf-8")
        except OSError:
            return None
        for line in status.splitlines():
            if line.startswith("VmRSS:"):
                parts = line.split()
                if len(parts) >= 2 and parts[1].isdigit():
                    return int(parts[1])
        return None
    if os_name == "darwin":
        try:
            out = subprocess.check_output(
                ["ps", "-o", "rss=", "-p", str(pid)],
                stderr=subprocess.DEVNULL,
                text=True,
                timeout=5,
            ).strip()
            return int(out) if out.isdigit() else None
        except Exception:
            return None
    return None


def probe_open_fds(pid: int, os_name: str) -> int | None:
    """Return open file descriptor count for `pid` using native OS probes."""
    if os_name == "linux":
        try:
            return len(os.listdir(f"/proc/{pid}/fd"))
        except OSError:
            return None
    if os_name == "darwin":
        try:
            out = subprocess.check_output(
                ["lsof", "-n", "-P", "-F", "f", "-p", str(pid)],
                stderr=subprocess.DEVNULL,
                text=True,
                timeout=5,
            )
            return sum(1 for line in out.splitlines() if line.startswith("f"))
        except Exception:
            return None
    return None


def probe_child_pids(pid: int, os_name: str) -> list[int]:
    """Return live child PIDs whose parent PID equals `pid`."""
    children: set[int] = set()
    if os_name == "linux":
        # Fast path: /proc/<pid>/task/*/children when kernel exposes it.
        task_dir = Path(f"/proc/{pid}/task")
        if task_dir.is_dir():
            for child_file in task_dir.glob("*/children"):
                try:
                    for tok in child_file.read_text(encoding="utf-8").split():
                        if tok.isdigit():
                            children.add(int(tok))
                except OSError:
                    pass
        # Full scan of /proc/*/stat (also catches children after parent died).
        try:
            for entry in os.listdir("/proc"):
                if not entry.isdigit():
                    continue
                cpid = int(entry)
                if cpid == pid:
                    continue
                try:
                    stat = Path(f"/proc/{cpid}/stat").read_text(encoding="utf-8")
                    rparen = stat.rfind(")")
                    if rparen == -1:
                        continue
                    fields = stat[rparen + 2 :].split()
                    if len(fields) >= 2 and int(fields[1]) == pid:
                        children.add(cpid)
                except (OSError, ValueError):
                    continue
        except OSError:
            pass
        return sorted(children)

    if os_name == "darwin":
        try:
            out = subprocess.check_output(
                ["ps", "-axo", "pid=,ppid="],
                stderr=subprocess.DEVNULL,
                text=True,
                timeout=5,
            )
            for line in out.splitlines():
                parts = line.split()
                if len(parts) == 2 and parts[0].isdigit() and parts[1].isdigit():
                    if int(parts[1]) == pid:
                        children.add(int(parts[0]))
        except Exception:
            pass
        return sorted(children)

    return []


# ---------------------------------------------------------------------------
# Unix socket NDJSON RPC client & daemon lifecycle helpers
# ---------------------------------------------------------------------------


class RPCError(RuntimeError):
    pass


class UnixRPCClient:
    """Line-delimited NDJSON RPC client over a Unix domain socket."""

    def __init__(self, sock_path: str, timeout: float = 10.0) -> None:
        self.sock_path = sock_path
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(timeout)
        try:
            self.sock.connect(sock_path)
        except Exception:
            self.sock.close()
            raise
        self._buf = bytearray()
        self._seq = 0

    def send_raw(self, payload: bytes) -> None:
        self.sock.sendall(payload)

    def send_request(self, op: str, params: Any = None, req_id: str | None = None) -> str:
        self._seq += 1
        rid = req_id or f"req-{self._seq}"
        frame: dict[str, Any] = {"id": rid, "op": op}
        if params is not None:
            frame["params"] = params
        data = (json.dumps(frame, separators=(",", ":")) + "\n").encode("utf-8")
        self.sock.sendall(data)
        return rid

    def read_line(self, timeout: float | None = None) -> dict[str, Any]:
        prev = self.sock.gettimeout()
        if timeout is not None:
            self.sock.settimeout(timeout)
        try:
            while True:
                nl = self._buf.find(b"\n")
                if nl != -1:
                    raw = bytes(self._buf[:nl])
                    del self._buf[: nl + 1]
                    return json.loads(raw.decode("utf-8"))
                chunk = self.sock.recv(65536)
                if not chunk:
                    raise EOFError("socket closed by server")
                self._buf.extend(chunk)
        finally:
            if timeout is not None:
                self.sock.settimeout(prev)

    def call(
        self,
        op: str,
        params: Any = None,
        req_id: str | None = None,
        timeout: float | None = None,
    ) -> dict[str, Any]:
        rid = self.send_request(op, params=params, req_id=req_id)
        resp = self.read_line(timeout=timeout)
        if resp.get("id") != rid:
            raise RPCError(f"id mismatch for {op}: got {resp.get('id')!r}, want {rid!r}")
        return resp

    def wait_controller(self, timeout: float = 2.0) -> dict[str, Any]:
        """Wait until this connection holds the controller slot (handles readiness-probe drain)."""
        deadline = time.perf_counter() + timeout
        last: dict[str, Any] = {}
        while time.perf_counter() < deadline:
            last = self.call("serve.status")
            if last.get("ok") and last["result"].get("controller"):
                return last
            time.sleep(0.005)
        raise RPCError(f"connection did not become controller within {timeout}s: {last}")

    def close(self) -> None:
        try:
            self.sock.close()
        except Exception:
            pass

    def __enter__(self) -> UnixRPCClient:
        return self

    def __exit__(self, *_: Any) -> None:
        self.close()


def make_short_tempdir() -> str:
    """Create a 0700 temp directory with a short realpath (<40 chars for macOS sun_path)."""
    base = os.path.realpath("/tmp")
    d = tempfile.mkdtemp(prefix="mvf-", dir=base)
    os.chmod(d, 0o700)
    _register_dir(d)
    return d


def cleanup_tempdir(d: str) -> None:
    shutil.rmtree(d, ignore_errors=True)
    _unregister_dir(d)


@dataclass
class DaemonHandle:
    proc: subprocess.Popen[bytes]
    sock_path: str
    state_dir: str
    stderr_path: str

    def stderr_text(self) -> str:
        try:
            return Path(self.stderr_path).read_text(encoding="utf-8", errors="replace")
        except OSError:
            return ""

    def stop(self, sig: int = signal.SIGTERM, timeout: float = 5.0) -> int | None:
        if self.proc.poll() is None:
            try:
                self.proc.send_signal(sig)
            except ProcessLookupError:
                pass
            try:
                self.proc.wait(timeout=timeout)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait(timeout=2.0)
        rc = self.proc.returncode
        _unregister_proc(self.proc)
        return rc


def start_daemon(
    binary: str,
    sock_path: str,
    state_dir: str,
    work_dir: str,
    *,
    schedules: bool = True,
    idle_exit: str = "5m",
    fsize_limit_bytes: int | None = None,
    ready_timeout_s: float = 10.0,
) -> tuple[DaemonHandle, float]:
    """Spawn `manvi serve --listen` and return (handle, ready_ms)."""
    os.makedirs(state_dir, mode=0o700, exist_ok=True)
    stderr_path = os.path.join(work_dir, f"daemon-{time.monotonic_ns()}.stderr.log")
    stderr_f = open(stderr_path, "wb")

    cmd = [binary, "serve", "--listen", sock_path, "--idle-exit", idle_exit]
    if schedules:
        cmd.append("--schedules")

    env = os.environ.copy()
    home_dir = os.path.join(work_dir, "home")
    cwd_dir = os.path.join(work_dir, "workspace")
    os.makedirs(home_dir, mode=0o700, exist_ok=True)
    os.makedirs(cwd_dir, mode=0o700, exist_ok=True)
    env["MANVI_STATE_DIR"] = state_dir
    env["MANVI_HARNESS_INIT_ENABLED"] = "false"
    # Keep daemon hermetic from user config or live cloud credentials, with
    # HOME/XDG outside cwd so Manvi's user-config-inside-repo guard passes.
    env["HOME"] = home_dir
    env["XDG_CONFIG_HOME"] = os.path.join(home_dir, "xdg-config")
    env["XDG_STATE_HOME"] = os.path.join(home_dir, "xdg-state")
    env["XDG_CACHE_HOME"] = os.path.join(home_dir, "xdg-cache")

    preexec = None
    if fsize_limit_bytes is not None:
        limit = int(fsize_limit_bytes)

        def _apply_rlimit() -> None:
            signal.signal(signal.SIGXFSZ, signal.SIG_IGN)
            resource.setrlimit(resource.RLIMIT_FSIZE, (limit, limit))

        preexec = _apply_rlimit

    t0 = time.perf_counter()
    proc = subprocess.Popen(
        cmd,
        cwd=cwd_dir,
        env=env,
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=stderr_f,
        start_new_session=True,
        preexec_fn=preexec,
    )
    stderr_f.close()
    _register_proc(proc)
    handle = DaemonHandle(proc=proc, sock_path=sock_path, state_dir=state_dir, stderr_path=stderr_path)

    deadline = t0 + ready_timeout_s
    last_err: Exception | None = None
    while time.perf_counter() < deadline:
        if proc.poll() is not None:
            raise RuntimeError(
                f"daemon exited early (code={proc.returncode}): {handle.stderr_text().strip()}"
            )
        try:
            with UnixRPCClient(sock_path, timeout=1.0) as client:
                resp = client.call("serve.status")
                if resp.get("ok"):
                    ready_ms = (time.perf_counter() - t0) * 1000.0
                    return handle, ready_ms
        except Exception as exc:
            last_err = exc
            time.sleep(0.01)

    handle.stop(signal.SIGKILL)
    raise RuntimeError(
        f"daemon did not become ready within {ready_timeout_s}s (last_err={last_err}): "
        f"{handle.stderr_text().strip()}"
    )


def sessions_db_path(state_dir: str) -> str:
    return os.path.join(state_dir, "sessions", "sessions.sqlite")


def sqlite_integrity_ok(db_path: str) -> tuple[bool, str]:
    if not os.path.exists(db_path):
        return False, f"database file missing: {db_path}"
    conn = sqlite3.connect(db_path, timeout=5.0)
    try:
        rows = conn.execute("PRAGMA integrity_check").fetchall()
        vals = [r[0] for r in rows]
        return vals == ["ok"], ",".join(str(v) for v in vals)
    finally:
        conn.close()


# ---------------------------------------------------------------------------
# Scenario implementations (stdio + 7 fault classes + sustained load / soak)
# ---------------------------------------------------------------------------


@dataclass
class ScenarioResult:
    name: str
    passed: bool
    duration_ms: float
    metrics: dict[str, Any] = field(default_factory=dict)
    error: str | None = None


def run_stdio_smoke(binary: str) -> ScenarioResult:
    t0 = time.perf_counter()
    work_dir = make_short_tempdir()
    proc: subprocess.Popen[str] | None = None
    try:
        env = os.environ.copy()
        home_dir = os.path.join(work_dir, "home")
        cwd_dir = os.path.join(work_dir, "workspace")
        os.makedirs(home_dir, mode=0o700, exist_ok=True)
        os.makedirs(cwd_dir, mode=0o700, exist_ok=True)
        env["MANVI_HARNESS_INIT_ENABLED"] = "false"
        env["MANVI_STATE_DIR"] = os.path.join(work_dir, "state")
        env["HOME"] = home_dir
        env["XDG_CONFIG_HOME"] = os.path.join(home_dir, "xdg-config")
        proc = subprocess.Popen(
            [binary, "serve"],
            cwd=cwd_dir,
            env=env,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        _register_proc(proc)
        assert proc.stdin is not None and proc.stdout is not None

        def rpc(rid: str, op: str, params: Any = None) -> dict[str, Any]:
            req: dict[str, Any] = {"id": rid, "op": op}
            if params is not None:
                req["params"] = params
            proc.stdin.write(json.dumps(req) + "\n")
            proc.stdin.flush()
            line = proc.stdout.readline()
            if not line:
                raise RuntimeError("stdio server closed stdout unexpectedly")
            resp = json.loads(line)
            if resp.get("id") != rid:
                raise RuntimeError(f"stdio id mismatch: {resp.get('id')} != {rid}")
            return resp

        hello = rpc("s-1", "hello", {"protocol": 1, "host": "fault-harness"})
        if not hello.get("ok") or hello["result"].get("protocol") != 1:
            raise RuntimeError(f"stdio hello failed: {hello}")
        status = rpc("s-2", "host.resources.status", {})
        if not status.get("ok"):
            raise RuntimeError(f"stdio host.resources.status failed: {status}")
        cancel = rpc("s-3", "serve.cancel", {"id": "none"})
        if not cancel.get("ok"):
            raise RuntimeError(f"stdio serve.cancel failed: {cancel}")

        proc.stdin.close()
        rc = proc.wait(timeout=5.0)
        _unregister_proc(proc)
        if rc != 0:
            stderr_out = proc.stderr.read() if proc.stderr else ""
            raise RuntimeError(f"stdio manvi serve exited {rc}: {stderr_out.strip()}")

        return ScenarioResult(
            name="stdio_smoke",
            passed=True,
            duration_ms=(time.perf_counter() - t0) * 1000.0,
            metrics={"ops_verified": 3, "exit_code": rc},
        )
    except Exception as exc:
        if proc is not None:
            _kill_proc(proc)
        return ScenarioResult(
            name="stdio_smoke",
            passed=False,
            duration_ms=(time.perf_counter() - t0) * 1000.0,
            error=str(exc),
        )
    finally:
        cleanup_tempdir(work_dir)


def run_fault_kill(binary: str, os_name: str) -> ScenarioResult:
    """Fault 1: SIGKILL crash, stale-socket cleanup, restart recovery, 0 orphans."""
    t0 = time.perf_counter()
    work_dir = make_short_tempdir()
    sock_path = os.path.join(work_dir, "s.sock")
    state_dir = os.path.join(work_dir, "state")
    d1: DaemonHandle | None = None
    d2: DaemonHandle | None = None
    try:
        d1, _ = start_daemon(binary, sock_path, state_dir, work_dir, schedules=True)
        pid1 = d1.proc.pid
        with UnixRPCClient(sock_path) as c:
            c.wait_controller()
            r = c.call(
                "session.schedule.create",
                {
                    "session_id": "kill-sess-1",
                    "prompt": "persist across sigkill",
                    "delay_ms": 3_600_000,
                    "permission_mode": "plan",
                },
            )
            if not r.get("ok"):
                raise RuntimeError(f"schedule.create failed before SIGKILL: {r}")
            sched_id = r["result"]["schedule"]["id"]

        # Crash daemon abruptly with SIGKILL.
        d1.stop(signal.SIGKILL, timeout=5.0)
        time.sleep(0.05)

        stale_present = os.path.exists(sock_path)
        orphans = probe_child_pids(pid1, os_name)
        if orphans:
            raise RuntimeError(f"orphaned child processes after SIGKILL: {orphans}")

        # Restart on the same stale socket path and measure recovery latency.
        d2, recovery_ms = start_daemon(binary, sock_path, state_dir, work_dir, schedules=True)
        if d2.proc.pid == pid1:
            raise RuntimeError("restarted daemon unexpectedly reused killed PID")

        with UnixRPCClient(sock_path) as c:
            c.wait_controller()
            listed = c.call("session.schedule.list", {"session_id": "kill-sess-1"})
            if not listed.get("ok"):
                raise RuntimeError(f"schedule.list after SIGKILL recovery failed: {listed}")
            ids = [s["id"] for s in listed["result"].get("schedules", [])]
            if ids != [sched_id]:
                raise RuntimeError(f"persisted schedule mismatch after SIGKILL: got {ids}, want {[sched_id]}")

        d2.stop(signal.SIGTERM)
        orphans_after = probe_child_pids(d2.proc.pid, os_name)
        if orphans_after:
            raise RuntimeError(f"orphaned child processes after clean stop: {orphans_after}")

        return ScenarioResult(
            name="kill",
            passed=True,
            duration_ms=(time.perf_counter() - t0) * 1000.0,
            metrics={
                "stale_socket_present": stale_present,
                "recovery_ms": round(recovery_ms, 2),
                "orphan_count": len(orphans) + len(orphans_after),
                "lost_work": 0,
                "duplicated_work": 0,
            },
        )
    except Exception as exc:
        if d1 is not None:
            d1.stop(signal.SIGKILL)
        if d2 is not None:
            d2.stop(signal.SIGKILL)
        return ScenarioResult(
            name="kill",
            passed=False,
            duration_ms=(time.perf_counter() - t0) * 1000.0,
            error=str(exc),
        )
    finally:
        cleanup_tempdir(work_dir)


def run_fault_disconnect(binary: str) -> ScenarioResult:
    """Fault 2: Abrupt controller drop -> FIFO handover + explicit serve.takeover."""
    t0 = time.perf_counter()
    work_dir = make_short_tempdir()
    sock_path = os.path.join(work_dir, "s.sock")
    state_dir = os.path.join(work_dir, "state")
    daemon: DaemonHandle | None = None
    c1: UnixRPCClient | None = None
    c2: UnixRPCClient | None = None
    c3: UnixRPCClient | None = None
    try:
        daemon, _ = start_daemon(binary, sock_path, state_dir, work_dir, schedules=True)
        c1 = UnixRPCClient(sock_path)
        # Wait briefly for start_daemon's readiness probe connection to finish draining.
        deadline = time.perf_counter() + 2.0
        s1: dict[str, Any] = {}
        while time.perf_counter() < deadline:
            s1 = c1.call("serve.status")
            if s1.get("ok") and s1["result"].get("controller"):
                break
            time.sleep(0.005)
        if not s1.get("ok") or not s1["result"].get("controller"):
            raise RuntimeError(f"c1 did not become initial controller: {s1}")

        # Create work as c1.
        r1 = c1.call(
            "session.schedule.create",
            {
                "session_id": "disc-sess",
                "prompt": "from-c1",
                "delay_ms": 3_600_000,
                "permission_mode": "plan",
            },
        )
        if not r1.get("ok"):
            raise RuntimeError(f"c1 schedule.create failed: {r1}")

        # Connect c2 while c1 controls: must be waiting and get E_CONTROLLER_BUSY.
        c2 = UnixRPCClient(sock_path)
        s2 = c2.call("serve.status")
        if not s2.get("ok") or s2["result"].get("controller"):
            raise RuntimeError(f"c2 should be waiting, got: {s2}")
        busy = c2.call("hello", {"protocol": 1})
        if busy.get("ok") or busy.get("error", {}).get("code") != "E_CONTROLLER_BUSY":
            raise RuntimeError(f"expected E_CONTROLLER_BUSY for waiting client, got: {busy}")

        # Abruptly drop c1 and measure FIFO handover to c2.
        t_drop = time.perf_counter()
        c1.close()
        c1 = None

        promoted = False
        handover_ms = 0.0
        while time.perf_counter() - t_drop < 5.0:
            st = c2.call("serve.status")
            if st.get("ok") and st["result"].get("controller"):
                handover_ms = (time.perf_counter() - t_drop) * 1000.0
                promoted = True
                break
            time.sleep(0.002)
        if not promoted:
            raise RuntimeError("waiting client c2 was not promoted via FIFO handover within 5s")

        r2 = c2.call(
            "session.schedule.create",
            {
                "session_id": "disc-sess",
                "prompt": "from-c2",
                "delay_ms": 3_600_000,
                "permission_mode": "plan",
            },
        )
        if not r2.get("ok"):
            raise RuntimeError(f"c2 schedule.create after handover failed: {r2}")

        # Connect c3 and invoke explicit serve.takeover while c2 is active.
        c3 = UnixRPCClient(sock_path)
        t_take = time.perf_counter()
        tk = c3.call("serve.takeover")
        takeover_ms = (time.perf_counter() - t_take) * 1000.0
        if not tk.get("ok") or not tk["result"].get("controller") or not tk["result"].get("took_over"):
            raise RuntimeError(f"c3 serve.takeover failed: {tk}")

        r3 = c3.call(
            "session.schedule.create",
            {
                "session_id": "disc-sess",
                "prompt": "from-c3",
                "delay_ms": 3_600_000,
                "permission_mode": "plan",
            },
        )
        if not r3.get("ok"):
            raise RuntimeError(f"c3 schedule.create after takeover failed: {r3}")

        listed = c3.call("session.schedule.list", {"session_id": "disc-sess"})
        prompts = sorted(s["prompt"] for s in listed["result"].get("schedules", []))
        expected = ["from-c1", "from-c2", "from-c3"]
        lost = len(set(expected) - set(prompts))
        dup = max(0, len(prompts) - len(set(prompts)))
        if prompts != expected:
            raise RuntimeError(f"work mismatch after handover/takeover: got {prompts}, want {expected}")

        c3.close()
        c3 = None
        c2.close()
        c2 = None
        daemon.stop(signal.SIGTERM)

        return ScenarioResult(
            name="disconnect",
            passed=True,
            duration_ms=(time.perf_counter() - t0) * 1000.0,
            metrics={
                "handover_ms": round(handover_ms, 2),
                "takeover_ms": round(takeover_ms, 2),
                "lost_work": lost,
                "duplicated_work": dup,
            },
        )
    except Exception as exc:
        for c in (c1, c2, c3):
            if c is not None:
                c.close()
        if daemon is not None:
            daemon.stop(signal.SIGKILL)
        return ScenarioResult(
            name="disconnect",
            passed=False,
            duration_ms=(time.perf_counter() - t0) * 1000.0,
            error=str(exc),
        )
    finally:
        cleanup_tempdir(work_dir)


def run_fault_restart(binary: str, os_name: str) -> ScenarioResult:
    """Fault 3: Clean SIGTERM restart, socket unlink, persisted state, bounded recovery."""
    t0 = time.perf_counter()
    work_dir = make_short_tempdir()
    sock_path = os.path.join(work_dir, "s.sock")
    state_dir = os.path.join(work_dir, "state")
    d1: DaemonHandle | None = None
    d2: DaemonHandle | None = None
    try:
        d1, _ = start_daemon(binary, sock_path, state_dir, work_dir, schedules=True)
        expected_ids: list[str] = []
        with UnixRPCClient(sock_path) as c:
            c.wait_controller()
            for i in range(5):
                r = c.call(
                    "session.schedule.create",
                    {
                        "session_id": "restart-sess",
                        "prompt": f"restart-item-{i}",
                        "delay_ms": 3_600_000,
                        "permission_mode": "plan",
                    },
                )
                if not r.get("ok"):
                    raise RuntimeError(f"schedule.create {i} failed: {r}")
                expected_ids.append(r["result"]["schedule"]["id"])

        rc = d1.stop(signal.SIGTERM, timeout=5.0)
        if rc != 0:
            raise RuntimeError(f"clean SIGTERM shutdown exited {rc}: {d1.stderr_text().strip()}")
        if os.path.exists(sock_path):
            raise RuntimeError("socket file was not unlinked on clean SIGTERM shutdown")
        orphans = probe_child_pids(d1.proc.pid, os_name)
        if orphans:
            raise RuntimeError(f"orphans after clean restart shutdown: {orphans}")

        d2, recovery_ms = start_daemon(binary, sock_path, state_dir, work_dir, schedules=True)
        with UnixRPCClient(sock_path) as c:
            c.wait_controller()
            listed = c.call("session.schedule.list", {"session_id": "restart-sess"})
            if not listed.get("ok"):
                raise RuntimeError(f"schedule.list after restart failed: {listed}")
            got_ids = sorted(s["id"] for s in listed["result"].get("schedules", []))
            if got_ids != sorted(expected_ids):
                raise RuntimeError(f"persisted schedules mismatch: got {len(got_ids)}, want {len(expected_ids)}")

        d2.stop(signal.SIGTERM)
        return ScenarioResult(
            name="restart",
            passed=True,
            duration_ms=(time.perf_counter() - t0) * 1000.0,
            metrics={
                "recovery_ms": round(recovery_ms, 2),
                "persisted_count": len(expected_ids),
                "orphan_count": len(orphans),
                "lost_work": 0,
                "duplicated_work": 0,
            },
        )
    except Exception as exc:
        if d1 is not None:
            d1.stop(signal.SIGKILL)
        if d2 is not None:
            d2.stop(signal.SIGKILL)
        return ScenarioResult(
            name="restart",
            passed=False,
            duration_ms=(time.perf_counter() - t0) * 1000.0,
            error=str(exc),
        )
    finally:
        cleanup_tempdir(work_dir)


def run_fault_slow_client(binary: str, os_name: str) -> ScenarioResult:
    """Fault 4: Unread socket buffer stall -> non-blocking status + clean takeover + bounded RSS."""
    t0 = time.perf_counter()
    work_dir = make_short_tempdir()
    sock_path = os.path.join(work_dir, "s.sock")
    state_dir = os.path.join(work_dir, "state")
    daemon: DaemonHandle | None = None
    slow: socket.socket | None = None
    fast: UnixRPCClient | None = None
    try:
        daemon, _ = start_daemon(binary, sock_path, state_dir, work_dir, schedules=True)
        rss_before = probe_rss_kib(daemon.proc.pid, os_name)

        # Connect slow controller with small receive buffer and never read responses.
        slow = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        try:
            slow.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 4096)
        except OSError:
            pass
        slow.settimeout(0.2)
        slow.connect(sock_path)

        # Flood requests without reading to saturate the client's unread buffer.
        burst = b"".join(
            (json.dumps({"id": f"slow-{i}", "op": "serve.state"}) + "\n").encode("utf-8")
            for i in range(400)
        )
        sent_bytes = 0
        try:
            for offset in range(0, len(burst), 4096):
                slow.sendall(burst[offset : offset + 4096])
                sent_bytes += min(4096, len(burst) - offset)
        except (socket.timeout, BlockingIOError, BrokenPipeError, OSError):
            pass

        # A second client must get a prompt non-blocking serve.status response.
        fast = UnixRPCClient(sock_path, timeout=5.0)
        t_st = time.perf_counter()
        st = fast.call("serve.status")
        status_ms = (time.perf_counter() - t_st) * 1000.0
        if not st.get("ok"):
            raise RuntimeError(f"serve.status blocked or failed under slow client: {st}")

        # Explicit takeover must evict the stalled controller promptly.
        t_tk = time.perf_counter()
        tk = fast.call("serve.takeover", timeout=10.0)
        takeover_ms = (time.perf_counter() - t_tk) * 1000.0
        if not tk.get("ok") or not tk["result"].get("controller"):
            raise RuntimeError(f"serve.takeover failed against slow client: {tk}")

        # Verify fast client can now execute normal ops.
        hi = fast.call("hello", {"protocol": 1})
        if not hi.get("ok"):
            raise RuntimeError(f"hello after slow-client takeover failed: {hi}")

        rss_after = probe_rss_kib(daemon.proc.pid, os_name)
        rss_delta_kib = (rss_after - rss_before) if (rss_before is not None and rss_after is not None) else None

        fast.close()
        fast = None
        slow.close()
        slow = None
        daemon.stop(signal.SIGTERM)

        return ScenarioResult(
            name="slow_client",
            passed=True,
            duration_ms=(time.perf_counter() - t0) * 1000.0,
            metrics={
                "sent_bytes": sent_bytes,
                "status_ms": round(status_ms, 2),
                "takeover_ms": round(takeover_ms, 2),
                "rss_before_kib": rss_before,
                "rss_after_kib": rss_after,
                "rss_delta_kib": rss_delta_kib,
            },
        )
    except Exception as exc:
        if fast is not None:
            fast.close()
        if slow is not None:
            try:
                slow.close()
            except Exception:
                pass
        if daemon is not None:
            daemon.stop(signal.SIGKILL)
        return ScenarioResult(
            name="slow_client",
            passed=False,
            duration_ms=(time.perf_counter() - t0) * 1000.0,
            error=str(exc),
        )
    finally:
        cleanup_tempdir(work_dir)


def run_fault_two_writers(binary: str) -> ScenarioResult:
    """Fault 5: Two concurrent socket clients + external SQLite WAL writer."""
    t0 = time.perf_counter()
    work_dir = make_short_tempdir()
    sock_path = os.path.join(work_dir, "s.sock")
    state_dir = os.path.join(work_dir, "state")
    daemon: DaemonHandle | None = None
    try:
        daemon, _ = start_daemon(binary, sock_path, state_dir, work_dir, schedules=True)

        # Seed one schedule so sessions.sqlite and its schema exist before external writer starts.
        with UnixRPCClient(sock_path) as c:
            c.wait_controller()
            seed = c.call(
                "session.schedule.create",
                {
                    "session_id": "tw-sess",
                    "prompt": "seed",
                    "delay_ms": 3_600_000,
                    "permission_mode": "plan",
                },
            )
            if not seed.get("ok"):
                raise RuntimeError(f"seed schedule.create failed: {seed}")

        db_path = sessions_db_path(state_dir)
        per_socket_client = 20
        ext_count = 20
        expected_total = 1 + (2 * per_socket_client) + ext_count

        def socket_writer(worker_name: str, count: int) -> list[str]:
            created: list[str] = []
            for i in range(count):
                prompt = f"{worker_name}-{i}"

                def find_existing() -> str | None:
                    for _ in range(50):
                        try:
                            with UnixRPCClient(sock_path, timeout=5.0) as chk:
                                tk_chk = chk.call("serve.takeover")
                                if not tk_chk.get("ok"):
                                    time.sleep(0.005)
                                    continue
                                listed = chk.call("session.schedule.list", {"session_id": "tw-sess"})
                                if listed.get("ok"):
                                    for s in listed["result"].get("schedules", []):
                                        if s.get("prompt") == prompt:
                                            return str(s["id"])
                                    return None
                        except Exception:
                            time.sleep(0.005)
                    return None

                for attempt in range(200):
                    try:
                        with UnixRPCClient(sock_path, timeout=5.0) as c:
                            r = c.call(
                                "session.schedule.create",
                                {
                                    "session_id": "tw-sess",
                                    "prompt": prompt,
                                    "delay_ms": 3_600_000,
                                    "permission_mode": "plan",
                                },
                            )
                            if r.get("ok"):
                                created.append(r["result"]["schedule"]["id"])
                                break
                            code = r.get("error", {}).get("code")
                            if code == "E_CONTROLLER_BUSY":
                                tk = c.call("serve.takeover")
                                if tk.get("ok"):
                                    r2 = c.call(
                                        "session.schedule.create",
                                        {
                                            "session_id": "tw-sess",
                                            "prompt": prompt,
                                            "delay_ms": 3_600_000,
                                            "permission_mode": "plan",
                                        },
                                    )
                                    if r2.get("ok"):
                                        created.append(r2["result"]["schedule"]["id"])
                                        break
                                time.sleep(0.005 + (attempt % 5) * 0.003)
                                continue
                            if code == "E_STORE_ERROR":
                                time.sleep(0.01)
                                continue
                            raise RuntimeError(f"{worker_name} create {i} failed: {r}")
                    except (EOFError, BrokenPipeError, ConnectionResetError, OSError):
                        # Peer socket client took over; confirm whether our write already
                        # committed before retrying so we never duplicate work.
                        time.sleep(0.01 + (attempt % 5) * 0.003)
                        existing = find_existing()
                        if existing is not None:
                            created.append(existing)
                            break
                        continue
                else:
                    raise RuntimeError(f"{worker_name} exhausted retries on item {i}")
            return created

        def external_sqlite_writer(count: int) -> list[str]:
            conn = sqlite3.connect(db_path, timeout=10.0)
            conn.execute("PRAGMA journal_mode=WAL")
            conn.execute("PRAGMA busy_timeout=5000")
            inserted: list[str] = []
            try:
                now_iso = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
                run_iso = "2099-01-01T00:00:00Z"
                for i in range(count):
                    sid = f"ext-sched-{i:03d}"
                    for _ in range(30):
                        try:
                            conn.execute(
                                """
                                INSERT INTO schedules (
                                    id, session_id, prompt, run_at, status,
                                    work_dir, permission_mode, weakened_settings,
                                    created_at, updated_at
                                ) VALUES (?, ?, ?, ?, 'pending', '', 'plan', '', ?, ?)
                                """,
                                (sid, "tw-sess", f"ext-{i}", run_iso, now_iso, now_iso),
                            )
                            conn.commit()
                            inserted.append(sid)
                            break
                        except sqlite3.OperationalError as exc:
                            if "locked" in str(exc).lower() or "busy" in str(exc).lower():
                                time.sleep(0.01)
                                continue
                            raise
                    else:
                        raise RuntimeError(f"external SQLite writer timed out on {sid}")
            finally:
                conn.close()
            return inserted

        with ThreadPoolExecutor(max_workers=3) as pool:
            f1 = pool.submit(socket_writer, "sockA", per_socket_client)
            f2 = pool.submit(socket_writer, "sockB", per_socket_client)
            f3 = pool.submit(external_sqlite_writer, ext_count)
            ids1 = f1.result()
            ids2 = f2.result()
            ids3 = f3.result()

        with UnixRPCClient(sock_path, timeout=5.0) as c:
            c.call("serve.takeover")
            listed = c.call("session.schedule.list", {"session_id": "tw-sess"})
            if not listed.get("ok"):
                raise RuntimeError(f"schedule.list after concurrent writes failed: {listed}")
            all_rows = listed["result"].get("schedules", [])

        seen_prompts = [r["prompt"] for r in all_rows]
        unique_prompts = set(seen_prompts)
        dup_count = len(seen_prompts) - len(unique_prompts)
        lost_count = max(0, expected_total - len(unique_prompts))

        daemon.stop(signal.SIGTERM)
        ok_integrity, integrity_msg = sqlite_integrity_ok(db_path)

        if not ok_integrity:
            raise RuntimeError(f"SQLite integrity check failed: {integrity_msg}")
        if lost_count != 0 or dup_count != 0 or len(all_rows) != expected_total:
            raise RuntimeError(
                f"concurrent write integrity mismatch: got {len(unique_prompts)}/{expected_total} "
                f"unique prompts, total rows={len(all_rows)} "
                f"(lost={lost_count}, dup={dup_count}, sockA={len(ids1)}, sockB={len(ids2)}, ext={len(ids3)})"
            )

        return ScenarioResult(
            name="two_writers",
            passed=True,
            duration_ms=(time.perf_counter() - t0) * 1000.0,
            metrics={
                "expected_schedules": expected_total,
                "observed_schedules": len(all_rows),
                "lost_work": lost_count,
                "duplicated_work": dup_count,
                "sqlite_integrity": integrity_msg,
            },
        )
    except Exception as exc:
        if daemon is not None:
            daemon.stop(signal.SIGKILL)
        return ScenarioResult(
            name="two_writers",
            passed=False,
            duration_ms=(time.perf_counter() - t0) * 1000.0,
            error=str(exc),
        )
    finally:
        cleanup_tempdir(work_dir)


def run_fault_full_disk(binary: str) -> ScenarioResult:
    """Fault 6: RLIMIT_FSIZE enforcement -> clean E_STORE_ERROR, daemon survival, DB integrity."""
    t0 = time.perf_counter()
    work_dir = make_short_tempdir()
    sock_path = os.path.join(work_dir, "s.sock")
    state_dir = os.path.join(work_dir, "state")
    daemon: DaemonHandle | None = None
    try:
        # 128 KiB file-size cap: enough for SQLite schema init, small enough to
        # trigger EFBIG on multi-KB schedule writes.
        daemon, _ = start_daemon(
            binary,
            sock_path,
            state_dir,
            work_dir,
            schedules=True,
            fsize_limit_bytes=128 * 1024,
        )
        got_store_error = False
        writes_before_error = 0
        payload = "X" * 16_384

        with UnixRPCClient(sock_path, timeout=5.0) as c:
            c.wait_controller()
            for i in range(60):
                r = c.call(
                    "session.schedule.create",
                    {
                        "session_id": "disk-full-sess",
                        "prompt": f"fill-{i}-{payload}",
                        "delay_ms": 3_600_000,
                        "permission_mode": "plan",
                    },
                )
                if r.get("ok"):
                    writes_before_error += 1
                    continue
                code = r.get("error", {}).get("code")
                if code == "E_STORE_ERROR":
                    got_store_error = True
                    break
                raise RuntimeError(f"unexpected error code under RLIMIT_FSIZE: {r}")

            if not got_store_error:
                raise RuntimeError("did not trigger E_STORE_ERROR under 128 KiB RLIMIT_FSIZE")

            # Daemon must survive and continue serving control + read ops cleanly.
            st = c.call("serve.status")
            if not st.get("ok"):
                raise RuntimeError(f"daemon failed serve.status after E_STORE_ERROR: {st}")
            hi = c.call("hello", {"protocol": 1})
            if not hi.get("ok"):
                raise RuntimeError(f"daemon failed hello after E_STORE_ERROR: {hi}")

        if daemon.proc.poll() is not None:
            raise RuntimeError(f"daemon crashed after RLIMIT_FSIZE (rc={daemon.proc.returncode})")

        daemon.stop(signal.SIGTERM)
        ok_integrity, integrity_msg = sqlite_integrity_ok(sessions_db_path(state_dir))
        if not ok_integrity:
            raise RuntimeError(f"SQLite integrity check failed after RLIMIT_FSIZE: {integrity_msg}")

        return ScenarioResult(
            name="full_disk",
            passed=True,
            duration_ms=(time.perf_counter() - t0) * 1000.0,
            metrics={
                "rlimit_fsize_bytes": 128 * 1024,
                "writes_before_error": writes_before_error,
                "store_error_observed": got_store_error,
                "daemon_survived": True,
                "sqlite_integrity": integrity_msg,
            },
        )
    except Exception as exc:
        if daemon is not None:
            daemon.stop(signal.SIGKILL)
        return ScenarioResult(
            name="full_disk",
            passed=False,
            duration_ms=(time.perf_counter() - t0) * 1000.0,
            error=str(exc),
        )
    finally:
        cleanup_tempdir(work_dir)


def run_fault_sleep_wake(binary: str) -> ScenarioResult:
    """Fault 7: SIGSTOP/SIGCONT pause past overdue schedule -> prompt wake & transition."""
    t0 = time.perf_counter()
    work_dir = make_short_tempdir()
    sock_path = os.path.join(work_dir, "s.sock")
    state_dir = os.path.join(work_dir, "state")
    daemon: DaemonHandle | None = None
    paused = False
    try:
        daemon, _ = start_daemon(binary, sock_path, state_dir, work_dir, schedules=True)
        with UnixRPCClient(sock_path) as c:
            c.wait_controller()
            created = c.call(
                "session.schedule.create",
                {
                    "session_id": "sleep-wake-sess",
                    "prompt": "overdue-after-wake",
                    "delay_ms": 600,
                    "permission_mode": "plan",
                },
            )
            if not created.get("ok"):
                raise RuntimeError(f"schedule.create failed: {created}")
            sched_id = created["result"]["schedule"]["id"]

        # Pause daemon with SIGSTOP past the schedule's run_at deadline.
        pause_s = 1.5
        os.kill(daemon.proc.pid, signal.SIGSTOP)
        paused = True
        time.sleep(pause_s)

        # Resume daemon and measure immediate wake responsiveness.
        t_wake = time.perf_counter()
        os.kill(daemon.proc.pid, signal.SIGCONT)
        paused = False

        with UnixRPCClient(sock_path, timeout=5.0) as c:
            st = c.call("serve.status")
            wake_ms = (time.perf_counter() - t_wake) * 1000.0
            if not st.get("ok"):
                raise RuntimeError(f"serve.status after SIGCONT failed: {st}")
            c.wait_controller()

            # Wait for the overdue schedule to transition out of 'pending' (no stuck jobs).
            final_status = "pending"
            deadline = time.perf_counter() + 8.0
            while time.perf_counter() < deadline:
                listed = c.call("session.schedule.list", {"session_id": "sleep-wake-sess"})
                if listed.get("ok"):
                    for item in listed["result"].get("schedules", []):
                        if item["id"] == sched_id:
                            final_status = item["status"]
                            break
                if final_status not in ("pending", "running"):
                    break
                time.sleep(0.05)

            if final_status in ("pending", "running"):
                raise RuntimeError(
                    f"overdue schedule {sched_id} remained stuck in status={final_status!r} after SIGCONT"
                )

        daemon.stop(signal.SIGTERM)
        return ScenarioResult(
            name="sleep_wake",
            passed=True,
            duration_ms=(time.perf_counter() - t0) * 1000.0,
            metrics={
                "pause_s": pause_s,
                "wake_ms": round(wake_ms, 2),
                "final_schedule_status": final_status,
                "stuck_jobs": 0,
            },
        )
    except Exception as exc:
        if daemon is not None:
            if paused:
                try:
                    os.kill(daemon.proc.pid, signal.SIGCONT)
                except OSError:
                    pass
            daemon.stop(signal.SIGKILL)
        return ScenarioResult(
            name="sleep_wake",
            passed=False,
            duration_ms=(time.perf_counter() - t0) * 1000.0,
            error=str(exc),
        )
    finally:
        cleanup_tempdir(work_dir)


def run_sustained_load(
    binary: str,
    os_name: str,
    *,
    mode: str,
    soak_seconds: float,
) -> ScenarioResult:
    """Sustained RPC + reconnect + schedule churn pass for RSS and open-FD tracking."""
    t0 = time.perf_counter()
    work_dir = make_short_tempdir()
    sock_path = os.path.join(work_dir, "s.sock")
    state_dir = os.path.join(work_dir, "state")
    daemon: DaemonHandle | None = None
    try:
        daemon, _ = start_daemon(binary, sock_path, state_dir, work_dir, schedules=True)
        pid = daemon.proc.pid

        # Warm up 10 RPCs before taking baseline RSS/FD sample so one-time init settles.
        with UnixRPCClient(sock_path) as c:
            for _ in range(10):
                r = c.call("serve.status")
                if not r.get("ok"):
                    raise RuntimeError(f"warmup serve.status failed: {r}")

        rss_initial = probe_rss_kib(pid, os_name)
        fd_initial = probe_open_fds(pid, os_name)
        rss_peak = rss_initial
        fd_peak = fd_initial

        rpc_count = 0
        reconnect_count = 0
        schedule_churn = 0
        samples: list[dict[str, Any]] = []

        def sample_telemetry() -> None:
            nonlocal rss_peak, fd_peak
            rss = probe_rss_kib(pid, os_name)
            fds = probe_open_fds(pid, os_name)
            if rss is not None and (rss_peak is None or rss > rss_peak):
                rss_peak = rss
            if fds is not None and (fd_peak is None or fds > fd_peak):
                fd_peak = fds
            samples.append(
                {
                    "elapsed_s": round(time.perf_counter() - t0, 2),
                    "rss_kib": rss,
                    "open_fds": fds,
                }
            )

        if mode == "pr":
            # Fast PR tier: 300 RPCs across 50 reconnects + 20 schedule create/cancel cycles.
            total_reconnects = 50
            rpcs_per_conn = 6
            for conn_idx in range(total_reconnects):
                with UnixRPCClient(sock_path, timeout=5.0) as c:
                    c.wait_controller()
                    reconnect_count += 1
                    for j in range(rpcs_per_conn):
                        op = "serve.status" if (j % 2 == 0) else "host.resources.status"
                        r = c.call(op, {} if op != "serve.status" else None)
                        if not r.get("ok"):
                            raise RuntimeError(f"{op} failed during PR load: {r}")
                        rpc_count += 1
                    if conn_idx % 3 == 0:
                        cr = c.call(
                            "session.schedule.create",
                            {
                                "session_id": "load-sess",
                                "prompt": f"churn-{conn_idx}",
                                "delay_ms": 3_600_000,
                                "permission_mode": "plan",
                            },
                        )
                        if not cr.get("ok"):
                            raise RuntimeError(f"schedule.create failed during PR load: {cr}")
                        sid = cr["result"]["schedule"]["id"]
                        ca = c.call("session.schedule.cancel", {"id": sid})
                        if not ca.get("ok"):
                            raise RuntimeError(f"schedule.cancel failed during PR load: {ca}")
                        schedule_churn += 1
                        rpc_count += 2
                if conn_idx % 10 == 9:
                    sample_telemetry()
        else:
            # Extended soak tier: run sustained RPC, reconnect, and schedule churn for soak_seconds.
            end_time = time.perf_counter() + max(1.0, soak_seconds)
            last_sample = 0.0
            cycle = 0
            while time.perf_counter() < end_time:
                with UnixRPCClient(sock_path, timeout=5.0) as c:
                    c.wait_controller()
                    reconnect_count += 1
                    for j in range(10):
                        op = "serve.status" if (j % 2 == 0) else "host.resources.status"
                        r = c.call(op, {} if op != "serve.status" else None)
                        if not r.get("ok"):
                            raise RuntimeError(f"{op} failed during soak: {r}")
                        rpc_count += 1
                    cr = c.call(
                        "session.schedule.create",
                        {
                            "session_id": "soak-sess",
                            "prompt": f"soak-churn-{cycle}",
                            "delay_ms": 3_600_000,
                            "permission_mode": "plan",
                        },
                    )
                    if not cr.get("ok"):
                        raise RuntimeError(f"schedule.create failed during soak: {cr}")
                    sid = cr["result"]["schedule"]["id"]
                    ca = c.call("session.schedule.cancel", {"id": sid})
                    if not ca.get("ok"):
                        raise RuntimeError(f"schedule.cancel failed during soak: {ca}")
                    schedule_churn += 1
                    rpc_count += 2
                cycle += 1
                now = time.perf_counter()
                if now - last_sample >= 2.0:
                    sample_telemetry()
                    last_sample = now

        sample_telemetry()
        rss_final = probe_rss_kib(pid, os_name)
        fd_final = probe_open_fds(pid, os_name)
        rss_delta = (rss_final - rss_initial) if (rss_initial is not None and rss_final is not None) else None
        fd_delta = (fd_final - fd_initial) if (fd_initial is not None and fd_final is not None) else None

        daemon.stop(signal.SIGTERM)
        orphans = probe_child_pids(pid, os_name)
        if orphans:
            raise RuntimeError(f"orphans after {mode} load: {orphans}")

        return ScenarioResult(
            name="sustained_load" if mode == "pr" else "soak",
            passed=True,
            duration_ms=(time.perf_counter() - t0) * 1000.0,
            metrics={
                "rpc_count": rpc_count,
                "reconnect_count": reconnect_count,
                "schedule_churn": schedule_churn,
                "rss_initial_kib": rss_initial,
                "rss_peak_kib": rss_peak,
                "rss_final_kib": rss_final,
                "rss_delta_kib": rss_delta,
                "fd_initial": fd_initial,
                "fd_peak": fd_peak,
                "fd_final": fd_final,
                "fd_delta": fd_delta,
                "orphan_count": len(orphans),
                "sample_count": len(samples),
            },
        )
    except Exception as exc:
        if daemon is not None:
            daemon.stop(signal.SIGKILL)
        return ScenarioResult(
            name="sustained_load" if mode == "pr" else "soak",
            passed=False,
            duration_ms=(time.perf_counter() - t0) * 1000.0,
            error=str(exc),
        )
    finally:
        cleanup_tempdir(work_dir)


# ---------------------------------------------------------------------------
# Suite runner, budget checks, baseline comparison, and report formatting
# ---------------------------------------------------------------------------


def extract_summary_metrics(scenarios: list[ScenarioResult], mode: str) -> dict[str, Any]:
    by_name = {s.name: s for s in scenarios}
    load_key = "sustained_load" if mode == "pr" else "soak"
    load_m = by_name.get(load_key, ScenarioResult(load_key, False, 0.0)).metrics

    total_orphans = sum(int(s.metrics.get("orphan_count", 0) or 0) for s in scenarios)
    total_lost = sum(int(s.metrics.get("lost_work", 0) or 0) for s in scenarios)
    total_dup = sum(int(s.metrics.get("duplicated_work", 0) or 0) for s in scenarios)

    return {
        "kill_recovery_ms": by_name.get("kill", ScenarioResult("kill", False, 0.0)).metrics.get("recovery_ms"),
        "handover_ms": by_name.get("disconnect", ScenarioResult("disconnect", False, 0.0)).metrics.get("handover_ms"),
        "takeover_ms": by_name.get("disconnect", ScenarioResult("disconnect", False, 0.0)).metrics.get("takeover_ms"),
        "restart_recovery_ms": by_name.get("restart", ScenarioResult("restart", False, 0.0)).metrics.get("recovery_ms"),
        "slow_client_takeover_ms": by_name.get("slow_client", ScenarioResult("slow_client", False, 0.0)).metrics.get("takeover_ms"),
        "wake_ms": by_name.get("sleep_wake", ScenarioResult("sleep_wake", False, 0.0)).metrics.get("wake_ms"),
        "rss_delta_kib": load_m.get("rss_delta_kib"),
        "fd_delta": load_m.get("fd_delta"),
        "orphan_count": total_orphans,
        "lost_work": total_lost,
        "duplicated_work": total_dup,
    }


def evaluate_budgets(
    summary: dict[str, Any],
    budgets: dict[str, float],
    os_name: str,
    arch_name: str,
    mode: str,
) -> dict[str, Any]:
    key = platform_key(os_name, arch_name)
    rss_budget_key = f"FAULT_MAX_{'PR' if mode == 'pr' else 'SOAK'}_RSS_DELTA_KIB_{key}"
    fd_budget_key = f"FAULT_MAX_{'PR' if mode == 'pr' else 'SOAK'}_FD_DELTA_{key}"

    per_os_checks = [
        ("kill_recovery_ms", f"FAULT_MAX_KILL_RECOVERY_MS_{key}", "ms"),
        ("handover_ms", f"FAULT_MAX_HANDOVER_MS_{key}", "ms"),
        ("takeover_ms", f"FAULT_MAX_TAKEOVER_MS_{key}", "ms"),
        ("restart_recovery_ms", f"FAULT_MAX_RESTART_RECOVERY_MS_{key}", "ms"),
        ("slow_client_takeover_ms", f"FAULT_MAX_SLOW_CLIENT_TAKEOVER_MS_{key}", "ms"),
        ("wake_ms", f"FAULT_MAX_WAKE_MS_{key}", "ms"),
        ("rss_delta_kib", rss_budget_key, "KiB"),
        ("fd_delta", fd_budget_key, "fds"),
    ]
    invariant_checks = [
        ("orphan_count", "FAULT_MAX_ORPHANS", "procs"),
        ("lost_work", "FAULT_MAX_LOST_WORK", "items"),
        ("duplicated_work", "FAULT_MAX_DUPLICATED_WORK", "items"),
    ]

    results: list[dict[str, Any]] = []
    violations: list[str] = []
    not_covered: list[str] = []

    for metric, bkey, unit in invariant_checks:
        ceiling = budgets.get(bkey, 0.0)
        val = summary.get(metric)
        if val is None:
            continue
        passed = float(val) <= ceiling
        results.append(
            {
                "metric": metric,
                "budget_key": bkey,
                "measured": val,
                "ceiling": ceiling,
                "unit": unit,
                "status": "PASS" if passed else "FAIL",
            }
        )
        if not passed:
            violations.append(f"{metric}={val} {unit} exceeds ceiling {ceiling} {unit} ({bkey})")

    for metric, bkey, unit in per_os_checks:
        val = summary.get(metric)
        if bkey not in budgets:
            not_covered.append(bkey)
            results.append(
                {
                    "metric": metric,
                    "budget_key": bkey,
                    "measured": val,
                    "ceiling": None,
                    "unit": unit,
                    "status": "NOT COVERED",
                }
            )
            continue
        ceiling = budgets[bkey]
        if val is None:
            results.append(
                {
                    "metric": metric,
                    "budget_key": bkey,
                    "measured": None,
                    "ceiling": ceiling,
                    "unit": unit,
                    "status": "NOT COVERED",
                }
            )
            not_covered.append(bkey)
            continue
        passed = float(val) <= ceiling
        results.append(
            {
                "metric": metric,
                "budget_key": bkey,
                "measured": val,
                "ceiling": ceiling,
                "unit": unit,
                "status": "PASS" if passed else "FAIL",
            }
        )
        if not passed:
            violations.append(f"{metric}={val} {unit} exceeds {os_name}/{arch_name} ceiling {ceiling} {unit} ({bkey})")

    status = "FAIL" if violations else ("NOT COVERED" if len(not_covered) == len(per_os_checks) else "PASS")
    return {
        "platform_key": key,
        "status": status,
        "checks": results,
        "violations": violations,
        "not_covered": not_covered,
    }


def compare_with_baseline(
    candidate_summary: dict[str, Any],
    baseline_summary: dict[str, Any],
    budgets: dict[str, float],
) -> dict[str, Any]:
    """Compare candidate metrics against baseline release binary metrics."""
    rows: list[dict[str, Any]] = []
    regressions: list[str] = []

    # Generous relative + absolute floor tolerances so CI runner jitter does not
    # false-alarm while real latency/memory regressions still fail closed.
    specs = [
        ("kill_recovery_ms", "ms", budgets.get("FAULT_BASELINE_MAX_RATIO_LATENCY", 3.0), 150.0),
        ("handover_ms", "ms", budgets.get("FAULT_BASELINE_MAX_RATIO_LATENCY", 3.0), 50.0),
        ("takeover_ms", "ms", budgets.get("FAULT_BASELINE_MAX_RATIO_LATENCY", 3.0), 50.0),
        ("restart_recovery_ms", "ms", budgets.get("FAULT_BASELINE_MAX_RATIO_LATENCY", 3.0), 150.0),
        ("slow_client_takeover_ms", "ms", budgets.get("FAULT_BASELINE_MAX_RATIO_LATENCY", 3.0), 100.0),
        ("wake_ms", "ms", budgets.get("FAULT_BASELINE_MAX_RATIO_LATENCY", 3.0), 100.0),
        ("rss_delta_kib", "KiB", budgets.get("FAULT_BASELINE_MAX_RATIO_RSS", 2.0), 16_384.0),
        ("fd_delta", "fds", budgets.get("FAULT_BASELINE_MAX_RATIO_FD", 2.0), 8.0),
        ("orphan_count", "procs", 1.0, 0.0),
        ("lost_work", "items", 1.0, 0.0),
        ("duplicated_work", "items", 1.0, 0.0),
    ]

    for metric, unit, max_ratio, abs_floor in specs:
        cand = candidate_summary.get(metric)
        base = baseline_summary.get(metric)
        delta = (round(cand - base, 2) if (cand is not None and base is not None) else None)
        regressed = False
        if cand is not None and base is not None:
            if abs_floor == 0.0:
                regressed = float(cand) > float(base)
            else:
                allowed = max(float(base) * max_ratio, float(base) + abs_floor)
                regressed = float(cand) > allowed
        if regressed:
            regressions.append(
                f"{metric}: candidate={cand} {unit} regressed vs baseline={base} {unit} (delta={delta:+} {unit})"
            )
        rows.append(
            {
                "metric": metric,
                "unit": unit,
                "baseline": base,
                "candidate": cand,
                "delta": delta,
                "regressed": regressed,
            }
        )

    return {
        "status": "FAIL" if regressions else "PASS",
        "rows": rows,
        "regressions": regressions,
    }


def run_suite_for_binary(
    binary: str,
    os_name: str,
    arch_name: str,
    mode: str,
    soak_seconds: float,
    budgets: dict[str, float],
) -> dict[str, Any]:
    t0 = time.perf_counter()
    scenarios = [
        run_stdio_smoke(binary),
        run_fault_kill(binary, os_name),
        run_fault_disconnect(binary),
        run_fault_restart(binary, os_name),
        run_fault_slow_client(binary, os_name),
        run_fault_two_writers(binary),
        run_fault_full_disk(binary),
        run_fault_sleep_wake(binary),
        run_sustained_load(binary, os_name, mode=mode, soak_seconds=soak_seconds),
    ]
    total_ms = round((time.perf_counter() - t0) * 1000.0, 2)
    summary = extract_summary_metrics(scenarios, mode)
    budget_eval = evaluate_budgets(summary, budgets, os_name, arch_name, mode)
    failed_scenarios = [s.name for s in scenarios if not s.passed]
    passed = (len(failed_scenarios) == 0) and (len(budget_eval["violations"]) == 0)

    return {
        "binary": binary,
        "passed": passed,
        "total_duration_ms": total_ms,
        "failed_scenarios": failed_scenarios,
        "scenarios": [
            {
                "name": s.name,
                "passed": s.passed,
                "duration_ms": round(s.duration_ms, 2),
                "metrics": s.metrics,
                "error": s.error,
            }
            for s in scenarios
        ],
        "summary_metrics": summary,
        "budgets": budget_eval,
    }


def render_markdown_summary(report: dict[str, Any]) -> str:
    plat = f"{report['platform']['os']}/{report['platform']['arch']}"
    mode = report["mode"]
    cand = report["candidate"]
    verdict = "PASS" if report["passed"] else "FAIL"
    lines = [
        f"### Host-Plane Black-Box Fault Harness ({mode}, {plat}) — **{verdict}**",
        "",
        f"- Total duration: `{cand['total_duration_ms'] / 1000.0:.2f}s`",
        f"- Budget coverage: `{cand['budgets']['status']}` (`{cand['budgets']['platform_key']}`)",
        "",
        "| Scenario | Status | Duration (ms) | Key Metrics |",
        "| --- | --- | ---: | --- |",
    ]
    for sc in cand["scenarios"]:
        st = "PASS" if sc["passed"] else f"FAIL: {sc['error']}"
        m_items = [f"{k}={v}" for k, v in sc["metrics"].items() if v is not None][:4]
        lines.append(f"| `{sc['name']}` | {st} | {sc['duration_ms']:.1f} | {', '.join(m_items)} |")

    lines.extend(
        [
            "",
            "| Metric | Measured | Ceiling | Status |",
            "| --- | ---: | ---: | --- |",
        ]
    )
    for chk in cand["budgets"]["checks"]:
        meas = "n/a" if chk["measured"] is None else f"{chk['measured']} {chk['unit']}"
        ceil = "none" if chk["ceiling"] is None else f"<= {chk['ceiling']} {chk['unit']}"
        lines.append(f"| `{chk['metric']}` | {meas} | {ceil} | {chk['status']} |")

    if report.get("comparison"):
        comp = report["comparison"]
        lines.extend(
            [
                "",
                f"#### Baseline Release Comparison — **{comp['status']}**",
                "",
                "| Metric | Baseline | Candidate | Delta | Status |",
                "| --- | ---: | ---: | ---: | --- |",
            ]
        )
        for row in comp["rows"]:
            b = "n/a" if row["baseline"] is None else f"{row['baseline']} {row['unit']}"
            c = "n/a" if row["candidate"] is None else f"{row['candidate']} {row['unit']}"
            d = "n/a" if row["delta"] is None else f"{row['delta']:+} {row['unit']}"
            st = "REGRESSED" if row["regressed"] else "OK"
            lines.append(f"| `{row['metric']}` | {b} | {c} | {d} | {st} |")

    lines.append("")
    return "\n".join(lines)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="Standalone black-box fault harness for compiled `manvi serve` binaries."
    )
    parser.add_argument(
        "binary",
        nargs="?",
        default=os.environ.get("MANVI_FAULT_BIN", ""),
        help="Path to candidate `manvi` binary (or set MANVI_FAULT_BIN).",
    )
    parser.add_argument(
        "--baseline-binary",
        default="",
        help="Optional path to baseline release `manvi` binary for side-by-side comparison.",
    )
    parser.add_argument(
        "--mode",
        choices=("pr", "soak"),
        default="pr",
        help="Execution mode: fast PR gating (pr) or extended soak (soak).",
    )
    parser.add_argument(
        "--soak-seconds",
        type=float,
        default=120.0,
        help="Duration in seconds for sustained load when --mode soak (default: 120).",
    )
    parser.add_argument(
        "--budgets",
        default=str(DEFAULT_BUDGETS_PATH),
        help="Path to per-OS budgets .env file.",
    )
    parser.add_argument(
        "--strict-budgets",
        action="store_true",
        help="Exit 3 (NOT COVERED) if the current OS/arch has no measured per-OS budgets.",
    )
    parser.add_argument("--json-out", default="", help="Write machine-readable JSON report to this path.")
    parser.add_argument("--summary-out", default="", help="Write Markdown step summary to this path.")
    parser.add_argument("--platform", default="", help="Override detected OS name (for testing).")
    parser.add_argument("--arch", default="", help="Override detected CPU arch (for testing).")
    args = parser.parse_args(argv)

    os_name, arch_name = detect_platform(args.platform or None, args.arch or None)
    if os_name not in SUPPORTED_PLATFORMS:
        msg = (
            f"host-plane fault harness: unsupported platform {os_name}/{arch_name} "
            f"(supported platforms: {', '.join(sorted(SUPPORTED_PLATFORMS))}); failing closed."
        )
        print(msg, file=sys.stderr)
        if args.json_out:
            Path(args.json_out).parent.mkdir(parents=True, exist_ok=True)
            Path(args.json_out).write_text(
                json.dumps(
                    {
                        "schema_version": 1,
                        "passed": False,
                        "unsupported_platform": True,
                        "platform": {"os": os_name, "arch": arch_name},
                        "error": msg,
                    },
                    indent=2,
                )
                + "\n",
                encoding="utf-8",
            )
        return 2

    if not args.binary:
        print("usage: host_plane_fault_harness.py <path-to-manvi-binary> [options]", file=sys.stderr)
        return 2
    binary = os.path.abspath(args.binary)
    if not os.path.isfile(binary) or not os.access(binary, os.X_OK):
        print(f"host-plane fault harness: binary is not executable: {binary}", file=sys.stderr)
        return 2

    baseline_bin = ""
    if args.baseline_binary:
        baseline_bin = os.path.abspath(args.baseline_binary)
        if not os.path.isfile(baseline_bin) or not os.access(baseline_bin, os.X_OK):
            print(f"host-plane fault harness: baseline binary is not executable: {baseline_bin}", file=sys.stderr)
            return 2

    budgets = parse_budgets_env(Path(args.budgets))
    candidate = run_suite_for_binary(binary, os_name, arch_name, args.mode, args.soak_seconds, budgets)

    baseline: dict[str, Any] | None = None
    comparison: dict[str, Any] | None = None
    if baseline_bin:
        baseline = run_suite_for_binary(baseline_bin, os_name, arch_name, args.mode, args.soak_seconds, budgets)
        comparison = compare_with_baseline(candidate["summary_metrics"], baseline["summary_metrics"], budgets)

    overall_passed = candidate["passed"] and (comparison is None or comparison["status"] == "PASS")
    report: dict[str, Any] = {
        "schema_version": 1,
        "generated_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "mode": args.mode,
        "platform": {"os": os_name, "arch": arch_name},
        "passed": overall_passed,
        "candidate": candidate,
        "baseline": baseline,
        "comparison": comparison,
    }

    summary_md = render_markdown_summary(report)
    if args.json_out:
        out_path = Path(args.json_out)
        out_path.parent.mkdir(parents=True, exist_ok=True)
        out_path.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    if args.summary_out:
        sum_path = Path(args.summary_out)
        sum_path.parent.mkdir(parents=True, exist_ok=True)
        sum_path.write_text(summary_md, encoding="utf-8")

    # Emit concise human-readable output to stdout/stderr.
    for sc in candidate["scenarios"]:
        tag = "PASS" if sc["passed"] else "FAIL"
        detail = f" ({sc['error']})" if sc["error"] else ""
        print(f"fault-harness [{sc['name']}]: {tag} in {sc['duration_ms']:.1f}ms{detail}")
    if candidate["budgets"]["status"] == "NOT COVERED":
        print(
            f"NOT COVERED: per-OS latency/RSS ceilings have no measured values for "
            f"{os_name}/{arch_name} in {args.budgets} (functional fault checks still ran)"
        )
    for v in candidate["budgets"]["violations"]:
        print(f"FAIL: budget violation: {v}", file=sys.stderr)
    if comparison:
        for reg in comparison["regressions"]:
            print(f"FAIL: baseline regression: {reg}", file=sys.stderr)

    if not overall_passed:
        return 1
    if args.strict_budgets and candidate["budgets"]["status"] == "NOT COVERED":
        return 3
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except OSError as exc:
        if exc.errno == errno.EPIPE:
            sys.exit(1)
        raise
