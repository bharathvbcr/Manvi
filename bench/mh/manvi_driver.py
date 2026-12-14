"""Execution driver that routes bench/ coding tasks through `manvi run --json`.

Stdlib only. Maps prefixed targets (`ollama:`, `vllm:`, `lmstudio:`,
`llamacpp:`, `anthropic:`, `gemini:`, `xai:`) onto the `MANVI_*` environment
variables resolved by `manvi/cmd/manvi/runenv.go` and `providers.go`, invokes
the built `manvi` binary inside each materialized sandbox, parses its NDJSON
event stream into the standard `bench/run.py` row contract, detects provider
account refusals (HTTP 401/402/403), and grades the sandbox with the same
out-of-sandbox isolated verifier (`mh.bench.Task.verify`).
"""
from dataclasses import dataclass, field
import json
import os
import re
import shutil
import subprocess
import time
import urllib.parse

from . import keystore
from .model import AccountRefused
from .runtime import (API_ENDPOINTS, LOCAL_ENDPOINTS, api_model_id,
                      api_provider, local_model_id, local_runtime)

HERE = os.path.dirname(os.path.abspath(__file__))
BENCH_DIR = os.path.dirname(HERE)
REPO_ROOT = os.path.dirname(BENCH_DIR)

# Unified provider and model matrix for `grid.py --driver manvi`.
# Covers all six production Manvi backends (three local OpenAI-compatible
# runtimes + three hosted APIs) from a single declarative table.
MANVI_MATRIX = [
    ("ollama", "ollama:qwen3.8:27b"),
    ("vllm", "vllm:Qwen/Qwen2.5-Coder-32B-Instruct"),
    ("lmstudio", "lmstudio:qwen3.8-27b"),
    ("anthropic", "anthropic:claude-sonnet-4-6"),
    ("gemini", "gemini:gemini-2.5-pro"),
    ("xai", "xai:grok-4"),
]

# Production Manvi flag profiles. Python `mh.harness` micro-ablation flags
# (`no-envboot`, `no-loopbreak`, `no-outcap`, `no-groundfs`) are intentionally
# out of scope for the Go `manvi` driver.
MANVI_CONFIGS = {
    "full": {},
    "core-tools": {"MANVI_LLM_LOCAL_CORE_TOOLS_ONLY": "true"},
    "no-batch": {"MANVI_HARNESS_BATCH_TOOL": "off"},
}

DEFAULT_MANVI_MAX_STEPS = 500
DEFAULT_MANVI_TIMEOUT_S = 1800

# Optional per-runtime base URL env overrides so operators can point a matrix
# run at non-default local ports without editing code.
LOCAL_BASE_URL_ENV = {
    "ollama": "MANVI_BENCH_OLLAMA_BASE_URL",
    "vllm": "MANVI_BENCH_VLLM_BASE_URL",
    "lmstudio": "MANVI_BENCH_LMSTUDIO_BASE_URL",
    "llama.cpp": "MANVI_BENCH_LLAMACPP_BASE_URL",
}

# Credential variables each Manvi provider reads (manvi/credentials/credentials.go).
# Only the selected target provider's variables are injected into `manvi run`,
# preserving `mh.keystore` secret isolation across providers.
PROVIDER_CREDENTIAL_VARS = {
    "anthropic": (
        "ANTHROPIC_API_KEY",
        "ANTHROPIC_WORKSPACE_ID",
        "ANTHROPIC_API_KEY_FALLBACK",
        "ANTHROPIC_WORKSPACE_ID_FALLBACK",
    ),
    "gemini": ("GEMINI_API_KEY", "GOOGLE_API_KEY"),
    "xai": ("XAI_API_KEY", "GROK_API_KEY"),
    "local": ("LOCAL_API_KEY",),
}

