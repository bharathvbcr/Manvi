"""Containerized headless `manvi run` execution and official verifier dispatch.

Stdlib-only. Invokes the external container runtime (Docker/Podman) and
official suite verifier via `subprocess` with:
  - read-only bind mount of the compiled `manvi` binary (`/usr/local/bin/manvi:ro`),
  - pinned `image@sha256:...` container references,
  - strictly allowlisted model/endpoint environment variables (no host secrets,
    `.env.local`, git metadata, or verifier test scripts),
  - fail-closed grading delegated strictly to the official container verifier.
"""
import dataclasses
import os
import subprocess
import time
import uuid

from .protocol import validate_image_digest

CONTAINER_MANVI_PATH = "/usr/local/bin/manvi"

# Strict allowlist of host container runtime binaries.
ALLOWED_RUNTIMES = frozenset({"docker", "podman"})

# Strict allowlist of environment variables forwarded into task containers.
# Host credentials unrelated to the selected model endpoint, git metadata,
# `.env.local` paths, and verifier secrets are never forwarded.
ALLOWED_CONTAINER_ENV_KEYS = frozenset(
    {
        "MANVI_LLM_PROVIDER_DEFAULT",
        "MANVI_MODEL",
        "MANVI_LLM_EFFORT",
        "MANVI_LLM_GEMINI_BASE_URL",
        "MANVI_LLM_OPENAI_BASE_URL",
        "MANVI_LLM_ANTHROPIC_BASE_URL",
        "MANVI_LLM_LOCAL_BASE_URL",
        "MANVI_HARNESS_INIT_ENABLED",
        "MANVI_MAX_STEPS",
        "MANVI_TEMPERATURE",
        "MANVI_TOP_P",
        "MANVI_SEED",
        "OLLAMA_HOST",
        "OPENAI_API_KEY",
        "ANTHROPIC_API_KEY",
        "GEMINI_API_KEY",
        "GOOGLE_API_KEY",
        "CEREBRAS_API_KEY",
    }
)

FORBIDDEN_ENV_PREFIXES = (
    "AWS_",
    "GITHUB_",
    "GH_",
    "GIT_",
    "SSH_",
    "DOCKER_",
    "KUBE",
    "VERIFIER_",
)


def validate_runtime_bin(runtime_bin):
    """Require an allowlisted container runtime binary (`docker` or `podman`)."""
    val = str(runtime_bin or "").strip()
    if val not in ALLOWED_RUNTIMES:
        allowed = ", ".join(sorted(ALLOWED_RUNTIMES))
        raise ValueError(
            f"unsupported container runtime {runtime_bin!r}; expected one of: {allowed}"
        )
    return val


def validate_verifier_cmd(verifier_cmd):
    """Validate that a task verifier is an in-container exec invocation.

    Requires `["docker"|"podman", "exec", "{container}", <cmd>, ...]` so an
    untrusted task manifest can never execute arbitrary host commands or inject
    extra container-runtime flags (e.g. `--privileged`) before `{container}`.
    Returns the validated in-container command arguments (`verifier_cmd[3:]`).
    """
    if not isinstance(verifier_cmd, (list, tuple)) or len(verifier_cmd) < 4:
        raise ValueError(
            "verifier_cmd must be a list of the form "
            "['docker'|'podman', 'exec', '{container}', <cmd>, ...]"
        )
    parts = [str(x) for x in verifier_cmd]
    if any("\x00" in p for p in parts):
        raise ValueError("verifier_cmd must not contain NUL bytes")
    if parts[0] not in ALLOWED_RUNTIMES:
        allowed = ", ".join(sorted(ALLOWED_RUNTIMES))
        raise ValueError(
            f"verifier_cmd[0] must be an allowlisted container runtime ({allowed}), "
            f"got {parts[0]!r}"
        )
    if parts[1] != "exec":
        raise ValueError(f"verifier_cmd[1] must be 'exec', got {parts[1]!r}")
    if parts[2] != "{container}":
        raise ValueError(
            "verifier_cmd[2] must be '{container}' (no extra runtime flags), "
            f"got {parts[2]!r}"
        )
    inner = parts[3:]
    if not inner[0].strip():
        raise ValueError("verifier_cmd inner command must be non-empty")
    return inner


@dataclasses.dataclass(frozen=True)
class TaskSpec:
    """One external benchmark task with pinned container image and verifier."""

    task_id: str
    prompt: str
    image: str
    image_digest: str
    verifier_cmd: list
    workdir: str = "/workspace"

    @property
    def pinned_image(self):
        digest = validate_image_digest(self.image_digest, task_id=self.task_id)
        base = self.image.split("@", 1)[0]
        return f"{base}@{digest}"


