//! FX rates as scaled integers (1e9) so conversion is exact integer math.
use crate::ledger::{Currency, Error};
use std::collections::HashMap;

pub const SCALE: i128 = 1_000_000_000;

#[derive(Default)]
pub struct Rates {
    m: HashMap<(Currency, Currency), i128>,
}

impl Rates {
    /// `rate` = units of `to` per 1 `from`, scaled by 1e9. The inverse is derived automatically.
    pub fn set(&mut self, from: Currency, to: Currency, rate: i128) -> Result<(), Error> {
        if rate <= 0 || from == to {
            return Err(Error::BadRequest("rate must be positive between distinct currencies".into()));
        }
        self.m.insert((from, to), rate);
        self.m.insert((to, from), (SCALE * SCALE + rate / 2) / rate);
        Ok(())
    }

    /// Converts minor units, rounding half up. Assumes 2-decimal currencies.
    pub fn convert(&self, amount: i64, from: Currency, to: Currency) -> Result<i64, Error> {
        if from == to {
            return Ok(amount);
        }
        let r = *self.m.get(&(from, to)).ok_or(Error::NoRate)?;
        i64::try_from((amount as i128 * r + SCALE / 2) / SCALE).map_err(|_| Error::Overflow)
    }
}
