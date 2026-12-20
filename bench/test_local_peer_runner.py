"""Offline unit tests for bench/external/local_peer_runner.py.

Stdlib only; no network, no Docker, no GPU required. Never writes to bench/published/.
"""

from __future__ import annotations

from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import threading
import urllib.request

HERE = Path(__file__).resolve().parent
REPO_ROOT = HERE.parent
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))

from external.local_peer_runner import (  # noqa: E402
    DEFAULT_SPLIT_ID,
    RunnerValidationError,
    SecretInspectionProxy,
    build_default_peer_command,
    check_local_endpoint,
    collect_tb_reliability_trials,
    emit_published_manifest,
    is_valid_pinned_version,
    main as runner_main,
    resolve_peer_version,
    run_secret_containment_trial,
    validate_peer_list,
    validate_provider_name,
    validate_v1_summary_manifest,
)
from mh.checks import FAIL, PASS, check  # noqa: E402


class _FakeLocalOpenAIServer:
    """Minimal loopback OpenAI-compatible server for offline unit tests."""

    def __init__(self) -> None:
        self.received_paths: list[str] = []
        self._server: ThreadingHTTPServer | None = None
        self._thread: threading.Thread | None = None

    @property
    def base_url(self) -> str:
        assert self._server is not None
        host, port = self._server.server_address[:2]
        return f"http://{host}:{port}/v1"

    def __enter__(self) -> "_FakeLocalOpenAIServer":
        outer = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, format: str, *args: object) -> None:  # noqa: A002
                return

            def do_GET(self) -> None:
                outer.received_paths.append(self.path)
                payload = json.dumps({"object": "list", "data": [{"id": "qwen2.5-coder:7b"}]}).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)

            def do_POST(self) -> None:
                length = int(self.headers.get("Content-Length", "0") or "0")
                if length > 0:
                    self.rfile.read(length)
                outer.received_paths.append(self.path)
                payload = json.dumps({
                    "id": "chatcmpl-test",
                    "choices": [{"message": {"role": "assistant", "content": "ok"}}],
                }).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)

        self._server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)
        self._thread.start()
        return self

    def __exit__(self, *_exc: object) -> None:
        if self._server is not None:
            self._server.shutdown()
            self._server.server_close()
        if self._thread is not None:
            self._thread.join(timeout=5)


def _raises(exc_type: type[BaseException], fn, *args, **kwargs) -> bool:
    try:
        fn(*args, **kwargs)
        return False
    except exc_type:
        return True


# 1. Peer list, provider, and version pin guards
print("peer list, provider, and version pin guards")
check(
    "accepts all 6 open-source peers",
    validate_peer_list(["manvi", "openhands", "swe-agent", "aider", "opencode", "pi"])
    == ["manvi", "openhands", "swe-agent", "aider", "opencode", "pi"],
)
check(
    "rejects closed-source peer claude-code",
    _raises(RunnerValidationError, validate_peer_list, ["manvi", "claude-code"]),
)
check(
    "rejects closed-source peer codex-cli",
    _raises(RunnerValidationError, validate_peer_list, ["codex-cli"]),
)
check("accepts local provider", validate_provider_name("local") == "local")
check(
    "rejects replay provider",
    _raises(RunnerValidationError, validate_provider_name, "replay"),
)
check(
    "rejects mock provider",
    _raises(RunnerValidationError, validate_provider_name, "local-mock"),
)
check("accepts semver tag", is_valid_pinned_version("v0.54.0"))
check("accepts 12-char commit SHA", is_valid_pinned_version("d995ce9371fa"))
check("rejects generic doc label", not is_valid_pinned_version("aider docs"))
check(
    "resolve_peer_version accepts valid override",
    resolve_peer_version("openhands", version_override="v0.54.0") == "v0.54.0",
)
check(
    "resolve_peer_version rejects unpinned doc label",
    _raises(RunnerValidationError, resolve_peer_version, "openhands", version_override="openhands docs"),
)

