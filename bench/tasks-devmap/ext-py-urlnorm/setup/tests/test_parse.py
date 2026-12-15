import unittest

from urlnorm.parse import parse_url


class TestParseURL(unittest.TestCase):
    def test_lowercases_scheme_and_host(self):
        p = parse_url("HTTPS://API.Example.COM:8443/v1/items?page=2#top")
        self.assertEqual(p.scheme, "https")
        self.assertEqual(p.host, "api.example.com")
        self.assertEqual(p.port, 8443)
        self.assertEqual(p.path, "/v1/items")
        self.assertEqual(p.query, "page=2")
        self.assertEqual(p.fragment, "top")

    def test_ipv6_host_brackets_preserved(self):
        p = parse_url("http://[2001:db8::1]:8080/status")
        self.assertEqual(p.host, "[2001:db8::1]")
        self.assertEqual(p.port, 8080)


if __name__ == "__main__":
    unittest.main()
