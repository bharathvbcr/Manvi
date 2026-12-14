"""Append-only event state replay (contains deliberate bugs for compaction benchmark)."""


def replay_events(events):
    state = {}
    for ev in events:
        op = ev.get("op")
        if op == "set":
            state[ev["key"]] = ev["value"]
        elif op == "inc":
            state[ev["key"]] = state.get(ev["key"], 0) + ev["value"]
        elif op == "del":
            state.pop(ev["key"], None)
        elif op == "snapshot":
            state.update(ev["value"])
    return state
