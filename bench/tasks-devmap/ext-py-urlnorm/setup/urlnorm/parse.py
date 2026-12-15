from dataclasses import dataclass
from urllib.parse import urlsplit


@dataclass(frozen=True)
class ParsedURL:
    scheme: str
    host: str
    port: int | None
    path: str
    query: str
    fragment: str


def parse_url(raw: str) -> ParsedURL:
    parts = urlsplit(raw.strip())
    scheme = parts.scheme.lower()
    host = (parts.hostname or "").lower()
    if ":" in host and not host.startswith("["):
        host = f"[{host}]"
    return ParsedURL(
        scheme=scheme,
        host=host,
        port=parts.port,
        path=parts.path or "/",
        query=parts.query,
        fragment=parts.fragment,
    )
