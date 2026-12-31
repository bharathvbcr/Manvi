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
LIVE_V4_DIR = os.path.join(LIVE_BASELINE_DIR, "v4")
LIVE_BASELINE_JSON = os.path.join(LIVE_V4_DIR, "local-live-baseline.json")
LIVE_MANVI_BASELINE_JSON = os.path.join(LIVE_V4_DIR, "local-live-manvi-baseline.json")
LIVE_SOLVABLE_BASELINE_JSON = os.path.join(LIVE_V4_DIR, "local-solvable-baseline.json")
LIVE_MANIFEST_JSON = os.path.join(LIVE_BASELINE_DIR, "manifest.json")
SOLVABLE_TASKS_V2_DIR = os.path.join(HERE, "ci", "solvable-tasks-v2")
EXPECTED_ENV_NODE = "gha-ubuntu-latest-cpu"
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
             "--gate-profile", "replay",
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

        # 4. --wire-probe-only cannot be combined with --max-drop (exit 2)
        env["MH_RESULTS"] = cand_ok
        r_wire_bad = subprocess.run(
            [sys.executable, os.path.join(HERE, "compare.py"),
             "--tag", "cand", "--baseline", base_json,
             "--wire-probe-only", "--max-drop", "0.15",
             "--fail-on-regression", "--no-coverage-audit"],
            capture_output=True, text=True, env=env, timeout=60,
        )
        check("--wire-probe-only combined with --max-drop exits 2",
              r_wire_bad.returncode == 2, f"rc={r_wire_bad.returncode} stderr={r_wire_bad.stderr}")

        # 5. --wire-probe-only ignores pass-rate drop while still failing on tool_errors regression
        env["MH_RESULTS"] = cand_drop
        wire_drop_out = os.path.join(tmp, "wire_drop.json")
        r_wire_drop = subprocess.run(
            [sys.executable, os.path.join(HERE, "compare.py"),
             "--tag", "cand", "--baseline", base_json,
             "--wire-probe-only", "--max-tool-errors-increase", "0.0",
             "--fail-on-regression", "--no-coverage-audit",
             "--json-out", wire_drop_out],
            capture_output=True, text=True, env=env, timeout=60,
        )
        check("--wire-probe-only allows pass-rate drop when resource metrics pass",
              r_wire_drop.returncode == 0, f"rc={r_wire_drop.returncode} stderr={r_wire_drop.stderr}")

        env["MH_RESULTS"] = cand_err
        r_wire_err = subprocess.run(
            [sys.executable, os.path.join(HERE, "compare.py"),
             "--tag", "cand", "--baseline", base_json,
             "--wire-probe-only", "--max-tool-errors-increase", "0.0",
             "--fail-on-regression", "--no-coverage-audit"],
            capture_output=True, text=True, env=env, timeout=60,
        )
        check("--wire-probe-only still fails closed on tool_errors regression",
              r_wire_err.returncode != 0, f"rc={r_wire_err.returncode}")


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
    check("nightly-live-local runs in explicit --wire-probe-only mode without misleading --max-drop",
          "--wire-probe-only" in nightly_job
          and "--max-drop" not in nightly_job)
    check("nightly-live-local omits --allow-partial-cells, --allow-dropped-cells, and --allow-drift",
          "--allow-partial-cells" not in nightly_job
          and "--allow-dropped-cells" not in nightly_job
          and "--allow-drift" not in nightly_job)
    check("nightly-live-local passes --env-node gha-ubuntu-latest-cpu",
          f"--env-node {EXPECTED_ENV_NODE}" in nightly_job)
    nightly_baselines = re.findall(r"--baseline\s+(\S+)", nightly_job)
    check("nightly-live-local points first gate to v4/local-live-baseline.json and second gate to v4/local-live-manvi-baseline.json",
          nightly_baselines == [
              "bench/baselines/ci-live/v4/local-live-baseline.json",
              "bench/baselines/ci-live/v4/local-live-manvi-baseline.json",
          ],
          f"baselines={nightly_baselines}")
    check("nightly-live-local uploads summary JSON and transcripts as artifacts",
          "actions/upload-artifact@" in nightly_job and "transcripts" in nightly_job)

    # What the scheduled jobs run by name must be installed before they run it.
    for job_name in ("nightly-live-local", "nightly-live-solvable"):
        before_bench = jobs.get(job_name, "").partition("go run ./cmd/manvibench")[0]
        fetch_idx = before_bench.find("bash scripts/fetch-modules.sh")
        build = re.search(
            r"\(cd \.\./DevCouncil/rust && cargo \"\+\$RUST_TOOLCHAIN\" build --locked "
            r"-p dc-store --bin dcstore ", before_bench)
        check(f"{job_name} builds dcstore from the pinned checkout with the pinned toolchain",
              build is not None
              and 0 <= fetch_idx < build.start()
              and ". scripts/tool-versions.env" in before_bench[:build.start()],
              "expected a dcstore build after fetch-modules.sh and before manvibench")
        check(f"{job_name} puts dcstore on PATH before running manvibench",
              '"$RUNNER_TEMP/bin/dcstore"' in before_bench
              and 'echo "$RUNNER_TEMP/bin" >> "$GITHUB_PATH"' in before_bench)
    m_py = re.search(r'AIDER_PYTHON_VERSION:\s*"3\.(\d+)"', nightly_job)
    check("nightly-live-local builds the aider venv with a Python aider-chat 0.86.1 supports (>=3.10,<3.13)",
          'AIDER_CHAT_VERSION: "0.86.1"' in nightly_job
          and m_py is not None and 10 <= int(m_py.group(1)) < 13
          and '"$aider_python" -m venv "$RUNNER_TEMP/aider-venv"' in nightly_job
          and re.search(r"(?m)^\s*python3 -m venv", nightly_job) is None)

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
    check("hosted-or-paid-manual rejects codex when run_hosted_provider=none instead of falling back to gemini",
          'provider="gemini"' not in manual_job
          and re.search(r"codex\).*?\"\$PROVIDER\"\s*=\s*\"none\".*?exit\s+1", manual_job, re.S) is not None,
          "expected explicit rejection of codex with run_hosted_provider=none and no gemini fallback")
    manvibench_idx = manual_job.find("go run ./cmd/manvibench")
    claude_bin_idx = manual_job.find("MANVIBENCH_CLAUDE_BIN")
    codex_bin_idx = manual_job.find("MANVIBENCH_CODEX_BIN")
    check("hosted-or-paid-manual verifies claude and codex CLI binaries before running manvibench",
          manvibench_idx > 0
          and 0 <= claude_bin_idx < manvibench_idx
          and 0 <= codex_bin_idx < manvibench_idx,
          f"claude_idx={claude_bin_idx} codex_idx={codex_bin_idx} manvibench_idx={manvibench_idx}")

    # Committed live baseline invariants (legacy frozen files preserved + active v4 files)
    for frozen_name in ("local-live-baseline.json", "local-live-manvi-baseline.json", "local-solvable-baseline.json"):
        check(f"legacy frozen baseline bench/baselines/ci-live/{frozen_name} remains present",
              os.path.isfile(os.path.join(LIVE_BASELINE_DIR, frozen_name)))
    check("bench/baselines/ci-live/v4/local-live-baseline.json exists",
          os.path.isfile(LIVE_BASELINE_JSON), LIVE_BASELINE_JSON)
    check("bench/baselines/ci-live/v4/local-live-manvi-baseline.json exists",
          os.path.isfile(LIVE_MANVI_BASELINE_JSON), LIVE_MANVI_BASELINE_JSON)
    check("bench/baselines/ci-live/manifest.json exists",
          os.path.isfile(LIVE_MANIFEST_JSON), LIVE_MANIFEST_JSON)
    if os.path.isfile(LIVE_BASELINE_JSON) and os.path.isfile(LIVE_MANIFEST_JSON):
        live = json.load(open(LIVE_BASELINE_JSON, encoding="utf-8"))
        manifest = json.load(open(LIVE_MANIFEST_JSON, encoding="utf-8"))
        cov = live.get("coverage") or {}
        check("ci-live v4 baseline was generated without --no-coverage-audit",
              cov.get("reason") != "--no-coverage-audit was passed", str(cov))
        cells = live.get("cells") or {}
        check("ci-live v4 baseline includes both manvi and aider cells with >= 3 repeats",
              len(cells) >= 2
              and any(k.endswith("|manvi") for k in cells)
              and any("aider" in k for k in cells)
              and all((c.get("n_repeats") or 0) >= 3 for c in cells.values()),
              str(list(cells.keys())))
        cell_metrics = live.get("cell_metrics") or {}
        manvi_key = next((k for k in cell_metrics if k.endswith("|manvi")), "")
        manvi_wall = ((cell_metrics.get(manvi_key) or {}).get("wall_s") or {})
        check("ci-live v4 baseline has non-degenerate non-zero wall_s measurements",
              (manvi_wall.get("mean") or 0.0) > 0.0
              and (manvi_wall.get("hi") or 0.0) > (manvi_wall.get("lo") or 0.0),
              str(manvi_wall))
        provs = live.get("provenance") or {}
        check("ci-live v4 baseline records schema v4, loopback llama.cpp, and env_node gha-ubuntu-latest-cpu",
              bool(provs) and all(
                  (p.get("protocol") or {}).get("protocol_schema_version") == 4
                  and (p.get("protocol") or {}).get("local_runtime") == "llama.cpp"
                  and (p.get("protocol") or {}).get("local_base_url_class") == "loopback"
                  and (p.get("protocol") or {}).get("env_node") == EXPECTED_ENV_NODE
                  and bool((p.get("protocol") or {}).get("task_set_digest"))
                  and (p.get("protocol") or {}).get("repeat_count") == 3
                  for p in provs.values()
              ),
              str(provs))
        check("ci-live manifest states provenance, env_node, and noise_floor",
              bool(manifest.get("llama_cpp_version"))
              and bool(manifest.get("model_sha256"))
              and manifest.get("env_node") == EXPECTED_ENV_NODE
              and isinstance(manifest.get("noise_floor"), dict)
              and (manifest.get("repeat_count") or 0) >= 3,
              str(manifest))
        check("ci-live manifest records v4/local-live-baseline.json and v4/local-live-manvi-baseline.json",
              manifest.get("report_file") == "v4/local-live-baseline.json"
              and manifest.get("manvi_report_file") == "v4/local-live-manvi-baseline.json",
              f"report_file={manifest.get('report_file')!r} manvi_report_file={manifest.get('manvi_report_file')!r}")
        if os.path.isfile(LIVE_MANVI_BASELINE_JSON):
            manvi_base = json.load(open(LIVE_MANVI_BASELINE_JSON, encoding="utf-8"))
            check("v4/local-live-manvi-baseline.json defines only the manvi cell",
                  list((manvi_base.get("cells") or {}).keys()) == [manvi_key],
                  f"cells={list((manvi_base.get('cells') or {}).keys())}")
            check("v4/local-live-manvi-baseline.json matches v4/local-live-baseline.json for all manvi sections",
                  (manvi_base.get("cells") or {}).get(manvi_key) == cells.get(manvi_key)
                  and (manvi_base.get("per_task") or {}).get(manvi_key) == (live.get("per_task") or {}).get(manvi_key)
                  and (manvi_base.get("stops") or {}).get(manvi_key) == (live.get("stops") or {}).get(manvi_key)
                  and (manvi_base.get("provenance") or {}).get(manvi_key) == provs.get(manvi_key)
                  and (manvi_base.get("cell_metrics") or {}).get(manvi_key) == cell_metrics.get(manvi_key)
                  and ((manvi_base.get("sensitivity") or {}).get("cells") or {}).get(manvi_key)
                  == ((live.get("sensitivity") or {}).get("cells") or {}).get(manvi_key)
                  and (manvi_base.get("degenerate_intervals") or {}).get(f"cells:{manvi_key}")
                  == (live.get("degenerate_intervals") or {}).get(f"cells:{manvi_key}")
                  and manvi_base.get("reference_config") == live.get("reference_config"),
                  "v4 manvi baseline drifted from v4/local-live-baseline.json")


