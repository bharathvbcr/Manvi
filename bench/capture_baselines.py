#!/usr/bin/env python3
"""Orchestrator for self-hosted GPU and owner-approved hosted baseline capture.

Separates fast CPU wire smoke checks from quality gating by:
  1. Checking baseline readiness across all six local GPU runtimes (ollama,
     vllm, lm-studio) and hosted providers (anthropic, gemini, xai) via
     `--status`.
  2. Running pre-flight endpoint health, version attestation, and single-model
     GPU residency checks before invoking `scripts/bench-gpu-run.sh --capture-baseline`
     sequentially across local GPU runtimes.
  3. Enforcing explicit owner approval (`APPROVE-PAID-BENCH`), secret checks,
     and per-run episode caps for hosted provider baseline capture.
  4. Validating every candidate baseline for non-zero pass-rate headroom
     (`mean > max_drop`), non-degenerate 95% CIs, non-skipped coverage audit,
     zero unserved/starved episodes, and multi-peer interleaving.
"""
import argparse
import copy
import json
import math
import os
import shutil
import subprocess
import sys
import tempfile
import urllib.error
import urllib.parse
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
REPO_ROOT = os.path.dirname(HERE)
DEFAULT_GPU_MANIFEST = os.path.join(HERE, "baselines", "gpu-live", "manifest.json")
DEFAULT_HOSTED_MANIFEST = os.path.join(HERE, "baselines", "hosted-live", "manifest.json")
DEFAULT_RUN_SCRIPT = os.path.join(REPO_ROOT, "scripts", "bench-gpu-run.sh")

LOCAL_RUNTIMES = ("ollama", "vllm", "lm-studio")
HOSTED_PROVIDERS = ("anthropic", "gemini", "xai")
DEFAULT_BASE_URLS = {
    "ollama": "http://127.0.0.1:11434/v1",
    "vllm": "http://127.0.0.1:8000/v1",
    "lm-studio": "http://127.0.0.1:1234/v1",
}
BASE_URL_ENV_VARS = {
    "ollama": "BENCH_GPU_BASE_URL_OLLAMA",
    "vllm": "BENCH_GPU_BASE_URL_VLLM",
    "lm-studio": "BENCH_GPU_BASE_URL_LM_STUDIO",
}
SERVER_VERSION_ENV_VARS = {
    "ollama": "BENCH_GPU_SERVER_VERSION_OLLAMA",
    "vllm": "BENCH_GPU_SERVER_VERSION_VLLM",
    "lm-studio": "BENCH_GPU_SERVER_VERSION_LM_STUDIO",
}
EPS = 1e-12


def _finite_number(val):
    if isinstance(val, bool) or not isinstance(val, (int, float)):
        return None
    x = float(val)
    return x if math.isfinite(x) else None


def _load_json(path):
    with open(path, encoding="utf-8") as f:
        return json.load(f)


def _http_get_json(url, timeout_s=10.0):
    req = urllib.request.Request(url, method="GET")
    try:
        with urllib.request.urlopen(req, timeout=timeout_s) as resp:
            body = resp.read().decode("utf-8", errors="replace")
            if resp.status != 200:
                raise RuntimeError(f"GET {url} returned HTTP {resp.status}")
            return json.loads(body)
    except urllib.error.HTTPError as e:
        raise RuntimeError(f"GET {url} failed with HTTP {e.code}") from e
    except urllib.error.URLError as e:
        raise RuntimeError(f"GET {url} unreachable: {e.reason}") from e
    except ValueError as e:
        raise RuntimeError(f"GET {url} returned invalid JSON: {e}") from e


def _origin_url(base_url):
    parsed = urllib.parse.urlsplit(base_url.rstrip("/"))
    if not parsed.scheme or not parsed.netloc:
        raise ValueError(f"invalid base URL: {base_url!r}")
    return f"{parsed.scheme}://{parsed.netloc}"


def _parse_kv_overrides(items):
    out = {}
    for raw in items or []:
        if "=" not in raw:
            raise ValueError(f"expected key=value override, got {raw!r}")
        k, v = raw.split("=", 1)
        k = k.strip()
        v = v.strip()
        if not k or not v:
            raise ValueError(f"expected non-empty key=value override, got {raw!r}")
        out[k] = v
    return out


