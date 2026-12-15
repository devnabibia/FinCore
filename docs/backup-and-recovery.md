# FinCore backup and recovery runbook

FinCore stores its production ledger in PostgreSQL. The append-only event table is the source of truth. A file journal on an ephemeral host is not a production backup.

## Backup

Run from a trusted machine with PostgreSQL client tools installed. Use a restricted database credential and keep the connection string out of shell history and logs.

```bash
pg_dump --format=custom --no-owner --no-acl "$DATABASE_URL" --file="fincore-$(date -u +%Y%m%dT%H%M%SZ).dump"
```

Encrypt the dump before moving it to a separate storage account. Retain multiple daily and weekly recovery points according to your operational and regulatory requirements. Never commit dumps or credentials to Git.

Back up `FINCORE_API_KEYS` and `FINCORE_WEBHOOK_ENCRYPTION_KEY` separately in a secrets manager. The webhook encryption key must remain available and unchanged to decrypt existing webhook registrations after recovery.

## Verify a backup

Restore to a separate, isolated PostgreSQL database:

```bash
createdb fincore_restore_test
pg_restore --no-owner --no-acl --dbname="$FINCORE_RESTORE_DATABASE_URL" fincore-backup.dump
```

Then start a separate FinCore process pointed at the restored database with a new API key. Verify:
- the service starts and replays all events;
- account balances and transaction counts match the last known-good report;
- trial balance remains balanced per currency;
- idempotency keys still resolve to their original transactions;
- no production database or service was modified by the test.

## Recovery

1. Stop all FinCore writers.
2. Restore the latest verified backup to the recovery database.
3. Verify balances, transaction history, trial balance and reconciliation reports.
4. Point the FinCore service to the recovered database.
5. Restore the same API keys and webhook encryption key from your secrets manager.
6. Start exactly one writer and verify `GET /health` and `GET /admin/stats`.
7. Reconcile transactions created after the backup using external statements before reopening money movement.

The application does not currently automate scheduled backups or point-in-time recovery configuration. Enable managed PostgreSQL backups/PITR at the database provider and test the process above on a schedule. The advisory lock is session-scoped; use a direct or session-pooled PostgreSQL connection, not transaction pooling.
