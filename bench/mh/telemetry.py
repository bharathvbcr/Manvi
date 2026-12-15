"""Shared tool-call decoding and execution telemetry taxonomy.

Matches `ToolCallTelemetry` in `manvi/cmd/manvibench/telemetry.go` so Go and
Python episodes, cell summaries, and `bench/compare.py` share one schema while
remaining backward-compatible with legacy rows that omit `tool_call_telemetry`.
"""

INT_FIELDS = (
    "malformed_calls",
    "fallback_parses",
    "arguments_repaired",
    "duplicate_ids_refused",
    "reasoning_reclassified",
    "prefill_disproved",
    "unknown_kinds",
    "unknown_tool_errors",
    "disabled_tool_errors",
    "invalid_arg_errors",
    "execution_errors",
    "panicked",
)

BOOL_FIELDS = (
    "malformed_exhausted",
    "tool_surface_narrowed",
)

MAP_FIELDS = (
    "fallback_formats",
    "malformed_reasons",
)


def empty_tool_call_telemetry():
    """Return a zeroed tool_call_telemetry dict matching the shared schema."""
    out = {k: 0 for k in INT_FIELDS}
    out["malformed_exhausted"] = False
    out["malformed_exhausted_reason"] = ""
    out["tool_surface_narrowed"] = False
    out["fallback_formats"] = {}
    out["malformed_reasons"] = {}
    return out


def _int(val):
    if isinstance(val, bool) or not isinstance(val, (int, float)):
        return 0
    return int(val)


def merge_tool_call_telemetry(dst, src):
    """Merge `src` taxonomy counters into `dst` in place and return `dst`."""
    if not isinstance(src, dict):
        return dst
    for k in INT_FIELDS:
        dst[k] = _int(dst.get(k, 0)) + _int(src.get(k, 0))
    for k in BOOL_FIELDS:
        if src.get(k):
            dst[k] = True
    if not dst.get("malformed_exhausted_reason") and src.get("malformed_exhausted_reason"):
        dst["malformed_exhausted_reason"] = str(src["malformed_exhausted_reason"])
    for k in MAP_FIELDS:
        src_map = src.get(k)
        if isinstance(src_map, dict) and src_map:
            dst_map = dst.setdefault(k, {})
            for mk, mv in src_map.items():
                n = _int(mv)
                if n:
                    dst_map[str(mk)] = _int(dst_map.get(str(mk), 0)) + n
    return dst


def extract_row_telemetry(row):
    """Extract normalized tool_call_telemetry from a new or legacy episode row."""
    tel = empty_tool_call_telemetry()
    if not isinstance(row, dict):
        return tel
    raw = row.get("tool_call_telemetry")
    if isinstance(raw, dict):
        return merge_tool_call_telemetry(tel, raw)
    # Legacy manvibench row: read manvi.loop (and optional manvi.loop.decoding).
    manvi = row.get("manvi")
    if isinstance(manvi, dict):
        loop = manvi.get("loop")
        if isinstance(loop, dict):
            tel["malformed_calls"] = _int(loop.get("malformed", 0))
            tel["malformed_exhausted"] = bool(loop.get("malformed_exhausted", False))
            if loop.get("malformed_exhausted_reason"):
                tel["malformed_exhausted_reason"] = str(loop["malformed_exhausted_reason"])
            tel["tool_surface_narrowed"] = bool(loop.get("tool_surface_narrowed", False))
            tel["panicked"] = _int(loop.get("panicked", 0))
            dec = loop.get("decoding")
            if isinstance(dec, dict):
                if dec.get("fallback_format"):
                    fmt = str(dec["fallback_format"])
                    tel["fallback_parses"] = 1
                    tel["fallback_formats"][fmt] = 1
                if dec.get("arguments_repaired"):
                    tel["arguments_repaired"] = 1
                if dec.get("duplicate_ids_refused"):
                    tel["duplicate_ids_refused"] = 1
                if dec.get("reasoning_reclassified"):
                    tel["reasoning_reclassified"] = 1
                if dec.get("prefill_disproved"):
                    tel["prefill_disproved"] = 1
                unk = dec.get("unknown_kinds")
                unk_n = len(unk) if isinstance(unk, list) else 0
                tel["unknown_kinds"] = unk_n + _int(dec.get("unknown_kinds_more", 0))
    return tel


def aggregate_tool_call_telemetry(rows):
    """Aggregate tool_call_telemetry across an iterable of episode rows."""
    agg = empty_tool_call_telemetry()
    for row in rows or ():
        merge_tool_call_telemetry(agg, extract_row_telemetry(row))
    return agg


def tool_call_rates(tool_calls, telemetry):
    """Compute per-call malformed, fallback, and repair rates.

    Denominator is `tool_calls + malformed_calls` (total attempted calls) so a
    cell where strict decoding rejected every call still reports a 1.0 malformed
    rate instead of None. Returns None for all three when 0 calls were attempted.
    """
    tc = _int(tool_calls)
    mal = _int((telemetry or {}).get("malformed_calls", 0))
    fb = _int((telemetry or {}).get("fallback_parses", 0))
    rep = _int((telemetry or {}).get("arguments_repaired", 0))
    denom = tc + mal
    if denom <= 0:
        return {
            "malformed_rate_per_call": None,
            "fallback_rate_per_call": None,
            "repair_rate_per_call": None,
        }
    return {
        "malformed_rate_per_call": mal / denom,
        "fallback_rate_per_call": fb / denom,
        "repair_rate_per_call": rep / denom,
    }
