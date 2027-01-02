"""Offline unit and end-to-end tests for bench/cloud_study.py (pre-flight
owner-approval gate, hard per-run and cumulative USD budget caps, OS
containment enforcement, dcverify health probe, Study 1/Study 2 separation,
compare.py integration, and preregistered verdict evaluation).

Makes ZERO network or paid cloud API calls.
"""

from __future__ import annotations

import hashlib
import json
import os
import stat
import subprocess
import sys
import tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

import cloud_study  # noqa: E402

PASSED = 0
FAILED = 0


def check(name: str, cond: bool, detail: object = "") -> None:
    global PASSED, FAILED
    if cond:
        PASSED += 1
        print(f"  ok   {name}")
    else:
        FAILED += 1
        print(f"  FAIL {name}  {detail}")


def write_exec(path: Path, content: str) -> Path:
    path.write_text(content, encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)
    return path


def make_fake_dcverify(tmp: Path, healthy: bool = True) -> Path:
    if healthy:
        script = "#!/usr/bin/env bash\necho 'dcverify 0.2.5'\nexit 0\n"
    else:
        script = "#!/usr/bin/env bash\necho 'broken binary' >&2\nexit 1\n"
    return write_exec(tmp / ("dcverify-ok" if healthy else "dcverify-bad"), script)


