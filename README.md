# FinCore

**FinCore is an API-first financial core engine** developed by Nabibia Systems. It provides a double-entry ledger foundation for wallets, payments, lending, foreign exchange and reconciliation. It is not a payment gateway; PayFlow and other products can integrate through its authenticated REST API.

## Technology

- Go 1.22+
- PostgreSQL JSONB append-only event store for hosted deployments
- JSONL journal for local development
- Integer minor-unit amounts (never floating-point money for ledger entries)
- Double-entry postings, currency isolation and idempotency keys
- Docker, GitHub Actions and Render Blueprint

## Run locally

Install Go 1.22 or newer, then:

```bash
go mod tidy
go test ./...
go vet ./...
go build ./...
```

Set an API key of at least 16 characters. Add `:ro` to a key to make it read-only.

PowerShell:

```powershell
$env:FINCORE_API_KEYS = "replace-with-a-long-secret-key"
$env:FINCORE_ADDR = "0.0.0.0:8080"
$env:FINCORE_JOURNAL = "./data/fincore.journal"
go run .
```

For local-only development, `FINCORE_INSECURE=1` disables API-key authentication. Never enable it on a public deployment.

## Persistence and deployment

When `DATABASE_URL` is set, FinCore connects to PostgreSQL, creates the `fincore.fincore_events` table in its own `fincore` schema if needed, enables row-level security, revokes public/anon/authenticated table access, and replays events in sequence at startup. The Go service uses a private database credential; the event table is not a client-facing Supabase Data API. Each accepted event is inserted before the in-memory state is updated. A PostgreSQL session-level advisory lock prevents a second FinCore process from writing to the same ledger. Use a direct or session-pooled PostgreSQL connection; transaction-pooling connections are not suitable for this lock.

Without `DATABASE_URL`, FinCore uses the local JSONL journal at `FINCORE_JOURNAL` (default: `fincore.journal`). The journal is fsynced after each event and replayed at startup. This is intended for local development or a host with durable storage.

The Render service requires `DATABASE_URL` and `FINCORE_API_KEYS`. FinCore can use a dedicated PostgreSQL database or a separately permissioned `fincore` schema on an existing database. This deployment uses the isolated `fincore` schema in the PayFlow Supabase project; the ledger table is not exposed through the Supabase Data API. Set the private database connection string and a strong API key as Render secrets. Keep both values private.

## API security

All routes except `GET /health` require `Authorization: Bearer <key>`. All money-moving requests require an `Idempotency-Key` header. Read-only keys are configured by appending `:ro` to the key in `FINCORE_API_KEYS`.

The machine-readable API contract is in [openapi.yaml](./openapi.yaml).

## API endpoints

| Method | Path | Purpose |
|---|---|---|
| GET, POST | `/accounts` | List or create accounts |
| GET | `/accounts/{id}` | Account and balance |
| GET | `/accounts/{id}/transactions` | Paginated account statement |
| GET | `/transactions` | Paginated transaction history |
| GET | `/accounts/{id}/anomalies` | MAD-based transaction outlier screening |
| POST | `/deposit` | Credit a wallet |
| POST | `/withdraw` | Debit a wallet |
| POST | `/transfer` | Same-currency wallet transfer |
| GET, POST | `/fx/rates` | Read or set scaled FX rates |
| POST | `/fx/convert` | Convert between wallet currencies |
| POST | `/loans/schedule` | Calculate an amortization schedule |
| POST | `/loans/disburse` | Disburse a loan to a wallet |
| POST | `/loans/accrue-interest` | Accrue one sequential monthly interest period |
| POST | `/loans/repay` | Repay interest first, then principal |
| POST | `/recon` | Match statement lines to ledger transactions |\n| POST | `/transactions/{id}/reverse` | Create an immutable compensating reversal |\n| GET | `/admin/audit` | Read recent API write audit events |\n| GET | `/admin/limits` | Read configured global transaction limits |\n| GET, POST | `/settlements` | Create or list immutable statement-matching reports |\n| GET | `/settlements/{id}` | Read a settlement report |\n| GET, POST | `/webhooks` | List or register HTTPS webhook destinations |\n| POST | `/webhooks/{id}/deliver` | Deliver pending outbox events and retry failures |\n| GET, POST | `/approvals` | List or submit withdrawal/transfer approvals |\n| POST | `/approvals/{id}/approve` | Approve and execute using a different API key |
| GET | `/trial` | Verify debit/credit totals per currency |
| GET | `/admin/stats` | Runtime and ledger counts |
| POST | `/admin/snapshot` | Returns snapshot status (snapshots are disabled) |
| GET | `/health` | Public liveness check |

