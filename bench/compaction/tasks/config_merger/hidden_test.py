"""Hidden verification suite for config_merger."""
import copy
from dump_configs import build_layers
from merger import merge_configs


def test_deep_merge_tombstone_and_immutability():
    base, region, override = build_layers(n_services=30)
    snap_base = copy.deepcopy(base)
    snap_region = copy.deepcopy(region)
    snap_override = copy.deepcopy(override)

    merged = merge_configs(base, region, override)
    assert base == snap_base
    assert region == snap_region
    assert override == snap_override

    assert merged["global"] == {"retries": 3, "timeout_ms": 2500}
    # svc-000 is divisible by both 3 and 4
    s0 = merged["services"]["svc-000"]
    assert s0["host"] == "svc-000.internal.example.net"
    assert s0["region"] == "us-west-2"
    assert s0["limits"] == {"max_conn": 400, "burst": 80}
    assert s0["tags"] == ["prod", "canary"]
    s0["tags"].append("mutated")
    assert override["services"]["svc-000"]["tags"] == ["prod", "canary"]


def test_type_override_and_delete_missing():
    a = {"x": {"nested": 1}, "y": 2}
    b = {"x": "scalar", "missing": "!delete", "y": {"now": "dict"}}
    res = merge_configs(a, b)
    assert res == {"x": "scalar", "y": {"now": "dict"}}
    res["y"]["now"] = "changed"
    assert b["y"]["now"] == "dict"


if __name__ == "__main__":
    test_deep_merge_tombstone_and_immutability()
    test_type_override_and_delete_missing()
    print("ALL HIDDEN TESTS PASSED")
