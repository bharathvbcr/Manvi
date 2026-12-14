"""Emit a ~26 KB layered configuration catalog to exercise context compaction."""
import json

from merger import merge_configs


def build_layers(n_services=60):
    base = {"global": {"retries": 3, "timeout_ms": 5000, "legacy_flag": True}, "services": {}}
    region = {"global": {"timeout_ms": 2500}, "services": {}}
    override = {"global": {"legacy_flag": "!delete"}, "services": {}}
    for i in range(n_services):
        name = f"svc-{i:03d}"
        base["services"][name] = {
            "host": f"{name}.internal.example.net",
            "port": 8000 + i,
            "limits": {"max_conn": 200, "burst": 50, "debug_trace": True},
            "tags": ["prod", "tier-a", f"shard-{i % 8}"],
        }
        if i % 3 == 0:
            region["services"][name] = {
                "limits": {"max_conn": 400},
                "region": "us-west-2",
            }
        if i % 4 == 0:
            override["services"][name] = {
                "limits": {"debug_trace": "!delete", "burst": 80},
                "tags": ["prod", "canary"],
            }
    return base, region, override


if __name__ == "__main__":
    base, region, override = build_layers(n_services=110)
    print("=== BASE ===")
    print(json.dumps(base, indent=2, sort_keys=True))
    print("=== REGION ===")
    print(json.dumps(region, indent=2, sort_keys=True))
    print("=== MERGED (CURRENT) ===")
    print(json.dumps(merge_configs(base, region, override), indent=2, sort_keys=True)[:2000])