def test_nightly_gate_commands_execute():
    print("nightly compare.py --fail-on-regression gate execution")
    if not (os.path.isfile(NIGHTLY_WORKFLOW) and os.path.isfile(LIVE_BASELINE_JSON)):
        check("nightly workflow and live baseline present for execution test", False)
        return

    wf = _strip_yaml_comments(open(NIGHTLY_WORKFLOW, encoding="utf-8").read())
    nightly_job = _split_jobs(wf).get("nightly-live-local", "")
    baselines = re.findall(r"--baseline\s+(\S+)", nightly_job)
    check("nightly-live-local defines two compare.py baseline invocations",
          len(baselines) == 2, f"baselines={baselines}")
    if len(baselines) != 2:
        return

    live = json.load(open(LIVE_BASELINE_JSON, encoding="utf-8"))
    model = "qwen2.5-0.5b-instruct"
    manvi_key = f"{model}|manvi"
    aider_key = f"{model}|aider"
    sys.path.insert(0, HERE)
    from mh.gate import evaluate_regression_gate
    from mh.pool import PROTOCOL_SCHEMA_VERSION, protocol_drift, task_set_digest
    tasks = ["classfix", "parser"]
    manvi_proto = dict(((live.get("provenance") or {}).get(manvi_key) or {}).get("protocol") or {})
    aider_proto = dict(((live.get("provenance") or {}).get(aider_key) or {}).get("protocol") or {})
    # Simulate an ephemeral GitHub Actions ubuntu-latest runner hostname in
    # env_client_node while keeping env_node stamped to gha-ubuntu-latest-cpu.
    for proto in (manvi_proto, aider_proto):
        proto["env_client_node"] = "fv-az1234-567"
    check("v4 live baseline protocol matches simulated ephemeral GHA runner without patching",
          protocol_drift(((live.get("provenance") or {}).get(manvi_key) or {}).get("protocol"), manvi_proto) == []
          and protocol_drift(((live.get("provenance") or {}).get(aider_key) or {}).get("protocol"), aider_proto) == [],
          f"manvi_drift={protocol_drift(((live.get('provenance') or {}).get(manvi_key) or {}).get('protocol'), manvi_proto)}")
    check("v4 live baseline still fails closed on mismatched env_node (host-level pooling guard)",
          protocol_drift(
              ((live.get("provenance") or {}).get(manvi_key) or {}).get("protocol"),
              dict(manvi_proto, env_node="fv-az1234-567"),
          ) == ["env_node"])

    manvi_rows = []
    aider_rows = []
    for rep in range(3):
        for task in tasks:
            manvi_rows.append({
                "task": task,
                "rep": rep,
                "seed": rep,
                "passed": False,
                "steps": 2,
                "tool_calls": 2,
                "tool_errors": 0,
                "prompt_tokens": 4200,
                "output_tokens": 60,
                "wall_s": 20.0,
                "stop_reason": "end_turn",
            })
            aider_rows.append({
                "task": task,
                "rep": rep,
                "seed": rep,
                "passed": False,
                "steps": 1,
                "tool_calls": 0,
                "tool_errors": 0,
                "prompt_tokens": None,
                "output_tokens": None,
                "wall_s": 6.5,
                "stop_reason": "end_turn",
            })

    def _make_live_summary(config_name, rows, protocol):
        return {
            "model": model,
            "config": {"name": config_name},
            "tag": "nightly-live",
            "n": len(rows),
            "passed": 0,
            "pass_rate": 0.0,
            "wall_s": sum(r["wall_s"] for r in rows),
            "prompt_tokens": sum(r["prompt_tokens"] for r in rows) if all(r["prompt_tokens"] is not None for r in rows) else None,
            "output_tokens": sum(r["output_tokens"] for r in rows) if all(r["output_tokens"] is not None for r in rows) else None,
            "tool_errors": sum(r["tool_errors"] for r in rows),
            "protocol": protocol,
            "rows": rows,
        }

    with tempfile.TemporaryDirectory(prefix="nightly-gate-exec-") as tmp:
        res_dir = os.path.join(tmp, "results")
        manvi_dir = os.path.join(res_dir, f"{model}__manvi__manvi__nightly-live")
        aider_dir = os.path.join(res_dir, f"{model}__manvi__aider__nightly-live")
        os.makedirs(manvi_dir, exist_ok=True)
        os.makedirs(aider_dir, exist_ok=True)
        with open(os.path.join(manvi_dir, "summary.json"), "w", encoding="utf-8") as f:
            json.dump(_make_live_summary("manvi", manvi_rows, manvi_proto), f)
        with open(os.path.join(aider_dir, "summary.json"), "w", encoding="utf-8") as f:
            json.dump(_make_live_summary("aider", aider_rows, aider_proto), f)

        env = os.environ.copy()
        env["MH_RESULTS"] = res_dir

        # 1. Multi-harness nightly gate (manvi + aider)
        out1 = os.path.join(tmp, "nightly-live-report.json")
        b1 = os.path.join(REPO_ROOT, baselines[0])
        r1 = subprocess.run(
            [sys.executable, os.path.join(HERE, "compare.py"),
             "--tag", "nightly-live",
             "--reference-config", "manvi",
             "--baseline", b1,
             "--wire-probe-only",
             "--max-wall-s-increase", "1.0",
             "--max-wall-s-abs", "30.0",
             "--max-tool-errors-increase", "0.5",
             "--fail-on-regression",
             "--json-out", out1],
            capture_output=True, text=True, env=env, timeout=60,
        )
        check("nightly multi-harness compare.py gate passes against workflow baseline[0]",
              r1.returncode == 0, f"rc={r1.returncode} stderr={r1.stderr.strip()}")

        # 2. Manvi-only nightly gate (token & decoding budget)
        out2 = os.path.join(tmp, "nightly-live-manvi-gate.json")
        b2 = os.path.join(REPO_ROOT, baselines[1])
        r2 = subprocess.run(
            [sys.executable, os.path.join(HERE, "compare.py"),
             f"{model}__manvi__manvi__nightly-live",
             "--tag", "nightly-live",
             "--reference-config", "manvi",
             "--baseline", b2,
             "--wire-probe-only",
             "--max-prompt-tokens-increase", "0.50",
             "--max-output-tokens-increase", "0.50",
             "--max-wall-s-increase", "1.0",
             "--max-wall-s-abs", "30.0",
             "--max-tool-errors-increase", "0.5",
             "--max-malformed-rate-increase", "0.25",
             "--fail-on-regression",
             "--json-out", out2],
            capture_output=True, text=True, env=env, timeout=60,
        )
        gate2_reasons = []
        if os.path.isfile(out2):
            gate2_reasons = (json.load(open(out2, encoding="utf-8")).get("regression_gate") or {}).get("failure_reasons") or []
        check("nightly manvi-only compare.py gate passes against workflow baseline[1]",
              r2.returncode == 0, f"rc={r2.returncode} reasons={gate2_reasons} stderr={r2.stderr.strip()}")

        # 3. Fail-closed check: prompt-token regression still trips the Manvi gate
        reg_dir = os.path.join(tmp, "results_reg")
        reg_manvi_dir = os.path.join(reg_dir, f"{model}__manvi__manvi__nightly-live")
        os.makedirs(reg_manvi_dir, exist_ok=True)
        reg_rows = [dict(r, prompt_tokens=10000) for r in manvi_rows]
        with open(os.path.join(reg_manvi_dir, "summary.json"), "w", encoding="utf-8") as f:
            json.dump(_make_live_summary("manvi", reg_rows, manvi_proto), f)
        env_reg = os.environ.copy()
        env_reg["MH_RESULTS"] = reg_dir
        out_reg = os.path.join(tmp, "nightly-live-manvi-reg.json")
        r_reg = subprocess.run(
            [sys.executable, os.path.join(HERE, "compare.py"),
             f"{model}__manvi__manvi__nightly-live",
             "--tag", "nightly-live",
             "--reference-config", "manvi",
             "--baseline", b2,
             "--wire-probe-only",
             "--max-prompt-tokens-increase", "0.50",
             "--max-output-tokens-increase", "0.50",
             "--max-wall-s-increase", "1.0",
             "--max-wall-s-abs", "30.0",
             "--max-tool-errors-increase", "0.5",
             "--max-malformed-rate-increase", "0.25",
             "--fail-on-regression",
             "--json-out", out_reg],
            capture_output=True, text=True, env=env_reg, timeout=60,
        )
        reg_reasons = []
        if os.path.isfile(out_reg):
            reg_reasons = (json.load(open(out_reg, encoding="utf-8")).get("regression_gate") or {}).get("failure_reasons") or []
        check("nightly manvi-only gate still fails closed on prompt-token regression",
              r_reg.returncode != 0 and "metric_regression" in reg_reasons,
              f"rc={r_reg.returncode} reasons={reg_reasons}")

        # 4. Fail-closed check: mismatched env_node trips protocol_drift on live gate
        drift_dir = os.path.join(tmp, "results_drift")
        drift_manvi_dir = os.path.join(drift_dir, f"{model}__manvi__manvi__nightly-live")
        os.makedirs(drift_manvi_dir, exist_ok=True)
        with open(os.path.join(drift_manvi_dir, "summary.json"), "w", encoding="utf-8") as f:
            json.dump(_make_live_summary("manvi", manvi_rows, dict(manvi_proto, env_node="ephemeral-vm-01")), f)
        env_drift = os.environ.copy()
        env_drift["MH_RESULTS"] = drift_dir
        out_drift = os.path.join(tmp, "nightly-live-manvi-drift.json")
        r_drift = subprocess.run(
            [sys.executable, os.path.join(HERE, "compare.py"),
             f"{model}__manvi__manvi__nightly-live",
             "--tag", "nightly-live",
             "--reference-config", "manvi",
             "--baseline", b2,
             "--wire-probe-only",
             "--max-prompt-tokens-increase", "0.50",
             "--max-output-tokens-increase", "0.50",
             "--max-wall-s-increase", "1.0",
             "--max-wall-s-abs", "30.0",
             "--max-tool-errors-increase", "0.5",
             "--max-malformed-rate-increase", "0.25",
             "--fail-on-regression",
             "--json-out", out_drift],
            capture_output=True, text=True, env=env_drift, timeout=60,
        )
        drift_reasons = []
        if os.path.isfile(out_drift):
            drift_reasons = (json.load(open(out_drift, encoding="utf-8")).get("regression_gate") or {}).get("failure_reasons") or []
        check("nightly manvi-only gate fails closed on env_node protocol drift",
              r_drift.returncode != 0 and "protocol_drift" in drift_reasons,
              f"rc={r_drift.returncode} reasons={drift_reasons}")

    # Every compare.py --baseline invocation across nightly-live-local and
    # nightly-live-solvable must either explicitly pass --wire-probe-only /
    # --allow-zero-pass-baseline (for 0.0% wire probes) OR use a committed
    # baseline with mean > max_drop and non-skipped coverage audit.
    wf_stripped = _strip_yaml_comments(open(NIGHTLY_WORKFLOW, encoding="utf-8").read())
    jobs = _split_jobs(wf_stripped)
    paid_pattern = re.compile(
        r"--provider\s+(?:gemini|anthropic|xai)\b|--harnesses\s+[^\n]*\b(?:claude|codex)\b|"
        r"GEMINI_API_KEY|ANTHROPIC_API_KEY|XAI_API_KEY|OPENAI_API_KEY"
    )
    solvable_job = jobs.get("nightly-live-solvable", "")
    check("nightly-live-solvable job exists", bool(solvable_job), f"jobs={sorted(jobs)}")
    check("nightly-live-solvable job references no paid providers, paid competitors, or API key secrets",
          paid_pattern.search(solvable_job) is None, "found paid reference in nightly-live-solvable")
    check("nightly-live-solvable omits --allow-drift, --no-coverage-audit, --wire-probe-only, and --allow-zero-pass-baseline",
          "--allow-drift" not in solvable_job
          and "--no-coverage-audit" not in solvable_job
          and "--wire-probe-only" not in solvable_job
          and "--allow-zero-pass-baseline" not in solvable_job)
    check("nightly-live-solvable uses solvable-tasks-v2, --repeat 5, and --env-node gha-ubuntu-latest-cpu",
          "bench/ci/solvable-tasks-v2" in solvable_job
          and "--repeat 5" in solvable_job
          and f"--env-node {EXPECTED_ENV_NODE}" in solvable_job
          and "bench/baselines/ci-live/v4/local-solvable-baseline.json" in solvable_job)

    # Harness-neutrality invariants on bench/ci/solvable-tasks-v2/
    v2_tasks = sorted(
        d for d in os.listdir(SOLVABLE_TASKS_V2_DIR)
        if os.path.isdir(os.path.join(SOLVABLE_TASKS_V2_DIR, d))
        and os.path.isfile(os.path.join(SOLVABLE_TASKS_V2_DIR, d, "task.json"))
    ) if os.path.isdir(SOLVABLE_TASKS_V2_DIR) else []
    check("bench/ci/solvable-tasks-v2 defines >= 4 tasks", len(v2_tasks) >= 4, f"tasks={v2_tasks}")
    non_neutral = []
    for tname in v2_tasks:
        tmd_path = os.path.join(SOLVABLE_TASKS_V2_DIR, tname, "TASK.md")
        tmd = open(tmd_path, encoding="utf-8").read() if os.path.isfile(tmd_path) else ""
        if "devcouncil_write_file" in tmd or "```python" in tmd:
            non_neutral.append(tname)
    check("bench/ci/solvable-tasks-v2 prompts are harness-neutral (no devcouncil_write_file or hardcoded code)",
          bool(v2_tasks) and not non_neutral, f"non_neutral={non_neutral}")

    compare_invocations = re.findall(
        r"python3\s+bench/compare\.py(?:[^\n]*\\\n)*[^\n]*",
        nightly_job + "\n" + solvable_job,
    )
    check("nightly jobs invoke bench/compare.py with --baseline at least three times (2 wire probes + solvable tier)",
          len(compare_invocations) >= 3, f"found {len(compare_invocations)}")
    has_active_solvable_gate = False
    for idx, cmd in enumerate(compare_invocations):
        m_base = re.search(r"--baseline\s+(\S+)", cmd)
        m_drop = re.search(r"--max-drop\s+([0-9.]+)", cmd)
        if not m_base:
            continue
        base_rel = m_base.group(1).strip("'\"")
        base_abs = os.path.join(REPO_ROOT, base_rel)
        max_drop = float(m_drop.group(1)) if m_drop else 0.0
        wire_opt_in = ("--wire-probe-only" in cmd) or ("--allow-zero-pass-baseline" in cmd)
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
            check(f"nightly compare.py[{idx}] explicitly opts into wire-probe mode ({base_rel})",
                  True)
        else:
            check(f"nightly compare.py[{idx}] ({base_rel}) has mean > max_drop ({max_drop}) and coverage.skipped == false",
                  min_mean > max_drop and cov_active,
                  f"min_mean={min_mean} max_drop={max_drop} coverage={bcov}")
            if min_mean > max_drop and cov_active:
                has_active_solvable_gate = True
    check("nightly workflow includes an active pass-rate regression gate (without --wire-probe-only / --allow-zero-pass-baseline)",
          has_active_solvable_gate)

    # Solvable CPU live v4 baseline file, manifest entry, protocol_drift, and
    # strict stochastic evaluate_regression_gate invariants across all active v4 baselines.
    check("bench/baselines/ci-live/v4/local-solvable-baseline.json exists",
          os.path.isfile(LIVE_SOLVABLE_BASELINE_JSON), LIVE_SOLVABLE_BASELINE_JSON)
    if os.path.isfile(LIVE_SOLVABLE_BASELINE_JSON) and os.path.isfile(LIVE_MANIFEST_JSON):
        solv = json.load(open(LIVE_SOLVABLE_BASELINE_JSON, encoding="utf-8"))
        manifest = json.load(open(LIVE_MANIFEST_JSON, encoding="utf-8"))
        scells = solv.get("cells") or {}
        scov = solv.get("coverage") or {}
        smean = min((c.get("mean") for c in scells.values() if isinstance(c.get("mean"), (int, float))), default=0.0)
        check("v4/local-solvable-baseline.json achieves base_mean > 0.15, non-empty variance (no degenerate_intervals), and coverage.skipped == false",
              bool(scells)
              and smean > 0.15
              and not (solv.get("degenerate_intervals") or {})
              and scov.get("skipped") is not True
              and scov.get("measured") is not None
              and (scov.get("zero_width_fraction") or 1.0) < 0.05,
              f"smean={smean} degenerate={solv.get('degenerate_intervals')} coverage={scov}")
        sprovs = solv.get("provenance") or {}
        check("v4/local-solvable-baseline.json records schema v4, loopback llama.cpp, repeat_count=5, and env_node gha-ubuntu-latest-cpu",
              bool(sprovs) and all(
                  (p.get("protocol") or {}).get("protocol_schema_version") == PROTOCOL_SCHEMA_VERSION
                  and (p.get("protocol") or {}).get("local_runtime") == "llama.cpp"
                  and (p.get("protocol") or {}).get("local_base_url_class") == "loopback"
                  and (p.get("protocol") or {}).get("env_node") == EXPECTED_ENV_NODE
                  and (p.get("protocol") or {}).get("repeat_count") == 5
                  and (p.get("protocol") or {}).get("task_set_digest") == task_set_digest(v2_tasks)
                  for p in sprovs.values()
              ),
              str(sprovs))
        stier = manifest.get("solvable_tier") or {}
        check("ci-live manifest.json documents solvable_tier pointing to v4/local-solvable-baseline.json and solvable-tasks-v2",
              stier.get("report_file") == "v4/local-solvable-baseline.json"
              and stier.get("tasks_dir") == "bench/ci/solvable-tasks-v2"
              and stier.get("repeat_count") == 5
              and stier.get("env_node") == EXPECTED_ENV_NODE
              and (stier.get("measured_pass_rate") or 0.0) > 0.15
              and stier.get("coverage_audit_skipped") is False,
              str(stier))

        # Direct evaluate_regression_gate checks under default stochastic profile
        # across all active v4 workflow baselines.
        solv_cand_ok = json.loads(json.dumps(solv))
        solv_cand_ok["provenance"][manvi_key]["protocol"]["env_client_node"] = "fv-az9876-321"
        gate_solv_ok = evaluate_regression_gate(
            solv_cand_ok, solv, max_drop=0.15, gate_profile="stochastic",
        )
        check("evaluate_regression_gate(stochastic) passes on v4/local-solvable-baseline.json with ephemeral env_client_node",
              gate_solv_ok.get("passed") is True and not gate_solv_ok.get("failure_reasons"),
              str(gate_solv_ok))

        solv_cand_drop = json.loads(json.dumps(solv_cand_ok))
        solv_cand_drop["cells"][manvi_key]["mean"] = 0.20
        solv_cand_drop["cells"][manvi_key]["lo"] = 0.0
        solv_cand_drop["cells"][manvi_key]["hi"] = 0.40
        solv_cand_drop["cells"][manvi_key]["rates"] = {"0": 0.25, "1": 0.25, "2": 0.25, "3": 0.25, "4": 0.0}
        gate_solv_drop = evaluate_regression_gate(
            solv_cand_drop, solv, max_drop=0.15, gate_profile="stochastic",
        )
        check("evaluate_regression_gate(stochastic) fails closed on pass-rate drop > 0.15 on v4/local-solvable-baseline.json",
              gate_solv_drop.get("passed") is False
              and "regression" in (gate_solv_drop.get("failure_reasons") or [])
              and manvi_key in (gate_solv_drop.get("pass_rate_regressed_cells") or []),
              str(gate_solv_drop))

        solv_cand_drift = json.loads(json.dumps(solv_cand_ok))
        solv_cand_drift["provenance"][manvi_key]["protocol"]["env_node"] = "fv-az9876-321"
        gate_solv_drift = evaluate_regression_gate(
            solv_cand_drift, solv, max_drop=0.15, gate_profile="stochastic",
        )
        check("evaluate_regression_gate(stochastic) fails closed on env_node protocol_drift on v4/local-solvable-baseline.json",
              gate_solv_drift.get("passed") is False
              and "protocol_drift" in (gate_solv_drift.get("failure_reasons") or []),
              str(gate_solv_drift))

        # Wire-probe v4 baselines under default stochastic profile with wire_probe_only=True
        for label, bpath in (
            ("v4/local-live-baseline.json", LIVE_BASELINE_JSON),
            ("v4/local-live-manvi-baseline.json", LIVE_MANVI_BASELINE_JSON),
        ):
            bdoc = json.load(open(bpath, encoding="utf-8"))
            cand_ok = json.loads(json.dumps(bdoc))
            for prov in (cand_ok.get("provenance") or {}).values():
                prov["protocol"]["env_client_node"] = "fv-az9876-321"
            g_ok = evaluate_regression_gate(
                cand_ok, bdoc, gate_profile="stochastic", wire_probe_only=True,
            )
            check(f"evaluate_regression_gate(stochastic, wire_probe_only) passes on {label} with ephemeral env_client_node",
                  g_ok.get("passed") is True and not g_ok.get("failure_reasons"),
                  str(g_ok))
            cand_drift = json.loads(json.dumps(cand_ok))
            for prov in (cand_drift.get("provenance") or {}).values():
                prov["protocol"]["env_node"] = "fv-az9876-321"
            g_drift = evaluate_regression_gate(
                cand_drift, bdoc, gate_profile="stochastic", wire_probe_only=True,
            )
            check(f"evaluate_regression_gate(stochastic, wire_probe_only) fails closed on env_node drift on {label}",
                  g_drift.get("passed") is False
                  and "protocol_drift" in (g_drift.get("failure_reasons") or []),
                  str(g_drift))


def main():
    test_replay_fixture_and_baseline_coverage()
    test_synthetic_regression_gate()
    test_workflow_and_live_baseline_guardrails()
    test_nightly_gate_commands_execute()
    print(f"\n{PASSED} passed, {FAILED} failed")
    if FAILED:
        sys.exit(1)


if __name__ == "__main__":
    main()
