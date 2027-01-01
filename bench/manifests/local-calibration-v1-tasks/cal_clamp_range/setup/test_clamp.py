import unittest
from clamp import clamp_value


class TestClamp(unittest.TestCase):
    def test_within_bounds(self):
        self.assertEqual(clamp_value(5, 0, 10), 5)

    def test_below_low(self):
        self.assertEqual(clamp_value(-3, 0, 10), 0)

    def test_above_high(self):
        self.assertEqual(clamp_value(15, 0, 10), 10)


if __name__ == "__main__":
    unittest.main()
