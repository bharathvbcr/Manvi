"""CI benchmark coverage, synthetic regression, and workflow guardrail tests.

Verifies:
1. Every task in bench/tasks/ has a deterministic replay fixture in
   bench/ci/replay/ and a matching entry in bench/ci/replay-baseline.json.
2. Synthetic pass-rate drops and tool-error increases cause
   bench/compare.py --fail-on-regression to exit non-zero.
3. .github/workflows/bench-nightly.yml and .github/workflows/verify.yml
   enforce zero unapproved spend, SHA-pinned actions, no opencode in CI,
   loopback llama-server execution with seeded repeats, coverage audit on
   nightly compare.py, and artifact upload of summaries and transcripts.
4. bench/baselines/ci-live/ holds a provenanced local-live baseline with
   non-skipped coverage audit and stated noise floor.
"""
import json
import os
import re
import subprocess
import sys
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
REPO_ROOT = os.path.dirname(HERE)
TASKS_DIR = os.path.join(HERE, "tasks")
REPLAY_DIR = os.path.join(HERE, "ci", "replay")
REPLAY_BASELINE = os.path.join(HERE, "ci", "replay-baseline.json")
LIVE_BASELINE_DIR = os.path.join(HERE, "baselines", "ci-live")
LIVE_BASELINE_JSON = os.path.join(LIVE_BASELINE_DIR, "local-live-baseline.json")
LIVE_MANIFEST_JSON = os.path.join(LIVE_BASELINE_DIR, "manifest.json")
NIGHTLY_WORKFLOW = os.path.join(REPO_ROOT, ".github", "workflows", "bench-nightly.yml")
VERIFY_WORKFLOW = os.path.join(REPO_ROOT, ".github", "workflows", "verify.yml")

PASSED = 0
FAILED = 0


def check(name, cond, detail=""):
    global PASSED, FAILED
    if cond:
        PASSED += 1
        print(f"  ok   {name}")
    else:
        FAILED += 1
        print(f"  FAIL {name}  {detail}")


def _strip_yaml_comments(text):
    return "\n".join(
        line for line in text.splitlines() if not re.match(r"^\s*#", line)
    )


def _split_jobs(yaml_text):
    idx = yaml_text.find("\njobs:\n")
    if idx < 0:
        return {}
    body = yaml_text[idx + len("\njobs:\n"):]
    parts = re.split(r"(?m)^  (?=[a-zA-Z0-9_-]+:\s*$)", body)
    jobs = {}
    for p in parts:
        m = re.match(r"^([a-zA-Z0-9_-]+):\s*\n", p)
        if m:
            jobs[m.group(1)] = p
    return jobs


