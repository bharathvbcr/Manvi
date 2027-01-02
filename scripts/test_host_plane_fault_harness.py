#!/usr/bin/env python3
"""Unit and regression-injection tests for scripts/host_plane_fault_harness.py."""

from __future__ import annotations

import json
from pathlib import Path
import re
import stat
import subprocess
import sys
import tempfile
import unittest

SCRIPTS_DIR = Path(__file__).resolve().parent
HARNESS = SCRIPTS_DIR / "host_plane_fault_harness.py"
BUDGETS = SCRIPTS_DIR / "fault-harness-budgets.env"

sys.path.insert(0, str(SCRIPTS_DIR))
import host_plane_fault_harness as harness  # noqa: E402


class HostPlaneFaultHarnessTest(unittest.TestCase):
    def test_unsupported_platform_fails_closed(self) -> None:
        with tempfile.TemporaryDirectory(prefix="mvf-test-") as td:
            json_out = Path(td) / "report.json"
            proc = subprocess.run(
                [
                    sys.executable,
                    str(HARNESS),
                    "/nonexistent/manvi",
                    "--platform",
                    "win32",
                    "--arch",
                    "amd64",
                    "--json-out",
                    str(json_out),
                ],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(proc.returncode, 2, proc.stdout + proc.stderr)
            self.assertIn("unsupported platform win32/amd64", proc.stderr)
            data = json.loads(json_out.read_text(encoding="utf-8"))
            self.assertFalse(data["passed"])
            self.assertTrue(data["unsupported_platform"])

    def test_budgets_evaluation_enforces_measured_and_marks_unmeasured_not_covered(self) -> None:
        budgets = harness.parse_budgets_env(BUDGETS)
        sample = {
            "kill_recovery_ms": 25.0,
            "handover_ms": 2.0,
            "takeover_ms": 2.0,
            "restart_recovery_ms": 25.0,
            "slow_client_takeover_ms": 4.0,
            "wake_ms": 5.0,
            "rss_delta_kib": 8000,
            "fd_delta": 3,
            "orphan_count": 0,
            "lost_work": 0,
            "duplicated_work": 0,
        }
        linux_eval = harness.evaluate_budgets(sample, budgets, "linux", "amd64", "pr")
        self.assertEqual(linux_eval["status"], "PASS")
        self.assertEqual(linux_eval["violations"], [])

        # Unmeasured platform reports NOT COVERED for per-OS ceilings, never fake PASS.
        mac_eval = harness.evaluate_budgets(sample, budgets, "darwin", "arm64", "pr")
        self.assertEqual(mac_eval["status"], "NOT COVERED")
        self.assertTrue(len(mac_eval["not_covered"]) >= 8)

        # Even on an unmeasured platform, functional invariants (orphans > 0) still fail closed.
        orphan_sample = dict(sample, orphan_count=2)
        mac_orphan = harness.evaluate_budgets(orphan_sample, budgets, "darwin", "arm64", "pr")
        self.assertEqual(mac_orphan["status"], "FAIL")
        self.assertTrue(any("orphan_count=2" in v for v in mac_orphan["violations"]))

    def test_injected_latency_and_rss_regressions_fail_budgets_and_baseline(self) -> None:
        budgets = harness.parse_budgets_env(BUDGETS)
        base = {
            "kill_recovery_ms": 25.0,
            "handover_ms": 2.0,
            "takeover_ms": 2.0,
            "restart_recovery_ms": 25.0,
            "slow_client_takeover_ms": 4.0,
            "wake_ms": 5.0,
            "rss_delta_kib": 8000,
            "fd_delta": 3,
            "orphan_count": 0,
            "lost_work": 0,
            "duplicated_work": 0,
        }
        regressed = dict(base, kill_recovery_ms=950.0, rss_delta_kib=90000, orphan_count=1)

        ev = harness.evaluate_budgets(regressed, budgets, "linux", "amd64", "pr")
        self.assertEqual(ev["status"], "FAIL")
        joined = "\n".join(ev["violations"])
        self.assertIn("kill_recovery_ms=950.0", joined)
        self.assertIn("rss_delta_kib=90000", joined)
        self.assertIn("orphan_count=1", joined)

        comp = harness.compare_with_baseline(regressed, base, budgets)
        self.assertEqual(comp["status"], "FAIL")
        comp_text = "\n".join(comp["regressions"])
        self.assertIn("kill_recovery_ms", comp_text)
        self.assertIn("rss_delta_kib", comp_text)
        self.assertIn("orphan_count", comp_text)

    def test_injected_stale_socket_regression_fails_kill_scenario(self) -> None:
        """A binary that refuses to clean up a stale socket after SIGKILL fails `kill`."""
        with tempfile.TemporaryDirectory(prefix="mvf-fake-") as td:
            fake_bin = Path(td) / "fake-manvi"
            fake_bin.write_text(
                """#!/usr/bin/env python3
import json, os, socket, sys

args = sys.argv[1:]
if "--listen" not in args:
    sys.exit(0)
sock_path = args[args.index("--listen") + 1]
if os.path.exists(sock_path):
    sys.stderr.write("refusing stale socket\\n")
    sys.exit(1)
srv = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
srv.bind(sock_path)
srv.listen(4)
while True:
    conn, _ = srv.accept()
    f = conn.makefile("rwb", buffering=0)
    for line in f:
        req = json.loads(line.decode("utf-8"))
        rid = req["id"]
        op = req["op"]
        if op == "serve.status":
            resp = {"id": rid, "ok": True, "result": {"protocol": 1, "controller": True, "process_id": os.getpid()}}
        elif op == "session.schedule.create":
            resp = {"id": rid, "ok": True, "result": {"schedule": {"id": "s1", "status": "pending"}}}
        else:
            resp = {"id": rid, "ok": True, "result": {}}
        f.write((json.dumps(resp) + "\\n").encode("utf-8"))
    conn.close()
""",
                encoding="utf-8",
            )
            fake_bin.chmod(fake_bin.stat().st_mode | stat.S_IEXEC)

            os_name, _ = harness.detect_platform()
            if os_name not in harness.SUPPORTED_PLATFORMS:
                self.skipTest("Unix socket regression test requires Linux or macOS")
            res = harness.run_fault_kill(str(fake_bin), os_name)
            self.assertFalse(res.passed, "stale-socket refusal must fail kill scenario")
            self.assertIn("refusing stale socket", res.error or "")

    def test_committed_budgets_file_records_dated_measurements(self) -> None:
        body = BUDGETS.read_text(encoding="utf-8")
        defined = [
            line.split("=", 1)[0].strip()
            for line in body.splitlines()
            if re.match(r"^FAULT_MAX_[A-Z0-9_]+_(LINUX|DARWIN)_[A-Z0-9_]+=", line)
        ]
        self.assertTrue(len(defined) > 0, "expected at least one measured platform ceiling")
        for name in defined:
            if name.endswith("_LINUX_AMD64"):
                self.assertRegex(body, r"Measured \d{4}-\d{2}-\d{2} on linux/amd64")
            elif name.endswith("_DARWIN_ARM64"):
                self.assertRegex(body, r"Measured \d{4}-\d{2}-\d{2} on darwin/arm64")
            else:
                self.fail(f"ceiling {name} defined for platform without dated measurement rule")


if __name__ == "__main__":
    unittest.main()
