//! FinCore: one double-entry engine. Every product is a thin layer that posts balanced entries.
pub mod api;
pub mod engine;
pub mod fx;
pub mod intel;
pub mod ledger;
pub mod lending;
pub mod platform;
pub mod recon;
pub use ledger::{Account, AccountId, Currency, Entry, Error, Ledger, Side, Txn};
pub use platform::Platform;