# Environment keys scrubbed before applying target-specific Manvi settings so
# inherited shell exports never silently override the matrix cell.
STRIP_MANVI_ENV = (
    "MANVI_LLM_PROVIDER_DEFAULT",
    "MANVI_LLM_LOCAL_BASE_URL",
    "MANVI_LLM_LOCAL_MODEL",
    "MANVI_LLM_LOCAL_SEED",
    "MANVI_LLM_LOCAL_TEMPERATURE",
    "MANVI_LLM_LOCAL_TOP_P",
    "MANVI_LLM_LOCAL_CONTEXT_WINDOW",
    "MANVI_LLM_LOCAL_MAX_OUTPUT_TOKENS",
    "MANVI_LLM_LOCAL_CORE_TOOLS_ONLY",
    "MANVI_LLM_TIER_MAIN",
    "MANVI_MODEL",
    "MANVI_HARNESS_BATCH_TOOL",
    "MANVI_HARNESS_SERIAL_LOOKUPS",
    "MANVI_CREDENTIAL_FD",
)

_LOOPBACK_HOSTS = frozenset({"127.0.0.1", "localhost", "::1"})
_CRED_FD_SUPPORT_CACHE = {}

# Exit codes documented in manvi/cmd/manvi/run.go:L86-L111.
EXIT_CODE_MAP = {
    0: (True, "finished"),
    1: (False, "error:ManviRunFailed"),
    2: (False, "max_steps"),
    3: (False, "output_cap"),
    4: (False, "no_answer"),
    5: (False, "unfinished"),
    10: (False, "verify_failed"),
    11: (False, "verify_not_run"),
}

_ACCOUNT_REFUSAL_RE = re.compile(
    r"(?:"
    r"\bHTTP\s+40[123]\b"
    r"|\bstatus(?:\s+code)?\s*[:=]?\s*40[123]\b"
    r"|\b401\s+Unauthorized\b"
    r"|\b402\s+Payment\s+Required\b"
    r"|\b403\s+Forbidden\b"
    r"|credit\s+balance\s+is\s+too\s+low"
    r"|insufficient[_\s]+quota"
    r"|invalid[_\s]+x-api-key"
    r"|authentication_error"
    r"|permission_error"
    r")",
    re.IGNORECASE,
)


@dataclass(frozen=True)
class ManviTarget:
    """Resolved provider, model, endpoint, and env vars for one `manvi run` target."""

    raw: str
    provider: str       # MANVI_LLM_PROVIDER_DEFAULT: local | anthropic | gemini | xai
    backend: str        # ollama | vllm | lmstudio | llama.cpp | anthropic | gemini | xai
    model_id: str       # provider-native model id with routing prefix stripped
    is_local: bool
    local_runtime: object  # str or None
    endpoint: str
    env: dict


@dataclass
class ManviResult:
    """Episode result matching the attributes `bench/run.py` reads from `Harness.run()`."""

    passed: bool
    finished: bool
    stop_reason: str
    steps: int = 0
    tool_calls: int = 0
    wall_s: float = 0.0
    model_latency_s: float = 0.0
    prompt_tokens: int = 0
    output_tokens: int = 0
    tool_errors: int = 0
    errors: list = field(default_factory=list)
    peak_prompt_tokens: int = 0
    eval_duration_ns: int = 0
    prompt_eval_duration_ns: int = 0
    verify_output: str = ""
    events: list = field(default_factory=list)
    exit_code: int = 0
    session_id: str = ""
    cost_nano_usd: int = 0
    cache_read_tokens: int = 0
    unpriced_steps: int = 0
    notices: list = field(default_factory=list)
    final_text: str = ""


def resolve_manvi_bin(override=None):
    """Locate the `manvi` binary without failing during dry-run planning."""
    if override:
        return override
    env_bin = os.environ.get("MANVI_BIN")
    if env_bin:
        return env_bin
    repo_bin = os.path.join(REPO_ROOT, "manvi", "manvi")
    if os.path.isfile(repo_bin) and os.access(repo_bin, os.X_OK):
        return repo_bin
    found = shutil.which("manvi")
    if found:
        return found
    return repo_bin


def validate_base_url(url, is_local=False):
    """Validate a custom provider base URL before passing credentials to it.

    Rejects embedded credentials (userinfo) on all endpoints, and requires
    HTTPS for hosted providers unless the target is an explicit loopback host.
    """
    parsed = urllib.parse.urlparse(url)
    if parsed.scheme not in ("http", "https") or not parsed.hostname:
        raise ValueError(f"invalid base_url {url!r}: expected http(s)://host[:port][/path]")
    if parsed.username is not None or parsed.password is not None:
        raise ValueError("base_url must not contain embedded credentials")
    if not is_local and parsed.scheme != "https":
        if parsed.hostname.lower() not in _LOOPBACK_HOSTS:
            raise ValueError(
                f"hosted provider base_url {url!r} must use https:// "
                f"(http:// is only allowed for loopback hosts)")
    return url


