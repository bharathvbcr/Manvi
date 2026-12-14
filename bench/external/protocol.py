"""External benchmark suite definitions and protocol provenance stamps.

Stdlib-only. Builds protocol blocks on top of `mh.runtime.protocol_block`
with `suite`, `dataset_revision`, `container_image_digest`, and `manvi_commit`
so external-suite cells never pool with internal `bench/tasks/` cells in
`mh.pool` or `bench/compare.py`.
"""
import hashlib
import json
import os
import subprocess
import sys

BENCH_DIR = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
if BENCH_DIR not in sys.path:
    sys.path.insert(0, BENCH_DIR)

from mh.pool import CONFIG_FLAGS  # noqa: E402
from mh.runtime import protocol_block, serving_env  # noqa: E402

SUITE_ALIASES = {
    "terminal-bench": "terminal-bench-2.0",
    "terminal-bench-2.0": "terminal-bench-2.0",
    "tb2": "terminal-bench-2.0",
    "swe-bench": "swe-bench-verified",
    "swe-bench-verified": "swe-bench-verified",
    "swebench-verified": "swe-bench-verified",
}

DEFAULT_DATASET_REVISIONS = {
    "terminal-bench-2.0": "terminal-bench-2.0",
    "swe-bench-verified": "princeton-nlp/SWE-bench_Verified",
}


def canonical_suite(name):
    """Resolve a CLI suite alias to its canonical suite identifier."""
    key = (name or "").strip().lower()
    if key not in SUITE_ALIASES:
        known = ", ".join(sorted(set(SUITE_ALIASES.values())))
        raise ValueError(f"unsupported external suite {name!r}; expected one of: {known}")
    return SUITE_ALIASES[key]


def validate_image_digest(digest, task_id=None):
    """Require a pinned sha256 container image digest (never a mutable tag)."""
    val = (digest or "").strip()
    if "@" in val:
        _, val = val.rsplit("@", 1)
    if not val.startswith("sha256:") or len(val) != len("sha256:") + 64:
        where = f" for task {task_id!r}" if task_id else ""
        raise ValueError(
            f"container image digest{where} must be pinned with sha256:<64 hex chars> "
            f"(got {digest!r}); mutable tags and truncated digests are refused"
        )
    hex_part = val[len("sha256:"):]
    if any(c not in "0123456789abcdefABCDEF" for c in hex_part):
        where = f" for task {task_id!r}" if task_id else ""
        raise ValueError(
            f"container image digest{where} has non-hex sha256 payload: {digest!r}"
        )
    return "sha256:" + hex_part.lower()


def manifest_digest(task_digests):
    """Return a single unanimous digest string for a cell's container images.

    When every task in the cell uses the same pinned image digest, returns
    that digest verbatim. When tasks use distinct pinned per-task images
    (standard for Terminal-Bench 2.0 and SWE-bench Verified), returns a
    deterministic `sha256:<hex>` digest over the sorted `(task_id, digest)`
    pairs so `protocol["container_image_digest"]` is unanimous across the
    cell while changing any task's digest still breaks pooling.
    """
    if not task_digests:
        raise ValueError("task_digests must not be empty")
    normalised = sorted(
        (str(task_id), validate_image_digest(dig, task_id=task_id))
        for task_id, dig in task_digests.items()
    )
    unique = {dig for _, dig in normalised}
    if len(unique) == 1:
        return next(iter(unique))
    payload = json.dumps(normalised, separators=(",", ":")).encode("utf-8")
    return "sha256:" + hashlib.sha256(payload).hexdigest()


def resolve_manvi_commit(repo_root=None):
    """Resolve the current git HEAD commit SHA for provenance stamping."""
    root = repo_root or os.path.dirname(BENCH_DIR)
    try:
        out = subprocess.run(
            ["git", "-C", root, "rev-parse", "HEAD"],
            capture_output=True,
            text=True,
            timeout=5,
            check=False,
        )
        if out.returncode == 0 and out.stdout.strip():
            return out.stdout.strip()
    except OSError:
        pass
    return "unknown"


def external_protocol_block(
    *,
    suite,
    dataset_revision,
    container_image_digest,
    manvi_commit,
    model,
    max_steps=500,
    max_wall=1800,
    num_ctx=32768,
    num_predict=4096,
    temperature=0.0,
    top_p=None,
    think=True,
    reasoning_effort=None,
    share_gpu=False,
    concurrency=1,
    env=None,
):
    """Construct a `bench/`-compatible protocol stamp for an external suite."""
    canon = canonical_suite(suite)
    if not dataset_revision:
        raise ValueError("dataset_revision must be non-empty")
    if not container_image_digest:
        raise ValueError("container_image_digest must be non-empty")
    if not manvi_commit:
        raise ValueError("manvi_commit must be non-empty")
    block = protocol_block(
        max_steps=max_steps,
        max_wall=max_wall,
        share_gpu=share_gpu,
        num_ctx=num_ctx,
        num_predict=num_predict,
        temperature=temperature,
        think=think,
        env=serving_env(model=model) if env is None else env,
        model=model,
        top_p=top_p,
        reasoning_effort=reasoning_effort,
        concurrency=concurrency,
        suite=canon,
        dataset_revision=str(dataset_revision),
        container_image_digest=str(container_image_digest),
        manvi_commit=str(manvi_commit),
    )
    block["shell_env"] = "container"
    return block


def external_config_dict(name="manvi-headless", max_steps=500, max_wall=1800):
    """Config object compatible with `mh.runtime.write_summary` and `mh.pool`.

    External runs execute the production `manvi` binary rather than the
    internal `mh` ablation loop, so the internal `mh` ablation flags are
    recorded as `None` (not applicable) rather than falsely claiming `True`.
    """
    cfg = {flag: None for flag in CONFIG_FLAGS}
    cfg.update(
        {
            "name": str(name),
            "harness": "manvi",
            "max_steps": int(max_steps),
            "wall_s": int(max_wall),
        }
    )
    return cfg