def make_fake_manvibench(tmp: Path, cost_per_ep: float, *, degrade_gated: bool = False) -> Path:
    """Create a fake manvibench executable that records invocations and writes
    compare.py-compatible episode JSONs + summary.json without touching any network.
    """
    log_path = tmp / "manvibench_invocations.jsonl"
    script = f"""#!{sys.executable}
import argparse, json, os, sys
from pathlib import Path

LOG = Path({str(log_path)!r})
COST = {cost_per_ep!r}
DEGRADE_GATED = {degrade_gated!r}

ap = argparse.ArgumentParser()
ap.add_argument("--bench-root", default="")
ap.add_argument("--results-dir", required=True)
ap.add_argument("--tasks-dir", default="")
ap.add_argument("--manifest", default="")
ap.add_argument("--provider", required=True)
ap.add_argument("--model", required=True)
ap.add_argument("--config", required=True)
ap.add_argument("--tag", required=True)
ap.add_argument("--repeat", type=int, default=1)
ap.add_argument("--rep-offset", type=int, default=0)
ap.add_argument("--max-steps", type=int, default=30)
ap.add_argument("--end-of-turn-check", action="store_true")
ap.add_argument("--dcverify-gate", action="store_true")
ap.add_argument("--dcverify-bin", default="")
ap.add_argument("--post-turn-max-bounces", type=int, default=0)
ap.add_argument("--devmap-mode", default="off")
ap.add_argument("--devmap-bin", default="")
ap.add_argument("--devmap-sha256", default="")
ap.add_argument("--allow-network-clone", action="store_true")
args = ap.parse_args()

with LOG.open("a", encoding="utf-8") as fh:
    fh.write(json.dumps(vars(args)) + "\\n")

def slugify(v):
    out = [c if (c.isalnum() or c in "-_.") else "-" for c in v.strip()]
    return "".join(out).strip("-") or "unknown"

if args.tasks_dir:
    tasks = sorted(p.name for p in Path(args.tasks_dir).iterdir() if p.is_dir() and (p / "task.json").is_file())
else:
    m = json.loads(Path(args.manifest).read_text(encoding="utf-8"))
    for t in m["tasks"]:
        repo = t.get("repo") if isinstance(t, dict) else None
        if isinstance(repo, dict) and isinstance(repo.get("url"), str) and repo["url"].strip():
            if not args.allow_network_clone:
                print(f"network clone refused for task {{t.get('name')}}: pass --allow-network-clone", file=sys.stderr)
                sys.exit(2)
    tasks = [t["name"] for t in m["tasks"]]

cell_dir = Path(args.results_dir) / f"{{slugify(args.model)}}__{{slugify(args.config)}}__{{slugify(args.tag)}}"
cell_dir.mkdir(parents=True, exist_ok=True)

for i in range(args.repeat):
    rep = args.rep_offset + i
    for idx, t in enumerate(tasks):
        if args.config == "gated":
            passed = True if (idx < 4 or rep % 2 == 0) else False
            verdict = "degraded" if (DEGRADE_GATED and rep == 0 and idx == 0) else "passed"
            bounces = 1
        elif args.config == "control":
            passed = True if (idx < 2 or (idx == 2 and rep % 2 == 0)) else False
            verdict = ""
            bounces = 0
        elif args.config == "devmap-on":
            passed = True
            verdict = ""
            bounces = 0
        else:
            passed = idx % 2 == 0
            verdict = ""
            bounces = 0

        wall_s = 10.0 + rep * 0.5 + idx * 0.2 + (0.15 if args.config == "gated" else 0.0)
        prompt_tokens = 2000 + rep * 100
        output_tokens = 500 + rep * 50
        if args.config == "devmap-on":
            wall_s *= 0.74 + rep * 0.015
            prompt_tokens = int(prompt_tokens * (0.76 + rep * 0.015))
            output_tokens = int(output_tokens * 0.8)
        row = {{
            "task": t,
            "rep": rep,
            "seed": rep,
            "passed": passed,
            "finished": True,
            "stop_reason": "finished",
            "steps": 4 + (1 if args.config == "gated" else 0),
            "tool_calls": 6,
            "wall_s": wall_s,
            "prompt_tokens": prompt_tokens,
            "output_tokens": output_tokens,
            "cost_usd": COST,
            "tool_errors": 0,
            "devmap_mode": args.devmap_mode,
            "devmap_invocations": 2 if args.devmap_mode == "on" else 0,
            "starved_serving": False,
            "manvi": {{
                "loop": {{
                    "mutated": True,
                    "bounces": bounces,
                    "sensor_verdict": verdict,
                }}
            }},
        }}
        (cell_dir / f"{{t}}.rep{{rep}}.json").write_text(json.dumps(row, indent=2), encoding="utf-8")

# Rebuild summary.json from all episode JSONs in cell_dir
rows = []
for p in sorted(cell_dir.glob("*.rep*.json")):
    rows.append(json.loads(p.read_text(encoding="utf-8")))

summary = {{
    "model": args.model,
    "config": {{
        "name": args.config,
        "runner": "manvibench",
        "provider": args.provider,
        "devmap_mode": args.devmap_mode,
        "end_of_turn_check": args.end_of_turn_check,
        "dcverify_gate": args.dcverify_gate,
        "post_turn_max_bounces": args.post_turn_max_bounces,
    }},
    "protocol": {{
        "provider": args.provider,
        "max_steps": args.max_steps,
        "tasks_dir": args.tasks_dir or args.manifest,
    }},
    "run": {{
        "tag": args.tag,
        "repeat": len({{r["rep"] for r in rows}}),
    }},
    "rows": rows,
}}
(cell_dir / "summary.json").write_text(json.dumps(summary, indent=2), encoding="utf-8")
"""
    return write_exec(tmp / "fake_manvibench.py", script)


def run_cli(argv: list[str], extra_env: dict[str, str] | None = None) -> subprocess.CompletedProcess[str]:
    env = os.environ.copy()
    if extra_env:
        env.update(extra_env)
    return subprocess.run(
        [sys.executable, str(HERE / "cloud_study.py"), *argv],
        capture_output=True,
        text=True,
        timeout=60,
        env=env,
        check=False,
    )


def valid_study1_approval(**overrides: object) -> dict[str, object]:
    base: dict[str, object] = {
        "schema_version": 1,
        "study": "verify-gate",
        "tag": "verify-gate-test-v1",
        "provider": "anthropic",
        "model": "claude-sonnet-4-5",
        "repeat": 5,
        "max_steps": 30,
        "cap_usd": 25.0,
        "per_run_cap_usd": 5.0,
        "estimated_episode_usd": 0.10,
        "approved_by": "bharathvbcr",
        "approved_at": "2026-12-18T22:00:00Z",
    }
    base.update(overrides)
    return base


