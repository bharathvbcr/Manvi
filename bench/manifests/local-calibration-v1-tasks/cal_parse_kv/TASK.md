Fix `parse_kv(text)` in `kvparse.py`.

Requirements:
1. Ignore blank lines and lines whose first non-whitespace character is `#`.
2. Split each non-empty, non-comment line on the FIRST `=` only so values containing `=` (such as URLs or base64 tokens) are preserved intact.
3. Strip leading/trailing whitespace from both key and value.
4. Raise `ValueError` if a non-comment line has no `=` or an empty key.

Run `python3 -m unittest test_kvparse.py` to check your fix. Do not modify `test_kvparse.py`.
