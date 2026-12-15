use std::collections::BTreeMap;

use crate::parser::Entry;

pub fn reconcile(entries: &[Entry]) -> Result<BTreeMap<String, i64>, String> {
    let mut tx_sums: BTreeMap<&str, i64> = BTreeMap::new();
    let mut balances: BTreeMap<String, i64> = BTreeMap::new();

    for e in entries {
        let tx_sum = tx_sums.entry(e.tx_id.as_str()).or_insert(0);
        *tx_sum = tx_sum
            .checked_add(e.cents)
            .ok_or_else(|| format!("overflow in transaction {}", e.tx_id))?;

        let acct_bal = balances.entry(e.account.clone()).or_insert(0);
        *acct_bal = acct_bal
            .checked_add(e.cents)
            .ok_or_else(|| format!("overflow in account {}", e.account))?;
    }

    for (tx_id, sum) in tx_sums {
        if sum != 0 {
            return Err(format!("unbalanced transaction {}: net {}", tx_id, sum));
        }
    }

    Ok(balances)
}
