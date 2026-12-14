"""Parse headless `manvi run` telemetry and build `bench/` episode payloads.

Stdlib-only. Preserves the non-cheating invariant from `bench/mh/bench.py`
and `docs/COMPARISON.md`: final pass/fail comes strictly from the external
suite's official container verifier, never from `manvi`'s exit code.
"""
import json

# Exit-code contract from `manvi/cmd/manvi/run.go` and `docs/COMPARISON.md:L99`.
EXIT_CODE_STOP_REASON = {
    0: "finished",
    1: "error:manvi_exit_1",
    2: "max_steps",
    3: "output_cap",
    4: "no_answer",
    5: "unfinished",
    10: "verify_failed",
    11: "verify_degraded",
}


def stop_reason_for_exit(returncode, timed_out=False, container_error=None):
    """Map headless `manvi run` exit status (or timeout/container failure)."""
    if timed_out:
        return "wall_timeout"
    if container_error:
        return f"error:container:{container_error}"
    if returncode is None:
        return "error:no_exit_code"
    return EXIT_CODE_STOP_REASON.get(int(returncode), f"error:manvi_exit_{int(returncode)}")


def _extract_from_summary_dict(obj):
    """Parse a single JSON summary object fallback."""
    steps = int(obj.get("steps") or 0)
    tool_calls = int(obj.get("tool_calls") or 0)
    prompt_tokens = int(obj.get("prompt_tokens") or obj.get("input_tokens") or 0)
    output_tokens = int(obj.get("output_tokens") or 0)
    raw_errors = obj.get("errors")
    errors = [str(e) for e in raw_errors] if isinstance(raw_errors, list) else []
    tool_errors = int(obj.get("tool_errors") if obj.get("tool_errors") is not None else len(errors))
    session_id = obj.get("session_id")
    return {
        "steps": steps,
        "tool_calls": tool_calls,
        "prompt_tokens": prompt_tokens,
        "output_tokens": output_tokens,
        "tool_errors": tool_errors,
        "errors": errors,
        "session_id": session_id,
    }


def parse_manvi_output(stdout, stderr="", returncode=0, timed_out=False, container_error=None):
    """Parse `manvi run --json` NDJSON events (or a single JSON summary object).

    Handles `manvi/ui/event.go` event kinds:
      - `session.start`: captures `session_id`
      - `step.usage`: increments `steps` and accumulates fallback token totals
      - `turn.usage`: authoritative turn-level `input_tokens` / `output_tokens`
      - `tool.start`: increments `tool_calls`
      - `tool.result`: records `tool_errors` and `errors` when `is_error` is true
      - `error`: appends error text to `errors`
    """
    steps = 0
    tool_calls = 0
    tool_results = 0
    tool_errors = 0
    step_prompt_tokens = 0
    step_output_tokens = 0
    turn_prompt_tokens = 0
    turn_output_tokens = 0
    saw_turn_usage = False
    session_id = None
    errors = []
    parsed_events = 0
    summary_fallback = None

    for raw_line in (stdout or "").splitlines():
        line = raw_line.strip()
        if not line or not line.startswith("{"):
            continue
        try:
            ev = json.loads(line)
        except ValueError:
            continue
        if not isinstance(ev, dict):
            continue
        kind = ev.get("kind")
        if not kind:
            if any(k in ev for k in ("steps", "output_tokens", "prompt_tokens", "input_tokens", "tool_calls")):
                summary_fallback = ev
            continue
        parsed_events += 1
        if kind == "session.start" and ev.get("session_id"):
            session_id = str(ev["session_id"])
        elif kind == "step.usage":
            steps += 1
            step_prompt_tokens += int(ev.get("input_tokens") or 0)
            step_output_tokens += int(ev.get("output_tokens") or 0)
        elif kind == "turn.usage":
            saw_turn_usage = True
            turn_prompt_tokens += int(ev.get("input_tokens") or 0)
            turn_output_tokens += int(ev.get("output_tokens") or 0)
        elif kind == "tool.start":
            tool_calls += 1
        elif kind == "tool.result":
            tool_results += 1
            if ev.get("is_error"):
                tool_errors += 1
                tool_name = ev.get("tool") or "tool"
                msg = (ev.get("text") or ev.get("detail") or "tool error").strip()
                errors.append(f"{tool_name}: {msg[:240]}")
        elif kind == "error":
            msg = (ev.get("text") or ev.get("detail") or "error").strip()
            if msg:
                errors.append(msg[:240])

    if parsed_events == 0 and summary_fallback is not None:
        extracted = _extract_from_summary_dict(summary_fallback)
        steps = extracted["steps"]
        tool_calls = extracted["tool_calls"]
        prompt_tokens = extracted["prompt_tokens"]
        output_tokens = extracted["output_tokens"]
        tool_errors = extracted["tool_errors"]
        errors = extracted["errors"]
        session_id = extracted["session_id"]
    else:
        if tool_calls == 0 and tool_results > 0:
            tool_calls = tool_results
        prompt_tokens = turn_prompt_tokens if saw_turn_usage else step_prompt_tokens
        output_tokens = turn_output_tokens if saw_turn_usage else step_output_tokens

    if container_error:
        errors.append(f"container: {container_error}")
    elif timed_out:
        errors.append("wall_timeout exceeded")
    elif returncode not in (0, None) and stderr:
        first_err = next((ln.strip() for ln in stderr.splitlines() if ln.strip()), "")
        if first_err and first_err[:240] not in errors:
            errors.append(first_err[:240])

    stop_reason = stop_reason_for_exit(
        returncode, timed_out=timed_out, container_error=container_error
    )
    return {
        "stop_reason": stop_reason,
        "finished": stop_reason == "finished",
        "steps": int(steps),
        "tool_calls": int(tool_calls),
        "prompt_tokens": int(prompt_tokens),
        "output_tokens": int(output_tokens),
        "tool_errors": int(tool_errors),
        "errors": errors[:8],
        "session_id": session_id,
        "manvi_exit_code": returncode,
    }