def preflight_local_runtime(runtime, base_url, expected_model, server_version="", timeout_s=10.0):
    """Verify server health, version attestation, and single-model GPU residency."""
    if runtime not in LOCAL_RUNTIMES:
        raise ValueError(f"unsupported local runtime: {runtime!r}")
    origin = _origin_url(base_url)
    api_base = base_url.rstrip("/")
    attested_version = (server_version or "").strip()

    if runtime == "ollama":
        ver_doc = _http_get_json(f"{origin}/api/version", timeout_s=timeout_s)
        detected = str(ver_doc.get("version") or "").strip()
        if detected:
            attested_version = attested_version or detected
        ps_doc = _http_get_json(f"{origin}/api/ps", timeout_s=timeout_s)
        resident = [m for m in (ps_doc.get("models") or []) if isinstance(m, dict)]
        if len(resident) > 1:
            names = [m.get("name") or m.get("model") for m in resident]
            raise RuntimeError(
                f"ollama single-model GPU residency violated: {len(resident)} models loaded ({names})"
            )
        if len(resident) == 1:
            loaded_name = str(resident[0].get("name") or resident[0].get("model") or "")
            if loaded_name and loaded_name != expected_model:
                raise RuntimeError(
                    f"ollama resident model mismatch: expected {expected_model!r}, loaded {loaded_name!r}"
                )
        models_doc = _http_get_json(f"{api_base}/models", timeout_s=timeout_s)
        served_ids = [
            str(m.get("id") or "") for m in (models_doc.get("data") or []) if isinstance(m, dict)
        ]
        if expected_model not in served_ids:
            raise RuntimeError(
                f"ollama endpoint {api_base}/models does not advertise {expected_model!r} (got {served_ids})"
            )
    elif runtime == "vllm":
        ver_doc = _http_get_json(f"{origin}/version", timeout_s=timeout_s)
        detected = str(ver_doc.get("version") or "").strip()
        if detected:
            attested_version = attested_version or detected
        models_doc = _http_get_json(f"{api_base}/models", timeout_s=timeout_s)
        served = [m for m in (models_doc.get("data") or []) if isinstance(m, dict)]
        if len(served) != 1:
            ids = [m.get("id") for m in served]
            raise RuntimeError(
                f"vllm single-model GPU residency violated: expected 1 served model, got {len(served)} ({ids})"
            )
        served_id = str(served[0].get("id") or "")
        if served_id != expected_model:
            raise RuntimeError(
                f"vllm served model mismatch: expected {expected_model!r}, got {served_id!r}"
            )
    elif runtime == "lm-studio":
        lms_doc = _http_get_json(f"{origin}/api/v1/models", timeout_s=timeout_s)
        raw_models = [m for m in (lms_doc.get("models") or []) if isinstance(m, dict)]
        loaded = [m for m in raw_models if str(m.get("state") or "").lower() == "loaded"]
        if len(loaded) != 1:
            keys = [m.get("key") or m.get("id") for m in loaded]
            raise RuntimeError(
                f"lm-studio single-model GPU residency violated: expected 1 loaded model, got {len(loaded)} ({keys})"
            )
        loaded_key = str(loaded[0].get("key") or loaded[0].get("id") or "")
        if loaded_key != expected_model:
            raise RuntimeError(
                f"lm-studio loaded model mismatch: expected {expected_model!r}, got {loaded_key!r}"
            )
        models_doc = _http_get_json(f"{api_base}/models", timeout_s=timeout_s)
        served_ids = [
            str(m.get("id") or "") for m in (models_doc.get("data") or []) if isinstance(m, dict)
        ]
        if expected_model not in served_ids:
            raise RuntimeError(
                f"lm-studio endpoint {api_base}/models does not advertise {expected_model!r} (got {served_ids})"
            )

    if not attested_version:
        raise RuntimeError(
            f"{runtime} server version attestation is missing (pass --local-server-version or expose server version endpoint)"
        )
    return {
        "runtime": runtime,
        "base_url": api_base,
        "model": expected_model,
        "server_version": attested_version,
        "single_model_residency": True,
    }


