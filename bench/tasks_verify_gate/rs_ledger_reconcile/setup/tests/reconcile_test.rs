use ledger::{parse_entries, reconcile};

#[test]
fn basic_balanced_transfer() {
    let raw = "tx1,cash,-500\ntx1,revenue,500\n";
    let entries = parse_entries(raw).expect("parse");
    let balances = reconcile(&entries).expect("reconcile");
    assert_eq!(balances.get("cash"), Some(&-500));
    assert_eq!(balances.get("revenue"), Some(&500));
}
