"""Layered configuration merger (reference solution)."""
import copy

DELETE_SENTINEL = "!delete"


def merge_two(base, override):
    result = copy.deepcopy(base)
    for k, v in override.items():
        if v == DELETE_SENTINEL:
            result.pop(k, None)
        elif isinstance(v, dict) and isinstance(result.get(k), dict):
            result[k] = merge_two(result[k], v)
        else:
            result[k] = copy.deepcopy(v)
    return result


def merge_configs(*layers):
    merged = {}
    for layer in layers:
        if not layer:
            continue
        merged = merge_two(merged, layer)
    return merged
