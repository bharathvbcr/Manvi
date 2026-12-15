"""HMAC-SHA256 webhook signature signing and verification."""
import hashlib
import hmac


def sign_payload(secret, timestamp, body):
    if not secret:
        raise ValueError("secret must not be empty")
    ts = int(timestamp)
    msg = f"{ts}.{body}".encode("utf-8")
    digest = hmac.new(secret.encode("utf-8"), msg, hashlib.sha256).hexdigest()
    return f"t={ts},v1={digest}"


def verify_header(secret, header, body, now, tolerance=300):
    if tolerance <= 0:
        raise ValueError("tolerance must be > 0")
    if not secret or not header:
        return False
    parts = {}
    for item in header.split(","):
        if "=" in item:
            k, v = item.split("=", 1)
            parts[k.strip()] = v.strip()
    if "t" not in parts or "v1" not in parts:
        return False
    try:
        ts = int(parts["t"])
    except ValueError:
        return False
    if abs(int(now) - ts) > tolerance:
        return False
    expected = sign_payload(secret, ts, body).split("v1=", 1)[1]
    return hmac.compare_digest(parts["v1"], expected)
