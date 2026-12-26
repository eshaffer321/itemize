# Walmart Multi-Delivery & Ledger Handling

[Back to Docs Index](README.md) · [Walmart Setup](providers.md#walmart) · [Deduplication Safety](deduplication-safety.md)

Walmart orders can show a single grand total (plus driver tip) in the order API while posting multiple separate bank charges across deliveries, mixing credit-card and gift-card tenders, or grouping charges differently in the bank feed. `itemize` uses Walmart's order ledger API (`GetOrderLedger`) to resolve actual card charges, consolidate multi-charge Monarch transactions safely, and recover if a merge stops partway through.

## Key Components

| Responsibility | Location |
|---|---|
| Purchase history group collapsing & order fetch | `internal/adapters/providers/walmart/provider.go` (`FetchOrders`, `collapseOrderSummaries`) |
| Order total (+ tip), ledger caching, card charge & refund extraction | `internal/adapters/providers/walmart/order.go` (`GetTotal`, `GetFinalCharges`, `GetRefundCharges`, `GetRefundItems`) |
| Walmart routing, single-charge & ledger-amount handling, splits | `internal/application/sync/handlers/walmart.go` (`WalmartHandler.ProcessOrder`, `categorizeAndApplySplits`) |
| Multi-delivery matching, aggregate fallback & unfinished-merge completion | `internal/application/sync/handlers/walmart_multi_delivery.go` (`processMultiDeliveryOrder`, `processMultiDeliveryAggregateFallback`, `finishRecordedMerge`) |
| Per-charge & aggregate-subset matching | `internal/domain/matcher/multi.go` (`FindMultipleMatches`), `internal/domain/matcher/subset.go` (`FindSubsetByTotal`) |
| Shared merge guardrails, merge note & unrecorded-merge checks | `internal/application/sync/handlers/merge.go` (`mergeCharges`, `MergeNote`, `recordedMerge`, `checkUnrecordedMerge`, `UnfinishedMergeError`) |
| Monarch consolidation writes, tag preservation & snapshots | `internal/application/sync/consolidator.go` (`Consolidator.ConsolidateTransactions`) |
| Unfinished-merge persistence, holds & split recovery | `internal/application/sync/unfinished_merge.go`, `claims.go` (`holdUnfinishedMerges`), `split_recovery.go` (`findStartedSplit`), `internal/infrastructure/storage/models.go` (`MultiDeliveryInfo`) |
| Ledger persistence to SQLite | `internal/application/sync/handlers/walmart_ledger.go` (`saveLedgerIfAvailable`) |
| Inline & standalone Walmart refunds | `internal/application/sync/handlers/walmart_refunds.go` |

## Ledger Charge Extraction

- **Order fetch (`Provider.FetchOrders`):** `collapseOrderSummaries` merges multiple `OrderGroups` entries sharing the same `OrderID` (split-fulfillment groups such as store delivery plus shipping) and skips active (`IsActive`) orders before fetching details via `GetOrderWithGroup`.
- **Order total (`Order.GetTotal`):** Sums `GrandTotal` and `DriverTip` when present.
- **Card charges (`Order.GetFinalCharges`):** Fetches `OrderLedger` via `client.GetOrderLedger(ctx, orderID)`, caches it on the `Order` instance (`ledgerCache`), and retries transient network timeouts once (unless `ctx` is canceled):
  - Iterates every entry in `ledger.PaymentMethods` and keeps only positive `FinalCharges` on `CREDITCARD` payment methods. Gift cards and store credit do not appear in bank feeds and are skipped.
  - Negative `CREDITCARD` entries represent refunds and are exposed separately via `Order.GetRefundCharges()` (paired with `Order.GetRefundItems()`).
  - If `ledger.PaymentMethods` is empty: completed `IN_STORE` receipts with a single `CREDITCARD` payment method fall back to `Order.GetTotal()` (`inStoreCreditCardCharge`); all other orders return `ErrPaymentPending`, which the handler skips with `SkipReasonNotCharged` (`"not yet charged"`) unless refunds are present.
  - If no positive credit-card charges exist (for example, fully refunded or paid entirely with gift cards), `GetFinalCharges` returns `ErrNoPositiveCharges`. When refund charges are present, the handler runs `processRefundOnlyOrder`; otherwise it returns a permanent skip (`"paid entirely with gift cards/points"`) instead of falling back to `processWithOrderTotal`.
  - Any other ledger error logs a warning and falls back to matching against `Order.GetTotal()`.

## Order Routing & Matching

`WalmartHandler.ProcessOrder` checks for a recorded unfinished merge first (`recordedMerge(recordedMergeFrom(ctx), ...)`), before inspecting current ledger routing, so a ledger change or error cannot overwrite an unfinished-merge record. Otherwise it routes by the number of positive credit-card charges:

- **Single charge (`len == 1`):** `processSingleChargeOrder` compares the ledger charge against `Order.GetTotal()`. If they differ by more than `$0.01` (such as partial gift-card payment), `processWithLedgerAmount` matches Monarch by the bank charge while still categorizing the full order's items; otherwise `processWithOrderTotal` matches by `Order.GetTotal()`.
- **Multiple charges (`len > 1`, `processMultiDeliveryOrder`):**
  1. **Per-charge exact match:** `Matcher.FindMultipleMatches` looks for a distinct unused negative (purchase) Monarch transaction for each charge within the matcher's tolerances (`±$0.01`, `±5 days` from order date by default) and validates that the matched sum equals the sum of requested charges within `AmountTolerance` (validating against requested charges rather than `Order.GetTotal()` so partial gift-card orders succeed).
  2. **Aggregate fallback (`processMultiDeliveryAggregateFallback`):** When Monarch or the bank posts the order's charges combined into one transaction or grouped differently from Walmart's ledger, the handler sums the positive ledger charges and calls `Matcher.FindSubsetByTotal`. Subset search considers up to the 20 purchase transactions closest to the order date in the asymmetric window `[orderDate - 2d, orderDate + 10d]`, preferring the smallest amount difference and then the fewest transactions:
     - **Single aggregate match (`len == 1`):** Runs `checkUnrecordedMerge` first (see below), then claims and categorizes/splits directly with no consolidation.
     - **Multiple aggregate matches (`len > 1`):** Runs the same pre-consolidation gates, consolidates to the summed ledger charges, then categorizes/splits.
     - **No complete match:** Skips the order without claiming transactions, recording `"<found> of <expected> charges in Monarch; waiting for the rest"` (`FormatPartialChargesSkipReason`) when some charges matched, or `"could not find all transactions: expected N, found 0"` when none matched.

## Consolidation Safety Gates & Flow

Both the per-charge path and the multi-transaction aggregate fallback enforce the same gates before mutating Monarch:

1. **Pending hold:** If any matched transaction has `Pending: true`, the handler skips with `SkipReasonAwaitingPosting` (`"waiting for all charges to post before merging"`) without adding any transaction to `usedTxnIDs`.
2. **Already-split guard:** `skipIfAlreadySplit` (`internal/application/sync/handlers/already_split.go`) runs right after matching and before claiming, review, consolidation, or writes. It cannot be bypassed with `-force`.
3. **Pre-consolidation review:** When `-interactive` or `-review-low` is active, `reviewBeforeConsolidation` previews the proposed splits and waits for approval before any Monarch transaction is updated or deleted. Skipping releases claimed IDs.
4. **Transaction consolidation (`Consolidator.ConsolidateTransactions`, called via `handlers.mergeCharges`):**
   - Uses the first matched transaction as the primary and `transactions[1:]` as extras.
   - On live runs, captures a `consolidated_primary` snapshot in SQLite before updating primary.
   - Updates primary to the target total (the sum of matched Monarch charges on the per-charge path, the summed ledger charges on the multi-transaction aggregate fallback, or the already-merged amount when finishing a recorded merge), matching primary's sign, and writes the merge note from `handlers.MergeNote`:
     ```text
     Multi-delivery order (2 charges: $75.00, $25.00)
     ```
     If primary already carries the target total and a merge note (for example, after a prior update HTTP timeout), the original merge note is preserved. Transient Monarch errors retry once (`maxAttempts = 2`).
   - Merges tags from all source transactions (`handlers.MergeTags` / `handlers.MergeTagIDs`) and persists any tags from extra transactions onto primary via `Tags.SetTransactionTags` **before** deleting extras.
   - Deletes each extra transaction via `Transactions.Delete`, refusing to delete any extra with `HasSplits: true`. On live runs, captures a `consolidated_deleted` snapshot only after each deletion succeeds.
   - `-dry-run` simulates the update and deletes without calling Monarch or saving snapshots.
5. **Categorization & splits:** `categorizeAndApplySplits` applies the category or splits to the consolidated transaction through `ApplySingleTransaction` or `ApplySplitTransaction`. If this step fails after consolidation finished, the handler returns `failedAfterMerge(consolidatedTxn, err)` so the next sync splits the merged transaction by ID instead of looking for the deleted charges.

## Partial Consolidation Failure & Unfinished-Merge Recovery

Because Monarch has no atomic update-and-delete operation, a merge can update the primary transaction and then fail to delete one or more extra charges (leaving those charges counted twice until deleted), fail with an uncertain update timeout, or fail when applying splits afterward. Recovery (#217) works as follows:

- **Recording unfinished merges:** Every merge goes through `handlers.mergeCharges`. Any update error (recording primary as `Merged` and every other charge as `Undeleted` with its signed amount), any non-empty `FailedDeletions`, or a post-merge split failure (`failedAfterMerge`) returns `*handlers.UnfinishedMergeError` before categorization overwrites the merge note. On live runs, the orchestrator persists it on the failed order in `processing_records.multi_delivery_data` (`unfinished_merge`, `consolidated_transaction_id`, `undeleted_transaction_ids`, `undeleted_amounts`, `merged_total`). `SaveRecord` (`keptMultiDeliveryData`) keeps a stored unfinished merge across subsequent failures, pending records, and dry runs until a live `success`/`provisional` record or a newer unfinished merge replaces it (a live unfinished-merge failure is also permitted to replace a prior success under `-force`).
- **Per-run holds (`holdUnfinishedMerges`):** At the start of each sync, before matching or inferring pending-to-posted replacements, the orchestrator holds only the current provider's recorded merges (the merged transaction, recorded undeleted charges, and active `order_transactions` rows such as refund credits), leaving transactions already owned by another order to that order:
  - Any recorded ID missing from the run's fetched transactions is looked up in Monarch (`transactionByID`), following pending-to-posted redirects and holding the posted ID too; only a Monarch not-found counts as deleted.
  - A recorded merge with nothing left in Monarch is cleared (`ClearUnfinishedMerge`, skipped in `-dry-run`).
  - A recorded merge whose order is older than the run's `-days` window logs a warning naming the remaining transaction IDs and the command to finish it.
- **Started-split recovery (`recoverStartedSplit` / `findStartedSplit`):** When a recorded merge has no undeleted charges left and a prior split landed in Monarch before returning an error, the next sync verifies that the live splits match what `itemize` logged sending and records the order as synced without re-sending splits (including under `-force`). When there is no unfinished merge, a single-transaction order with a single active `matched` snapshot is also checked: it recovers cleanly when `GetRefundCharges` is empty, and holds the confirmed split transaction — finishing any pending split metadata, reserving the transaction, and reporting an error leaving the order unfinalized instead of marking `success` — when the order has refund charges so inline refunds are not silently skipped. Multi-snapshot orders and merges with undeleted leftovers stay excluded.
- **Finishing a recorded merge (`withUnfinishedMerge` -> `finishRecordedMerge`):** Runs regardless of what the Walmart ledger currently reports (several charges, one, none, refunds only, or an error):
  - Waits (`SkipReasonAwaitingPosting`) if any transaction in the set is pending; refunds wait too.
  - Skips and holds the whole set (with a warning naming possible leftovers) if any transaction already has splits.
  - Deletes a recorded leftover by ID only while it is unclaimed by another order, still a charge (not a credit), still matches its recorded signed cent amount (`changedCharge`), and the merged transaction carries the recorded total and merge note (`recordedMerge`). A leftover modified since stops the order for manual reconciliation.
  - If the merged transaction no longer carries the recorded total while leftovers remain: if it still carries this merge's note, the amount changed after the update landed and the order stops with an error (`changedMerge`); if it carries neither the total nor the merge note, `itemize` assumes the update never landed and matches the order afresh while logging a warning naming recorded charges still in Monarch in case the note was removed by hand.
- **Unrecorded merges (legacy runs or reset database):** When `processMultiDeliveryAggregateFallback` matches a single transaction carrying a valid `MergeNote` whose listed charges sum to its amount, `checkUnrecordedMerge` searches for transactions matching the note's other charges by amount and date. If any match, it reserves the set and stops with an error naming them (or waits if any is pending, or skips if any has splits); it never deletes unrecorded candidates on a guess.

## Refunds, Ledger Storage & Undo

- **Refunds:** After the purchase finishes, `WalmartHandler.ProcessOrder` fetches `GetRefundCharges` and `GetRefundItems` and matches credit transactions via `processRefundCharges` (when `len(refundCharges) == 1` and item-level refund details are available). Refunds are skipped when the purchase was skipped by user review, already split, or awaiting posting (preventing a refund from marking the order `success` and erasing a waiting unfinished merge), and on dismissed unmatched orders (`WithSkipUnmatchedRefunds`) so no unrecorded live refund write occurs. When the purchase is unmatched (and not dismissed):
  - `Pending: true` refund credits are deferred (`deferPending = !result.Processed`) until they post.
  - Posted refund credits are categorized immediately while keeping the parent order `pending` (and `unmatched_orders` open). The orchestrator persists active `role = 'refund'` rows in `order_transactions` via `recordPendingRefundTransactions`, and `TransactionClaims` keeps those refund rows claimed across both `pending` and `failed` statuses without treating the parent order as synced in `prepareClaims`, `expectedCharges()`, or `rivalFor()`.
  - Non-`-force` retries load active `role = 'refund'` IDs via `WithProcessedRefundIDs` (for both `pending` and `failed` records) so already-written refund credits are not re-categorized or rewritten.
- **Ledger persistence:** On non-dry-run runs where the order succeeds (or commits its primary purchase) and was not skipped in review, `saveLedgerIfAvailable` persists the cached raw ledger to SQLite (`order_ledgers` and `ledger_charges`).
- **Undo (`itemize undo`):** Restores splits, category, notes, `needsReview`, owner, and tags on `consolidated_primary` (migrating tags from `consolidated_deleted` snapshots onto primary so user tags are preserved), while leaving the consolidated transaction amount unchanged and warning that deleted charges cannot be recreated via the Monarch API. `pending` and `failed` mixed orders with active `role = 'refund'` rows (excluding unfinished merges) are also revertible: `undo` restores only the active refund snapshots and supersedes their refund rows so the order can sync cleanly afterward.
