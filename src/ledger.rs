//! Core engine: atomic, idempotent, double-entry posting in integer minor units.
use serde::{Deserialize, Serialize};
use std::collections::HashMap;
use std::fmt;
use std::fs::{File, OpenOptions};
use std::io::Write;

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, PartialOrd, Ord, Serialize, Deserialize)]
pub struct AccountId(pub u64);

#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, Serialize, Deserialize)]
pub struct Currency(pub [u8; 3]);
impl Currency {
    pub const USD: Currency = Currency(*b"USD");
    pub fn parse(s: &str) -> Option<Currency> {
        let b = s.as_bytes();
        if b.len() == 3 && b.iter().all(|c| c.is_ascii_alphabetic()) {
            Some(Currency([b[0].to_ascii_uppercase(), b[1].to_ascii_uppercase(), b[2].to_ascii_uppercase()]))
        } else {
            None
        }
    }
    pub fn code(&self) -> String {
        String::from_utf8_lossy(&self.0).into_owned()
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub enum Side {
    Debit,
    Credit,
}

/// Debit amounts are positive, credit amounts negative; every txn sums to zero.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct Entry {
    pub account: AccountId,
    pub amount: i64,
}
impl Entry {
    pub fn debit(account: AccountId, amt: i64) -> Self {
        Self { account, amount: amt }
    }
    pub fn credit(account: AccountId, amt: i64) -> Self {
        Self { account, amount: amt.saturating_neg() }
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Error {
    EmptyTxn,
    InvalidAmount,
    Unbalanced(i64),
    UnknownAccount(AccountId),
    CurrencyMismatch,
    InsufficientFunds { account: AccountId, short: i64 },
    IdempotencyConflict,
    Overflow,
    NoRate,
    BadRequest(String),
    Io(String),
}
impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{:?}", self)
    }
}
impl std::error::Error for Error {}

#[derive(Clone, Debug, Serialize, Deserialize)]
pub struct Account {
    pub id: AccountId,
    pub name: String,
    pub normal: Side,
    pub currency: Currency,
    /// Lowest allowed natural balance (0 = no overdraft).
    pub min_natural: i64,
    balance: i64, // debits - credits
}
impl Account {
    /// Balance in the account's natural direction (customer funds are positive).
    pub fn natural(&self) -> i64 {
        match self.normal {
            Side::Debit => self.balance,
            Side::Credit => self.balance.saturating_neg(),
        }
    }
}

#[derive(Clone, Debug, Serialize, Deserialize)]
pub struct Txn {
    pub id: u64,
    pub key: String,
    pub memo: String,
    pub entries: Vec<Entry>,
}

#[derive(Default)]
pub struct Ledger {
    accounts: HashMap<AccountId, Account>,
    txns: Vec<Txn>,
    idem: HashMap<String, u64>,
    by_name: HashMap<String, AccountId>,
    rate_log: Vec<(Currency, Currency, i64)>,
    jlen: u64,
    defer_sync: bool,
    dirty: bool,
    snap_path: Option<String>,
    journal: Option<File>,
    next: u64,
}

#[derive(Serialize, Deserialize)]
enum Rec {
    Open { name: String, normal: Side, currency: Currency, min_natural: i64 },
    Post { key: String, memo: String, entries: Vec<Entry> },
    Rate { from: Currency, to: Currency, rate: i64 },
}

/// Point-in-time state; the journal is replayed only from `offset`.
#[derive(Serialize, Deserialize)]
struct Snap {
    accounts: Vec<Account>,
    txns: Vec<Txn>,
    rates: Vec<(Currency, Currency, i64)>,
    next: u64,
    offset: u64,
}

impl Ledger {
    pub fn new() -> Self {
        Self::default()
    }

