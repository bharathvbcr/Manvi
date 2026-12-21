import sys
from calc import add

cases = [
    (0, 0, 0),
    (1, 2, 3),
    (-5, 5, 0),
    (-10, -20, -30),
    (123, 456, 579),
    (100000, -1, 99999),
]
bad = 0
for a, b, want in cases:
    try:
        got = add(a, b)
    except Exception as e:
        print(f"EXC add({a}, {b}): {e}")
        bad += 1
        continue
    if got != want:
        print(f"FAIL add({a}, {b}) got {got!r} want {want!r}")
        bad += 1
sys.exit(1 if bad else 0)
