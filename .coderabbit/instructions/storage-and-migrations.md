---
id: storage-and-migrations
name: SQLite Storage & Goose Migration Safety
paths:
  - "internal/infrastructure/storage/**"
exclude:
  - "**/*_test.go"
  - "internal/infrastructure/storage/mock.go"
---

Review local SQLite storage and goose migrations (`internal/infrastructure/storage/migrations/*.sql` and `*.go`) for data-integrity and upgrade safety.

## Storage Invariants
- **Deduplication & ownership**: Verify correctness across `processing_records`, `order_transactions` (including `superseded_at` filtering in `ReplaceOrderTransactions`, `RetargetOrderTransaction`, and `TransactionClaims`), `unmatched_orders`, and `transaction_snapshots`.
- **SQLite driver & timestamps**: Preserve `PRAGMA foreign_keys = ON` and `_time_format=sqlite` (`withTimeFormat` in `sqlite.go`) so `modernc.org/sqlite` never writes unparseable unnamed fixed-zone timestamps. Verify `*sql.Rows` are closed and `rows.Err()` is checked.
- **Cache source precedence**: Enforce `user > learned > llm` atomically in SQL via `UpsertCachedCategoryPreserving` / `sourceRankSQL` (`category_cache.go`). Flag any read-modify-write pattern or upsert that allows `llm` to overwrite `learned`/`user`, or `learned` to overwrite `user`.

## Goose Migrations (`internal/infrastructure/storage/migrations/**`)
- Focus on idempotency (`IF NOT EXISTS`, `pragma_table_info` guards), compatibility with real historical schemas (including legacy `schema_migrations` -> `goose_db_version` upgrades), and preventing data loss on upgraded databases.
- SQL migrations must include valid `-- +goose Up` / `-- +goose Down` markers and match `//go:embed migrations/*.sql`; Go migrations must register via `goose.AddMigrationContext` in `init()` and execute against the passed `*sql.Tx`.
- Down migrations only need schema rollback, not historical data reconstruction.
- Do NOT flag Major issues or require defensive SQL for rare partial local-SQLite write failures (where one insert in a run fails while another succeeds); treat those as accepted risk for a single-user local CLI.
