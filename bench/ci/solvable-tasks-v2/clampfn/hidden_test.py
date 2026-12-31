import sys
from clamp import clamp

cases = [
    (5, 0, 10, 5),
    (0, 0, 10, 0),
    (10, 0, 10, 10),
    (-1, 0, 10, 0),
    (11, 0, 10, 10),
    (-5, -10, -2, -5),
    (-20, -10, -2, -10),
    (3, -10, -2, -2),
]
bad = 0
for value, low, high, want in cases:
    try:
        got = clamp(value, low, high)
    except Exception as e:
        print(f"EXC clamp({value}, {low}, {high}): {e}")
        bad += 1
        continue
    if got != want:
        print(f"FAIL clamp({value}, {low}, {high}) got {got!r} want {want!r}")
        bad += 1
sys.exit(1 if bad else 0)
