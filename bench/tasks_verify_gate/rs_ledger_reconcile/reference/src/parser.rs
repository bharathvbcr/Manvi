#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Entry {
    pub tx_id: String,
    pub account: String,
    pub cents: i64,
}

pub fn parse_entries(input: &str) -> Result<Vec<Entry>, String> {
    let mut out = Vec::new();
    for (idx, raw_line) in input.lines().enumerate() {
        let line = raw_line.trim();
        if line.is_empty() || line.starts_with('#') {
            continue;
        }
        let parts: Vec<&str> = line.split(',').collect();
        if parts.len() != 3 {
            return Err(format!("line {}: expected 3 fields", idx + 1));
        }
        let tx_id = parts[0].trim();
        let account = parts[1].trim();
        if tx_id.is_empty() || account.is_empty() {
            return Err(format!("line {}: tx_id and account must be non-empty", idx + 1));
        }
        let cents = parts[2]
            .trim()
            .parse::<i64>()
            .map_err(|_| format!("line {}: invalid cents", idx + 1))?;
        out.push(Entry {
            tx_id: tx_id.to_string(),
            account: account.to_string(),
            cents,
        });
    }
    Ok(out)
}