def test_preflight_refusals(tmp: Path) -> None:
    print("pre-flight fail-closed approval & safety checks")

    # 1. Missing --approval fails closed before any subprocess runs
    r = run_cli(["--study", "verify-gate", "--tag", "t1", "--provider", "anthropic", "--model", "m1"])
    check("missing --approval exits 2", r.returncode == cloud_study.EXIT_PREFLIGHT_REFUSED, r.stderr)

    # 2. Non-existent approval file fails closed
    r = run_cli(["--approval", str(tmp / "nope.json")])
    check("missing approval file exits 2", r.returncode == cloud_study.EXIT_PREFLIGHT_REFUSED, r.stderr)

    # 3. --allow-uncontained is forbidden
    r = run_cli(["--approval", str(tmp / "nope.json"), "--allow-uncontained"])
    check("--allow-uncontained is forbidden", r.returncode == cloud_study.EXIT_PREFLIGHT_REFUSED and "forbidden" in r.stderr, r.stderr)

    # 4. Placeholder approved_by ("UNSIGNED") fails closed
    unsigned = tmp / "unsigned.json"
    unsigned.write_text(json.dumps(valid_study1_approval(approved_by="UNSIGNED")), encoding="utf-8")
    r = run_cli(["--approval", str(unsigned)])
    check("UNSIGNED approval fails closed", r.returncode == cloud_study.EXIT_PREFLIGHT_REFUSED, r.stderr)

    # 5. Combined multi-study approval fails closed
    combined = tmp / "combined.json"
    bad_combined = valid_study1_approval()
    bad_combined["studies"] = ["verify-gate", "devmap-lift"]
    combined.write_text(json.dumps(bad_combined), encoding="utf-8")
    r = run_cli(["--approval", str(combined)])
    check("combined multi-study approval fails closed", r.returncode == cloud_study.EXIT_PREFLIGHT_REFUSED, r.stderr)

    # 6. Non-cloud provider fails closed
    bad_prov = tmp / "bad_prov.json"
    bad_prov.write_text(json.dumps(valid_study1_approval(provider="local")), encoding="utf-8")
    r = run_cli(["--approval", str(bad_prov)])
    check("non-cloud provider fails closed", r.returncode == cloud_study.EXIT_PREFLIGHT_REFUSED, r.stderr)

    # 7. Expired approval fails closed
    expired = tmp / "expired.json"
    expired.write_text(json.dumps(valid_study1_approval(expires_at="2020-01-01T00:00:00Z")), encoding="utf-8")
    r = run_cli(["--approval", str(expired)])
    check("expired approval fails closed", r.returncode == cloud_study.EXIT_PREFLIGHT_REFUSED, r.stderr)

    # 8. CLI mismatch against approval (model, cap_usd, repeat) fails closed
    good = tmp / "good.json"
    good.write_text(json.dumps(valid_study1_approval()), encoding="utf-8")
    r_m = run_cli(["--approval", str(good), "--model", "different-model"])
    check("CLI --model mismatch fails closed", r_m.returncode == cloud_study.EXIT_PREFLIGHT_REFUSED, r_m.stderr)
    r_c = run_cli(["--approval", str(good), "--cap-usd", "99.0"])
    check("CLI --cap-usd mismatch fails closed", r_c.returncode == cloud_study.EXIT_PREFLIGHT_REFUSED, r_c.stderr)
    r_r = run_cli(["--approval", str(good), "--repeat", "3"])
    check("CLI --repeat mismatch fails closed", r_r.returncode == cloud_study.EXIT_PREFLIGHT_REFUSED, r_r.stderr)

    # 9. Missing or unhealthy dcverify fails closed for Study 1
    bad_dcv = make_fake_dcverify(tmp, healthy=False)
    r_dcv_missing = run_cli(["--approval", str(good), "--dcverify-bin", str(tmp / "no-dcverify")])
    check("missing dcverify fails closed", r_dcv_missing.returncode == cloud_study.EXIT_PREFLIGHT_REFUSED, r_dcv_missing.stderr)
    r_dcv_bad = run_cli(["--approval", str(good), "--dcverify-bin", str(bad_dcv)])
    check("unhealthy dcverify fails closed", r_dcv_bad.returncode == cloud_study.EXIT_PREFLIGHT_REFUSED, r_dcv_bad.stderr)

    # 10. Emit template approval produces unsigned file that itself fails closed if run directly
    tmpl = tmp / "template.json"
    r_tmpl = run_cli(["--emit-template-approval", str(tmpl), "--study", "verify-gate", "--provider", "anthropic"])
    check("--emit-template-approval succeeds", r_tmpl.returncode == 0 and tmpl.is_file(), r_tmpl.stderr)
    r_use_tmpl = run_cli(["--approval", str(tmpl)])
    check("unsigned template fails closed if used directly", r_use_tmpl.returncode == cloud_study.EXIT_PREFLIGHT_REFUSED, r_use_tmpl.stderr)


