"""Optional transcript-ergonomics report shared by bench/compare.py and
bench/batching/run_batching.py.

The report is either a precomputed JSON file or the output of the unified
ergonomics CLI (DevCouncil), run against a directory of raw transcripts. The
hook stays optional: with neither configured it returns None and callers keep
their existing output schema.
"""

import json
import os
import subprocess
import tempfile

# The CLI scores a directory of transcripts; ten minutes bounds a hung binary
# without cutting off a large but healthy run.
DEFAULT_TIMEOUT_S = 600.0


class ErgonomicsError(RuntimeError):
    """The ergonomics report could not be produced. Never an empty report."""


def load_ergonomics_report(ergonomics_cli=None, ergonomics_dir=None, ergonomics_json=None,
                           timeout_s=DEFAULT_TIMEOUT_S):
    """Return the ergonomics report dict, or None when the hook is not configured.

    Raises ErgonomicsError when the CLI is configured without a transcript
    directory, times out, exits non-zero, or writes no JSON object.
    """
    if ergonomics_json:
        with open(ergonomics_json, encoding="utf-8") as f:
            return _require_report(json.load(f), ergonomics_json)
    if not ergonomics_cli:
        return None
    if not ergonomics_dir:
        raise ErgonomicsError("--ergonomics-dir is required when --ergonomics-cli is set")
    if timeout_s is None or timeout_s <= 0:
        raise ErgonomicsError(f"ergonomics CLI timeout must be positive, got {timeout_s!r}")
    fd, tmp_path = tempfile.mkstemp(prefix="ergonomics-", suffix=".json")
    os.close(fd)
    try:
        try:
            p = subprocess.run(
                [ergonomics_cli, "analyze", "--input", ergonomics_dir,
                 "--format", "manvi", "--json-out", tmp_path],
                capture_output=True, text=True, timeout=timeout_s,
            )
        except subprocess.TimeoutExpired:
            raise ErgonomicsError(f"ergonomics CLI timed out after {timeout_s:g}s") from None
        except OSError as e:
            raise ErgonomicsError(f"ergonomics CLI could not start: {e}") from None
        if p.returncode != 0:
            tail = (p.stderr or "").strip()[-300:]
            raise ErgonomicsError(f"ergonomics CLI exited {p.returncode}: {tail}")
        try:
            with open(tmp_path, encoding="utf-8") as f:
                report = json.load(f)
        except (OSError, ValueError) as e:
            raise ErgonomicsError(f"ergonomics CLI wrote no readable JSON report: {e}") from None
        return _require_report(report, ergonomics_cli)
    finally:
        if os.path.exists(tmp_path):
            os.remove(tmp_path)


def _require_report(report, source):
    if not isinstance(report, dict) or not report:
        raise ErgonomicsError(f"ergonomics report from {source} is empty or not a JSON object")
    return report
