# FinCore
One double-entry engine powering payments, banking, lending, FX, reconciliation and financial intelligence.

| Module | Role |
|---|---|
| `ledger` | atomic, idempotent, balanced postings; write-ahead JSON-lines journal with crash recovery; per-currency balancing |
| `platform` | accounts, deposits, withdrawals, fee-bearing transfers, FX conversion |
| `fx` | exact integer rate math (1e9 scale), derived inverse rates |
| `lending` | amortization, disbursement, repayment |
| `recon` | ledger vs statement matching |
| `intel` | MAD outlier detection |
| `engine` | single-writer thread with group commit: many writes, one fsync; replies only after durable |
| `api` | axum HTTP API; every call runs through the engine |

Run:
```
FINCORE_API_KEYS="<admin-key>,<read-key>:ro" \
FINCORE_JOURNAL=fincore.journal FINCORE_ADDR=0.0.0.0:8080 FINCORE_SNAPSHOT_SECS=300 \
cargo run --release
```
Clients send `Authorization: Bearer <key>`. Keys must be 16+ chars; `:ro` keys may only GET.
The server refuses to start without keys unless `FINCORE_INSECURE=1`. `/health` is open.
Snapshots (`<journal>.snap`, atomic write) run every `FINCORE_SNAPSHOT_SECS` (0 disables) or via `POST /admin/snapshot`;
restart loads the snapshot and replays only the journal tail. The journal itself is never truncated (audit trail).
Test: `cargo test` · Demo: `cargo run --example demo` · Bench: `cargo run --release --example bench`

Group commit: the writer thread applies everything queued, issues one fsync, then releases the replies, so nothing is
acknowledged before it is durable. If that fsync ever fails the process aborts and recovers from the journal rather than
running with memory ahead of disk. `GET /admin/stats` shows jobs vs fsync batches.

Endpoints: `POST /accounts /deposit /withdraw /transfer /fx/rates /fx/convert /loans/{schedule,disburse,repay} /recon`,
`POST /admin/snapshot`, `GET /accounts/:id /accounts/:id/anomalies?threshold= /trial /health`.
Every write takes an idempotency `key`.

Notes: Cargo.lock pins tokio/hyper-util for rustc 1.75; unpin on a newer toolchain.
FX rates are journaled and survive restarts. Loans/interest are USD-only. FX assumes 2-decimal currencies.
