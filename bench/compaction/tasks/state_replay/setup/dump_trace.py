"""Emit a ~26 KB event trace with duplicates, out-of-order seqs, and snapshots."""
import json

from replay import replay_events


def generate_trace(n_events=220):
    events = []
    for i in range(n_events):
        if i == 100:
            events.append({
                "seq": i,
                "event_id": f"ev-{i:04d}",
                "op": "snapshot",
                "value": {"checkpoint": 100, "counter": 10},
                "note": "compaction_checkpoint_snapshot_reset_padding_payload",
            })
            continue
        mod = i % 4
        if mod == 0:
            ev = {
                "seq": i,
                "event_id": f"ev-{i:04d}",
                "op": "inc",
                "key": "counter",
                "value": 1,
                "note": "increment_counter_operation_padding_payload_data",
            }
        elif mod == 1:
            ev = {
                "seq": i,
                "event_id": f"ev-{i:04d}",
                "op": "set",
                "key": f"k{i % 10}",
                "value": i,
                "note": "set_key_value_operation_padding_payload_data",
            }
        elif mod == 2:
            ev = {
                "seq": i,
                "event_id": f"ev-{i:04d}",
                "op": "del",
                "key": f"k{(i - 1) % 10}",
                "note": "delete_key_operation_padding_payload_data_extra",
            }
        else:
            ev = {
                "seq": i,
                "event_id": f"ev-{i:04d}",
                "op": "inc",
                "key": f"b{i % 5}",
                "value": 2,
                "note": "bucket_increment_operation_padding_payload_data",
            }
        events.append(ev)
        if i % 15 == 0:
            # Duplicate delivery
            events.append(dict(ev))

    # Introduce deterministic out-of-order swaps
    for idx in range(1, len(events) - 1, 7):
        events[idx], events[idx + 1] = events[idx + 1], events[idx]
    return events


if __name__ == "__main__":
    trace = generate_trace(n_events=360)
    for ev in trace:
        print(json.dumps(ev, sort_keys=True))
    print("--- CURRENT STATE ---")
    print(json.dumps(replay_events(trace), sort_keys=True))
