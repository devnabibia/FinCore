use fincore::api::{self, Auth};
use fincore::engine::Engine;
use fincore::Platform;
use std::sync::Arc;
use std::time::Duration;

fn env(k: &str, d: &str) -> String {
    std::env::var(k).unwrap_or_else(|_| d.into())
}

#[tokio::main]
async fn main() {
    let (path, addr) = (env("FINCORE_JOURNAL", "fincore.journal"), env("FINCORE_ADDR", "0.0.0.0:8080"));
    // FINCORE_API_KEYS="adminkey...,readkey...:ro" (each >= 16 chars). Refuses to start unauthenticated
    // unless FINCORE_INSECURE=1.
    let keys: Vec<(String, bool)> = env("FINCORE_API_KEYS", "")
        .split(',')
        .map(str::trim)
        .filter(|k| !k.is_empty())
        .map(|k| match k.strip_suffix(":ro") {
            Some(k) => (k.to_string(), true),
            None => (k.to_string(), false),
        })
        .collect();
    let insecure = env("FINCORE_INSECURE", "0") == "1";
    if keys.iter().any(|(k, _)| k.len() < 16) || (keys.is_empty() && !insecure) {
        eprintln!("set FINCORE_API_KEYS (keys >= 16 chars; suffix :ro for read-only) or FINCORE_INSECURE=1");
        std::process::exit(1);
    }
    let engine = Engine::spawn(Platform::open(&path).expect("cannot open journal"));

    let secs: u64 = env("FINCORE_SNAPSHOT_SECS", "300").parse().unwrap_or(300);
    if secs > 0 {
        let e = engine.clone();
        tokio::spawn(async move {
            let mut t = tokio::time::interval(Duration::from_secs(secs));
            t.tick().await;
            loop {
                t.tick().await;
                match e.run(|p| p.snapshot()).await {
                    Ok(off) => eprintln!("snapshot ok, journal offset {off}"),
                    Err(err) => eprintln!("snapshot failed: {err}"),
                }
            }
        });
    }
    let auth = Auth { keys: Arc::new(keys), open: insecure };
    let listener = tokio::net::TcpListener::bind(&addr).await.expect("cannot bind");
    println!("fincore listening on {addr}, journal {path}, auth {}", if insecure { "OFF" } else { "on" });
    axum::serve(listener, api::router(engine, auth)).await.expect("server error");
}