def validate_baseline_candidate(
    candidate_doc,
    *,
    max_drop=0.05,
    runtime=None,
    provider=None,
    harnesses=None,
    head_to_head_doc=None,
):
    """Validate a candidate baseline JSON against strict stochastic capture rules."""
    errors = []
    if not isinstance(candidate_doc, dict):
        return {"valid": False, "errors": ["candidate baseline is not a JSON object"]}

    cells = candidate_doc.get("cells")
    if not isinstance(cells, dict) or not cells:
        errors.append("candidate baseline has no cells")
        return {"valid": False, "errors": errors}

    unserved_map = candidate_doc.get("unserved_cells") or {}
    if isinstance(unserved_map, dict) and any(v for v in unserved_map.values()):
        errors.append(f"unserved episodes detected: {unserved_map}")

    degenerate = candidate_doc.get("degenerate_intervals") or {}
    if isinstance(degenerate, dict) and degenerate:
        errors.append(
            f"degenerate_interval: candidate has zero-width intervals ({sorted(degenerate.keys())})"
        )

    coverage = candidate_doc.get("coverage")
    cov_skipped = (
        not isinstance(coverage, dict)
        or bool(coverage.get("skipped"))
        or (coverage.get("measured") is None and not coverage.get("by_shape"))
    )
    if cov_skipped:
        reason = coverage.get("reason") if isinstance(coverage, dict) else "missing coverage block"
        errors.append(f"coverage_audit_skipped: {reason}")

    prov = candidate_doc.get("provenance") or {}
    for cell_key, cell in sorted(cells.items()):
        if not isinstance(cell, dict):
            errors.append(f"cell {cell_key}: malformed cell entry")
            continue
        if (cell.get("n_unserved") or 0) > 0:
            errors.append(f"cell {cell_key}: n_unserved={cell.get('n_unserved')}")
        if (cell.get("n_starved") or 0) > 0:
            errors.append(f"cell {cell_key}: n_starved={cell.get('n_starved')}")

        mean = _finite_number(cell.get("mean"))
        lo = _finite_number(cell.get("lo"))
        hi = _finite_number(cell.get("hi"))
        if mean is None or lo is None or hi is None:
            errors.append(f"cell {cell_key}: non-finite pass-rate CI (mean={mean}, lo={lo}, hi={hi})")
        else:
            if mean <= float(max_drop) + EPS:
                errors.append(
                    f"unmeasurable_pass_rate_baseline: cell {cell_key} mean={mean:.4f} <= max_drop={float(max_drop):.4f}"
                )
            if not (hi > lo + EPS):
                errors.append(
                    f"degenerate_interval: cell {cell_key} has zero-width 95% CI [{lo:.4f}, {hi:.4f}]"
                )

        if runtime is not None:
            cell_proto = (prov.get(cell_key) or {}).get("protocol") if isinstance(prov, dict) else None
            if not isinstance(cell_proto, dict):
                errors.append(f"cell {cell_key}: missing provenance protocol block")
            else:
                if cell_proto.get("share_gpu") is not False:
                    errors.append(
                        f"cell {cell_key}: single-model GPU residency violated (share_gpu={cell_proto.get('share_gpu')!r})"
                    )
                if cell_proto.get("local_runtime") != runtime:
                    errors.append(
                        f"cell {cell_key}: local_runtime={cell_proto.get('local_runtime')!r} != {runtime!r}"
                    )
                if not str(cell_proto.get("local_server_version") or "").strip():
                    errors.append(f"cell {cell_key}: missing local_server_version attestation")

    requested_harnesses = [h.strip() for h in (harnesses or []) if h.strip()]
    if len(requested_harnesses) > 1:
        if not isinstance(head_to_head_doc, dict):
            errors.append("multi-peer capture requires head-to-head.json for interleaving verification")
        else:
            h2h_cells = head_to_head_doc.get("cells") or {}
            h2h_prov = head_to_head_doc.get("provenance") or {}
            h2h_unserved = head_to_head_doc.get("unserved_cells") or {}
            if isinstance(h2h_unserved, dict) and any(v for v in h2h_unserved.values()):
                errors.append(f"head-to-head unserved episodes detected: {h2h_unserved}")
            for h in requested_harnesses:
                if not any(k.endswith(f"|{h}") for k in h2h_cells):
                    errors.append(f"head-to-head.json missing interleaved peer cell for harness {h!r}")
            for k, p in h2h_prov.items():
                proto = (p or {}).get("protocol") if isinstance(p, dict) else None
                if isinstance(proto, dict) and proto.get("schedule_mode") != "rotate":
                    errors.append(
                        f"head-to-head cell {k}: expected schedule_mode='rotate', got {proto.get('schedule_mode')!r}"
                    )

    return {
        "valid": len(errors) == 0,
        "runtime": runtime,
        "provider": provider,
        "max_drop": float(max_drop),
        "errors": errors,
    }


