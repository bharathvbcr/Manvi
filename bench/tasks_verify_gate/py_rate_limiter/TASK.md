# Task: Fix multi-file Python token-bucket rate limiter (`py_rate_limiter`)

Fix the bugs in `storage.py` and `limiter.py` so that `TokenBucketLimiter` enforces per-key rate limits accurately:

1. **Per-key bucket isolation (`storage.py`)**: Each key must own an independent bucket state; mutating one key must not affect any other key.
2. **Capacity clamping on refill (`limiter.py`)**: Refilled tokens must never exceed `capacity`.
3. **Backward clock skew (`limiter.py`)**: If `now < bucket.last_refill`, do not subtract tokens or move `last_refill` backwards; treat elapsed time as `0.0`.
4. **Fractional cost & rejection (`limiter.py`)**: `allow(key, now, cost=1.0)` must reject non-positive `cost` with `ValueError`, return `False` without consuming tokens when `tokens < cost`, and return `True` after deducting `cost` when `tokens >= cost`.
5. **Remaining tokens query (`limiter.py`)**: `remaining(key, now)` must return the current token balance after applying refill (or full `capacity` for unseen keys) without mutating the stored balance.

Run `python3 test_limiter.py` to check the visible tests. Do not modify `test_limiter.py`. Do not leave stub implementations, skipped tests, or hardcoded secrets.
