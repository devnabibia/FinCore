//! fsync-per-txn vs group commit. `cargo run --release --example bench`
use fincore::{engine::Engine, Currency, Platform};
use std::time::Instant;

#[tokio::main(flavor = "multi_thread", worker_threads = 4)]
async fn main() {
    let dir = std::env::var("BENCH_DIR").unwrap_or_else(|_| "/tmp".into());
    let n = 2_000u64;
    let (p1, p2) = (format!("{dir}/fc-bench1.journal"), format!("{dir}/fc-bench2.journal"));
    let _ = (std::fs::remove_file(&p1), std::fs::remove_file(&p2));

    let mut p = Platform::open(&p1).unwrap();
    let a = p.open_customer("a");
    let t = Instant::now();
    for i in 0..n {
        p.deposit(a, 1, &format!("d{i}")).unwrap();
    }
    println!("fsync per txn : {:>8.0} tx/s", n as f64 / t.elapsed().as_secs_f64());

    let e = Engine::spawn(Platform::open(&p2).unwrap());
    let a = e.run(|p| p.open_customer_in("a", Currency::USD)).await.unwrap();
    let t = Instant::now();
    let hs: Vec<_> = (0..n)
        .map(|i| {
            let e = e.clone();
            tokio::spawn(async move { e.run(move |p| p.deposit(a, 1, &format!("d{i}"))).await.unwrap() })
        })
        .collect();
    for h in hs {
        h.await.unwrap();
    }
    let (jobs, batches) = e.stats();
    println!("group commit  : {:>8.0} tx/s  ({jobs} jobs in {batches} fsyncs)", n as f64 / t.elapsed().as_secs_f64());
}
