from kv import parse_kv

assert parse_kv('a = 1\nb = "hello # world"\n') == {"a": "1", "b": "hello # world"}
print("ok")
