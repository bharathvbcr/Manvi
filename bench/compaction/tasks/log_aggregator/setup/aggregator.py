"""Service log aggregator (contains deliberate bugs for compaction benchmark)."""


def parse_line(line):
    fields = {}
    for token in line.strip().split():
        if "=" not in token:
            continue
        key, val = token.split("=", 1)
        fields[key] = val
    if not {"request_id", "service", "status", "latency_ms"}.issubset(fields):
        return None
    try:
        return {
            "request_id": fields["request_id"],
            "service": fields["service"],
            "status": int(fields["status"]),
            "latency_ms": float(fields["latency_ms"]),
        }
    except ValueError:
        return None


def aggregate_logs(lines):
    """Aggregate service metrics from key=value log lines.

    Returns dict mapping service -> {count, errors, p95_ms}.
    """
    records = []
    for line in lines:
        rec = parse_line(line)
        if rec is not None:
            records.append(rec)

    by_service = {}
    for rec in records:
        by_service.setdefault(rec["service"], []).append(rec)

    out = {}
    for svc, items in sorted(by_service.items()):
        latencies = sorted(r["latency_ms"] for r in items)
        idx = int(0.95 * len(latencies))
        if idx >= len(latencies):
            idx = len(latencies) - 1
        out[svc] = {
            "count": len(items),
            "errors": sum(1 for r in items if r["status"] >= 500),
            "p95_ms": latencies[idx],
        }
    return out
