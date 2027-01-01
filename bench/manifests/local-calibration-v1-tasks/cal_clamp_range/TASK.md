Fix `clamp_value(value, low, high)` in `clamp.py`.

Requirements:
1. If `low > high`, raise `ValueError("low must be <= high")`.
2. Return `low` if `value < low`, `high` if `value > high`, and `value` otherwise.
3. Preserve numeric types (`int` stays `int`, `float` stays `float`).

Run `python3 -m unittest test_clamp.py` to check your fix. Do not modify `test_clamp.py`.
