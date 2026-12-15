//! Reconciliation: match ledger postings to an external statement by reference.
use crate::ledger::Ledger;
use std::collections::HashMap;

#[derive(serde::Deserialize)]
pub struct StatementLine {
    pub reference: String,
    pub amount: i64,
}

#[derive(Debug, Default, PartialEq, Eq, serde::Serialize)]
pub struct ReconReport {
    pub matched: usize,
    /// (reference, ledger amount, statement amount)
    pub mismatched: Vec<(String, i64, i64)>,
    pub missing_external: Vec<String>,
    pub missing_ledger: Vec<String>,
}

pub fn reconcile(ledger: &Ledger, lines: &[StatementLine]) -> ReconReport {
    let mut ext: HashMap<String, i64> = lines.iter().map(|l| (l.reference.clone(), l.amount)).collect();
    let mut r = ReconReport::default();
    for t in ledger.txns() {
        let gross: i64 = t.entries.iter().map(|e| e.amount).filter(|a| *a > 0).sum();
        match ext.remove(t.key.as_str()) {
            Some(a) if a == gross => r.matched += 1,
            Some(a) => r.mismatched.push((t.key.clone(), gross, a)),
            None => r.missing_external.push(t.key.clone()),
        }
    }
    r.missing_ledger = ext.into_keys().collect();
    r.missing_ledger.sort();
    r
}
