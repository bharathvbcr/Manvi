use std::collections::BTreeMap;

use crate::parser::Entry;

pub fn reconcile(entries: &[Entry]) -> Result<BTreeMap<String, i64>, String> {
    let mut balances: BTreeMap<String, i64> = BTreeMap::new();
    // Bug: never verifies per-transaction zero-sum balance and ignores overflow.
    for e in entries {
        *balances.entry(e.account.clone()).or_insert(0) += e.cents;
    }
    Ok(balances)
}