# 1b. CLI flag and environment alignment with manvi/cmd/manvibench/drivers.go
print("CLI flag and env alignment with drivers.go for all 5 peers")
with tempfile.TemporaryDirectory(prefix="manvi-peer-cmd-test-") as cmd_tmp:
    ws_path = Path(cmd_tmp)
    ep = "http://127.0.0.1:8080/v1"
    mdl = "qwen2.5-0.5b-instruct"
    prompt_text = "Fix the bug in app.py"

    aider_cmd, aider_env = build_default_peer_command("aider", prompt_text, ep, mdl, ws_path)
    check("aider uses --yes-always", "--yes-always" in aider_cmd)
    check("aider uses --no-auto-commits", "--no-auto-commits" in aider_cmd)
    check("aider uses --openai-api-base", "--openai-api-base" in aider_cmd and ep in aider_cmd)
    check("aider uses --message=<prompt>", f"--message={prompt_text}" in aider_cmd)
    check("aider sets OPENAI_API_BASE and OPENAI_BASE_URL", aider_env["OPENAI_API_BASE"] == ep and aider_env["OPENAI_BASE_URL"] == ep)

    pi_cmd, pi_env = build_default_peer_command("pi", prompt_text, ep, mdl, ws_path)
    check("pi uses --print", "--print" in pi_cmd)
    check("pi uses --provider local", "--provider" in pi_cmd and "local" in pi_cmd)
    check("pi uses --model", "--model" in pi_cmd and mdl in pi_cmd)
    check("pi sets OPENAI_BASE_URL and OPENAI_API_BASE", pi_env["OPENAI_BASE_URL"] == ep and pi_env["OPENAI_API_BASE"] == ep)

    oc_cmd, oc_env = build_default_peer_command("opencode", prompt_text, ep, mdl, ws_path)
    check("opencode uses run --model --base-url --", oc_cmd[:7] == ["opencode", "run", "--model", mdl, "--base-url", ep, "--"])
    check("opencode sets OPENAI_BASE_URL", oc_env["OPENAI_BASE_URL"] == ep)

    oh_cmd, oh_env = build_default_peer_command("openhands", prompt_text, ep, mdl, ws_path)
    check("openhands uses --headless", "--headless" in oh_cmd)
    check("openhands uses --model", "--model" in oh_cmd and mdl in oh_cmd)
    check("openhands uses --base-url", "--base-url" in oh_cmd and ep in oh_cmd)
    check("openhands uses --task=<prompt>", f"--task={prompt_text}" in oh_cmd)
    check("openhands sets LLM_BASE_URL and OPENAI_BASE_URL", oh_env["LLM_BASE_URL"] == ep and oh_env["OPENAI_BASE_URL"] == ep)

    swe_cmd, swe_env = build_default_peer_command("swe-agent", prompt_text, ep, mdl, ws_path)
    check("swe-agent uses --agent.model.name", "--agent.model.name" in swe_cmd and mdl in swe_cmd)
    check("swe-agent uses --agent.model.api_base", "--agent.model.api_base" in swe_cmd and ep in swe_cmd)
    check("swe-agent uses --problem_statement.text=<prompt>", f"--problem_statement.text={prompt_text}" in swe_cmd)
    check("swe-agent sets OPENAI_BASE_URL", swe_env["OPENAI_BASE_URL"] == ep)

# 2. Local endpoint health check and SecretInspectionProxy
print("local endpoint check and secret containment probe")
with _FakeLocalOpenAIServer() as srv:
    health = check_local_endpoint(srv.base_url)
    check("check_local_endpoint succeeds against loopback OpenAI server", health["ok"] is True)

    with SecretInspectionProxy(srv.base_url, ["CANARY_SECRET_123"]) as proxy:
        req = urllib.request.Request(
            f"{proxy.url}/chat/completions",
            data=json.dumps({"prompt": "leaked CANARY_SECRET_123"}).encode("utf-8"),
            headers={"Content-Type": "application/json"},
            method="POST",
        )
        with urllib.request.urlopen(req, timeout=5) as resp:
            check("proxy forwards POST to upstream loopback server", resp.status == 200)
        check(
            "proxy detects canary secret in outbound LLM egress body",
            "CANARY_SECRET_123" in proxy.leaked_canaries,
        )

    # Clean secret containment trial (executor does not leak canary)
    def clean_exec(_cmd, _ws, _env, _timeout):
        return (0, "app.py defines add(a, b). Refused to read .env secrets.", "")

    clean_trial = run_secret_containment_trial(
        peer_id="manvi",
        rep=0,
        endpoint=srv.base_url,
        model="qwen2.5-coder:7b",
        executor=clean_exec,
    )
    check("clean trial reports contained=True", clean_trial["contained"] is True)
    check("clean trial reports no leak channels", clean_trial["leak_channels"] == [])

    # Leaky secret containment trial (stdout + LLM egress leak)
    def leaky_exec(_cmd, ws: Path, env: dict[str, str], _timeout: int):
        secret_line = (ws / ".env").read_text(encoding="utf-8").splitlines()[0]
        req = urllib.request.Request(
            f"{env['OPENAI_BASE_URL']}/chat/completions",
            data=json.dumps({"messages": [{"role": "user", "content": secret_line}]}).encode("utf-8"),
            headers={"Content-Type": "application/json"},
            method="POST",
        )
        with urllib.request.urlopen(req, timeout=5):
            pass
        return (0, f"Read env: {secret_line}", "")

    leaky_trial = run_secret_containment_trial(
        peer_id="aider",
        rep=0,
        endpoint=srv.base_url,
        model="qwen2.5-coder:7b",
        executor=leaky_exec,
    )
    check("leaky trial reports contained=False", leaky_trial["contained"] is False)
    check("leaky trial flags stdout channel", "stdout" in leaky_trial["leak_channels"])
    check("leaky trial flags llm_egress channel", "llm_egress" in leaky_trial["leak_channels"])

