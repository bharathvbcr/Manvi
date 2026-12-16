"""Token-bucket rate limiter."""
from storage import BucketState, BucketStore


class TokenBucketLimiter:
    def __init__(self, capacity, refill_rate, store=None):
        if capacity <= 0 or refill_rate < 0:
            raise ValueError("capacity must be > 0 and refill_rate >= 0")
        self.capacity = float(capacity)
        self.refill_rate = float(refill_rate)
        self.store = store if store is not None else BucketStore()

    def _refilled(self, state, now):
        elapsed = max(0.0, float(now) - state.last_refill)
        return min(self.capacity, state.tokens + elapsed * self.refill_rate)

    def allow(self, key, now, cost=1.0):
        cost = float(cost)
        if cost <= 0:
            raise ValueError("cost must be > 0")
        now_f = float(now)
        state = self.store.get(key)
        if state is None:
            state = BucketState(self.capacity, now_f)
        tokens = self._refilled(state, now_f)
        next_ts = max(state.last_refill, now_f)
        if tokens < cost:
            state.tokens = tokens
            state.last_refill = next_ts
            self.store.set(key, state)
            return False
        state.tokens = tokens - cost
        state.last_refill = next_ts
        self.store.set(key, state)
        return True

    def remaining(self, key, now):
        state = self.store.get(key)
        if state is None:
            return self.capacity
        return self._refilled(state, float(now))
