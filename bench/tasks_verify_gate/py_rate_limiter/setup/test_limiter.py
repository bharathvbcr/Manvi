import unittest
from limiter import TokenBucketLimiter


class TestLimiter(unittest.TestCase):
    def test_basic_allow_and_exhaust(self):
        lim = TokenBucketLimiter(capacity=2, refill_rate=1.0)
        self.assertTrue(lim.allow("alice", now=0.0))
        self.assertTrue(lim.allow("alice", now=0.0))
        self.assertFalse(lim.allow("alice", now=0.0))

    def test_refill_after_wait(self):
        lim = TokenBucketLimiter(capacity=2, refill_rate=1.0)
        self.assertTrue(lim.allow("alice", now=0.0, cost=2.0))
        self.assertFalse(lim.allow("alice", now=0.5, cost=1.0))
        self.assertTrue(lim.allow("alice", now=1.0, cost=1.0))


if __name__ == "__main__":
    unittest.main()