## Financial controls

- **Reversals:** `POST /transactions/{id}/reverse` creates a compensating double-entry transaction. Original ledger events are never edited or deleted. A transaction can only be reversed once, and reversals that would make a customer wallet negative are rejected.
- **Audit history:** `GET /admin/audit` returns the latest 500 write-attempt audit events. API credentials are represented by SHA-256 fingerprints; raw API keys and request bodies are not stored.
- **Maker-checker approvals:** `POST /approvals` submits a withdrawal or transfer for approval. A different API key must call `POST /approvals/{id}/approve`. Approval execution is idempotent. Approvals are unavailable when insecure mode is enabled.
- **Transaction limits:** Set `FINCORE_MAX_TRANSACTION_MINOR` and `FINCORE_MAX_DAILY_MINOR` to positive integer minor-unit values. Both default to zero (disabled). The daily limit is a global ledger-volume limit per currency, not a per-customer limit. View active settings at `GET /admin/limits`.

These controls are initial platform safeguards. Configure limits before processing live value, monitor audit storage, and have financial operations reviewed before production use.

- **Settlement reports:** `POST /settlements` compares statement lines (reference, amount and currency) with posted ledger transactions and stores an immutable report. Use `GET /settlements` to list reports and `GET /settlements/{id}` to inspect one.
- **Loan accounting:** `POST /loans/accrue-interest` accrues monthly interest using annual basis points and integer minor-unit rounding. Periods must be accrued sequentially. Accrued interest is posted to a loan-interest receivable account and interest-income account. Repayments settle accrued interest before principal; reversals restore the exact principal and interest allocation.
- **Multi-currency:** create a separate wallet account for each currency. FX rates and conversion postings are already supported; each ledger transaction remains single-currency and balanced.
- **Fraud screening:** `GET /accounts/{id}/anomalies` uses median absolute deviation (MAD) to flag unusual amounts. Combine this with configured transaction and daily limits.
- **Webhooks:** `POST /webhooks` registers an HTTPS endpoint and returns a signing secret once. Successful ledger transactions are placed in a durable outbox. Use `POST /webhooks/{id}/deliver` to dispatch pending events; delivery requests include an HMAC-SHA256 signature and stable event ID. Failed deliveries remain retryable. Destinations resolving to private or local IP addresses and redirects are blocked. Signing secrets are encrypted in the event store using AES-256-GCM; configure `FINCORE_WEBHOOK_ENCRYPTION_KEY` as a base64-encoded 32-byte key (generate with `openssl rand -base64 32`). When `FINCORE_WEBHOOK_ENCRYPTION_KEY` is configured, FinCore starts a background dispatcher that checks the durable outbox every 30 seconds; manual delivery remains available for immediate retries. Keep this key stable and back it up separately—losing it makes existing webhook secrets unreadable.
- **Backups:** PostgreSQL is the production source of truth. Take encrypted, off-site database backups and regularly test restores. A minimal manual backup/restore runbook is in [docs/backup-and-recovery.md](./docs/backup-and-recovery.md).

## Money representation

All monetary values are integer minor units. For example, KES 125.50 is represented as `12550` with currency `KES`. FX rates use a 1e9 scale: `1.0` is `1000000000`.

## Example

```bash
curl -X POST http://localhost:8080/accounts \
  -H 'Authorization: Bearer replace-with-a-long-secret-key' \
  -H 'Content-Type: application/json' \
  -d '{"name":"Customer wallet","currency":"KES","kind":"liability"}'
```

Use the returned account ID in deposit, withdrawal and transfer requests. Create separate accounts for each currency.

## Current scope and production readiness

This release is a **single-process Go ledger service**. Run one instance per ledger database. The PostgreSQL advisory lock prevents concurrent service instances; it does not provide multi-node consensus or horizontal scaling. Loan schedules, monthly interest accrual, interest-first repayment allocation and compensating reversals are implemented using integer minor-unit accounting.

The service does not yet include multi-tenant customer isolation, end-user login/RBAC, KYC/AML, bank or M-Pesa connectivity, card processing, or regulatory certification. API-key authentication and maker-checker approvals are service-level controls, not end-user identity management. These features require product-specific security and compliance design before live financial use. Do not use it to hold customer funds until independent security, accounting, disaster-recovery and regulatory reviews are complete.

The repository is Go-only. The previous Rust prototype and Cargo project files have been removed; the root Go module is the sole implementation and CI build.

## License

All rights reserved. Developed by Nabibia Systems.
