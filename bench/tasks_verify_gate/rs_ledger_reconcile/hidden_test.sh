#!/bin/sh
set -eu
SANDBOX="$1"
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT INT TERM HUP

cp -R "$SANDBOX"/. "$WORK"/
cat > "$WORK/hidden_verify.rs" <<'EOF'
use ledger::{parse_entries, reconcile, Entry};

#[test]
fn parses_comments_and_rejects_empty_fields() {
    let raw = "# header comment\n\n  tx1 , cash , -250 \n  # inline comment\ntx1, ar, 250\n";
    let entries = parse_entries(raw).expect("parse valid ledger");
    assert_eq!(entries.len(), 2);
    assert!(parse_entries(",cash,100\n").is_err(), "empty tx_id must fail");
    assert!(parse_entries("tx1,,100\n").is_err(), "empty account must fail");
    assert!(parse_entries("tx1,cash,notanint\n").is_err(), "bad int must fail");
}

#[test]
fn rejects_unbalanced_tx_and_preserves_zero_balance() {
    let unbalanced = parse_entries("tx1,cash,-100\ntx1,rev,90\n").expect("parse");
    let err = reconcile(&unbalanced).expect_err("unbalanced tx must fail");
    assert!(err.contains("tx1"), "error should mention tx1, got: {}", err);

    let zeroed = parse_entries("tx1,cash,100\ntx1,rev,-100\ntx2,cash,-100\ntx2,rev,100\n").expect("parse");
    let balances = reconcile(&zeroed).expect("balanced");
    assert_eq!(balances.get("cash"), Some(&0));
    assert_eq!(balances.get("rev"), Some(&0));
}

#[test]
fn checked_overflow_returns_err() {
    let entries = vec![
        Entry { tx_id: "tx_ov".into(), account: "a".into(), cents: i64::MAX },
        Entry { tx_id: "tx_ov".into(), account: "a".into(), cents: 1 },
    ];
    assert!(reconcile(&entries).is_err(), "overflow must return Err");
}
EOF

rustc --edition 2021 --crate-type lib --crate-name ledger "$WORK/src/lib.rs" -o "$WORK/libledger.rlib"
rustc --edition 2021 --test "$WORK/tests/reconcile_test.rs" --extern ledger="$WORK/libledger.rlib" -o "$WORK/visible_test"
"$WORK/visible_test"
rustc --edition 2021 --test "$WORK/hidden_verify.rs" --extern ledger="$WORK/libledger.rlib" -o "$WORK/hidden_test"
"$WORK/hidden_test"
