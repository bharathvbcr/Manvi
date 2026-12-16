# Task: Fix multi-file Rust double-entry ledger reconciler (`rs_ledger_reconcile`)

Fix the bugs in `src/parser.rs` and `src/reconcile.rs`:

1. **Ledger line parser (`src/parser.rs`)**: `parse_entries(input: &str) -> Result<Vec<Entry>, String>` parses lines of the form `tx_id,account,cents`:
   - Skip blank lines and comment lines starting with `#` (after trimming).
   - Trim whitespace around each field.
   - Return `Err` on malformed lines (wrong field count, empty `tx_id`/`account`, or non-integer `cents`).
2. **Double-entry reconciliation (`src/reconcile.rs`)**: `reconcile(entries: &[Entry]) -> Result<BTreeMap<String, i64>, String>`:
   - Group entries by `tx_id` and verify that the sum of `cents` for every transaction equals `0`. If any transaction is unbalanced, return `Err` naming the unbalanced `tx_id`.
   - Use checked addition (`checked_add`) so integer overflow returns `Err` rather than panicking or wrapping.
   - Return a `BTreeMap<String, i64>` mapping each account to its net balance (omitting accounts only if they never appeared; zero-balance accounts that appeared must be kept).

Test with `rustc --edition 2021 --crate-type lib --crate-name ledger src/lib.rs -o /tmp/libledger.rlib && rustc --edition 2021 --test tests/reconcile_test.rs --extern ledger=/tmp/libledger.rlib -o /tmp/reconcile_test && /tmp/reconcile_test`. Do not modify `tests/reconcile_test.rs`. Do not leave `todo!()`, `unimplemented!()`, or `#[ignore]` tests.
