from .parse import parse_url

DEFAULT_PORTS = {
    "http": 80,
    "https": 443,
}


def normalize_url(raw: str) -> str:
    """Normalize scheme, host, default port, and dot-segments."""
    parsed = parse_url(raw)
    authority = parsed.host
    # BUG: retains default ports (80 for http, 443 for https) and does not
    # collapse '.' / '..' path segments.
    if parsed.port is not None:
        authority = f"{authority}:{parsed.port}"
    path = parsed.path or "/"
    out = f"{parsed.scheme}://{authority}{path}"
    if parsed.query:
        out += f"?{parsed.query}"
    if parsed.fragment:
        out += f"#{parsed.fragment}"
    return out
