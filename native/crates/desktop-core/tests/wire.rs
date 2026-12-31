//! The wire shapes the Go host and this broker must agree on. The host's
//! `TestWireFixtures` reads the same file.
use desktop_core::{
    Action, DomQueryRequest, DomQueryResult, DomWriteRequest, DomWriteResult, FlowStateSnapshot,
    Node, Observation, OverlayCommand, OverlayReceipt, ReadbackResult, Receipt, SandboxManifest,
    ScriptExecutionResult, Selector,
};
use serde::{Serialize, de::DeserializeOwned};
use serde_json::{Map, Value};

/// Drops what an absent field means as well, and compares numbers by value.
fn meaning(value: Value) -> Value {
    match value {
        Value::Object(fields) => Value::Object(
            fields
                .into_iter()
                .map(|(name, v)| (name, meaning(v)))
                .filter(|(_, v)| !absent(v))
                .collect::<Map<_, _>>(),
        ),
        Value::Array(items) => items.into_iter().map(meaning).collect(),
        Value::Number(n) => n.as_f64().map_or(Value::Null, Value::from),
        other => other,
    }
}

fn absent(value: &Value) -> bool {
    match value {
        Value::Null | Value::Bool(false) => true,
        Value::String(s) => s.is_empty(),
        Value::Array(items) => items.is_empty(),
        Value::Object(fields) => fields.is_empty(),
        _ => false,
    }
}

fn round_trip<T: Serialize + DeserializeOwned>(sample: &Value) -> Value {
    let decoded: T = serde_json::from_value(sample.clone())
        .unwrap_or_else(|e| panic!("cannot decode {sample}: {e}"));
    serde_json::to_value(decoded).unwrap()
}

#[test]
fn wire_fixtures_round_trip() {
    let fixtures: Map<String, Value> =
        serde_json::from_str(include_str!("fixtures/wire.json")).unwrap();
    for (kind, samples) in fixtures {
        for sample in samples.as_array().unwrap() {
            let again = match kind.as_str() {
                "overlay_command" => round_trip::<OverlayCommand>(sample),
                "overlay_receipt" => round_trip::<OverlayReceipt>(sample),
                "dom_query_request" => round_trip::<DomQueryRequest>(sample),
                "dom_query_result" => round_trip::<DomQueryResult>(sample),
                "dom_write_request" => round_trip::<DomWriteRequest>(sample),
                "dom_write_result" => round_trip::<DomWriteResult>(sample),
                "readback_result" => round_trip::<ReadbackResult>(sample),
                "action" => round_trip::<Action>(sample),
                "receipt" => round_trip::<Receipt>(sample),
                "selector" => round_trip::<Selector>(sample),
                "observation" => round_trip::<Observation>(sample),
                "sandbox" => round_trip::<SandboxManifest>(sample),
                "script_result" => round_trip::<ScriptExecutionResult>(sample),
                "node" => round_trip::<Node>(sample),
                "flow_state" => round_trip::<FlowStateSnapshot>(sample),
                other => panic!("no type for fixture {other}"),
            };
            assert_eq!(meaning(again), meaning(sample.clone()), "{kind}");
        }
    }
}
