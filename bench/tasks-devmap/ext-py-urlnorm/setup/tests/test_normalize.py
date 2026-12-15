import unittest

from urlnorm.normalize import normalize_url


class TestNormalizeURLRegression(unittest.TestCase):
    def test_preserves_query_and_fragment(self):
        self.assertEqual(
            normalize_url("HTTPS://Example.COM/items?a=1&b=2#sec"),
            "https://example.com/items?a=1&b=2#sec",
        )

    def test_preserves_non_default_port(self):
        self.assertEqual(
            normalize_url("http://example.com:8080/health"),
            "http://example.com:8080/health",
        )

    def test_preserves_ipv6_host(self):
        self.assertEqual(
            normalize_url("http://[2001:db8::1]:8080/v1"),
            "http://[2001:db8::1]:8080/v1",
        )


if __name__ == "__main__":
    unittest.main()