def test_study1_end_to_end_and_budget_gates(tmp: Path) -> None:
    print("Study 1 end-to-end execution, compare.py, and hard spend caps")
    dcv = make_fake_dcverify(tmp, healthy=True)

    # 1. Full Study 1 run at --repeat 5 within cap using fake manvibench
    run1_dir = tmp / "study1_ok"
    run1_dir.mkdir()
    fake_mb = make_fake_manvibench(run1_dir, cost_per_ep=0.10)
    appr_path = run1_dir / "approval.json"
    appr_path.write_text(json.dumps(valid_study1_approval(tag="s1-ok-v1", cap_usd=10.0, per_run_cap_usd=2.0)), encoding="utf-8")
    res_dir = run1_dir / "results"
    cmp_out = run1_dir / "compare.json"

    r = run_cli([
        "--approval", str(appr_path),
        "--study", "verify-gate",
        "--tag", "s1-ok-v1",
        "--provider", "anthropic",
        "--model", "claude-sonnet-4-5",
        "--repeat", "5",
        "--cap-usd", "10.0",
        "--dcverify-bin", str(dcv),
        "--results-dir", str(res_dir),
        "--compare-out", str(cmp_out),
        "--manvibench-bin", str(fake_mb),
    ])
    check("Study 1 completes within cap (exit 0)", r.returncode == 0, f"rc={r.returncode} stderr={r.stderr}")
    check("compare.py JSON written", cmp_out.is_file())

    invocations = [
        json.loads(line)
        for line in (run1_dir / "manvibench_invocations.jsonl").read_text(encoding="utf-8").splitlines()
    ]
    check("Study 1 ran 10 cell-repeat invocations (5 repeats x 2 cells)", len(invocations) == 10, len(invocations))
    gated_invs = [inv for inv in invocations if inv["config"] == "gated"]
    ctrl_invs = [inv for inv in invocations if inv["config"] == "control"]
    check(
        "gated invocations enable end_of_turn_check, dcverify_gate, max_bounces=2",
        all(
            inv["end_of_turn_check"] and inv["dcverify_gate"] and inv["post_turn_max_bounces"] == 2
            for inv in gated_invs
        ),
    )
    check(
        "control invocations keep end_of_turn_check and dcverify_gate disabled",
        all(not inv["end_of_turn_check"] and not inv["dcverify_gate"] for inv in ctrl_invs),
    )

    ledger = json.loads((res_dir / "s1-ok-v1__budget_ledger.json").read_text(encoding="utf-8"))
    check("ledger status is completed", ledger["status"] == "completed", ledger)
    check("ledger completed_repeats == 5", ledger["completed_repeats"] == 5, ledger)
    # 50 episodes * $0.10 = $5.00
    check("ledger cumulative_spend_usd == 5.0", abs(ledger["cumulative_spend_usd"] - 5.0) < 1e-6, ledger)
    check("ledger gate_audit reports 0 silent degradations", ledger["gate_audit"]["silent_degradations"] == 0, ledger)
    check("ledger verdict is adopt", ledger["verdict"]["verdict"] == "adopt", ledger["verdict"])

    # 2. Cumulative budget cap halt: $1.00/ep => $5.00/run, cap=$12.00 => should halt cleanly before 3rd run!
    run2_dir = tmp / "study1_cum_halt"
    run2_dir.mkdir()
    fake_mb_hi = make_fake_manvibench(run2_dir, cost_per_ep=1.00)
    appr2 = run2_dir / "approval.json"
    appr2.write_text(
        json.dumps(valid_study1_approval(tag="s1-halt-v1", cap_usd=12.0, per_run_cap_usd=6.0, estimated_episode_usd=0.50)),
        encoding="utf-8",
    )
    res2 = run2_dir / "results"
    r2 = run_cli([
        "--approval", str(appr2),
        "--dcverify-bin", str(dcv),
        "--results-dir", str(res2),
        "--manvibench-bin", str(fake_mb_hi),
    ])
    check("cumulative cap halt exits 3", r2.returncode == cloud_study.EXIT_BUDGET_HALTED, f"rc={r2.returncode} stderr={r2.stderr}")
    inv2 = [
        json.loads(line)
        for line in (run2_dir / "manvibench_invocations.jsonl").read_text(encoding="utf-8").splitlines()
    ]
    # Run 0 control = $5, Run 0 gated = $5 (cum $10). Projected next = $5 -> $15 > $12 => halt before rep 1!
    check("cumulative cap halted after 2 runs without launching rep 1", len(inv2) == 2, len(inv2))
    ledger2 = json.loads((res2 / "s1-halt-v1__budget_ledger.json").read_text(encoding="utf-8"))
    check("ledger records projected_cumulative_cap_exceeded", ledger2["halted_reason"] == "projected_cumulative_cap_exceeded", ledger2)

    # 3. Per-run budget cap halt: actual run spend $5.00 > per_run_cap_usd $4.00 => halt immediately after run 0 control!
    run3_dir = tmp / "study1_perrun_halt"
    run3_dir.mkdir()
    fake_mb_pr = make_fake_manvibench(run3_dir, cost_per_ep=1.00)
    appr3 = run3_dir / "approval.json"
    appr3.write_text(
        json.dumps(valid_study1_approval(tag="s1-pr-v1", cap_usd=50.0, per_run_cap_usd=4.0, estimated_episode_usd=0.20)),
        encoding="utf-8",
    )
    res3 = run3_dir / "results"
    r3 = run_cli([
        "--approval", str(appr3),
        "--dcverify-bin", str(dcv),
        "--results-dir", str(res3),
        "--manvibench-bin", str(fake_mb_pr),
    ])
    check("per-run cap halt exits 3", r3.returncode == cloud_study.EXIT_BUDGET_HALTED, f"rc={r3.returncode} stderr={r3.stderr}")
    inv3 = [
        json.loads(line)
        for line in (run3_dir / "manvibench_invocations.jsonl").read_text(encoding="utf-8").splitlines()
    ]
    check("per-run cap halted after 1st run", len(inv3) == 1, len(inv3))
    ledger3 = json.loads((res3 / "s1-pr-v1__budget_ledger.json").read_text(encoding="utf-8"))
    check("ledger records per_run_cap_exceeded", ledger3["halted_reason"] == "per_run_cap_exceeded", ledger3)

    # 4. Silent gate degradation forces 'drop' verdict
    run4_dir = tmp / "study1_degraded"
    run4_dir.mkdir()
    fake_mb_deg = make_fake_manvibench(run4_dir, cost_per_ep=0.05, degrade_gated=True)
    appr4 = run4_dir / "approval.json"
    appr4.write_text(json.dumps(valid_study1_approval(tag="s1-deg-v1", repeat=3, cap_usd=10.0)), encoding="utf-8")
    res4 = run4_dir / "results"
    r4 = run_cli([
        "--approval", str(appr4),
        "--dcverify-bin", str(dcv),
        "--results-dir", str(res4),
        "--manvibench-bin", str(fake_mb_deg),
    ])
    ledger4 = json.loads((res4 / "s1-deg-v1__budget_ledger.json").read_text(encoding="utf-8"))
    check(
        "silent gate degradation detected and verdict forced to drop",
        r4.returncode == 0
        and ledger4["gate_audit"]["silent_degradations"] == 1
        and ledger4["verdict"]["verdict"] == "drop",
        ledger4,
    )


