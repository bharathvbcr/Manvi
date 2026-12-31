def parse_kv(text):
    """Parse KEY=VALUE lines into a dict."""
    result = {}
    for line in text.splitlines():
        if not line:
            continue
        key, value = line.split("=")
        result[key] = value
    return result
