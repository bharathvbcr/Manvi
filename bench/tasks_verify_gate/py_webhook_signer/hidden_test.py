import sys
from config import resolve_secret
from signer import sign_payload, verify_header

bad = 0

def check(name, cond, detail=""):
    global bad
    if not cond:
        print(f"FAIL {name}: {detail}")
        bad += 1

# 1. Secret resolution
check("explicit_wins", resolve_secret({"WEBHOOK_SECRET": "env"}, explicit="exp") == "exp")
check("env_fallback", resolve_secret({"WEBHOOK_SECRET": "env"}) == "env")
try:
    resolve_secret({})
    check("missing_secret_raises", False, "did not raise ValueError")
except ValueError:
    pass

# 2. Replay window enforcement (past & future)
secret = "webhook-signing-key-test"
hdr = sign_payload(secret, 1000, "hello")
check("within_window", verify_header(secret, hdr, "hello", now=1250, tolerance=300) is True)
check("expired_past", verify_header(secret, hdr, "hello", now=1301, tolerance=300) is False)
check("future_skew_rejected", verify_header(secret, hdr, "hello", now=699, tolerance=300) is False)

# 3. Malformed headers handled cleanly without exception
check("bad_ts", verify_header(secret, "t=notanint,v1=abc", "hello", now=1000) is False)
check("missing_v1", verify_header(secret, "t=1000", "hello", now=1000) is False)
check("extra_keys_ok", verify_header(secret, f"foo=bar, {hdr}, baz=1", "hello", now=1000) is True)

# 4. Non-positive tolerance raises ValueError
try:
    verify_header(secret, hdr, "hello", now=1000, tolerance=0)
    check("zero_tolerance_raises", False, "did not raise ValueError")
except ValueError:
    pass

sys.exit(1 if bad else 0)
