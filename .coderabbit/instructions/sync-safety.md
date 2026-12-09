---
id: sync-safety
name: Sync, Undo & Monarch Write Safety
paths:
  - "internal/application/sync/**"
  - "internal/application/undo/**"
  - "internal/application/learn/**"
exclude:
  - "**/*_test.go"
---

`itemize` is a single-user local CLI backed by a local SQLite database. Prioritize Monarch financial-data integrity over theoretical distributed-systems concerns.

## Must Flag
- **Monarch write-safety & two-layer dedup**: Flag any code path that mutates a Monarch transaction while bypassing Layer 1 (`processing_records` status=`success`), Layer 2 (`HasSplits`), or `TransactionClaims` (`internal/application/sync/claims.go`) one-transaction-per-order ownership.
- **Wrong-transaction overwrites & `-force` / error-path fallthroughs**: Flag `-force` paths that can claim another order's transaction or decide a `contested` order instead of reporting it; flag error paths that still mark `processing_records` as `success`, resolve `unmatched_orders`, or persist interactive review overrides after a failed Monarch write.
- **Cross-account & conflict integrity**: Flag live cross-account state leaks, order-dependent conflict resolution, or broken user-facing recovery commands printed when pending/posted conflicts occur.
- **Snapshot & undo safety**: Flag Monarch writes in `ApplySingleTransaction` / `ApplySplitTransaction` that bypass pre-mutation snapshot recording (`BuildTransactionSnapshot` / `RecordSnapshot` / `RequireSnapshot`), or `undo` paths that mutate a transaction currently owned by another order (`ActionOwnedByOtherOrder`).
- **Dry-run isolation**: `-dry-run` MUST NEVER write to Monarch, record `transaction_snapshots`, mark `processing_records` as `success`, or write/resolve `unmatched_orders`. (Updating `item_category_cache` with categorizations or saved interactive review choices via `persistReview` is intentional during `-dry-run`, provided `user > learned > llm` precedence is preserved and skipped interactive orders roll back unreviewed LLM guesses.)
- **Learn precedence**: `internal/application/learn/` must write learned categories exclusively through `UpsertCachedCategoryPreserving` so `user` overrides are never downgraded to `learned`.

## Explicitly Do NOT Flag
- Do NOT flag `-dry-run` cross-account timing races as Major or data-integrity issues.
- Do NOT propose secondary SQLite fallback writes to recover from a failed local SQLite write when Known limits already document local DB write failures.
- Respect documented design boundaries (for example, Amazon refund groups intentionally omit 1:1 `order_transactions` rows).
