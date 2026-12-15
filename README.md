# FinCore

**FinCore is an API-first financial core engine**: a durable double-entry ledger for wallets, payments, lending, foreign exchange and reconciliation. It is not a payment gateway. PayFlow and other products can integrate through its authenticated REST API.

## Technology

- Go 1.22+ with PostgreSQL driver (pgx)
- PostgreSQL JSONB append-only event store in production; JSON Lines journal remains available for local development
- Integer minor-unit amounts (never floating-point money)
- Double-entry postings, currency isolation and idempotency keys
- Docker and Render Blueprint included; PostgreSQL is configured through `DATABASE_URL`

## Run locally

```bash
go test ./...
FINCORE_API_KEYS="replace-with-a-long-secret-key" FINCORE_ADDR=0.0.0.0:8080 FINCORE_JOURNAL=./data/fincore.journal go run .
```

Keys must be at least 16 characters. Add `:ro` to a key to make it read-only. The service refuses to start without keys unless `FINCORE_INSECURE=1` is explicitly set for local development. `/health` is public. When `DATABASE_URL` is set, FinCore automatically creates `fincore_events` and stores each committed event in PostgreSQL. Without it, the local JSONL journal is used. Render is configured to require `DATABASE_URL`, so it will not silently fall back to ephemeral disk. Back up the database and test restores regularly.

## API

The machine-readable contract is in [`openapi.yaml`](./openapi.yaml).

All money-moving requests require `Idempotency-Key`. Send `Authorization: Bearer <key>` except for `/health`.

| Method | Path | Purpose |
|---|---|---|
| GET, POST | `/accounts` | List or create accounts |
| GET | `/accounts/{id}` | Account and balance |
| GET | `/accounts/{id}/transactions` | Paginated account statement, newest first |
| GET | `/transactions` | Paginated transaction history with account/type filters |
| GET | `/accounts/{id}/anomalies` | MAD-based transaction outlier screening |
| POST | `/deposit` | Credit a wallet |
| POST | `/withdraw` | Debit a wallet |
| POST | `/transfer` | Same-currency wallet transfer |
| GET, POST | `/fx/rates` | Read or set scaled FX rates |
| POST | `/fx/convert` | Convert between wallet currencies |
| POST | `/loans/schedule` | Calculate amortization schedule |
| POST | `/loans/disburse` | Disburse a loan to a wallet |
| POST | `/loans/repay` | Repay outstanding principal |
| POST | `/recon` | Match statement lines to ledger transactions |
| GET | `/trial` | Verify debit/credit totals per currency |
| GET | `/admin/stats` | Runtime and ledger counts |
| GET, POST | `/admin/snapshot` | Snapshot endpoint (journal remains source of truth) |
| GET | `/health` | Liveness check |

### Money representation

All monetary values are integer minor units. For example, KES 125.50 is `12550` with currency `KES`. FX rates use a 1e9 scale: `1.0` is `1000000000`. The FX conversion endpoint rounds to the nearest minor unit.

### Example

```bash
curl -X POST http://localhost:8080/accounts \
  -H 'Authorization: Bearer replace-with-a-long-secret-key' \
  -H 'Content-Type: application/json' \
  -d '{"name":"Customer wallet","currency":"KES","kind":"liability"}'
```

Use the returned account `id` in deposit, withdrawal and transfer requests. Create separate accounts for each currency.

## Durability and limitations

Each journal event is appended and synced before the in-memory state is advanced. Startup replays the journal. Keep the journal on persistent storage (Render disk or a durable volume). This first Go release is a single-process ledger: run one instance against one journal. The Render blueprint uses a paid Starter instance because persistent disks are required; do not deploy this journal-backed ledger on an ephemeral free instance. It does not yet provide multi-node consensus, regulated bank connectivity, card processing, M-Pesa integration, customer identity/KYC, or production compliance certification. Do not use it to hold customer funds until independent security, accounting, disaster-recovery and regulatory reviews are complete.

The original Rust prototype is retained in `src/` and the Cargo files for reference; the active service and CI build are the Go module at the repository root.

## License

All rights reserved. Developed by Nabibia Systems.