def test_replay_fixture_and_baseline_coverage():
    print("CI replay fixture and baseline coverage")
    tasks = sorted(
        d for d in os.listdir(TASKS_DIR)
        if os.path.isdir(os.path.join(TASKS_DIR, d))
        and os.path.isfile(os.path.join(TASKS_DIR, d, "task.json"))
    )
    check("bench/tasks/ defines 19 tasks", len(tasks) == 19, f"got {len(tasks)}: {tasks}")

    fixtures = sorted(
        f[:-5] for f in os.listdir(REPLAY_DIR) if f.endswith(".json")
    )
    missing_fixtures = sorted(set(tasks) - set(fixtures))
    extra_fixtures = sorted(set(fixtures) - set(tasks))
    check("every task in bench/tasks/ has a fixture in bench/ci/replay/",
          not missing_fixtures, f"missing={missing_fixtures}")
    check("no orphan fixtures in bench/ci/replay/",
          not extra_fixtures, f"extra={extra_fixtures}")

    bad_fixtures = []
    for t in tasks:
        p = os.path.join(REPLAY_DIR, f"{t}.json")
        if not os.path.isfile(p):
            continue
        try:
            doc = json.load(open(p, encoding="utf-8"))
        except (OSError, ValueError) as e:
            bad_fixtures.append(f"{t}: unreadable JSON ({e})")
            continue
        turns = doc.get("turns") or []
        caps = doc.get("capabilities") or []
        if doc.get("provider") != "replay":
            bad_fixtures.append(f"{t}: provider != replay")
        elif not any(c.get("model") == "replay-ci-model" for c in caps if isinstance(c, dict)):
            bad_fixtures.append(f"{t}: missing replay-ci-model capability")
        elif not turns or turns[-1].get("stop_reason") != "end_turn":
            bad_fixtures.append(f"{t}: turns empty or final stop_reason != end_turn")
    check("every replay fixture has valid replay-ci-model schema",
          not bad_fixtures, f"bad={bad_fixtures}")

    base = json.load(open(REPLAY_BASELINE, encoding="utf-8"))
    cell_key = "replay-ci-model|manvi"
    per_task = (base.get("per_task") or {}).get(cell_key) or {}
    missing_base = sorted(set(tasks) - set(per_task.keys()))
    check("every task in bench/tasks/ has an entry in bench/ci/replay-baseline.json",
          not missing_base, f"missing={missing_base}")

    prov = (base.get("provenance") or {}).get(cell_key) or {}
    denoms = prov.get("rep_denominators") or {}
    check("replay-baseline.json rep_denominators match full task count for every repeat",
          bool(denoms) and all(v == len(tasks) for v in denoms.values()),
          f"rep_denominators={denoms} expected={len(tasks)}")

    cell = (base.get("cells") or {}).get(cell_key) or {}
    n_rep = cell.get("n_repeats", 0)
    check("replay-baseline.json cell n equals tasks * n_repeats",
          cell.get("n") == len(tasks) * n_rep and n_rep >= 2,
          f"n={cell.get('n')} n_repeats={n_rep} tasks={len(tasks)}")


def _make_summary(model, config_name, tag, rows, protocol):
    passed = sum(1 for r in rows if r["passed"])
    return {
        "model": model,
        "config": {"name": config_name},
        "tag": tag,
        "n": len(rows),
        "passed": passed,
        "pass_rate": 100.0 * passed / len(rows) if rows else 0.0,
        "wall_s": sum(r.get("wall_s", 0.0) for r in rows),
        "prompt_tokens": sum(r.get("prompt_tokens", 0) for r in rows),
        "output_tokens": sum(r.get("output_tokens", 0) for r in rows),
        "tool_errors": sum(r.get("tool_errors", 0) for r in rows),
        "protocol": protocol,
        "rows": rows,
    }


def _make_rows(pass_pattern, tool_errors_per_row=0):
    rows = []
    tasks = ["binsearch", "classfix", "parser", "intervals"]
    for rep in range(3):
        for idx, task in enumerate(tasks):
            passed = pass_pattern[(rep * len(tasks) + idx) % len(pass_pattern)]
            rows.append({
                "task": task,
                "rep": rep,
                "seed": rep,
                "passed": passed,
                "steps": 3,
                "tool_calls": 2,
                "tool_errors": tool_errors_per_row,
                "prompt_tokens": 500,
                "output_tokens": 120,
                "wall_s": 1.2,
                "stop_reason": "end_turn",
            })
    return rows


