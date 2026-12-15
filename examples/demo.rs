use fincore::intel::outliers;
use fincore::ledger::fmt_money;
use fincore::lending::{schedule, Loan};
use fincore::recon::{reconcile, StatementLine};
use fincore::{Error, Platform};

fn main() -> Result<(), Error> {
    let mut p = Platform::new();
    let (alice, bob) = (p.open_customer("alice"), p.open_customer("bob"));

    p.deposit(alice, 500_000, "dep-1")?;
    p.transfer(alice, bob, 125_000, 150, "pay-1")?;
    p.transfer(alice, bob, 125_000, 150, "pay-1")?; // idempotent replay: no double spend
    println!("overdraft -> {:?}", p.withdraw(bob, 9_999_999, "wd-1").unwrap_err());

    let loan = Loan { principal: 1_000_000, annual_bps: 900, months: 12 };
    p.disburse(bob, loan.principal, "loan-1")?;
    let sched = schedule(&loan);
    p.repay(bob, &sched[0], "loan-1-m1")?;
    println!("installment ${}  (interest ${})", fmt_money(sched[0].payment), fmt_money(sched[0].interest));

    let report = reconcile(
        &p.ledger,
        &[
            StatementLine { reference: "dep-1".into(), amount: 500_000 },
            StatementLine { reference: "pay-1".into(), amount: 125_000 },
            StatementLine { reference: "wire-9".into(), amount: 42_000 },
        ],
    );
    println!("recon: {report:#?}");

    let amts = [1_000, 1_100, 950, 1_050, 1_020, 98_000];
    println!("flagged outliers at idx {:?}", outliers(&amts, 3.5));
    println!("alice ${}  bob ${}  fees ${}", fmt_money(p.ledger.balance(alice).unwrap()),
        fmt_money(p.ledger.balance(bob).unwrap()), fmt_money(p.ledger.balance(p.fees).unwrap()));
    println!("trial balance = {} (must be 0)", p.ledger.trial_balance());
    Ok(())
}