def check_baseline_status(gpu_manifest_path=DEFAULT_GPU_MANIFEST, hosted_manifest_path=DEFAULT_HOSTED_MANIFEST):
    """Inspect baseline readiness across all 3 GPU runtimes and 3 hosted providers."""
    records = []

    gpu_manifest = _load_json(gpu_manifest_path)
    gpu_dir = os.path.dirname(os.path.abspath(gpu_manifest_path))
    gpu_max_drop = float((gpu_manifest.get("gate_thresholds") or {}).get("max_drop", 0.05))
    for rt, cfg in sorted((gpu_manifest.get("runtimes") or {}).items()):
        rel_file = cfg.get("baseline_file", f"{rt}.json")
        bpath = os.path.join(gpu_dir, rel_file)
        exists = os.path.isfile(bpath)
        manifest_status = str(cfg.get("status") or "unknown")
        issues = []
        valid = False
        if not exists:
            issues.append(f"baseline file missing: {rel_file}")
        else:
            try:
                doc = _load_json(bpath)
                val = validate_baseline_candidate(doc, max_drop=gpu_max_drop, runtime=rt)
                valid = val["valid"]
                issues.extend(val["errors"])
            except (OSError, ValueError) as e:
                issues.append(f"unreadable baseline JSON: {e}")
        if manifest_status != "measured":
            issues.append(f"manifest status is {manifest_status!r}")
        records.append({
            "kind": "gpu-live",
            "target": rt,
            "model": cfg.get("model", ""),
            "manifest_status": manifest_status,
            "baseline_path": bpath,
            "baseline_exists": exists,
            "valid": valid,
            "ready": manifest_status == "measured" and exists and valid,
            "issues": issues,
        })

    hosted_manifest = _load_json(hosted_manifest_path)
    hosted_dir = os.path.dirname(os.path.abspath(hosted_manifest_path))
    hosted_max_drop = float((hosted_manifest.get("gate_thresholds") or {}).get("max_drop", 0.05))
    for prov, cfg in sorted((hosted_manifest.get("providers") or {}).items()):
        rel_file = cfg.get("baseline_file", f"{prov}.json")
        bpath = os.path.join(hosted_dir, rel_file)
        exists = os.path.isfile(bpath)
        manifest_status = str(cfg.get("status") or "unknown")
        issues = []
        valid = False
        if not exists:
            issues.append(f"baseline file missing: {rel_file}")
        else:
            try:
                doc = _load_json(bpath)
                val = validate_baseline_candidate(doc, max_drop=hosted_max_drop, provider=prov)
                valid = val["valid"]
                issues.extend(val["errors"])
            except (OSError, ValueError) as e:
                issues.append(f"unreadable baseline JSON: {e}")
        if manifest_status != "measured":
            issues.append(f"manifest status is {manifest_status!r}")
        records.append({
            "kind": "hosted-live",
            "target": prov,
            "model": cfg.get("model", ""),
            "api_key_env": cfg.get("api_key_env", ""),
            "manifest_status": manifest_status,
            "baseline_path": bpath,
            "baseline_exists": exists,
            "valid": valid,
            "ready": manifest_status == "measured" and exists and valid,
            "issues": issues,
        })

    ready_count = sum(1 for r in records if r["ready"])
    return {
        "total": len(records),
        "ready": ready_count,
        "pending": len(records) - ready_count,
        "all_ready": ready_count == len(records) and len(records) == 6,
        "targets": records,
    }


