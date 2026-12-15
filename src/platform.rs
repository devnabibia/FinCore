//! Banking, payments and FX on top of the ledger.
use crate::fx::Rates;
use crate::ledger::*;

const UNBOUNDED: i64 = i64::MIN / 2;

pub struct Platform {
    pub ledger: Ledger,
    pub rates: Rates,
    /// USD system accounts (other currencies are created on demand).
    pub cash: AccountId,
    pub fees: AccountId,
    pub loans: AccountId,
    pub interest: AccountId,
}

impl Default for Platform {
    fn default() -> Self {
        Self::new()
    }
}

impl Platform {
    pub fn new() -> Self {
        Self::with_ledger(Ledger::new()).expect("in-memory ledger cannot fail")
    }

    /// Persistent platform backed by a journal file; state is rebuilt by replay.
    pub fn open(path: &str) -> Result<Self, Error> {
        Self::with_ledger(Ledger::open_journal(path)?)
    }

    fn with_ledger(ledger: Ledger) -> Result<Self, Error> {
        let mut p = Self { ledger, rates: Rates::default(), cash: AccountId(0), fees: AccountId(0), loans: AccountId(0), interest: AccountId(0) };
        let u = Currency::USD;
        p.cash = p.sys("settlement:cash", Side::Debit, UNBOUNDED, u)?;
        p.fees = p.sys("revenue:fees", Side::Credit, 0, u)?;
        p.loans = p.sys("asset:loans", Side::Debit, 0, u)?;
        p.interest = p.sys("revenue:interest", Side::Credit, 0, u)?;
        for (f, t, r) in p.ledger.rate_log().to_vec() {
            p.rates.set(f, t, r as i128)?; // replay: later entries win
        }
        Ok(p)
    }

    /// Rates are journaled, so they survive restarts.
    pub fn set_rate(&mut self, from: Currency, to: Currency, rate: i128) -> Result<(), Error> {
        if rate <= 0 || from == to {
            return Err(Error::BadRequest("rate must be positive between distinct currencies".into()));
        }
        self.ledger.record_rate(from, to, i64::try_from(rate).map_err(|_| Error::Overflow)?)?;
        self.rates.set(from, to, rate)
    }

    /// Checkpoint state so restarts replay only the journal tail.
    pub fn snapshot(&mut self) -> Result<u64, Error> {
        self.ledger.write_snapshot()
    }

    fn sys(&mut self, prefix: &str, side: Side, min: i64, c: Currency) -> Result<AccountId, Error> {
        self.ledger.get_or_open(&format!("{prefix}:{}", c.code()), side, c, min)
    }

    pub fn open_customer(&mut self, name: &str) -> AccountId {
        self.open_customer_in(name, Currency::USD).expect("journal write failed")
    }

    pub fn open_customer_in(&mut self, name: &str, c: Currency) -> Result<AccountId, Error> {
        self.ledger.try_open(&format!("cust:{name}"), Side::Credit, c, 0)
    }

    fn pos(amount: i64) -> Result<i64, Error> {
        if amount > 0 { Ok(amount) } else { Err(Error::InvalidAmount) }
    }

    fn ccy(&self, a: AccountId) -> Result<Currency, Error> {
        self.ledger.currency(a).ok_or(Error::UnknownAccount(a))
    }

    pub fn deposit(&mut self, acct: AccountId, amount: i64, key: &str) -> Result<u64, Error> {
        let (a, c) = (Self::pos(amount)?, self.ccy(acct)?);
        let cash = self.sys("settlement:cash", Side::Debit, UNBOUNDED, c)?;
        self.ledger.post(key, "deposit", vec![Entry::debit(cash, a), Entry::credit(acct, a)])
    }

    pub fn withdraw(&mut self, acct: AccountId, amount: i64, key: &str) -> Result<u64, Error> {
        let (a, c) = (Self::pos(amount)?, self.ccy(acct)?);
        let cash = self.sys("settlement:cash", Side::Debit, UNBOUNDED, c)?;
        self.ledger.post(key, "withdrawal", vec![Entry::debit(acct, a), Entry::credit(cash, a)])
    }

    /// Same-currency payment with optional fee, one atomic posting.
    pub fn transfer(&mut self, from: AccountId, to: AccountId, amount: i64, fee: i64, key: &str) -> Result<u64, Error> {
        let a = Self::pos(amount)?;
        if fee < 0 {
            return Err(Error::InvalidAmount);
        }
        let total = a.checked_add(fee).ok_or(Error::Overflow)?;
        let mut e = vec![Entry::debit(from, total), Entry::credit(to, a)];
        if fee > 0 {
            let c = self.ccy(from)?;
            let fees = self.sys("revenue:fees", Side::Credit, 0, c)?;
            e.push(Entry::credit(fees, fee));
        }
        self.ledger.post(key, "transfer", e)
    }

    /// Cross-currency conversion through per-currency FX position accounts. Returns (txn id, amount received).
    pub fn convert(&mut self, from: AccountId, to: AccountId, amount: i64, key: &str) -> Result<(u64, i64), Error> {
        let a = Self::pos(amount)?;
        let (fc, tc) = (self.ccy(from)?, self.ccy(to)?);
        if fc == tc {
            return Err(Error::BadRequest("accounts share a currency; use transfer".into()));
        }
        let out = self.rates.convert(a, fc, tc)?;
        if out <= 0 {
            return Err(Error::InvalidAmount);
        }
        let (pf, pt) = (self.sys("fx:pos", Side::Debit, UNBOUNDED, fc)?, self.sys("fx:pos", Side::Debit, UNBOUNDED, tc)?);
        let id = self.ledger.post(key, "fx", vec![Entry::debit(from, a), Entry::credit(pf, a), Entry::debit(pt, out), Entry::credit(to, out)])?;
        Ok((id, out))
    }
}
