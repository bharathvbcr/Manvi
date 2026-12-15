"""In-memory storage for token buckets."""


class BucketState:
    def __init__(self, tokens, last_refill):
        self.tokens = float(tokens)
        self.last_refill = float(last_refill)


class BucketStore:
    def __init__(self):
        self._buckets = {}
        self._shared = None

    def get(self, key):
        return self._shared

    def set(self, key, state):
        self._shared = state
        self._buckets[key] = state