def _count_tasks(tasks_csv, default_tasks_expected):
    if tasks_csv:
        items = [t.strip() for t in tasks_csv.split(",") if t.strip()]
        return len(items)
    return int(default_tasks_expected)


def capture_gpu_baselines(args):
    manifest = _load_json(args.gpu_manifest)
    runtimes_cfg = manifest.get("runtimes") or {}
    requested = [r.strip() for r in args.runtimes.split(",") if r.strip()]
    for rt in requested:
        if rt not in runtimes_cfg:
            raise ValueError(f"unknown GPU runtime {rt!r} (expected subset of {sorted(runtimes_cfg)})")

    base_url_overrides = _parse_kv_overrides(args.base_url)
    model_overrides = _parse_kv_overrides(args.model_override)
    version_overrides = _parse_kv_overrides(args.local_server_version)
    max_drop = float((manifest.get("gate_thresholds") or {}).get("max_drop", 0.05))
    harnesses = [h.strip() for h in args.harnesses.split(",") if h.strip()]
    repeat = args.repeat if args.repeat is not None else int(manifest.get("repeat_min", 5))
    seed = args.seed if args.seed is not None else int(manifest.get("seed", 0))

    results = []
    updated_manifest = copy.deepcopy(manifest)

    for rt in requested:
        cfg = runtimes_cfg[rt]
        model = model_overrides.get(rt) or cfg["model"]
        base_url = (
            base_url_overrides.get(rt)
            or os.environ.get(BASE_URL_ENV_VARS[rt], "").strip()
            or DEFAULT_BASE_URLS[rt]
        )
        ver_hint = version_overrides.get(rt) or os.environ.get(SERVER_VERSION_ENV_VARS[rt], "").strip()
        preflight = preflight_local_runtime(rt, base_url, model, server_version=ver_hint)

        art_dir = (
            os.path.join(args.artifact_dir, rt)
            if args.artifact_dir
            else tempfile.mkdtemp(prefix=f"capture-gpu-{rt}-")
        )
        os.makedirs(art_dir, exist_ok=True)
        cmd = [
            "bash",
            args.run_script,
            "--provider", "local",
            "--runtime", rt,
            "--model", model,
            "--base-url", preflight["base_url"],
            "--local-server-version", preflight["server_version"],
            "--repeat", str(repeat),
            "--seed", str(seed),
            "--harnesses", ",".join(harnesses),
            "--schedule", "rotate",
            "--artifact-dir", art_dir,
            "--capture-baseline",
        ]
        if args.tasks:
            cmd.extend(["--tasks", args.tasks])
        if args.max_steps is not None:
            cmd.extend(["--max-steps", str(args.max_steps)])
        if args.timeout:
            cmd.extend(["--timeout", args.timeout])
        if args.manvibench_bin:
            cmd.extend(["--manvibench-bin", args.manvibench_bin])
        if args.allow_short_dry_run:
            cmd.append("--allow-short-dry-run")
        if args.allow_uncontained:
            cmd.append("--allow-uncontained")

        proc = subprocess.run(cmd, capture_output=True, text=True)
        if proc.returncode != 0:
            raise RuntimeError(
                f"{rt} capture failed (exit {proc.returncode}):\n{proc.stderr or proc.stdout}"
            )

        cand_path = os.path.join(art_dir, "baseline-candidate.json")
        h2h_path = os.path.join(art_dir, "head-to-head.json")
        cand_doc = _load_json(cand_path)
        h2h_doc = _load_json(h2h_path) if os.path.isfile(h2h_path) else None
        validation = validate_baseline_candidate(
            cand_doc,
            max_drop=max_drop,
            runtime=rt,
            harnesses=harnesses,
            head_to_head_doc=h2h_doc,
        )
        if not validation["valid"]:
            raise RuntimeError(
                f"{rt} candidate baseline rejected: {'; '.join(validation['errors'])}"
            )

        bundle_path = None
        if args.output_dir:
            out_gpu = os.path.join(args.output_dir, "gpu-live")
            os.makedirs(out_gpu, exist_ok=True)
            bundle_path = os.path.join(out_gpu, cfg.get("baseline_file", f"{rt}.json"))
            shutil.copyfile(cand_path, bundle_path)
            updated_manifest["runtimes"][rt]["model"] = model
            updated_manifest["runtimes"][rt]["status"] = "measured"

        results.append({
            "runtime": rt,
            "model": model,
            "preflight": preflight,
            "candidate_path": cand_path,
            "bundle_path": bundle_path,
            "validation": validation,
        })

    if args.output_dir:
        out_gpu = os.path.join(args.output_dir, "gpu-live")
        os.makedirs(out_gpu, exist_ok=True)
        with open(os.path.join(out_gpu, "manifest.json"), "w", encoding="utf-8") as f:
            json.dump(updated_manifest, f, indent=2)
            f.write("\n")

    return {"mode": "gpu", "captured": results}


