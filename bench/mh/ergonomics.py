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


def load_ergonomics_report(
    ergonomics_cli=None,
    ergonomics_dir=None,
    ergonomics_json=None,
    timeout_s=DEFAULT_TIMEOUT_S,
    ergonomics_baseline_dir=None,
    ergonomics_candidate_dir=None,
    ergonomics_baseline_arm=None,
    ergonomics_candidate_arm=None,
):
    """Return the ergonomics report dict, or None when the hook is not configured.

    Supports either a single transcript directory (--input, optionally paired with
    --baseline-arm and --candidate-arm) or a baseline/candidate directory pair
    (--baseline and --candidate).

    Raises ErgonomicsError when flags are incomplete or conflicting, or when the
    CLI times out, exits non-zero, or writes no JSON object.
    """
    if ergonomics_json:
        with open(ergonomics_json, encoding="utf-8") as f:
            return _require_report(json.load(f), ergonomics_json)
    if not ergonomics_cli:
        return None
    has_base_dir = bool(ergonomics_baseline_dir)
    has_cand_dir = bool(ergonomics_candidate_dir)
    has_base_arm = bool(ergonomics_baseline_arm)
    has_cand_arm = bool(ergonomics_candidate_arm)
    has_input_dir = bool(ergonomics_dir)

    if has_base_dir != has_cand_dir:
        raise ErgonomicsError(
            "both --ergonomics-baseline-dir and --ergonomics-candidate-dir must be set together"
        )
    if has_base_arm != has_cand_arm:
        raise ErgonomicsError(
            "both --ergonomics-baseline-arm and --ergonomics-candidate-arm must be set together"
        )
    if has_base_dir and (has_input_dir or has_base_arm):
        raise ErgonomicsError(
            "cannot combine --ergonomics-baseline-dir/--ergonomics-candidate-dir "
            "with --ergonomics-dir or arm comparison flags"
        )
    if not has_base_dir and not has_input_dir:
        raise ErgonomicsError(
            "--ergonomics-dir or both --ergonomics-baseline-dir and --ergonomics-candidate-dir "
            "are required when --ergonomics-cli is set"
        )
    if timeout_s is None or timeout_s <= 0:
        raise ErgonomicsError(f"ergonomics CLI timeout must be positive, got {timeout_s!r}")
    fd, tmp_path = tempfile.mkstemp(prefix="ergonomics-", suffix=".json")
    os.close(fd)
    try:
        if has_base_dir:
            cmd = [
                ergonomics_cli, "analyze",
                "--baseline", ergonomics_baseline_dir,
                "--candidate", ergonomics_candidate_dir,
                "--format", "manvi",
                "--json-out", tmp_path,
            ]
        else:
            cmd = [
                ergonomics_cli, "analyze",
                "--input", ergonomics_dir,
                "--format", "manvi",
                "--json-out", tmp_path,
            ]
            if has_base_arm:
                cmd.extend([
                    "--baseline-arm", ergonomics_baseline_arm,
                    "--candidate-arm", ergonomics_candidate_arm,
                ])
        try:
            p = subprocess.run(cmd, capture_output=True, text=True, timeout=timeout_s)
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
