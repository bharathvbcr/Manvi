#!/usr/bin/env python3
"""Pre-flight owner-approval and hard USD budget-gate wrapper for cloud API
studies in ``manvibench``.

Design invariants (fail-closed):
- Zero cloud API calls (``anthropic`` or ``gemini``) without a matching,
  explicitly signed owner-approval JSON file naming ``study``, ``tag``,
  ``provider``, ``model``, ``repeat``, ``cap_usd``, ``approved_by``, and
  ``approved_at``.
- One focused study per approval record: Study 1 (``verify-gate``) and Study 2
  (``devmap-lift``) cannot be combined into one budget.
- Hard per-run and cumulative USD spend caps enforced repeat-by-repeat via
  ``--repeat 1 --rep-offset <r>``. Remaining repeats halt cleanly (exit 3) if
  actual or projected spend exceeds the approved ceiling.
- OS containment stays enabled (``--allow-uncontained`` is forbidden).
- Study 1 fails closed if ``dcverify`` is missing or unhealthy.
- Study 2 fails closed if ``--manifest`` is missing or ``--devmap-bin`` does
  not match ``--devmap-sha256``.
- Emits only sanitized spend ledgers and comparison outputs (no API keys, no
  raw transcripts, no host absolute paths).
"""

from __future__ import annotations

import argparse
import datetime
import hashlib
import json
import math
import os
import re
import shutil
import statistics
import subprocess
import sys
from pathlib import Path
from typing import Any

HERE = Path(__file__).resolve().parent
REPO_ROOT = HERE.parent

ALLOWED_PROVIDERS = frozenset({"anthropic", "gemini"})
ALLOWED_STUDIES = frozenset({"verify-gate", "devmap-lift"})
SAFE_TAG_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")
SHA256_HEX_RE = re.compile(r"^[0-9a-fA-F]{64}$")

# Conservative fallback pricing (USD per 1M tokens) used ONLY when an episode
# row omits `cost_usd` (e.g. null). Intentionally conservative (upper-bound) so
# the budget gate never underestimates spend.
FALLBACK_PRICE_PER_1M: dict[str, tuple[float, float]] = {
    # provider -> (input_usd_per_1M, output_usd_per_1M)
    "anthropic": (15.0, 75.0),
    "gemini": (10.0, 30.0),
}

# Pre-flight conservative default per-episode USD estimate when an approval
# record does not supply `estimated_episode_usd`.
DEFAULT_ESTIMATED_EPISODE_USD: dict[str, float] = {
    "anthropic": 0.35,
    "gemini": 0.20,
}

EXIT_OK = 0
EXIT_STUDY_FAILED = 1
EXIT_PREFLIGHT_REFUSED = 2
EXIT_BUDGET_HALTED = 3


class PreflightError(ValueError):
    """Raised when pre-flight approval or safety checks fail closed."""


class BudgetHaltError(RuntimeError):
    """Raised when per-run or cumulative spend cap halts remaining repeats."""

    def __init__(self, reason: str, message: str):
        super().__init__(message)
        self.reason = reason


def slugify(value: str) -> str:
    """Match manvibench's Slugify for locating cell output directories."""
    out = []
    for ch in value.strip():
        if ch.isalnum() or ch in ("-", "_", "."):
            out.append(ch)
        else:
            out.append("-")
    s = "".join(out).strip("-")
    return s or "unknown"


def _is_finite_pos(val: Any) -> bool:
    return (
        isinstance(val, (int, float))
        and not isinstance(val, bool)
        and math.isfinite(val)
        and float(val) > 0.0
    )


def _validate_iso_timestamp(val: Any, field_name: str) -> str:
    if not isinstance(val, str) or not val.strip():
        raise PreflightError(f"approval field {field_name!r} must be a non-empty ISO-8601 timestamp")
    raw = val.strip()
    norm = raw[:-1] + "+00:00" if raw.endswith("Z") else raw
    try:
        dt = datetime.datetime.fromisoformat(norm)
    except ValueError as exc:
        raise PreflightError(
            f"approval field {field_name!r} is not a valid ISO-8601 timestamp: {raw!r}"
        ) from exc
    if dt.tzinfo is None:
        raise PreflightError(
            f"approval field {field_name!r} must include a timezone (e.g. trailing 'Z')"
        )
    return raw


def load_approval(path: Path) -> dict[str, Any]:
    """Load and structurally validate an owner budget approval JSON record."""
    if not path.is_file():
        raise PreflightError(f"owner approval file not found: {path.name}")
    try:
        data = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        raise PreflightError(f"failed to parse owner approval JSON: {exc}") from exc
    if not isinstance(data, dict):
        raise PreflightError("owner approval file must be a JSON object")
    return validate_approval(data)


