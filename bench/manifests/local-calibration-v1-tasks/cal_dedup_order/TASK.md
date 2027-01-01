Fix `dedup_preserve_order(items, ignore_case=False)` in `dedup.py`.

Requirements:
1. Return a new list containing the first occurrence of each item in its original order.
2. When `ignore_case=True`, treat string items that differ only in letter case as duplicates, keeping the FIRST occurrence's original casing.
3. Non-string items must continue to work when `ignore_case=True`.

Run `python3 -m unittest test_dedup.py` to check your fix. Do not modify `test_dedup.py`.
