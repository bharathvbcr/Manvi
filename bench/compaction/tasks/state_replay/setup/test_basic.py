from replay import replay_events


def test_idempotent_ordered_snapshot():
    events = [
        {"seq": 3, "event_id": "e3", "op": "inc", "key": "x", "value": 5},
        {"seq": 1, "event_id": "e1", "op": "set", "key": "old", "value": 99},
        {"seq": 2, "event_id": "e2", "op": "snapshot", "value": {"x": 1}},
        {"seq": 3, "event_id": "e3", "op": "inc", "key": "x", "value": 5},
    ]
    state = replay_events(events)
    assert state == {"x": 6}, f"got {state}"


if __name__ == "__main__":
    test_idempotent_ordered_snapshot()
    print("OK")
