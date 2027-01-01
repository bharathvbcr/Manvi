`python3 test_kv.py` fails.

Implement `parse_kv(text)` in `kv.py` to parse `key=value` configuration lines:
- Ignore blank lines and `#` comments outside double quotes.
- Support double-quoted values with `\"`, `\\`, and `\n` escapes; preserve `#` inside quotes.
- Strip unquoted leading/trailing whitespace around keys and values.
- Raise `ValueError` on missing `=`, empty key, duplicate key, or unterminated quote.

Do not modify `test_kv.py`.