def supports_credential_fd(manvi_bin):
    """Return True if `manvi_bin version --json` advertises `accepts_credential_fd`."""
    if os.name != "posix" or not manvi_bin:
        return False
    cached = _CRED_FD_SUPPORT_CACHE.get(manvi_bin)
    if cached is not None:
        return cached
    supported = False
    try:
        # List argv with shell=False; manvi_bin is operator-configured.
        probe = subprocess.run(  # nosemgrep: python.lang.security.audit.dangerous-subprocess-use-audit
            [manvi_bin, "version", "--json"],
            capture_output=True,
            text=True,
            timeout=5,
            shell=False,
        )
        if probe.returncode == 0 and probe.stdout:
            data = json.loads(probe.stdout)
            supported = isinstance(data, dict) and int(data.get("accepts_credential_fd", 0) or 0) >= 1
    except Exception:
        supported = False
    _CRED_FD_SUPPORT_CACHE[manvi_bin] = supported
    return supported


def resolve_target(model, base_url=None, environ=None):
    """Map a prefixed or bare target string to Manvi provider settings and env vars."""
    env_src = os.environ if environ is None else environ
    hosted = api_provider(model)
    if hosted is not None:
        if hosted not in ("anthropic", "gemini", "xai"):
            raise ValueError(
                f"provider {hosted!r} for target {model!r} is not a supported "
                f"manvi backend (supported: ollama, vllm, lmstudio, llamacpp, "
                f"anthropic, gemini, xai)")
        mid = api_model_id(model)
        if not mid:
            raise ValueError(f"target {model!r} is missing a model name after the prefix")
        if base_url:
            validate_base_url(base_url, is_local=False)
        endpoint = base_url or API_ENDPOINTS[hosted]
        manvi_env = {
            "MANVI_LLM_PROVIDER_DEFAULT": hosted,
            "MANVI_MODEL": mid,
        }
        if hosted == "anthropic":
            manvi_env["MANVI_LLM_TIER_MAIN"] = mid
            if base_url:
                manvi_env["ANTHROPIC_BASE_URL"] = base_url
        elif hosted == "gemini" and base_url:
            manvi_env["MANVI_LLM_GEMINI_BASE_URL"] = base_url
        elif hosted == "xai" and base_url:
            manvi_env["MANVI_LLM_XAI_BASE_URL"] = base_url
        return ManviTarget(
            raw=model,
            provider=hosted,
            backend=hosted,
            model_id=mid,
            is_local=False,
            local_runtime=None,
            endpoint=endpoint,
            env=manvi_env,
        )

    rt = local_runtime(model) or "ollama"
    mid = local_model_id(model)
    if not mid:
        raise ValueError(f"target {model!r} is missing a model name after the prefix")
    env_override = env_src.get(LOCAL_BASE_URL_ENV.get(rt, ""), "").strip()
    custom_local = base_url or env_override
    if custom_local:
        validate_base_url(custom_local, is_local=True)
    endpoint = custom_local or LOCAL_ENDPOINTS[rt]
    manvi_env = {
        "MANVI_LLM_PROVIDER_DEFAULT": "local",
        "MANVI_LLM_LOCAL_BASE_URL": endpoint,
        "MANVI_LLM_LOCAL_MODEL": mid,
        "MANVI_MODEL": mid,
    }
    return ManviTarget(
        raw=model,
        provider="local",
        backend=rt,
        model_id=mid,
        is_local=True,
        local_runtime=rt,
        endpoint=endpoint,
        env=manvi_env,
    )


