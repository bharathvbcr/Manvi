from merger import merge_configs


def test_recursive_and_delete():
    base = {"db": {"host": "localhost", "port": 5432, "debug": True}, "tags": ["a"]}
    override = {"db": {"port": 6432, "debug": "!delete"}, "tags": ["b"]}
    merged = merge_configs(base, override)
    assert merged["db"] == {"host": "localhost", "port": 6432}, f"got {merged['db']}"
    assert merged["tags"] == ["b"]
    merged["db"]["host"] = "mutated"
    assert base["db"]["host"] == "localhost", "base was mutated"


if __name__ == "__main__":
    test_recursive_and_delete()
    print("OK")
