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

from .protocol import validate_image_digest

CONTAINER_MANVI_PATH = "/usr/local/bin/manvi"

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


def build_container_run_cmd(
    *,
    runtime_bin,
    manvi_bin,
    task,
    max_steps,
    max_wall,
    env_overrides=None,
    container_name=None,
):
    """Build the container invocation that runs `manvi run` headlessly.

    Mounts `manvi_bin` read-only at `/usr/local/bin/manvi:ro`, never mounts
    host `.git`, `.env.local`, or verifier test directories, and enforces
    `--max-steps` and `--timeout` on the inner `manvi run` command.
    """
    if not manvi_bin:
        raise ValueError("manvi_bin must be provided")
    abs_bin = os.path.abspath(manvi_bin)
    pinned = task.pinned_image
    env = scrub_container_env(env_overrides)

    cmd = [str(runtime_bin), "run"]
    if container_name:
        cmd.extend(["--name", str(container_name)])
    else:
        cmd.append("--rm")
    cmd.extend(["-v", f"{abs_bin}:{CONTAINER_MANVI_PATH}:ro"])
    if task.workdir:
        cmd.extend(["-w", str(task.workdir)])
    for key in sorted(env):
        cmd.extend(["-e", f"{key}={env[key]}"])
    cmd.append(pinned)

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
    cmd.extend(inner)
    return cmd


class ContainerRunner:
    """Executes `manvi run` inside a task container and runs the official verifier."""

    def __init__(self, runtime_bin="docker", manvi_bin=None, verifier_timeout_s=600):
        self.runtime_bin = str(runtime_bin)
        self.manvi_bin = manvi_bin
        self.verifier_timeout_s = int(verifier_timeout_s)

    def run_episode(self, task, *, max_steps, max_wall, env_overrides=None):
        """Run `manvi` in the task container, then invoke the official verifier.

        Returns `(ManviRunResult, VerifierResult)`. On container failure or
        wall timeout, the verifier verdict is forced to `passed=False`.
        """
        container_name = f"manvi-ext-{os.getpid()}-{int(time.time() * 1000)}"
        cmd = build_container_run_cmd(
            runtime_bin=self.runtime_bin,
            manvi_bin=self.manvi_bin,
            task=task,
            max_steps=max_steps,
            max_wall=max_wall,
            env_overrides=env_overrides,
            container_name=container_name,
        )
        t0 = time.monotonic()
        timeout = int(max_wall) if (max_wall and int(max_wall) > 0) else None
        try:
            proc = subprocess.run(
                cmd,
                capture_output=True,
                text=True,
                timeout=timeout,
                check=False,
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
            self._cleanup_container(container_name)
            stdout = exc.stdout.decode("utf-8", "replace") if isinstance(exc.stdout, bytes) else (exc.stdout or "")
            stderr = exc.stderr.decode("utf-8", "replace") if isinstance(exc.stderr, bytes) else (exc.stderr or "")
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
                error=f"container launch failed: {exc}",
            )

        try:
            verifier_res = self._run_verifier(task, container_name)
        finally:
            self._cleanup_container(container_name)
        return manvi_res, verifier_res

    def _run_verifier(self, task, container_name):
        """Run the external suite's official container verifier command."""
        if not task.verifier_cmd:
            return VerifierResult(
                passed=False,
                exit_code=None,
                output="",
                error="no official verifier command configured",
            )
        cmd = [
            str(part).replace("{container}", container_name).replace("{task_id}", task.task_id)
            for part in task.verifier_cmd
        ]
        try:
            proc = subprocess.run(
                cmd,
                capture_output=True,
                text=True,
                timeout=self.verifier_timeout_s,
                check=False,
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
            subprocess.run(
                [self.runtime_bin, "rm", "-f", container_name],
                capture_output=True,
                text=True,
                timeout=30,
                check=False,
            )
        except OSError:
            pass