def test_synthetic_regression_gate():
    print("synthetic compare.py --fail-on-regression checks")
    sys.path.insert(0, HERE)
    from mh.pool import build_protocol_stamp
    proto = build_protocol_stamp(
        env_api_provider="replay",
        env_api_endpoint="replay",
        env_platform="replay",
        runner="manvibench",
        containment=True,
        max_steps=10,
        max_wall=120,
        schedule_mode="rotate",
        schedule_seed=0,
        shell_env="scrubbed",
    )
    with tempfile.TemporaryDirectory(prefix="ci-reg-test-") as tmp:
        base_res = os.path.join(tmp, "base_results")
        cell_dir = os.path.join(base_res, "synth-model__manvi__base")
        os.makedirs(cell_dir, exist_ok=True)
        with open(os.path.join(cell_dir, "summary.json"), "w", encoding="utf-8") as f:
            json.dump(_make_summary("synth-model", "manvi", "base", _make_rows([True]), proto), f)

        base_json = os.path.join(tmp, "baseline.json")
        env = os.environ.copy()
        env["MH_RESULTS"] = base_res
        r0 = subprocess.run(
            [sys.executable, os.path.join(HERE, "compare.py"),
             "--tag", "base", "--no-coverage-audit", "--json-out", base_json],
            capture_output=True, text=True, env=env, timeout=60,
        )
        check("baseline report builds cleanly", r0.returncode == 0, r0.stderr)

        # 1. Identical candidate passes
        cand_ok = os.path.join(tmp, "cand_ok")
        os.makedirs(os.path.join(cand_ok, "synth-model__manvi__cand"), exist_ok=True)
        with open(os.path.join(cand_ok, "synth-model__manvi__cand", "summary.json"), "w", encoding="utf-8") as f:
            json.dump(_make_summary("synth-model", "manvi", "cand", _make_rows([True]), proto), f)
        env["MH_RESULTS"] = cand_ok
        r_ok = subprocess.run(
            [sys.executable, os.path.join(HERE, "compare.py"),
             "--tag", "cand", "--baseline", base_json,
             "--max-drop", "0.0", "--max-tool-errors-increase", "0.0",
             "--fail-on-regression", "--no-coverage-audit"],
            capture_output=True, text=True, env=env, timeout=60,
        )
        check("identical candidate passes --fail-on-regression", r_ok.returncode == 0, r_ok.stderr)

        # 2. Lowering pass rate fails --fail-on-regression
        cand_drop = os.path.join(tmp, "cand_drop")
        os.makedirs(os.path.join(cand_drop, "synth-model__manvi__cand"), exist_ok=True)
        with open(os.path.join(cand_drop, "synth-model__manvi__cand", "summary.json"), "w", encoding="utf-8") as f:
            json.dump(_make_summary("synth-model", "manvi", "cand", _make_rows([True, False]), proto), f)
        drop_out = os.path.join(tmp, "drop.json")
        env["MH_RESULTS"] = cand_drop
        r_drop = subprocess.run(
            [sys.executable, os.path.join(HERE, "compare.py"),
             "--tag", "cand", "--baseline", base_json,
             "--max-drop", "0.0", "--fail-on-regression", "--no-coverage-audit",
             "--json-out", drop_out],
            capture_output=True, text=True, env=env, timeout=60,
        )
        drop_doc = json.load(open(drop_out, encoding="utf-8")) if os.path.isfile(drop_out) else {}
        reasons = (drop_doc.get("regression_gate") or {}).get("failure_reasons") or []
        check("lowering pass rate fails --fail-on-regression with exit != 0",
              r_drop.returncode != 0 and "regression" in reasons,
              f"rc={r_drop.returncode} reasons={reasons}")

        # 3. Raising tool errors fails --fail-on-regression
        cand_err = os.path.join(tmp, "cand_err")
        os.makedirs(os.path.join(cand_err, "synth-model__manvi__cand"), exist_ok=True)
        with open(os.path.join(cand_err, "synth-model__manvi__cand", "summary.json"), "w", encoding="utf-8") as f:
            json.dump(_make_summary("synth-model", "manvi", "cand",
                                    _make_rows([True], tool_errors_per_row=1), proto), f)
        err_out = os.path.join(tmp, "err.json")
        env["MH_RESULTS"] = cand_err
        r_err = subprocess.run(
            [sys.executable, os.path.join(HERE, "compare.py"),
             "--tag", "cand", "--baseline", base_json,
             "--max-drop", "0.0", "--max-tool-errors-increase", "0.0",
             "--fail-on-regression", "--no-coverage-audit",
             "--json-out", err_out],
            capture_output=True, text=True, env=env, timeout=60,
        )
        err_doc = json.load(open(err_out, encoding="utf-8")) if os.path.isfile(err_out) else {}
        err_reasons = (err_doc.get("regression_gate") or {}).get("failure_reasons") or []
        check("raising tool errors fails --fail-on-regression with exit != 0",
              r_err.returncode != 0 and "metric_regression" in err_reasons,
              f"rc={r_err.returncode} reasons={err_reasons}")


