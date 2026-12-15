//! Lending: amortization (integer minor units) and ledger-backed disbursement/repayment.
use crate::ledger::*;
use crate::platform::Platform;

#[derive(serde::Serialize, serde::Deserialize)]
pub struct Loan {
    pub principal: i64,
    pub annual_bps: u32,
    pub months: u32,
}

#[derive(Clone, Debug, PartialEq, Eq, serde::Serialize)]
pub struct Installment {
    pub n: u32,
    pub payment: i64,
    pub interest: i64,
    pub principal: i64,
    pub balance: i64,
}

/// Level-payment schedule; the final installment absorbs rounding so balance ends at exactly 0.
pub fn schedule(l: &Loan) -> Vec<Installment> {
    if l.months == 0 || l.principal <= 0 {
        return vec![];
    }
    let n = l.months as i32;
    let r = l.annual_bps as f64 / 10_000.0 / 12.0;
    let p = l.principal as f64;
    let pay = if r == 0.0 { (p / n as f64).ceil() } else { p * r / (1.0 - (1.0 + r).powi(-n)) };
    let pay = pay.round() as i64;
    let (mut bal, mut out) = (l.principal, Vec::new());
    for k in 1..=l.months {
        let interest = (bal as f64 * r).round() as i64;
        let (princ, payment) = if k == l.months {
            (bal, bal + interest)
        } else {
            let pr = (pay - interest).clamp(0, bal);
            (pr, pr + interest)
        };
        bal -= princ;
        out.push(Installment { n: k, payment, interest, principal: princ, balance: bal });
    }
    out
}

impl Platform {
    pub fn disburse(&mut self, acct: AccountId, principal: i64, key: &str) -> Result<u64, Error> {
        if principal <= 0 {
            return Err(Error::InvalidAmount);
        }
        self.ledger.post(key, "loan disbursement", vec![Entry::debit(self.loans, principal), Entry::credit(acct, principal)])
    }

    pub fn repay(&mut self, acct: AccountId, i: &Installment, key: &str) -> Result<u64, Error> {
        let mut e = vec![Entry::debit(acct, i.payment)];
        if i.principal > 0 {
            e.push(Entry::credit(self.loans, i.principal));
        }
        if i.interest > 0 {
            e.push(Entry::credit(self.interest, i.interest));
        }
        self.ledger.post(key, "loan repayment", e)
    }
}