    /// Load `<path>.snap` if present, then replay the journal tail. A torn final line from a crash is discarded.
    pub fn open_journal(path: &str) -> Result<Self, Error> {
        let io = |e: std::io::Error| Error::Io(e.to_string());
        let snap_path = format!("{path}.snap");
        let mut l = Ledger::new();
        let mut offset = 0u64;
        if let Ok(t) = std::fs::read_to_string(&snap_path) {
            let sn: Snap = serde_json::from_str(&t).map_err(|e| Error::Io(format!("corrupt snapshot: {e}")))?;
            offset = sn.offset;
            l.next = sn.next;
            l.rate_log = sn.rates;
            for x in &sn.txns {
                l.idem.insert(x.key.clone(), x.id);
            }
            for a in &sn.accounts {
                l.by_name.entry(a.name.clone()).or_insert(a.id);
            }
            l.txns = sn.txns;
            l.accounts = sn.accounts.into_iter().map(|a| (a.id, a)).collect();
        }
        let bytes = match std::fs::read(path) {
            Ok(b) => b,
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => Vec::new(),
            Err(e) => return Err(io(e)),
        };
        if (bytes.len() as u64) < offset {
            return Err(Error::Io("journal is shorter than its snapshot".into()));
        }
        let text = String::from_utf8(bytes[offset as usize..].to_vec()).map_err(|e| Error::Io(e.to_string()))?;
        let mut good = 0usize;
        for line in text.split_inclusive('\n') {
            if !line.ends_with('\n') {
                break;
            }
            let rec: Rec = serde_json::from_str(line.trim_end()).map_err(|e| Error::Io(format!("corrupt journal: {e}")))?;
            match rec {
                Rec::Open { name, normal, currency, min_natural } => {
                    l.try_open(&name, normal, currency, min_natural)?;
                }
                Rec::Post { key, memo, entries } => {
                    l.post(&key, &memo, entries)?;
                }
                Rec::Rate { from, to, rate } => l.rate_log.push((from, to, rate)),
            }
            good += line.len();
        }
        let f = OpenOptions::new().create(true).append(true).open(path).map_err(io)?;
        f.set_len(offset + good as u64).map_err(io)?;
        l.jlen = offset + good as u64;
        l.journal = Some(f);
        l.snap_path = Some(snap_path);
        Ok(l)
    }

    /// Atomically write a snapshot (tmp + fsync + rename). Returns the journal offset it covers.
    pub fn write_snapshot(&mut self) -> Result<u64, Error> {
        self.sync()?; // a snapshot must never point past the durable journal
        let Some(p) = &self.snap_path else { return Ok(0) };
        let io = |e: std::io::Error| Error::Io(e.to_string());
        let mut accounts: Vec<Account> = self.accounts.values().cloned().collect();
        accounts.sort_by_key(|a| a.id);
        let sn = Snap { accounts, txns: self.txns.clone(), rates: self.rate_log.clone(), next: self.next, offset: self.jlen };
        let tmp = format!("{p}.tmp");
        let mut f = File::create(&tmp).map_err(io)?;
        f.write_all(&serde_json::to_vec(&sn).map_err(|e| Error::Io(e.to_string()))?).map_err(io)?;
        f.sync_all().map_err(io)?;
        std::fs::rename(&tmp, p).map_err(io)?;
        Ok(self.jlen)
    }

    fn log(&mut self, r: &Rec) -> Result<(), Error> {
        let deferred = self.defer_sync;
        if let Some(f) = self.journal.as_mut() {
            let mut s = serde_json::to_string(r).map_err(|e| Error::Io(e.to_string()))?;
            s.push('\n');
            f.write_all(s.as_bytes()).map_err(|e| Error::Io(e.to_string()))?;
            if deferred {
                self.dirty = true;
            } else {
                f.sync_data().map_err(|e| Error::Io(e.to_string()))?;
            }
            self.jlen += s.len() as u64;
        }
        Ok(())
    }

    /// Defer fsync so a caller can group-commit: call `sync()` before acknowledging anything.
    pub fn set_deferred_sync(&mut self, on: bool) {
        self.defer_sync = on;
    }

    /// Make all journaled writes durable (no-op if nothing is pending).
    pub fn sync(&mut self) -> Result<(), Error> {
        if self.dirty {
            if let Some(f) = &self.journal {
                f.sync_data().map_err(|e| Error::Io(e.to_string()))?;
            }
            self.dirty = false;
        }
        Ok(())
    }

    pub fn record_rate(&mut self, from: Currency, to: Currency, rate: i64) -> Result<(), Error> {
        self.log(&Rec::Rate { from, to, rate })?;
        self.rate_log.push((from, to, rate));
        Ok(())
    }

    pub fn rate_log(&self) -> &[(Currency, Currency, i64)] {
        &self.rate_log
    }

