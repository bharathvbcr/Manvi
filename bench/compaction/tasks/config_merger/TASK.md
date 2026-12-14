# Task: Fix layered configuration merger (`merger.py`)

1. Run `python3 dump_configs.py` to inspect the full layered configuration catalog and current merge output.
2. Read `merger.py` and `test_basic.py`.
3. Fix `merge_configs(*layers)` in `merger.py` so that:
   - Nested dicts present in both base and override layers are merged recursively (not replaced wholesale).
   - A key whose override value is the string `"!delete"` is removed from the merged dict at that level.
   - Lists and scalar values replace the previous value (deep-copied so callers cannot alias input structures).
   - None of the input layer dicts or their nested containers are mutated.
4. Run `python3 test_basic.py` to verify your fix passes.
