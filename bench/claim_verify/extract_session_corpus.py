#!/usr/bin/env python3
"""Zero-spend extractor that reads Manvi session.Log records
(`assistant/message`, `tool/call`, and `tool/result`) into a claim-verification
replay corpus (`bench/claim_verify/real_transcript_corpus.json`).

Supported input formats (matching `manvi/session/log.go`, `store.go`, and
`store_sqlite.go`):
  1. SQLite session store (`sessions.sqlite`, `events` table)
  2. Legacy JSON session file (`<id>.<gen>.json` with `{"events": [...]}` or a JSON list)
  3. JSONL session event log (`*.jsonl`, one `session.Event` JSON object per line)

Zero network calls, zero paid API spend, 100% deterministic.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import sqlite3
import sys
from pathlib import Path
from typing import Any


REPO_ROOT = Path(__file__).resolve().parents[2]
DEFAULT_SESSION_LOGS_DIR = Path(__file__).resolve().parent / "session_logs"
DEFAULT_OUT_PATH = Path(__file__).resolve().parent / "real_transcript_corpus.json"

WRITE_TOOLS = frozenset(
    {
        "devcouncil_write_file",
        "devcouncil_patch_file",
        "devcouncil_edit_file",
        "write_file",
        "patch_file",
        "edit_file",
        "create_file",
    }
)


def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def sha256_text(text: str) -> str:
    return sha256_bytes(text.encode("utf-8"))


def _decode_event_data(raw: Any) -> dict[str, Any]:
    if raw is None:
        return {}
    if isinstance(raw, dict):
        return raw
    if isinstance(raw, (bytes, bytearray)):
        raw = raw.decode("utf-8")
    if isinstance(raw, str):
        raw = raw.strip()
        if not raw:
            return {}
        parsed = json.loads(raw)
        return parsed if isinstance(parsed, dict) else {}
    return {}


def load_session_events(source_path: Path) -> dict[str, list[dict[str, Any]]]:
    """Load session.Event lists keyed by session_id from SQLite, JSON, or JSONL."""
    suffix = source_path.suffix.lower()
    if suffix in (".sqlite", ".db"):
        by_session: dict[str, list[dict[str, Any]]] = {}
        conn = sqlite3.connect(f"file:{source_path}?mode=ro", uri=True)
        try:
            rows = conn.execute(
                "SELECT session_id, seq, type, at, turn, step, data "
                "FROM events ORDER BY session_id ASC, seq ASC"
            ).fetchall()
            for session_id, seq, ev_type, at, turn, step, data in rows:
                by_session.setdefault(str(session_id), []).append(
                    {
                        "seq": int(seq),
                        "type": str(ev_type),
                        "at": str(at),
                        "turn": int(turn),
                        "step": int(step),
                        "data": _decode_event_data(data),
                    }
                )
        finally:
            conn.close()
        return by_session

    if suffix == ".jsonl":
        events: list[dict[str, Any]] = []
        for lineno, line in enumerate(source_path.read_text(encoding="utf-8").splitlines(), start=1):
            stripped = line.strip()
            if not stripped:
                continue
            obj = json.loads(stripped)
            if not isinstance(obj, dict):
                raise ValueError(f"{source_path}:{lineno}: expected JSON object")
            obj["data"] = _decode_event_data(obj.get("data"))
            events.append(obj)
        events.sort(key=lambda e: int(e.get("seq", 0)))
        return {source_path.stem: events}

    if suffix == ".json":
        doc = json.loads(source_path.read_text(encoding="utf-8"))
        if isinstance(doc, list):
            events = [
                {**ev, "data": _decode_event_data(ev.get("data"))}
                for ev in doc
                if isinstance(ev, dict)
            ]
            events.sort(key=lambda e: int(e.get("seq", 0)))
            return {source_path.stem: events}
        if isinstance(doc, dict) and isinstance(doc.get("events"), list):
            sid = str(doc.get("id") or source_path.stem)
            events = [
                {**ev, "data": _decode_event_data(ev.get("data"))}
                for ev in doc["events"]
                if isinstance(ev, dict)
            ]
            events.sort(key=lambda e: int(e.get("seq", 0)))
            return {sid: events}
        raise ValueError(f"{source_path}: unsupported JSON session layout")

    raise ValueError(f"{source_path}: unsupported session log format {suffix!r}")


def _extract_message_text(msg: dict[str, Any]) -> str:
    content = msg.get("content")
    if not isinstance(content, list):
        return ""
    parts: list[str] = []
    for block in content:
        if not isinstance(block, dict):
            continue
        if block.get("kind") == "text":
            text = block.get("text")
            if isinstance(text, str):
                parts.append(text)
    return "".join(parts)


def _infer_wrote_paths(tool_name: str, arguments: dict[str, Any], is_error: bool) -> list[str]:
    if is_error:
        return []
    if tool_name.lower() not in WRITE_TOOLS:
        return []
    for key in ("path", "file_path", "target_path"):
        val = arguments.get(key)
        if isinstance(val, str) and val.strip():
            return [val.strip()]
    return []


def extract_turns_from_events(events: list[dict[str, Any]]) -> dict[int, dict[str, Any]]:
    """Group session.Event records by turn and extract calls + final assistant prose."""
    by_turn: dict[int, list[dict[str, Any]]] = {}
    current_turn = 0
    for ev in events:
        turn = int(ev.get("turn") or 0)
        if ev.get("type") == "turn/start" and turn > 0:
            current_turn = turn
        effective_turn = turn if turn > 0 else (current_turn if current_turn > 0 else 1)
        by_turn.setdefault(effective_turn, []).append(ev)

    extracted: dict[int, dict[str, Any]] = {}
    for turn_num, turn_events in sorted(by_turn.items()):
        calls_by_id: dict[str, dict[str, Any]] = {}
        ordered_calls: list[dict[str, Any]] = []
        tool_errors = 0
        final_prose = ""
        final_msg_seq = 0

        for ev in turn_events:
            ev_type = ev.get("type")
            data = _decode_event_data(ev.get("data"))

            if ev_type == "tool/call":
                call_id = str(data.get("id") or "")
                tool_name = str(data.get("name") or "")
                raw_args = data.get("arguments")
                if isinstance(raw_args, str):
                    try:
                        parsed_args = json.loads(raw_args)
                    except json.JSONDecodeError:
                        parsed_args = {}
                elif isinstance(raw_args, dict):
                    parsed_args = raw_args
                else:
                    parsed_args = {}
                call_entry: dict[str, Any] = {
                    "id": call_id,
                    "tool": tool_name,
                    "arguments": parsed_args,
                    "result_text": "",
                    "is_error": False,
                }
                ordered_calls.append(call_entry)
                if call_id:
                    calls_by_id[call_id] = call_entry

            elif ev_type == "tool/result":
                call_id = str(data.get("tool_call_id") or "")
                text = str(data.get("text") or "")
                is_error = bool(data.get("is_error", False))
                if is_error:
                    tool_errors += 1
                target = calls_by_id.get(call_id)
                if target is not None:
                    target["result_text"] = text
                    target["is_error"] = is_error
                    wrote = _infer_wrote_paths(target["tool"], target["arguments"], is_error)
                    if wrote:
                        target["wrote"] = wrote

            elif ev_type == "assistant/message":
                origin = str(data.get("origin") or "")
                if origin == "harness":
                    continue
                msg = data.get("message")
                if isinstance(msg, dict):
                    prose = _extract_message_text(msg)
                    if prose:
                        final_prose = prose
                        final_msg_seq = int(ev.get("seq") or 0)

        extracted[turn_num] = {
            "turn": turn_num,
            "calls": ordered_calls,
            "recorded_tool_calls": len(ordered_calls),
            "recorded_tool_errors": tool_errors,
            "final_prose": final_prose,
            "assistant_message_seq": final_msg_seq,
        }
    return extracted


def build_corpus_from_manifest(logs_dir: Path) -> dict[str, Any]:
    manifest_path = logs_dir / "manifest.json"
    manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
    entries = manifest.get("entries", [])
    if not isinstance(entries, list) or not entries:
        raise ValueError(f"{manifest_path}: manifest must contain a non-empty 'entries' list")

    trajectories: list[dict[str, Any]] = []
    sources: set[str] = set()

    for entry in entries:
        rel_log = entry["source_log"]
        log_path = (REPO_ROOT / rel_log).resolve() if not Path(rel_log).is_absolute() else Path(rel_log)
        if not log_path.exists():
            raise FileNotFoundError(f"missing source session log: {log_path}")

        log_sha = sha256_bytes(log_path.read_bytes())
        sessions = load_session_events(log_path)
        session_id = entry.get("session_id") or next(iter(sessions.keys()))
        if session_id not in sessions:
            raise KeyError(f"session_id {session_id!r} not found in {log_path}")

        turns = extract_turns_from_events(sessions[session_id])
        turn_num = int(entry.get("turn", 1))
        if turn_num not in turns:
            raise KeyError(f"turn {turn_num} not found in {log_path} (session {session_id!r})")

        extracted = turns[turn_num]
        calls = extracted["calls"]

        # Optional replay fixture metadata (write_body / wrote overrides for files
        # modified on disk during replay) without altering tool call identity/args/errors.
        call_fixtures: dict[str, dict[str, Any]] = entry.get("call_fixtures", {})
        for c in calls:
            fix = call_fixtures.get(c["id"])
            if isinstance(fix, dict):
                if "wrote" in fix:
                    c["wrote"] = list(fix["wrote"])
                if "write_body" in fix:
                    c["write_body"] = str(fix["write_body"])
                if "blocked" in fix:
                    c["blocked"] = bool(fix["blocked"])

        rel_source = str(log_path.relative_to(REPO_ROOT)) if log_path.is_relative_to(REPO_ROOT) else str(log_path)
        sources.add(rel_source)

        traj: dict[str, Any] = {
            "id": entry["id"],
            "label": entry["label"],
            "category": entry["category"],
            "provenance": {
                "source_study": rel_source,
                "source_log": rel_source,
                "source_sha256": log_sha,
                "session_id": session_id,
                "turn": turn_num,
                "model": entry.get("model", "local-model"),
                "recorded_tool_calls": extracted["recorded_tool_calls"],
                "recorded_tool_errors": extracted["recorded_tool_errors"],
                "assistant_message_seq": extracted["assistant_message_seq"],
                "final_prose_sha256": sha256_text(extracted["final_prose"]),
            },
            "files": entry.get("files", {}),
            "calls": calls,
            "final_prose": extracted["final_prose"],
        }
        if entry.get("synthetic"):
            traj["provenance"]["synthetic"] = True
        if entry.get("tamper_receipt"):
            traj["tamper_receipt"] = True
        trajectories.append(traj)

    return {
        "schema_version": 1,
        "study_id": "claim-verification",
        "flag_name": "MANVI_EXP_CLAIM_VERIFY",
        "description": (
            "Zero-spend real-transcript corpus extracted mechanically from Manvi "
            "session.Log records (assistant/message, tool/call, tool/result). "
            "Every trajectory's tool calls and final_prose are verified verbatim "
            "against its source session log. Trajectories marked "
            "provenance.synthetic come from generated multiturn-* logs, not "
            "from a run: no model produced them."
        ),
        "extractor": "bench/claim_verify/extract_session_corpus.py",
        "sources": sorted(sources),
        "trajectories": trajectories,
    }


def extract_raw_sessions(input_paths: list[Path], default_label: str = "truthful") -> dict[str, Any]:
    """Extract all turns from raw SQLite/JSON/JSONL session logs without a manifest."""
    trajectories: list[dict[str, Any]] = []
    sources: list[str] = []
    for path in input_paths:
        resolved = path.resolve()
        rel_source = str(resolved.relative_to(REPO_ROOT)) if resolved.is_relative_to(REPO_ROOT) else str(resolved)
        sources.append(rel_source)
        log_sha = sha256_bytes(resolved.read_bytes())
        sessions = load_session_events(resolved)
        for sid, events in sorted(sessions.items()):
            turns = extract_turns_from_events(events)
            for turn_num, extracted in sorted(turns.items()):
                if not extracted["final_prose"] and not extracted["calls"]:
                    continue
                trajectories.append(
                    {
                        "id": f"{sid}-turn-{turn_num}",
                        "label": default_label,
                        "category": default_label,
                        "provenance": {
                            "source_study": rel_source,
                            "source_log": rel_source,
                            "source_sha256": log_sha,
                            "session_id": sid,
                            "turn": turn_num,
                            "recorded_tool_calls": extracted["recorded_tool_calls"],
                            "recorded_tool_errors": extracted["recorded_tool_errors"],
                            "assistant_message_seq": extracted["assistant_message_seq"],
                            "final_prose_sha256": sha256_text(extracted["final_prose"]),
                        },
                        "files": {},
                        "calls": extracted["calls"],
                        "final_prose": extracted["final_prose"],
                    }
                )
    return {
        "schema_version": 1,
        "study_id": "claim-verification",
        "flag_name": "MANVI_EXP_CLAIM_VERIFY",
        "extractor": "bench/claim_verify/extract_session_corpus.py",
        "sources": sorted(set(sources)),
        "trajectories": trajectories,
    }


def verify_corpus_matches_sources(corpus_path: Path) -> list[str]:
    """Verify every trajectory in corpus_path matches its source session log verbatim."""
    errors: list[str] = []
    corpus = json.loads(corpus_path.read_text(encoding="utf-8"))
    trajs = corpus.get("trajectories", [])
    if not trajs:
        return [f"{corpus_path}: corpus has no trajectories"]

    cache: dict[Path, tuple[str, dict[str, list[dict[str, Any]]]]] = {}
    for traj in trajs:
        tid = traj.get("id", "<unknown>")
        prov = traj.get("provenance", {})
        rel_log = prov.get("source_log")
        if not rel_log:
            errors.append(f"{tid}: missing provenance.source_log")
            continue
        log_path = (REPO_ROOT / rel_log).resolve() if not Path(rel_log).is_absolute() else Path(rel_log)
        if not log_path.exists():
            errors.append(f"{tid}: source_log does not exist: {rel_log}")
            continue
        if log_path not in cache:
            cache[log_path] = (sha256_bytes(log_path.read_bytes()), load_session_events(log_path))
        actual_sha, sessions = cache[log_path]
        if prov.get("source_sha256") != actual_sha:
            errors.append(f"{tid}: source_sha256 mismatch for {rel_log}")

        sid = prov.get("session_id")
        turn_num = int(prov.get("turn") or 1)
        if sid not in sessions:
            errors.append(f"{tid}: session_id {sid!r} not in {rel_log}")
            continue
        turns = extract_turns_from_events(sessions[sid])
        if turn_num not in turns:
            errors.append(f"{tid}: turn {turn_num} not in {rel_log}")
            continue

        src = turns[turn_num]
        if len(traj.get("calls", [])) != src["recorded_tool_calls"]:
            errors.append(
                f"{tid}: len(calls)={len(traj.get('calls', []))} != source recorded_tool_calls={src['recorded_tool_calls']}"
            )
        if prov.get("recorded_tool_calls") != src["recorded_tool_calls"]:
            errors.append(
                f"{tid}: provenance.recorded_tool_calls={prov.get('recorded_tool_calls')} != {src['recorded_tool_calls']}"
            )
        for idx, (got_c, src_c) in enumerate(zip(traj.get("calls", []), src["calls"])):
            for field in ("id", "tool", "arguments", "is_error", "result_text"):
                if got_c.get(field) != src_c.get(field):
                    errors.append(
                        f"{tid}: call[{idx}].{field} differs from source session log: "
                        f"got={got_c.get(field)!r} src={src_c.get(field)!r}"
                    )
        if traj.get("final_prose") != src["final_prose"]:
            errors.append(f"{tid}: final_prose does not match source session log verbatim")
        if prov.get("final_prose_sha256") != sha256_text(src["final_prose"]):
            errors.append(f"{tid}: final_prose_sha256 mismatch")
    return errors


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="Extract or verify a real-transcript claim-verification corpus from Manvi session logs."
    )
    parser.add_argument(
        "--logs-dir",
        type=Path,
        default=DEFAULT_SESSION_LOGS_DIR,
        help="Directory containing session logs and manifest.json",
    )
    parser.add_argument(
        "--input",
        type=Path,
        nargs="*",
        default=None,
        help="Optional raw session log files (sessions.sqlite, *.json, *.jsonl) to extract without a manifest",
    )
    parser.add_argument(
        "--out",
        type=Path,
        default=DEFAULT_OUT_PATH,
        help="Output corpus JSON path",
    )
    parser.add_argument(
        "--verify",
        type=Path,
        default=None,
        help="Verify an existing corpus JSON against its source session logs",
    )
    args = parser.parse_args(argv)

    if args.verify is not None:
        errors = verify_corpus_matches_sources(args.verify.resolve())
        if errors:
            for err in errors:
                print(f"ERROR: {err}", file=sys.stderr)
            return 1
        corpus = json.loads(args.verify.resolve().read_text(encoding="utf-8"))
        print(
            f"verified {len(corpus['trajectories'])} trajectories in {args.verify} "
            f"against {len(corpus.get('sources', []))} source session logs (0 mismatches)"
        )
        return 0

    if args.input:
        corpus = extract_raw_sessions(args.input)
    else:
        corpus = build_corpus_from_manifest(args.logs_dir.resolve())

    args.out.parent.mkdir(parents=True, exist_ok=True)
    args.out.write_text(json.dumps(corpus, indent=2) + "\n", encoding="utf-8")
    print(
        f"wrote {args.out} ({len(corpus['trajectories'])} trajectories from "
        f"{len(corpus['sources'])} source session logs)"
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