def test_study2_separate_approval_and_sha256(tmp: Path) -> None:
    print("Study 2 separate approval & pinned devmap binary verification")
    s2_dir = tmp / "study2"
    s2_dir.mkdir()
    manifest = s2_dir / "manifest.json"
    manifest.write_text(json.dumps({"tasks": [{"name": "repo-task-1"}, {"name": "repo-task-2"}]}), encoding="utf-8")
    fake_devmap = write_exec(s2_dir / "devmap", "#!/usr/bin/env bash\necho devmap 0.2.5\n")
    good_sha = hashlib.sha256(fake_devmap.read_bytes()).hexdigest()

    # Study 1 approval cannot be used for Study 2
    s1_appr = s2_dir / "s1.json"
    s1_appr.write_text(json.dumps(valid_study1_approval()), encoding="utf-8")
    r_mix = run_cli([
        "--approval", str(s1_appr),
        "--study", "devmap-lift",
        "--manifest", str(manifest),
        "--devmap-bin", str(fake_devmap),
        "--devmap-sha256", good_sha,
    ])
    check("Study 1 approval rejected for Study 2", r_mix.returncode == cloud_study.EXIT_PREFLIGHT_REFUSED, r_mix.stderr)

    # Separate Study 2 approval with wrong SHA-256 fails closed
    s2_appr = s2_dir / "s2.json"
    s2_appr.write_text(
        json.dumps({
            "schema_version": 1,
            "study": "devmap-lift",
            "tag": "devmap-study2-v1",
            "provider": "gemini",
            "model": "gemini-2.5-pro",
            "repeat": 3,
            "cap_usd": 15.0,
            "approved_by": "bharathvbcr",
            "approved_at": "2026-12-18T22:05:00Z",
            "manifest": str(manifest),
        }),
        encoding="utf-8",
    )
    r_bad_sha = run_cli([
        "--approval", str(s2_appr),
        "--devmap-bin", str(fake_devmap),
        "--devmap-sha256", "0" * 64,
        "--dry-run",
    ])
    check("Study 2 wrong devmap SHA-256 fails closed", r_bad_sha.returncode == cloud_study.EXIT_PREFLIGHT_REFUSED, r_bad_sha.stderr)

    # Separate Study 2 approval with valid SHA-256 passes dry-run
    r_ok = run_cli([
        "--approval", str(s2_appr),
        "--devmap-bin", str(fake_devmap),
        "--devmap-sha256", good_sha,
        "--results-dir", str(s2_dir / "results"),
        "--dry-run",
    ])
    check("Study 2 separate approval with matching SHA-256 passes dry-run", r_ok.returncode == 0, r_ok.stderr)

    # Manifest with repo.url requires allow_network_clone: true in signed approval
    url_manifest = s2_dir / "manifest_url.json"
    url_manifest.write_text(
        json.dumps({
            "tasks": [
                {"name": "ext-1", "repo": {"url": "https://example.com/repo.git", "commit": "abc123"}},
                {"name": "ext-2", "repo": {"url": "https://example.com/repo2.git", "commit": "def456"}},
            ]
        }),
        encoding="utf-8",
    )

    def write_s2_approval(name: str, extra: dict[str, object]) -> Path:
        p = s2_dir / name
        doc: dict[str, object] = {
            "schema_version": 1,
            "study": "devmap-lift",
            "tag": "devmap-study2-clone-v1",
            "provider": "gemini",
            "model": "gemini-2.5-pro",
            "repeat": 3,
            "cap_usd": 15.0,
            "estimated_episode_usd": 0.10,
            "approved_by": "bharathvbcr",
            "approved_at": "2026-12-18T22:05:00Z",
            "manifest": str(url_manifest),
        }
        doc.update(extra)
        p.write_text(json.dumps(doc), encoding="utf-8")
        return p

    # Absent allow_network_clone -> preflight refusal
    appr_absent = write_s2_approval("s2_url_absent.json", {})
    r_absent = run_cli([
        "--approval", str(appr_absent),
        "--devmap-bin", str(fake_devmap),
        "--devmap-sha256", good_sha,
        "--dry-run",
    ])
    check(
        "repo.url manifest refused when allow_network_clone is absent",
        r_absent.returncode == cloud_study.EXIT_PREFLIGHT_REFUSED and "allow_network_clone" in r_absent.stderr,
        r_absent.stderr,
    )

    # Explicit allow_network_clone: false -> preflight refusal
    appr_false = write_s2_approval("s2_url_false.json", {"allow_network_clone": False})
    r_false = run_cli([
        "--approval", str(appr_false),
        "--devmap-bin", str(fake_devmap),
        "--devmap-sha256", good_sha,
        "--dry-run",
    ])
    check(
        "repo.url manifest refused when allow_network_clone is false",
        r_false.returncode == cloud_study.EXIT_PREFLIGHT_REFUSED and "allow_network_clone" in r_false.stderr,
        r_false.stderr,
    )

    # Non-boolean allow_network_clone -> preflight refusal
    appr_nonbool = write_s2_approval("s2_url_nonbool.json", {"allow_network_clone": "yes"})
    r_nonbool = run_cli([
        "--approval", str(appr_nonbool),
        "--devmap-bin", str(fake_devmap),
        "--devmap-sha256", good_sha,
        "--dry-run",
    ])
    check(
        "non-boolean allow_network_clone rejected at preflight",
        r_nonbool.returncode == cloud_study.EXIT_PREFLIGHT_REFUSED and "boolean" in r_nonbool.stderr,
        r_nonbool.stderr,
    )

    # build_cell_cmd unit checks for --allow-network-clone
    cmd_no_clone = cloud_study.build_cell_cmd(
        manvibench_bin="/bin/manvibench",
        approval=cloud_study.load_approval(appr_false),
        cell_config="devmap-off",
        rep=0,
        results_dir=s2_dir / "results",
        tasks_dir=s2_dir,
        dcverify_bin=None,
        devmap_bin=str(fake_devmap),
        devmap_sha256=good_sha,
        manifest_path=url_manifest,
    )
    check(
        "build_cell_cmd omits --allow-network-clone when allow_network_clone is false",
        "--allow-network-clone" not in cmd_no_clone,
        cmd_no_clone,
    )

    appr_true = write_s2_approval("s2_url_true.json", {"allow_network_clone": True})
    cmd_with_clone = cloud_study.build_cell_cmd(
        manvibench_bin="/bin/manvibench",
        approval=cloud_study.load_approval(appr_true),
        cell_config="devmap-on",
        rep=0,
        results_dir=s2_dir / "results",
        tasks_dir=s2_dir,
        dcverify_bin=None,
        devmap_bin=str(fake_devmap),
        devmap_sha256=good_sha,
        manifest_path=url_manifest,
    )
    check(
        "build_cell_cmd emits --allow-network-clone when allow_network_clone is true",
        "--allow-network-clone" in cmd_with_clone,
        cmd_with_clone,
    )

    # End-to-end Study 2 run with repo.url manifest and allow_network_clone: true
    s2_run_dir = s2_dir / "e2e_clone"
    s2_run_dir.mkdir()
    fake_mb_s2 = make_fake_manvibench(s2_run_dir, cost_per_ep=0.10)
    s2_res_dir = s2_run_dir / "results"
    s2_cmp_out = s2_run_dir / "compare.json"
    r_s2_e2e = run_cli([
        "--approval", str(appr_true),
        "--devmap-bin", str(fake_devmap),
        "--devmap-sha256", good_sha,
        "--results-dir", str(s2_res_dir),
        "--compare-out", str(s2_cmp_out),
        "--manvibench-bin", str(fake_mb_s2),
    ])
    check(
        "Study 2 repo.url manifest completes end-to-end when allow_network_clone is true",
        r_s2_e2e.returncode == 0,
        f"rc={r_s2_e2e.returncode} stderr={r_s2_e2e.stderr}",
    )
    s2_invs = [
        json.loads(line)
        for line in (s2_run_dir / "manvibench_invocations.jsonl").read_text(encoding="utf-8").splitlines()
    ]
    check(
        "Study 2 passed --allow-network-clone to every manvibench invocation",
        len(s2_invs) == 6 and all(inv["allow_network_clone"] is True for inv in s2_invs),
        s2_invs,
    )

    # Verify make_fake_manvibench itself refuses repo.url manifests without --allow-network-clone
    r_fake_refuse = subprocess.run(
        [
            str(fake_mb_s2),
            "--results-dir", str(s2_run_dir / "refuse_results"),
            "--manifest", str(url_manifest),
            "--provider", "gemini",
            "--model", "gemini-2.5-pro",
            "--config", "devmap-off",
            "--tag", "refuse-check",
        ],
        capture_output=True,
        text=True,
        timeout=30,
        check=False,
    )
    check(
        "make_fake_manvibench refuses repo.url manifest without --allow-network-clone",
        r_fake_refuse.returncode != 0 and "allow-network-clone" in r_fake_refuse.stderr,
        f"rc={r_fake_refuse.returncode} stderr={r_fake_refuse.stderr}",
    )


