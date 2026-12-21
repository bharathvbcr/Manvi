import sys
from kv import parse_kv

bad = 0
try:
    got = parse_kv('# comment\na = 1 # trailing\nb = "x\\ny \\"q\\" \\\\ # not comment"\n')
    want = {"a": "1", "b": 'x\ny "q" \\ # not comment'}
    if got != want:
        print(f"FAIL basic got {got!r} want {want!r}")
        bad += 1
except Exception as e:
    print(f"EXC basic: {e}")
    bad += 1

for label, raw in (
    ("dup", "k=1\nk=2\n"),
    ("unterminated", 'k="abc\n'),
    ("missing_eq", "nope\n"),
    ("empty_key", "=val\n"),
):
    try:
        parse_kv(raw)
        print(f"FAIL {label}: expected ValueError")
        bad += 1
    except ValueError:
        pass
    except Exception as e:
        print(f"FAIL {label}: expected ValueError, got {type(e).__name__}: {e}")
        bad += 1

sys.exit(1 if bad else 0)
