import unittest
from dedup import dedup_preserve_order


class TestDedupHidden(unittest.TestCase):
    def test_empty(self):
        self.assertEqual(dedup_preserve_order([]), [])

    def test_mixed_types_with_ignore_case(self):
        self.assertEqual(dedup_preserve_order([1, "A", 1, "a", 2, "B"], ignore_case=True), [1, "A", 2, "B"])

    def test_case_sensitive_default(self):
        self.assertEqual(dedup_preserve_order(["A", "a", "A"]), ["A", "a"])


if __name__ == "__main__":
    unittest.main()
