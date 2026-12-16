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
        elapsed = now - state.last_refill
        # Bug: does not clamp to capacity and allows negative elapsed time.
        return state.tokens + elapsed * self.refill_rate

    def allow(self, key, now, cost=1.0):
        state = self.store.get(key)
        if state is None:
            state = BucketState(self.capacity, now)
        tokens = self._refilled(state, now)
        if tokens < cost:
            state.tokens = tokens
            state.last_refill = float(now)
            self.store.set(key, state)
            return False
        state.tokens = tokens - cost
        state.last_refill = float(now)
        self.store.set(key, state)
        return True

    def remaining(self, key, now):
        state = self.store.get(key)
        if state is None:
            return self.capacity
        return self._refilled(state, now)
