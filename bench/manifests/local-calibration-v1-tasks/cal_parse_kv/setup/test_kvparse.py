import unittest
from kvparse import parse_kv


class TestKVParse(unittest.TestCase):
    def test_basic(self):
        self.assertEqual(parse_kv("a=1\nb=two\n"), {"a": "1", "b": "two"})

    def test_comments_and_equals_in_value(self):
        text = "# header\n  # indented\nurl = https://example.com?a=1&b=2\n\n"
        self.assertEqual(parse_kv(text), {"url": "https://example.com?a=1&b=2"})


if __name__ == "__main__":
    unittest.main()