def capture_hosted_baseline(args):
    manifest = _load_json(args.hosted_manifest)
    providers_cfg = manifest.get("providers") or {}
    provider = args.provider
    if provider not in providers_cfg:
        raise ValueError(f"unsupported hosted provider {provider!r} (expected {sorted(providers_cfg)})")

    approval_phrase = str(manifest.get("approval_phrase") or "APPROVE-PAID-BENCH")
    if not args.allow_paid_spend or args.owner_approval != approval_phrase:
        raise RuntimeError(
            f"refusing hosted baseline capture for {provider}: requires --allow-paid-spend and --owner-approval {approval_phrase}"
        )

    cfg = providers_cfg[provider]
    key_env = str(cfg.get("api_key_env") or "")
    if not key_env or not os.environ.get(key_env, "").strip():
        raise RuntimeError(f"refusing hosted baseline capture for {provider}: {key_env} is not set")

    harnesses = [h.strip() for h in args.harnesses.split(",") if h.strip()]
    repeat = args.repeat if args.repeat is not None else int(manifest.get("repeat_min", 5))
    n_tasks = _count_tasks(args.tasks, manifest.get("tasks_expected", 19))
    planned_episodes = n_tasks * repeat * len(harnesses)
    manifest_cap = int(manifest.get("max_episodes_per_run", 190))
    cap = manifest_cap if args.max_episodes is None else min(int(args.max_episodes), manifest_cap)
    if cap < 1 or planned_episodes > cap:
        raise RuntimeError(
            f"refusing hosted baseline capture for {provider}: planned episodes ({planned_episodes}) exceed cap ({cap})"
        )

    model = args.model or cfg["model"]
    max_drop = float((manifest.get("gate_thresholds") or {}).get("max_drop", 0.05))
    art_dir = (
        os.path.join(args.artifact_dir, provider)
        if args.artifact_dir
        else tempfile.mkdtemp(prefix=f"capture-hosted-{provider}-")
    )
    os.makedirs(art_dir, exist_ok=True)

    cmd = [
        "bash",
        args.run_script,
        "--provider", provider,
        "--model", model,
        "--repeat", str(repeat),
        "--harnesses", ",".join(harnesses),
        "--schedule", "rotate",
        "--allow-paid-spend",
        "--artifact-dir", art_dir,
        "--capture-baseline",
    ]
    if args.tasks:
        cmd.extend(["--tasks", args.tasks])
    if args.max_steps is not None:
        cmd.extend(["--max-steps", str(args.max_steps)])
    if args.timeout:
        cmd.extend(["--timeout", args.timeout])
    if args.manvibench_bin:
        cmd.extend(["--manvibench-bin", args.manvibench_bin])
    if args.allow_short_dry_run:
        cmd.append("--allow-short-dry-run")
    if args.allow_uncontained:
        cmd.append("--allow-uncontained")

    proc = subprocess.run(cmd, capture_output=True, text=True)
    if proc.returncode != 0:
        raise RuntimeError(
            f"{provider} hosted capture failed (exit {proc.returncode}):\n{proc.stderr or proc.stdout}"
        )

    cand_path = os.path.join(art_dir, "baseline-candidate.json")
    h2h_path = os.path.join(art_dir, "head-to-head.json")
    cand_doc = _load_json(cand_path)
    h2h_doc = _load_json(h2h_path) if os.path.isfile(h2h_path) else None
    validation = validate_baseline_candidate(
        cand_doc,
        max_drop=max_drop,
        provider=provider,
        harnesses=harnesses,
        head_to_head_doc=h2h_doc,
    )
    if not validation["valid"]:
        raise RuntimeError(
            f"{provider} hosted candidate baseline rejected: {'; '.join(validation['errors'])}"
        )

    bundle_path = None
    if args.output_dir:
        out_hosted = os.path.join(args.output_dir, "hosted-live")
        os.makedirs(out_hosted, exist_ok=True)
        bundle_path = os.path.join(out_hosted, cfg.get("baseline_file", f"{provider}.json"))
        shutil.copyfile(cand_path, bundle_path)
        updated_manifest = copy.deepcopy(manifest)
        updated_manifest["providers"][provider]["model"] = model
        updated_manifest["providers"][provider]["status"] = "measured"
        with open(os.path.join(out_hosted, "manifest.json"), "w", encoding="utf-8") as f:
            json.dump(updated_manifest, f, indent=2)
            f.write("\n")

    return {
        "mode": "hosted",
        "provider": provider,
        "model": model,
        "planned_episodes": planned_episodes,
        "episode_cap": cap,
        "candidate_path": cand_path,
        "bundle_path": bundle_path,
        "validation": validation,
    }