def test_workflow_and_live_baseline_guardrails():
    print("nightly workflow and live baseline guardrails")
    check("nightly workflow file exists", os.path.isfile(NIGHTLY_WORKFLOW), NIGHTLY_WORKFLOW)
    if not os.path.isfile(NIGHTLY_WORKFLOW):
        return

    raw = open(NIGHTLY_WORKFLOW, encoding="utf-8").read()
    wf = _strip_yaml_comments(raw)
    jobs = _split_jobs(wf)

    # Trigger guard: schedule + workflow_dispatch only, never pull_request or push
    header = wf[:wf.find("\njobs:\n")] if "\njobs:\n" in wf else wf
    check("bench-nightly.yml triggers on schedule and workflow_dispatch",
          "schedule:" in header and "workflow_dispatch:" in header, header)
    check("bench-nightly.yml never triggers on pull_request or push",
          "pull_request:" not in header and "\n  push:" not in header, header)
    check("bench-nightly.yml uses least-privilege contents: read permissions",
          re.search(r"permissions:\s*\n\s+contents:\s*read", wf) is not None
          and "write" not in re.findall(r"(?m)^\s+[a-z-]+:\s*(write)\b", wf),
          "expected contents: read only")

    # All actions pinned by 40-char SHA
    uses_refs = re.findall(r"(?m)^\s*(?:-\s*)?uses:\s*(\S+)", wf)
    unpinned = [u for u in uses_refs if not re.search(r"@[0-9a-f]{40}$", u)]
    check("all actions in bench-nightly.yml are pinned by commit SHA",
          bool(uses_refs) and not unpinned, f"unpinned={unpinned}")

    # opencode must not be enabled in CI
    verify_wf = _strip_yaml_comments(open(VERIFY_WORKFLOW, encoding="utf-8").read())
    check("opencode is not enabled in CI workflows",
          "opencode" not in wf and "opencode" not in verify_wf)

    # No paid provider or paid competitor runs on pull_request or schedule
    nightly_job = jobs.get("nightly-live-local", "")
    check("nightly-live-local job exists", bool(nightly_job), f"jobs={sorted(jobs)}")
    paid_pattern = re.compile(
        r"--provider\s+(?:gemini|anthropic|xai)\b|--harnesses\s+[^\n]*\b(?:claude|codex)\b|"
        r"GEMINI_API_KEY|ANTHROPIC_API_KEY|XAI_API_KEY|OPENAI_API_KEY"
    )
    check("nightly-live-local job references no paid providers, paid competitors, or API key secrets",
          paid_pattern.search(nightly_job) is None, "found paid reference in nightly-live-local")
    check("verify.yml references no paid providers or paid competitor harnesses",
          paid_pattern.search(verify_wf) is None, "found paid reference in verify.yml")

    # Nightly job contract
    check("nightly-live-local starts scripts/local-model-server.sh",
          "scripts/local-model-server.sh start" in nightly_job)
    check("nightly-live-local runs manvibench --provider local on loopback",
          "--provider local" in nightly_job and "127.0.0.1" in nightly_job)
    m_rep = re.search(r"--repeat\s+(\d+)", nightly_job)
    check("nightly-live-local runs >= 3 repeats with --seed 0 and non-zero --temperature",
          m_rep is not None and int(m_rep.group(1)) >= 3
          and "--seed 0" in nightly_job
          and re.search(r"--temperature\s+0\.[1-9]", nightly_job) is not None,
          f"repeat={m_rep.group(1) if m_rep else None}")
    check("nightly-live-local runs --harnesses manvi,aider with --schedule rotate and --transcripts",
          "--harnesses manvi,aider" in nightly_job
          and "--schedule rotate" in nightly_job
          and "--transcripts" in nightly_job)
    check("nightly-live-local runs bench/compare.py --fail-on-regression without --no-coverage-audit",
          "bench/compare.py" in nightly_job
          and "--fail-on-regression" in nightly_job
          and "bench/baselines/ci-live/" in nightly_job
          and "--no-coverage-audit" not in nightly_job)
    check("nightly-live-local uploads summary JSON and transcripts as artifacts",
          "actions/upload-artifact@" in nightly_job and "transcripts" in nightly_job)

    # Manual hosted/paid job contract
    manual_job = jobs.get("hosted-or-paid-manual", "")
    check("hosted-or-paid-manual job exists", bool(manual_job), f"jobs={sorted(jobs)}")
    check("hosted-or-paid-manual is gated on workflow_dispatch AND approve_paid_spend == true",
          "github.event_name == 'workflow_dispatch'" in manual_job
          and "inputs.approve_paid_spend == true" in manual_job)
    check("hosted-or-paid-manual checks required secrets before running",
          "secrets.GEMINI_API_KEY" in manual_job
          and "secrets.ANTHROPIC_API_KEY" in manual_job
          and "secrets.XAI_API_KEY" in manual_job
          and "secrets.OPENAI_API_KEY" in manual_job)

    # Committed live baseline invariants
    check("bench/baselines/ci-live/local-live-baseline.json exists",
          os.path.isfile(LIVE_BASELINE_JSON), LIVE_BASELINE_JSON)
    check("bench/baselines/ci-live/manifest.json exists",
          os.path.isfile(LIVE_MANIFEST_JSON), LIVE_MANIFEST_JSON)
    if os.path.isfile(LIVE_BASELINE_JSON) and os.path.isfile(LIVE_MANIFEST_JSON):
        live = json.load(open(LIVE_BASELINE_JSON, encoding="utf-8"))
        manifest = json.load(open(LIVE_MANIFEST_JSON, encoding="utf-8"))
        cov = live.get("coverage") or {}
        check("ci-live baseline was generated without --no-coverage-audit",
              cov.get("reason") != "--no-coverage-audit was passed", str(cov))
        cells = live.get("cells") or {}
        check("ci-live baseline includes both manvi and aider cells with >= 3 repeats",
              len(cells) >= 2
              and any(k.endswith("|manvi") for k in cells)
              and any("aider" in k for k in cells)
              and all((c.get("n_repeats") or 0) >= 3 for c in cells.values()),
              str(list(cells.keys())))
        cell_metrics = live.get("cell_metrics") or {}
        manvi_key = next((k for k in cell_metrics if k.endswith("|manvi")), "")
        manvi_wall = ((cell_metrics.get(manvi_key) or {}).get("wall_s") or {})
        check("ci-live baseline has non-degenerate non-zero wall_s measurements",
              (manvi_wall.get("mean") or 0.0) > 0.0
              and (manvi_wall.get("hi") or 0.0) > (manvi_wall.get("lo") or 0.0),
              str(manvi_wall))
        provs = live.get("provenance") or {}
        check("ci-live baseline records loopback local llama.cpp provenance",
              bool(provs) and all(
                  (p.get("protocol") or {}).get("local_runtime") == "llama.cpp"
                  and (p.get("protocol") or {}).get("local_base_url_class") == "loopback"
                  for p in provs.values()
              ),
              str(provs))
        check("ci-live manifest states provenance and noise_floor",
              bool(manifest.get("llama_cpp_version"))
              and bool(manifest.get("model_sha256"))
              and isinstance(manifest.get("noise_floor"), dict)
              and (manifest.get("repeat_count") or 0) >= 3,
              str(manifest))

    # Every compare.py --baseline invocation in nightly-live-local must either
    # explicitly pass --allow-zero-pass-baseline (for 0.0% wire probes) OR use a
    # committed baseline with mean > max_drop and non-skipped coverage audit.
    compare_invocations = re.findall(
        r"python3\s+bench/compare\.py(?:[^\n]*\\\n)*[^\n]*", nightly_job
    )
    check("nightly-live-local invokes bench/compare.py with --baseline at least twice (wire probe + solvable tier)",
          len(compare_invocations) >= 2, f"found {len(compare_invocations)}")
    has_active_solvable_gate = False
    for idx, cmd in enumerate(compare_invocations):
        m_base = re.search(r"--baseline\s+(\S+)", cmd)
        m_drop = re.search(r"--max-drop\s+([0-9.]+)", cmd)
        if not m_base:
            continue
        base_rel = m_base.group(1).strip("'\"")
        base_abs = os.path.join(REPO_ROOT, base_rel)
        max_drop = float(m_drop.group(1)) if m_drop else 0.0
        wire_opt_in = "--allow-zero-pass-baseline" in cmd
        check(f"nightly compare.py[{idx}] baseline file exists ({base_rel})",
              os.path.isfile(base_abs), base_abs)
        if not os.path.isfile(base_abs):
            continue
        bdoc = json.load(open(base_abs, encoding="utf-8"))
        bcells = bdoc.get("cells") or {}
        bcov = bdoc.get("coverage") or {}
        min_mean = min((c.get("mean") for c in bcells.values() if isinstance(c.get("mean"), (int, float))), default=0.0)
        cov_active = bcov.get("skipped") is not True and bcov.get("measured") is not None
        if wire_opt_in:
            check(f"nightly compare.py[{idx}] explicitly opts into --allow-zero-pass-baseline for wire probe ({base_rel})",
                  True)
        else:
            check(f"nightly compare.py[{idx}] ({base_rel}) has mean > max_drop ({max_drop}) and coverage.skipped == false",
                  min_mean > max_drop and cov_active,
                  f"min_mean={min_mean} max_drop={max_drop} coverage={bcov}")
            if min_mean > max_drop and cov_active:
                has_active_solvable_gate = True
    check("nightly-live-local includes an active pass-rate regression gate (without --allow-zero-pass-baseline)",
          has_active_solvable_gate)

    # Solvable CPU live baseline file and manifest entry invariants
    solvable_json = os.path.join(LIVE_BASELINE_DIR, "local-solvable-baseline.json")
    check("bench/baselines/ci-live/local-solvable-baseline.json exists",
          os.path.isfile(solvable_json), solvable_json)
    if os.path.isfile(solvable_json) and os.path.isfile(LIVE_MANIFEST_JSON):
        solv = json.load(open(solvable_json, encoding="utf-8"))
        manifest = json.load(open(LIVE_MANIFEST_JSON, encoding="utf-8"))
        scells = solv.get("cells") or {}
        scov = solv.get("coverage") or {}
        smean = min((c.get("mean") for c in scells.values() if isinstance(c.get("mean"), (int, float))), default=0.0)
        check("local-solvable-baseline.json achieves base_mean > 0.15 and coverage.skipped == false",
              bool(scells) and smean > 0.15 and scov.get("skipped") is not True and scov.get("measured") is not None,
              f"smean={smean} coverage={scov}")
        sprovs = solv.get("provenance") or {}
        check("local-solvable-baseline.json records loopback local llama.cpp provenance",
              bool(sprovs) and all(
                  (p.get("protocol") or {}).get("local_runtime") == "llama.cpp"
                  and (p.get("protocol") or {}).get("local_base_url_class") == "loopback"
                  for p in sprovs.values()
              ),
              str(sprovs))
        stier = manifest.get("solvable_tier") or {}
        check("ci-live manifest.json documents solvable_tier pointing to local-solvable-baseline.json",
              stier.get("report_file") == "local-solvable-baseline.json"
              and (stier.get("measured_pass_rate") or 0.0) > 0.15
              and stier.get("coverage_audit_skipped") is False,
              str(stier))


def main():
    test_replay_fixture_and_baseline_coverage()
    test_synthetic_regression_gate()
    test_workflow_and_live_baseline_guardrails()
    print(f"\n{PASSED} passed, {FAILED} failed")
    if FAILED:
        sys.exit(1)


if __name__ == "__main__":
    main()
