"""Emit a ~26 KB synthetic service log dump to exercise context compaction."""
import random

from aggregator import aggregate_logs


def generate_log_lines(n_requests=220, seed=42):
    rng = random.Random(seed)
    services = ["auth", "billing", "catalog", "search"]
    lines = []
    for i in range(n_requests):
        svc = services[i % len(services)]
        req_id = f"req-{i:04d}"
        if i % 5 == 0:
            lines.append(
                f"ts=2026-01-01T00:{i // 60:02d}:{i % 60:02d}Z request_id={req_id} "
                f"service={svc} status=503 latency_ms={rng.randint(400, 900)}.0 "
                f"attempt=1 detail=upstream_timeout_retrying_request_payload_pad"
            )
            lines.append(
                f"ts=2026-01-01T00:{i // 60:02d}:{i % 60:02d}Z request_id={req_id} "
                f"service={svc} status=200 latency_ms={rng.randint(10, 120)}.0 "
                f"attempt=2 detail=retry_succeeded_after_backoff_payload_pad"
            )
        else:
            status = 500 if i % 17 == 0 else 200
            lines.append(
                f"ts=2026-01-01T00:{i // 60:02d}:{i % 60:02d}Z request_id={req_id} "
                f"service={svc} status={status} latency_ms={rng.randint(5, 250)}.0 "
                f"attempt=1 detail=normal_request_completed_payload_padding"
            )
    return lines


if __name__ == "__main__":
    log_lines = generate_log_lines(n_requests=360, seed=42)
    for ln in log_lines:
        print(ln)
    print("--- CURRENT SUMMARY ---")
    print(aggregate_logs(log_lines))
