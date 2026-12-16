from urlnorm.normalize import normalize_url

cases = [
    ("HTTP://Example.COM:80/a/b/../c?k=1#frag", "http://example.com/a/c?k=1#frag"),
    ("https://Example.com:443/x/./y/../z", "https://example.com/x/z"),
    ("http://example.com:8080/a/./b", "http://example.com:8080/a/b"),
    ("https://example.com:8443/a/b/../", "https://example.com:8443/a/"),
    ("http://example.com:80", "http://example.com/"),
    ("https://example.com:443/a/b/../../..", "https://example.com/"),
]

for raw, want in cases:
    got = normalize_url(raw)
    assert got == want, f"normalize_url({raw!r}) = {got!r}, want {want!r}"
    assert normalize_url(got) == want, f"idempotency failed for {got!r}"
