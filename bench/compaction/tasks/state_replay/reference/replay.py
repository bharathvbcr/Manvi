"""Append-only event state replay (reference solution)."""


def replay_events(events):
    deduped = {}
    for ev in events:
        eid = ev["event_id"]
        if eid not in deduped:
            deduped[eid] = ev

    ordered = sorted(deduped.values(), key=lambda e: (e["seq"], e["event_id"]))
    state = {}
    for ev in ordered:
        op = ev.get("op")
        if op == "set":
            state[ev["key"]] = ev["value"]
        elif op == "inc":
            state[ev["key"]] = state.get(ev["key"], 0) + ev["value"]
        elif op == "del":
            state.pop(ev["key"], None)
        elif op == "snapshot":
            state = dict(ev["value"])
    return state