def build_manvi_env(target, config_name="full", base_env=None, seed=None,
                    num_ctx=None, num_predict=None, temperature=None,
                    top_p=None, reasoning_effort=None):
    """Build the child process environment for one `manvi run --json` call.

    Starts from a secret-scrubbed copy of `base_env`, removes inherited
    `MANVI_*` routing overrides, applies the target and profile settings, and
    injects ONLY the credential variables belonging to `target.provider` from
    `mh.keystore` (never unrelated providers' keys).
    """
    if config_name not in MANVI_CONFIGS:
        raise ValueError(
            f"unsupported manvi config {config_name!r}; choose from "
            f"{', '.join(sorted(MANVI_CONFIGS))}")
    src = os.environ if base_env is None else base_env
    env = keystore._clean_environ(src)
    for k in STRIP_MANVI_ENV:
        env.pop(k, None)
    env.update(target.env)
    env.update(MANVI_CONFIGS[config_name])
    if target.is_local:
        if seed is not None:
            env["MANVI_LLM_LOCAL_SEED"] = str(seed)
        if num_ctx is not None:
            env["MANVI_LLM_LOCAL_CONTEXT_WINDOW"] = str(num_ctx)
        if num_predict is not None:
            env["MANVI_LLM_LOCAL_MAX_OUTPUT_TOKENS"] = str(num_predict)
        if temperature is not None:
            env["MANVI_LLM_LOCAL_TEMPERATURE"] = str(temperature)
        if top_p is not None:
            env["MANVI_LLM_LOCAL_TOP_P"] = str(top_p)
    if reasoning_effort:
        env["MANVI_LLM_EFFORT"] = str(reasoning_effort)

    # Inject only the credential(s) needed by this target's provider.
    for var in PROVIDER_CREDENTIAL_VARS.get(target.provider, ()):
        val = keystore.get(var)
        if val is None and base_env is not None:
            val = base_env.get(var)
        elif val is None:
            val = os.environ.get(var)
        if val:
            env[var] = val
    return env


def scrub_secrets(value, extra_secrets=None):
    """Redact any credential values held by `mh.keystore` before persisting JSON."""
    secrets = []
    for name in keystore.names():
        v = keystore.get(name)
        if v and len(v) >= 6:
            secrets.append(v)
    for v in (extra_secrets or ()):
        if v and len(v) >= 6 and v not in secrets:
            secrets.append(v)
    if not secrets:
        return value

    def _clean(obj):
        if isinstance(obj, str):
            out = obj
            for s in secrets:
                if s in out:
                    out = out.replace(s, "[REDACTED]")
            return out
        if isinstance(obj, list):
            return [_clean(x) for x in obj]
        if isinstance(obj, dict):
            return {k: _clean(v) for k, v in obj.items()}
        return obj

    return _clean(value)


def parse_ndjson_stream(lines):
    """Parse a `manvi run --json` NDJSON event stream into summary metrics.

    Mirrors the event reduction structure in `bench/batching/run_batching.py`
    and projects `session.start`, `step.usage`, `turn.usage`, `tool.start`,
    `tool.result`, `notice`, `error`, and `assistant.text` into the fields
    expected by `bench/run.py`.
    """
    m = {
        "session_id": "",
        "model": "",
        "input_tokens": 0,
        "output_tokens": 0,
        "step_input_tokens": 0,
        "step_output_tokens": 0,
        "peak_prompt_tokens": 0,
        "cache_read_tokens": 0,
        "cost_nano_usd": 0,
        "unpriced_steps": 0,
        "steps": 0,
        "tool_calls": 0,
        "tool_errors": 0,
        "tool_counts": {},
        "notices": [],
        "errors": [],
        "turn_usage_events": 0,
        "bad_lines": 0,
        "events": [],
    }
    final = []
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
        if e.get("agent"):
            continue
        k = e.get("kind")
        if k == "session.start":
            m["session_id"] = e.get("session_id", "") or m["session_id"]
            m["model"] = e.get("model", "") or m["model"]
            m["events"].append({
                "t": "session.start",
                "session_id": m["session_id"],
                "model": m["model"],
            })
        elif k == "turn.usage":
            m["turn_usage_events"] += 1
            for f in ("input_tokens", "output_tokens", "cache_read_tokens",
                      "cost_nano_usd", "unpriced_steps"):
                m[f] += int(e.get(f, 0) or 0)
        elif k == "step.usage":
            m["steps"] += 1
            in_tok = int(e.get("input_tokens", 0) or 0)
            out_tok = int(e.get("output_tokens", 0) or 0)
            m["step_input_tokens"] += in_tok
            m["step_output_tokens"] += out_tok
            if in_tok > m["peak_prompt_tokens"]:
                m["peak_prompt_tokens"] = in_tok
        elif k == "tool.start":
            name = e.get("tool", "") or ""
            m["tool_calls"] += 1
            m["tool_counts"][name] = m["tool_counts"].get(name, 0) + 1
            m["events"].append({"t": "tool.start", "tool": name})
        elif k == "tool.result":
            final = []
            text = (e.get("text", "") or "")[:240]
            is_err = bool(e.get("is_error"))
            if is_err:
                m["tool_errors"] += 1
                tool_name = e.get("tool", "") or "tool"
                m["errors"].append(f"{tool_name}: {text}" if text else f"{tool_name}: error")
            m["events"].append({
                "t": "tool.result",
                "tool": e.get("tool", "") or "",
                "is_error": is_err,
            })
        elif k == "notice":
            text = (e.get("text", "") or "")[:240]
            if text:
                m["notices"].append(text)
                m["events"].append({"t": "notice", "text": text})
        elif k == "error":
            text = (e.get("text", "") or "")[:240]
            if text:
                m["errors"].append(text)
                m["events"].append({"t": "error", "text": text})
        elif k == "assistant.text":
            final.append(e.get("text", "") or "")

    # If the run aborted before `turn.usage` was emitted, fall back to the sum
    # of completed `step.usage` events so token accounting stays accurate.
    if m["turn_usage_events"] == 0:
        m["input_tokens"] = m["step_input_tokens"]
        m["output_tokens"] = m["step_output_tokens"]
    if m["peak_prompt_tokens"] == 0 and m["input_tokens"] > 0:
        m["peak_prompt_tokens"] = m["input_tokens"]
    m["final_text"] = "".join(final)
    return m