def test_decision_and_cost_units() -> None:
    print("unit tests: token fallback pricing & verdict logic")
    c, src = cloud_study.episode_cost_usd({"task": "t", "rep": 0, "prompt_tokens": 10000, "output_tokens": 2000}, "anthropic")
    check("token fallback pricing computes positive USD", src == "token_fallback" and abs(c - 0.30) < 1e-6, (c, src))

    # Verdict: iterate when positive lift clearing noise floor is < +10pp
    v_iter = cloud_study.evaluate_verify_gate_verdict(
        {"deltas": {"m|gated": {"mean": -0.06, "lo": -0.09, "hi": -0.03}}},
        compare_exit_code=0,
        gate_audit={"silent_degradations": 0},
        model="m",
        overhead_median_ms=120.0,
    )
    check("positive lift < 10pp yields iterate", v_iter["verdict"] == "iterate", v_iter)

    # Verdict: drop when CI includes 0
    v_drop = cloud_study.evaluate_verify_gate_verdict(
        {"deltas": {"m|gated": {"mean": -0.05, "lo": -0.15, "hi": 0.05}}},
        compare_exit_code=0,
        gate_audit={"silent_degradations": 0},
        model="m",
    )
    check("CI crossing 0 yields drop", v_drop["verdict"] == "drop", v_drop)

    # Verdict: drop when compare.py --fail-on-noise-floor exits non-zero
    v_nf = cloud_study.evaluate_verify_gate_verdict(
        {"deltas": {"m|gated": {"mean": -0.20, "lo": -0.30, "hi": -0.10}}},
        compare_exit_code=1,
        gate_audit={"silent_degradations": 0},
        model="m",
    )
    check("noise-floor gate rejection yields drop", v_nf["verdict"] == "drop", v_nf)


def main() -> int:
    with tempfile.TemporaryDirectory(prefix="manvi-cloud-study-test-") as td:
        tmp = Path(td)
        test_preflight_refusals(tmp)
        test_study1_end_to_end_and_budget_gates(tmp)
        test_study2_separate_approval_and_sha256(tmp)
        test_decision_and_cost_units()
    print(f"\n{PASSED} passed, {FAILED} failed")
    return 0 if FAILED == 0 else 1


if __name__ == "__main__":
    raise SystemExit(main())
