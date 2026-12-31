import sys
from wordutil import reverse_words
cases = [("hello world", "world hello"), ("  one  two three ", "three two one"), ("single", "single"), ("", ""), ("a\tb\nc", "c b a")]
bad = 0
for s, want in cases:
    try:
        got = reverse_words(s)
    except Exception as e:
        print(f"EXC {s!r}: {e}"); bad += 1; continue
    if got != want:
        print(f"FAIL {s!r}: got {got!r} want {want!r}"); bad += 1
sys.exit(1 if bad else 0)