def map_exit_code(exit_code, timed_out=False):
    """Map `manvi run` exit status to `(finished, stop_reason)`."""
    if timed_out:
        return False, "wall_timeout"
    if exit_code in EXIT_CODE_MAP:
        return EXIT_CODE_MAP[exit_code]
    return False, f"error:ManviExit{exit_code}"


def detect_account_refusal(exit_code, errors=None, notices=None, stderr=""):
    """Return a concise refusal detail if the provider refused the account (401/402/403).

    Only inspected on non-zero exit codes and only over error/notice/stderr
    channels (never tool results or assistant prose), so a passing coding task
    that happens to test HTTP 401 handling never triggers a false abort.
    """
    if exit_code == 0:
        return None
    candidates = []
    candidates.extend(errors or ())
    candidates.extend(notices or ())
    if stderr:
        candidates.extend(stderr.splitlines())
    for line in candidates:
        if line and _ACCOUNT_REFUSAL_RE.search(line):
            return line.strip()[:240]
    return None


class ManviHarness:
    """Runs one coding benchmark episode via `manvi run --json` and grades with `task.verify()`."""

    def __init__(self, target, config_name, sandbox, task, manvi_bin,
                 max_steps=0, max_wall=1800, seed=None, num_ctx=None,
                 num_predict=None, temperature=None, top_p=None,
                 reasoning_effort=None):
        self.target = target
        self.config_name = config_name
        self.sandbox = sandbox
        self.task = task
        self.manvi_bin = manvi_bin
        self.max_steps = max_steps
        self.max_wall = max_wall
        self.seed = seed
        self.num_ctx = num_ctx
        self.num_predict = num_predict
        self.temperature = temperature
        self.top_p = top_p
        self.reasoning_effort = reasoning_effort

    def build_command(self):
        steps = self.max_steps if self.max_steps and self.max_steps > 0 else DEFAULT_MANVI_MAX_STEPS
        timeout_s = self.max_wall if self.max_wall and self.max_wall > 0 else DEFAULT_MANVI_TIMEOUT_S
        return [
            self.manvi_bin,
            "run",
            "--json",
            "--max-steps",
            str(steps),
            "--timeout",
            f"{int(timeout_s)}s",
            "-p",
            self.task.instruction,
        ]

    def run(self):
        cmd = self.build_command()
        env = build_manvi_env(
            self.target,
            config_name=self.config_name,
            seed=self.seed,
            num_ctx=self.num_ctx,
            num_predict=self.num_predict,
            temperature=self.temperature,
            top_p=self.top_p,
            reasoning_effort=self.reasoning_effort,
        )
        # Collect injected credential values so scrub_secrets can guarantee none
        # ever appear in persisted JSON even if keystore wasn't sealed (e.g. unit tests).
        injected_secrets = [
            env[k] for k in PROVIDER_CREDENTIAL_VARS.get(self.target.provider, ())
            if env.get(k)
        ]
        # Hand ANTHROPIC_API_KEY over Manvi's credential FD when supported so
        # the key is never present in /proc/<pid>/environ of the manvi process.
        cred_r_fd = None
        pass_fds = ()
        if (os.name == "posix"
                and self.target.provider == "anthropic"
                and env.get("ANTHROPIC_API_KEY")
                and supports_credential_fd(self.manvi_bin)):
            r_fd, w_fd = os.pipe()
            try:
                payload = json.dumps(
                    {"ANTHROPIC_API_KEY": env.pop("ANTHROPIC_API_KEY")}
                ).encode("utf-8")
                os.write(w_fd, payload)
            except Exception:
                os.close(r_fd)
                raise
            finally:
                os.close(w_fd)
            cred_r_fd = r_fd
            pass_fds = (r_fd,)
            env["MANVI_CREDENTIAL_FD"] = str(r_fd)

        hard_timeout = (self.max_wall + 30) if (self.max_wall and self.max_wall > 0) else None
        t0 = time.monotonic()
        timed_out = False
        try:
            # List argv with shell=False (no shell interpolation); manvi_bin is
            # resolved from operator CLI/env/repo, not model-controlled input.
            proc = subprocess.run(  # nosemgrep: python.lang.security.audit.dangerous-subprocess-use-audit
                cmd,
                cwd=self.sandbox,
                env=env,
                capture_output=True,
                text=True,
                timeout=hard_timeout,
                shell=False,
                pass_fds=pass_fds,
            )
            stdout = proc.stdout or ""
            stderr = proc.stderr or ""
            rc = proc.returncode
        except subprocess.TimeoutExpired as e:
            timed_out = True
            stdout = e.stdout.decode("utf-8", "replace") if isinstance(e.stdout, bytes) else (e.stdout or "")
            stderr = e.stderr.decode("utf-8", "replace") if isinstance(e.stderr, bytes) else (e.stderr or "")
            rc = -1
        finally:
            if cred_r_fd is not None:
                os.close(cred_r_fd)
        wall_s = time.monotonic() - t0

        parsed = parse_ndjson_stream(stdout.splitlines())
        refusal = detect_account_refusal(
            rc, parsed["errors"], parsed["notices"], stderr,
        )
        if refusal is not None:
            raise AccountRefused(scrub_secrets(refusal, injected_secrets))

        finished, stop_reason = map_exit_code(rc, timed_out=timed_out)
        errors = list(parsed["errors"])
        if rc != 0 and not errors and stderr.strip():
            errors.append(stderr.strip().splitlines()[-1][:240])
        if timed_out and not any("timed out" in e.lower() for e in errors):
            errors.append(f"manvi run timed out after {hard_timeout}s")

        # Authoritative out-of-sandbox grading — identical across drivers.
        passed, verify_output = self.task.verify(self.sandbox)

        errors = scrub_secrets(errors, injected_secrets)
        notices = scrub_secrets(parsed["notices"], injected_secrets)
        events = scrub_secrets(parsed["events"], injected_secrets)
        final_text = scrub_secrets(parsed["final_text"], injected_secrets)
        verify_output = scrub_secrets(verify_output, injected_secrets)

        return ManviResult(
            passed=bool(passed),
            finished=finished,
            stop_reason=stop_reason,
            steps=parsed["steps"],
            tool_calls=parsed["tool_calls"],
            wall_s=wall_s,
            model_latency_s=0.0,
            prompt_tokens=parsed["input_tokens"],
            output_tokens=parsed["output_tokens"],
            tool_errors=parsed["tool_errors"],
            errors=errors,
            peak_prompt_tokens=parsed["peak_prompt_tokens"],
            eval_duration_ns=0,
            prompt_eval_duration_ns=0,
            verify_output=verify_output,
            events=events,
            exit_code=rc,
            session_id=parsed["session_id"],
            cost_nano_usd=parsed["cost_nano_usd"],
            cache_read_tokens=parsed["cache_read_tokens"],
            unpriced_steps=parsed["unpriced_steps"],
            notices=notices,
            final_text=final_text,
        )
