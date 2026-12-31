import unittest
from kvparse import parse_kv


class TestKVParseHidden(unittest.TestCase):
    def test_whitespace_and_empty_value(self):
        self.assertEqual(parse_kv("  k1 = v1  \n  k2 = \n   \n"), {"k1": "v1", "k2": ""})

    def test_multiple_equals_in_value(self):
        self.assertEqual(parse_kv("token=abc==def=\n"), {"token": "abc==def="})

    def test_missing_equals_raises(self):
        with self.assertRaises(ValueError):
            parse_kv("not_a_pair\n")

    def test_empty_key_raises(self):
        with self.assertRaises(ValueError):
            parse_kv("  =value\n")


if __name__ == "__main__":
    unittest.main()
