from aggregator import aggregate_logs


def test_retry_dedup_and_p95():
    lines = [
        "request_id=r1 service=auth status=503 latency_ms=900",
        "request_id=r1 service=auth status=200 latency_ms=10",
        "request_id=r2 service=auth status=200 latency_ms=20",
        "request_id=r3 service=auth status=200 latency_ms=30",
        "request_id=r4 service=auth status=200 latency_ms=40",
        "request_id=r5 service=auth status=200 latency_ms=50",
        "request_id=r6 service=auth status=200 latency_ms=60",
        "request_id=r7 service=auth status=200 latency_ms=70",
        "request_id=r8 service=auth status=200 latency_ms=80",
        "request_id=r9 service=auth status=200 latency_ms=90",
        "request_id=r10 service=auth status=200 latency_ms=100",
    ]
    res = aggregate_logs(lines)
    assert res["auth"]["count"] == 10, f"got count={res['auth']['count']}"
    assert res["auth"]["errors"] == 0, f"got errors={res['auth']['errors']}"
    assert res["auth"]["p95_ms"] == 100.0, f"got p95={res['auth']['p95_ms']}"


if __name__ == "__main__":
    test_retry_dedup_and_p95()
    print("OK")
