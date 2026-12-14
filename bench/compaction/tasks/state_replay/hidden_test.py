"""Hidden verification suite for state_replay."""
from dump_trace import generate_trace
from replay import replay_events


def test_ordering_and_snapshot_isolation():
    snap_src = {"a": 1}
    events = [
        {"seq": 2, "event_id": "b", "op": "inc", "key": "a", "value": 3},
        {"seq": 1, "event_id": "a", "op": "snapshot", "value": snap_src},
        {"seq": 0, "event_id": "z", "op": "set", "key": "stale", "value": 100},
        {"seq": 2, "event_id": "b", "op": "inc", "key": "a", "value": 3},
        {"seq": 3, "event_id": "c", "op": "del", "key": "missing"},
        # Equal seq tie-breaker: event_id "e1" must apply before "e2"
        {"seq": 4, "event_id": "e2", "op": "set", "key": "tie", "value": "second"},
        {"seq": 4, "event_id": "e1", "op": "set", "key": "tie", "value": "first"},
    ]
    got = replay_events(events)
    assert got == {"a": 4, "tie": "second"}, f"got {got}"
    assert snap_src == {"a": 1}, "snapshot source dict was mutated"


def test_full_trace():
    trace = generate_trace(n_events=220)
    got = replay_events(trace)
    assert got["checkpoint"] == 100
    # After seq=100 snapshot (counter=10), seqs 104, 108, ..., 216 have i%4==0: 29 increments
    assert got["counter"] == 39, f"got counter={got['counter']}"
    assert "stale" not in got
    # Every set on k* (i%4==1) is followed by a del of the same key (i%4==2)
    assert all(not k.startswith("k") for k in got), f"unexpected k* keys: {got}"
    # Bucket increments (i%4==3) survive after snapshot
    assert sum(v for k, v in got.items() if k.startswith("b")) == 60, f"got {got}"


if __name__ == "__main__":
    test_ordering_and_snapshot_isolation()
    test_full_trace()
    print("ALL HIDDEN TESTS PASSED")