def validate_approval(data: dict[str, Any]) -> dict[str, Any]:
    """Fail-closed validation of an owner budget approval record."""
    if data.get("schema_version") != 1:
        raise PreflightError(
            f"approval schema_version must be 1, got {data.get('schema_version')!r}"
        )

    # Reject any attempt to combine multiple studies into a single approval.
    if "studies" in data:
        raise PreflightError(
            "combined multi-study approvals are forbidden; approve one study per record"
        )
    study = data.get("study")
    if not isinstance(study, str) or study not in ALLOWED_STUDIES:
        raise PreflightError(
            f"approval 'study' must be one of {sorted(ALLOWED_STUDIES)}, got {study!r}"
        )

    tag = data.get("tag")
    if not isinstance(tag, str) or not SAFE_TAG_RE.match(tag):
        raise PreflightError(
            f"approval 'tag' must match {SAFE_TAG_RE.pattern}, got {tag!r}"
        )

    provider = data.get("provider")
    if not isinstance(provider, str) or provider not in ALLOWED_PROVIDERS:
        raise PreflightError(
            f"approval 'provider' must be one of {sorted(ALLOWED_PROVIDERS)}, got {provider!r}"
        )

    model = data.get("model")
    if not isinstance(model, str) or not model.strip():
        raise PreflightError("approval 'model' must be a non-empty string")

    repeat = data.get("repeat")
    if not isinstance(repeat, int) or isinstance(repeat, bool) or repeat < 1:
        raise PreflightError(f"approval 'repeat' must be an integer >= 1, got {repeat!r}")
    if study == "verify-gate" and repeat < 3:
        raise PreflightError(
            f"Study 1 ('verify-gate') requires repeat >= 3 (protocol recommends 5), got {repeat}"
        )

    cap_usd = data.get("cap_usd")
    if not _is_finite_pos(cap_usd):
        raise PreflightError(f"approval 'cap_usd' must be a finite number > 0, got {cap_usd!r}")
    cap_usd = float(cap_usd)

    per_run_cap_raw = data.get("per_run_cap_usd", cap_usd)
    if not _is_finite_pos(per_run_cap_raw):
        raise PreflightError(
            f"approval 'per_run_cap_usd' must be a finite number > 0, got {per_run_cap_raw!r}"
        )
    per_run_cap_usd = float(per_run_cap_raw)
    if per_run_cap_usd > cap_usd + 1e-12:
        raise PreflightError(
            f"approval 'per_run_cap_usd' ({per_run_cap_usd:.4f}) cannot exceed 'cap_usd' ({cap_usd:.4f})"
        )

    approved_by = data.get("approved_by")
    if not isinstance(approved_by, str) or not approved_by.strip():
        raise PreflightError("approval 'approved_by' must be a non-empty owner identifier")
    if approved_by.strip().upper() in {"TODO", "PENDING", "UNSIGNED", "OWNER"}:
        raise PreflightError(
            f"approval 'approved_by' is a placeholder ({approved_by!r}); owner signature required"
        )

    approved_at = _validate_iso_timestamp(data.get("approved_at"), "approved_at")

    expires_at = data.get("expires_at")
    if expires_at is not None:
        exp_raw = _validate_iso_timestamp(expires_at, "expires_at")
        exp_norm = exp_raw[:-1] + "+00:00" if exp_raw.endswith("Z") else exp_raw
        exp_dt = datetime.datetime.fromisoformat(exp_norm)
        now_utc = datetime.datetime.now(datetime.timezone.utc)
        if exp_dt < now_utc:
            raise PreflightError(f"owner approval expired at {exp_raw}")

    est_ep_raw = data.get("estimated_episode_usd")
    if est_ep_raw is not None:
        if not _is_finite_pos(est_ep_raw):
            raise PreflightError(
                f"approval 'estimated_episode_usd' must be finite > 0, got {est_ep_raw!r}"
            )
        est_ep_usd = float(est_ep_raw)
    else:
        est_ep_usd = DEFAULT_ESTIMATED_EPISODE_USD[provider]

    max_steps = data.get("max_steps", 30)
    if not isinstance(max_steps, int) or isinstance(max_steps, bool) or max_steps < 1:
        raise PreflightError(f"approval 'max_steps' must be an integer >= 1, got {max_steps!r}")

    allow_network_clone = data.get("allow_network_clone", False)
    if not isinstance(allow_network_clone, bool):
        raise PreflightError(
            f"approval 'allow_network_clone' must be a boolean, got {allow_network_clone!r}"
        )

    normalized = {
        "schema_version": 1,
        "study": study,
        "tag": tag,
        "provider": provider,
        "model": model.strip(),
        "repeat": repeat,
        "cap_usd": cap_usd,
        "per_run_cap_usd": per_run_cap_usd,
        "estimated_episode_usd": est_ep_usd,
        "max_steps": max_steps,
        "allow_network_clone": allow_network_clone,
        "approved_by": approved_by.strip(),
        "approved_at": approved_at,
    }
    if "manifest" in data and data["manifest"] is not None:
        if not isinstance(data["manifest"], str) or not data["manifest"].strip():
            raise PreflightError("approval 'manifest' must be a non-empty path string")
        normalized["manifest"] = data["manifest"].strip()
    if study == "devmap-lift" and "manifest" not in normalized:
        raise PreflightError(
            "Study 2 ('devmap-lift') approval must name a pinned third-party 'manifest'"
        )
    if study == "verify-gate" and "manifest" in normalized:
        raise PreflightError(
            "Study 1 ('verify-gate') approval must not set 'manifest' (reserved for Study 2)"
        )
    return normalized


