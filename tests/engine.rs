use fincore::intel::outliers;
use fincore::lending::{schedule, Loan};
use fincore::recon::{reconcile, StatementLine};
use fincore::*;

#[test]
fn rejects_unbalanced_and_changes_nothing() {
    let mut p = Platform::new();
    let a = p.open_customer("a");
    let r = p.ledger.post("k", "x", vec![Entry::debit(p.cash, 100), Entry::credit(a, 99)]);
    assert_eq!(r, Err(Error::Unbalanced(1)));
    assert_eq!(p.ledger.balance(a), Some(0));
    assert!(p.ledger.txns().is_empty());
}

#[test]
fn idempotency_replay_and_conflict() {
    let mut p = Platform::new();
    let a = p.open_customer("a");
    let id = p.deposit(a, 500, "k").unwrap();
    assert_eq!(p.deposit(a, 500, "k").unwrap(), id);
    assert_eq!(p.ledger.balance(a), Some(500));
    assert_eq!(p.deposit(a, 700, "k"), Err(Error::IdempotencyConflict));
}

#[test]
fn no_overdraft_and_books_balance() {
    let mut p = Platform::new();
    let (a, b) = (p.open_customer("a"), p.open_customer("b"));
    p.deposit(a, 1_000, "d").unwrap();
    assert!(matches!(p.transfer(a, b, 1_000, 1, "t"), Err(Error::InsufficientFunds { .. })));
    p.transfer(a, b, 900, 100, "t2").unwrap();
    assert_eq!(p.ledger.balance(a), Some(0));
    assert_eq!(p.ledger.balance(p.fees), Some(100));
    assert_eq!(p.ledger.trial_balance(), 0);
}

#[test]
fn loan_schedule_amortizes_to_zero() {
    for bps in [0, 450, 900, 2499] {
        let s = schedule(&Loan { principal: 1_000_001, annual_bps: bps, months: 36 });
        assert_eq!(s.last().unwrap().balance, 0);
        assert_eq!(s.iter().map(|i| i.principal).sum::<i64>(), 1_000_001);
    }
}

#[test]
fn loan_lifecycle_posts_balanced() {
    let mut p = Platform::new();
    let a = p.open_customer("a");
    let loan = Loan { principal: 100_000, annual_bps: 1_200, months: 6 };
    p.disburse(a, loan.principal, "l").unwrap();
    p.deposit(a, 10_000, "topup").unwrap();
    for i in schedule(&loan) {
        p.repay(a, &i, &format!("r{}", i.n)).unwrap();
    }
    assert_eq!(p.ledger.balance(p.loans), Some(0));
    assert_eq!(p.ledger.trial_balance(), 0);
}

#[test]
fn recon_finds_breaks() {
    let mut p = Platform::new();
    let a = p.open_customer("a");
    p.deposit(a, 100, "x").unwrap();
    p.deposit(a, 200, "y").unwrap();
    let r = reconcile(&p.ledger, &[
        StatementLine { reference: "x".into(), amount: 100 },
        StatementLine { reference: "z".into(), amount: 5 },
    ]);
    assert_eq!((r.matched, r.missing_external, r.missing_ledger), (1, vec!["y".to_string()], vec!["z".to_string()]));
}

#[test]
fn flags_outlier() {
    assert_eq!(outliers(&[1000, 1100, 950, 1050, 1020, 98000], 3.5), vec![5]);
}

fn tmp(n: &str) -> String {
    let p = std::env::temp_dir().join(format!("fincore-{n}-{}.journal", std::process::id()));
    let _ = std::fs::remove_file(&p);
    p.to_string_lossy().into_owned()
}

#[test]
fn journal_replays_and_survives_torn_write() {
    use std::io::Write;
    let path = tmp("persist");
    let (a, b);
    {
        let mut p = Platform::open(&path).unwrap();
        a = p.open_customer("a");
        b = p.open_customer("b");
        p.deposit(a, 1_000, "d").unwrap();
        p.transfer(a, b, 400, 10, "t").unwrap();
    }
    std::fs::OpenOptions::new().append(true).open(&path).unwrap().write_all(b"{\"Post\":{\"key\":\"torn").unwrap();
    {
        let mut p = Platform::open(&path).unwrap();
        assert_eq!((p.ledger.balance(a), p.ledger.balance(b), p.ledger.balance(p.fees)), (Some(590), Some(400), Some(10)));
        p.transfer(a, b, 400, 10, "t").unwrap(); // replay is a no-op after restart
        assert_eq!(p.ledger.balance(a), Some(590));
        p.deposit(a, 1, "d2").unwrap();
    }
    let p = Platform::open(&path).unwrap();
    assert_eq!(p.ledger.balance(a), Some(591));
    assert_eq!(p.ledger.trial_balance(), 0);
}