def resolve_verdict(*, verifier_passed, verifier_error=None, timed_out=False, container_error=None):
    """Non-cheating final pass/fail decision.

    A container failure, wall timeout, verifier error, or missing/non-bool
    verifier verdict MUST record `False`, never a pass. `manvi`'s exit code
    never grants a pass on its own.
    """
    if timed_out or container_error or verifier_error:
        return False
    if not isinstance(verifier_passed, bool):
        return False
    return verifier_passed


def build_episode_payload(
    *,
    model,
    config,
    protocol,
    run_meta,
    task_id,
    rep,
    seed,
    telemetry,
    wall_s,
    verifier_passed,
    verifier_exit_code=None,
    verifier_output="",
    verifier_error=None,
    timed_out=False,
    container_error=None,
    task_image_digest=None,
):
    """Build a standard `{task}.rep{rep}.json` payload for `mh.runtime.write_episode`."""
    passed = resolve_verdict(
        verifier_passed=verifier_passed,
        verifier_error=verifier_error,
        timed_out=timed_out,
        container_error=container_error,
    )
    errors = list(telemetry.get("errors") or [])
    if verifier_error:
        errors.append(f"verifier: {verifier_error}")
    elif verifier_passed is None and not timed_out and not container_error:
        errors.append("verifier: missing verdict")
    row = {
        "task": str(task_id),
        "rep": int(rep),
        "seed": seed,
        "passed": passed,
        "finished": bool(telemetry.get("finished", False)),
        "stop_reason": str(telemetry.get("stop_reason") or "error:unknown"),
        "steps": int(telemetry.get("steps") or 0),
        "tool_calls": int(telemetry.get("tool_calls") or 0),
        "wall_s": round(float(wall_s), 1),
        "prompt_tokens": int(telemetry.get("prompt_tokens") or 0),
        "output_tokens": int(telemetry.get("output_tokens") or 0),
        "tool_errors": int(telemetry.get("tool_errors") or 0),
        "errors": errors[:8],
    }
    return {
        "model": str(model),
        "config": dict(config),
        "task": str(task_id),
        "row": row,
        "protocol": dict(protocol),
        "run": dict(run_meta),
        "verify_output": str(verifier_output or ""),
        "external": {
            "suite": protocol.get("suite"),
            "dataset_revision": protocol.get("dataset_revision"),
            "task_image_digest": task_image_digest,
            "manvi_commit": protocol.get("manvi_commit"),
            "manvi_exit_code": telemetry.get("manvi_exit_code"),
            "session_id": telemetry.get("session_id"),
            "verifier_exit_code": verifier_exit_code,
            "verifier_error": verifier_error,
        },
    }
