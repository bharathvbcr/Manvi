"""Layered configuration merger (contains deliberate bugs for compaction benchmark)."""

DELETE_SENTINEL = "!delete"


def merge_two(base, override):
    result = dict(base)
    for k, v in override.items():
        result[k] = v
    return result


def merge_configs(*layers):
    merged = {}
    for layer in layers:
        if not layer:
            continue
        merged = merge_two(merged, layer)
    return merged