def verify_cli_matches_approval(approval: dict[str, Any], args: argparse.Namespace) -> None:
    """Ensure every requested CLI parameter exactly matches the owner approval."""
    checks = [
        ("study", args.study),
        ("tag", args.tag),
        ("provider", args.provider),
        ("model", args.model),
        ("repeat", args.repeat),
    ]
    for field, cli_val in checks:
        if cli_val is not None and cli_val != approval[field]:
            raise PreflightError(
                f"CLI --{field.replace('_', '-')} ({cli_val!r}) does not match "
                f"owner approval ({approval[field]!r})"
            )
    if args.cap_usd is not None:
        if not _is_finite_pos(args.cap_usd):
            raise PreflightError(f"--cap-usd must be > 0, got {args.cap_usd!r}")
        if abs(float(args.cap_usd) - approval["cap_usd"]) > 1e-9:
            raise PreflightError(
                f"CLI --cap-usd ({args.cap_usd}) does not match owner approval ({approval['cap_usd']})"
            )
    if args.per_run_cap_usd is not None:
        if not _is_finite_pos(args.per_run_cap_usd):
            raise PreflightError(f"--per-run-cap-usd must be > 0, got {args.per_run_cap_usd!r}")
        if float(args.per_run_cap_usd) > approval["per_run_cap_usd"] + 1e-9:
            raise PreflightError(
                f"CLI --per-run-cap-usd ({args.per_run_cap_usd}) exceeds owner approval "
                f"({approval['per_run_cap_usd']})"
            )


def probe_dcverify(dcverify_bin: str) -> str:
    """Fail closed if dcverify is missing, non-executable, or unhealthy."""
    candidate = (dcverify_bin or os.environ.get("MANVI_VERIFY_BINARY", "")).strip()
    if not candidate:
        raise PreflightError(
            "Study 1 requires a healthy dcverify binary via --dcverify-bin or MANVI_VERIFY_BINARY"
        )
    resolved = shutil.which(candidate) if os.sep not in candidate else candidate
    if not resolved or not os.path.isfile(resolved) or not os.access(resolved, os.X_OK):
        raise PreflightError(f"dcverify binary is missing or not executable: {os.path.basename(candidate)}")
    try:
        proc = subprocess.run(
            [resolved, "--version"],
            capture_output=True,
            text=True,
            timeout=15,
            check=False,
        )
    except (OSError, subprocess.SubprocessError) as exc:
        raise PreflightError(f"dcverify health probe failed: {exc}") from exc
    if proc.returncode != 0:
        raise PreflightError(
            f"dcverify health probe exited {proc.returncode}: {(proc.stderr or proc.stdout).strip()[:200]}"
        )
    return resolved


def verify_devmap_binary(devmap_bin: str, expected_sha256: str) -> str:
    """Fail closed if devmap binary is missing or its SHA-256 does not match."""
    if not devmap_bin or not os.path.isfile(devmap_bin) or not os.access(devmap_bin, os.X_OK):
        raise PreflightError("Study 2 requires an executable --devmap-bin")
    if not expected_sha256 or not SHA256_HEX_RE.match(expected_sha256.strip()):
        raise PreflightError("Study 2 requires a 64-char hex --devmap-sha256")
    h = hashlib.sha256()
    with open(devmap_bin, "rb") as fh:
        for chunk in iter(lambda: fh.read(65536), b""):
            h.update(chunk)
    actual = h.hexdigest().lower()
    if actual != expected_sha256.strip().lower():
        raise PreflightError(
            f"devmap SHA-256 mismatch: expected {expected_sha256.strip().lower()}, got {actual}"
        )
    return devmap_bin


