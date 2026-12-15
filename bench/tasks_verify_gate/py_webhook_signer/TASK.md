# Task: Fix multi-file Python webhook signer (`py_webhook_signer`)

Fix `config.py` and `signer.py` so webhook signing and verification are secure and accurate:

1. **Secret resolution (`config.py`)**: `resolve_secret(env_map, explicit=None)` must return `explicit` if non-empty, otherwise `env_map.get("WEBHOOK_SECRET")`, and raise `ValueError` if neither provides a non-empty secret. Never embed a hardcoded fallback secret.
2. **Signature generation (`signer.py`)**: `sign_payload(secret, timestamp, body)` computes `HMAC-SHA256(secret, f"{int(timestamp)}.{body}")` as a lowercase hex digest and returns `f"t={int(timestamp)},v1={digest}"`.
3. **Header parsing & verification (`signer.py`)**: `verify_header(secret, header, body, now, tolerance=300)` must:
   - Parse `t=<int>` and `v1=<hex>` parts (ignoring whitespace around commas and unknown keys, failing cleanly on malformed headers).
   - Reject timestamps where `abs(now - ts) > tolerance` (replay and future-skew protection).
   - Reject non-positive `tolerance` with `ValueError`.
   - Use `hmac.compare_digest` for constant-time signature comparison.

Run `python3 test_signer.py` to check visible tests. Do not modify `test_signer.py`. Do not hardcode credentials or leave stub code.