    pub fn try_open(&mut self, name: &str, normal: Side, currency: Currency, min_natural: i64) -> Result<AccountId, Error> {
        self.log(&Rec::Open { name: name.into(), normal, currency, min_natural })?;
        self.next += 1;
        let id = AccountId(self.next);
        self.accounts.insert(id, Account { id, name: name.into(), normal, currency, min_natural, balance: 0 });
        self.by_name.entry(name.into()).or_insert(id);
        Ok(id)
    }

    /// Infallible for in-memory ledgers; panics only if the journal cannot be written.
    pub fn open(&mut self, name: &str, normal: Side, currency: Currency, min_natural: i64) -> AccountId {
        self.try_open(name, normal, currency, min_natural).expect("journal write failed")
    }

    pub fn get_or_open(&mut self, name: &str, normal: Side, currency: Currency, min_natural: i64) -> Result<AccountId, Error> {
        match self.by_name.get(name) {
            Some(&id) => Ok(id),
            None => self.try_open(name, normal, currency, min_natural),
        }
    }

    pub fn currency(&self, id: AccountId) -> Option<Currency> {
        self.accounts.get(&id).map(|a| a.currency)
    }

    /// Write-ahead: validate fully, journal, then apply. Each currency must net to zero, so an FX
    /// conversion is one atomic posting. Replays with the same key are no-ops.
    pub fn post(&mut self, key: &str, memo: &str, entries: Vec<Entry>) -> Result<u64, Error> {
        if let Some(&id) = self.idem.get(key) {
            return if self.txns[(id - 1) as usize].entries == entries { Ok(id) } else { Err(Error::IdempotencyConflict) };
        }
        if entries.is_empty() {
            return Err(Error::EmptyTxn);
        }
        let mut sums: HashMap<Currency, i64> = HashMap::new();
        let mut deltas: HashMap<AccountId, i64> = HashMap::new();
        for e in &entries {
            if e.amount == 0 {
                return Err(Error::InvalidAmount);
            }
            let acc = self.accounts.get(&e.account).ok_or(Error::UnknownAccount(e.account))?;
            let s = sums.entry(acc.currency).or_insert(0);
            *s = s.checked_add(e.amount).ok_or(Error::Overflow)?;
            let d = deltas.entry(e.account).or_insert(0);
            *d = d.checked_add(e.amount).ok_or(Error::Overflow)?;
        }
        if let Some(s) = sums.values().find(|s| **s != 0) {
            return Err(Error::Unbalanced(*s));
        }
        let mut ids: Vec<AccountId> = deltas.keys().copied().collect();
        ids.sort();
        for id in &ids {
            let a = &self.accounts[id];
            let nb = a.balance.checked_add(deltas[id]).ok_or(Error::Overflow)?;
            let nat = match a.normal {
                Side::Debit => nb,
                Side::Credit => nb.checked_neg().ok_or(Error::Overflow)?,
            };
            if nat < a.min_natural {
                return Err(Error::InsufficientFunds { account: *id, short: a.min_natural.saturating_sub(nat) });
            }
        }
        self.log(&Rec::Post { key: key.into(), memo: memo.into(), entries: entries.clone() })?;
        for id in &ids {
            if let Some(a) = self.accounts.get_mut(id) {
                a.balance += deltas[id];
            }
        }
        let id = self.txns.len() as u64 + 1;
        self.txns.push(Txn { id, key: key.into(), memo: memo.into(), entries });
        self.idem.insert(key.into(), id);
        Ok(id)
    }

    pub fn balance(&self, id: AccountId) -> Option<i64> {
        self.accounts.get(&id).map(|a| a.natural())
    }
    pub fn txns(&self) -> &[Txn] {
        &self.txns
    }
    /// Always zero if the engine is sound.
    pub fn trial_balance(&self) -> i64 {
        self.accounts.values().map(|a| a.balance).sum()
    }
    pub fn account_amounts(&self, id: AccountId) -> Vec<i64> {
        self.txns
            .iter()
            .flat_map(|t| t.entries.iter())
            .filter(|e| e.account == id)
            .map(|e| e.amount.abs())
            .collect()
    }
}

pub fn fmt_money(minor: i64) -> String {
    let a = minor.unsigned_abs();
    format!("{}{}.{:02}", if minor < 0 { "-" } else { "" }, a / 100, a % 100)
}
