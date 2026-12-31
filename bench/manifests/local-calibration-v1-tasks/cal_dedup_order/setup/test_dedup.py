import unittest
from dedup import dedup_preserve_order


class TestDedup(unittest.TestCase):
    def test_preserves_order(self):
        self.assertEqual(dedup_preserve_order(["b", "a", "b", "c", "a"]), ["b", "a", "c"])

    def test_ignore_case_keeps_first_casing(self):
        self.assertEqual(dedup_preserve_order(["Foo", "bar", "foo", "BAR"], ignore_case=True), ["Foo", "bar"])


if __name__ == "__main__":
    unittest.main()
