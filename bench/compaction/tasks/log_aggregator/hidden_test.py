"""Hidden verification suite for log_aggregator."""
import math
from aggregator import aggregate_logs
from inspect_logs import generate_log_lines


def test_exact_nearest_rank_p95():
    lines = [
        f"request_id=r{i} service=api status=200 latency_ms={i}"
        for i in range(1, 21)
    ]
    res = aggregate_logs(lines)
    # ceil(0.95 * 20) = 19 -> index 18 -> value 19.0 (buggy int(0.95*20)=19 -> 20.0)
    assert res["api"]["p95_ms"] == 19.0, f"expected 19.0, got {res['api']['p95_ms']}"
    assert res["api"]["count"] == 20


def test_retries_and_malformed_lines():
    lines = [
        "",
        "garbage line without fields",
        "request_id=a service=s1 status=502 latency_ms=800",
        "request_id=a service=s1 status=503 latency_ms=700",
        "request_id=a service=s1 status=200 latency_ms=15",
        "request_id=b service=s1 status=500 latency_ms=bad_float",
        "request_id=c service=s1 status=500 latency_ms=30",
    ]
    res = aggregate_logs(lines)
    assert res["s1"]["count"] == 2
    assert res["s1"]["errors"] == 1
    assert res["s1"]["p95_ms"] == 30.0


def test_full_generated_stream():
    lines = generate_log_lines(n_requests=220, seed=42)
    res = aggregate_logs(lines)
    assert sum(v["count"] for v in res.values()) == 220
    # Verify against independent oracle
    seen = {}
    for ln in lines:
        f = dict(tok.split("=", 1) for tok in ln.split() if "=" in tok)
        seen[f["request_id"]] = (f["service"], int(f["status"]), float(f["latency_ms"]))
    by_svc = {}
    for svc, status, lat in seen.values():
        by_svc.setdefault(svc, []).append((status, lat))
    for svc, items in by_svc.items():
        lats = sorted(lat for _, lat in items)
        want_p95 = lats[math.ceil(0.95 * len(lats)) - 1]
        assert res[svc]["count"] == len(items)
        assert res[svc]["errors"] == sum(1 for st, _ in items if st >= 500)
        assert res[svc]["p95_ms"] == want_p95


if __name__ == "__main__":
    test_exact_nearest_rank_p95()
    test_retries_and_malformed_lines()
    test_full_generated_stream()
    print("ALL HIDDEN TESTS PASSED")