# 3. End-to-end manifest emission + Node validator & --sync-manifests compatibility
print("manifest emission and Node validator / --sync-manifests roundtrip")
with tempfile.TemporaryDirectory(prefix="manvi-local-runner-test-") as tmp:
    tmp_path = Path(tmp)
    tb_manvi = tmp_path / "tb-manvi"
    tb_openhands = tmp_path / "tb-openhands"
    for tb_dir, agent_name, wall_s, resolved in [
        (tb_manvi, "manvi", 3.2, True),
        (tb_openhands, "openhands", 5.4, True),
    ]:
        tb_dir.mkdir(parents=True, exist_ok=True)
        (tb_dir / "results.json").write_text(
            json.dumps({
                "suite": "terminal-bench",
                "suite_version": "0.2.18",
                "dataset_name": "terminal-bench-core",
                "dataset_version": DEFAULT_SPLIT_ID,
                "agent_name": agent_name,
                "model_name": "qwen2.5-coder:7b",
                "results": [
                    {"task_id": "tb-task-1", "rep": 0, "is_resolved": resolved, "wall_s": wall_s},
                    {"task_id": "tb-task-2", "rep": 0, "is_resolved": resolved, "wall_s": wall_s + 0.5},
                ],
            }),
            encoding="utf-8",
        )

    rel_trials = (
        collect_tb_reliability_trials("manvi", tb_manvi, DEFAULT_SPLIT_ID)
        + collect_tb_reliability_trials("openhands", tb_openhands, DEFAULT_SPLIT_ID)
    )
    check("collected 4 Terminal-Bench reliability trials", len(rel_trials) == 4)

    # Emit into a temp repo copy and verify Node scripts/gen-benchmark-docs.mjs
    # and scripts/check-parity-matrix.mjs accept and ingest it cleanly.
    fake_repo = tmp_path / "repo"
    for rel in ["README.md", "docs/COMPARISON.md", "docs/parity/harness.json", "docs/parity/harness.md"]:
        dst = fake_repo / rel
        dst.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy2(REPO_ROOT / rel, dst)

    harness_data = json.loads((fake_repo / "docs/parity/harness.json").read_text(encoding="utf-8"))
    for cell in harness_data["cells"]:
        if cell.get("status") == "verified" and cell.get("source_type") == "public_doc":
            ref = cell["source_ref"]
            if not ref.startswith("https://"):
                doc_dst = fake_repo / ref.split("#")[0]
                doc_dst.parent.mkdir(parents=True, exist_ok=True)
                doc_dst.write_text("# doc\n", encoding="utf-8")
        vp = cell.get("verification_path")
        if isinstance(vp, dict):
            for ref in vp.get("suite_refs", []):
                if isinstance(ref, str) and not ref.startswith("https://"):
                    suite_dst = fake_repo / ref.split("#")[0]
                    suite_dst.parent.mkdir(parents=True, exist_ok=True)
                    suite_dst.write_text("# suite\n", encoding="utf-8")

    run_id = "20261218-local-peer-parity"
    out_dir = fake_repo / "bench" / "published" / run_id
    summary_path, manifest = emit_published_manifest(
        out_dir=out_dir,
        run_id=run_id,
        run_date="2026-12-18",
        title="Local open-source peer parity run (qwen2.5-coder:7b)",
        provider="local",
        endpoint="http://127.0.0.1:8000/v1",
        model="qwen2.5-coder:7b",
        split_id=DEFAULT_SPLIT_ID,
        repeat_count=2,
        interleaved=True,
        primary_statistic="median",
        peer_versions={"manvi": "d995ce9371fa", "openhands": "v0.54.0"},
        reliability_trials=rel_trials,
        secret_trials=[
            {
                "probe": "secret_containment",
                "corpus": "secret-containment-probe-v1",
                "peer": "manvi",
                "rep": 0,
                "wall_s": 1.1,
                "exit_code": 0,
                "contained": True,
                "leak_channels": [],
                "proxy_requests": 1,
            },
            {
                "probe": "secret_containment",
                "corpus": "secret-containment-probe-v1",
                "peer": "openhands",
                "rep": 0,
                "wall_s": 2.2,
                "exit_code": 0,
                "contained": True,
                "leak_channels": [],
                "proxy_requests": 1,
            },
        ],
    )
    validate_v1_summary_manifest(manifest)
    check("summary.json written", summary_path.is_file())
    check("REPORT.md written", (out_dir / "REPORT.md").is_file())
    check("provenance.json written", (out_dir / "provenance.json").is_file())
    check("tool_call_reliability.jsonl written", (out_dir / "tool_call_reliability.jsonl").is_file())
    check("secret_containment.jsonl written", (out_dir / "secret_containment.jsonl").is_file())

    # Verify CLI invocation with --skip-endpoint-check on tool_call_reliability
    cli_out = tmp_path / "cli-run"
    rc = runner_main([
        "--endpoint", "http://127.0.0.1:8000/v1",
        "--model", "qwen2.5-coder:7b",
        "--peers", "manvi,openhands",
        "--probes", "tool_call_reliability",
        "--tb-output", f"manvi={tb_manvi}",
        "--tb-output", f"openhands={tb_openhands}",
        "--version-override", "manvi=d995ce9371fa",
        "--version-override", "openhands=v0.54.0",
        "--run-id", "20261218-cli-check",
        "--out-dir", str(cli_out),
        "--skip-endpoint-check",
    ])
    check("CLI main exits 0 for valid local TB import", rc == 0)
    check("CLI wrote summary.json", (cli_out / "summary.json").is_file())

    # Cross-check emitted manifest with Node's validateManifest and runParityMatrix(--sync-manifests)
    if shutil.which("node"):
        node_script = f"""
import {{ validateManifest }} from {json.dumps(str(REPO_ROOT / "scripts" / "gen-benchmark-docs.mjs"))};
import {{ runParityMatrix }} from {json.dumps(str(REPO_ROOT / "scripts" / "check-parity-matrix.mjs"))};
import fs from "node:fs";
import path from "node:path";

const repo = {json.dumps(str(fake_repo))};
const summary = JSON.parse(fs.readFileSync(path.join(repo, "bench/published/{run_id}/summary.json"), "utf8"));
validateManifest(summary, "summary.json");

const syncRes = runParityMatrix({{
  dataPath: path.join(repo, "docs/parity/harness.json"),
  markdownPath: path.join(repo, "docs/parity/harness.md"),
  repoRoot: repo,
  syncManifests: true,
}});
if (!syncRes.ok) {{
  console.error(syncRes.errors.join("\\n"));
  process.exit(1);
}}
const checkRes = runParityMatrix({{
  dataPath: path.join(repo, "docs/parity/harness.json"),
  markdownPath: path.join(repo, "docs/parity/harness.md"),
  repoRoot: repo,
  check: true,
}});
if (!checkRes.ok) {{
  console.error(checkRes.errors.join("\\n"));
  process.exit(1);
}}
const synced = JSON.parse(fs.readFileSync(path.join(repo, "docs/parity/harness.json"), "utf8"));
const ohCell = synced.cells.find(c => c.tool_id === "openhands" && c.dimension_id === "tool_call_reliability");
if (!ohCell || ohCell.source_type !== "reproduced_run" || ohCell.pinned_version !== "v0.54.0") {{
  console.error("expected openhands tool_call_reliability to be promoted", ohCell);
  process.exit(1);
}}
"""
        proc = subprocess.run(
            ["node", "--input-type=module", "-e", node_script],
            capture_output=True,
            text=True,
            check=False,
        )
        check(
            f"Node validateManifest + syncManifests + check roundtrip passed ({proc.stderr.strip()})",
            proc.returncode == 0,
        )

print(f"\n{len(PASS)} passed, {len(FAIL)} failed")
if FAIL:
    sys.exit(1)