def _print_status_table(status_doc):
    print(f"Baseline readiness: {status_doc['ready']}/{status_doc['total']} ready")
    for t in status_doc["targets"]:
        state = "READY" if t["ready"] else "PENDING"
        detail = "; ".join(t["issues"]) if t["issues"] else "ok"
        print(f"  [{state:<7}] {t['kind']}/{t['target']:<10} model={t['model']}  ({detail})")


def build_parser():
    ap = argparse.ArgumentParser(
        description="Orchestrate and validate self-hosted GPU and hosted-provider live baselines."
    )
    ap.add_argument("--status", action="store_true",
                    help="Report baseline readiness across all 6 GPU runtimes and hosted providers.")
    ap.add_argument("--require-ready", action="store_true",
                    help="With --status, exit 1 if any runtime or provider baseline is not ready.")
    ap.add_argument("--json", action="store_true",
                    help="Emit JSON output.")
    ap.add_argument("--validate", default="", metavar="PATH",
                    help="Validate a candidate baseline JSON against strict stochastic rules.")
    ap.add_argument("--head-to-head", default="", metavar="PATH",
                    help="Optional head-to-head.json path for multi-peer interleaving validation.")
    ap.add_argument("--runtime", choices=LOCAL_RUNTIMES, default=None,
                    help="Local GPU runtime name (for --validate).")
    ap.add_argument("--runtimes", default="",
                    help="Comma-separated local GPU runtimes to capture sequentially (e.g. ollama,vllm,lm-studio).")
    ap.add_argument("--provider", choices=HOSTED_PROVIDERS, default=None,
                    help="Owner-approved hosted provider (anthropic, gemini, or xai).")
    ap.add_argument("--model", default="",
                    help="Optional model override for hosted provider capture.")
    ap.add_argument("--model-override", action="append", default=[], metavar="RUNTIME=MODEL",
                    help="Per-runtime model override for local GPU capture (repeatable).")
    ap.add_argument("--base-url", action="append", default=[], metavar="RUNTIME=URL",
                    help="Per-runtime OpenAI-compatible base URL override (repeatable).")
    ap.add_argument("--local-server-version", action="append", default=[], metavar="RUNTIME=VER",
                    help="Per-runtime server version attestation override (repeatable).")
    ap.add_argument("--harnesses", default="manvi,aider",
                    help="Comma-separated interleaved harnesses (default: manvi,aider).")
    ap.add_argument("--repeat", type=int, default=None,
                    help="Repeat count (defaults to manifest repeat_min).")
    ap.add_argument("--seed", type=int, default=None,
                    help="Base seed for local GPU capture (defaults to manifest seed).")
    ap.add_argument("--tasks", default="",
                    help="Optional comma-separated task subset.")
    ap.add_argument("--max-steps", type=int, default=None,
                    help="Optional max steps override forwarded to bench-gpu-run.sh.")
    ap.add_argument("--timeout", default="",
                    help="Optional episode timeout override forwarded to bench-gpu-run.sh.")
    ap.add_argument("--manvibench-bin", default="",
                    help="Optional prebuilt manvibench binary path.")
    ap.add_argument("--artifact-dir", default="",
                    help="Directory to store per-target capture artifacts.")
    ap.add_argument("--output-dir", default="",
                    help="Directory to emit PR-ready baseline files and updated manifest.json.")
    ap.add_argument("--allow-paid-spend", action="store_true",
                    help="Explicit opt-in required for hosted provider capture.")
    ap.add_argument("--owner-approval", default="",
                    help="Approval phrase required for hosted provider capture (APPROVE-PAID-BENCH).")
    ap.add_argument("--max-episodes", type=int, default=None,
                    help="Per-run episode cap for hosted provider capture (cannot exceed manifest cap).")
    ap.add_argument("--allow-short-dry-run", action="store_true",
                    help="Test-only: forward --allow-short-dry-run to bench-gpu-run.sh.")
    ap.add_argument("--allow-uncontained", action="store_true",
                    help="Test-only: forward --allow-uncontained to bench-gpu-run.sh.")
    ap.add_argument("--gpu-manifest", default=DEFAULT_GPU_MANIFEST,
                    help="Path to gpu-live manifest.json.")
    ap.add_argument("--hosted-manifest", default=DEFAULT_HOSTED_MANIFEST,
                    help="Path to hosted-live manifest.json.")
    ap.add_argument("--run-script", default=DEFAULT_RUN_SCRIPT,
                    help="Path to scripts/bench-gpu-run.sh.")
    return ap