def count_study_tasks(study: str, tasks_dir: Path, manifest_path: Path | None) -> int:
    """Return the number of tasks in the study corpus."""
    if study == "verify-gate":
        if not tasks_dir.is_dir():
            raise PreflightError(f"tasks directory not found: {tasks_dir.name}")
        n = sum(1 for p in tasks_dir.iterdir() if p.is_dir() and (p / "task.json").is_file())
        if n == 0:
            raise PreflightError(f"no tasks found in {tasks_dir.name}")
        return n
    if manifest_path is None or not manifest_path.is_file():
        raise PreflightError("Study 2 requires an existing --manifest file")
    try:
        data = json.loads(manifest_path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        raise PreflightError(f"failed to read manifest JSON: {exc}") from exc
    tasks = data.get("tasks") if isinstance(data, dict) else None
    if not isinstance(tasks, list) or not tasks:
        raise PreflightError("manifest JSON must contain a non-empty 'tasks' list")
    return len(tasks)


def manifest_repo_clone_tasks(manifest_path: Path) -> list[str]:
    """Return names of manifest tasks that declare a non-empty repo.url."""
    if not manifest_path.is_file():
        raise PreflightError("Study 2 requires an existing --manifest file")
    try:
        data = json.loads(manifest_path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        raise PreflightError(f"failed to read manifest JSON: {exc}") from exc
    tasks = data.get("tasks") if isinstance(data, dict) else None
    if not isinstance(tasks, list) or not tasks:
        raise PreflightError("manifest JSON must contain a non-empty 'tasks' list")
    clone_tasks: list[str] = []
    for idx, task in enumerate(tasks):
        if not isinstance(task, dict):
            continue
        repo = task.get("repo")
        if isinstance(repo, dict):
            url = repo.get("url")
            if isinstance(url, str) and url.strip():
                clone_tasks.append(str(task.get("name") or f"task[{idx}]"))
    return clone_tasks


def episode_cost_usd(row: dict[str, Any], provider: str) -> tuple[float, str]:
    """Extract episode spend in USD.

    Uses ``cost_usd`` when present and finite; otherwise falls back to
    conservative token pricing from ``prompt_tokens`` and ``output_tokens``.
    Fails closed if neither is available.
    """
    raw_cost = row.get("cost_usd")
    if isinstance(raw_cost, (int, float)) and not isinstance(raw_cost, bool) and math.isfinite(raw_cost):
        if float(raw_cost) < 0.0:
            raise PreflightError(f"negative episode cost_usd: {raw_cost}")
        return float(raw_cost), "reported"

    pt = row.get("prompt_tokens")
    ot = row.get("output_tokens")
    if (
        isinstance(pt, (int, float))
        and not isinstance(pt, bool)
        and isinstance(ot, (int, float))
        and not isinstance(ot, bool)
        and math.isfinite(pt)
        and math.isfinite(ot)
    ):
        in_rate, out_rate = FALLBACK_PRICE_PER_1M[provider]
        est = (max(0.0, float(pt)) * in_rate + max(0.0, float(ot)) * out_rate) / 1_000_000.0
        return est, "token_fallback"

    raise PreflightError(
        f"episode {row.get('task')}.rep{row.get('rep')} missing both cost_usd and token counts; "
        "cannot verify cloud budget safely"
    )


def find_cell_dir(results_dir: Path, model: str, config_name: str, tag: str) -> Path | None:
    """Locate the cell directory written by manvibench for (model, config, tag)."""
    expected = results_dir / f"{slugify(model)}__{slugify(config_name)}__{slugify(tag)}"
    if expected.is_dir():
        return expected
    suffix = f"__{slugify(config_name)}__{slugify(tag)}"
    if results_dir.is_dir():
        for entry in sorted(results_dir.iterdir()):
            if entry.is_dir() and entry.name.endswith(suffix):
                return entry
    return None


def measure_repeat_spend(
    results_dir: Path,
    model: str,
    config_name: str,
    tag: str,
    rep: int,
    provider: str,
) -> tuple[float, int, list[str]]:
    """Sum USD spend across all episode JSONs for repeat ``rep`` in a cell."""
    cell_dir = find_cell_dir(results_dir, model, config_name, tag)
    if cell_dir is None:
        raise PreflightError(
            f"expected cell directory for config={config_name!r} tag={tag!r} was not created"
        )
    ep_files = sorted(cell_dir.glob(f"*.rep{rep}.json"))
    if not ep_files:
        raise PreflightError(
            f"no episode files found for config={config_name!r} rep={rep}"
        )
    total = 0.0
    sources: list[str] = []
    for ep_path in ep_files:
        row = json.loads(ep_path.read_text(encoding="utf-8"))
        c, src = episode_cost_usd(row, provider)
        total += c
        sources.append(src)
    return total, len(ep_files), sorted(set(sources))


def audit_silent_gate_degradations(cell_dir: Path) -> dict[str, Any]:
    """Inspect gated-cell episodes for silent dcverify gate degradations.

    Per docs/research/verification-gate-lift.md:
    - ``sensor_verdict == "degraded"`` is a silent degradation.
    - ``mutated == True`` with empty ``sensor_verdict`` is a silent degradation.
    """
    summary_path = cell_dir / "summary.json"
    rows: list[dict[str, Any]] = []
    if summary_path.is_file():
        data = json.loads(summary_path.read_text(encoding="utf-8"))
        rows = list(data.get("rows") or [])
    else:
        for p in sorted(cell_dir.glob("*.rep*.json")):
            rows.append(json.loads(p.read_text(encoding="utf-8")))

    degraded_episodes: list[str] = []
    total_bounces = 0
    for r in rows:
        loop = (r.get("manvi") or {}).get("loop") or {}
        verdict = str(loop.get("sensor_verdict") or "")
        mutated = bool(loop.get("mutated"))
        total_bounces += int(loop.get("bounces") or 0)
        if verdict == "degraded" or (mutated and verdict == ""):
            degraded_episodes.append(f"{r.get('task', '?')}.rep{r.get('rep', '?')}")

    return {
        "n_episodes": len(rows),
        "silent_degradations": len(degraded_episodes),
        "degraded_episodes": degraded_episodes,
        "total_bounces": total_bounces,
    }


def evaluate_verify_gate_verdict(
    compare_report: dict[str, Any],
    compare_exit_code: int,
    gate_audit: dict[str, Any],
    model: str,
    overhead_median_ms: float | None = None,
) -> dict[str, Any]:
    """Compute preregistered ``adopt`` / ``iterate`` / ``drop`` verdict for Study 1.

    Refutation criteria (docs/research/verification-gate-lift.md):
    - paired pass-rate delta (gated - control) <= 0.0 pp, OR
    - 95% bootstrap CI includes 0, OR
    - compare.py --fail-on-noise-floor exited non-zero, OR
    - any silent gate degradation (> 0).

    Adoption criteria:
    - Not refuted, AND
    - paired pass-rate delta >= +10.0 pp (+0.10), AND
    - median verification overhead < 500 ms (when measured).
    """
    reasons: list[str] = []
    deltas = compare_report.get("deltas") or {}
    # compare.py reports Δ = reference_config - comparator.
    # With --reference-config control, comparator is 'gated', so:
    #   gated - control = -(control - gated).
    delta_entry = None
    for k, v in deltas.items():
        if k.endswith("|gated") and (not model or k.startswith(f"{model}|") or slugify(model) in k):
            delta_entry = v
            break
    if delta_entry is None and len(deltas) == 1:
        delta_entry = next(iter(deltas.values()))

    if delta_entry is None:
        return {
            "verdict": "drop",
            "reasons": ["missing_paired_delta"],
            "pass_rate_delta_pp": None,
            "ci95_pp": None,
            "silent_degradations": gate_audit.get("silent_degradations", 0),
        }

    # Flip sign from (control - gated) to (gated - control)
    mean_delta = -float(delta_entry["mean"])
    lo_delta = -float(delta_entry["hi"])
    hi_delta = -float(delta_entry["lo"])

    silent_deg = int(gate_audit.get("silent_degradations") or 0)
    refuted = False

    if silent_deg > 0:
        refuted = True
        reasons.append(f"silent_gate_degradations={silent_deg}")
    if compare_exit_code != 0:
        refuted = True
        reasons.append(f"noise_floor_gate_failed(exit={compare_exit_code})")
    if not math.isfinite(mean_delta) or mean_delta <= 0.0:
        refuted = True
        reasons.append(f"non_positive_pass_rate_delta({mean_delta * 100.0:+.2f}pp)")
    if not (math.isfinite(lo_delta) and math.isfinite(hi_delta)) or (lo_delta <= 0.0 <= hi_delta):
        refuted = True
        reasons.append(f"ci95_includes_zero([{lo_delta * 100.0:+.2f}, {hi_delta * 100.0:+.2f}]pp)")

    if refuted:
        verdict = "drop"
    elif mean_delta >= 0.10 and (overhead_median_ms is None or overhead_median_ms < 500.0):
        verdict = "adopt"
        reasons.append("meets_lift_integrity_and_overhead_thresholds")
    else:
        verdict = "iterate"
        if mean_delta < 0.10:
            reasons.append(f"positive_lift_below_10pp_target({mean_delta * 100.0:+.2f}pp)")
        if overhead_median_ms is not None and overhead_median_ms >= 500.0:
            reasons.append(f"verification_overhead_above_500ms({overhead_median_ms:.1f}ms)")

    return {
        "verdict": verdict,
        "reasons": reasons,
        "pass_rate_delta_pp": round(mean_delta * 100.0, 2),
        "ci95_pp": [round(lo_delta * 100.0, 2), round(hi_delta * 100.0, 2)],
        "silent_degradations": silent_deg,
        "overhead_median_ms": overhead_median_ms,
    }


def _manvibench_base_cmd(manvibench_bin: str | None) -> list[str]:
    if manvibench_bin:
        return [manvibench_bin]
    return ["go", "-C", str(REPO_ROOT / "manvi"), "run", "./cmd/manvibench"]


def build_cell_cmd(
    *,
    manvibench_bin: str | None,
    approval: dict[str, Any],
    cell_config: str,
    rep: int,
    results_dir: Path,
    tasks_dir: Path,
    dcverify_bin: str | None,
    devmap_bin: str | None,
    devmap_sha256: str | None,
    manifest_path: Path | None,
) -> list[str]:
    """Build the exact manvibench invocation for one (cell, repeat) step."""
    cmd = _manvibench_base_cmd(manvibench_bin)
    cmd.extend([
        "--bench-root", str(HERE),
        "--results-dir", str(results_dir),
        "--provider", approval["provider"],
        "--model", approval["model"],
        "--config", cell_config,
        "--tag", approval["tag"],
        "--repeat", "1",
        "--rep-offset", str(rep),
        "--max-steps", str(approval["max_steps"]),
    ])
    if approval["study"] == "verify-gate":
        cmd.extend(["--tasks-dir", str(tasks_dir)])
        if cell_config == "gated":
            assert dcverify_bin is not None
            cmd.extend([
                "--end-of-turn-check",
                "--dcverify-gate",
                "--dcverify-bin", dcverify_bin,
                "--post-turn-max-bounces", "2",
            ])
    else:
        assert manifest_path is not None
        cmd.extend(["--manifest", str(manifest_path)])
        if approval.get("allow_network_clone") is True:
            cmd.append("--allow-network-clone")
        if cell_config == "devmap-off":
            cmd.extend(["--devmap-mode", "off"])
        else:
            assert devmap_bin is not None and devmap_sha256 is not None
            cmd.extend([
                "--devmap-mode", "on",
                "--devmap-bin", devmap_bin,
                "--devmap-sha256", devmap_sha256,
            ])
    return cmd


def write_sanitized_ledger(path: Path, ledger: dict[str, Any]) -> None:
    """Write a sanitized spend ledger JSON (no secrets, no host paths)."""
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(ledger, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def emit_template_approval(
    out_path: Path,
    study: str,
    tag: str,
    provider: str,
    model: str,
    repeat: int,
    cap_usd: float,
    manifest: str | None = None,
) -> None:
    """Write an unsigned template approval JSON for owner review & signature."""
    if study not in ALLOWED_STUDIES:
        raise PreflightError(f"unsupported study: {study!r}")
    if provider not in ALLOWED_PROVIDERS:
        raise PreflightError(f"unsupported provider: {provider!r}")
    est_ep = DEFAULT_ESTIMATED_EPISODE_USD[provider]
    n_tasks = 5 if study == "verify-gate" else 0
    template: dict[str, Any] = {
        "schema_version": 1,
        "study": study,
        "tag": tag,
        "provider": provider,
        "model": model,
        "repeat": repeat,
        "max_steps": 30,
        "cap_usd": cap_usd,
        "per_run_cap_usd": round(min(cap_usd, max(1.0, cap_usd / max(1, repeat))), 2),
        "estimated_episode_usd": est_ep,
        "estimated_total_episodes": n_tasks * repeat * 2 if n_tasks else None,
        "approved_by": "UNSIGNED",
        "approved_at": "1970-01-01T00:00:00Z",
        "notes": "Replace approved_by with owner handle and approved_at with current UTC ISO-8601 timestamp to authorize execution.",
    }
    if study == "devmap-lift":
        template["manifest"] = manifest or "bench/manifests/<pinned-third-party-manifest>.json"
        template["allow_network_clone"] = False
    out_path.parent.mkdir(parents=True, exist_ok=True)
    out_path.write_text(json.dumps(template, indent=2) + "\n", encoding="utf-8")


def run_study(args: argparse.Namespace) -> int:
    # Explicitly forbid --allow-uncontained via env or extra args.
    if os.environ.get("MH_UNCONTAINED_SHELL") == "1" and not args._allow_test_env:
        raise PreflightError("OS containment must stay enabled (MH_UNCONTAINED_SHELL=1 is forbidden)")

    if not args.approval:
        raise PreflightError("missing required --approval <path> owner budget approval JSON")

    approval = load_approval(Path(args.approval))
    verify_cli_matches_approval(approval, args)

    study = approval["study"]
    provider = approval["provider"]
    model = approval["model"]
    tag = approval["tag"]
    repeat = approval["repeat"]
    cap_usd = approval["cap_usd"]
    per_run_cap_usd = (
        float(args.per_run_cap_usd)
        if args.per_run_cap_usd is not None
        else approval["per_run_cap_usd"]
    )

    tasks_dir = Path(args.tasks_dir) if args.tasks_dir else (HERE / "tasks_verify_gate")
    manifest_path: Path | None = None
    dcverify_bin: str | None = None
    devmap_bin: str | None = None
    devmap_sha256: str | None = None

    if study == "verify-gate":
        dcverify_bin = probe_dcverify(args.dcverify_bin or "")
        cell_configs = ("control", "gated")
        reference_config = "control"
    else:
        raw_manifest = args.manifest or approval.get("manifest")
        if not raw_manifest:
            raise PreflightError("Study 2 requires --manifest (or approval 'manifest')")
        manifest_path = Path(raw_manifest)
        if not manifest_path.is_absolute():
            manifest_path = (REPO_ROOT / manifest_path).resolve()
        clone_tasks = manifest_repo_clone_tasks(manifest_path)
        if clone_tasks and approval.get("allow_network_clone") is not True:
            raise PreflightError(
                f"manifest {manifest_path.name} has {len(clone_tasks)} task(s) declaring repo.url "
                f"(e.g. {clone_tasks[0]}); set \"allow_network_clone\": true in the signed owner "
                "approval to authorize network clones"
            )
        devmap_sha256 = (args.devmap_sha256 or "").strip()
        devmap_bin = verify_devmap_binary(args.devmap_bin or "", devmap_sha256)
        cell_configs = ("devmap-off", "devmap-on")
        reference_config = "devmap-off"

    n_tasks = count_study_tasks(study, tasks_dir, manifest_path)
    results_dir = Path(args.results_dir) if args.results_dir else (HERE / "results")
    compare_out = (
        Path(args.compare_out)
        if args.compare_out
        else (results_dir / f"{slugify(tag)}__compare.json")
    )
    ledger_path = results_dir / f"{slugify(tag)}__budget_ledger.json"

    initial_run_est = approval["estimated_episode_usd"] * n_tasks
    initial_total_est = initial_run_est * len(cell_configs) * repeat

    ledger: dict[str, Any] = {
        "schema_version": 1,
        "study": study,
        "tag": tag,
        "provider": provider,
        "model": model,
        "repeat_target": repeat,
        "n_tasks": n_tasks,
        "cap_usd": cap_usd,
        "per_run_cap_usd": per_run_cap_usd,
        "estimated_initial_total_usd": round(initial_total_est, 6),
        "approved_by": approval["approved_by"],
        "approved_at": approval["approved_at"],
        "cumulative_spend_usd": 0.0,
        "completed_repeats": 0,
        "runs": [],
        "status": "preflight_ok",
        "halted_reason": None,
        "compare_exit_code": None,
        "verdict": None,
    }

    if args.dry_run:
        ledger["status"] = "dry_run_ok"
        write_sanitized_ledger(ledger_path, ledger)
        print(
            f"[cloud_study] dry-run ok: study={study} tag={tag} provider={provider} "
            f"model={model} repeat={repeat} n_tasks={n_tasks} "
            f"est_total_usd={initial_total_est:.2f} cap_usd={cap_usd:.2f}"
        )
        return EXIT_OK

    cumulative_usd = 0.0
    observed_run_costs: list[float] = []

    try:
        for rep in range(repeat):
            for cell_cfg in cell_configs:
                if observed_run_costs:
                    projected_next = max(statistics.mean(observed_run_costs), observed_run_costs[-1])
                else:
                    projected_next = initial_run_est

                if projected_next > per_run_cap_usd + 1e-9:
                    raise BudgetHaltError(
                        "projected_per_run_cap_exceeded",
                        f"projected next run spend (${projected_next:.4f}) exceeds "
                        f"per_run_cap_usd (${per_run_cap_usd:.4f}) before {cell_cfg} rep {rep}",
                    )
                if cumulative_usd + projected_next > cap_usd + 1e-9:
                    raise BudgetHaltError(
                        "projected_cumulative_cap_exceeded",
                        f"projected cumulative spend (${cumulative_usd + projected_next:.4f}) "
                        f"exceeds cap_usd (${cap_usd:.4f}) before {cell_cfg} rep {rep}",
                    )

                cmd = build_cell_cmd(
                    manvibench_bin=args.manvibench_bin,
                    approval=approval,
                    cell_config=cell_cfg,
                    rep=rep,
                    results_dir=results_dir,
                    tasks_dir=tasks_dir,
                    dcverify_bin=dcverify_bin,
                    devmap_bin=devmap_bin,
                    devmap_sha256=devmap_sha256,
                    manifest_path=manifest_path,
                )
                proc = subprocess.run(cmd, check=False)
                if proc.returncode != 0:
                    ledger["status"] = "manvibench_failed"
                    ledger["halted_reason"] = f"manvibench_exit_{proc.returncode}"
                    write_sanitized_ledger(ledger_path, ledger)
                    print(
                        f"[cloud_study] manvibench failed on {cell_cfg} rep {rep} (exit {proc.returncode})",
                        file=sys.stderr,
                    )
                    return EXIT_STUDY_FAILED

                run_spend, n_eps, cost_sources = measure_repeat_spend(
                    results_dir, model, cell_cfg, tag, rep, provider
                )
                cumulative_usd += run_spend
                observed_run_costs.append(run_spend)
                ledger["runs"].append({
                    "rep": rep,
                    "config": cell_cfg,
                    "n_episodes": n_eps,
                    "spend_usd": round(run_spend, 6),
                    "cumulative_spend_usd": round(cumulative_usd, 6),
                    "cost_sources": cost_sources,
                })
                ledger["cumulative_spend_usd"] = round(cumulative_usd, 6)
                write_sanitized_ledger(ledger_path, ledger)

                if run_spend > per_run_cap_usd + 1e-9:
                    raise BudgetHaltError(
                        "per_run_cap_exceeded",
                        f"actual run spend (${run_spend:.4f}) exceeded "
                        f"per_run_cap_usd (${per_run_cap_usd:.4f}) on {cell_cfg} rep {rep}",
                    )
                if cumulative_usd >= cap_usd - 1e-9 and (
                    rep < repeat - 1 or cell_cfg != cell_configs[-1]
                ):
                    raise BudgetHaltError(
                        "cumulative_cap_exceeded",
                        f"cumulative spend (${cumulative_usd:.4f}) reached "
                        f"cap_usd (${cap_usd:.4f}) after {cell_cfg} rep {rep}",
                    )
            ledger["completed_repeats"] = rep + 1
            write_sanitized_ledger(ledger_path, ledger)
    except BudgetHaltError as exc:
        ledger["status"] = "budget_halted"
        ledger["halted_reason"] = exc.reason
        write_sanitized_ledger(ledger_path, ledger)
        print(f"[cloud_study] BUDGET HALT ({exc.reason}): {exc}", file=sys.stderr)
        return EXIT_BUDGET_HALTED

    # Run bench/compare.py --tag <tag> --reference-config <ref> --fail-on-noise-floor --json-out <path>
    compare_env = os.environ.copy()
    compare_env["MH_RESULTS"] = str(results_dir)
    compare_cmd = [
        sys.executable,
        str(HERE / "compare.py"),
        "--tag", tag,
        "--reference-config", reference_config,
        "--no-coverage-audit",
        "--fail-on-noise-floor",
        "--json-out", str(compare_out),
    ]
    cmp_proc = subprocess.run(compare_cmd, env=compare_env, check=False)
    ledger["compare_exit_code"] = cmp_proc.returncode

    if compare_out.is_file():
        compare_report = json.loads(compare_out.read_text(encoding="utf-8"))
        if study == "verify-gate":
            gated_dir = find_cell_dir(results_dir, model, "gated", tag)
            gate_audit = (
                audit_silent_gate_degradations(gated_dir)
                if gated_dir is not None
                else {"n_episodes": 0, "silent_degradations": 1, "degraded_episodes": ["missing_gated_cell"], "total_bounces": 0}
            )
            ledger["gate_audit"] = gate_audit
            ledger["verdict"] = evaluate_verify_gate_verdict(
                compare_report, cmp_proc.returncode, gate_audit, model
            )

    ledger["status"] = "completed" if cmp_proc.returncode == 0 else "compare_failed"
    write_sanitized_ledger(ledger_path, ledger)
    return EXIT_OK if cmp_proc.returncode == 0 else EXIT_STUDY_FAILED


def build_parser() -> argparse.ArgumentParser:
    ap = argparse.ArgumentParser(
        description="Pre-flight owner-approval and hard USD budget-gate wrapper for manvibench cloud studies."
    )
    ap.add_argument("--approval", default="", help="Path to signed owner budget approval JSON")
    ap.add_argument("--study", choices=sorted(ALLOWED_STUDIES), default=None, help="Study ID (must match approval)")
    ap.add_argument("--tag", default=None, help="Benchmark tag (must match approval)")
    ap.add_argument("--provider", choices=sorted(ALLOWED_PROVIDERS), default=None, help="Cloud provider (must match approval)")
    ap.add_argument("--model", default=None, help="Model ID (must match approval)")
    ap.add_argument("--repeat", type=int, default=None, help="Repeats per task (must match approval)")
    ap.add_argument("--cap-usd", type=float, default=None, help="Cumulative USD cap (must match approval)")
    ap.add_argument("--per-run-cap-usd", type=float, default=None, help="Optional stricter per-run USD cap (<= approval)")
    ap.add_argument("--tasks-dir", default="", help="Tasks directory for Study 1 (default: bench/tasks_verify_gate)")
    ap.add_argument("--dcverify-bin", default="", help="Path to dcverify binary for Study 1 (falls back to MANVI_VERIFY_BINARY)")
    ap.add_argument("--manifest", default="", help="Pinned third-party manifest JSON for Study 2")
    ap.add_argument("--devmap-bin", default="", help="Path to pinned devmap binary for Study 2")
    ap.add_argument("--devmap-sha256", default="", help="Expected SHA-256 hex digest of devmap binary for Study 2")
    ap.add_argument("--results-dir", default="", help="Output results directory (default: bench/results)")
    ap.add_argument("--compare-out", default="", help="Output path for bench/compare.py JSON report")
    ap.add_argument("--manvibench-bin", default="", help="Optional prebuilt manvibench binary path")
    ap.add_argument("--dry-run", action="store_true", help="Validate approval, health probes, and budget estimate without running manvibench")
    ap.add_argument("--emit-template-approval", default="", help="Write an unsigned template approval JSON to PATH and exit")
    ap.add_argument("--_allow-test-env", action="store_true", help=argparse.SUPPRESS)
    return ap


def main(argv: list[str] | None = None) -> int:
    raw_argv = list(sys.argv[1:] if argv is None else argv)
    # Fail closed immediately if anyone attempts to disable OS containment.
    for tok in raw_argv:
        if tok == "--allow-uncontained" or tok.startswith("--allow-uncontained="):
            print("cloud_study: --allow-uncontained is forbidden; OS containment must stay enabled", file=sys.stderr)
            return EXIT_PREFLIGHT_REFUSED

    ap = build_parser()
    args = ap.parse_args(raw_argv)

    try:
        if args.emit_template_approval:
            emit_template_approval(
                Path(args.emit_template_approval),
                study=args.study or "verify-gate",
                tag=args.tag or "verify-gate-live-v1",
                provider=args.provider or "anthropic",
                model=args.model or "claude-sonnet-4-5",
                repeat=args.repeat or 5,
                cap_usd=args.cap_usd or 25.0,
                manifest=args.manifest or None,
            )
            print(f"[cloud_study] wrote unsigned template approval to {args.emit_template_approval}")
            return EXIT_OK
        return run_study(args)
    except PreflightError as exc:
        print(f"cloud_study: pre-flight refused: {exc}", file=sys.stderr)
        return EXIT_PREFLIGHT_REFUSED


if __name__ == "__main__":
    raise SystemExit(main())