@dataclasses.dataclass(frozen=True)
class ManviRunResult:
    """Raw subprocess outcome from headless `manvi run` inside a task container."""

    returncode: int | None
    stdout: str
    stderr: str
    wall_s: float
    timed_out: bool = False
    container_error: str | None = None


@dataclasses.dataclass(frozen=True)
class VerifierResult:
    """Outcome from the external suite's official container verifier."""

    passed: bool | None
    exit_code: int | None
    output: str
    error: str | None = None


def scrub_container_env(env_overrides=None):
    """Filter environment variables to the strict allowlist for task containers.

    Refuses any forbidden prefix or unallowlisted key so host secrets,
    `.env.local` paths, and git metadata never enter a task container.
    """
    clean = {"MANVI_HARNESS_INIT_ENABLED": "false"}
    for k, v in (env_overrides or {}).items():
        if v is None:
            continue
        key = str(k).strip()
        if not key or any(key.startswith(p) for p in FORBIDDEN_ENV_PREFIXES):
            continue
        if key not in ALLOWED_CONTAINER_ENV_KEYS:
            continue
        clean[key] = str(v)
    return clean


def _resource_limit_args(memory_limit=None, cpu_limit=None, pids_limit=None):
    args = []
    if memory_limit:
        args.extend(["--memory", str(memory_limit)])
    if cpu_limit:
        args.extend(["--cpus", str(cpu_limit)])
    if pids_limit is not None and int(pids_limit) > 0:
        args.extend(["--pids-limit", str(int(pids_limit))])
    return args


def _inner_manvi_args(task, *, max_steps, max_wall):
    # Follows `bench/live/run.sh:L190-L191` with `--json` for structured NDJSON telemetry.
    inner = [
        CONTAINER_MANVI_PATH,
        "run",
        "--yolo",
        "--json",
        "-p",
        str(task.prompt),
    ]
    if max_steps and int(max_steps) > 0:
        inner.extend(["--max-steps", str(int(max_steps))])
    if max_wall and int(max_wall) > 0:
        inner.extend(["--timeout", f"{int(max_wall)}s"])
    return inner


def build_container_run_cmd(
    *,
    runtime_bin,
    manvi_bin,
    task,
    max_steps,
    max_wall,
    env_overrides=None,
    container_name=None,
    memory_limit="4g",
    cpu_limit="2",
    pids_limit=512,
):
    """Build a single-shot container invocation that runs `manvi run` headlessly.

    Mounts `manvi_bin` read-only at `/usr/local/bin/manvi:ro`, never mounts
    host `.git`, `.env.local`, or verifier test directories, forwards allowlisted
    env keys by name only (`-e KEY`, reading values from subprocess `env=` so
    secrets never appear in host process arguments), applies container resource
    limits, and enforces `--max-steps` and `--timeout` on `manvi run`.
    """
    runtime = validate_runtime_bin(runtime_bin)
    if not manvi_bin:
        raise ValueError("manvi_bin must be provided")
    abs_bin = os.path.abspath(manvi_bin)
    pinned = task.pinned_image
    env = scrub_container_env(env_overrides)

    cmd = [runtime, "run"]
    if container_name:
        cmd.extend(["--name", str(container_name)])
    else:
        cmd.append("--rm")
    cmd.extend(_resource_limit_args(memory_limit, cpu_limit, pids_limit))
    cmd.extend(["-v", f"{abs_bin}:{CONTAINER_MANVI_PATH}:ro"])
    if task.workdir:
        cmd.extend(["-w", str(task.workdir)])
    for key in sorted(env):
        cmd.extend(["-e", key])
    cmd.append(pinned)
    cmd.extend(_inner_manvi_args(task, max_steps=max_steps, max_wall=max_wall))
    return cmd


def build_container_start_args(
    *,
    manvi_bin,
    task,
    container_name,
    memory_limit="4g",
    cpu_limit="2",
    pids_limit=512,
):
    """Build `run` arguments that start a pinned task container detached.

    Keeping the container alive (`tail -f /dev/null`) ensures the subsequent
    `exec` verifier can run against the container after `manvi run` exits, and
    separates image pull/startup time from the agent's `max_wall` budget.
    """
    if not manvi_bin:
        raise ValueError("manvi_bin must be provided")
    if not container_name:
        raise ValueError("container_name must be provided")
    abs_bin = os.path.abspath(manvi_bin)
    pinned = task.pinned_image

    args = ["-d", "--name", str(container_name)]
    args.extend(_resource_limit_args(memory_limit, cpu_limit, pids_limit))
    args.extend(["-v", f"{abs_bin}:{CONTAINER_MANVI_PATH}:ro"])
    if task.workdir:
        args.extend(["-w", str(task.workdir)])
    args.extend([pinned, "tail", "-f", "/dev/null"])
    return args


