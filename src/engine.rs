//! Single-writer engine with group commit.
//!
//! All operations run on one dedicated thread that owns the `Platform`. It drains whatever is queued,
//! applies each job, issues ONE fsync for the whole batch, and only then releases the replies. A client is
//! never told "done" before its write is durable, and N concurrent writers cost one fsync instead of N.
//! If that fsync fails, memory may be ahead of disk, so the process aborts and recovers from the journal.
use crate::{Error, Platform};
use std::sync::atomic::{AtomicU64, Ordering::Relaxed};
use std::sync::Arc;
use tokio::sync::{mpsc, oneshot};

type Done = Vec<Box<dyn FnOnce() + Send>>;
type Job = Box<dyn FnOnce(&mut Platform, &mut Done) + Send>;
const MAX_BATCH: usize = 1024;

#[derive(Clone)]
pub struct Engine {
    tx: mpsc::Sender<Job>,
    stats: Arc<(AtomicU64, AtomicU64)>,
}

impl Engine {
    pub fn spawn(mut p: Platform) -> Engine {
        p.ledger.set_deferred_sync(true);
        let (tx, mut rx) = mpsc::channel::<Job>(10_000); // bounded: backpressure instead of unbounded memory
        let stats = Arc::new((AtomicU64::new(0), AtomicU64::new(0)));
        let st = stats.clone();
        std::thread::Builder::new()
            .name("fincore-writer".into())
            .spawn(move || {
                while let Some(first) = rx.blocking_recv() {
                    let mut done: Done = Vec::new();
                    first(&mut p, &mut done);
                    let mut n = 1usize;
                    while n < MAX_BATCH {
                        match rx.try_recv() {
                            Ok(j) => {
                                j(&mut p, &mut done);
                                n += 1;
                            }
                            Err(_) => break,
                        }
                    }
                    if let Err(e) = p.ledger.sync() {
                        eprintln!("FATAL: journal fsync failed ({e}); aborting so state is rebuilt from disk");
                        std::process::abort();
                    }
                    st.0.fetch_add(n as u64, Relaxed);
                    st.1.fetch_add(1, Relaxed);
                    for d in done {
                        d();
                    }
                }
                let _ = p.ledger.sync();
            })
            .expect("cannot start writer thread");
        Engine { tx, stats }
    }

    /// Run a closure against the platform on the writer thread. Resolves only after the batch is durable.
    pub async fn run<T: Send + 'static>(
        &self,
        f: impl FnOnce(&mut Platform) -> Result<T, Error> + Send + 'static,
    ) -> Result<T, Error> {
        let (otx, orx) = oneshot::channel();
        let job: Job = Box::new(move |p, done| {
            let r = f(p);
            done.push(Box::new(move || {
                let _ = otx.send(r);
            }));
        });
        let stopped = || Error::Io("engine stopped".into());
        self.tx.send(job).await.map_err(|_| stopped())?;
        orx.await.map_err(|_| stopped())?
    }

    /// (jobs processed, fsync batches).
    pub fn stats(&self) -> (u64, u64) {
        (self.stats.0.load(Relaxed), self.stats.1.load(Relaxed))
    }
}