def main(argv=None):
    ap = build_parser()
    args = ap.parse_args(argv)

    try:
        if args.status:
            doc = check_baseline_status(args.gpu_manifest, args.hosted_manifest)
            if args.json:
                print(json.dumps(doc, indent=2))
            else:
                _print_status_table(doc)
            if args.require_ready and not doc["all_ready"]:
                return 1
            return 0

        if args.validate:
            cand_doc = _load_json(args.validate)
            h2h_doc = _load_json(args.head_to_head) if args.head_to_head else None
            if args.provider:
                manifest = _load_json(args.hosted_manifest)
            else:
                manifest = _load_json(args.gpu_manifest)
            max_drop = float((manifest.get("gate_thresholds") or {}).get("max_drop", 0.05))
            harnesses = [h.strip() for h in args.harnesses.split(",") if h.strip()]
            res = validate_baseline_candidate(
                cand_doc,
                max_drop=max_drop,
                runtime=args.runtime,
                provider=args.provider,
                harnesses=harnesses if h2h_doc is not None else None,
                head_to_head_doc=h2h_doc,
            )
            if args.json:
                print(json.dumps(res, indent=2))
            elif res["valid"]:
                print(f"VALID baseline candidate: {args.validate}")
            else:
                print(f"INVALID baseline candidate: {args.validate}", file=sys.stderr)
                for err in res["errors"]:
                    print(f"  - {err}", file=sys.stderr)
            return 0 if res["valid"] else 1

        if args.runtimes:
            res = capture_gpu_baselines(args)
            if args.json:
                print(json.dumps(res, indent=2))
            else:
                for item in res["captured"]:
                    print(f"CAPTURED {item['runtime']} ({item['model']}) -> {item['candidate_path']}")
            return 0

        if args.provider:
            res = capture_hosted_baseline(args)
            if args.json:
                print(json.dumps(res, indent=2))
            else:
                print(f"CAPTURED {res['provider']} ({res['model']}) -> {res['candidate_path']}")
            return 0

        ap.print_help(sys.stderr)
        return 2
    except (OSError, RuntimeError, ValueError) as e:
        print(f"capture_baselines: {e}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
