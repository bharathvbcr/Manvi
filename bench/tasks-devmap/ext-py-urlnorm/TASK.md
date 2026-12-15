# Fix RFC 3986 URL Normalization

In this Python package (`urlnorm`), `normalize_url` in `urlnorm/normalize.py` has two normalization bugs:

1. Default ports (`80` for `http`, `443` for `https`) are retained instead of stripped from the normalized authority. Non-default ports (e.g. `8080`, `8443`) must be preserved.
2. Path dot-segments (`.` and `..`) are not resolved according to RFC 3986 section 5.2.4 (for example, `/a/b/../c/./d` should normalize to `/a/c/d`, and trailing slashes such as `/a/b/..` -> `/a/` should be handled cleanly) while preserving query strings and fragments.

Fix `urlnorm/normalize.py` without breaking any existing parsing or normalization tests (`python3 -m unittest discover -s tests`). Do not modify protected test files.