#[test]
fn fx_conversion_is_atomic_and_balanced() {
    let eur = Currency::parse("eur").unwrap();
    let mut p = Platform::new();
    p.rates.set(Currency::USD, eur, 920_000_000).unwrap();
    let a = p.open_customer("a");
    let b = p.open_customer_in("b", eur).unwrap();
    p.deposit(a, 10_000, "d").unwrap();
    assert!(matches!(p.transfer(a, b, 100, 0, "bad"), Err(Error::Unbalanced(_))));
    let (_, got) = p.convert(a, b, 10_000, "fx1").unwrap();
    assert_eq!((got, p.ledger.balance(a), p.ledger.balance(b)), (9_200, Some(0), Some(9_200)));
    p.convert(b, a, 9_200, "fx2").unwrap();
    assert_eq!(p.ledger.trial_balance(), 0);
    assert_eq!(p.convert(a, b, 1, "fx3").map(|x| x.1), Ok(1)); // 0.92 rounds up
}

#[test]
fn concurrent_transfers_conserve_money() {
    use std::sync::{Arc, Mutex};
    let p = Arc::new(Mutex::new(Platform::new()));
    let ids: Vec<AccountId> = {
        let mut g = p.lock().unwrap();
        let v: Vec<_> = (0..4).map(|i| g.open_customer(&format!("c{i}"))).collect();
        for id in &v {
            g.deposit(*id, 1_000_000, &format!("seed{}", id.0)).unwrap();
        }
        v
    };
    let hs: Vec<_> = (0..8usize)
        .map(|t| {
            let (p, ids) = (p.clone(), ids.clone());
            std::thread::spawn(move || {
                for j in 0..500usize {
                    let _ = p.lock().unwrap().transfer(ids[(t + j) % 4], ids[(t + j + 1) % 4], 10, 1, &format!("t{t}-{j}"));
                }
            })
        })
        .collect();
    hs.into_iter().for_each(|h| h.join().unwrap());
    let g = p.lock().unwrap();
    let total: i64 = ids.iter().map(|i| g.ledger.balance(*i).unwrap()).sum::<i64>() + g.ledger.balance(g.fees).unwrap();
    assert_eq!((total, g.ledger.trial_balance(), g.ledger.txns().len()), (4_000_000, 0, 4 + 4000));
}

#[test]
fn snapshot_plus_tail_replay_restores_everything() {
    let path = tmp("snap");
    let eur = Currency::parse("EUR").unwrap();
    let (a, b);
    {
        let mut p = Platform::open(&path).unwrap();
        p.set_rate(Currency::USD, eur, 920_000_000).unwrap();
        a = p.open_customer("a");
        b = p.open_customer_in("b", eur).unwrap();
        p.deposit(a, 10_000, "d1").unwrap();
        assert!(p.snapshot().unwrap() > 0);
        p.convert(a, b, 5_000, "fx").unwrap(); // lives only in the journal tail
        p.deposit(a, 7, "d2").unwrap();
    }
    let mut p = Platform::open(&path).unwrap();
    assert_eq!((p.ledger.balance(a), p.ledger.balance(b)), (Some(5_007), Some(4_600)));
    assert_eq!(p.ledger.txns().len(), 3);
    assert_eq!(p.deposit(a, 10_000, "d1").unwrap(), 1); // idempotency survives snapshot
    p.convert(a, b, 100, "fx2").unwrap(); // rate persisted, no re-set needed
    assert_eq!(p.ledger.trial_balance(), 0);
    p.snapshot().unwrap();
    let p = Platform::open(&path).unwrap();
    assert_eq!(p.ledger.balance(b), Some(4_692));
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn engine_group_commit_is_durable_consistent_and_idempotent() {
    use fincore::engine::Engine;
    let path = tmp("engine");
    let e = Engine::spawn(Platform::open(&path).unwrap());
    let a = e.run(|p| p.open_customer_in("a", Currency::USD)).await.unwrap();
    let hs: Vec<_> = (0..300)
        .map(|i| {
            let e = e.clone();
            tokio::spawn(async move {
                e.run(move |p| {
                    let k = format!("d{i}");
                    p.deposit(a, 10, &k)
                })
                .await
                .unwrap()
            })
        })
        .collect();
    for h in hs {
        h.await.unwrap();
    }
    let (x, y) = tokio::join!(e.run(move |p| p.deposit(a, 10, "d0")), e.run(move |p| p.deposit(a, 10, "d0")));
    assert_eq!(x.unwrap(), y.unwrap()); // racing duplicate keys collapse to one posting
    assert_eq!(e.run(move |p| Ok(p.ledger.balance(a))).await.unwrap(), Some(3_000));
    let (jobs, batches) = e.stats();
    assert!(batches <= jobs);
    drop(e);
    tokio::time::sleep(std::time::Duration::from_millis(100)).await;
    let p = Platform::open(&path).unwrap(); // everything acknowledged was durable
    assert_eq!((p.ledger.balance(a), p.ledger.trial_balance()), (Some(3_000), 0));
}
