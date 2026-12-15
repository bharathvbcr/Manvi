import sys
from limiter import TokenBucketLimiter

bad = 0

def check(name, cond, detail=""):
    global bad
    if not cond:
        print(f"FAIL {name}: {detail}")
        bad += 1

# 1. Per-key isolation
lim = TokenBucketLimiter(capacity=2, refill_rate=1.0)
check("alice_1", lim.allow("alice", now=0.0, cost=2.0) is True)
check("alice_empty", lim.allow("alice", now=0.0, cost=1.0) is False)
check("bob_isolated", lim.allow("bob", now=0.0, cost=2.0) is True)

# 2. Refill clamped to capacity
lim2 = TokenBucketLimiter(capacity=5, refill_rate=2.0)
lim2.allow("k", now=0.0, cost=1.0)
rem = lim2.remaining("k", now=100.0)
check("refill_clamp", abs(rem - 5.0) < 1e-9, f"got {rem}")
check("burst_capped", lim2.allow("k", now=100.0, cost=5.0) is True)
check("no_overflow_tokens", lim2.allow("k", now=100.0, cost=0.1) is False)

# 3. Backward clock skew does not drain tokens
lim3 = TokenBucketLimiter(capacity=3, refill_rate=1.0)
lim3.allow("k", now=10.0, cost=1.0)
rem_skew = lim3.remaining("k", now=5.0)
check("clock_skew_remaining", abs(rem_skew - 2.0) < 1e-9, f"got {rem_skew}")
check("clock_skew_allow", lim3.allow("k", now=5.0, cost=2.0) is True)
check("clock_skew_no_regress_ts", abs(lim3.remaining("k", now=11.0) - 1.0) < 1e-9)

# 4. Non-positive cost raises ValueError
for bad_cost in (0, -1, -0.5):
    try:
        lim3.allow("k", now=12.0, cost=bad_cost)
        check(f"reject_cost_{bad_cost}", False, "did not raise ValueError")
    except ValueError:
        pass

# 5. Unseen key remaining does not mutate store
lim4 = TokenBucketLimiter(capacity=4, refill_rate=0.5)
check("unseen_remaining", abs(lim4.remaining("ghost", now=0.0) - 4.0) < 1e-9)
check("unseen_still_full", lim4.allow("ghost", now=10.0, cost=4.0) is True)

sys.exit(1 if bad else 0)
