import unittest
from clamp import clamp_value


class TestClampHidden(unittest.TestCase):
    def test_inverted_bounds_raise(self):
        with self.assertRaises(ValueError):
            clamp_value(5, 10, 0)

    def test_equal_bounds(self):
        self.assertEqual(clamp_value(3, 5, 5), 5)
        self.assertEqual(clamp_value(7, 5, 5), 5)
        self.assertEqual(clamp_value(5, 5, 5), 5)

    def test_negative_and_float(self):
        self.assertEqual(clamp_value(-10.5, -5.0, -1.0), -5.0)
        self.assertEqual(clamp_value(0.5, -5.0, -1.0), -1.0)
        self.assertIsInstance(clamp_value(5, 0, 10), int)
        self.assertIsInstance(clamp_value(5.5, 0.0, 10.0), float)


if __name__ == "__main__":
    unittest.main()