def build_container_exec_args(
    *,
    task,
    container_name,
    max_steps,
    max_wall,
    env_overrides=None,
):
    """Build `exec` arguments that run `manvi run` inside a running container.

    Forwards allowlisted environment variable names via `-e KEY` (never
    `-e KEY=VALUE`), so values are read from the subprocess environment and
    never exposed in host process command lines or container metadata.
    """
    if not container_name:
        raise ValueError("container_name must be provided")
    env = scrub_container_env(env_overrides)
    args = []
    if task.workdir:
        args.extend(["-w", str(task.workdir)])
    for key in sorted(env):
        args.extend(["-e", key])
    args.append(str(container_name))
    args.extend(_inner_manvi_args(task, max_steps=max_steps, max_wall=max_wall))
    return args, env


class ContainerRunner:
    """Executes `manvi run` inside a task container and runs the official verifier."""

    def __init__(
        self,
        runtime_bin="docker",
        manvi_bin=None,
        verifier_timeout_s=600,
        startup_timeout_s=300,
        memory_limit="4g",
        cpu_limit="2",
        pids_limit=512,
    ):
        self.runtime_bin = validate_runtime_bin(runtime_bin)
        self.manvi_bin = manvi_bin
        self.verifier_timeout_s = int(verifier_timeout_s)
        self.startup_timeout_s = int(startup_timeout_s)
        self.memory_limit = memory_limit
        self.cpu_limit = cpu_limit
        self.pids_limit = pids_limit

    def _run_runtime(self, subcmd, args, *, timeout, env=None):
        """Invoke an allowlisted container runtime subcommand with shell=False."""
        safe_args = [str(a) for a in args]
        if self.runtime_bin == "docker":
            if subcmd == "run":
                return subprocess.run(
                    ["docker", "run", *safe_args],
                    capture_output=True,
                    text=True,
                    timeout=timeout,
                    env=env,
                    shell=False,
                    check=False,
                )
            if subcmd == "exec":
                return subprocess.run(
                    ["docker", "exec", *safe_args],
                    capture_output=True,
                    text=True,
                    timeout=timeout,
                    env=env,
                    shell=False,
                    check=False,
                )
            if subcmd == "rm":
                return subprocess.run(
                    ["docker", "rm", *safe_args],
                    capture_output=True,
                    text=True,
                    timeout=timeout,
                    env=env,
                    shell=False,
                    check=False,
                )
        elif self.runtime_bin == "podman":
            if subcmd == "run":
                return subprocess.run(
                    ["podman", "run", *safe_args],
                    capture_output=True,
                    text=True,
                    timeout=timeout,
                    env=env,
                    shell=False,
                    check=False,
                )
            if subcmd == "exec":
                return subprocess.run(
                    ["podman", "exec", *safe_args],
                    capture_output=True,
                    text=True,
                    timeout=timeout,
                    env=env,
                    shell=False,
                    check=False,
                )
            if subcmd == "rm":
                return subprocess.run(
                    ["podman", "rm", *safe_args],
                    capture_output=True,
                    text=True,
                    timeout=timeout,
                    env=env,
                    shell=False,
                    check=False,
                )
        raise ValueError(
            f"unsupported container runtime/subcommand: {self.runtime_bin!r} {subcmd!r}"
        )

    def run_episode(self, task, *, max_steps, max_wall, env_overrides=None):
        """Run `manvi` in a detached task container, then invoke the official verifier.

        Returns `(ManviRunResult, VerifierResult)`. On container failure or
        wall timeout, the verifier verdict is forced to `passed=False`.
        """
        container_name = f"manvi-ext-{os.getpid()}-{uuid.uuid4().hex[:12]}"
        start_args = build_container_start_args(
            manvi_bin=self.manvi_bin,
            task=task,
            container_name=container_name,
            memory_limit=self.memory_limit,
            cpu_limit=self.cpu_limit,
            pids_limit=self.pids_limit,
        )
        exec_args, scrubbed_env = build_container_exec_args(
            task=task,
            container_name=container_name,
            max_steps=max_steps,
            max_wall=max_wall,
            env_overrides=env_overrides,
        )

        # Start the container detached first so image pulls do not consume max_wall
        # and the container stays running for the subsequent `exec` verifier.
        t_start = time.monotonic()
        try:
            start_proc = self._run_runtime(
                "run", start_args, timeout=self.startup_timeout_s
            )
        except subprocess.TimeoutExpired:
            self._cleanup_container(container_name)
            return (
                ManviRunResult(
                    returncode=None,
                    stdout="",
                    stderr="",
                    wall_s=time.monotonic() - t_start,
                    timed_out=False,
                    container_error=(
                        f"container startup timed out after {self.startup_timeout_s}s"
                    ),
                ),
                VerifierResult(
                    passed=False,
                    exit_code=None,
                    output="",
                    error=f"container startup timed out after {self.startup_timeout_s}s",
                ),
            )
        except OSError as exc:
            return (
                ManviRunResult(
                    returncode=None,
                    stdout="",
                    stderr="",
                    wall_s=time.monotonic() - t_start,
                    timed_out=False,
                    container_error=str(exc),
                ),
                VerifierResult(
                    passed=False,
                    exit_code=None,
                    output="",
                    error=f"container launch failed: {exc}",
                ),
            )

        if start_proc.returncode != 0:
            self._cleanup_container(container_name)
            err_msg = (start_proc.stderr or start_proc.stdout or "").strip() or (
                f"container startup exited {start_proc.returncode}"
            )
            return (
                ManviRunResult(
                    returncode=start_proc.returncode,
                    stdout=start_proc.stdout or "",
                    stderr=start_proc.stderr or "",
                    wall_s=time.monotonic() - t_start,
                    timed_out=False,
                    container_error=err_msg,
                ),
                VerifierResult(
                    passed=False,
                    exit_code=None,
                    output="",
                    error=f"container startup failed: {err_msg}",
                ),
            )

        t0 = time.monotonic()
        timeout = int(max_wall) if (max_wall and int(max_wall) > 0) else None
        exec_env = dict(os.environ)
        exec_env.update(scrubbed_env)
        try:
            try:
                proc = self._run_runtime(
                    "exec", exec_args, timeout=timeout, env=exec_env
                )
                manvi_res = ManviRunResult(
                    returncode=proc.returncode,
                    stdout=proc.stdout or "",
                    stderr=proc.stderr or "",
                    wall_s=time.monotonic() - t0,
                    timed_out=False,
                    container_error=None,
                )
            except subprocess.TimeoutExpired as exc:
                stdout = (
                    exc.stdout.decode("utf-8", "replace")
                    if isinstance(exc.stdout, bytes)
                    else (exc.stdout or "")
                )
                stderr = (
                    exc.stderr.decode("utf-8", "replace")
                    if isinstance(exc.stderr, bytes)
                    else (exc.stderr or "")
                )
                manvi_res = ManviRunResult(
                    returncode=None,
                    stdout=stdout,
                    stderr=stderr,
                    wall_s=time.monotonic() - t0,
                    timed_out=True,
                    container_error=None,
                )
                return manvi_res, VerifierResult(
                    passed=False,
                    exit_code=None,
                    output="",
                    error="episode exceeded max_wall; verifier skipped (scored fail)",
                )
            except OSError as exc:
                manvi_res = ManviRunResult(
                    returncode=None,
                    stdout="",
                    stderr="",
                    wall_s=time.monotonic() - t0,
                    timed_out=False,
                    container_error=str(exc),
                )
                return manvi_res, VerifierResult(
                    passed=False,
                    exit_code=None,
                    output="",
                    error=f"container exec failed: {exc}",
                )

            verifier_res = self._run_verifier(task, container_name)
            return manvi_res, verifier_res
        finally:
            self._cleanup_container(container_name)

    def _run_verifier(self, task, container_name):
        """Run the external suite's official in-container verifier command."""
        try:
            inner_cmd = validate_verifier_cmd(task.verifier_cmd)
        except ValueError as exc:
            return VerifierResult(
                passed=False,
                exit_code=None,
                output="",
                error=f"invalid verifier command: {exc}",
            )
        inner_args = [
            part.replace("{task_id}", task.task_id) for part in inner_cmd
        ]
        try:
            proc = self._run_runtime(
                "exec",
                [container_name, *inner_args],
                timeout=self.verifier_timeout_s,
            )
        except subprocess.TimeoutExpired:
            return VerifierResult(
                passed=False,
                exit_code=None,
                output="",
                error=f"verifier timed out after {self.verifier_timeout_s}s",
            )
        except OSError as exc:
            return VerifierResult(
                passed=False,
                exit_code=None,
                output="",
                error=f"verifier could not run: {exc}",
            )
        output = ((proc.stdout or "") + "\n" + (proc.stderr or "")).strip()
        return VerifierResult(
            passed=(proc.returncode == 0),
            exit_code=proc.returncode,
            output=output,
            error=None,
        )

    def _cleanup_container(self, container_name):
        try:
            self._run_runtime("rm", ["-f", container_name], timeout=30)
        except (OSError, subprocess.TimeoutExpired):
            pass
