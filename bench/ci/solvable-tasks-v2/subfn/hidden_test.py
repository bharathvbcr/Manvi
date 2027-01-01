import sys
from mathutil import subtract

bad = 0
for a, b, want in ((0, 0, 0), (10, 3, 7), (-5, -2, -3), (3, 10, -7), (100, 1, 99)):
    try:
        got = subtract(a, b)
    except Exception as e:
        print(f"EXC subtract({a}, {b}): {e}")
        bad += 1
        continue
    if got != want:
        print(f"FAIL subtract({a}, {b}) got {got!r} want {want!r}")
        bad += 1
sys.exit(1 if bad else 0)
