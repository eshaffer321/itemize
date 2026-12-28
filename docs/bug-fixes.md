# Bug Fix Log

## Format
Each bug fix entry should include:
- Date discovered
- Bug description
- Test case that reproduces the bug
- Fix applied
- Commit reference

---

## Bug Fixes

### 2026-12-27: Gift-card/points-only orders stayed stuck in `unmatched_orders` and `pending`

**Description** When an order previously queued as `not yet charged` (for example after an earlier empty/failed retailer transaction scrape before `#249`) later came back as `"paid entirely with gift cards/points"`, `Orchestrator.handleResult` logged the permanent skip and returned without closing the open `unmatched_orders` row or transitioning the `pending` `processing_records` row, so re-syncing with a wider `-days` lookback left the order stuck as stale in `itemize unmatched`, `itemize status`, and `itemize doctor`.

**Regression tests** `TestUnmatchedLifecycle_PermanentSkipCleansPriorPending` in `internal/application/sync/unmatched_test.go` (live cleanup and suppression of later transient `not yet charged` glitches, unconfirmed `FullNonBankCoverage: false` mixed-payment skips leaving `pending`/`open`, `-dry-run` isolation, fresh gift-card order creating no rows, guarding non-`pending` / non-unmatched / dry-run / unfinished-merge records, preserving already-`resolved` unmatched entries, preserving active refund/transaction claims when `order_transactions` rows exist, proceeding when only superseded transaction rows exist, and propagating `GetRecord` / `GetOrderTransactions` / `SaveRecord` / `DismissUnmatchedOrder` errors with self-healing retry order); `TestOrder_FullNonBankCoverage` in `internal/adapters/providers/amazon/order_test.go` and `internal/adapters/providers/walmart/order_multi_delivery_test.go`.

**Fix** Added `handlers.SkipReasonGiftCardOnly` in `internal/application/sync/handlers/skip_reasons.go` and reused it in `amazon.go`, `walmart.go`, and `unmatched.go`. Added `FullNonBankCoverage() bool` on `AmazonOrder` (reusing `GetNonBankAmount()`) and `WalmartOrder` (propagated to `ProcessResult.FullNonBankCoverage`), comparing amounts in rounded integer cents (`±1¢`) so cleanup only runs when finalized non-bank payments cover the full order with no pending or card payment method present. On live runs when `IsPermanentSkipReason(result.SkipReason)` and `result.FullNonBankCoverage` hold, `Orchestrator.handleResult` loads the processing record (checking `GetMultiDeliveryInfo()` explicitly so unreadable merge metadata fails loudly and unfinished merges keep both `processing_records` and `unmatched_orders` intact) and `order_transactions` (skipping cleanup with a warning when any non-superseded transaction row exists, preserving refund dedup claims and `WithProcessedRefundIDs`), transitions a prior non-dry-run `pending` unmatched record to `status = "skipped"` first via `recordSkipped` (returning any `SaveRecord` error before touching `unmatched_orders`), and then calls `dismissUnmatched` (propagating any `DismissUnmatchedOrder` error while leaving `unmatched_orders` open for retry on the next sync).

**Reference** PR `#412` (branch `fix_stale_unmatched_orders`, commits `3a97144`, `aa667bf`, `4c0af9e`).

---

### 2026-12-26: Walmart provider degraded mid-sync 403/418 and 429 errors to partial failures

**Description** `walmart-client-go/v2@v2.3.0` only exported `ErrBotChallenge` (HTTP 456), leaving HTTP 403/418 and 429 as plain formatted strings. In `internal/adapters/providers/walmart/provider.go`, `FetchOrders` and `fetchPurchaseHistory` (page `> 1`) only failed fast on `walmartclient.ErrBotChallenge`, so mid-sync auth denials and rate limits were logged as warnings, recorded in `PartialErrors`, and followed by remaining detail requests.

**Regression tests** `TestProvider_FetchOrders_StopsOnAccessDeniedAndRateLimit` and the `access denied` / `rate limited` page-2 subtests of `TestProvider_FetchOrders_PurchaseHistoryPagination` in `internal/adapters/providers/walmart/provider_test.go`.

**Fix** Bumped `github.com/eshaffer321/walmart-client-go/v2` from `v2.3.0` to `v2.4.0` and added `fatalWalmartFetchError` to fail fast on `walmartclient.ErrBotChallenge`, `walmartclient.ErrAccessDenied`, and `walmartclient.ErrRateLimited` in both `FetchOrders` and `fetchPurchaseHistory` (page `> 1`), preserving `%w` error chains.

**Reference** Branch `feat/walmart-sentinels` (`eshaffer321/walmart-client-go#45`, `v2.4.0`).

---

### 2026-12-26: Amazon provider silently hid year-list and detail-fetch failures

**Description** `amazon-go@v0.6.1`'s `Client.FetchOrders` logged a warning and swallowed non-auth/non-block year-list and order-detail errors (dropping failed years or appending itemless summary-only orders), so `itemize`'s Amazon provider could not distinguish failed scrapes from genuinely empty years or itemless orders or report them via `FetchResult.PartialErrors`.

**Regression tests** `TestProvider_FetchOrdersSurfacesPartialErrors` in `internal/adapters/providers/amazon/provider_test.go` (usable orders alongside wrapped `PartialErrors`, zero usable orders failing, and fatal sentinels inside `PartialErrors` failing fast).

**Fix** Bumped `github.com/eshaffer321/amazon-go` from `v0.6.1` to `v0.7.0`, updated `amazonClient` in place from `FetchOrders` to `FetchOrdersWithResult`, wrapped non-fatal `PartialErrors` with `amazon: %w` (preserving `errors.Is`), failed fast if a fatal error appears in `PartialErrors`, and returned a wrapped error when zero usable orders remain alongside partial errors.

**Reference** Branch `fix/amazon-partial-errors` (`eshaffer321/amazon-go#14`, `v0.7.0`).

---

### 2026-12-26: Fuzzing uncovered negative pro-rata allocations, nil/zero-date panic in multi-match, and non-idempotent unbracketed IPv6 CORS origins

**Description** Coverage-guided fuzzing across domain math, matching, and API boundaries uncovered three defects on `main`:
1. `internal/domain/allocator/prorata.go` (`Allocate`): subtracting a negative rounding remainder (`diff < 0`, `|diff| < 0.10`) solely from `allocations[maxIdx]` produced negative allocated costs when the rounded sum exceeded `orderTotal` by more than the largest single allocation (e.g., 19 × `$0.01` with `orderTotal = $0.10` yielded `alloc[0] = -0.08`).
2. `internal/domain/matcher/multi.go` (`findBestMatchForAmount`): iterating `transactions` skipped neither `nil` entries (causing a nil-pointer panic) nor zero-date entries, unlike `FindMatch`, `FindUniqueMatch`, and `findSubset`. (Superseded on `main` by `#390`'s bipartite `FindMultipleMatchesWithDates`, which includes the same `nil` and zero-date guards.)
3. `internal/api/middleware/cors.go` (`normalizeOrigin`): unbracketed hosts containing `:` (e.g., `aaaa://0::01`) bypassed the bracketed IPv6 `netip.ParseAddr` validation because `strings.HasPrefix(u.Host, "[")` was false, causing `CanonicalOrigin` to emit invalid `aaaa://[0:]:1` that failed re-normalization.

**Regression tests** Seed cases in `FuzzAllocate` (`internal/domain/allocator/prorata_fuzz_test.go`), `FuzzMatcherInvariants` (`internal/domain/matcher/matcher_fuzz_test.go`), and `FuzzNormalizeAllowedOrigins` (`internal/api/middleware/cors_fuzz_test.go`).

**Fix** Updated `Allocate` to distribute negative rounding remainders across the largest positive allocations without driving any item negative; kept `#390`'s bipartite `FindMultipleMatchesWithDates` nil/zero-date guards in `multi.go`; and rejected unbracketed hostnames containing `:` in `normalizeOrigin`.

**Reference** Branch `test/fuzz-invariants-and-parsers`.

---

### 2026-12-26: Sync crash recovery, redirected undo snapshots, consolidation pre-write/auth handling, and post-primary metadata errors

**Description** Four sync safety bugs left interrupted orders liable to match neighbors, lose undo baselines, record false unfinished merges, or swallow Monarch errors: (B1) `findStartedSplit` excluded Amazon/Walmart orders whenever `merge == nil`, even with a single active `matched` snapshot; (B2) redirected `!stateMatches` reconciliation called `applyCachedState` before retargeting the pending snapshot (overwriting the pre-itemize baseline with `tx_posted` fields, and `RetargetTransactionSnapshot` only OR-merged `owner_modified`), and `applyCachedState` failed to adjust the largest split for `±$0.01` settled deltas; (B3) `Consolidator` ignored pre-update `consolidated_primary` snapshot failures (and `mergeCharges` wrapped any consolidator error as `*UnfinishedMergeError`), and `MonarchAdapter.SetTransactionTags` plus `Consolidator` `Update`/`SetTransactionTags`/`Delete` calls returned raw Monarch auth errors without wrapping `clients.ErrMonarchAuth`; (B4) `ApplySingleTransaction` and `ApplySplitTransaction` logged and swallowed post-primary metadata errors (parent/child `NeedsReview`, owner, tags, and `GetSplits`) instead of returning them.

**Regression tests** `TestRun_RecoversSingleTxAmazonSplitLostReply`, `TestRun_SingleTxWalmartSplitRecovery`, and `TestFindStartedSplit_AmazonWalmartExclusions` in `internal/application/sync/split_recovery_test.go`; `TestProcessOrder_RedirectedMismatchPreservesBaselineSnapshot`, `TestProcessOrder_ApplyCachedStateAdjustsOneCentSettledSplitDelta`, `TestProcessOrder_ApplyCachedStateSingleTagFailureRemainsRetryable`, and `TestProcessOrder_SameIDSafeRepairTagFailureRemainsRetryable` in `internal/application/sync/reconciliation_test.go`; extended `TestSnapshotRepository_SaveGetPreserveRevertAndLatest` in `internal/infrastructure/storage/snapshot_test.go`; `TestConsolidator_PreUpdateSnapshotFailureAbortsBeforeWrite` and `TestConsolidator_WrapsRawMonarchAuthErrors` in `internal/application/sync/consolidator_test.go`; `TestMergeCharges_PreMergeSnapshotErrorNotWrappedAsUnfinishedMerge`, `TestMergeCharges_PropagatesDeleteErrWithFailedDeletions`, and `TestUnfinishedMergeError` in `internal/application/sync/handlers/merge_test.go`; extended `TestMonarchAdapter_WriteAuthErrorsWrapErrMonarchAuth` in `internal/adapters/clients/monarch_test.go`; updated and extended `TestApplySingleTransaction_PreservesTagsAndSkipsNoopTagWrite`, `TestApplySplitTransaction_ParentAndChildrenMetadata`, and `TestApply_NilLoggerWarningPathsDoNotPanic` in `internal/application/sync/handlers/monarch_sync_test.go`.

**Fix** Enabled `findStartedSplit` for single-tx Amazon/Walmart orders with one active `matched` snapshot (for Walmart with refund charges, returning `holdRefundCount` so `recoverStartedSplit` finishes any pending split metadata, keeps the transaction claimed, and reports an error leaving the order unfinalized rather than silently skipping with `SkipReasonAlreadySplit`; failing loudly on non-`ErrPaymentPending` refund errors; and keeping multi-snapshot orders and merges with undeleted leftovers excluded). Retargeted redirected `!stateMatches` snapshots inside `syncMetaForTransaction`'s `RecordSnapshot` wrapper immediately before the first Monarch write (so validation aborts leave `pending` untouched), added `markOwnerModifiedForUndo` / posted-ID fallback so retrying with `OwnerUserID` after a retargeted failure still marks `owner_modified = 1` on the posted snapshot, OR-merged `owner_modified`, `was_split`, and `was_consolidated` in `RetargetTransactionSnapshot` (SQLite and `MockRepository`) when `newTxnID` already has an active snapshot, and adjusted the largest-magnitude split by `diff` when within `0.011` in `applyCachedState`. Aborted `ConsolidateTransactions` before `updatePrimaryTransaction` with `handlers.ErrPreMergeSnapshot` (passed through unwrapped by `mergeCharges`) when saving `consolidated_primary` fails, keeping `consolidated_deleted` after successful `Delete`. Exported `clients.WrapRawMonarchAuth` to wrap raw auth errors in `MonarchAdapter.SetTransactionTags` and `Consolidator`'s `Update`/`SetTransactionTags`/`Delete`, stopped further `Delete` calls after `clients.ErrMonarchAuth` while keeping all remaining IDs in `FailedDeletions`, and propagated `ConsolidationResult.DeleteErr` into `UnfinishedMergeError.Err` with `UpdateConfirmed: true` so `Error()` preserves the confirmed-merge double-counting warning alongside the underlying error. Returned post-primary metadata errors from `ApplySingleTransaction` and joined all post-primary metadata errors via `errors.Join` in `ApplySplitTransaction`, and downgraded `status="success"` same-ID records to `provisional` when `applyCachedState` fails on the `sameIDSafeRepairNeeded` path so the next sync retries missing metadata via `ensureReconciledMetadata`.

**Reference** Branch `fix/sync-crash-recovery-and-undo-safety`.

---

### 2026-12-26: Walmart gift-card/mixed-order handling, Amazon dry-run/refund-group recovery, and bipartite multi-match

**Description** Four handler and matcher edge cases caused wrong matches, dropped purchases, or corrupted dry-run/refund-group state: (1) Walmart `ErrNoPositiveCharges` with no refunds fell through to `processWithOrderTotal`, risking matching an unrelated same-amount debit; (2) mixed Walmart orders with an unposted purchase (or partial multi-delivery charges) and a posted refund promoted the parent order to `status='success'`, permanently skipping the purchase; (3) `processAmazonReturns` wrote live `status='failed'` records during `-dry-run`, and partial `ProcessRefundGroup` failures left the group unretryable because already-updated credits were filtered out of `[TEMP] Amazon` candidates without recording group metadata; (4) `FindMultipleMatchesWithDates` dereferenced `nil` transactions, did not guard zero transaction/order dates, and used greedy sequential assignment that could starve later charges or pick higher total date diffs. (The initial-write `RequireSnapshot` guard originally in this branch was superseded by `#398`.) Follow-up audits also caught four MEDIUM issues: (5) `undo` on a `pending`/`failed` mixed order silently dropped un-reverted non-refund snapshots without warning and marked them `reverted_at` via `MarkOrderReverted`, risking overwriting original purchase snapshots on re-sync; (6) SQLite `TransactionClaims()` excluded `ot.transaction_id = pr.transaction_id` on `pending`/`failed` rows even though its first UNION branch omits them, diverging from `MockRepository`; (7) a `pending` mixed Walmart order transitioning to `ErrNoPositiveCharges` refund-only committed blank category/notes/splits fields for the already-written refund and left its stale `role='refund'` row active alongside the new `role='matched'` row; (8) `handleResult` gated `o.persistReview(refund.Review)` inside `if !opts.DryRun` and after `recordPendingRefundTransactions`, dropping approved category overrides and leaving rejected LLM guesses cached on `-dry-run` or live ledger-save failures.

**Regression tests** `TestWalmartHandler_ProcessOrder_GiftCardOnly_PermanentSkip` (`internal/application/sync/handlers/walmart_test.go`); `TestRun_WalmartMixedOrder_UnpostedPurchaseWithPostedRefund_TwoRuns`, `TestRun_WalmartMixedOrder_ForceWithUnmatchedPurchasePreservesMatchedClaim`, `TestRun_WalmartMixedOrder_PendingRefundWaitsUntilPosted_TwoRuns`, `TestRun_WalmartMixedOrder_PendingRefundClaimRemainsExpectedAndRival`, `TestRun_WalmartMixedOrder_ClaimedRefundDoesNotContestOtherProvisionalRefund`, `TestRun_WalmartMixedOrder_DismissedUnmatchedSkipsRefundWrite`, `TestRun_WalmartMixedOrder_PendingRefundTransientFailureRetry`, `TestRun_WalmartMixedOrder_UndoPendingRefund`, `TestRun_WalmartMixedOrder_PendingRefundBecomesRefundOnlyOnRun2`, and `TestRun_WalmartMixedOrder_PendingRefundPersistsReview` (`internal/application/sync/walmart_refund_errors_test.go`); `TestTransactionClaims` pending- and failed-refund assertions including `pr.transaction_id == ot.transaction_id` and refund-to-matched superseding (`internal/infrastructure/storage/claims_test.go`); `TestService_RefundOnlyPendingAndFailedUndo` including un-reverted purchase snapshot warning and write-intent preservation across re-sync (`internal/application/undo/service_test.go`); `TestProcessAmazonReturns_DryRunErrorDoesNotWriteFailedRecord` and `TestProcessAmazonReturns_RefundGroupPartialFailureRetryAndUndo` (`internal/application/sync/amazon_returns_test.go`); `TestAmazonHandler_ProcessRefundGroup_PartialFailureRetry` (`internal/application/sync/handlers/amazon_test.go`); `TestMatcher_FindMultipleMatchesWithDates_NilAndZeroDates` (including duplicate-ID pointer deduplication) and `TestMatcher_FindMultipleMatchesWithDates_BipartiteReversesGreedyStarvation` (`internal/domain/matcher/multi_test.go`).

**Fix** Returned `"paid entirely with gift cards/points"` for Walmart `ErrNoPositiveCharges` without refunds; removed the skipped-purchase-to-processed promotion in `WalmartHandler.ProcessOrder` while persisting `role='refund'` rows (including `category_id`, `category_name`, and `notes`) via `recordPendingRefundTransactions` (`RetargetOrderTransaction`, updating `claims.refunds` without superseding active `matched` associations on `-force`, and skipping `recordUnmatched`/`recordPending` when the stored record is already synced), deferring `Pending: true` refund credits when the purchase is unmatched, skipping refund writes on dismissed unmatched orders via `WithSkipUnmatchedRefunds`, including live `pending` and `failed` orders' active refund rows in `TransactionClaims` (scoping the `ot.transaction_id != COALESCE(pr.transaction_id, '')` exclusion in SQLite to `success`/`provisional` rows so SQLite and `MockRepository` match, while tracking synced order IDs explicitly on `TransactionClaims.synced` and tagging refund entries in `expectedCharge` so `expectedCharges()` keeps unmatched purchase charges while dropping already-claimed refund credits), skipping already-written refunds on non-`-force` retry via `WithProcessedRefundIDs` for both `pending` and `failed` records (hydrating category/notes/splits read-only from live Monarch state via `describeAlreadyProcessedRefund` so refund-only promotions do not commit blank audit fields, and superseding prior `role='refund'` rows whose `transaction_id` is replaced in `ReplaceOrderTransactions`), and allowing `undo` to revert active `role='refund'` snapshots on `pending`/`failed` orders (excluding unfinished merges) while warning about excluded non-refund snapshots (flagging logged `api_calls` write intents) and preserving them via `MarkOrderRevertedPreservingSnapshots`; moved `o.persistReview(refund.Review)` on unmatched mixed Walmart orders outside `if !opts.DryRun` and before any ledger-save error return, matching `persistCommittedResult`; guarded `o.recordError` with `if !opts.DryRun` in `processAmazonReturns`, recorded group metadata on partial `ProcessRefundGroup` failures, and matched already-applied group credits by exact summary and returned-item lines on retry (skipping re-writes when category and notes already match); and replaced greedy matching in `FindMultipleMatchesWithDates` with nil/zero-date-safe, ID-deduplicated successive shortest augmenting path bipartite matching (minimizing total date difference) while keeping `validateMultiMatchSum` unchanged.

**Reference** Branch `fix/walmart-amazon-handler-edge-cases`.

---

### 2026-12-26: Walmart multi-delivery merges overwrote card charges with `order.GetTotal()`, and multi-category splits dropped tip/fees and dumped deltas onto the largest split

**Description** Two financial-math bugs affected multi-category and multi-delivery syncs: (1) `WalmartHandler.processMultiDeliveryOrder` passed the unwrapped `order` to `mergeCharges`, so consolidating a partial gift-card multi-delivery order overwrote the Monarch transaction total (and recorded `UnfinishedMerge.Total`) with `order.GetTotal()` instead of the sum of matched bank charges; and (2) `splitter.buildMultiCategorySplits` ignored `order.GetTip()` and `order.GetFees()` and applied the full difference between `transaction.Amount` and `items + tax` onto `splits[largestIdx]`, which could invert a purchase split to positive (or a refund split to negative) whenever a gift card or adjustment exceeded the largest category.

**Regression tests** `TestWalmartHandler_ProcessOrder_MultiDelivery_PartialGiftCard_ConsolidatesChargeSum` in `internal/application/sync/handlers/walmart_test.go` (partial gift card, 1-cent ledger drift, and `UnfinishedMerge.Total`), `TestSplitter_ProportionalTipFeesAndTransactionScaling` in `internal/domain/splitter/splitter_test.go` (partial gift cards larger than the largest category across two and three categories, proportional tip and fees with and without gift cards, zero subtotal fallback, partial refunds with negative and positive items, and single-category non-split invariant), and `shipping fees` / `tip` subtests in `TestAllocatedAmazonOrderSplitsDoNotAddTaxTwice` (`internal/application/sync/handlers/amazon_test.go`).

**Fix** Wrapped `order` in `&ledgerAmountOrder{Order: order, ledgerAmount: sumMatchedTransactions(matchedTxns)}` in `processMultiDeliveryOrder` (matching `amazon.go`, `finishRecordedMerge`, and `MergeNote` charge sums) and updated `docs/walmart-multi-delivery.md`. In `buildMultiCategorySplits`, included `order.GetTax() + order.GetTip() + order.GetFees()` proportionally across categories (falling back to the item sum when `order.GetSubtotal()` is zero), scaled category totals proportionally to `|transaction.Amount|` whenever `|transaction.Amount|` differs from `|expectedTotal|` by more than `0.01 + 1e-9`, and reserved the `largestIdx` adjustment strictly for cent rounding. Also overrode `GetTip()` and `GetFees()` to return `0` on `allocatedAmazonOrder` (`internal/application/sync/handlers/amazon.go`) so already-allocated Amazon shipments do not double-count order-level shipping/tip extras.

**Reference** Branch `fix/financial-math-and-split-allocation`.

---

### 2026-12-26: SQLite `DELETE` + `BEGIN DEFERRED` deadlocks and non-atomic record/claim writes

**Description** (1) `NewStorage` opened SQLite in default `DELETE` journal mode with `BEGIN DEFERRED` transactions, so concurrent pooled read-then-write transactions (`SaveLedger`, `SaveTransactionSnapshot`, `RetargetTransactionSnapshot`, `MarkOrderReverted`) hit immediate `SQLITE_BUSY` upgrade deadlocks without waiting for `busy_timeout`. (2) `recordSuccessWithResult` (`recording.go`) and `finishRecoveredSplit` (`split_recovery.go`) saved `processing_records` and replaced `order_transactions` in separate transactions, leaving `processing_records` and `TransactionClaims()` drifted if replacing `order_transactions` failed.

**Regression tests** `TestNewStorage_EnablesWALAndImmediateTransactions` and `TestStorage_ConcurrentReadThenWriteNoSQLiteBusy` in `internal/infrastructure/storage/concurrency_test.go`; `TestSaveRecordWithTransactions_AtomicRollbackAndRefundPreservation` in `internal/infrastructure/storage/claims_test.go`; `TestRecordSuccessWithResult_RollsBackRecordWhenOrderTransactionsFail` and `TestFinishRecoveredSplit_RollsBackRecordWhenOrderTransactionsFail` in `internal/application/sync/atomicity_test.go`; updated `TestClaims_FailedRowsKeepEarlierTransactions` and `TestLedgerSaveError_FinishRecoveredSplitReplaceOrderTransactionsFails`.

**Fix** Enabled `_pragma=journal_mode(WAL)` and `_txlock=immediate` in `NewStorage` (leaving read-only `BeginTx` transactions deferred and `:memory:` databases clean). Added `SaveRecordWithTransactions` to `storage.OrderRepository` (`Storage` and `MockRepository`) reusing shared `saveRecordTx` and `replaceOrderTransactionsTx` helpers, and switched both `recordSuccessWithResult` (non-dry-run with `result != nil`) and `finishRecoveredSplit` to commit records, attempts, and `order_transactions` in one transaction while clearing `claims.unsaved` on recovery success.

**Reference** Branch `fix/sqlite-atomicity-and-wal-concurrency`.

---

### 2026-12-26: API server cross-site guard gap on `/api/transactions`, undecoded refund path IDs, Walmart `order_id` validation drift, and nil-repo 500s

**Description** Four HTTP API and service bugs existed: (1) `requiresSameSiteAdmission` in `internal/api/server.go` omitted `GET /api/transactions` and `GET /api/transactions/{id}`, letting cross-site `Origin` or `Sec-Fetch-Site: cross-site` requests invoke live Monarch calls; (2) `OrdersHandler.Get`, `LedgersHandler.GetByOrderID`, `LedgersHandler.GetHistoryByOrderID`, and `TransactionsHandler.Get` read raw `chi.URLParam` instead of `decodePathParam`, so percent-encoded IDs (such as `homedepot-refund%3AWN123456`) missed or returned empty results and malformed `%ZZ` escapes were not rejected with `400`; (3) `SyncService.StartSync` neither trimmed `req.OrderID` nor rejected Walmart requests carrying `order_id` (including whitespace-only, matching CLI `#380`) or whitespace-only `order_id` values on any provider (which would otherwise widen into a full sync); and (4) legacy read handlers (`orders`, `items`, `runs`, `stats`, `ledgers`) dereferenced a nil `h.repo` and recovered as `500` instead of returning `503`.

**Regression tests** `TestServer_LiveAndPrivilegedRoutesRequireSameSiteAdmission` in `internal/api/server_security_internal_test.go`, `TestServer_PercentEncodedPathParams` and `TestServer_NilRepoReturns503` in `internal/api/server_test.go`, `TestSyncService_StartSync_OrderIDValidationAndTrimming` in `internal/application/service/sync_service_test.go`, and `TestSyncHandler_StartSync_OrderIDValidationAndTrimming` in `internal/api/handlers/sync_test.go`.

**Fix** Added `/api/transactions` and `/api/transactions/` to `requiresSameSiteAdmission`, switched `orders.go`, `ledgers.go` (order ID routes), and `transactions.go` to `decodePathParam` (returning `400` on invalid encoding), checked raw `req.OrderID != ""` for `walmart` and `rawOrderID != "" && req.OrderID == ""` for all providers with `ErrInvalidSyncRequest` while trimming `req.OrderID` for non-`walmart` providers in `SyncService.StartSync`, and added `if h.repo == nil` `503` (`"storage is not configured"`) guards across `orders.go`, `items.go`, `runs.go`, `stats.go`, and `ledgers.go`.

**Reference** Branch `fix/api-security-encoding-and-parity`.

---

### 2026-12-26: Provider timeout handling, Return Center security, cookie clobber, SIWC refresh cleanup, and legacy keyring active pointer fixes

**Description**
- **Walmart `FetchOrders` (F3):** Treated per-request `context.DeadlineExceeded` timeouts on detail fetches as fatal cancellations even when the caller context was still live, and could wrap `context.DeadlineExceeded` instead of `context.Canceled` when the caller canceled during `GetPurchaseHistory`. (GraphQL validation and cursor pagination landed separately in #399.)
- **Amazon Return Center & cookie save race (F2):** `returnHistoryClient.Fetch` did not wrap `amazongo.ErrSignInRequired` on sign-in pages (degrading exit code 3 to a non-order error), `resolveReturnURL` and the Return Center HTTP client did not restrict URLs/redirects to HTTPS `amazon.com` / `*.amazon.com` hosts, RMA detail fetches had no context-cancellable pacing, and `Provider.saveCookies` could overwrite newer cookies written by a concurrent `connect amazon` after `getClient` loaded an older snapshot.
- **Target `FetchOrders` (F3):** Treated per-request `context.DeadlineExceeded` timeouts as fatal when caller `ctx` was live. (Incomplete history `PartialErrors` and `MaxOrders` invoice capping landed separately in #396.)
- **OpenAI SIWC token refresh (F5):** Treated `credentials.IsFallbackCleanupError` from `store.Set` as a hard failure, caching `pendingRefresh` and failing the LLM call despite the rotated token already being committed in the keyring. In the follow-up pending-retry reload branch, failing or missing `Get` after `FallbackCleanupError` also swallowed `credentials.ErrNotFound` and could fall through with stale pre-`Set` `WriteID`/`WriteSeq` to re-exchange a single-use refresh token.
- **Legacy keyring active pointer on `Delete` (F6, #373):** When `keyringActiveUser` was missing (`ErrKeyringNotFound`), empty, or `{"provider":""}` (zero timestamp) and the legacy keyring index had a distinct `ActiveProvider`, deleting a fallback-file provider whose active pointer had a zero timestamp stamped a newer clear timestamp that masked the legacy active provider.

**Regression tests** `TestProvider_FetchOrders_PartialDetailFailures` in `internal/adapters/providers/walmart/provider_test.go`; `TestReturnHistoryClient_RejectsAmazonSignInPage`, `TestReturnHistoryClientRejectsSignInOnReturnDetail`, `TestReturnParsingRejectsIncompleteRecordsAndHandlesURLVariants`, `TestReturnHistoryClient_RedirectSecurityAndPacing` in `internal/adapters/providers/amazon/returns_test.go`; `TestProvider_SaveCookiesRespectsDisconnectLeaseAndRemovedFile` in `internal/adapters/providers/amazon/provider_test.go`; `TestFetchOrdersErrors` in `internal/adapters/providers/target/provider_test.go`; `TestSIWCClient_HealthCheck_AndEdgeCases/FallbackCleanupError_on_refresh_or_pending_retry_counts_as_committed_save_with_Warn_log` and `TestSIWCClient_HealthCheck_AndEdgeCases/Pending_retry_FallbackCleanupError_reload_edge_cases` in `internal/adapters/clients/openai/siwc_test.go`; `TestStore_DeletePreservesLegacyKeyringActivePointer` in `internal/infrastructure/credentials/store_test.go`.

**Fix**
- Added `cancelledFetchError(ctx, err, prefix)` in Walmart `FetchOrders`/`fetchPurchaseHistory` so per-request `context.DeadlineExceeded` timeouts on detail fetches degrade to `PartialErrors` when caller `ctx` is live while caller cancellations wrap `context.Canceled`.
- Wrapped `amazongo.ErrSignInRequired` on Return Center sign-in HTML and sign-in redirects (and `amazongo.ErrBlocked` on captcha redirects), sanitized `httpClient.Do` transport/redirect errors with `httpsec.SanitizeTransportError`, enforced HTTPS `amazon.com` / `*.amazon.com` (default/443 port, no userinfo or trailing dot) in `resolveReturnURL` and a `httpsec.WrapSafeClient`-backed `CheckRedirect` guard, paced RMA detail fetches with `llmretry.SleepWithContext`, and recorded/checked a SHA-256 cookie file digest across `getClient` and `saveCookies` (under the Amazon cookie lease, refreshing the digest after a successful save).
- Updated Target `FetchOrders` to use `fatalFetchError(ctx, err)` (matching Amazon/Costco) so per-request timeouts when caller `ctx` is live degrade to `PartialErrors` while caller cancellation/deadline aborts fatally.
- Treated `credentials.IsFallbackCleanupError` as a committed save with a `slog.Warn` log in both OpenAI SIWC fresh-refresh and pending-retry paths (clearing `pendingRefresh`, returning sign-in-required on `credentials.ErrNotFound`, and returning `saved.AccessToken` on other reload failures only when it is immediately usable so execution never falls through with a stale pre-`Set` generation).
- In `credentials.fallbackStore.deleteLocked`, avoided stamping a clear timestamp on the fallback file when `loadKeyringActiveLocked` returns `ErrKeyringNotFound` or an empty/zero-timestamp entry (matching `readKeyringActiveStateLocked`), the legacy keyring index names a distinct `ActiveProvider`, and the fallback file's `"key"` active pointer has a zero timestamp.

**Reference** Issue #373; branch `fix/provider-and-credential-reliability`.

---

### 2026-12-26: Walmart `FetchOrders` silently truncated purchase history at default `Limit: 10` without following `NextPageCursor`

**Description** In `internal/adapters/providers/walmart/provider.go`, `FetchOrders` called `GetPurchaseHistory` only once with `Limit: 0` (which `walmart-client-go` defaults to `10`), ignored `PageInfo.NextPageCursor`, and did not validate `resp` or `OrderHistoryV2.OrderGroups` via `connectadapter.ValidateWalmartHistoryResponse`. Accounts with more than 10 order groups in the requested window silently dropped older orders (or split-fulfillment groups on later pages), a `nil` response panicked, and HTTP 200 GraphQL errors (with `resp != nil` and `OrderGroups == nil`) silently truncated results as empty.

**Regression tests** `TestProvider_FetchOrders_PurchaseHistoryPagination` in `internal/adapters/providers/walmart/provider_test.go` covering multi-page cursor pagination (`Limit: 20`) with cross-page split-fulfillment collapsing, `MaxOrders` early stop, `maxHistoryPages` cap, repeated cursor (including whitespace), stalled empty page with non-empty cursor, `nil` response and `nil` `OrderGroups` on page 1 vs page 2, transient error on page 2 with/without usable orders, `ErrBotChallenge` and context cancellation/deadline fail-fast on page 2, non-wrapping error under canceled context, incomplete history with only active orders, and `MaxOrders` suppressing `ErrPurchaseHistoryIncomplete` and warnings when satisfied.

**Fix** Added exported `ErrPurchaseHistoryIncomplete`, defaults `defaultHistoryPageSize = 20` and `defaultMaxHistoryPages = 50`, optional `historyPageSize`/`maxHistoryPages` fields on `Provider`, `fetchPurchaseHistory`, and pure `countCompletedOrders` (using `collapseOrderSummaries` without duplicate logging). The loop checks `ctx.Err()` before pages `> 1`, fails fast on page 1 errors or invalid `orderHistoryV2` responses and on cancellation, deadline exceeded, or `walmartclient.ErrBotChallenge` on any page, validates each page with `connectadapter.ValidateWalmartHistoryResponse`, records page `> 1` transient errors and invalid responses (`ErrPurchaseHistoryIncomplete` + validation error), empty pages with a cursor, repeated cursors, and the page cap in `historyErrs` (`PartialErrors`), stops early right after checking `nextCursor == ""` when `opts.MaxOrders` completed unique orders are accumulated (avoiding spurious warnings/errors once `-max` is satisfied), and generalizes the zero-usable-orders fatal return to wrap `errors.Join(partialErrors...)`.

**Reference** Branch `fix/walmart-purchase-history-pagination`.

---

### 2026-12-26: Target dropped incomplete history warnings, exceeded `MaxOrders` on split invoices, ignored `PartialErrors` in `target orders`, and dropped `ctx` in `defaultRunTargetOrders`

**Description** `internal/adapters/providers/target/provider.go` discarded the `complete` flag from `targetgo.HistorySince`, so hitting the page limit only logged a warning and exited cleanly with truncated results. `FetchOrders` also checked `opts.MaxOrders` only at the top of the inner summary loop, allowing multi-invoice orders to push `len(orders)` past `MaxOrders` and triggering an unnecessary `PurchaseOnline` `OrderHistory` call when `PurchaseStore` already filled `MaxOrders`. In `internal/cli/router.go`, `defaultRunTargetOrders` dropped `ctx` by calling `NewTargetProviderWithLogger` (which uses `context.Background()` during Target's expiry wait) and ignored `FetchResult.PartialErrors`, causing `itemize target orders` to exit 0 on partial failures and truncated history.

**Regression tests** `TestFetchOrdersIncompleteHistory` and `TestFetchOrdersMaxOrdersWithSplitInvoices` in `internal/adapters/providers/target/provider_test.go`, plus `TestTargetOrdersCLI` and `TestDefaultRunTargetOrdersRespectsContext` in `internal/cli/target_test.go`.

**Fix** Added exported `ErrOrderHistoryIncomplete`, changed `listSince` to return `complete`, tracked `incomplete` separately from detail `partialErrors`, enforced `opts.MaxOrders` at the top of the labeled `outer:` loop and immediately after each append (leaving `p.details()` whole), deferred the page-limit `Warn` log and `incomplete` errors until after checking whether `MaxOrders` was satisfied (always keeping detail errors), and generalized the fatal zero-order error to wrap `errors.Join(partialErrors...)`. Extracted `runTargetOrders` in `internal/cli/target.go` to print valid JSON first and then return a pluralized wrapped error (`(1 error)` / `(%d errors)`) when `len(fetched.PartialErrors) > 0`, updated `defaultRunTargetOrders` to call `NewTargetProviderWithContext(ctx, ...)` and delegate to `runTargetOrders`, and removed the now-orphaned `NewTargetProviderWithLogger` wrapper.

**Reference** Branch `fix/target-pagination-max-and-cli`.

---

### 2026-12-26: Amazon and Walmart first-write paths wrote to Monarch without requiring an undo snapshot

**Description** `SimpleHandler` and reconciliation set `SyncMetadataConfig.RequireSnapshot = true`, but `AmazonHandler` and `WalmartHandler` always passed `h.syncMeta` with `RequireSnapshot: false` to `ApplySingleTransaction`, `applySingleCategoryUpdate`, and `ApplySplitTransaction`. When `RecordSnapshot` failed on a first write where nothing had been mutated yet (single-charge Amazon/Walmart orders, unmerged single-transaction Walmart aggregate matches, standalone Amazon refunds, the first credit of an Amazon refund group, and the first writable Walmart refund credit), both handlers logged a warning and mutated Monarch anyway, leaving transactions that `itemize undo` could not restore.

**Regression tests** `internal/application/sync/handlers/require_snapshot_test.go`: `TestAmazonHandler_FirstWrite_SnapshotFailureAborts`, `TestAmazonHandler_PostMerge_SnapshotFailureWarnsAndCompletes`, `TestAmazonHandler_ProcessRefund_SnapshotFailureAborts`, `TestAmazonHandler_ProcessRefundGroup_SnapshotFailure`, `TestWalmartHandler_FirstWrite_SnapshotFailureAborts`, `TestWalmartHandler_PostMerge_SnapshotFailureWarnsAndCompletes`, `TestWalmartHandler_MixedOrderInlineRefund_SnapshotFailure`, and `TestWalmartHandler_ProcessRefundCharges_MultiCreditSnapshotFailure` (each covering single-category and split writes where applicable).

**Fix** Set a local `meta := h.syncMeta` copy per write path:
- `amazon.go`: `meta.RequireSnapshot = merged == nil` so single-charge orders abort on snapshot failure while fresh consolidations, resumed recorded merges, and unrecorded merges explicitly set `false` and finish writing.
- `amazon_refunds.go`: `meta.RequireSnapshot = true` in `ProcessRefund` (single-category and split) and `meta.RequireSnapshot = i == 0` in `ProcessRefundGroup` (abort before any write on the first credit; finish remaining credits after earlier writes succeeded).
- `walmart.go`, `walmart_multi_delivery.go`, `walmart_refunds.go`: added `requireSnapshot bool` to unexported `applySingleTransaction` and `categorizeAndApplySplits`, passing `true` from `processWithOrderTotal` and `processWithLedgerAmount`, `!IsMergeNote(matchedTxns[0].Notes)` from single-transaction `processMultiDeliveryAggregateFallback`, `false` from post-merge paths (`processMultiDeliveryOrder`, `finishRecordedMerge`, multi-transaction aggregate fallback), and `len(refunds) == 0` from `processRefundCharges` (so refund-only orders and mixed-order inline refunds abort their first refund write without rolling back a committed, undoable purchase).

Remaining limit: post-merge split writes intentionally warn and complete to avoid leaving consolidated charges half-done, and `Consolidator.saveConsolidationSnapshot` (`internal/application/sync/consolidator.go`) still logs and continues when saving pre-consolidation snapshots fails.

**Reference** Branch `fix/require-snapshot-first-writes`.

---

### 2026-12-26: `Storage.IsProcessed` swallowed SQL errors, risking re-matching and incomplete Amazon refund groups

**Description** `Storage.IsProcessed` returned `bool` via `err == nil && count > 0`, silently treating any SQL read error as "not processed". In `processOrderWithReport`, a failed lookup could proceed into order matching and Monarch writes (if `GetRecord` had returned `nil, nil`). In `processAmazonReturns`, a failed lookup on one return could both re-match an already processed refund onto another credit (moving ownership) and shrink a same-amount/same-date refund group so a remaining sibling matched a lone credit.

**Regression tests** `TestStorage_IsProcessed` (closed DB returns an error and `false`), `TestMockRepository_IsProcessed` and `TestMockRepository_Reset` (`IsProcessedErr`) in `internal/infrastructure/storage/storage_test.go`; `TestProcessAmazonReturns_IsProcessedError` (previously processed refund preserves Monarch, credit ownership, and `status='success'`; sibling skipped in both orders when `IsProcessed` fails on one member of a same-amount refund group) in `internal/application/sync/amazon_returns_test.go`; and `TestProcessOrderWithReport_IsProcessedErrorFailsClosed` in `internal/application/sync/process_order_test.go`.

**Fix** Changed `OrderRepository.IsProcessed` (plus `Storage`, `MockRepository` with `IsProcessedErr` reset in `Reset()`, and all test callers) to return `(bool, error)`. `Storage.IsProcessed` now returns `(false, err)` on `QueryRow`/`Scan` error. `processOrderWithReport` fails closed with `OutcomeError` and wraps the error (`check processing status: %w`). `processAmazonReturns` computes each return's `date|bank_amount` group key before calling `IsProcessed`, records an `OutcomeError` without calling `o.recordError` (avoiding SQLite writes and spurious `processing_attempts` rows with `status='failed'` on a dedup read error, including in `-dry-run`), taints that group key, and skips remaining members of any tainted group with `OutcomeSkipped` (`"same-amount refund group incomplete after dedup read error"`).

**Reference** Branch `fix/dedup-isprocessed-error`.

---

### 2026-12-26: Costco silently fell back on `GetReceiptDetail` failures and demoted `GetReceipts` auth errors to `PartialErrors`

**Description** In `internal/adapters/providers/costco/provider.go`, when `opts.IncludeDetails` was true and `GetReceiptDetail` returned a non-cancellation error (or returned `(nil, nil)`), `fetchReceipts` logged a warning, added nothing to `FetchResult.PartialErrors`, and appended a zero-item summary `CostcoOrder` instead. It also omitted `IsAuthError(err)` and `context.DeadlineExceeded` checks on `GetReceiptDetail` errors, and `FetchOrders` omitted `IsAuthError(receiptsErr)` on top-level `GetReceipts` errors so an expired login could be masked inside `PartialErrors` whenever `GetOnlineOrders` succeeded.

**Regression tests** `TestProvider_FetchOrders_ReceiptDetailErrors` (mixed success/failure, all details failing with/without online orders, `nil` detail response, auth and deadline fail-fast on `GetReceiptDetail`, `GetReceipts` auth fail-fast, online error plus all receipt details failing, `IncludeDetails=false`, and non-card-only skip) and updated `TestProvider_FetchOrders_LookupFailures` (`receipts auth failure fails fast even when online succeeds`) in `internal/adapters/providers/costco/provider_test.go`.

**Fix** Changed `fetchReceipts` to return `([]providers.Order, []error, error)`, fail fast on context cancellation, `context.DeadlineExceeded`, or `IsAuthError(err)` during `GetReceiptDetail`, and record non-fatal detail errors (or nil responses) wrapped with the receipt barcode in `partialErrors` while skipping the summary fallback. Updated `FetchOrders` to fail fast on `IsAuthError(receiptsErr)` / `context.Canceled` / `context.DeadlineExceeded` (plus caller `ctx.Err()`), merge `receiptPartialErrs` into `FetchResult.PartialErrors`, and return a fatal error when zero usable orders remain after both sources fail or all attempted receipt detail fetches fail.

**Reference** Issue #382; branch `fix/costco-receipt-detail-errors`.

---

### 2026-12-26: CLI help overstated `-dry-run` isolation and `-order-id` support, and `walmart -order-id` failed late

**Description** Top-level and shared provider help described `-dry-run` as `"Run without making changes"` even though dry runs persist dry-run state and category cache entries in local SQLite, and offered `-order-id` without noting that Walmart always rejects it and Costco supports warehouse receipt barcodes only. Passing `-order-id` to `itemize walmart` also ran config loading and Monarch preflight before failing at runtime with exit code `1` (including whitespace-only values).

**Regression tests** `TestRouter_WalmartRejectsOrderIDEarly` (plain, whitespace-only, and JSON) and `TestHelpWording_DryRunAndOrderID` in `internal/cli/help_wording_test.go`, plus updated `internal/cli/router_test.go` and `internal/cli/sync_all_test.go`.

**Fix** Rejected `providerName == "walmart" && flags.OrderID != ""` early in `runProvider` (`internal/cli/router.go`) with `ExitCodeUsage` (`2`) before loading config or running sync, and updated `-dry-run` and `-order-id` help/error wording across `usage.go`, `flags.go`, `sync_all.go`, and `docs/configuration.md`.

**Reference** Branch `fix/cli-help-and-walmart-order-id`.

---

### 2026-12-26: Target, Walmart, and Home Depot dropped failed detail fetches from `FetchResult.PartialErrors`

**Description** Non-fatal per-order detail errors in Target (`internal/adapters/providers/target/provider.go`), Walmart (`internal/adapters/providers/walmart/provider.go`), and Home Depot (`internal/adapters/providers/homedepot/provider.go`) were logged and skipped without populating `FetchResult.PartialErrors`. Target and Walmart could return an apparently clean empty sync when every attempted detail failed, Walmart could swallow `context.Canceled`/`context.DeadlineExceeded` on the final order's `GetOrderWithGroup` call, and Home Depot hid failed purchases whenever at least one other purchase succeeded.

**Regression tests** `TestFetchOrdersErrors`, `TestOrderChargedInParts`, and `TestItemWithoutName` in `internal/adapters/providers/target/provider_test.go`; `TestProvider_FetchOrders_PartialDetailFailures` in `internal/adapters/providers/walmart/provider_test.go`; `TestProvider_FetchOrders_SkipsFailedDetail` and `TestProvider_FetchOrders_RejectsIncompleteInstoreIdentity` in `internal/adapters/providers/homedepot/`; and `TestProviderPartialFetch_SummaryJSONAndExitCode` in `internal/cli/provider_partial_fetch_test.go`.

**Fix** Accumulated wrapped (and, for Home Depot, sanitized) per-order detail errors in `PartialErrors` across all three providers, preserved `PartialErrors` on Target's `MaxOrders` early return, returned fatal errors when all attempted lookups failed with no usable orders remaining (and on Walmart `ctx.Err()`/cancellation during detail fetch), kept intentional skips (including Home Depot unreadable refunds) separate, and updated `internal/adapters/providers/types.go` and `docs/adding-providers.md`.

**Reference** Branch `fix/provider-partial-fetch-errors`.

---

### 2026-12-26: Failed SQLite ledger saves after Monarch writes still reported a successful sync

**Description** After a successful Monarch write, `recordSuccessWithResult` (`internal/application/sync/recording.go`) logged `SaveRecord` failures and returned `false`, and `recordOrderTransactions` logged `ReplaceOrderTransactions` failures and returned nothing. Callers (`orchestrator.go`, `amazon_returns.go`, and `split_recovery.go`) still incremented `ProcessedCount` / `RefundProcessedCount`, left `ErrorCount` at `0`, emitted `OutcomeProcessed` / `OutcomeRefund`, and exited `0`.

**Regression tests** `TestLedgerSaveError_NormalOrderSaveRecordFailsAndRecovers`, `TestLedgerSaveError_SaveRecordFailurePreservesClaimAndReview`, `TestLedgerSaveError_ReplaceOrderTransactionsFails`, `TestLedgerSaveError_DryRunSaveRecordFails`, `TestLedgerSaveError_FinishRecoveredSplitReplaceOrderTransactionsFails`, and `TestLedgerSaveError_AmazonRefundGroupSaveFails` in `internal/application/sync/ledger_save_error_test.go`, plus `TestLedgerSaveFailure_ExitCodeAndJSON` in `internal/cli/ledger_save_exit_test.go`. Updated `newInterruptedSplit` (`split_recovery_test.go`) and `TestProcessAmazonReturnsReleasesEarlierCreditOnlyWhenSaved` (`amazon_returns_test.go`).

**Fix** Changed `recordSuccessWithResult`, `recordOrderTransactions`, and `persistCommittedResult` to return wrapped errors. Callers now match the existing partial-error precedent: increment `ErrorCount`, append the wrapped error (prefixing live failures with `"monarch updated, but ..."` and dry-run failures with `"record dry-run result: ..."`), leave `ProcessedCount` / `RefundProcessedCount` unchanged, emit `OutcomeError` while preserving committed transaction/split/refund metadata on `OrderReport`, keep `TransactionClaims` holds and `unmatched_orders` open, and still persist user review overrides when Monarch was updated.

**Reference** Branch `fix/ledger-save-error-propagation`.

---

### 2026-12-26: Reconciliation overwrote manual split edits and finalized orders after failed metadata updates

**Description** In `reconcileStoredOrder` (`internal/application/sync/reconciliation.go`), two safety defects affected provisional and redirected posted orders. First, the guard against overwriting differing splits only ran when `resolved.inferred` was true, so a same-ID posted transaction (hidden parent fetched by ID or listed parent with `HasSplits=true`) or a Monarch-redirected posted transaction had its manually edited split categories/notes overwritten by `applyCachedState`, and a single-category provisional order that was manually split did not check `HasSplits`. Second, the error returned by `ensureReconciledMetadata` was discarded (`_`), so a failed owner, review-flag, or sync-tag write still saved `status="success"` and was permanently skipped on subsequent syncs.

**Regression tests** `TestProcessOrder_PreservesManualSplitEditsOnPostedTransaction`, `TestProcessOrder_PreservesManualSplitsOnSingleCategoryProvisional`, `TestProcessOrder_StaleHasSplitsFlagWithNoChildrenReappliesSplits`, `TestProcessOrder_MatchingOwnerDoesNotMarkSnapshotOwnerModified`, and `TestProcessOrder_RetriesFailedMetadataDuringReconciliation` in `internal/application/sync/reconciliation_test.go`.

**Fix** Bumped `github.com/eshaffer321/monarch-go/v2` to `v2.4.1` so `Transaction.HasSplits` and `TransactionDetails.Splits` decode Monarch's `hasSplitTransactions` / `splitTransactions` fields and `Transactions.Query` selects `hasSplitTransactions`. Extended `cachedStateMatches` to report `hasExistingSplits` (`transaction.HasSplits` for single-category records, and authoritative `len(current) > 0` from `GetSplits` for split records). For confirmed (`!resolved.inferred`) posted transactions with differing existing splits, reconciliation now logs a warning, skips `applyCachedState` and metadata mutation, finalizes the order as `success` with reason `"preserved existing splits on posted transaction"` (so `itemize learn` can observe the edits), and still reapplies cached state when the posted transaction lost all splits (including when a stale `HasSplits` flag is set with empty children). When `ensureReconciledMetadata` runs on matching state, reconciliation now marks `OwnerModified = true` on the snapshot immediately before issuing a parent or child owner update (never on read-only or already-matching owners), returns `OutcomeError` with the joined error without promoting `status` to `success` on failure, and retries only the missing metadata on the next sync.

**Reference** Branch `fix/reconciliation-edit-and-metadata-safety`.

---

### 2026-12-26: `credentials.Store.Delete` resurrected stale keyring active selection when deleting a winning fallback-file active provider

**Description** In `(*fallbackStore).deleteLocked` (`internal/infrastructure/credentials/store.go`), `fileBeatsKeyring` required `fileMeta.Provider != key`. When the OS keyring still held an older active pointer for another provider and the fallback file held a newer active selection for `key`, calling `Delete(key)` treated keyring as holding a newer active selection (`keyringHasNewerOtherActive = true`), deleted `key` from the file without stamping a clear sequence, and left the stale keyring active pointer intact—resurrecting the old provider on the next `GetActive()`. This became reachable through the sole public clear-active API once `SetActive("")` was removed.

**Regression tests** `TestStore_SetActiveRecordTimestampAndDeleteCrossBackendPreservation/backward_clock_skew_still_preserves_logical_replacement_and_active_changes` and `TestStore_SetActiveRecordTimestampAndDeleteCrossBackendPreservation/frozen_clock_active_sequence_breaks_ties_across_fallback_and_keyring_recovery` in `internal/infrastructure/credentials/store_test.go`.

**Fix** Computed `fileDeletedWasActive := fileActiveErr == nil && fileMeta.Provider == key && fileActiveBeatsKeyring(fileMeta, krTS, krSeq, krObsFileID)` in `(*fallbackStore).deleteLocked` so deleting a winning fallback-file active provider leaves `keyringHasNewerOtherActive` false (stamping the file clear with `clearSeq`) and clears the stale keyring active pointer via `saveKeyringActiveLocked("", s.now().UTC(), clearSeq, fileMeta.WriteID)`.

**Reference** Commit `7c57c10` (`refactor/slop-credentials-auth-clients`).

---

### 2026-12-25: IEEE-754 float64 precision rejected genuine ±$0.01 differences in subset matching and `learn.Detect`

**Description** In IEEE-754 `float64`, `0.06+0.01` evaluates to `0.06999999999999999 < 0.07` and `math.Abs(103.28-103.27)` evaluates to `0.010000000000005116 > 0.01`. While `matcher.go`, `multi.go`, `containsAnyAmount`, and `containsAllAmounts` added a `0.0000001` epsilon to tolerance comparisons, three sites omitted it: `findSubset`'s candidate upper-bound filter (`internal/domain/matcher/subset.go`), `closestSubsetOfSize`'s subset-sum tolerance check (`subset.go`), and `detectSplit`'s split amount check (`internal/domain/learn/learn.go`). As a result, a single charge or multi-charge subset `$0.01` above an order total could fail subset discovery, a `$0.01` split difference could be skipped as `ambiguous_resplit` instead of learning the user's category edit, and bare `difference < bestDifference` tie-breakers in `subsetSummingTo` / `closestSubsetOfSize` let IEEE-754 ULP noise override the fewer-transactions and closer-date tie-breakers.

**Regression tests** `TestFindSubsetByTotal_OneCentFloatPrecisionTolerance` in `internal/domain/matcher/subset_test.go` and `TestDetect_Split/one-cent_IEEE-754_float_precision_boundary_in_split_matching` in `internal/domain/learn/learn_test.go`.

**Fix** Promoted `epsilon = 0.0000001` to a shared package-level constant in `internal/domain/matcher/types.go` (removing six local duplicates across `matcher.go`, `multi.go`, and `subset.go`), applied `+epsilon` to the candidate filter and subset-sum check and `-epsilon` to the tie-breaker comparisons in `internal/domain/matcher/subset.go`, and added `amountEpsilon = 0.0000001` to `detectSplit` in `internal/domain/learn/learn.go`.

**Reference** Commit `e499b65` (`fix/ieee754-one-cent-tolerance`).

---

### 2026-12-24: CLI help contradicted itself on `-cookie-file` support across `itemize -h` and `itemize amazon -h`

**Description** Top-level help (`PrintUsage` in `internal/cli/usage.go`) documented `-cookie-file` as `Explicit Amazon cookie file (amazon only)`, contradicting `internal/cli/router.go` and `ParseSyncFlags` which accept `-cookie-file` for both `amazon` and `homedepot`. Meanwhile, Amazon-specific help (`PrintAmazonUsage` in `internal/cli/flags.go`) described `-cookie-file` as `Explicit Amazon or Home Depot cookie file`. Alongside these CLI help contradictions, authoritative docs had drifted: `docs/providers.md` said "four supported retailers" and omitted Home Depot from its Jump-to links and summary table, `docs/configuration.md` omitted `itemize undo` and 5 supported environment variables (`COSTCO_EMAIL`, `COSTCO_WAREHOUSE`, `HOMEDEPOT_LOOKBACK_DAYS`, `HOMEDEPOT_MAX_ORDERS`, `HOMEDEPOT_COOKIE_FILE`), `docs/adding-providers.md` pointed to unused `ResolveOwner()` instead of `ResolveTargetOwner()`, and `docs/architecture.md` omitted 6 `internal/` packages and `/api/connect/*`.

**Regression tests** `TestCookieFileHelp_ConsistentAcrossTopLevelProviderAndAmazonHelp` in `internal/cli/usage_test.go`.

**Fix** Updated `PrintUsage` (`internal/cli/usage.go`) to document `-cookie-file` for `(amazon and homedepot)` and `PrintAmazonUsage` (`internal/cli/flags.go`) to document it as `Explicit Amazon cookie file (overrides AMAZON_COOKIE_FILE)`. Reconciled `docs/providers.md`, `docs/configuration.md`, `docs/adding-providers.md`, and `docs/architecture.md` against the current codebase.

**Reference** Branch `cli_docs_contradictions_fix`.

---

### 2026-12-23: Default SQLite database path was relative to `$PWD`, creating split deduplication ledgers when run from different directories

**Description** `config.LoadFromEnv()` defaulted `storage.database_path` to bare `"monarch_sync.db"` and `config.LoadOrEnv()` checked only `./config.yaml`. Homebrew users running `itemize sync` from different directories silently created separate empty SQLite databases (losing deduplication history and risking duplicate Monarch splits), and `LoadOrEnv_WithPath` left `storage.database_path` empty when omitted from `config.yaml`.

**Regression tests** `TestDefaultDatabasePath` (`fresh install defaults to ~/.itemize/monarch_sync.db`, `falls back to legacy ./monarch_sync.db when ~/.itemize/monarch_sync.db does not exist`, `prefers ~/.itemize/monarch_sync.db when both exist`, `MONARCH_DB_PATH overrides default with home expansion`), `TestLoadOrEnv_GlobalConfigAndRelativeDB`, `TestNewStorage_CreatesParentDirectory`, and `TestTryAcquire_CreatesParentDirectory`.

**Fix** Added `config.DefaultConfigPath()` (`~/.itemize/config.yaml`) and `config.DefaultDatabasePath()` (`MONARCH_DB_PATH` > existing `~/.itemize/monarch_sync.db` > existing legacy `./monarch_sync.db` > `~/.itemize/monarch_sync.db` on fresh installs) with `~/` expansion. Updated `config.LoadOrEnv()` to fall back to `~/.itemize/config.yaml` when `./config.yaml` is absent (resolving relative `storage.database_path` against `~/.itemize/`), and defaulted empty `storage.database_path` in `LoadOrEnv_WithPath`. Updated `storage.NewStorage` and `procguard.TryAcquire` to create missing parent directories (`0o700`) for plain file paths. Updated `docs/configuration.md` and `internal/testutil/testenv`.

**Reference** Commit `ae42f6c` (`fix/default-home-db-path`).

---

### 2026-12-21: Costco requests were never rate-limited and `OrderProvider` carried unused capability methods (issue #251)

**Description** `providers.OrderProvider` required four methods with zero production callers (`SupportsDeliveryTips`, `SupportsRefunds`, `SupportsBulkFetch`, and `GetRateLimit`), implemented across all five providers and eight test fakes. Meanwhile, `costco.Provider` declared `rateLimit: 3 * time.Second` ("Conservative rate limit for Costco") and never read it outside `GetRateLimit()`, and `costco-go` v0.6.0 has no internal rate limiter, so paginated `GetOnlineOrders` calls, `GetReceipts`, and the `GetReceiptDetail` loop ran back-to-back. `walmart.Provider` also carried an unused `rateLimit: 2 * time.Second` field duplicating the live `RateLimit: 2 * time.Second` / `LedgerRateLimit: 30 * time.Second` throttling already enforced inside `walmart-client-go` v2.3.0 via `connectadapter.NewWalmartTempClient`.

**Regression tests** `TestProvider_FetchOrders_EnforcesRateLimit` (failed before the fix with `3–72µs` gaps between consecutive calls instead of `>= 30ms`) and `TestProvider_RateLimit_PacingAndCancellation` (`internal/adapters/providers/costco/provider_test.go`).

**Fix** Removed `SupportsDeliveryTips`, `SupportsRefunds`, `SupportsBulkFetch`, and `GetRateLimit` from `providers.OrderProvider`, all five providers, and all eight test fakes, removed the constant-only capability tests (updating `TestNewProvider_RateLimit` in Home Depot to inspect `rateLimit` directly), and deleted the dead `walmart.Provider.rateLimit` field. Added context-aware `waitRateLimit` and `markRequestDone` to `costco.Provider` reusing `llmretry.SleepWithContext` (default `3s` spacing from the end of each API call across `fetchOnlineOrders`, `fetchReceipts`, `GetOrderDetails`, and `HealthCheck`, including after non-fatal `GetOnlineOrders` errors), plus fail-fast handling in `fetchReceipts` and `FetchOrders` when caller context is canceled or reaches its deadline during a pacing wait or `GetReceiptDetail`. Updated `docs/adding-providers.md` to drop the `GetRateLimit()` reference.

**Reference** [Issue #251](https://github.com/eshaffer321/itemize/issues/251), [PR #345](https://github.com/eshaffer321/itemize/pull/345).

---

### 2026-12-22: Costco online orders truncated after page 1, dropped ISO dates, and fabricated splits with missing item prices (issue #282)

**Description** Three bugs affected Costco.com online orders on the sync path: (1) `Provider.fetchOnlineOrders` requested only page 1 (`pageSize <= 10`) and ignored `OnlineOrdersResponse.TotalNumberOfRecords`, silently dropping online orders past the first 10 in the lookback window; (2) `Provider.convertOnlineOrder` parsed `OrderPlacedDate` only with `"2006-01-02T15:04:05"` and discarded parse errors, turning date-only (`"2006-01-02"`) or RFC3339 timestamps into `time.Time{}` (which could never match and polluted `unmatched_orders` as permanently pending at 0 days old); and (3) because `costco-go` online order line items currently expose no per-item prices (`costco-go#44`), multi-category online orders entered `buildMultiCategorySplits` with every item priced at `$0.00`, causing the rounding balance step to dump 100% of `transaction.Amount` onto the first split and leave the remaining splits at `$0.00` with `NeedsReview=false`. In addition, `extractCategoryNameFromNotes` copied the first category header into `CategoryName` on multi-section notes-only writes, masking mixed-category labels in reports, and `-interactive` review fabricated equal `1/N` split amounts when item prices were zero.

**Regression tests** `TestConvertOnlineOrder_DateParsingAndNilGuard`, `TestProvider_FetchOnlineOrders_SkipsUnparseableDates`, `TestProvider_FetchOnlineOrders_Pagination`, `TestProvider_FetchOrders_PaginationErrorsAndMerge` (`internal/adapters/providers/costco/provider_test.go`), `TestSplitter_UnpricedOrdersAndZeroPriceRebates` (`internal/domain/splitter/splitter_test.go`), `TestRealSplitter_MixedMappedAndUnassigned_NotesOnlyNeedsReview`, `TestRealSplitter_UnpricedMultiCategory_NotesOnlyNeedsReview` (`internal/application/sync/handlers/real_splitter_test.go`), `TestSimpleHandler_OrderLinkCompatibility` (`internal/application/sync/handlers/simple_test.go`), `TestBuildOrderReportAt_MixedAndAllUnassignedNotesOnlyLabel`, `TestBuildReconciledRecordReport_ResolvesCategoryNameFromMonarchList` (`internal/application/sync/report_test.go`), `TestTerminalReviewer_UnpricedMultiCategory_NotesOnlyNoticeAndSingleCategoryEdit` (`internal/cli/review_test.go`), and `TestCostcoOnlineOrders_EndToEndPaginationNotesOnlyReconcileAndLearn` (`internal/cli/costco_online_orders_integration_test.go`). All failed before the fix.

**Fix** Added `parseOnlineOrderDate` (supporting `time.RFC3339Nano`, naive ISO datetimes with/without fractional seconds, and `"2006-01-02"` normalized to UTC), a nil guard in `convertOnlineOrder`, and warn-and-skip handling for zero-dated online orders in `fetchOnlineOrders` matching `#276`. Implemented 1-based pagination in `fetchOnlineOrders` with constant `pageSize` (`defaultOnlinePageSize = 10`, `defaultMaxOnlinePages = 50`), distinct fetched-record tracking separate from date-skipped orders while retaining the last positive `TotalNumberOfRecords`, `seenOrderIDs` deduplication and duplicate-page detection (`ErrOnlineOrdersPaginationIncomplete`), inter-page `ctx.Err()` checks, and partial-page preservation on page 2+ transient errors alongside `FetchResult.PartialErrors` while keeping `#284` fail-fast on auth/cancellation. Added a pure-domain `hasAnyPricedItem` guard in `internal/domain/splitter/splitter.go` so unpriced multi-category orders return notes-only (`Splits: nil, CategoryID: "", CategoryName: ""`) and unpriced non-zero-total orders omit misleading `$0.00` suffixes while priced orders with `$0.00` rebated items continue splitting proportionally. Unified notes-header extraction in `splitter.ExtractSingleCategoryHeader` across sync handlers and `resolveCategoryName` so multi-section notes return `""`, extended `resolveUnassignedOrNotesCategoryName` and `buildReconciledRecordReport` to render `"Mixed (no item prices)"`, and updated `proposalSplits`, `terminalReviewer.render`, and `renderSplits` to omit fabricated split dollars and placeholder `$0.00` amounts while showing a notes-only/review notice in `-interactive` mode.

**Reference** [Issue #282](https://github.com/eshaffer321/itemize/issues/282), [PR #344](https://github.com/eshaffer321/itemize/pull/344).

---

### 2026-12-21: Walmart refund write and lookup failures were reported as skips or swallowed (issue #256)

**Description** Walmart refund failures did not propagate accurately to sync results. For refund-only orders, `processRefundOnlyOrder` converted every non-review error from `processRefundCharges` into `ProcessResult{Skipped: true, SkipReason: err.Error()}` and returned `nil`, so unmatched refund credits failed with exit code `1` instead of skipping as pending/unmatched, while Monarch write and auth errors lost their wrapped error chain (`errors.Is(err, ErrMonarchAuth)` became `false`). For mixed orders, `WalmartHandler.ProcessOrder` logged a warning and returned `(result, nil)`, swallowing Monarch refund write/auth errors completely. In addition, `getRefundCharges` and `getRefundItems` logged warnings and returned `nil` on non-`ErrPaymentPending` errors, and `MonarchAdapter.UpdateTransaction`/`UpdateSplits` returned raw `monarch-go` auth errors without wrapping `clients.ErrMonarchAuth`.

**Regression tests** `TestMonarchAdapter_WriteAuthErrorsWrapErrMonarchAuth` (`internal/adapters/clients/monarch_test.go`), `TestWalmartHandler_RefundErrorsAndWaitingSkips` (`internal/application/sync/handlers/walmart_test.go`), `TestWalmartHandler_SavesLedgerWhenPurchaseCommitsAndRefundFails` (`internal/application/sync/handlers/walmart_ledger_test.go`), `TestWalmartHandler_RecordedMerge_ChecksRefundsAfterGenericLedgerError` (`internal/application/sync/handlers/partial_merge_test.go`), `TestBuildAndSummarizeMatchDiagnostics` (`internal/application/sync/handlers/match_diagnostics_test.go`), `TestRun_WalmartRefundOnly_WriteAndAuthFailures`, `TestRun_WalmartRefundOnly_NotPostedYetSkipsCleanlyAndTracksUnmatched`, `TestRun_WalmartMixedOrder_PurchaseCommittedWhenRefundFails`, `TestRun_WalmartMixedOrder_ForceRematchAndClaimsOnRefundFailure`, `TestRun_WalmartUnmatchedRefund_DoesNotContestSameAmountPurchase` (`internal/application/sync/walmart_refund_errors_test.go`), `TestBuildOrderReportFromHandlerResult` (`internal/application/sync/report_test.go`), and the Walmart refund `MonarchAdapter` HTTP 401 subtest in `TestExitCodesAndActionRequired` (`internal/cli/json_output_test.go`). All failed before the fix.

**Fix** Normalized raw Monarch auth errors (including HTTP 401/403 responses) via shared `wrapRawMonarchAuth` in `clients.go` across `WrapMonarchError`, `MonarchAdapter.UpdateTransaction`, and `MonarchAdapter.UpdateSplits` (plus `*monarch.Error` 401/403 status codes in `IsRawMonarchAuthError`). Introduced a typed `refundNotMatchedError`/`errRefundNotMatched` sentinel and shared `SkipReasonRefundNotPosted` waiting skip reason recognized by `IsUnmatchedSkipReason`, updated `BuildMatchDiagnostics` to classify negative debits as `wrong_sign` for negative refund expectations, and updated `prepareClaims` so unmatched rows whose `ExpectedAmount` and `OrderTotal` have opposite signs never contest same-amount debits. Propagated errors from `getRefundCharges`, `getRefundItems`, `processRefundCharges`, and `processRefundOnlyOrder` while preserving the existing `processWithOrderTotal` fallback when `GetFinalCharges` returns a generic ledger error without a recorded merge. On mixed orders whose purchase already wrote to Monarch before a refund failure, `WalmartHandler.ProcessOrder` returns `(result, refundErr)` and `Orchestrator.handleResult`/`processClaimedOrder`/`buildOrderReportAt` persist the committed purchase record, ledger, transaction association, review overrides, claims, and split/source reports while still reporting the wrapped refund error on the sync result (yielding exit code `1`, or `3` for Monarch auth errors).

**Reference** [Issue #256](https://github.com/eshaffer321/itemize/issues/256), [PR #343](https://github.com/eshaffer321/itemize/pull/343).

---

### 2026-12-17: Costco email without tokens incorrectly appeared configured

**Description** Costco discovery and provider setup treated an email address as sufficient credentials even though the Costco SDK authenticates with saved OAuth tokens. An email alone caused discovery to schedule a sync that could not authenticate.

**Regression tests** `TestCostcoEmailWithoutTokensIsNotConfigured` verifies discovery and provider setup reject email-only configuration. The test failed before the fix.

**Fix** Require saved ID or refresh tokens for Costco discovery and provider construction, while retaining errors for broken credential files.

**Reference** [PR #334](https://github.com/eshaffer321/itemize/pull/334).

---

### 2026-12-16: Maven log handler dropped group prefixes and failed to quote values with spaces (issue #280)

**Description** `MavenHandler.appendAttr` only quoted values containing `\n`, `\r`, or `\t`, leaving spaces, quotes, and empty strings unquoted (e.g., `error=database locked` instead of `error="database locked"` as documented in `docs/logging.md`), which made `key=value` log lines ambiguous to split. In addition, `MavenHandler.WithGroup` stored group names on the handler without applying them when formatting attributes, and `MavenHandler` did not expand `slog.KindGroup` values, so grouped and ungrouped attributes with the same key rendered identically.

**Regression tests** `TestMavenHandlerQuotesSpacesAndSpecialChars`, `TestMavenHandlerWithGroupAndInlineGroups`, and `TestMavenHandlerWithAttrsInlineGroupPreservesSystem` (`internal/infrastructure/logging/logger_test.go`). Before the fix, `error="database locked"` rendered unquoted (`error=database locked`), `With("id", "outer").WithGroup("order")...Info("record", "id", "inner")` dropped the `order.` prefix (`id=outer ... id=inner`), and inline `slog.Group` values printed raw Go slice formatting (`meta=[note=two words]`).

**Fix** Updated `MavenHandler.appendAttr` to quote empty strings and values containing spaces, quotes, tabs, carriage returns, or newlines with `strconv.Quote`. Replaced the unused `groups` slice on `MavenHandler` with `groupPrefix` tracking across `WithGroup` and `WithAttrs` (preserving `[SYSTEM]` extraction only for root-level `system` attributes) and added recursive `slog.KindGroup` expansion with dotted key prefixes (`order.id=inner`), skipping empty groups and empty `slog.Attr{}` values. Updated `docs/logging.md` to document dotted group prefixes.

**Reference** [Issue #280](https://github.com/eshaffer321/itemize/issues/280).

---

### 2026-12-16: Costco receipts with unparseable dates fell back to today and could match wrong charges (issue #276)

**Description** `convertReceipt` (`internal/adapters/providers/costco/provider.go`) tried parsing `TransactionDate` (`2006-01-02`) and then `TransactionDateTime` (`2006-01-02T15:04:05`), and when neither parsed it defaulted `receiptDate` to `time.Now()`. Because `matcher.Matcher` matches within ±5 days of `order.GetDate()`, any receipt whose date fields were both missing or malformed (for example, when `GetReceiptDetail` failed and the summary list receipt lacked `TransactionDateTime`) appeared to occur today and could match an unrelated same-amount Costco charge in Monarch. If it did not match, `report.go` and `unmatched.go` aged it from `order.GetDate()`, so it stayed `pending` on every run and never became stale.

**Regression tests** `TestConvertReceipt_UnparseableDateNeverMatchesTodayCharge`, `TestConvertReceipt_DateParsing`, `TestProvider_FetchReceipts_SkipsUnparseableDates`, and `TestProvider_GetOrderDetails_UnparseableDate` (`internal/adapters/providers/costco/provider_test.go`), plus `TestMatcher_ZeroDate_NoMatch` (`internal/domain/matcher/matcher_test.go`) and `TestFindSubsetByTotal_ZeroDate_NoMatch` (`internal/domain/matcher/subset_test.go`). Before the fix, unparseable or empty receipt dates returned `time.Now()`, matched a same-amount Costco transaction dated today, were emitted by `fetchReceipts`, and succeeded in `GetOrderDetails`; `matcher` also matched zero-dated orders against zero-dated transactions.

**Fix** Extracted `parseReceiptDate` in `internal/adapters/providers/costco/provider.go` to keep the `TransactionDateTime` fallback and return `time.Time{}` when neither date parses. `fetchReceipts` now logs a warning naming the receipt (`receipt_id`, `transaction_date`, `transaction_date_time`, `receipt_total`) and skips it when `order.date.IsZero()`, and `GetOrderDetails` logs the same warning and returns `ErrUnparseableReceiptDate` (also guarding against a nil receipt detail). As defense in depth, `matcher.FindMatch`, `matcher.FindUniqueMatch`, and `matcher.findSubset` refuse zero-dated orders and skip zero-dated candidate transactions.

**Reference** [Issue #276](https://github.com/eshaffer321/itemize/issues/276).

---

### 2026-12-16: Costco auth failures triggered duplicate refresh attempts and relied on substring classification (issue #284)

**Description** When Costco authentication failed during `FetchOrders`, `fetchOnlineOrders` returned `costcogo.ErrAuth` and recorded it in `PartialErrors`, then `FetchOrders` still called `fetchReceipts` using the same broken token before returning `errors.Join(onlineErr, receiptsErr)`. That wasted a second token-refresh attempt and printed the identical auth error twice. In addition, `sync.isProviderAuthFailure` relied on substring matching for Costco instead of `costcogo.ErrAuth`, and `telemetry.ClassifyErrorKindForProvider` checked `configMarkers` (such as `"not set"`) before typed provider auth sentinels, so a missing-token `*costcogo.AuthError` whose description contained a config marker was classified as `"config"` (exit `1`) instead of `"provider_auth"` (exit `3`).

**Regression tests** `TestProvider_FetchOrders_FailFast` (`internal/adapters/providers/costco/provider_test.go`), `TestIsProviderAuthFailure_CostcoSentinel` (`internal/application/sync/multi_test.go`), `TestClassifyErrorKindForProvider_TypedProviderAuthPrecedesConfigMarkers` (`internal/infrastructure/telemetry/telemetry_test.go`), and `TestExitCodeForError_CostcoFailFastAndMissingToken` (`internal/cli/json_output_test.go`). Before the fix, `GetReceipts` was still invoked on auth/cancel/deadline errors, a text-opaque `costcogo.ErrAuth` returned `false` from `IsProviderAuthFailure`, and `&costcogo.AuthError{StatusCode: 0, Description: "refresh token not set"}` classified as `"config"` with exit code `1`.

**Fix** Added `costco.IsAuthError` (`errors.Is(err, costcogo.ErrAuth)`) and returned immediately from `Provider.FetchOrders` without calling `fetchReceipts` when `fetchOnlineOrders` fails with `IsAuthError`, `context.Canceled`, or an expired caller context (`ctx.Err() != nil`), while keeping per-request HTTP timeouts on a live caller context on the partial-error path so warehouse receipts can still be fetched. Added `sync.IsTypedProviderAuthFailure` (covering `amazonprovider.IsSignInRequiredError` and `costcoprovider.IsAuthError`), wired it into `sync.isProviderAuthFailure` ahead of substring heuristics, and checked it in `telemetry.ClassifyErrorKindForProvider` before `configMarkers` (scoped to retail providers).

**Reference** [Issue #284](https://github.com/eshaffer321/itemize/issues/284).

---

### 2026-12-16: Ledger API always reported charges as unmatched (issue #250)

**Description** `GET /api/ledgers/{id}` (and the other ledger endpoints backed by `toLedgerResponse`) serialized `is_matched`, `match_confidence`, `monarch_transaction_id`, and `split_count` on every `ChargeResponse`. Only `UpdateChargeMatch` ever wrote those fields, and nothing outside tests called it, so every charge returned `is_matched: false` even after its order had been matched and split. Meanwhile, `order_transactions` (served by `GET /api/orders/{id}`) is already the authoritative record of order-to-Monarch ownership across consolidation, pending-to-posted retargeting, refunds, and `undo`, and `matcher.MatchResult.Confidence` is fixed at `1.0`. The same audit also confirmed five `storage.Repository` methods had zero production callers (`UpdateChargeMatch`, `GetUnmatchedCharges`, `GetAPICallsByRunID`, `GetProviderFetchesByRunID`, and `SaveOrderTransaction`) and `LedgerStateRefunded` was never assigned outside tests.

**Regression tests** `TestLedgersHandler_Get/omits_dead_match_fields_from_serialized_charges` (`internal/api/handlers/ledgers_test.go`) and `TestAPI_Integration_LedgerChargesOmitLegacyMatchFields` (`internal/api/integration_test.go`) populate a ledger charge (including legacy `ledger_charges` match columns in SQLite) and check raw JSON keys from `/api/ledgers/{id}`, `/api/orders/{orderID}/ledger`, and `/api/orders/{orderID}/ledgers`. Before the fix, both failed because `is_matched` (and populated `match_confidence`, `monarch_transaction_id`, and `split_count`) appeared in the response.

**Fix** Took Option 2: removed `MonarchTransactionID`, `IsMatched`, `MatchConfidence`, and `SplitCount` from `dto.ChargeResponse` and `toLedgerResponse`, and removed those fields plus `MatchedAt` from `storage.LedgerCharge` and the SQLite `SaveLedger` / `getChargesForLedger` queries while leaving the existing nullable/`DEFAULT 0` SQLite columns untouched (no destructive migration) and writing literal `0` for `match_confidence` and `split_count` on insert so older binaries scanning them into non-nullable `float64`/`int` fields do not fail on rollback. Removed the five unused `storage.Repository` methods from the interfaces, `Storage`, and `MockRepository` (dropping the now-single-type `sqlExecer` helper, exposing `MockRepository.ProviderFetches` for `orchestrator_test.go`, and migrating test callers to `ReplaceOrderTransactions` or a direct `provider_fetches` query in `storage_test.go`), and removed unused `LedgerStateRefunded`.

**Reference** [Issue #250](https://github.com/eshaffer321/itemize/issues/250).

---

### 2026-12-15: Amazon orders with missing items can merge charges before allocation fails (issue #269)

**Description** The December 11 report showed Amazon grocery orders with multiple posted charges and no line items. A regular sync could update the primary Monarch charge and delete the others before reporting `allocation error: no items to allocate`. Dry runs previewed the same merge. A retry could also delete charges left behind by an earlier partial merge before hitting the allocation error.

**Regression tests** `TestAmazonMissingItems_LeavesPostedChargesUntouched` and `TestAmazonMissingItems_KeepsUnfinishedMerge` use synthetic posted charges and the real sync and consolidation paths with a fake Monarch client. Before the fix, the tests observed the update and deletion, the dry-run merge preview, and the deletion of a recorded leftover on retry.

**Fix** Run the existing pro-rata allocation before merging charges. Itemless orders report the allocation error with their transactions intact. A previous partial merge keeps its recovery record so the sync can finish it once item data is available.

**Reference** [Issue #269](https://github.com/eshaffer321/itemize/issues/269).

---

### 2026-12-15: Matching window and order confidence were unpinned or never computed (slop audit)

**Description:** Three gaps found by a repo audit.

- **Matching window not pinned.** `NewOrchestrator` built its matcher from its own literals (`AmountTolerance: 0.01`, `DateTolerance: 5`). `matcher.DefaultConfig()` held the same numbers but nothing in production called it, and the sync tests built a third copy in `createTestOrchestrator`. Changing the shipped window to 30 days or 50 cents left every test green. In the matcher package, `TestMatcher_DateTolerance` accepted either of its two candidates, and the 5-day boundary was never asserted: changing `>` to `>=` there still passed. `TestMatcher_CustomConfig` is about a tighter window but only varied the amount. The comment in `FindMatch` said the amount "is already exact", which is false with a one-cent tolerance: the amount only gates candidates, and the nearest date wins among those that pass (so a charge one cent off and one day away beats an exact charge two days away; `FindUniqueMatch` ranks the other way, which is left as is). Two candidates at the same date distance are not asserted either way: `FindMatch` keeps the first one listed, while the matcher rule says equal-score ties should return `ErrAmbiguousMatch`. Changing that alters matching for every handler that calls `FindMatch`, so it is an owner decision, left out of this fix.
- **`match_confidence` on orders was a constant.** `MatchResult.Confidence` was always 1.0 and nothing read it. `recordSuccessWithResult` stored a literal 0 for every normal order and 1 for Amazon returns, so `GET /api/orders/{id}` reported 0 for nearly every order, and `itemize status <id>` showed a "Confidence" line only for the Amazon-return rows.
- **Stale agent prompts indexed as docs.** `docs/LOGGER_ROLLOUT.md`, `docs/costco-go-logger-injection.md` and `docs/walmart-client-logger-injection.md` were briefs for adding `slog` injection to `costco-go` and `walmart-client`. Both libraries have shipped it (`costco-go` v0.4.3 and `walmart-client-go/v2` v2.2.1 take `Logger *slog.Logger`), and the docs named a signature and import paths that don't exist.

**Test cases that reproduce the bug**

- `TestNewOrchestrator_MatchesWithinDocumentedWindowOnly` (`internal/application/sync/matching_window_test.go`) builds the real orchestrator and asserts the window: one cent in, two cents out, exactly 5 days in, 5 days plus a minute out, 6 days out. With the production literals changed to `DateTolerance: 30` or `AmountTolerance: 0.50` it fails; before this change nothing did.
- `TestMatcher_DateToleranceBoundary` and `TestMatcher_CustomConfig_DateTolerance` (`internal/domain/matcher/matcher_test.go`), and the tightened `TestMatcher_DateTolerance`, fail when the boundary comparison becomes `>=` in either `FindMatch` or `FindUniqueMatch`, or when the tolerance grows by a day.
- `TestOrdersHandler_Get/does_not_report_a_match_confidence` (`internal/api/handlers/orders_test.go`) failed while the response carried `match_confidence`, `TestOrderDetailView_StatusAndHistory` now asserts the status view prints no confidence, and `TestRecordSuccessWithResult_PersistsZeroMatchConfidence` (`internal/application/sync/amazon_returns_test.go`) verifies that normal orders, single Amazon returns, and grouped Amazon refunds all persist `0` `match_confidence` in SQLite.

**Fix applied:** `NewOrchestrator` and `createTestOrchestrator` use `matcher.DefaultConfig()`, so the tested window is the shipped one. The `FindMatch` comment now describes the ranking. `MatchResult.Confidence`, the `confidence` parameter of `recordSuccessWithResult`, the `match_confidence` field of `dto.OrderResponse`, and the CLI "Confidence" line are removed. The `match_confidence` column, `storage.ProcessingRecord.MatchConfidence` and `itemize status <id> -json` stay until a migration is decided. That command prints the stored value: new records store `0`, but existing Amazon return rows keep the `1` they were saved with; the ledger-charge copy is tracked in #250. The three stale docs and their references in `docs/README.md` and `AGENTS.md` are deleted.

**Commit reference:** PR #321; see `git log --grep "matching window"`.

---

### 2026-12-14: Tests read the developer's keychain and exported credentials (shared isolation helper)

**Description:** Test isolation was split across `clearCLIAuthLLMEnv` (`internal/cli`), `clearLLMEnv` (`internal/adapters/clients`), `isolateConfigHome` (`internal/infrastructure/config`), `setTestHome` (`internal/adapters/connect`), and inline `t.Setenv` blocks. None covered every live-state variable. Twelve tests reached `credentials.DefaultStore` with the OS keychain enabled, so on a developer's Mac they read the real saved Monarch session and LLM keys. Among them were every `newTestRouter` test that dispatches `auth`, `sync`, or `-json`, and three `NewMonarchClient` tests. Two more tests read exported values: `TestResolveCacheReviewThreshold` used `CATEGORIZER_REVIEW_THRESHOLD`, and `TestRun_ZeroAPIKeyLLMDisplayAndFixHints` used `OPENAI_BASE_URL`. Separately, `config.LoadOrEnv` (the router's default `LoadConfig`, and the owners command) reads `./config.yaml`, whose `monarch.cookie` and `storage.database_path` beat every env var. None of the per-package helpers moved the working directory.

**Test cases that reproduce the bug**

- Full suite with canary values exported for every live-state variable: `TestResolveCacheReviewThreshold/openai-decisions_backend_default_threshold_is_resolved_when_explicit_threshold_is_unset` and two `TestRun_ZeroAPIKeyLLMDisplayAndFixHints` `OPENAI_BASE_URL` subtests failed.
- `TestIsolate_IgnoresConfigInStartingDir`: a test that starts in a directory holding a `config.yaml` got its live cookie and database path from `LoadOrEnv` after isolating, even with `MONARCH_DB_PATH` pinned.
- Full suite with a temporary probe in `DefaultStore` that recorded each caller using the real keychain: `TestRouter_ProviderSyncAndValidation`, `TestRouter_MultiSync`, `TestRouter_JSONOutputAndExitCodes`, `TestIssue224AuthLoginParseErrorPreservesJSONMode`, `TestIssue224VerboseFlagSafetyAndAuthLogger`, `TestReviewAuthJSONAfterConsumedTerminator`, `TestReviewAuthJSONFalseWhenModelValueLooksLikeFlag`, `TestConnectAndDisconnectCLI_JSONPurityCancellationZeroTelemetryAndUsage`, `TestResolveCacheReviewThreshold`, and `TestNewMonarchClient_{UsesCookie,UsesInjectedLogger,FallsBackToCookieEnv}`.

**Fix applied:** `testenv.Isolate(t)` (`internal/testutil/testenv`) replaces the per-package helpers. It points `HOME`/`USERPROFILE` and the working directory at empty temp dirs, and `MONARCH_DB_PATH` at a temp file. It sets `ITEMIZE_DISABLE_KEYCHAIN=1` and unsets every credential, path override, and backend or account selector. `newTestRouter` and the tests above call it. `TestIsolate_ClassifiesEveryEnvVarInSource` fails when non-test code names an env var that `Isolate` doesn't classify. The CI test step exports canary values for every isolated variable, and `TestCIExportsCanaryForEveryIsolatedVar` keeps that list in step. After the fix, the canary run passes, the keychain probe records no callers, and nothing is written into the canary paths.

**Commit reference:** see `git log --grep "shared live-state isolation helper"`.

---

### 2026-12-14: `itemize serve` DNS rebinding, CORS edge cases, unauthenticated remote binds, and SSE-hostile timeouts (issue #292)

**Description:** Live QA of `itemize serve` found four transport and security gaps:
1. Nothing validated the `Host` header. A DNS-rebound `Host: evil.example:<port>` read `/api/orders` and passed `POST /api/sync` CSRF checks with a same-origin `Origin`.
2. `Vary: Origin` was never sent. `OPTIONS /does-not-exist` returned `204` with `Access-Control-Allow-*` headers. Allowed origins were hardcoded to `localhost:3000`/`5173`.
3. A non-loopback `-host` only logged a warning and served `/api/*` without authentication.
4. Server-wide `ReadTimeout`/`WriteTimeout` of 15s would kill SSE streams and slow Monarch `/api/transactions` calls.

**Test Case:**
- `internal/api/middleware/security_test.go`: `TestIsLoopbackRequestHost`, `TestLoopbackHost`, `TestDeadlines`, `TestBearerAuth`, `TestNormalizeAllowedOrigins`, `TestCORS_VaryAndRouteAwarePreflight`.
- `internal/api/server_security_test.go`: `TestServer_DNSRebindingGuard`, `TestServer_CORSRouteAwarePreflightAndVary`, `TestServer_BearerAuthRemoteBrowserFlow`, `TestServer_ConfigErrorsClassifyAsConfigTelemetry`.
- `internal/api/server_security_internal_test.go`: `TestConfig_Validate`, `TestServer_Start_FailsClosedBeforeListen` (listen spy count 0), `TestServer_SSEStreamingOverRealTCP` (real `Server.Start()` listener), `TestServer_RouteDeadlinesWiring`, `TestServer_UnauthenticatedSlowBodyClosedOverRealTCP`.
- `internal/cli/serve_security_test.go` and `internal/infrastructure/config/server_config_test.go`: flag > env > `config.yaml` > default precedence, including the explicit-empty origin lists.

**Root Cause:** The router had no `Host` middleware. CORS short-circuited every `OPTIONS` and skipped `Vary`. `api.Config` had no token or fail-closed bind check. `http.Server` used fixed read and write timeouts instead of per-route deadlines.

**Fix Applied:**
- Added `middleware.LoopbackHost` and `IsLoopbackRequestHost` (strict RFC 3986 parsing that reuses `httpsec.IsLoopbackHost`), active on loopback binds only.
- CORS now sends `Vary: Origin` and checks routes on `OPTIONS` (`chi.Mux.Match` with a fresh route context). Configurable origins go through `NormalizeAllowedOrigins`.
- Added `middleware.BearerAuth`, which compares SHA-256 digests in constant time and is fed by `ITEMIZE_API_TOKEN` / `server.api_token`.
- Added the `ErrInsecureNonLoopbackBind` and `ErrInvalidConfig` checks, which run before listen (including failing closed on malformed `config.yaml` via `config.LoadError` so a YAML syntax error cannot silently disable `server.api_token`).
- `http.Server` now uses `ReadHeaderTimeout: 10s` with no read or write timeout. `middleware.Deadlines` adds a global body-only read deadline (cleared at EOF so it cannot cancel `r.Context()` through net/http's background read) and a global 30s default write deadline (covering early 401/403/404 responses and standard routes), with `/api/transactions` extending write to 60s and streaming routes lifting the write deadline via `ResponseController.SetWriteDeadline(time.Time{})`. Regression tests: `TestDeadlines_RealTCPDoesNotCancelSlowHandlers`, `TestDeadlines_BoundsUnreadBodyDiscard`, `TestServer_RouteDeadlinesWiring`, and `TestServer_UnauthenticatedSlowBodyClosedOverRealTCP`.
- Router tests now build loopback requests instead of using `httptest`'s default `example.com` host.

**Reference:** #292.

---

### 2026-12-14: CLI fixtures inherit shell credentials (issue #253)

Doctor's invalid OpenAI URL check could select OpenRouter when `OPENROUTER_API_KEY` was exported. An inherited `CATEGORIZER_PROVIDER` could change telemetry's backend or prevent the Target dry run from reaching the missing `session-wife.json` check. An exported `MONARCH_COOKIE` also changed offline Doctor's credential source without affecting its summary counts. Five Home Depot fixtures loaded unrelated credentials through `config.LoadFromEnv()`.

**Test cases that reproduce the bug**

- `TestRunDoctorCommand_ZeroAPIKeyLLMBackends/invalid_OPENAI_BASE_URL_and_unknown_provider_surface_FixHint_through_doctor` with `OPENROUTER_API_KEY=fake`.
- `TestRouter_UpgradedTelemetry/sync_and_single-provider_populate_SyncMeta_feature_and_backend_flags` and `TestBuildSyncTelemetryMeta/env_fallbacks,_disabled_cache,_and_amazon/target_owner_resolution` with `CATEGORIZER_PROVIDER=invalid-fixture`.
- `TestServeAndTargetProviderAccountWiring/defaultRunProviderSync_resolves_blank_Target_account_before_provider_creation` with `CATEGORIZER_PROVIDER=invalid-fixture`.
- `TestRunDoctorCommand_OfflineAndJSONAndNeverRotatesExpiredTargetToken` with `MONARCH_COOKIE='session_id=synthetic; csrftoken=fake'`.

The affected Doctor, telemetry, and serve tests now use the shared LLM environment and credential-store isolation helper before setting fixture values. Offline Doctor clears the inherited cookie and checks that the decoded Monarch result reports `source: config`. Home Depot tests construct configuration in memory.

The original assertions and the new Monarch source assertion passed in three clean runs and failed in three runs with their corresponding synthetic overrides before the fix. Both environments passed afterward. The intentional cookie-shadow warning, Home Depot fixtures, and full CLI suite with fake Gemini, OpenAI, and Anthropic keys also passed.

**Commit reference** [e169b39](https://github.com/eshaffer321/itemize/commit/e169b3920c29d9474592bca258463efa03ef50d9) (issue #253).

---

### 2026-12-14: `itemize serve` shutdown abandons active sync jobs, default account mismatch, nil-logger panics, and unsorted job lists (issue #291)

**Description:** Live QA of `itemize serve` surfaced five defects:
1. On `SIGINT`/`SIGTERM`, `RunServe` stopped background cleanup and HTTP intake, then closed SQLite (`defer store.Close()`) and exited without cancelling or waiting for active `SyncService` worker goroutines—risking mid-write termination, missed `sync_runs` completion writes, and unreleased `procguard` locks. `RunServe` also never called `signal.Stop`, leaked the background cleanup goroutine on early bind failure, and `api.Server.Shutdown` could race ahead of `api.Server.Start` assigning `s.httpServer`.
2. When `POST /api/sync` omitted `account` for `amazon` or `target`, `newServeProviderFactory` fell back to config/`"default"` while `SyncService`, `StartSyncResponse`, `SyncJobResponse`, `procguard` lock metadata, `cfg.ResolveOwner`, and `opts.Account` retained `""`.
3. `CleanupOldJobs`, `MarkStaleJobsAsFailed`, and `StartBackgroundCleanup` dereferenced `s.logger` without a nil guard, and `StopBackgroundCleanup` panicked on double-stop.
4. `ListActiveSyncJobs` and `ListAllSyncJobs` iterated an unsorted map, producing non-deterministic ordering.
5. `RunServe` had 0.0% test coverage.

**Test Case:**
- `internal/application/service/sync_service_test.go`: `TestSyncService_NilLoggerAndIdempotentCleanup`, `TestSyncService_DeterministicJobOrdering`, `TestSyncService_DefaultAccountResolution`, and `TestSyncService_Shutdown` (active worker drain + `procguard` release, `context.DeadlineExceeded` timeout on hung worker, pending job cancellation before factory entry, and concurrent `StartSync`/`Shutdown` under `-race`).
- `internal/application/targets/targets_test.go`: `TestResolveDefaultAccount`.
- `internal/api/handlers/sync_test.go`: `TestSyncHandler_DefaultAccountResolution` and `TestSyncHandler_StartSync_ServiceShuttingDownReturns503`.
- `internal/api/server_bind_test.go`: `TestServer_ShutdownBeforeStart` and `TestServer_ShutdownDuringListen`.
- `internal/cli/serve_test.go`: `TestRunServe_StorageOpenError`, `TestRunServe_GracefulShutdownDrainsActiveSyncAndClosesStore` (verifying `sync_runs` `completed_at` and `status='completed_with_errors'` are written to SQLite and `procguard` is released before `runServe` returns), `TestRunServe_BindErrorStopsBackgroundCleanup`, and `TestRunServe_ShutdownTimeoutReturnsDeadlineExceeded`.

**Root Cause:** `SyncService` lacked a shutdown barrier/WaitGroup and `Shutdown` method; `api.Server` lacked a `closed` guard before/after `listenFn`; `StartSync` did not resolve default accounts before creating the job and acquiring locks; `SyncService` did not normalize `nil` loggers or guard `cleanupStop` with a mutex; and job list methods returned map iteration order.

**Fix Applied:** Added `SyncService.Shutdown(ctx)` and `ErrServiceShuttingDown` (mapped to HTTP `503 service_unavailable`) with `s.shuttingDown` / `s.workersWG.Add(1)` under `jobsMutex`, `cancelJobLocked`, and `api.Server` `closed` guard; refactored `RunServe`/`runServe` to drain `server.Shutdown` and `syncService.Shutdown` concurrently before `defer store.Close()` and stop cleanup on bind errors; extracted `config.ResolveDefaultAccount` and `config.ConfiguredAccountName` in `internal/infrastructure/config/config.go` and reused them across `config.ResolveOwner`, CLI, `targets`, and `SyncService.StartSync`; normalized `nil` loggers via `slog.DiscardHandler` and guarded `StartBackgroundCleanup`/`StopBackgroundCleanup` with `cleanupMu`; and sorted job snapshots with `sortSyncJobs` (`StartedAt` desc, `ID` asc).

**Reference:** #291.

---

### 2026-12-14: `/api/stats` and `Storage.GetStats` mixed time windows, dropped statuses, and non-deterministic provider order (issue #289)

**Description:** `GET /api/stats` and `Storage.GetStats` produced mathematically inconsistent, timezone-fragile, non-deterministic statistics with 0% test coverage: top-level totals filtered by raw `processed_at > datetime('now', '-30 days')` while `provider_stats` had no date filter; raw string comparison broke across mixed UTC/local/DST offsets and legacy Go named-zone timestamps; `pending`, `provisional`, `reverted`, and `unknown` statuses were dropped from counts while `dry_run = 1`, `failed`, `pending`, and `reverted` rows polluted `total_amount`, `average_order_amount`, and `total_splits`; `provider_stats` iterated an unsorted Go `map` with case-sensitive provider keys and swallowed SQL errors; `MockRepository.GetStats` was all-time; and the two CLI callers printed `"All-Time Stats:"` using the silently 30-day SQLite result.

**Test Case:** `internal/infrastructure/storage/stats_test.go` (`TestGetStats_Parity` across `*Storage` and `*MockRepository`, `TestGetStats_MockErrorInjection`, `TestStorage_GetStats_ClosedDBReturnsError`, `TestStorage_GetStats_MixedTimestampsAndDST`, `TestStorage_GetStats_LegacyNullColumns`, `TestStorage_GetStats_RevertedOrderExcludesDollarsAndSplits`), `internal/cli/output_test.go` (`TestFprintAllTimeStats`), `internal/api/handlers/stats_test.go` (`TestStatsHandler_Get` — 100% statement coverage on `stats.go`), and `internal/api/integration_test.go` (`TestAPI_Integration_Stats`).

**Root Cause:** `Storage.GetStats` ran two unsynchronized SQL queries with a raw string date filter only on the first query, omitted non-trivial status buckets and `dry_run`/status exclusions, ignored `provQuery` errors, and duplicated aggregation logic differently from `MockRepository.GetStats`. `StatsHandler.Get` iterated the `ProviderStats` map without sorting and exposed no `days_back` window parameter, while CLI callers lacked an all-time parameter.

**Fix Applied:** Parameterized `OrderRepository.GetStats(daysBack int)` in place (`0` = all-time, `> 0` = last N days) and expanded `storage.Stats`/`ProviderStats` and `dto.StatsResponse`/`ProviderStatsResponse` with `window_days`, `pending_count`, `provisional_count`, `reverted_count`, and `other_count`. `Storage.GetStats` now scans 6 `COALESCE`-safe columns in one query using `ListRecentRecords`'s timezone/legacy-safe `julianday` filter and shares a single `statsAccumulator` helper (`internal/infrastructure/storage/stats.go`) with `MockRepository.GetStats`, isolating `dry_run` rows to `dry_run_count`, restricting dollar/split totals to non-dry-run `success`/`provisional` rows, normalizing provider keys to lowercase (`"unknown"` when empty), and propagating all SQL errors. `StatsHandler.Get` defaults `days_back` to `30`, validates `days_back` strictly (`400` on invalid/`<0`), and sorts `provider_stats` ascending by provider; CLI callers share `fprintAllTimeStats` calling `store.GetStats(0)`.

**Verification:** `go test ./internal/infrastructure/storage/... -run 'Test.*Stats' -v -race`, `go test ./internal/api/handlers/... -run TestStatsHandler -v -race -cover`, `go test ./internal/api/... -run TestAPI_Integration_Stats -v -race`, `go test ./internal/cli/... -run 'TestFprint.*Stats' -v -race`, `go test ./... -race`, and `go vet ./...`.

**Reference:** #289.

---

### 2026-12-14: API request validation, JSON 404/405/panic responses, and handler coverage (issue #290)

**Description:** Live fuzzing of `itemize serve` exposed five API robustness and coverage gaps: negative `offset` was echoed as `200 OK` (and panicked `MockRepository.ListOrders`/`ListLedgers` on negative slice indexing); `ParseBoolParam` treated any non-empty value other than `"true"`/`"1"` as `false` (flipping `order_desc=garbage` or `order_desc=TRUE` from `DESC` to `ASC`); `POST /api/sync` lacked a body-size cap, `DisallowUnknownFields()`, trailing-token EOF checks, bounds on `lookback_days`/`max_orders`, and case-insensitive provider normalization; unknown routes and wrong HTTP methods returned non-JSON 404/405 responses and handler panics were unrecovered; and `internal/api/handlers` coverage was 67.6% (below the 80% target).

**Test Case:** `internal/api/handlers/base_test.go` (`TestParseBoolParam`), `internal/api/handlers/orders_test.go` (`TestOrdersHandler_List_QueryParamHardening`), `internal/infrastructure/storage/mock_list_orders_test.go` (`TestMockRepository_NegativeOffsetAndLedgerLimitClamping`), `internal/infrastructure/storage/storage_test.go` (`TestStorage_ListOrders/clamps_negative_offset`), `internal/infrastructure/storage/ledger_test.go` (`TestStorage_ListLedgers`), `internal/api/handlers/sync_test.go` (`TestSyncHandler_RequestValidationHardening`, `TestSyncHandler_ListActiveAndAllSyncs`), `internal/application/service/sync_service_test.go` (`TestSyncService_StartSync_ValidationAndNormalization`), `internal/api/handlers/ledgers_test.go`, `internal/api/middleware/middleware_test.go` (`TestRecoverer`), `internal/api/server_test.go` (`TestServer_JSONNotFoundAndMethodNotAllowed`), and `internal/api/integration_test.go` (`TestAPI_Integration_ValidationAndJSONErrors`).

**Root Cause:** `ParseBoolParam` used a naive `val == "true" || val == "1"` check; `OrdersHandler.List`, `LedgersHandler.List`, `Storage`, and `MockRepository` did not clamp negative `offset` (and `MockRepository.ListLedgers` lacked `limit < 0`/`> 500` clamping); `SyncHandler.StartSync` decoded `r.Body` without `MaxBytesReader`, `DisallowUnknownFields`, or trailing-token checks and overwrote negative `LookbackDays` before service validation; and `chi` had no JSON `NotFound`, `MethodNotAllowed`, or panic-recovery middleware.

**Fix Applied:** Refactored `ParseBoolParam` to trim whitespace and use `strconv.ParseBool`, preserving `defaultVal` on invalid input; clamped `offset < 0` to `0` across handlers and storage (and `limit` in `MockRepository.ListLedgers`); added `http.MaxBytesReader` (64 KiB, `413 payload_too_large`), `DisallowUnknownFields()`, and trailing `io.EOF` checks in `SyncHandler.StartSync`, and centralized provider lowercasing plus `LookbackDays` (`1..365`, `0 -> 14`) and `MaxOrders` (`0..1000`) bounds in `SyncService.StartSync`; added `middleware.Recoverer(logger)` (with `Unwrap()` on `responseWriter` and `http.ErrAbortHandler` re-panic) and JSON `NotFound`/`MethodNotAllowed` handlers on the `chi` router; and added `ledgers_test.go` and `ListActiveSyncs`/`ListAllSyncs` tests, raising `internal/api/handlers` coverage above 80%.

**Reference:** #290 (PR #304).

---

### 2026-12-13: Shifted API timestamps, `/api/items/search` 500/wildcards/whitespace, and case-sensitive ledger provider filter (issue #288)

**Description:** Three data and query defects discovered during live QA of `itemize serve` read endpoints:
1. Order, ledger, and transaction responses (`processed_at`, `fetched_at`, `created_at`, `updated_at`) formatted non-UTC `time.Time` values with a hardcoded literal `Z` (`"2006-01-02T15:04:05Z"`) without `.UTC()`, shifting the represented instant by the timezone offset.
2. `GET /api/items/search` returned HTTP 500 (`SQL logic error: malformed JSON`) when any `processing_records.items_json` row contained empty strings, corrupt JSON, valid non-array JSON (e.g., `{}` or scalar), or non-object array elements, failed `rows.Scan` on missing `$.total_price`, leaked SQLite `LIKE` wildcards (`%`, `_`, `\`), and accepted whitespace-only `?q=` values with HTTP 200.
3. `GET /api/ledgers?provider=...` (`Storage.ListLedgers` and `MockRepository.ListLedgers`) filtered `provider` case-sensitively, unlike `ListOrders`.

**Test Case:**
- `internal/api/handlers/orders_test.go` (`TestOrdersHandler_UTCTimestampSerialization`), `internal/api/handlers/transactions_test.go` (`TestTransactionsHandler_UTCTimestampSerialization`), and `internal/api/integration_test.go` (`TestAPI_Integration_UTCTimestamps`).
- `internal/infrastructure/storage/storage_test.go` (`TestStorage_SearchItems_AdversarialJSONAndWildcards`, `TestMockRepository_SearchItems_WhitespaceQuery`), `internal/api/handlers/items_test.go` (`TestItemsHandler_Search`), and `internal/api/integration_test.go` (`TestAPI_Integration_SearchItems_AdversarialAndWildcards`).
- `internal/infrastructure/storage/ledger_test.go` (`TestStorage_ListLedgers_CaseInsensitiveProvider`, `TestMockRepository_ListLedgers_CaseInsensitiveProvider`) and `internal/api/integration_test.go` (`TestAPI_Integration_ListLedgers_CaseInsensitiveProvider`).

**Root Cause:**
1. Handler DTO mappers (`toOrderResponse`, `toLedgerResponse`, `toTransactionResponse`) formatted timestamps with `"2006-01-02T15:04:05Z"` instead of `.UTC().Format(time.RFC3339)` while SQLite `_time_format=sqlite` and `monarch.Date` preserve non-UTC offsets.
2. `Storage.SearchItems` passed `p.items_json` directly to `json_each` without `json_valid`/`json_type = 'array'` or `item.type = 'object'`/`COALESCE(total_price, 0)`, omitted `escapeLikePattern` + `ESCAPE '\'`, and `ItemsHandler.Search` did not trim whitespace before checking `query == ""`.
3. `ListLedgers` used `provider = ?` in SQLite and `l.Provider != filters.Provider` in `MockRepository`.

**Fix Applied:**
1. Updated `toOrderResponse`, `toLedgerResponse`, and `toTransactionResponse` to serialize `ProcessedAt`, `FetchedAt`, `CreatedAt`, and `UpdatedAt` via `.UTC().Format(time.RFC3339)` while leaving date-only calendar fields untouched.
2. Guarded `json_each` in `Storage.SearchItems` with nested `CASE WHEN json_valid(p.items_json)` + `json_type(p.items_json) = 'array'`, `item.type = 'object'`, `COALESCE(json_extract(item.value, '$.total_price'), 0)`, escaped `LIKE` patterns with `escapeLikePattern` + `ESCAPE '\'`, returned early on whitespace-only queries in both `Storage.SearchItems` and `MockRepository.SearchItems`, and trimmed `q` in `ItemsHandler.Search` (returning HTTP 400 when empty).
3. Updated `Storage.ListLedgers` to `AND LOWER(provider) = LOWER(?)` and `MockRepository.ListLedgers` to `!strings.EqualFold(l.Provider, filters.Provider)`.

**Verification:** `go test ./... -race`, `go vet ./...`, and `go test ./internal/api/... ./internal/infrastructure/storage/... -cover -race`.

**Reference:** #288.

---

### 2026-12-13: Provider `-h` environment help drifted from `itemize -h` (issue #254)

**Description:** The environment-variable help existed twice: as a raw string in `PrintUsage` (`internal/cli/usage.go`) and as `Fprintln` calls in `ParseSyncFlags` (`internal/cli/flags.go`, shown by `itemize walmart|costco|target|homedepot -h`). The copies drifted. Provider help omitted `ITEMIZE_DISABLE_KEYCHAIN`, `ITEMIZE_CREDENTIALS_FILE`, `ITEMIZE_AUTH_DIR` and all Target variables (even `itemize target -h`), the two copies gave different Amazon setup hints, and neither listed `OPENAI_MODEL`, `ANTHROPIC_MODEL` or `HOMEDEPOT_COOKIE_FILE`. The `CATEGORIZER_PROVIDER` choices were typed by hand in both, which is how `ollama` and `lmstudio` were missing when the issue was filed.

**Test Case:** `internal/cli/usage_test.go` (`TestEnvHelp_SharedBetweenTopLevelAndProviderHelp`: the provider help's environment section must appear verbatim in top-level help; both help paths name every `clients.BackendNames()` value and the previously missing variables; neither shows the old `itemize amazon setup` hint).

**Root Cause:** Two hand-maintained copies of the same help text, and a backend list not tied to `backendSpecs`.

**Fix Applied:** One `envHelp` template and `writeEnvHelp` in `internal/cli/usage.go`, called by both `PrintUsage` and the `ParseSyncFlags` usage func. The `CATEGORIZER_PROVIDER` choices come from the new `clients.BackendNames()`, which reuses the `backendSpecNames(backendSpecs)` helper behind the "unknown categorizer provider" error. The shared text is the union of both copies, with the `itemize connect amazon` hint and the three missing variables added.

**Reference:** #254.

---

### 2026-12-13: Costco receipts-only (or online-only) lookup failure still exits 0 (issue #283)

**Description:** Follow-up to #275. When only one Costco lookup failed, `Provider.FetchOrders` logged an `Error` line and returned the other source's orders with a nil error, so the run exited 0. A receipts-only failure with no online orders (receipts carry almost all Costco purchases) looked exactly like the #275 bug: exit 0, nothing synced, and the cause only in a log line.

**Test Case:** `internal/adapters/providers/costco/provider_test.go` (`TestProvider_FetchOrders_LookupFailures`: one source fails → the other's orders plus one `PartialErrors` entry wrapping the cause, auth cause stays `errors.Is(costcogo.ErrAuth)`, `-max` truncation keeps the partial error, both fail → fatal error with no partials, no provider `Error` log), `internal/application/sync/partial_fetch_test.go` (`TestOrchestrator_Run_PartialFetchErrors`: partial error → `ErrorCount == 1`, fetched orders still processed, zero orders plus a partial error is not a clean run), and `internal/cli/json_output_test.go` (`TestPartialFetchFailure_CostcoExitCodeAndJSON`: exit 1, or 3 for an auth cause; JSON `ok=false` with the error listed; multi-target exit code; summary shows `Errors=1`).

**Root Cause:** `FetchOrders` could only return orders or an error, so a degraded fetch had no channel to the run result and the single-source failure was reported only by a provider log line.

**Fix Applied:** `providers.OrderProvider.FetchOrders` now returns a `providers.FetchResult{Orders, PartialErrors}` (changed in place; no optional interface). Costco reports a failed lookup in `PartialErrors` when the other succeeded and no longer logs it. The orchestrator records each partial error in `Result.Errors`/`NonOrderErrors`, bumps `ErrorCount`, and logs it once at `Error`, then processes the fetched orders as before; the existing exit-code, summary, and JSON paths turn that into exit 1 (exit 3 for an auth cause). Other providers return no partial errors.

**Reference:** #283, follow-up to #275.

---

### 2026-12-13: Costco sync exits 0 with zero orders when both lookups fail (issue #275)

**Description:** `Provider.FetchOrders` ran the online-order and warehouse-receipt lookups, logged each failure, and returned an empty slice with a nil error when both failed. The orchestrator treats only a non-nil error as a failed fetch, so `itemize costco` / `itemize sync` recorded zero orders and exited 0, even when the cause was an expired Costco login (which should exit `ExitCodeAuth` = 3).

**Test Case:** `internal/adapters/providers/costco/provider_test.go` (`TestProvider_FetchOrders_LookupFailures`: both fail → error, one fails → the other's orders with nil error, both empty → empty and nil, joined error still matches `costcogo.ErrAuth`) and `internal/cli/json_output_test.go` (`TestExitCodeForError_CostcoBothLookupsFail`: auth failures from both lookups → exit 3, non-auth → exit 1).

**Root Cause:** The two lookup errors were swallowed independently, so "both failed" was indistinguishable from "no orders in range".

**Fix Applied:** When both lookups fail, `FetchOrders` returns `errors.Join(onlineErr, receiptsErr)`, which keeps both causes visible to `errors.Is` and to the existing provider-auth classification. Behavior is unchanged when only one lookup fails.

**Reference:** #275.

---

### 2026-12-11: Top-level help reported as an unknown provider (issue #255)

**Description:** `itemize help`, `itemize -h`, `itemize -help`, and `itemize --help` printed an error and exited 1. Bare `itemize` (no arguments) and unknown commands also exited 1 instead of the documented usage error code 2.

**Test Case:** `internal/cli/router_test.go` (`TestRouter_TopLevelDispatch`, `TestRouter_TopLevelHelpWriteFailure`, `TestRouter_OtherUsageWriteFailures`, `TestRouter_UnknownCommandUsageWriteFailure`, `TestRouter_NilContextAndStreams`) and `internal/cli/issue224_test.go` (`TestIssue224CLIContracts`).

**Root Cause:** The top-level switch lacked a help case, so the help forms fell through to the unknown-provider branch, which—along with the empty-arguments branch—returned the general error code instead of `ExitCodeUsage`.

**Fix Applied:** Dispatch `help`, `-h`, `-help`, and `--help` (and `cache -help`) to `PrintUsage` and exit 0 without loading config or initializing telemetry. Return `ExitCodeUsage` (2) for both empty arguments and unknown commands. Propagate usage write failures for help, empty-argument, and unknown-command paths with `ExitCodeError` (1), including failure after writing the unknown-command header. Assert the complete help text and its documented command entries independently, and cover all top-level and cache help aliases with a failing output writer.

**Reference:** #255.

---

### 2026-12-10: Amazon transaction-fetch failures and mid-run sign-in/throttling reported as "not yet charged" (issue #246)

**Description:**
When Amazon failed to return an order's transactions page—either because `FetchTransactions` returned an error that `itemize` dropped, or because Amazon served a sign-in/MFA or robot-check/throttled page mid-run—`Order.GetFinalCharges()` saw zero transactions and returned `ErrPaymentPending`. `AmazonHandler.ProcessOrder` turned that into `SkipReasonNotCharged`, and the orchestrator recorded the order in `unmatched_orders` and `processing_records` (`status="pending"`), producing false "not yet charged" / stale unmatched warnings instead of reporting a transaction-fetch failure or aborting on session/throttling errors. Additionally, `amazon-go v0.6.0` wraps transaction errors with `"failed to fetch transactions: %w"`, colliding with the Monarch exclusion substring in `isProviderAuthFailure`.

**Test Case:**
- `internal/adapters/providers/amazon/order_test.go` (`TestOrder_GetFinalChargesAndNonBankAmount_TransactionsUnavailable`)
- `internal/adapters/providers/amazon/provider_test.go` (`TestProvider_FetchOrdersKeepsOrderWhenTransactionsFail`, `TestProvider_FetchOrdersGenuineEmptyTransactionsStillReturnsPending`, `TestProvider_GetOrderDetailsPreservesNonFatalTransactionsError`, `TestProvider_HealthCheckPreservesSignInAndBlockedSentinels`, `TestProvider_FetchOrdersFailsFastOnFatalTransactionErrors`, `TestProvider_GetOrderDetailsFailsFastOnSignInAndBlocked`)
- `internal/adapters/providers/amazon/returns_test.go` (`TestAttachRefundTenders_AbortsOnFatalAndContinuesOnTransient`)
- `internal/application/sync/handlers/amazon_test.go` (`TestAmazonHandler_ProcessOrder_TransactionsUnavailable`), `internal/application/sync/handlers/partial_merge_test.go` (`TestAmazonHandler_RecordedMergeIsFinishedWithoutProviderCharges`), and `internal/application/sync/claims_test.go` (`TestClaims_RivalIsComparedByCardCharge`)
- `internal/application/sync/amazon_transactions_test.go` (`TestOrchestrator_Run_AmazonTransactionsErrorVsEmptyPending`, `TestOrchestrator_Run_AbortsOnFatalAmazonReturnErrorAndDegradesNonFatal`)
- `internal/application/sync/multi_test.go` (`TestIsProviderAuthAndBlockedFailure_AmazonSentinelsOverrideSubstrings`)
- `internal/infrastructure/telemetry/telemetry_test.go` (`TestCaptureError_OnlySendsUnexpectedToSentryAndCountsAllInPostHog`, `TestClassifyErrorKind`)
- `internal/cli/output_test.go`, `internal/cli/json_output_test.go`, `internal/cli/doctor_test.go` (`TestCheckAmazonDoctor_BlockedVsSignInFixHint`)

**Root Cause:**
1. `Provider.FetchOrders` logged and dropped `client.FetchTransactions` errors, and `Provider.GetOrderDetails` relied on upstream `FetchOrderWithTransactions` which swallowed non-auth/non-block transaction errors as empty transactions.
2. `Provider` error wrapping used `fmt.Errorf("%s", ...)` without preserving `Unwrap()` for `amazongo.ErrSignInRequired` / `amazongo.ErrBlocked`, and neither `FetchOrders`, `GetOrderDetails`, `HealthCheck`, nor `attachRefundTenders` distinguished fatal session/throttling/cancellation errors from per-order failures.
3. `isProviderAuthFailure` relied on string heuristics where `"failed to fetch transactions"` suppressed `ErrSignInRequired`, and no `provider_blocked` classification existed to avoid misleading re-auth prompts or Sentry noise on Amazon throttling.

**Fix Applied:**
- Added `ParsedOrder.TransactionsErr error` (`json:"-"`) and `ErrTransactionsUnavailable` (checked first in `Order.GetFinalCharges()` and `Order.GetNonBankAmount()`), `SkipReasonTransactionsUnavailable = "transactions unavailable"`, and shared `buildOrderWithTransactions` across `FetchOrders` and `GetOrderDetails` (replacing `FetchOrderWithTransactions` with `FetchOrder` on `amazonClient`).
- Handled `ErrTransactionsUnavailable` in `AmazonHandler.ProcessOrder` inside `if err != nil && resumed == nil` (preserving `#217` unfinished-merge completion and `TransactionClaims` rival protection), routing through the existing `OutcomeError` + `recordError` + `ErrorCount++` path without writing `unmatched_orders` or `pending` records.
- Added `%w`/`Unwrap()`-preserving error wrapping (`authCheckError`, `blockedError`, `fatalFetchError`, `wrapClientError`, `healthCheckError`) plus exported `IsSignInRequiredError` and `IsBlockedError` across `HealthCheck`, `FetchOrders`, `GetOrderDetails`, and `attachRefundTenders`, aborting loops immediately without saving cookies on sign-in, blocked, or context-canceled errors and aborting `Orchestrator.Run` on fatal Amazon return-fetch errors.
- Added `sync.IsProviderBlockedFailure`, checked Amazon sentinels before string heuristics in `isProviderAuthFailure`, classified `provider_blocked` as a non-Sentry expected kind in `telemetry.ClassifyErrorKindForProvider` and `docs/configuration.md`, returned early without re-auth `Fix:`/`Tip:` in `FprintSyncError`, and emitted a wait/retry fix in `checkAmazonDoctor` when blocked.

**Verification:**
- `go test -race ./...`, `go vet ./...`, `make lint`, `make check-fmt`, and patch coverage check pass.

---

### 2026-12-10: `go install` release binaries reported `dev` version and disabled telemetry

**Description:**
Binaries installed via `go install github.com/eshaffer321/itemize/cmd/itemize@latest` (or `@vX.Y.Z`) did not receive GoReleaser `-ldflags` (`-X .../internal/version.Version=...`), leaving `version.Version` at `"dev"`, `itemize version` reporting `dev-build`, and `telemetry.IsEnabled()` treating tagged `go install` releases as local dev builds with telemetry disabled.

**Test Case:**
- `internal/version/version_test.go` (`TestResolveBuildInfo` covering `-ldflags` precedence, tagged `go install` releases/prereleases with module `Sum`, `@main` pseudo-versions, local git tag/dirty/post-tag VCS checkouts, replaced modules, and nil `BuildInfo`; plus `TestString`)

**Root Cause:**
`internal/version/version.go` relied solely on `-ldflags` injection and never inspected `runtime/debug.ReadBuildInfo()` for module version metadata stamped on `go install` module-cache builds.

**Fix Applied:**
- Added `Init()` (called from `cmd/itemize/main.go` before `cli.Run`) and `resolveBuildInfo` / `isTaggedModuleVersion` in `internal/version/version.go` using `runtime/debug.ReadBuildInfo()`:
  - When `Version` is still `"dev"`, `bi.Main.Replace == nil`, no `vcs` / `vcs.revision` build settings are present, `bi.Main.Sum != ""` (distinguishing module-cache `go install` builds from local `go build`/`make build` checkouts even when checked out on a git tag), and `bi.Main.Version` is a clean tagged semver (excluding Go pseudo-versions and `+dirty`), `Version` resolves to the tag without the leading `v` (matching GoReleaser).
  - Populates `Commit` (with `-dirty` when `vcs.modified == "true"`) and `Date` from `vcs.revision` / `vcs.time` when still `"unknown"`.
  - Updated `version.String()` to omit `(commit unknown, built unknown)` on `go install` release builds while preserving `dev-build` formatting for local builds.

**Verification:**
- `go test ./internal/version/... ./internal/infrastructure/telemetry/... -v -race`, full `go test ./... -race`, `make check-fmt`, `make vet`, and local `go build` version check pass.

**Commit:** PR #243

---

### 2026-12-10: Missing cross-process lock between CLI/cron/undo and `itemize serve` (issue #223)

**Description:**
Deduplication and locking did not exclude overlapping processes mutating the same SQLite database and Monarch account:
1. `SyncService` (`internal/application/service/sync_service.go`) held only an in-process per-provider `sync.Mutex`.
2. CLI single-provider sync (`itemize <provider>`), multi-provider sync (`itemize sync`), and `itemize undo` executed directly against SQLite and Monarch without acquiring any cross-process lock.
3. Because `TransactionClaims` snapshots SQLite at sync start and Monarch fetch → match → split → record spans remote API calls, an overlapping cron/CLI sync, `itemize undo`, or `itemize serve` job could observe the same unprocessed order and mutate the same Monarch transaction concurrently.

**Test Case:**
- `internal/application/service/sync_service_test.go` (`TestSyncService_CrossInstanceLiveLockExclusion`, `TestSyncService_LiveLockMetadataWithAccountAndIOErrorReleasesProviderMutex`)
- `internal/infrastructure/procguard/lock_test.go` (`TestLockPathForDatabase`, `TestLockedError_Formatting`, `TestTryAcquire_ContentionMetadataAndRelease`, `TestTryAcquire_InvalidLockDirectoryReturnsError`, `TestTryAcquire_CorruptOrEmptyHolderMetadataFallsBackCleanly`, `TestLockFile_BlockingSerializesHolders`, `TestTryAcquire_MultiProcessContentionAndRelease`)
- `internal/api/handlers/sync_test.go` (`TestSyncHandler_CrossProcessLockConflictReturns409AndAllowsDryRun`)
- `internal/cli/lock_contention_test.go` (`TestCLI_CrossProcessLockContention`)
- `internal/infrastructure/telemetry/telemetry_test.go` (`TestClassifyErrorKind`)

**Root Cause:**
Cross-process file locking existed only inside `internal/infrastructure/credentials` for credential files and was never shared or wired into live sync or undo entry points.

**Fix Applied:**
- Added `internal/infrastructure/procguard` (`flock_unix.go`, `flock_windows.go`, `lock.go`) providing shared cross-platform OS file locking (`LockFile`, `TryLockFile`, `UnlockFile` with Unix `EINTR` retry and Windows byte-0 `LockFileEx` compatibility, storing holder metadata from byte offset 1) and non-blocking database-keyed `TryAcquire(dbPath, operation)` returning `*LockedError` (wrapping `ErrLocked`) with holder PID and operation while refusing symlinked/non-regular `.lock` files. Lock path normalization resolves symlinks component-by-component before collapsing `..` (including dangling symlinks and symlinked parent directories), handles case-sensitive `:memory:` and `file:` URI queries/fragments/Windows drive prefixes, and returns a no-op guard for empty or in-memory SQLite paths.
- Refactored `internal/infrastructure/credentials/flock.go` to reuse `procguard.LockFile`/`UnlockFile`, removing duplicate OS syscall files.
- Wired `procguard.TryAcquire` into live (non-dry-run) `SyncService.StartSync`/`runSyncJob` (releasing the cross-process lock before the in-process provider mutex when the worker exits and mapping contention to `ErrSyncAlreadyRunning` → HTTP `409 Conflict`), `defaultRunProviderSync`, `defaultRunMultiSync`, and `RunUndoWithConfig`, leaving dry-run and read-only commands (`status`, `history`, `doctor`, `-dry-run`) unblocked.
- Classified `procguard.ErrLocked` as `lock_conflict` in `telemetry.ClassifyErrorKindForProvider` (avoiding Sentry noise and giving `-json` a structured error kind), returned early on `procguard.ErrLocked` in `FprintSyncError` so auth fix hints and the `itemize doctor` tip are omitted, and ignored `*.db.lock` sidecar files in `.gitignore`.

**Verification:**
- `TestSyncService_CrossInstanceLiveLockExclusion` failed before the fix and passes alongside all new multi-process and unit tests under `go test -race ./...`, cross-OS builds, `make check-fmt`, `make lint`, and `make vet`.

---

### 2026-12-10: Inverted `MONARCH_COOKIE` env precedence, always-skipping `TestLoadFromYAML`, host `$HOME` leakage, and dead config fields (issue #220)

**Description:**
Configuration loading, config tests, `config.yaml`, and core repository docs had drifted from the live codebase:
1. `LoadOrEnv_WithPath` (`internal/infrastructure/config/config.go`) applied environment overrides over `config.yaml` for LLM API keys/models/URLs and `MONARCH_SYNC_TAG`, but omitted `MONARCH_COOKIE`. When `config.yaml` set a non-empty `monarch.cookie`, an explicit `MONARCH_COOKIE` environment variable was silently ignored because downstream callers fell back to YAML-first `Config.GetAPIKey`.
2. `TestLoadFromYAML` (`internal/infrastructure/config/config_test.go`) passed relative `..` paths (`"../../../config.yaml"`, `"../../config.yaml"`) to `config.Load`, which `validateConfigPath` explicitly rejects, causing `TestLoadFromYAML` to call `t.Skip` on every `go test ./...` run and never validate the checked-in `config.yaml`.
3. Multiple tests in `internal/infrastructure/config/config_test.go` and `homedepot_test.go` called `LoadOrEnv` / `LoadOrEnv_WithPath` without isolating `HOME` and `ITEMIZE_OWNERS_FILE` (reading or failing on the host's `~/.itemize/owners.yaml`) and mutated process env with raw `os.Setenv` / `os.Unsetenv` instead of `t.Setenv`.
4. `config.yaml` and `config.go` still carried 9 unwired provider fields (`rate_limit` and `debug` for Walmart, Costco, Amazon, Target, plus `costco.password`) and phantom `observability.metrics` / `observability.tracing` YAML blocks, while `config.go`, `config.yaml`, `AGENTS.md`, `docs/architecture.md`, `docs/configuration.md`, and `examples/logging_demo.go` had stale or contradictory comments/docs.

**Test Case:**
- `internal/infrastructure/config/config_test.go` (`TestLoadFromYAML` resolving repo-root `config.yaml` via `filepath.Abs` with `yaml.Decoder.KnownFields(true)` and no `t.Skip`; `TestLoadOrEnv_MonarchCookieEnvOverridesConfigYAML`; `TestLoad_IgnoresRemovedLegacyYAMLFields`; `isolateConfigHome` across all `LoadOrEnv*` tests)
- `internal/infrastructure/config/homedepot_test.go` (`TestLoadOrEnv_HomeDepotCookieFileEnvFillsUnsetConfig` using `isolateConfigHome`)

**Root Cause:**
`MONARCH_COOKIE` was never added to `LoadOrEnv_WithPath`'s override block when other env overrides were introduced; `TestLoadFromYAML` was written before `validateConfigPath` blocked relative `..` paths and hid the failure behind `t.Skip`; and dead config fields accumulated without a strict schema check on the checked-in `config.yaml`.

**Fix Applied:**
- Added `MONARCH_COOKIE` env override (trimmed, ignoring blank values) to `LoadOrEnv_WithPath`, trimmed `MONARCH_COOKIE` in `LoadFromEnv`, and updated `LoadOrEnv_WithPath`'s docstring to list `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, and `MONARCH_COOKIE`.
- Removed the 9 unread provider struct/YAML fields (keeping live `HomeDepotConfig.RateLimit`) and phantom `observability.metrics`/`tracing` YAML blocks, plus the dead `Costco.Password`/`COSTCO_PASSWORD` references in `internal/cli/providers_test.go`.
- Fixed `TestLoadFromYAML` to resolve repo-root `config.yaml` via `filepath.Abs`, decode it with `KnownFields(true)` so dead keys fail loudly, and validate parsed fields; migrated all `os.Setenv`/`os.Unsetenv` calls in `config_test.go` to `t.Setenv` and isolated `HOME` + `ITEMIZE_OWNERS_FILE` via `isolateConfigHome(t)`.
- Updated `config.go` (`FilePath` comment), `config.yaml` comments, `examples/logging_demo.go`, `AGENTS.md`, `docs/architecture.md`, and `docs/configuration.md` to reflect `stderr` logging, `MONARCH_COOKIE` precedence, all 5 retail providers, all 9 LLM backends, and the current package layout.

**Verification:**
- `TestLoadFromYAML` and `TestLoadOrEnv_MonarchCookieEnvOverridesConfigYAML` failed before the fix and pass after it, including with `HOME=""` and a read-only `HOME`, alongside `go test -race ./...`, `make check-fmt`, `make lint`, and `make vet`.

---

### 2026-12-09: Missing Anthropic redirect/cleartext/error-sanitization guards and duplicated HTTP security primitives (issue #219)

**Description:**
URL validation, redirect hygiene, endpoint redaction, loopback detection, and transport error sanitization were copy-pasted with diverging behavior across HTTP client packages—and completely missing in `internal/adapters/clients/anthropic/client.go`:
1. `anthropic.Client` constructed a bare `&http.Client` with no redirect policy. Unlike `Authorization`, Go's `net/http` does not strip `x-api-key` on cross-origin redirects, allowing a custom endpoint redirect to leak `x-api-key` or downgrade HTTPS to HTTP.
2. `anthropic.Client` performed no non-loopback cleartext `http://` check, concatenated paths/queries directly onto `c.baseURL`, and returned unsanitized `*url.Error` values containing query credentials and raw redirect `Location` headers.
3. Redirect guards, cleartext checks, `sanitizeTransportError`, `FormatEndpoint`, and `IsLoopbackHost` were duplicated across `openai`, `openrouter`, `localprobe`, `oauth`, `clients`, and `api` with diverging invalid-URL and recursion behavior, alongside dead legacy client entrypoints and one-line pass-through aliases.

**Test Case:**
- `internal/adapters/clients/anthropic/client_test.go` (`TestClient_HTTPSecurity`: cross-origin `x-api-key` redirect rejection, HTTPS-to-HTTP downgrade rejection, same-origin redirect `Referer` stripping, non-loopback `http://` rejection before dialing, invalid-scheme credential redaction, transport/Location error sanitization, and percent-encoded path + query preservation)
- `internal/adapters/clients/httpsec/httpsec_test.go` (`TestIsLoopbackHost`, `TestWrapSafeClientAndCheckSafeRedirect`, `TestSecureEndpointURL`, `TestFormatEndpoint`, `TestSanitizeTransportError`)

**Root Cause:**
Each new HTTP adapter copied or omitted URL and redirect safety helpers instead of sharing a single transport security package.

**Fix Applied:**
- Added `internal/adapters/clients/httpsec` providing `IsLoopbackHost` (`netip.ParseAddr().Unmap()`), `NewSafeClient`/`WrapSafeClient`/`CheckSafeRedirect` (guarding `Authorization`, `x-api-key`, and URL userinfo; blocking HTTPS downgrades; stripping `Referer`), `SecureEndpointURL` (blocking non-loopback cleartext `http://` and preserving percent-encoded paths), `FormatEndpoint` (consistent `<invalid endpoint>` redaction), and recursive `SanitizeTransportError` (with `Location header` scrubbing).
- Wired `anthropic`, `openai`, `openrouter`, `localprobe`, `oauth`, `clients`, and `api` through `httpsec`.
- Removed dead legacy entrypoints (`NewClients`, `NewClientsWithCache`, `SelectLLM`, `HealthCheckLLM`, `unwrapLLMClient`) and pass-through aliases (`NewMonarchOnly`, `CompileRules`, `FilterMonarchCategories`), migrating callers and tests to `NewClientsWithOptions`, `SelectBackend`, `NewMonarchClient`, `CompileCategorizerRules`, and `EligibleCategories`.

**Verification:**
- `TestClient_HTTPSecurity` failed before the fix (following cross-origin redirects with `x-api-key`, downgrading HTTPS→HTTP, dialing cleartext remote URLs, and leaking credentials in transport errors) and passes after it alongside `go test -race ./...`, `make check-fmt`, `make lint`, and `make vet`.

---

### 2026-12-09: Localhost CSRF on `/api/sync` writes, broken `SyncHandler` 409 error codes, and `TransactionsHandler` contract drift (issue #218)

**Description:**
Several security and HTTP contract defects existed in `internal/api/` and `internal/application/service/sync_service.go`:
1. `middleware.CORS` withheld CORS headers for disallowed `Origin` values but still invoked `next.ServeHTTP`, and `SyncHandler.StartSync` decoded JSON without checking `Content-Type: application/json`. A third-party web page could issue a CORS simple request (`POST /api/sync` with `Content-Type: text/plain`) without preflight and trigger a live Monarch sync, or issue cross-origin `DELETE /api/sync/{jobId}` requests.
2. `SyncHandler.StartSync` mapped every `SyncService.StartSync` error to `409 Conflict` (`sync_conflict`), including unknown/invalid provider validation errors (should be `400 Bad Request`). `SyncHandler.CancelSync` mapped every `SyncService.CancelSync` error to `409 Conflict` (`cancel_failed`), including unknown job IDs (should be `404 Not Found`). `SyncService.CancelSync` also dereferenced `s.logger` without a nil guard.
3. `TransactionsHandler` duplicated `Base.WriteJSON`/`Base.WriteError` instead of embedding `*Base`, compared `err == monarch.ErrNotFound` instead of `errors.Is`, and forwarded unclamped `limit`, `offset`, and `days_back` query parameters straight to Monarch.

**Test Case:**
- `internal/api/middleware/middleware_test.go` (`TestCORS_StateChangingCrossOriginProtection`)
- `internal/api/handlers/sync_test.go` (`TestSyncHandler_ContentTypeEnforcement`, `TestSyncHandler_ErrorStatusCodes`)
- `internal/api/handlers/transactions_test.go` (`TestTransactionsHandler_List_ClampsQueryParams`, `TestTransactionsHandler_List_FilteringMappingAndErrors`, `TestTransactionsHandler_Get`)
- `internal/api/server_test.go` (`TestServer_SyncCSRFAndStatusCodes`)
- `internal/application/service/sync_service_test.go` (`TestSyncService_CancelSync_SentinelErrorsAndNilLogger` and `errors.Is` sentinel assertions)

**Root Cause:**
`middleware.CORS` only managed response headers and did not enforce cross-origin rejection on unsafe HTTP methods; `SyncService` returned uncategorized `fmt.Errorf` strings so `SyncHandler` fell back to `409`; `TransactionsHandler` pre-dated `*Base` embedding and omitted query-param bounds and error-chain unwrapping.

**Fix Applied:**
- Enforced cross-origin protection in `middleware.CORS` (`internal/api/middleware/cors.go`) rejecting unsafe methods (`POST`, `PUT`, `PATCH`, `DELETE`, etc.) with `403 Forbidden` (`dto.ErrCodeForbidden`) via shared `dto.WriteJSON`/`dto.WriteError` (also backing `handlers.Base`) when `Origin` is disallowed/duplicated/empty or when `Origin` is absent and `Sec-Fetch-Site` is not `same-origin`/`none`, and admitted the server's canonical bound loopback origin (handling expanded IPv6, HTTP port 80, and ephemeral port 0 via `Server.sameOrigin` in `internal/api/server.go`) without granting cross-origin CORS headers or trusting unbound loopback aliases.
- Enforced `Content-Type: application/json` media type validation via `mime.ParseMediaType` in `SyncHandler.StartSync` (`415 Unsupported Media Type`, `dto.ErrCodeUnsupportedMediaType`).
- Added sentinel errors (`ErrInvalidSyncRequest`, `ErrSyncAlreadyRunning`, `ErrJobNotFound`, `ErrJobNotCancellable`) and nil-logger guard in `SyncService` (`internal/application/service/sync_service.go`), and mapped them via `errors.Is` in `SyncHandler` (`400`, `404`, `409`, `500`), removing duplicated account validation from `SyncHandler`.
- Embedded `*Base` in `TransactionsHandler`, replaced `err == monarch.ErrNotFound` with `errors.Is`, and clamped `limit` (`[1..500]`, default `50`), `offset` (`>= 0`), and `days_back` (`[1..365]`, default `30`).

**Verification:**
- All new regression tests failed before the fixes and pass with `go test -race ./...`, `make check-fmt`, `make lint`, and `make vet`.

---

### 2026-12-09: CLI usage exit codes, provider `-cookie-file` scoping, cache help, and JSON/verbose flag detection (issue #224)

**Description:**
Several CLI contract defects had drifted across `internal/cli/`:
1. Non-empty `-cookie-file` on Walmart, Costco, or Target fell through to mutating `cfg.Providers.Amazon.CookieFile`, an empty `-cookie-file=` override cleared an existing configured path, and non-Amazon provider error paths forwarded `cfg.Providers.Amazon.CookieFile` to error formatting.
2. `doctor` flag/filter errors bypassed the `-json` error contract and returned exit 1 instead of `ExitCodeUsage` (2); `undo` and `owners` argument/target syntax errors also returned exit 1 instead of exit 2.
3. `cache -h`, `cache --help`, and `cache help` were rejected as unknown subcommands and opened SQLite first.
4. `HasJSONFlag` and `HasVerboseFlag` diverged on repeated/boolean spellings and did not stop at `--`; raw `HasJSONFlag` scans mistook `--` or `-json` consumed as a string flag's value for a terminator or flag; Go's default `flag.BoolVar` clobbered prior `-json` state on repeated malformed values; and `auth` passed `HasVerboseFlag` to `NewLogger` even though `auth` does not support `-verbose`, allowing malformed or flag-like `-model` values to promote logging to debug.

**Test Case:**
- `internal/cli/issue224_test.go` (`TestIssue224CLIContracts`, `TestIssue224BooleanSpellings`, `TestIssue224ProductionArgumentErrors`, `TestIssue224DoctorJSONParseError`, `TestIssue224DoctorPositionalBoundary`, `TestIssue224SupportedCookieFiles`, `TestDoctorMalformedRepeatedJSONFlag`, `TestDoctorJSONHintRespectsFlagValues`, `TestProviderJSONHintRespectsFlagValues`, `TestReviewHistoryJSONFlagValue`, `TestReviewOwnersMalformedTargetIsUsage`, `TestReviewProviderCookieErrorContext`, `TestIssue224AuthLoginParseErrorPreservesJSONMode`, `TestIssue224VerboseFlagSafetyAndAuthLogger`, `TestIssue224JSONHintAfterConsumedTerminatorAcrossCommands`, `TestIssue224UnmatchedStorageInitPreservesJSONMode`)
- Updated `internal/cli/router_test.go` doctor usage exit-code assertions (`ExitCodeUsage`).

**Root Cause:**
Each CLI command added ad-hoc flag scanning and error printing rather than sharing a single flag-aware JSON mode resolver and exit-code error printer, while provider routing lacked explicit `-cookie-file` presence tracking and defaulted cookie-file writes/error hints to Amazon.

**Fix Applied:**
- Tracked `-cookie-file` presence (`SyncFlags.CookieFileSet`), rejected unsupported providers before loading config, scoped non-empty overrides to Amazon/Home Depot, and used `providerCookieFile(cfg, providerName)` on provider error paths.
- Classified `doctor`, `undo`, `owners`, and `auth` flag/argument/target syntax errors as `usageError` and unified CLI stderr error printing behind `errorCodef`/`errorf` in `internal/cli/router.go`.
- Handled `cache -h`, `--help`, and `help` via `PrintUsage` before storage initialization in `internal/cli/router.go`.
- Unified boolean flag scanning into one parameterized `scanBoolFlag(fs, args, name, defaultOnInvalid)` (`defaultOnInvalid` true only for JSON, never for verbose), disabled verbose logger promotion on `auth`, consolidated flag/positional splitting on `parseFlagsAndPositionals` across `auth`, `status`, `history`, and `unmatched dismiss`, deferred `unmatched` SQLite initialization until after flag parsing so storage errors retain parsed JSON mode, and shared `preservingBoolFlag`, `resolveFlagJSON`, and `jsonModeError` across all JSON-capable commands.

**Verification:**
- All regression tests failed before their fixes and pass with `go test -race ./...`, `make check-fmt`, `make lint`, and `make vet`.

---

### 2026-12-09: A partly failed multi-delivery merge was split and recorded as success, overstating the order in Monarch (#217)

**Description:**
To merge a multi-charge Walmart or Amazon order, the consolidator raises the first charge's transaction to the order total, gives it a merge note, and deletes the other charges. When a delete failed, `ConsolidateTransactions` returned the undeleted IDs in `FailedDeletions` with a nil error, and no handler read them. The handler split the merged transaction, overwrote the merge note and recorded `success`. Charges of $50, $30 and $20 became $100 plus the undeleted $20, so Monarch showed $120 for a $100 order, and later syncs skipped the order as already processed. Only the log had a warning.

Two gaps also kept a retry from repairing such a merge:
- **Walmart.** Its resume of an unfinished merge (2026-07-22, #76) recognized only a merge note built from the ledger charges. A merge from the aggregate-subset fallback lists the bank amounts instead, so it would have been split again without its leftover being deleted. The resume also treated a match for the first charge as a leftover, although that charge's transaction had become the merged one, so it could delete an unrelated transaction of that amount.
- **Amazon.** It had no resume. Once an order's charges were merged, it skipped the order on every run, whether the merge had left a charge undeleted or had finished and only the split had failed.

**Test Case:**
- `TestWalmartHandler_PartialMerge_StopsAndNextSyncFinishesIt`
- `TestWalmartHandler_PartialAggregateMerge_StopsAndNextSyncFinishesIt`
- `TestWalmartHandler_PartialMergeDuringResume_Stops`
- `TestWalmartHandler_RecordedMerge_DeletesOnlyRecordedCharges`
- `TestWalmartHandler_AggregateLeftoverPastMatchWindow_IsFinishedFromRecord`
- `TestWalmartHandler_UnrecordedMerge_ReportsPossibleLeftovers`
- `TestWalmartHandler_UnrecordedFinishedMerge_IsSplit`
- `TestWalmartHandler_FailedMergeUpdate_IsFinishedOrRedone`
- `TestWalmartHandler_SplitFailureAfterMerge_RecordsMergedTransaction`
- `TestWalmartHandler_RecordedChargeClaimedByAnotherOrder_Stops`
- `TestWalmartHandler_RecordedMergeAlreadySplit_HoldsAndSkips`
- `TestWalmartHandler_LedgerError_StillFinishesRecordedMerge`
- `TestWalmartHandler_RecordedMergeIsFinishedOnEveryRoute`
- `TestWalmartHandler_RecordedMergeOnACredit_DeletesNothing`
- `TestWalmartHandler_RecordedMergeWithoutMergeNote_DeletesNothing`
- `TestAmazonHandler_PartialMerge_StopsAndNextSyncFinishesIt`
- `TestAmazonHandler_PartialMergeAfterReview_Stops`
- `TestAmazonHandler_FinishedMergeIsSplitOnNextSync`
- `TestAmazonHandler_UnrecordedMerge_ReportsPossibleLeftovers`
- `TestAmazonHandler_RecordedMerge_DeletesOnlyRecordedCharges`
- `TestAmazonHandler_MergeNoteACentOff_IsStillFound`
- `TestAmazonHandler_ResumeReviewPreviewsMergedTotal`
- `TestAmazonHandler_SplitFailureAfterMerge_RecordsMergedTransaction`
- `TestAmazonHandler_UnrecordedMerge_ChargeDatesFollowTheNote`
- `TestAmazonHandler_UnrecordedMerge_CentApartReorderedChargesAreFound`
- `TestAmazonHandler_UnrecordedMerge_AmbiguousChargeIsLookedForNearEachDate`
- `TestAmazonHandler_UnrecordedMerge_RepeatedAmountLeftoversAreEachFound`
- `TestAmazonHandler_UnrecordedMerge_PairingNeedsTheWholeSet`
- `TestAmazonHandler_UnrecordedMerge_RepeatedAmountIsLookedForNearEachDate`
- `TestAmazonHandler_UnrecordedMerge_EveryPossibleLeftoverIsNamed`
- `TestAmazonHandler_UnrecordedMerge_PendingCandidateStillReservesTheSet`
- `TestChargeDateCandidates` (`handlers/merge_test.go`)
- `TestAmazonHandler_OtherOrdersMergeIsNotResumed` (a guard, which passed before the fix too)
- `TestWalmartHandler_RefundDoesNotFinishAWaitingMerge`
- `TestAmazonHandler_RecordedMergeIsFinishedWithoutProviderCharges`
  (all in `internal/application/sync/handlers/partial_merge_test.go`)
- `TestMergeNoteCharges`, `TestRecordedMerge_RequiresMergedTotal`, `TestRecordedMerge_ChangedAmountWithLeftoversStops`, `TestRecordedMerge_FollowsRedirectedCharges`, `TestRecordedMerge_CreditPrimaryStops`, `TestRecordedMerge_ChangedLeftoverStops`, `TestMergeCharges_RecordsLeftoverAmounts`, `TestUnfinishedMergeError` (`internal/application/sync/handlers/merge_test.go`)
- `TestWalmartHandler_WithoutConsolidator_MergesNothing` (`internal/application/sync/handlers/walmart_test.go`, a guard)
- `TestRun_ForceSkipsRecoveryOfOrdinaryOrder` (`internal/application/sync/split_recovery_test.go`, a guard)
- `TestUnfinishedMerge_RecordedAndFinishedByID`, `TestUnfinishedMerge_LeftoverMissingFromListIsLookedUp`, `TestUnfinishedMerge_UnrelatedSameAmountChargeIsLeftAlone`, `TestUnfinishedMerge_FinishedUnderForce`, `TestRecordPending_KeepsUnfinishedMerge`, `TestSaveRecord_KeepsUnfinishedMergeWithoutReadingIt`, `TestUnfinishedMerge_RecordedChargesHeldFromOtherOrders`, `TestUnfinishedMerge_HeldThroughReviewSkip`, `TestUnfinishedMerge_ForceOverSuccessRecordsMerge`, `TestHoldUnfinishedMerges_LeavesChargesOtherOrdersOwn`, `TestUnfinishedMerge_RecordedLeftoverIsNotInferredAsReplacement`, `TestUnfinishedMerge_RefundCreditsStayHeld`, `TestUnfinishedMerge_SplitThatLandedIsRecorded`, `TestUnfinishedMerge_SplitNotItemizesIsLeftAlone`, `TestUnfinishedMerge_SplitWithLeftoversIsNotRecorded`, `TestUnfinishedMerge_RedirectedLeftoverIsDeleted`, `TestUnfinishedMerge_PostedRefundCreditIsHeld`, `TestUnfinishedMerge_ChangedMergedAmountKeepsTheRecord`, `TestUnfinishedMerge_NoMonarchClientKeepsTheRecord`, `TestHoldUnfinishedMerges_UnreadableMergeStopsTheRun`, `TestUnfinishedMerge_SplitThatLandedIsRecordedUnderForce`, `TestHoldUnfinishedMerges_LeavesAnotherProvidersMerge`, `TestUnfinishedMerge_CorrectedLeftoverIsNotDeleted`, `TestHoldUnfinishedMerges_ClearsAMergeWithNothingLeft`, `TestHoldUnfinishedMerges_WarnsAboutAMergeOutsideTheWindow`, `TestUnfinishedMerge_FinishedMergeReleasesItsHolds` (`internal/application/sync/unfinished_merge_test.go`: SQLite and the real consolidator)
- `TestSaveRecord_UnfinishedMergeFailureReplacesSuccess`, `TestSaveRecord_KeepsStoredUnfinishedMerge`, `TestUnfinishedMergeOrderIDs`, `TestClearUnfinishedMerge`, `TestSaveRecord_OverLegacyRowWithNulls` (`internal/infrastructure/storage/unfinished_merge_test.go`, SQLite and the mock)

**Root Cause:**
`ConsolidateTransactions` accepts a partial merge and leaves `FailedDeletions` to the caller. None of the four callers handled it: Walmart's per-charge merge, aggregate-subset merge and interrupted-merge recovery, and Amazon's merge. Nothing recorded which charges a merge had left, so recovery could only guess them by amount and date.

**Fix Applied:**
- Every merge now goes through `mergeCharges` (`internal/application/sync/handlers/merge.go`). Any failure is an `UnfinishedMergeError` naming the merged transaction and the charges that may still be in Monarch: the undeleted ones, or every other charge when the update of the first transaction failed (it may have landed anyway). The handler stops before categorizing, so the merge note survives. A split that fails after the merge finished is an `UnfinishedMergeError` too, with no charges left to delete.
- The orchestrator stores that merge with the failed order, in `multi_delivery_data` (`unfinished_merge`, `consolidated_transaction_id`, `undeleted_transaction_ids`, `undeleted_amounts`, `merged_total`; no migration). A failed record still claims no transactions and is retried. A failure that leaves an unfinished merge replaces even a real success (a `-force` run), which `SaveRecord` otherwise protects. `SaveRecord` reads only the stored `multi_delivery_data` inside its write, so a legacy row with NULL `processed_at` or `dry_run` can still be saved over.
- Before any order is matched, and before replacements are inferred for synced orders whose transactions are gone, `holdUnfinishedMerges` holds each of the provider's recorded merges' transactions for its order (`TransactionClaims.held`, read through `UnfinishedMergeOrderIDs`), whether that order was fetched or not. Other providers' merges are left to their own runs, since their orders match other charges, and a failed lookup of one of their charges can't stop this provider's run. This covers the merged transaction, the charges left to delete, and the order's active `order_transactions` rows, such as refund credits a `-force` failure would otherwise release. Other orders can't match them or take them as replacements in the meantime, nor hold them as guesses, and a review skip of the merged order doesn't release them. A charge another order already owns is left to that order. A recorded transaction missing from the run's list is looked up in Monarch (`transactionByID`, the lookup that resolving synced orders and split recovery use too), whose Get follows a pending one to the transaction that replaced it when it posted, and that one is held too; a lookup or storage error stops the run before any order matches. A recorded merge with nothing left in Monarch (the merged transaction and every charge left to delete are not found, as when the user cleaned up by hand) is cleared (`ClearUnfinishedMerge`, only while the record still names that merged transaction; not in a dry run), so it no longer holds anything. A merge whose order is older than the run's `-days` window and wasn't fetched can't be finished by that run, so each run logs a warning naming what's left in Monarch and the command that finishes it. Finishing a merge settles the order as a `-force` rematch does, releasing what the merge held but the order didn't take. Later failures, pending records and dry runs keep the stored merge; only a real success, or a record with an unfinished merge of its own, replaces it. `SaveRecord` applies that rule inside its write (`keptMultiDeliveryData`), without the caller reading the stored record, so a run that loaded the order before another run recorded the merge can't erase it with a record saved without it.
- On the next sync, before calling the handler (and under `-force` too), the orchestrator looks up each recorded transaction: in the run's list, or by ID in Monarch, following a redirect to its posted replacement. Only a not-found answer counts as deleted; any other error stops the order with the record intact. Walmart (`finishRecordedMerge`) and Amazon then delete exactly the recorded charges Monarch still has and split the merged transaction. A recorded charge that another order now claims stops the order, and so do a claimed merged transaction that still carries the merged total or merge note, and a merged transaction that Monarch now shows as a credit; none deletes anything. Amazon reads the recorded merge before its charges, so an answer without them (payment pending, which a failed fetch of the order's transactions reads as, gift cards only, or a read error) doesn't skip finishing it. The record keeps each leftover's signed amount when merged (`undeleted_amounts`), and a leftover is deleted only while it is still that charge, in whole cents; one corrected since (into a credit, or to another amount) stops the order with an error naming it, for the user to reconcile. The resume only runs while the merged transaction carries the recorded total. If it carries another amount but still the merge's note, the update landed and the amount was changed since: while recorded charges are still in Monarch (counted twice), the order stops with an error naming them and keeps the record, since matching afresh could leave them behind and overwrite the record of them. Deleting the ones counted twice, or taking the note off, settles it. Without the note, itemize assumes the update never landed (the same update writes the note) and matches the order afresh, which merges the charges again if they are all still there. That is only an assumption: if the note was taken off by hand, recorded charges can still be counted twice, so the sync logs a warning naming those still in Monarch for the user to check. Charges are deleted only while it also carries the merge note, which the same update writes. Walmart finishes a recorded merge before it routes the order by what its ledger reports now (several charges, one, none, refunds only, or a ledger error), so a match by another route can't overwrite the record; refunds are processed after it as usual. While a merge waits for a charge to post, the order's refunds wait too: processing one would save the order as a success first, erasing a recorded merge while a leftover is still counted twice.
- A split that Monarch applied while itemize got an error leaves an unfinished merge with nothing left to delete (leftovers are deleted before a split is sent). The next sync's split recovery (`findStartedSplit`), which otherwise leaves Walmart and Amazon orders out, checks that merged transaction: if its live splits are the ones itemize logged sending, it records the order as synced without writing them again. Other splits are left alone, and the order is skipped as already split. `-force` skips split recovery for other orders, but not for this one (`recoverStartedSplit`): otherwise the handler would skip it as already split and its holds would stay.
- With nothing recorded (a merge from before this fix, or a reset database), `checkUnrecordedMerge` looks for transactions matching the merge note's other charges by amount and date. If any match, it holds them for the run and stops with an error naming them for the user to check; it deletes nothing. While one is still pending, it holds them all and logs a warning naming them instead, and the order waits for posting. If none match, the merged transaction is split. This replaces Walmart's resume from 2026-07-22 (#76), which deleted such matches, and in the process stops it from treating a match for the first charge as a leftover.
- Amazon finds an unrecorded merged transaction by a merge note whose charges match the order's reported charges to the cent, in any order, since the note lists Monarch's amounts. Each of the note's charges is looked for near every provider charge date it can pair with to the cent, exact-cent pairs first. The note lists Monarch's amounts, which can be a cent off and in another order, so a pairing can be ambiguous. Every transaction that fits a charge in one of those windows is a possible leftover, not just the closest. The merged transaction is allocated by the merged total.
- The merge note format moved to `handlers.MergeNote`, which the consolidator now uses, next to its parser `mergeNoteCharges`.

**Remaining Limit:**
- Without a record, Walmart's check for leftovers of an aggregate-subset merge searches the 5-day match window, while that merge can take a charge up to 10 days after the order. Such a leftover can go unnoticed and the merged transaction be split. Merges made since this fix are recorded, so this only affects older merges and reset databases.
- An unrecorded Amazon merge made by Monarch-side discovery (reported charges that don't add up to the order total) isn't found, because there is no reliable total to look for. A partial merge of that kind made since this fix is recorded and finished by ID.
- The merge note lists charge amounts, not the order. Without a record, an Amazon order finds its merged transaction by a note whose charges match its own; another order with the same charges near the same dates, whose merged transaction nobody owns or holds, could be taken for it. Claims, holds, existing splits and visible possible leftovers block such a write, but don't prove ownership.
- Without a record, possible leftovers are looked for among the transactions the provider's merchant filter keeps. A leftover whose merchant was changed so that it no longer passes the filter isn't seen, and the merged transaction can be split while that charge is still counted twice. Merges made since this fix are recorded and finished by ID, which doesn't depend on the filter.

**Verification:**
- The new tests failed before the fix and pass after it. Mutating each new guard (claimed recorded charge, lookup of a missing charge, dry-run and pending records keeping the merge, cent tolerance, already-split hold, the orchestrator handing the record over, Amazon recording a split failure, the merged-total check, the hold for other orders and its owner exception, holding before replacement inference, the merge holds' exclusion from guesses, refund credits and superseded rows, the success-overwrite exception, note-order dates and their ambiguous pairings, the ledger fallback, the merge-note check, split recovery for a merged order and its leftovers guard, the success-replacement check, following redirects in the holds and the resume, reserving possible leftovers before the pending skip, the changed-amount stop and the no-note warning, keeping a stored merge inside the write, finishing a recorded Walmart merge on every route, recognizing a landed split under `-force` and only for an unfinished merge, the credit check, recording and checking each leftover's amount, holding only the provider's own merges, clearing a merge with nothing left (and only that merge, not in a dry run), the warning for a merge outside the window, releasing holds after a finished merge, the claimed merged transaction's error and its total and note conditions, Amazon reading the merge before its charges, leaving refunds to a merge that waits for posting, and the lookup and storage error paths) fails a test. One mutation survives: dropping `holdsMerge`'s check that a hold is a merge's. Without it, a synced order whose main transaction resolves while another of its recorded rows is gone, with ambiguous replacements, would release those replacements after its run; no test builds that order.
- `go test ./... -race`, `go vet ./...` and `make lint` pass.

**Commit:** Included in the pull request for this fix (#230), squash-merged into `main`.

---

### 2026-12-08: Walmart and Amazon syncs overwrote transactions that already had splits

**Description:**
Dedup layer 2 (`docs/deduplication-safety.md`) promises that a matched Monarch transaction that already has splits is never touched, even with `-force` or after a database reset. Only `SimpleHandler` (Costco, Target, Home Depot) still checked. `WalmartHandler` and `AmazonHandler` matched an already-split transaction and then rewrote it (`UpdateSplits` / `UpdateTransaction`). For multi-charge orders they first consolidated it: the consolidator updates the primary's amount before it looks at the extras' splits. Interactive review prompted for these orders too. Triggers: a database reset, `-force`, a run that split a transaction but crashed before recording the order, or a transaction the user split by hand, whenever Monarch's transaction list includes the split parent. Monarch often leaves split parents out of the list. A dry run against a fresh database on 2026-12-08 reported two previously split Walmart orders as unmatched, not re-split, so the trigger is narrower than the documented contract implied.

**Test Case:**
- `TestWalmartHandler_AlreadySplit_SingleTransactionPaths` (order total, gift-card ledger amount, ledger fallback, aggregate single match)
- `TestWalmartHandler_AlreadySplit_MultiDeliverySkipsBeforeConsolidation`
- `TestWalmartHandler_AlreadySplit_AggregateSubsetSkipsBeforeConsolidation`
- `TestWalmartHandler_AlreadySplit_InterruptedConsolidationIsNotResumed`
- `TestWalmartHandler_AlreadySplit_InterruptedConsolidationReservesMergedPrimary`
- `TestWalmartHandler_AlreadySplit_InterruptedMergeWarnsAboutLeftoverCharges`
- `TestWalmartHandler_AlreadySplit_UnmatchedPurchaseWithSplitRefundStaysUnmatched`
- `TestWalmartHandler_AlreadySplit_RefundOnlyCreditIsNotRewritten`
- `TestWalmartHandler_AlreadySplit_PurchaseSkipsWholeOrderIncludingRefund`
- `TestWalmartHandler_AlreadySplit_RefundCreditLeavesProcessedPurchase`
- `TestAmazonHandler_AlreadySplit_SingleCharge`
- `TestAmazonHandler_AlreadySplit_MultiChargeSkipsBeforeConsolidation`
- `TestAlreadySplit_ReviewerIsNeverPrompted`
  (all in `internal/application/sync/handlers/already_split_test.go`)
- `TestProcessOrder_AlreadySplit_ReservesForRecoveryAndWritesNothing` (Amazon and Simple dispatch; `internal/application/sync/already_split_test.go`)

**Root Cause:**
Refactor `642fdc7` (2025-12-22) moved order processing from `Orchestrator.categorizeAndApplySplits`, which held the `HasSplits` check, into per-provider handlers. Only `SimpleHandler` got a copy. The test that covered the check sat in `TestOrchestrator_processOrder`, which had been skipped with `t.Skip` since 2025-11-26, so nothing failed.

**Fix Applied:**
- Added `skipIfAlreadySplit` and `IsAlreadySplit` (`internal/application/sync/handlers/already_split.go`) and `handlers.SkipReasonAlreadySplit`. Every handler calls `skipIfAlreadySplit` right after matching, before claiming, review, consolidation or writes: `SimpleHandler`; Walmart single-transaction apply, multi-delivery, aggregate subset and interrupted-consolidation recovery; Amazon after its pending check. Only the split transaction stays reserved for the run, except in Walmart's interrupted-merge recovery, where the whole set already belongs to the order and stays reserved, with a warning naming possible leftover charges (matched by amount and date) to check in Monarch.
- Walmart refunds: a split refund credit is skipped and the rest of the order goes on. A refund-only order whose credits are all split is skipped as already split. An already-split purchase skips the whole order, refunds included.
- `Orchestrator.handleHandlerResult` marks the skipped split transaction (`markSkippedSplit`) for every handler, not only Simple, so a single-transaction order that made those splits can still recover them. Walmart and Amazon orders interrupted after splitting are now skipped rather than re-split; `docs/deduplication-safety.md` documents this limit.
- Removed the permanently skipped `orchestrator_process_test.go` stub; updated `docs/deduplication-safety.md` with the real check sites.

**Verification:**
- All new tests failed before the fix (writes, consolidation or review prompts on split transactions) and pass after it.

---

### 2026-12-08: Telemetry leaked `monarch-go` GraphQL contexts & stacktrace paths, fired on `itemize auth` and `dev` builds, and polluted Sentry Issues with usage events

**Description:**
Auditing live Sentry data alongside `internal/infrastructure/telemetry` uncovered several privacy and signal-quality bugs:
1. `monarch-go/v2` calls `sentry.CaptureException(err)` directly on the global hub on failed GraphQL requests, attaching `scope.SetContext("graphql", {"query": ..., "variables": ...})`. Because `scrubEvent` never checked event ownership or `event.Contexts`, every failed Monarch call double-reported to Sentry and risked leaking GraphQL mutation variables (transaction IDs, split amounts, notes).
2. `scrubEvent` scrubbed home paths from messages, tags, and extras, but left local workstation/worktree paths intact in `Exception[i].Stacktrace.Frames[j].Filename` / `AbsPath` on non-`-trimpath` builds — leaking OS usernames and splitting identical errors across different worktrees into duplicate Sentry issues.
3. `CaptureError` called `sentry.CaptureException` inside `internal/infrastructure/telemetry` with `InApp: true` frames, setting Sentry's culprit to `telemetry in func1` on most issues, and filed expected user errors (`monarch_auth`, `provider_auth`, `config`, `canceled`) as Sentry Issues.
4. `itemize auth` initialized telemetry and emitted `command_run` before help/flag parsing, contradicting docs that credential and `-h` commands never emit telemetry.
5. `IsEnabled()` fired on local `dev` builds by default and stuffed numeric usage metrics into unindexed Sentry `Extra` blobs via `CaptureMessage`, making ~85% of Sentry Issues noise while remaining unaggregable.

**Test Case:**
- `TestScrubEvent_DropsUnownedMonarchGoEventsWithGraphQLContext` (`internal/infrastructure/telemetry/telemetry_test.go`)
- `TestScrubEvent_StripsGraphQLContextAndStacktraceHomePaths` (`internal/infrastructure/telemetry/telemetry_test.go`)
- `TestIsEnabled_DisabledOnDevBuildsByDefault` (`internal/infrastructure/telemetry/telemetry_test.go`)
- `TestCaptureError_OnlySendsUnexpectedToSentryAndCountsAllInPostHog` (`internal/infrastructure/telemetry/telemetry_test.go`)
- `TestCaptureSyncWithMeta_SendsToPostHogOnly` (`internal/infrastructure/telemetry/telemetry_test.go`)
- `TestCaptureCommand_SendsToPostHogOnlyWithGuardrails` (`internal/infrastructure/telemetry/telemetry_test.go`)
- `TestInstallID_PersistsAndRespectsDisabledInit` (`internal/infrastructure/telemetry/telemetry_test.go`)
- `TestRouter_JSONOutputAndExitCodes/auth_command_routes_through_RunAuth,_maps_usage_errors,_and_never_initializes_telemetry` (`internal/cli/router_test.go`)

**Root Cause:**
- `scrubEvent` did not gate on `telemetry_kind == "error"`, did not strip `event.Contexts["graphql"]`, and did not normalize stacktrace frame paths or mark telemetry wrapper frames `InApp = false`.
- `CaptureSync` / `CaptureCommand` emitted Sentry `CaptureMessage` events instead of routing usage to a product analytics backend, and `IsEnabled()` did not gate out `dev` builds.
- `Router.Run` initialized telemetry unconditionally in `case "auth":`.

**Fix Applied:**
- Split telemetry into **Sentry for unexpected errors only** (`error_kind == "unexpected"`) and a zero-dependency **PostHog Capture API client** (`internal/infrastructure/telemetry/posthog.go`) with a persistent random anonymous install ID (`~/.itemize/telemetry_id`, `internal/infrastructure/telemetry/install_id.go`) and `$process_person_profile: false` for accurate DAU/WAU and natively aggregable usage properties (`sync_complete`, `command_run`, and low-cardinality `command_error` counts without raw error text).
- Hardened `scrubEvent` (`internal/infrastructure/telemetry/telemetry.go`) to drop any event missing `telemetry_kind == "error"`, strip `event.Contexts["graphql"]`, normalize stacktrace frame `Filename`/`AbsPath` prefixes, mark telemetry wrapper frames `InApp = false`, and only preserve valid anonymous UUIDs in `event.User.ID`.
- Disabled telemetry by default on `dev` builds (`ITEMIZE_TELEMETRY_DEV=1` to opt in) and removed telemetry initialization from `case "auth":` in `internal/cli/router.go`.
- Updated `README.md`, `SECURITY.md`, and `docs/configuration.md` to document the Sentry + PostHog split accurately.

**Verification:**
- All new regression tests failed prior to the fix and pass after it; `go test ./... -race` and `go build ./cmd/itemize/` pass.

**Commit Reference:**
- PR [#214](https://github.com/eshaffer321/itemize/pull/214) (`21f2513`)

---

### 2026-12-08: Combined sync summary dropped `UNMATCHED` counts, stale waiting orders contradicted `Totals: Unmatched`, and unmatched orders emitted duplicate `[WARN]` noise

**Description:**
Reviewing a live multi-account Amazon sync (`itemize sync`) surfaced four reporting and UX bugs:
1. `fprintCombinedSyncSummaryAt` (`internal/cli/sync_all.go`) subtracted `UnmatchedCount` from `SKIPPED` (`SkippedCount - PendingCount - UnmatchedCount`) without rendering an `UNMATCHED` column, so per-target rows summed to fewer orders than fetched (e.g. `0 + 5 + 23 + 0 = 28` for 29 fetched orders) before `Totals:` appended `Unmatched=1`.
2. `buildOrderReportAt` (`internal/application/sync/report.go`) kept `"payment pending"` and `handlers.SkipReasonAwaitingPosting` as `OutcomePending` even past the 5-day grace window, while `orchestrator.go` still recorded them in `unmatched_orders` via `IsUnmatchedSkipReason`. As a result, a 6-day-old multi-charge order (`112-4358006-2805839`) caused `Totals: Unmatched=1` (and `-json` `action_required.unmatched`) to contradict `Stale Unmatched Orders (2 >5d old)` immediately below it.
3. Expected unmatched orders and discovery misses emitted `[WARN]` logs to `stderr` from both handlers (`amazon.go`, `walmart.go`, `walmart_multi_delivery.go`, `simple.go`) and `orchestrator.go:73` right above the formatted inline `⚠ unmatched:` report, repeating the same 109-character validation string up to 4 times per run and warning even on fresh (<5d) or dismissed orders.
4. Waiting/mismatch messages were confusing or misleading: `validator.ValidateCharges` called Amazon's unbilled total `"bank charges (...)"`, `SkipReasonAwaitingPosting` stuttered `"pending: waiting for pending charges to post"`, uncharged and partially-matched multi-charge Amazon orders both collapsed to bare `"pending"`, and `claims.go`'s `"awaiting posted transaction"` did not explain that a previously matched Monarch transaction had disappeared.

**Test Case:**
- `TestFprintCombinedSyncSummary_ShowsUnmatchedColumnWhenPresent` (`internal/cli/sync_all_test.go`)
- `TestBuildOrderReportAt_StaleWaitingReasonsEscalateToUnmatched` (`internal/application/sync/report_test.go`)
- `TestUnmatchedSync_NoWarnLogsForExpectedUnmatchedOrders` (`internal/application/sync/unmatched_test.go`)
- `TestAmazonHandler_UnmatchedAndDiscoveryMissLogAtInfoNotWarn` (`internal/application/sync/handlers/amazon_test.go`)
- `TestWalmartHandler_UnmatchedPathsLogAtInfoNotWarn` (`internal/application/sync/handlers/walmart_test.go`)
- `TestIsUnderchargeReason` (`internal/domain/validator/charges_test.go`)
- `TestPartialChargesSkipReason` (`internal/application/sync/handlers/skip_reasons_test.go`)
- `TestAmazonHandler_ProcessOrder_PaymentPendingNotYetCharged` (`internal/application/sync/handlers/amazon_test.go`)
- `TestClaims_ResolutionWaitingMessages` (`internal/application/sync/claims_test.go`)
- `TestRenderOrderReport_PendingReasons` (`internal/cli/output_test.go`)

**Root Cause:**
- `fprintCombinedSyncSummaryAt` omitted an `UNMATCHED` column while excluding `UnmatchedCount` from `SKIPPED`.
- `buildOrderReportAt` had a special-case branch for `"payment pending"` and `SkipReasonAwaitingPosting` ahead of `IsUnmatchedSkipReason`, diverging from `orchestrator.go`, `itemize unmatched`, and `itemize doctor`.
- Handlers logged unmatched/discovery-miss diagnostics at `WARN` without grace-window or dismissal context, and `orchestrator.go:73` logged a second `WARN` right before CLI rendering.

**Fix Applied:**
- Added a conditional `UNMATCHED` column (with aligned 5-dash skipped-target rows and consistent `Totals:` fallback) to `fprintCombinedSyncSummaryAt` (`internal/cli/sync_all.go`).
- Unified `buildOrderReportAt` (`internal/application/sync/report.go`) so all `IsUnmatchedSkipReason` reasons follow the same 5-day grace window (`OutcomePending` when fresh while preserving descriptive reasons and keeping `"awaiting Monarch transaction"` for generic lookup misses; `OutcomeUnmatched` when stale).
- Downgraded expected unmatched/discovery-miss logs in `amazon.go`, `walmart.go`, `walmart_multi_delivery.go`, `simple.go` (adding `logInfo`), and `orchestrator.go:73` from `WARN` to `INFO` so CLI `stderr` stays quiet while `monarch_sync.log`, `itemize serve`, and `-verbose` keep full structured diagnostics.
- Clarified waiting/validation copy across `internal/domain/validator/charges.go` (adding `IsUnderchargeReason`), `internal/application/sync/handlers/skip_reasons.go` (`SkipReasonNotCharged`, updated `SkipReasonAwaitingPosting`, `FormatPartialChargesSkipReason`/`IsPartialChargesSkipReason`), `internal/application/sync/claims.go`, and `docs/deduplication-safety.md`.

**Verification:**
- New regression tests failed before the fix and pass after it; `go test ./... -race`, `go vet ./...`, and `go build -o itemize ./cmd/itemize/` pass.

---

### 2026-12-08: Amazon subset discovery stole unrelated orders' charges, ignored `nonBankAmount`/asymmetric dates, leaked pending `usedTxnIDs`, and ignored single-charge dates

**Description:**
Investigating two 6-day-old multi-shipment Amazon orders (`112-4358006-2805839` and `112-9102277-9319441`) uncovered several matching and state-tracking bugs:
1. For undercharged order `112-9102277-9319441` (`$209.79` total, `$132.43 + $38.15` charged, `$39.21` still unshipped), running `-order-id 112-9102277-9319441` caused Monarch-side discovery (`FindSubsetByTotalIncluding`) to drop Amazon's known `$38.15` charge and falsely pair `$132.43` with two unrelated orders' charges (`$61.46` from `112-5274904-2567468` and `$15.89` from `112-7627499-2799460` = `$209.78`, within `$0.01`).
2. `FindSubsetByTotalIncluding` also searched for `order.GetTotal()` instead of `order.GetTotal() - nonBankAmount` on partial points/gift-card orders, and used a symmetric `±10d` date window that allowed pulling in transactions up to 10 days before the order was placed.
3. Both `AmazonHandler` and `WalmartHandler` mutated `usedTxnIDs[tx.ID] = true` before checking `hasPendingTransaction(matchedTxns)`, so skipped pending multi-charge orders leaked claims into `claims.owners` for the rest of the sync run.
4. `AmazonHandler.matchReportedCharges` only passed `GetFinalChargeDates()` for multi-charge orders (`len(bankCharges) > 1`), leaving single-charge Amazon orders that ship >5 days after the order date unmatched.
5. Multi-charge orders whose transactions were all matched in Monarch (only waiting for pending bank-feed rows to settle before consolidation) reported the generic `"payment pending"` skip reason, making them indistinguishable in `Stale Unmatched Orders` from orders Amazon had not charged yet.

**Test Case:**
- `TestFindSubsetByTotalIncludingAll_RequiresEveryReportedCharge` (`internal/domain/matcher/subset_test.go`)
- `TestFindSubsetByTotalIncluding_RejectsTransactionsTooFarBeforeOrderDate` (`internal/domain/matcher/subset_test.go`)
- `TestContainsAllAmounts_BipartiteMatching` (`internal/domain/matcher/subset_test.go`)
- `TestMatcher_FindMultipleMatchesWithDates_OneCentFloatPrecisionTolerance` (`internal/domain/matcher/multi_test.go`)
- `TestAmazonHandler_ProcessOrder_UnderchargeDiscoveryRequiresAllReportedCharges` (`internal/application/sync/handlers/amazon_test.go`)
- `TestAmazonHandler_ProcessOrder_DiscoveryRespectsNonBankAmount` (`internal/application/sync/handlers/amazon_test.go`)
- `TestAmazonHandler_ProcessOrder_DiscoveredPendingDoesNotLeakUsedTxnIDs` (`internal/application/sync/handlers/amazon_test.go`)
- `TestAmazonHandler_ProcessOrder_DoesNotConsolidatePendingMultiChargeTransactions` (`internal/application/sync/handlers/amazon_test.go`)
- `TestAmazonHandler_ProcessOrder_SingleChargeLateShipmentMatchesByChargeDate` (`internal/application/sync/handlers/amazon_test.go`)
- `TestWalmartHandler_ProcessOrder_MultiDelivery_DoesNotConsolidatePendingTransactions` (`internal/application/sync/handlers/walmart_test.go`)
- `TestWalmartHandler_ProcessOrder_MultiDelivery_AggregateFallbackPendingDoesNotLeakUsedTxnIDs` (`internal/application/sync/handlers/walmart_test.go`)
- `TestUnmatchedHelpers_RetryCommandAndSkipClassification` (`internal/application/sync/unmatched_test.go`)
- `TestBuildOrderReportFromHandlerResult_AllPaths` (`internal/application/sync/report_test.go`)
- `TestUnmatchedOrders_SQLite` / `TestUnmatchedOrders_MockRepository` (`internal/infrastructure/storage/unmatched_test.go`)

**Root Cause:**
- `FindSubsetByTotalIncluding` used `containsAnyAmount` (necessary for overcharge/exchange cases where an extra replacement charge is listed under the original order), which was too loose for undercharge discovery where every reported charge belongs to the order.
- `findSubset` used `math.Abs(days) > 10` instead of an asymmetric window (`[-2d, +10d]`) and `AmazonHandler` ignored `validation.ExpectedSum` during discovery and passed `order` (full order total) to `ConsolidateTransactions`.
- `usedTxnIDs` was populated prior to the `hasPendingTransaction` early return in `amazon.go` and `walmart_multi_delivery.go`.
- `matchReportedCharges` branched on `len(bankCharges) == 1` to call `FindMatch`, bypassing `FindMultipleMatchesWithDates` and `GetFinalChargeDates()`; `validateMultiMatchSum` omitted floating-point `epsilon` when comparing against `AmountTolerance`.
- `RecordUnmatchedOrder` retained obsolete `match_diagnostics_json` across reason transitions via `COALESCE`.

**Fix Applied:**
- Added `Matcher.FindSubsetByTotalIncludingAll` (`internal/domain/matcher/subset.go`) using polynomial-time augmenting-path bipartite matching to enforce 1-to-1 matching of every reported charge (with multiplicity), and tightened the subset discovery date window to `[-2d, +10d]` around `orderDate`.
- Updated `AmazonHandler` (`internal/application/sync/handlers/amazon.go`) to use `FindSubsetByTotalIncludingAll` on undercharges, preserve `FindSubsetByTotalIncluding` on overcharges/exchanges, skip Monarch-side subset discovery whenever `nonBankAmount > 0` (since `GetNonBankAmount` cannot distinguish payment reductions from non-reducing promotional/rewards entries while charges are still incomplete), pass the matched bank-charge sum to `ConsolidateTransactions`, and defer `usedTxnIDs` claiming until after the `hasPendingTransaction` check.
- Updated `AmazonHandler.matchReportedCharges` to use `FindMultipleMatchesWithDates` when a single charge has a known `GetFinalChargeDates()` entry, and added floating-point `epsilon` to `Matcher.validateMultiMatchSum` (`internal/domain/matcher/multi.go`).
- Updated `WalmartHandler` (`internal/application/sync/handlers/walmart_multi_delivery.go`) to defer `usedTxnIDs` claiming until after `hasPendingTransaction` checks.
- Added `handlers.SkipReasonAwaitingPosting` (`"waiting for pending charges to post"`) for pending multi-charge consolidation waits, wired it into `IsUnmatchedSkipReason` (`internal/application/sync/unmatched.go`) and `buildOrderReportAt` (`internal/application/sync/report.go`), and updated `RecordUnmatchedOrder` (`internal/infrastructure/storage/unmatched.go` and `mock.go`) to clear obsolete diagnostics when an unmatched order's reason changes.

**Verification:**
- All new regression tests failed before the fix and pass after it; `go test ./... -race`, `go vet ./...`, `golangci-lint run`, and `go build ./cmd/itemize/` pass.

---

### 2026-12-08: Split-fulfillment Walmart orders logged false duplicate warnings and could slip past the `IsActive` guard

**Description:**
Walmart's `PurchaseHistoryV2` endpoint returns one `orderGroups` entry per fulfillment group (for example, an order with both store delivery and shipped items appears as two entries sharing `orderId` with distinct `groupId` values). `Provider.FetchOrders` logged `[WARN] duplicate order summary returned by Walmart; using first occurrence` on every sync for split-fulfillment orders and kept only the first entry's `IsActive` flag. If a delivered (`isActive: false`) group appeared before a still-preparing (`isActive: true`) group for the same order, itemize would fetch and process the order while only the delivered group had a settled charge in `getOrderLedger`—causing `WalmartHandler` to treat the smaller partial charge as a gift-card split across all items and record the order as processed before later shipments charged.

**Test Case:**
- `TestProvider_FetchOrders_MultiGroupSplitOrder_ActiveThenInactive_NoWarn` (`internal/adapters/providers/walmart/provider_test.go`)
- `TestProvider_FetchOrders_MultiGroupSplitOrder_InactiveThenActive_SkipsOrder` (`internal/adapters/providers/walmart/provider_test.go`)
- `TestProvider_FetchOrders_MultiGroupSplitOrder_AllInactive_FetchesOnceAndCountsOnceAgainstMax` (`internal/adapters/providers/walmart/provider_test.go`)
- `TestProvider_FetchOrders_DuplicateSameGroupID_WarnsAndMergesActive` (`internal/adapters/providers/walmart/provider_test.go`)
- `TestProvider_FetchOrders_MixedDistinctAndRepeatedGroupIDs_WarnsOnRepeatedGroup` (`internal/adapters/providers/walmart/provider_test.go`)
- `TestProvider_FetchOrders_BlankGroupIDDuplicatesAndBackfill` (`internal/adapters/providers/walmart/provider_test.go`)
- `TestProvider_FetchOrders_ConflictingInStoreFlag_Warns` (`internal/adapters/providers/walmart/provider_test.go`)
- `TestProvider_FetchOrders_EmptyOrderID_SkippedWithWarn` (`internal/adapters/providers/walmart/provider_test.go`)

**Root Cause:**
`dedupeOrderSummariesByID` in `internal/adapters/providers/walmart/provider.go` collapsed entries solely by `OrderID`, discarded all subsequent entries (including their `IsActive` state and non-empty `GroupID`), and logged every repeated `OrderID` as a `WARN` duplicate regardless of `GroupID`. Live verification against `getOrder` and `getOrderLedger` confirmed that `GetOrderWithGroup` returns all fulfillment groups and the full order total regardless of which `groupId` is passed, while `getOrderLedger` only includes settled charges for shipped/delivered groups.

**Fix Applied:**
- Replaced `dedupeOrderSummariesByID` with `collapseOrderSummaries` in `internal/adapters/providers/walmart/provider.go`:
  - Preserves first-seen order for deterministic `-max` truncation and skips blank `OrderID` entries with `WARN`.
  - Merges `IsActive` across all entries for the same `OrderID` (`existing || next`) so any active fulfillment group defers the entire order regardless of response ordering.
  - Tracks seen `GroupID`s per `OrderID`: distinct non-empty `GroupID`s collapse at `DEBUG` as normal multi-group orders; repeated or blank `GroupID`s emit `WARN` (backfilling a non-empty `GroupID` when the first entry was blank); conflicting `IN_STORE` flags emit `WARN`.

**Remaining Limits:**
- `FetchOrders` still queries a single page of `PurchaseHistoryV2` with `walmart-client-go`'s default `Limit: 10` `orderGroups` and does not follow `NextPageCursor`; multi-group orders consume multiple slots out of 10, and a split order straddling the page boundary will not see its second group.

**Verification:**
- All new regression tests failed before the fix and pass after it (`internal/adapters/providers/walmart` coverage 85.1%); `go vet ./...`, `gofmt`, `go build ./...`, and `go test ./... -race` pass.

---

### 2026-12-08: Legacy `~/.amazon-go/cookies.json` collided with `cookies-default.json` as a duplicate `Amazon (default)` target

**Description:**
When both `~/.amazon-go/cookies.json` (unnamed legacy default) and `~/.amazon-go/cookies-default.json` (created via `itemize amazon setup -account default`) existed on disk, `itemize sync` and `itemize doctor` ran both targets under the identical display name `Amazon (default)`. This made an expired legacy cookie file followed by a working `cookies-default.json` look like a mysterious failed attempt and automatic retry of the same account.

**Test Case:**
- `TestResolve_AmazonDuplicateDefaultLabel` (`internal/application/targets/targets_test.go`)
- `TestRun_AmazonLegacyCookiesShadowsDefault` (`internal/application/doctor/doctor_test.go`)
- `TestRunOwnersList` (`internal/cli/owners_test.go`)

**Root Cause:**
`ListAllAmazonAccounts` discovers both `""` (`cookies.json`) and `"default"` (`cookies-default.json`), and `FormatDisplayName` mapped both to `"Amazon (default)"`. `itemize doctor` also did not warn when both default cookie files existed simultaneously.

**Fix Applied:**
- In `targets.Resolve`, when both `""` and `"default"` are present for Amazon (without a custom `cookie_file`), the unnamed legacy target is labeled `Amazon (cookies.json)` so it is visually distinct from `Amazon (default)`.
- In `doctor.Run`, when both configured default Amazon cookie files exist, the legacy `cookies.json` check appends `legacy ~/.amazon-go/cookies.json duplicates cookies-default.json`, upgrades an `ok` status to `warn`, and points `Fix` directly to `remove stale ~/.amazon-go/cookies.json`.
- In `collectOwnerTargets` (`internal/cli/owners.go`), format the deduplicated owner row display name from `cfgAcct` so `itemize owners` still shows `Amazon (default)` for `amazon:default`.

**Verification:**
- All three tests failed before the fix and pass after it; `go vet ./...` and `go test ./... -race` pass.

---

### 2026-12-08: Costco `"VI Acct #"` and other abbreviated card tenders logged as unrecognized

**Description:**
Costco receipts with abbreviated card tender labels such as `"VI Acct #"` (Visa Account, commonly emitted on fuel and warehouse receipts) were classified as `tenderUnknown`. On single-tender receipts this produced false-positive `unrecognized Costco receipt tender` warnings; on mixed-tender receipts combining `"VI Acct #"` with a non-card tender (such as Executive Rebate, Shop Card, or Cash) it left `cardTotal == 0` and fell back to the full receipt total instead of pro-rating to the card charge.

**Test Case:**
- `TestConvertReceipt_AbbreviatedCardTenders` (`internal/adapters/providers/costco/provider_test.go`)
- `TestFormatTenderLabel` (`internal/adapters/providers/costco/provider_test.go`)

**Root Cause:**
`classifyTender` in `internal/adapters/providers/costco/provider.go` only matched spelled-out card network names (`VISA`, `MASTERCARD`, `DEBIT`, `DISCOVER`, `AMEX`, `AMERICAN EXPRESS`), missing abbreviated POS labels like `"VI Acct #"`. Additionally, `formatTenderLabel` omitted `TenderTypeCode` and `TenderSubTypeCode` when logging unrecognized tenders.

**Fix Applied:**
- Added `hasAbbreviatedCardLabel` in `internal/adapters/providers/costco/provider.go` to classify standalone or account/card/credit/numeric-qualified 2-letter card network prefixes (`VI`, `MC`, `AX`, `DS`, `DB`) as `tenderBankCard` after checking `nonCardTerms`, avoiding substring false positives on unrelated words.
- Updated `formatTenderLabel` to append `TenderTypeCode` / `TenderSubTypeCode` when present so future unrecognized tenders include all identifying Costco fields in warning logs.

**Verification:**
- New regression tests failed before the fix and pass after it; `go vet ./...`, `gofmt -s -l`, and `go test -race ./...` pass.

---

### 2026-12-07: An order could take a Monarch transaction that another order owned

**Description:**
With two orders of the same amount within 5 days, one order's category and notes could overwrite the other's transaction, for every provider:
- A new order whose transaction had not posted took the transaction of a synced order, or the posted transaction that replaced its pending one under a new ID.
- After `itemize undo` or a `-force` re-match, the transaction an order had given up stayed reserved and blocked its rightful order.
- When a pending transaction disappeared without a redirect, its order could take the posted transaction of another order, or one with the opposite sign. The other order was then stuck.
- `itemize undo` changed a transaction that had come to belong to another order.
- `itemize sync -force` could not re-match orders from a retailer's second or later account.

**Test Case:**
- `TestClaims_*` and `TestFindPostedReplacement_ComparesSignedAmounts` (`internal/application/sync/claims_test.go`)
- `TestPrepareClaims_ReservesEveryOtherOrdersCharges` (`internal/application/sync/order_filter_test.go`)
- `TestTransactionClaims` and `TestMigration_MarksOutOfDateOrderTransactions` (`internal/infrastructure/storage/claims_test.go`)

**Root Cause:**
- `reserveClaimedTransactions` released the transactions of every fetched order, and orders were matched one by one in the provider's order, usually newest first. An older order reserved its transaction too late.
- Claims were a plain set of transaction IDs. Releasing one order's claim also released any other order's claim on the same ID.
- `order_transactions` rows were only ever added, so out-of-date ones still counted.

**Fix Applied:**
- `order_transactions` has a `superseded_at` column, set on undo, on a re-match, and when a pending transaction posts under a new ID. Migration 16 also sets it on existing rows that are out of date.
- `TransactionClaims` (`internal/application/sync/claims.go`) tracks owners by order. Before any order is matched, it finds the current transaction of every fetched synced order and of the retailer's other recent orders that may have had a pending one, across accounts. Lookups by ID come first; transactions that are gone then look for a replacement near their own date among those nobody owns. A replacement that is as close or closer to the date of an unsynced order is left alone, even with `-force`, unless the unsynced orders can match without it. `docs/deduplication-safety.md` lists the limits.
- If Monarch cannot be read, or no single replacement can be chosen yet, the possible replacements are kept from other orders. The sync names the order that keeps them, even if it was not fetched.
- `-force` releases only the transactions of the order being matched. It does not restore the one it leaves behind; the sync logs a warning, and `itemize undo` restores both if it has a snapshot of the earlier one. Otherwise correct that one in Monarch.
- `itemize undo` leaves transactions that another order owns unchanged (`owned_by_other_order`).
- `itemize undo` also removes the order's resolved entry in `unmatched_orders`, so the order can be listed and dismissed as unmatched again. Migration 16 does the same for orders undone earlier.

**Behavior Change:**
- Orders that cannot be resolved are listed with the reason and, unless the sync only has to try again or wait, the command that fixes them. This includes orders for which an earlier version recorded the same transaction twice.
- When several posted transactions could replace a pending one, those with the notes that the sync wrote come first. Among them, or if there are none, the one closest to the pending transaction's date is used (the order date if that is unknown). Before, the order stayed pending. A tie is still left alone, and so is a transaction that fits a new order as well or better.
- `-force` no longer swaps two orders that hold each other's transactions. Undo both, then sync again.

**Follow-up from review (same pull request):**
- `-force` matched an order again when its transaction could not be read, so it could take another order's charge. Such an order now waits for the next sync (`TestClaims_ForceDoesNotRematchOrderWhoseLookupFailed`).
- When two orders' pending transactions redirected to one posted transaction, whichever was looked up first took it. Neither does now; the sync names both (`TestClaims_TwoRedirectsToOnePostedTransactionBlockBoth`). Undoing one of them leaves the posted transaction unchanged, since it may be the other's (`TestClaims_UndoLeavesPostedTransactionSharedByRedirects`).
- Undo checked other orders' pending transactions only when its own had been redirected, and only those of provisional orders. It now also checks when its transaction kept its ID, and includes synced orders' secondary transactions such as a pending refund credit (`TestClaims_UndoLeavesUnchangedTransactionAnotherPendingPostedAs`, `TestClaims_UndoLeavesPostedTransactionASecondaryClaimRedirectsTo`).
- A later account reconciled an order with the transaction as an earlier account had read it, so a changed amount went unnoticed. It is read again first (`TestClaims_LaterAccountUsesFreshTransaction`).
- A Walmart refund credit that the handler would match did not count as an unsynced order's expected transaction, so an older order could take it as its replacement (`TestChargesOf_IncludesWalmartRefundCredit`).
- The recovery for a contested order named `-order-id`, which Walmart lacks and Costco supports only for warehouse receipts. For those it now names a `-days` sync (`TestUnresolvedReason_RematchCommandFitsProvider`).

**Commit:** Included in the pull request for this fix.

---

### 2026-12-07: Review fixes for Home Depot refunds: a hidden fetch failure, overwritten splits, and an unflagged recovered order

**Description:**
- If every Home Depot purchase failed to load but one refund loaded, the sync reported success.
- When a pending transaction vanished, a posted transaction of the same amount and date was adopted even if it already had other splits, and its splits were replaced by the order's. Those splits could be the user's or another order's.
- A recovered split was recorded as synced even if its review flag, owner or tags could not be written. Later syncs then skipped it, so the order was never flagged.

**Test Case:**
- `TestProvider_RefundDoesNotHideFailedPurchases` (`internal/adapters/providers/homedepot/refund_test.go`)
- `TestProcessOrder_PostedFallbackWithOtherSplitsMakesNoWrite` (`internal/application/sync/reconciliation_test.go`)
- `TestRun_RecoveryMetadataFailureIsRetried` (`internal/application/sync/split_recovery_test.go`)

**Root Cause:**
- `FetchOrders` decided that every order failed from `len(orders) == 0`, and refunds count as orders.
- `findPostedReplacement` skips split children but not split parents, and reconciliation replays the cached state onto whatever it returns.
- `ensureReconciledMetadata` only logged its write failures.

**Fix Applied:**
- `FetchOrders` returns an error when orders were skipped and no purchase was fetched, whatever the refunds did.
- A replacement found by amount and date that already has splits is used only if they are the order's own. Otherwise the order stays provisional, nothing is written, and the transaction stays free for other orders.
- `ensureReconciledMetadata` returns its failures. Recovery stops before saving the record when one occurs, so the next sync recovers the order again (it never rewrites splits). Reconciliation of recorded orders still only logs them, as before. A split child that no longer exists is still skipped, not a failure.

**Verification:**
- The three tests failed before the fix and pass after it; `go vet ./...` and `go test ./... -race` pass.

---

### 2026-12-07: `-provider "Home Depot"` hid orders, and Home Depot fetch panicked without a client

**Description:**
`itemize status -provider "Home Depot"` showed the latest run but no pending, provisional, or failed orders, and `itemize history -provider "Home Depot"` showed no orders. Separately, `FetchOrders` on a Home Depot provider with no client panicked instead of returning an error.

**Test Case:**
- `TestProviderFilter_HomeDepotDisplayNameFindsOrders` (`internal/cli/status_test.go`)
- `TestProvider_FetchOrders_NilClient` (`internal/adapters/providers/homedepot/provider_test.go`)

**Root Cause:**
- Runs are stored under the display name (`Home Depot`) and orders under the key (`homedepot`). Only the run filter normalized the `-provider` value.
- `GetOrderDetails` and `HealthCheck` checked for a nil client; `FetchOrders` did not.

**Fix Applied:**
- The order filters in `status` and `history` now use the same `providerKey` normalization as the run filter. An empty value still means no filter.
- `FetchOrders` returns "home depot client not initialized" when there is no client.

**Verification:**
- Both tests failed before the fix and pass after it; `go vet ./...` and `go test ./... -race` pass.

---

### 2026-12-07: A split could not be finished or undone after an interrupted sync

**Description:**
If Monarch applied an order's splits but the sync stopped before it recorded the order, `itemize undo` rejected the order. The next sync did not recognize its own splits: it skipped the order, reported no matching transaction, or split another transaction of the same amount.

**Test Case:**
- `internal/application/sync/split_recovery_test.go`

**Root Cause:**
Only a saved order record linked an order to its splits. The split request that itemize logs before each write was never read back.

**Fix Applied:**
Before matching an unrecorded order, sync looks for a split it started for that order and reads the transaction from Monarch. If the amounts, categories and notes are the ones itemize sent, it records the order without categorizing or splitting again, and undo works from then on. If they differ, the splits are treated as yours and the order is skipped. If Monarch cannot be read, the order fails and the next sync tries again. A dry run, too, counts a recovered transaction as that order's, so no other order recovers it in the same run (`TestRun_DryRunRecoveryClaimsSkippedTransaction`).

**Behavior Change:**
If the sync stopped before it logged whether the order needs review, the recovered order is marked for review (unless `review_low_confidence` is off).

**Remaining Limits:**
- Undo works only after another sync has recovered the order, so the order must be within that sync's `-days` window. `-force` skips recovery.
- If the recovered transaction is still pending and you edit its splits before it posts, the next sync after it posts restores itemize's splits, as for any pending order.
- An order waits for a later sync if another order reserved its transaction in the same run. With several accounts of one retailer, `itemize sync` can repeat this every time. If the other order's match was never saved (a dry run, or a match whose record failed to save), sync the order's account on its own with the provider's command and `-account`. If the other order recorded the transaction, that does not help: recovery and matching both leave a recorded transaction alone. Check in Monarch which order the transaction belongs to; if it is not the other order's, `itemize undo` that order, then sync again.
- Amazon and Walmart orders are not recovered, because they can span several transactions.
- An order whose splits differ is skipped on every sync, even if the first match was wrong and its real transaction posts later. Categorize or split that transaction by hand in Monarch. `-force` is not a reliable way out: it picks the closest date, which can be the same transaction again. If it does move the order, undo also restores the first transaction and removes your splits from it.
- Splits you made yourself count as itemize's if their amounts, categories and notes are all the same as in a request that itemize logged but never completed. Monarch does not say who made a split.
- Nothing can be recovered if the local database could not log the split request.

---

### 2026-12-07: A vanished pending transaction could be replaced by the wrong one

**Description:**
When a pending transaction disappeared from Monarch, itemize looked for a posted transaction of the same size to replace it. It accepted one with the opposite sign (a charge for a refund) and one that was already reserved for another order, then wrote the order's category and notes to it. All providers were affected.

**Test Case:**
- `TestFindPostedReplacement_SkipsOppositeSignAndUsed` (`internal/application/sync/refund_order_test.go`)

**Root Cause:**
`matchesRecordedAmount` compared absolute amounts, and `findPostedReplacement` ignored transactions already in use.

**Fix Applied:**
Replacement matching compares signed amounts and never picks a transaction in use. If a used and an unused transaction both fit, the order stays pending unless its notes identify the unused one. It can stay pending until you handle it by hand.

**Remaining Limit:**
A synced order that is fetched in the same run but processed later is not reserved yet, so its transaction can still be taken by another order of the same amount.

---

### 2026-12-07: A retry could replace the original values that undo restores

**Description:**
If a run changed a Monarch transaction but stopped before it recorded the order (for example, Walmart charges were merged and categorization then failed), the next run matched the same transaction again and saved its current category and notes as the original ones. Those were itemize's own values, so `itemize undo` could no longer restore yours. All providers were affected.

**Test Case:**
- `TestSaveTransactionSnapshot_KeepsBaselineOnceWriteStarted` (`internal/infrastructure/storage/snapshot_test.go`)
- `TestSaveTransactionSnapshot_KeptBaselineBecomesConsolidated` (`internal/infrastructure/storage/snapshot_test.go`)
- `TestRun_RetryKeepsOriginalSnapshot` (`internal/application/sync/refund_order_test.go`)
- `TestConsolidator_RetryKeepsSnapshotFromBeforeMerge` (`internal/application/sync/consolidator_test.go`)

**Root Cause:**
`SaveTransactionSnapshot` refreshed any snapshot whose order was not recorded as synced, assuming that the earlier run had changed nothing.

**Fix Applied:**
itemize logs each category, notes, amount or split update before it starts, now also when it merges charges. If the run that took the snapshot started a write to that transaction, the snapshot is kept. If it did not, the snapshot is refreshed as before.

**Behavior Change:**
The snapshot is also kept when the write failed, because a failed request may still have taken effect. If you edit the transaction between the failed run and the retry, undo restores the values from before the failed run.

**Remaining Limit:**
If the local database cannot log the update either, the retry still refreshes the snapshot.

---

### 2026-12-07: Monarch was updated even when the undo snapshot could not be saved

**Description:**
Before changing a transaction, itemize saves its original category, notes and tags so that `itemize undo` can restore them. If saving failed, itemize logged a warning and changed the transaction anyway, so undo could not restore it.

**Test Case:**
- `TestApply_SnapshotFailure` (`internal/application/sync/handlers/monarch_sync_test.go`)
- `TestApplyCachedState_SnapshotFailureStopsWrite` (`internal/application/sync/refund_order_test.go`)

**Root Cause:**
`ApplySingleTransaction` and `ApplySplitTransaction` treated a snapshot error as a warning.

**Fix Applied:**
For Costco, Target and Home Depot, both return the error before writing to Monarch. The order is reported as failed and retried on the next sync (after `-force` on an order that was already synced, use `-force` again). The same applies, for every provider, when a synced order is reapplied to its posted transaction.

**Remaining Limit:**
New Amazon and Walmart orders still log a warning and continue. Their charges may already have been consolidated, and stopping then would leave the order half done.

---

### 2026-12-07: Home Depot in-store items had a price of $0

**Description:**
Every line on a Home Depot Pro in-store receipt was read with a unit price and total of $0. A receipt with items in several categories put the whole charge in one category and $0 in the others. Receipts with a single category were not affected.

**Test Case:**
- `TestGetOrder_ParsesInstoreReceiptPrices` (homedepot-go, `pro_accounts_test.go`)
- `TestProvider_InstoreExchangePurchaseIsSkipped` (`internal/adapters/providers/homedepot/refund_test.go`)

**Root Cause:**
In-store receipts price lines with `netUnitPrice` and `pretaxTotal`. homedepot-go read only `unitPrice` and `totalPrice`, which those receipts omit.

**Fix Applied:**
- homedepot-go falls back to `netUnitPrice` and `pretaxTotal` when `unitPrice` and `totalPrice` are absent.
- With real prices, returned lines on an exchange receipt are negative, which the splitter cannot represent. The provider skips those receipts with a warning.

**Behavior Change:**
In-store receipts already synced keep their old splits. To redo one, run `itemize undo <id>`, then `itemize homedepot -order-id <id> -days N`, with N large enough to reach the Monarch transaction (the default is 14).

**Verification:**
- The homedepot-go test failed with prices of 0 before the fix and passes after it.
- A live dry run over two years of Pro history (online orders, in-store receipts, and returns) wrote nothing to Monarch; every proposed amount added up to its transaction.

---

### 2026-12-06: Legacy LLM cache rows printed `[cache:llm, ?0.00]` and stayed stuck in review forever

**Description:**
After migration `00015_add_cache_confidence.go` added a nullable `confidence` column to `item_category_cache`, pre-existing `source='llm'` cache entries (such as `WHOLE MILK`, `GREEK YOGURT`, and `REGULAR GAS`) had `confidence = NULL`. During sync, those rows printed `[cache:llm, ?0.00]` right next to the item's dollar price (looking like a broken `$0.00` price or `0%` confidence), triggered Monarch `NeedsReview = true`, and never self-healed because cache hits bypassed the LLM.

**Test Case:**
- `TestCategorizer_RescoresLegacyUnscoredLLMCacheEntries` (`internal/domain/categorizer/categorizer_test.go`)
- `TestStorageCache_PreservesProvenanceAndConfidence` (`internal/adapters/clients/cache_test.go`)
- `TestRenderOrderReport_DryRunAndLiveDensityAndLowConfidence` & `TestRenderAndSummary_UnassignedNeedsReviewAndCustomThreshold` (`internal/cli/output_test.go`)

**Root Cause:**
`cachedItemCategorization` in `internal/domain/categorizer/categorizer.go` collapsed missing confidence (`HasConfidence == false`) into `Confidence = 0` and treated the legacy row as a permanent cache hit, and `formatItemLine` in `internal/cli/output.go` rendered low-confidence badges as `[cache:llm, ?%.2f]`.

**Fix Applied:**
- Automatically re-score legacy `source='llm'` cache rows with `HasConfidence == false` once via the configured LLM backend (excluding `nil` and `rules-only` backends) in `internal/domain/categorizer/categorizer.go`, writing the real confidence back into `item_category_cache` while never overwriting `user`/`learned` entries or re-scoring genuine `0.0` confidence entries. Falls back to the cached category if the LLM backend errors on an all-cached batch.
- Tracked `ConfidenceUnknown` on `ItemCategorization` and `sync.ItemReport` (and guarded `StorageCache.GetEntry` against `NaN`/`Inf` values) so fallback offline/`rules-only` legacy rows are explicitly distinguished from scored `0.0`.
- Updated CLI review badges in `internal/cli/output.go` from cryptic `[llm, ?0.62]` / `[cache:llm, ?0.00]` to `[llm, review · 62%]` / `[cache:llm, review · 51%]`, omitting the percentage (`[cache:llm, review]`) when confidence is unknown.

**Verification:**
- New TDD tests failed before the fix and pass under `go test ./... -race` and `go vet ./...`.

---

### 2026-12-06: Stale-job cleanup released a provider lock its worker still held

**Description:**
`SyncService.MarkStaleJobsAsFailed` cancelled a stale job and released its provider lock at once, while the worker (`runSyncJob`) was still running and released the lock again on exit. With no replacement job, the second release was `fatal error: sync: unlock of unlocked mutex`, which kills `itemize serve`. With a replacement job, the provider could have two syncs racing on Monarch transactions, and the old worker's exit released the replacement's lock. Separately, a worker that finished after its job was marked stale or cancelled overwrote that status, for example from `failed` to `completed`. Every provider was affected.

**Test Case:**
- `TestSyncService_MarkStaleJobsAsFailed_KeepsProviderLockedUntilWorkerExits` (`internal/application/service/sync_service_test.go`)
- `TestSyncService_MarkStaleJobsAsFailed_WorkerExitDoesNotDoubleUnlock` (`internal/application/service/sync_service_test.go`)
- `TestSyncService_LateWorkerUpdatesDoNotOverwriteTerminalStatus` (`internal/application/service/sync_service_test.go`)
- `TestSyncService_CleanupOldJobs_KeepsEndedJobUntilWorkerExits` (`internal/application/service/sync_service_test.go`)

**Root Cause:**
- The stale check and the worker both released the same mutex, with no record of which job held it. The `TryLock` guard in `releaseProviderLockUnsafe` did not check ownership either.
- Worker updates (`updateJobStatus`, `updateJobProgress`, `completeJob`, `failJob`) did not check whether the job had already ended.
- The existing stale-job test built a job by hand with no worker, so the second release never ran.

**Fix Applied:**
- Removed `releaseProviderLockUnsafe`. Only `runSyncJob` releases the provider lock, when the worker exits.
- Worker updates now leave completed, failed, and cancelled jobs unchanged.
- `CleanupOldJobs` keeps an ended job until its worker exits, so the job holding a provider lock stays in the API's job list past the 24-hour retention. It is listed with its ended status (failed or cancelled), not as active.
- `TestSyncService_MarkStaleJobsAsFailed_MarksStaleJobs` now runs against a real worker.

**Behavior Change:**
A stale worker that ignores cancellation and never returns keeps its provider locked until the server restarts. New syncs for that provider are rejected with "sync already running" instead of running alongside it.

**Verification:**
- Before the fix, the replacement sync was accepted, the worker's exit aborted the test binary with the fatal error, late updates changed ended jobs, and cleanup removed a job whose worker was still running. All four tests pass after it; `go vet ./...` and `go test -p 1 -race ./...` pass.

---

### 2026-12-06: OpenRouter chat completions timed out at 30s on large receipts

**Description:**
Live functional testing of `v0.23.0` on a 28-item Costco warehouse receipt (`21134300804302612051702`, `$385.48`) against `openrouter/free` failed on all 3 retry attempts with `failed to read response: context deadline exceeded (Client.Timeout or context cancellation while reading body)`. OpenRouter accepted the request and deducted daily free-tier quota, but generating/streaming the full JSON completion for a large receipt exceeded 30s.

**Test Case:**
- `TestClient_DefaultTimeoutsAndCustomHTTPClient` (`internal/adapters/clients/openrouter/client_test.go`)

**Root Cause:**
`NewClientWithOptions` in `internal/adapters/clients/openrouter/client.go` created a single `30 * time.Second` `http.Client` and shared it for both `GET /api/v1/key` checks and `openaiClient.CreateChatCompletion` inference calls, whereas other inference backends (`openai/siwc.go`, `claudecli`) allow `120 * time.Second` for completion responses.

**Fix Applied:**
- Split the default OpenRouter client timeouts into `defaultKeyCheckTimeout` (`30 * time.Second` for `CheckKey`/`HealthCheck`) and `defaultChatTimeout` (`120 * time.Second` for `CreateChatCompletion`) via dedicated `httpClient` and `chatHTTPClient` instances in `internal/adapters/clients/openrouter/client.go`.
- Preserved caller-supplied `ClientOptions.HTTPClient` timeouts for both clients when provided.

**Verification:**
- `TestClient_DefaultTimeoutsAndCustomHTTPClient` failed before the fix and passes under `go test -race ./...`; `go vet ./...` and `go test -race -p 2 ./...` pass.

---

### 2026-12-05: Monarch transaction fetch stopped at 500, leaving older orders unmatched

**Description:**
`fetchMonarchTransactions` in `internal/application/sync/fetch.go` requested one page of 500 transactions for the lookback window (plus a 7-day buffer) and ignored `HasMore`. On a busy account (about 20 transactions a day) a 60-day sync returned exactly 500 transactions and dropped everything older, so orders from the start of the window reported "no matching transaction found" even though their charges were in Monarch. Every provider was affected.

**Test Case:**
- `TestOrchestrator_FetchMonarchTransactions_FetchesAllPages` (`internal/application/sync/fetch_paging_test.go`)
- `TestOrchestrator_FetchMonarchTransactions_SinglePageMakesOneCall` (`internal/application/sync/fetch_paging_test.go`)
- `TestOrchestrator_FetchMonarchTransactions_DeduplicatesAcrossPages` (`internal/application/sync/fetch_paging_test.go`)

**Root Cause:**
The query used `Limit(500).Execute(ctx)` once; the returned `TransactionList.HasMore` was never checked.

**Fix Applied:**
- Added `queryAllMonarchTransactions`, which follows offset pagination (500 per page) until `HasMore` is false or a page comes back empty, bounded at 100 pages with a warning if the bound is hit.
- De-duplicated transactions by ID across pages, since offsets can shift when a transaction posts mid-fetch (a repeated row would let the subset matcher count one charge twice).

**Verification:**
- Found in a live 60-day Home Depot dry-run: the fetch logged `total=500` and three orders were unmatched; their charges appeared once all pages were fetched. The new tests failed before the fix (500 of 1,201 returned) and pass after it; `go vet` and `go test -race ./...` pass.

---

### 2026-12-05: Home Depot returned lines priced at $0 and cancelled Pro orders reported as unmatched

**Description:**
A live dry-run against a Home Depot Pro account showed two problems in the Home Depot provider (eshaffer321/itemize#194):
- A fully returned order's line items were priced at $0.00. The API moves a returned line's charge from `totalPrice` to `returnedTotalPrice`, so a multi-item returned order would split its original charge across zero amounts.
- A cancelled order appeared as a stale "no matching transaction" warning. Pro order history leaves `orderStatus` empty and reports the cancelled order's total as 0; only the detail's `statusDescription` says "Canceled".

**Test Case:**
- `TestOrderItem_ReturnedLine_UsesOriginalCharge`, `TestOrderItem_GetQuantity_PartialCancel`, `TestOrder_GetItems_DropsFullyCancelledLines`, `TestProvider_FetchOrders_SkipsOrdersCancelledInDetail`, `TestProvider_GetOrderDetails_RefusesUnchargedOrder`, `TestOrder_GetTotal_NoSummaryTotal_AddsBackReturns`, `TestProvider_FetchOrders_NegativeZeroTotalCancelled`, `TestProvider_GetOrderDetails_SkipsUnchargedDuplicate`, `TestProvider_FetchOrders_UnchargedDuplicateDoesNotHideChargedOrder`, `TestProvider_FetchOrders_PartiallyReturnedOrderClaimsID` (`internal/adapters/providers/homedepot/returns_test.go`)
- `TestGetOrder_ParsesReturnedLineFields` (homedepot-go `pro_accounts_test.go`)

**Root Cause:**
homedepot-go did not decode the `returned*` line fields, `OrderItem.GetPrice` used `totalPrice` alone, and cancellation was only detected from the order-history status. `PurchasedQuantity()` also subtracted `cancelledQuantity` from a `currentQuantity` that Pro accounts already report net of cancellations.

**Fix Applied:**
- homedepot-go decodes `returnedQuantity`, `returnedUnitPrice`, `returnedTotalPrice` and the order-level `returnTotal` (`github.com/keithah/homedepot-go` v0.2.0).
- `OrderItem.GetPrice` returns `totalPrice + returnedTotalPrice`; `GetQuantity` returns `orginalOrderedQuantity - cancelledQuantity` when present.
- `GetItems` drops fully cancelled lines.
- `FetchOrders` skips orders that are cancelled per their detail or have nothing charged; both it and `GetOrderDetails` keep looking for a charged summary with the same number.
- `-order-id` matches only an order's dedup ID. A secondary order number used to resolve to an order the orchestrator then filtered out without an error (`TestProvider_GetOrderDetails_ReturnedIDMatchesRequest`).
- Telemetry scrubbing redacts Home Depot order and receipt IDs (`TestScrubEvent_RedactsHomeDepotOrderIDs`).
- A partial return is detected without an order-history total (`TestProvider_PartiallyReturnedWithoutSummaryTotal`).
- A charged order whose details have no items is treated as a failed fetch, not recorded as processed (`TestProvider_ChargedOrderWithoutItemsIsAFailure`).
- `itemize status -provider homedepot` finds runs stored as "Home Depot" (`TestRunStatusCommand_HomeDepotFilterFindsRun`).
- For every provider, `401`, `403` and `456` count as auth failures only as standalone status codes, not as digits inside an order ID (`TestIsProviderAuthFailure_StatusCodesMatchOnlyStandalone`).
- Without an order-history total, `GetTotal` adds `returnTotal` back to the detail grand total, so a fully returned order is not mistaken for an uncharged one.

**Verification:**
- New tests failed before the fix and pass after it; `go test -race ./...` passes. Live dry-run: the cancelled order is skipped and the returned item is priced at its original charge.

---

### 2026-12-04: 100%-rebate and non-card Costco receipts fell back to full total and entered `itemize unmatched`

**Description:**
When a Costco receipt had `TenderArray` populated exclusively with known non-card tenders (e.g., Executive Rebate, 2% Reward, Costco Shop Card, Gift Card, Cash, or Check) so `cardTotal == 0`, `receiptChargeTotal` in `internal/adapters/providers/costco/provider.go` fell back to returning the full `receipt.Total` with `allocationRatio = 1.0`. Because no corresponding bank transaction exists in Monarch, these receipts failed to match and accumulated in `itemize unmatched`.

**Test Case:**
- `TestConvertReceipt_NonCardOnlyAndGuardrail` (`internal/adapters/providers/costco/provider_test.go`)
- `TestConvertReceipt_PartialRebateAndShopCard` (`internal/adapters/providers/costco/provider_test.go`)
- `TestProvider_FetchReceipts_SkipsNonCardReceipts` (`internal/adapters/providers/costco/provider_test.go`)
- `TestProvider_GetOrderDetails_NonCardReceipt` (`internal/adapters/providers/costco/provider_test.go`)

**Root Cause:**
`receiptChargeTotal` treated `cardTotal == 0` identically whether `TenderArray` was empty, contained unrecognized tenders, or contained only known non-card tenders (`CASH`, `CHANGE`, `REBATE`, `SHOP CARD`, `GIFT CARD`).

**Fix Applied:**
- Added three-way tender classification (`tenderBankCard`, `tenderNonCard`, `tenderUnknown`) in `internal/adapters/providers/costco/provider.go`, recognizing `CASH`, `CHANGE`, `REBATE`, `REWARD`, `CHECK`, `SHOP CARD`, and `GIFT CARD` as known non-card tenders.
- Marked receipts with `roundCurrency(cardTotal) == 0` and only known non-card positive tenders as `nonCardOnly` (`total = 0`, `ratio = 0`), skipping them in `fetchReceipts` and returning `ErrNonCardReceipt` in `GetOrderDetails`.
- Added a guardrail for unrecognized positive tenders (`tenderUnknown`): logs a warning with `receipt_id` and falls back to the full `receipt.Total` rather than silently dropping a potentially real card purchase.
- Introduced `costcoClient` interface on `Provider` so `fetchReceipts` and `GetOrderDetails` are unit-tested without live Costco credentials.

**Verification:**
- New regression tests failed before the fix and pass after it; `make check-fmt`, `go vet ./...`, `make lint`, `go test -race ./...`, and `go build` all pass.

---

### 2026-12-04: Decisions sentinel fallback, duplicate category names, mixed report label, and redirect/URL credential exposure

**Description:**
1. `openai.DecisionsClient` fell back to top probability categories even when `ExplicitReviewSentinel` (`"__itemize_needs_review__"`) was returned with `AllowExplicitReview=false`, and resolved ambiguous normalized category names to an arbitrary last match.
2. OpenAI HTTP redirect and URL validation allowed keyless HTTPS-to-HTTP downgrades, cross-origin redirects on credentialed requests, remote plain `http://` URLs with userinfo/query credentials, and raw invalid URLs in `Endpoint()` / `FormatEndpointForDisplay()` output.
3. `sync.buildSplitReports` inferred a single category name from `MonarchNotes` on notes-only orders that mixed assigned and unassigned items.

**Test Case:**
- `TestDecisionsClient_RejectsUnofferedSentinelAndAmbiguousNames` (`internal/adapters/clients/openai/decisions_test.go`)
- `TestNewClientWithBaseURL_CustomEndpointAndEmptyAPIKey` redirect/downgrade subtests (`internal/adapters/clients/openai/client_test.go`)
- `TestSelectLLM_CustomOpenAIBaseURLAndClaudeCLI` invalid/remote-HTTP subtests (`internal/adapters/clients/clients_test.go`) and `TestClient_EndpointAndCheckOffline` (`internal/adapters/clients/anthropic/client_test.go`)
- `TestBuildOrderReportAt_MixedAndAllUnassignedNotesOnlyLabel` (`internal/application/sync/report_test.go`)

**Fix Applied:**
- Gated `ExplicitReviewSentinel` probability fallback on `allowExplicitReview` and added `buildUniqueCategoryNameMap` so duplicate category names fail closed across full and shortlisted choice paths in `internal/adapters/clients/openai/decisions.go`.
- Rejected all HTTPS-to-HTTP downgrades, rejected cross-origin redirects on credentialed requests (`sameOrigin`), blocked remote `http://` URLs carrying userinfo/query parameters in `resolveOpenAIBaseURL`/`endpointURL`, and returned `"<invalid endpoint>"` from malformed `FormatEndpointForDisplay`/`anthropic.Client.Endpoint` inputs.
- Added `resolveUnassignedOrNotesCategoryName` in `internal/application/sync/report.go` to label mixed notes-only orders `"Mixed (unassigned items)"` and all-unassigned orders `"Unassigned"`.

**Verification:**
- Each new regression test failed before its fix and passes under `go test -race ./...`.

---

### 2026-12-04: Terminal 429 quota errors retried, mixed/unassigned splits emitted empty `CategoryID`, and `NeedsReview`/`SourceNone` dropped on reconciliation & review edits

**Description:**
1. `llmerr.APIError.IsRetryable()` treated every HTTP `429` as transient, causing terminal quota/billing/daily exhaustion responses (`insufficient_quota`, `credit_balance_exhausted`, `daily_limit_exceeded`) to sleep and retry unnecessarily.
2. `splitter.BuildSplitResult`, `CreateSplits`, and `GetSingleCategoryInfo` could emit `*monarch.TransactionSplit` entries with `CategoryID == ""` on mixed mapped+unassigned orders or format notes as `":\n..."` when all items were unassigned (`CategoryID == ""`).
3. `storage.OrderItem` and sync persistence/reconciliation (`recording.go`, `reconciliation.go`, `amazon_returns.go`) did not persist `NeedsReview` or `CacheSource`, did not mark `SourceNone` items `Unmapped`, and `recordCategorizations` fell back to `item.Category` as `CategoryID` when an item was unassigned under `SourceNone`.
4. Interactive review (`handlers/review.go` `applyReviewEdits` and `cli/review.go`) preserved stale `NeedsReview` flags after user edits, allowed `[a]pprove` when items still had `CategoryID == ""`, and rendered `$0`/blank amounts in `proposalSplits` for mixed/unassigned proposals.

**Test Case:**
- `TestIsRetryableStatus_AndAPIErrorIsRetryable/terminal_429_quota/billing/daily-limit_codes_are_not_retryable` (`internal/adapters/clients/llmerr/error_test.go`)
- `TestDoWithOptions_Terminal429NeverRetries` (`internal/adapters/clients/llmretry/retry_test.go`)
- `TestBuildSplitResult_UnassignedAndMixedSafety` (`internal/domain/splitter/build_test.go`) and `TestSplitter_CreateSplitsAndSingleInfo_UnassignedSafety` (`internal/domain/splitter/splitter_test.go`)
- `TestRecordCategorizations_SourceNoneAndEmptyCategoryPreserved` (`internal/application/sync/reconciliation_test.go`)
- `TestProcessAmazonReturnsGroupPreservesCacheSourceNeedsReviewAndThreshold` (`internal/application/sync/amazon_returns_test.go`)
- `TestTallyReportSources_UnassignedNeedsReviewAndCustomThreshold` (`internal/application/sync/report_test.go`)
- `TestApplyReviewEdits_ClearsNeedsReviewAndCacheSource` (`internal/application/sync/handlers/review_test.go`)
- `TestTerminalReviewer_UnassignedBlockedUntilEditedAndPreviewSplitsProportional` (`internal/cli/review_test.go`)

**Fix Applied:**
- Marked HTTP `429` with `insufficient_quota`, `credit_balance_exhausted`, or `daily_limit_exceeded` non-retryable in `llmerr.APIError.IsRetryable()`.
- Guarded `splitter.BuildSplitResult`, `CreateSplits`, and `GetSingleCategoryInfo` to never emit splits with empty `CategoryID`, falling back to grouped/unassigned notes (`"Unassigned:\n..."`) so handlers update notes-only with `NeedsReview=true`.
- Added `NeedsReview` and `CacheSource` to `storage.OrderItem`, preserved them across `recording.go`, `reconciliation.go`, and `amazon_returns.go`, and marked `SourceNone` items `Unmapped`.
- Cleared `NeedsReview`/`CacheSource` on interactive user edits, blocked `[a]pprove` while unassigned items remain, labeled `""` as `"(unassigned)"`, and computed proportional preview split totals in `proposalSplits`.

**Verification:**
- Each regression test failed before its fix and passes under `go test -race ./...` after the fix.

---

### 2026-12-04: Cached unconfirmed LLM guesses masked low confidence as `1.0` on repeat purchases

**Description:**
`Categorizer.CategorizeItems` persisted every valid LLM category assignment to cache without recording its confidence score, and hardcoded `Confidence: 1.0` and `Source: "cache"` on every subsequent cache hit. Meanwhile, `HasLowConfidenceLLM`, `hasLowConfidenceLLMItem`, `tallyReportSources`, and `formatItemLine` only inspected `Source == "llm"`. As a result, an unconfirmed low-confidence LLM guess (< 0.75) cached on its first encounter silently appeared as a fully confident (`1.0`) hit on repeat purchases and bypassed Monarch `NeedsReview`, `-review-low` interactive prompts, and CLI low-confidence callouts.

**Test Case:**
- `TestCategorizer_PreservesLowConfidenceForCachedLLMGuesses` (`internal/domain/categorizer/categorizer_test.go`)
- `TestReview_Policy_CachedLowConfidenceLLMStillPrompts` (`internal/application/sync/handlers/review_test.go`)
- `TestStorageCache_PreservesProvenanceAndConfidence` (`internal/adapters/clients/cache_test.go`)
- `TestCategoryCache_ConfidencePersistenceAndLegacyNull` (`internal/infrastructure/storage/category_cache_test.go`)
- `TestRunCacheCommand_ListConfidenceAndReviewStatus` and `TestResolveCacheReviewThreshold` (`internal/cli/cache_test.go`)

**Root Cause:**
- `item_category_cache` had no `confidence` column, `Cache.Get` returned only `(categoryID, bool)` without provenance/confidence, and `Categorizer` always wrote `Confidence: 1.0` on any cache hit.

**Fix Applied:**
- Added `CacheSource` on `categorizer.ItemCategorization`, `CachedEntry`, `ProvenanceCache`, `StaleConfidenceHealer`, `IsLowConfidence`, and updated `HasLowConfidenceLLM` and `MemoryCache` in `internal/domain/categorizer/` so confirmed (`user`/`learned`) hits resolve at `1.0` while unconfirmed `llm` cache hits retain their recorded confidence (or `0` for legacy NULL rows).
- Added SQLite migration `00015_add_cache_confidence.sql`, `CategoryCacheEntry.Confidence`, and `sql.NullFloat64` persistence across `internal/infrastructure/storage/` and `StorageCache` (`internal/adapters/clients/cache.go`).
- Updated `hasLowConfidenceLLMItem` (`internal/application/sync/handlers/review.go`), `tallyReportSources` (`internal/application/sync/report.go`), and `formatItemLine` (`internal/cli/output.go`) to flag low-confidence unconfirmed `cache:llm` hits consistently with fresh `llm` guesses.
- Updated `itemize cache list` (`internal/cli/cache.go` and `internal/cli/router.go`) to display a `CONFIDENCE` column (`confirmed` for `user`/`learned`, numeric score for `llm`, and `[review]` for low-confidence or legacy `unknown` `llm` entries).

**Verification:**
- New regression tests failed before the fix (`0.52` promoted to `1.0`, `-review-low` skipped repeat low-confidence item) and pass under `go test ./... -race` after the fix.

---

### 2026-12-04: Costco `/ MULTIPLE` discount logged as orphaned and skewed Monarch splits

**Description:**
Syncing Costco receipt `21134300800682611201014` logged `found orphaned discount with no matching parent item discount_item=401402 parent_item_ref=MULTIPLE discount_amount=-2`. Dropping the -$2.00 discount left `HOLIDAY DECO` at $9.99 instead of $7.99 and made item subtotals sum to $313.25 instead of `receipt.SubTotal` ($311.25). The splitter's balancing adjustment then absorbed the +$2.12 (with tax) discrepancy by reducing the largest category split (`Groceries` -$265.51 → -$263.39) while overstating `Gifts & Celebrations` (-$10.59 instead of -$8.47).

**Test Case:**
- `costco-go`: `TestReceiptItem_GetParentItemNumber` (`"/ MULTIPLE"` + `"/2054962"`), `TestNetDiscounts` (`"/ MULTIPLE"` via `FrenchItemDescription1`, positional same-department fallback, explicit unresolved numeric reference preserved as orphaned, zero-precision float handling, deferred positional check)
- `itemize`: `TestConvertReceipt_DiscountNetting`:
  - `"/ MULTIPLE discount nets via FrenchItemDescription1"`
  - `"/ MULTIPLE discount without FrenchItemDescription1 falls back to preceding same-department item"`
  - `"truly orphaned discount reflected in subtotal is proportionally allocated"`

**Root Cause:**
For multi-SKU Instant Savings promotions, Costco emits `"/ MULTIPLE"` in `ItemDescription01` while recording the purchased parent item number (e.g., `"/2054962"`) in `FrenchItemDescription1`. `costco-go`'s `GetParentItemNumber()` and `NetDiscounts()` only inspected `ItemDescription01`, so `"MULTIPLE"` failed all item-number and description matching strategies and was returned as orphaned. Additionally, `convertReceipt` dropped any truly orphaned discount while still using Costco's already-discounted `SubTotal`.

**Fix Applied:**
- Released `costco-go v0.3.15`: `GetParentItemNumber()` now falls back to numeric references in `FrenchItemDescription1`, and `NetDiscounts()` checks `FrenchItemDescription1` by item number before description fallbacks, guards `"/ MULTIPLE"` against false description matches, and falls back to the immediately preceding same-department item (evaluated after explicit discount allocations) when no numeric reference is present.
- Bumped `github.com/eshaffer321/costco-go` to `v0.3.15` in `itemize`, enriched the orphaned-discount `WARN` log with `receipt_id`, `french_desc`, `department`, and `allocated_proportionally`, and added proportional item scaling when a truly orphaned discount is reflected in `receipt.SubTotal`.

**Verification:**
- All new regression tests failed before the fix and pass after it; `go test -race ./...`, `make check-fmt`, `make lint`, `govulncheck ./...`, and a live Costco `-dry-run` verified zero orphaned-discount warnings and `HOLIDAY DECO` netted to $7.99.

**Commit:** Included in the pull request for this fix.

### 2026-12-02: GoReleaser Homebrew cask publish failed on `index .Env` token syntax

**Description:**
GoReleaser v2.20+ enforces strict `{{ .Env.VAR_NAME }}` template syntax for `homebrew_casks[].repository.token` and rejects `{{ index .Env "HOMEBREW_TAP_TOKEN" }}` with `homebrew cask: expected {{ .Env.VAR_NAME }} only (no plain-text or other interpolation)`, causing the `Release` workflow's Homebrew tap publish step to fail on `v0.13.0` and `v0.14.0`.

**Test Case:**
- `TestHomebrewTapConfiguredInGoReleaserAndReleaseWorkflow` in `internal/ci/workflow_test.go`

**Fix Applied:**
- Updated `.goreleaser.yaml` `homebrew_casks[0].repository.token` from `'{{ index .Env "HOMEBREW_TAP_TOKEN" }}'` to `"{{ .Env.HOMEBREW_TAP_TOKEN }}"`.
- Tightened `TestHomebrewTapConfiguredInGoReleaserAndReleaseWorkflow` to assert exact `{{ .Env.HOMEBREW_TAP_TOKEN }}` syntax.

---

### 2026-12-02: Sentry telemetry events included `ServerName`, unscrubbed error PII/paths, and unwrapped `learn` Monarch auth errors

**Description:**
1. `telemetry.Init` left `sentry.ClientOptions.ServerName` unset and `scrubEvent` did not clear `event.ServerName`, so `sentry-go` populated `server_name` from `os.Hostname()` (commonly containing a macOS user's real name) on every event.
2. `scrubEvent` only redacted `(?:session|auth|token|cookie)=...` and 20+ character alphanumeric tokens in `Exception[i].Value`. Errors carrying household emails/owner names, local home paths (`/Users/...`, `~/...`), 19-char Amazon order IDs, `Authorization` / `x-api-key` headers, Amazon cookie tokens (`ubid-main`/`at-main`/`x-main`), or quoted item/tag/rule strings could bypass scrubbing.
3. `learn.Service.Plan` returned `fmt.Errorf("query transactions: %w", err)` without `clients.WrapMonarchError`, causing expired Monarch cookies during `itemize learn` to classify as `provider_auth` instead of `monarch_auth`.

**Test Case:**
- `TestScrubEvent_StripsServerName`
- `TestScrubEvent_RedactsPIIPathsEmailsOrderIDsAndHeaders`
- `TestClassifyErrorKind_AndCaptureError`
- `TestPlan_QueryTransactionsMonarchAuthWrapped`

**Root Cause:**
- `scrubEvent` cleared `event.User` and `event.Request` but omitted `event.ServerName`, `event.Message`, emails, home paths, HTTP auth headers, Amazon order IDs, and quoted user values.
- `learn.Service.Plan` wrapped `ListCategories` with `clients.WrapMonarchError` but missed `loadBatchTransactions`.

**Fix Applied:**
- Cleared `event.ServerName = ""` in `scrubEvent` and added redaction/filtering across `Message`, `Tags`, `Extras`, and `Exception` values for emails, home paths, auth headers, Amazon cookies, 3-7-7 order IDs, valid/household member lists, and quoted user values.
- Wrapped `loadBatchTransactions` errors in `internal/application/learn/service.go` with `clients.WrapMonarchError("query transactions", err)`.
- Reordered `ClassifyErrorKind` to check config markers before `IsProviderAuthFailure` and scoped `provider_auth` in `CaptureError` to retail providers.

**Verification:**
- All regression tests failed before the fix and pass under `go test -count=1 -race`.

**Commit:** Included in the pull request for this fix.

### 2026-12-01: Categorizer missed 429/500/529 retries, blocked on `time.Sleep` in domain layer, and sent unchunked LLM batches

**Description:**
1. `internal/domain/categorizer/categorizer.go` checked `err.Error()` substrings for only `502`, `503`, `504`, and connection/timeout messages, missing HTTP `429` (rate limit), `500` (transient server error), and `529` (Anthropic overloaded), and ignored `Retry-After` headers. Conversely, substring matching on `err.Error()` could misclassify 4xx client errors whose messages contained a status number.
2. `callLLM` called `time.Sleep(delay)` directly inside `internal/domain/categorizer/`, ignoring `ctx.Done()` during exponential backoff (hanging Ctrl-C / canceled requests), violating the `AGENTS.md` domain-purity rule, and slowing unit tests to ~4s of real sleeps.
3. `Categorizer.CategorizeItems` sent all uncached items in a single LLM request, risking output token truncation and item-index drift on large Costco/Walmart orders (50+ items).

**Test Case:**
- `TestAPIError_ErrorFormatting`, `TestIsRetryableStatus_AndAPIErrorIsRetryable`, `TestParseRetryAfter` (`internal/adapters/clients/llmerr/error_test.go`)
- `TestCreateChatCompletion_ReturnsTypedAPIErrorForRetryAndAuth` (`internal/adapters/clients/openai/client_test.go`)
- `TestCreateChatCompletion_ReturnsTypedAPIErrorFor529And429` (`internal/adapters/clients/anthropic/client_test.go`)
- `TestRetryingChatClient_*` including `TestRetryingChatClient_ContextCancellationAbortsBackoffImmediately` and `TestRetryingChatClient_EndToEndWithHTTPAdapters` (`internal/adapters/clients/retry_test.go`)
- `TestCategorizer_CategorizeItems_ChunksLargeBatchesWithDefaultMaxBatchSize`, `TestCategorizer_CategorizeItems_ChunksMixedWithRulesCacheAndStaleCache`, `TestCategorizer_CategorizeItems_ChunkLengthMismatchDoesNotShiftNextChunk`, `TestCategorizer_CategorizeItems_ChunkFailureAndCancellationSkipCacheWrites` (`internal/domain/categorizer/categorizer_test.go`)

**Root Cause:**
- Transport retry/backoff logic lived inside `internal/domain/categorizer/` using `time.Sleep` and raw error string matching, while the OpenAI/Anthropic adapters formatted errors to plain strings and discarded HTTP status codes and `Retry-After` headers.
- `Categorizer.CategorizeItems` passed the entire `uncachedItems` slice to `callLLM` without chunking.

**Fix Applied:**
- Added `internal/adapters/clients/llmerr` with typed `*llmerr.APIError`, `IsRetryableStatus` (`429`, `500`, `502`, `503`, `504`, `529`), and `ParseRetryAfter` (seconds, fractional seconds, HTTP-date, overflow-safe capping).
- Updated `openai.Client` and `anthropic.Client` to return `*llmerr.APIError` with HTTP status code and parsed `Retry-After`.
- Added `clients.RetryingChatClient` (`internal/adapters/clients/retry.go`) and wired it in `newChatClient` (keeping `SelectLLM` / `itemize doctor` fail-fast). It retries transient typed/network errors with `select { case <-ctx.Done(): ... case <-timer.C: ... }` backoff, honors and caps `Retry-After` (60s max), aborts immediately on context cancellation, and never retries non-retryable 4xx `APIError`s.
- Removed `time`, `errors`, and retry logic from `internal/domain/categorizer/categorizer.go`, restoring domain purity and cutting `categorizer` test runtime to <100ms.
- Added bounded chunking (`DefaultMaxBatchSize = 25`, configurable via `SetMaxBatchSize`) in `CategorizeItems` with per-chunk index mapping and atomic cache writes across chunks.

**Verification:**
- New regression tests failed before the fix and pass after it; `go test ./internal/domain/categorizer/...` completes in <0.1s; `go test -race ./...`, `make check-fmt`, and `make lint` pass.

**Commit:** Included in PR for issue #133.

### 2026-12-01: `itemize serve` bound to all network interfaces (`0.0.0.0`) without authentication

**Description:**
`itemize serve` constructed its listen address as `fmt.Sprintf(":%d", s.config.Port)`, binding the unauthenticated HTTP API server on all network interfaces (`0.0.0.0` / `::`). Because `/api/transactions`, `/api/orders`, and `POST /api/sync` have no authentication, running `itemize serve` on a shared or local network exposed live Monarch financial data and sync triggers to any host on the LAN.

**Test Case:**
- `TestDefaultConfig_UsesLoopbackHost`
- `TestConfig_ListenAddr`
- `TestIsLoopbackHost`
- `TestServer_Start_BindAddressAndNonLoopbackWarning`
- `TestServer_StartAndShutdown_DefaultLoopback`
- `TestRouter_Serve` and `TestFlagParsers_Direct/ParseServeFlags_with_nil_errOut_and_defaults`

**Root Cause:**
- `api.Config` had no `Host` field, `api.DefaultConfig()` did not specify a loopback bind address, `Server.Start()` formatted `:%d` directly, and `ServeFlags` / `ParseServeFlags` did not expose a `-host` flag.

**Fix Applied:**
- Added `api.DefaultHost = "127.0.0.1"`, `Config.Host`, `Config.ListenAddr()` (using `net.JoinHostPort` with empty-host fallback to `127.0.0.1`), and `IsLoopbackHost` in `internal/api/server.go`.
- Updated `Server.Start()` to bind to `Config.ListenAddr()` and log a `WARN` message when configured with a non-loopback host about binding without authentication.
- Added `-host` (default `127.0.0.1`) to `ServeFlags` / `ParseServeFlags` in `internal/cli/serve.go`, passed it to `api.Config` in `RunServe`, updated the startup URL log, and documented `-host` in `internal/cli/usage.go`.

**Verification:**
- New regression tests failed before the fix and pass after it; `go test -race ./...`, `make lint`, and `go vet ./...` pass.

**Commit:** Included in the pull request for issue #132.

### 2026-11-30: Expired `MONARCH_COOKIE` scraped retail providers first and looked like a retail provider expiration

**Description:**
Running a single-provider sync such as `itemize walmart` when `MONARCH_COOKIE` had expired (`HTTP 401`) silently scraped all Walmart orders first (~10.5s on Walmart, ~67s on Amazon) because CLI console logs default to `WARN`, and then failed with `Error: Sync failed: failed to fetch transactions: failed to get transactions: not authenticated` — omitting any mention of Monarch or `MONARCH_COOKIE` and making it appear that Walmart's cookies had expired.

**Test Case:**
- `TestOrchestrator_Run_FailsFastOnMonarchAuthBeforeFetchingOrders`
- `TestOrchestrator_FetchMonarchTransactions_AttributesMonarchAuthAndNetworkErrors`
- `TestWrapMonarchError_AndIsMonarchAuthError`
- `TestFprintSyncError_DistinguishesMonarchAndProviderFailuresWithDoctorTip`

**Root Cause:**
- `Orchestrator.Run` ran `o.fetchOrders` before `o.fetchCategories` and `o.fetchMonarchTransactions`, scraping slow, rate-limited retail endpoints before checking whether Monarch was authenticated.
- `fetchMonarchTransactions` and `fetchCategories` wrapped Monarch errors without naming Monarch or `MONARCH_COOKIE`, and single-provider CLI error output printed no `Fix:` or `itemize doctor` hint.

**Fix Applied:**
- Reordered `Orchestrator.Run` (when `o.clients != nil`) to verify Monarch categories, transactions, and optional sync tags upfront before `o.fetchOrders`, failing in ~250ms when `MONARCH_COOKIE` is expired.
- Added `clients.ErrMonarchAuth`, `clients.WrapMonarchError`, and `clients.IsMonarchAuthError` across sync, multi-sync preflight, and `itemize learn`, and hardened `IsProviderAuthFailure` so Monarch errors never trigger retail provider re-auth hints.
- Added `cli.FprintSyncError` wired into `internal/cli/router.go` to print explicit `Fix:` instructions (`MONARCH_COOKIE` vs. provider credentials) plus `Tip: run 'itemize doctor' to check Monarch and all provider logins`.

**Verification:**
- All new regression tests failed before the fix and pass after it; `go test -race ./...` and `make lint` pass.

**Commit:** Included in the pull request for this fix.

### 2026-11-30: `SaveRecord` clobbered `provisional` records on dry-run/failure, and unmapped LLM categories kept high confidence

**Description:**
1. `Storage.SaveRecord` (and `MockRepository.SaveRecord`) protected only `status = 'success' AND dry_run = 0` from being overwritten by a non-success/non-provisional row. When a real pending Monarch charge was stored as `status = 'provisional'`, a subsequent `-dry-run -force` (`status = 'dry-run', dry_run = 1`) or transient failure (`status = 'failed'`) overwrote the provisional row, losing the cached category/splits needed to reconcile the posted transaction. `recordSuccessWithResult` also wrote `order_transactions` rows during `-dry-run`.
2. When the LLM returned an unknown/hallucinated category with high confidence (e.g., `0.95`), `Categorizer.CategorizeItems` cleared `cat.CategoryID = ""` without zeroing `cat.Confidence`, masking unmapped items from low-confidence checks (`< 0.75`). In addition, `convertSplits` did not populate `SplitDetail.CategoryName` or `SplitDetail.Items` when saving multi-category splits.

**Test Case:**
- `TestSaveRecord_DoesNotClobberProvisionalWithDryRunOrFailure`
- `TestCategorizer_HallucinatedCategoryZeroesConfidence`
- `TestStorageCache_SelfHealsDeletedMonarchCategoryEvenWhenUserOrLearned`

**Root Cause:**
- `SaveRecord`'s `ON CONFLICT ... WHERE NOT (...)` clause checked `processing_records.status = 'success'` instead of `IN ('success', 'provisional')` and did not check `excluded.dry_run = 1`.
- `CategorizeItems` left `cat.Confidence` untouched on the unmapped fallback branch.

**Fix Applied:**
- Widened `SaveRecord`'s conflict guard in `sqlite.go` and `mock.go` to protect both `'success'` and `'provisional'` non-dry-run records against `dry_run = 1` or failed/pending overwrites, and skipped `recordOrderTransactions` / `saveLedgerIfAvailable` on dry-runs.
- Zeroed `cat.Confidence = 0` when `cat.CategoryID` cannot be resolved in `CategorizeItems`, added `StaleCacheHealer` (`ReplaceStale`) so cache entries pointing to deleted/disabled Monarch categories self-heal, and populated `SplitDetail.CategoryName` and `SplitDetail.Items` in `convertSplitsWithDetails`.

**Verification:**
- All regression tests failed before the fix and pass after it; `go test -race ./...` passes.

**Commit:** Included in the pull request for this feature.

### 2026-11-30: Non-deterministic split order in `Splitter` from Go map iteration

**Description:**
`Splitter.createMultiCategorySplits` accumulated per-category item groups in a `map[string]*categoryGroup` and iterated over that map directly to emit `[]*monarch.TransactionSplit`. Because Go randomizes map iteration order, identical orders and categorizations produced differently ordered splits across runs, making interactive review diffs and split-order tests unstable.

**Test Case:**
- `TestBuildSplitResult_SplitOrderIsDeterministic`

**Root Cause:**
- `for _, group := range groups` iterated over an unordered `map[string]*categoryGroup` without tracking insertion order.

**Fix Applied:**
- Recorded each category group in a `groupOrder` slice on first item appearance in `buildMultiCategorySplits` (extracted alongside stateless `BuildSplitResult`) so splits are emitted deterministically in first-seen item order.

**Verification:**
- `TestBuildSplitResult_SplitOrderIsDeterministic` runs 50 iterations and verifies identical split ordering; `go test -race ./internal/domain/splitter/...` passes.

**Commit:** Included in the pull request for this feature.

### 2026-11-30: Inconsistent `NeedsReview` handling across handlers and user-tag loss on consolidated/split transactions

**Description:**
1. `AmazonHandler` (`amazon.go`, `amazon_refunds.go`) and single-category pending reconciliation (`reconciliation.go`) hardcoded `NeedsReview = false` on synced transactions, while `SimpleHandler` (Costco/Target), `WalmartHandler`, multi-category Amazon refunds, and split pending reconciliation never set `NeedsReview` at all — leaving Costco/Target/Walmart transactions vulnerable to Monarch rule re-categorization and failing to surface low-confidence (`< 0.75`) LLM categorizations in Monarch's review queue.
2. Splitting a transaction in Monarch (`UpdateSplits`) clears `needsReview` on child splits and does not copy existing `tx.Tags` from the parent onto child split rows, and `Consolidator.ConsolidateTransactions` discarded existing `Tags` because `update.graphql` omits `tags` in its response.

**Test Case:**
- `TestSimpleHandler_SingleCategory_SetsNeedsReviewFalseWhenConfident`
- `TestSimpleHandler_MultiCategory_MarksParentNeedsReviewFalseWhenConfident`
- `TestSimpleHandler_LowConfidenceAndSyncTagPreservation`
- `TestWalmartHandler_SetsNeedsReviewFalseOnSingleAndSplitOrders`
- `TestWalmartHandler_LowConfidenceAndSyncTagPreservation`
- `TestAmazonHandler_LowConfidenceLLM_SetsNeedsReviewTrue`
- `TestAmazonHandler_RefundsAndRefundGroup_NeedsReviewAndSyncTag`
- `TestConsolidator_ConsolidateTransactions/preserves_and_deduplicates_user_tags_across_merged_transactions`
- `TestApplySingleTransaction_PreservesTagsAndSkipsNoopTagWrite`
- `TestApplySplitTransaction_ParentAndChildrenMetadata`
- `TestProcessOrder_ReconcilesLowConfidenceAndPreservesTags`
- `TestReviewFindings_ConsolidatorWritesExtraTagsBeforeDelete`
- `TestReviewFindings_ReconciliationEdgeCases`

**Root Cause:**
- Each handler implemented its own ad-hoc `UpdateTransaction` / `UpdateSplits` mutations without a shared metadata helper, omitting `NeedsReview` on `SimpleHandler`, `WalmartHandler`, and split reconciliation, and ignoring item categorization confidence when setting `NeedsReview`.
- Monarch's `updateTransactionSplit` hides the parent container from `allTransactions`, resets `needsReview = false` on child splits, and leaves child split tags empty; `Transactions.Update` also omits `tags` in its GraphQL response payload during multi-delivery consolidation.

**Fix Applied:**
- Added `categorizer.HasLowConfidenceLLM` and shared `handlers.ApplySingleTransaction` / `handlers.ApplySplitTransaction` / `handlers.MergeTagIDs` / `handlers.MergeTags` helpers, wired across `SimpleHandler`, `WalmartHandler`, `AmazonHandler` (orders, refunds, refund groups), and `Orchestrator` reconciliation (`reconciliation.go`).
- Confidently categorized transactions default to `NeedsReview = false`; orders containing any low-confidence LLM item (`Confidence < 0.75` or unmapped category ID) set `NeedsReview = true` on single transactions and on both parent and child split transactions (configurable via `monarch.review_low_confidence` / `MONARCH_REVIEW_LOW_CONFIDENCE`, defaulting to `true`).
- Added optional `monarch.sync_tag` / `MONARCH_SYNC_TAG` support (resolved or created once upfront per non-dry-run sync), preserving and deduplicating existing `tx.Tags` across consolidated transactions, single transactions, and split parent + child transactions, with zero Monarch writes in `-dry-run` mode.

**Verification:**
- All regression tests failed before the fix and pass after it. `go test -race ./...` and `make lint` pass.

**Commit:** Included in the pull request for this fix.

### 2026-11-30: Multi-account and windowed syncs did not reserve other orders' Monarch transactions, and `config.Load` broke on quoted cookie values

**Description:**
1. `Orchestrator.reserveClaimedTransactions` returned early whenever `opts.OrderID == ""`, assuming a full sync would fetch every stored order for that retailer and reserve its Monarch transaction via `reconcileStoredOrder`. In multi-account setups (`Amazon (personal)` + `Amazon (wife)` or multiple Target accounts) or windowed runs (`-days` / `-max`), orders belonging to another account or outside the window were never reconciled, leaving their claimed Monarch transactions unreserved and vulnerable to re-claiming by an identically priced order.
2. `config.Load` ran `os.ExpandEnv` on the raw YAML file bytes before `yaml.Unmarshal`. Any double quote or backslash in an expanded environment variable such as `MONARCH_COOKIE` (e.g. `g_state={"i_l":0}`) corrupted the YAML syntax, and `LoadOrEnv_WithPath` silently discarded all `config.yaml` settings on any parse error without warning.

**Test Case:**
- `TestReserveClaimedTransactions_FullRunReservesUnfetchedOrdersAndLeavesFetchedToReconciliation`
- `TestRunMultiSyncWithDeps_SharesUsedTransactionsPerProviderAndAggregates`
- `TestLoad_EnvExpansionHandlesQuotesInCookieAndLoadWarningOnMalformedYAML`

**Root Cause:**
- `reserveClaimedTransactions` gated on `opts.OrderID != ""` instead of reserving transactions owned by stored orders absent from the current run's fetched `orders` list.
- `config.Load` expanded environment variables prior to YAML lexing, and `LoadOrEnv_WithPath` treated syntax errors identically to `os.ErrNotExist`.

**Fix Applied:**
- Updated `reserveClaimedTransactions` to load `ClaimedTransactionIDs` on all runs, unreserving only orders/refunds present in the current run's fetched batch, and added `SharedUsedTransactionIDs` per provider across `itemize sync` targets (protecting `-dry-run` previews as well).
- Updated `config.Load` to parse YAML into a `yaml.Node` AST before expanding `${VAR}` on scalar nodes, and updated `LoadOrEnv_WithPath` to emit a warning and populate `cfg.LoadWarning` (surfaced by `itemize doctor`) when an existing `config.yaml` fails to parse.

**Verification:**
- All regression tests pass under `go test -race ./...`.

**Commit:** Included in the pull request for this fix.

### 2026-11-30: `SyncService` exposed live mutable `*SyncJob` pointers outside `jobsMutex`

**Description:**
`SyncService.GetSyncJob`, `ListActiveSyncJobs`, and `ListAllSyncJobs` returned raw `*SyncJob` pointers from `s.jobs` after releasing `s.jobsMutex.RLock()`. When `runSyncJob` updated `job.Status`, `job.CompletedAt`, `job.Error`, or `job.Progress` on the background goroutine while an HTTP handler or caller read those fields, Go's race detector reported a `DATA RACE`.

**Test Case:**
- `TestSyncService_MultiAccountForwardingAndProviderLevelLock`
- `TestSyncHandler_StartAndStatusWithAccount`

**Root Cause:**
- `GetSyncJob`, `ListActiveSyncJobs`, and `ListAllSyncJobs` returned internal map pointers directly instead of cloning a snapshot while holding `jobsMutex.RLock()`.

**Fix Applied:**
- Added `cloneSyncJob` and updated `GetSyncJob`, `ListActiveSyncJobs`, and `ListAllSyncJobs` to return snapshot copies made while holding `s.jobsMutex.RLock()`.

**Verification:**
- Both tests pass cleanly under `go test -race ./...`.

**Commit:** Included in the pull request for this fix.

### 2026-11-30: `NewCostcoProviderWithLogger` panicked with nil-pointer dereference when `~/.costco/config.json` did not exist

**Description:**
`costcogo.LoadConfig()` returns `(nil, nil)` when `~/.costco/config.json` has not been created yet. `NewCostcoProviderWithLogger` immediately dereferenced `savedConfig.Email` and `savedConfig.WarehouseNumber` without checking `savedConfig != nil`, causing a runtime `SIGSEGV` panic whenever Costco was invoked on a machine without a saved Costco config file.

**Test Case:**
- `TestNewCostcoProviderWithLogger_MissingSavedConfigReturnsNotConfigured`
- `TestNewCostcoProviderWithLogger_MissingSavedConfigFallsBackToAppConfig`

**Root Cause:**
- `NewCostcoProviderWithLogger` assumed `costcogo.LoadConfig()` either returned a non-nil `*StoredConfig` or a non-nil `error`, ignoring its `(nil, nil)` contract for missing files, and ignored `cfg.Providers.Costco`.

**Fix Applied:**
- Guarded `savedConfig != nil` and checked `costcogo.LoadTokens()` alongside `cfg.Providers.Costco.{Email, WarehouseNumber}` / `COSTCO_EMAIL` / `COSTCO_WAREHOUSE`.
- Returned a wrapped `ErrProviderNotConfigured` error when neither saved Costco config/tokens nor app-level Costco config are present.

**Verification:**
- `TestNewCostcoProviderWithLogger_MissingSavedConfigReturnsNotConfigured` reproduced the `SIGSEGV` panic before the fix and passes after it; `go test ./...` passes.

**Commit:** Included in the pull request for this fix.

### 2026-11-30: Walmart inline refund collided with parent order in splitter cache and omitted single-category audit fields

**Description:**
When a Walmart order had both a purchase charge and an inline refund charge, `WalmartHandler` categorized the refund using a `refundOrderView` wrapper whose `GetID()` returned the parent order's ID. Because `Splitter` cached `singleCategoryInfo` by `order.GetID()`, the refund lookup could read or overwrite the parent purchase's single-category metadata. Separately, Walmart's single-category path did not populate `CategoryID`, `CategoryName`, and `MonarchNotes` on `ProcessResult` / `RefundProcessResult`, leaving audit records and CLI reports without category details.

**Test Case:**
- `TestWalmartHandler_RefundOrderView_DoesNotCollideWithParentSplitterCache`
- `TestWalmartHandler_SingleCategoryPopulatesAuditFields`

**Root Cause:**
- `refundOrderView` embedded `providers.Order` without overriding `GetID()`, so both the purchase and inline refund shared the same cache key in `Splitter`.
- `categorizeAndApplySplits` and `copyPrimaryRefundToResult` did not transfer `CategoryID`, `CategoryName`, and `MonarchNotes` from the split result onto `ProcessResult` / `RefundProcessResult`.

**Fix Applied:**
- Overrode `refundOrderView.GetID()` to return `r.WalmartOrder.GetID() + "#refund"`.
- Added stateless `Splitter.SplitOrder` returning `{Splits, CategoryID, CategoryName, Notes, Items, Categorizations}` in a single call, eliminating reliance on the mutable `singleCategoryInfo` map.
- Populated `CategoryID`, `CategoryName`, `MonarchNotes`, `CategorizedItems`, and `Categorizations` across `categorizeAndApplySplits`, `RefundProcessResult`, and `copyPrimaryRefundToResult`.

**Verification:**
- Both regression tests failed before the fix (`expected "cat_toys", actual "cat_groc"` and empty audit fields) and pass after it. `go test -race ./...` passes.

**Commit:** Included in the pull request for this fix.

### 2026-11-30: Logging configuration ignored format/env overrides, wrote ANSI codes to log files, and leaked file descriptors

**Description:**
Several defects affected logging configuration and output across CLI commands and `itemize serve`:
1. `observability.logging.format: "json"` in `config.yaml` and `LOG_FORMAT=json` were silently ignored — `NewLogger` always constructed a `MavenHandler`.
2. When `file_path` was set and `stdout` was a TTY, `NewLogger` wrapped `io.MultiWriter(os.Stdout, logFile)` in a single color-enabled `MavenHandler`, writing raw ANSI escape codes into `monarch_sync.log`, and every `NewLoggerWithSystem` call opened a fresh `*os.File` handle without ever closing it.
3. `LoadOrEnv_WithPath` ignored `LOG_LEVEL` and `LOG_FORMAT` environment variables whenever `config.yaml` existed on disk.
4. `MavenHandler` wrote raw newline/tab characters in attribute values (such as multi-line debug GraphQL queries from `monarch-go`), breaking single-line log parsing, and did not honor `NO_COLOR`.
5. Console logs wrote to `stdout` instead of `stderr`, and `storage.NewStorage` emitted stdlib `log.Printf("Database migrations complete")` unconditionally to `stderr`, polluting CLI commands and JSON outputs.

**Test Case:**
- `TestNewLoggerHonorsJSONFormat`
- `TestTeeHandlerIndependentConsoleAndFileLevelsAndNoANSIInFile`
- `TestSharedLogFileReusedAndClosedCleanly`
- `TestMavenHandlerEscapesMultilineValues`
- `TestMavenHandlerHonorsNO_COLOR`
- `TestLoadOrEnv_EnvOverridesLoggingConfigYAML`

**Root Cause:**
- `NewLogger` hardcoded `NewMavenHandler` over `io.MultiWriter(os.Stdout, file)` and called `os.OpenFile` on each logger construction without tracking/closing handles.
- `LoadOrEnv_WithPath` only read `LOG_LEVEL`/`LOG_FORMAT` in the env-only fallback path.
- `MavenHandler.appendAttr` only quoted strings containing spaces, not `\n`/`\r`/`\t`, and `isTerminal` checked `os.Stdout` globally without checking `NO_COLOR`.

**Fix Applied:**
- Added `Options`, `CLIOptions`, `ServeOptions`, `NewLoggerWithOptions`, `teeHandler`, shared mutex-protected log file registry (`CloseLogFile`), and `NewPlainMavenHandler` in `internal/infrastructure/logging/`.
- Switched default console output to `os.Stderr`, wired a single root logger at startup in `cmd/itemize/main.go` and `internal/cli/serve.go`, and injected system-scoped child loggers into providers, `monarch-go`, and `storage`.
- Updated `LoadOrEnv_WithPath` to apply explicit `LOG_LEVEL`/`LOG_FORMAT` env overrides after loading `config.yaml`.
- Updated `MavenHandler` to check the actual target writer's TTY status + `NO_COLOR` and quote strings containing whitespace/control characters (`\n`, `\r`, `\t`).

**Verification:**
- All six regression tests failed before the fix and pass after it. `go test -race ./...` passes.

**Commit:** Included in the pull request for this fix.

### 2026-11-29: Categorizer cache hits scrambled item-to-category mapping and failed to validate stale IDs

**Description:**
When an order had a mix of cached and uncached items, `Categorizer.CategorizeItems` placed all cached results at the start of `CategorizationResult.Categorizations` and appended LLM results afterward. Downstream, `Splitter.createMultiCategorySplits` aligns categorizations to `order.GetItems()` by slice index, silently swapping categories between items. In addition, cache hits did not verify that the cached `category_id` still existed in Monarch's active category list, and cache writes keyed on the LLM-echoed `cat.ItemName` instead of the original input item name.

**Test Case:**
- `TestCategorizer_CategorizeItems_PreservesInputOrderOnPartialCache`
- `TestCategorizer_CategorizeItems_IgnoresStaleCachedCategoryID`
- `TestCategorizer_CategorizeItems_CachesUnderOriginalInputItemName`

**Root Cause:**
- `CategorizeItems` appended cached items in one loop and LLM outputs in a second loop rather than placing each result at its original input index.
- Cache hits indexed `categoryMap[categoryID]` without checking existence.
- Cache writes normalized `cat.ItemName` (from the LLM response) rather than the input item name.

**Fix Applied:**
- Pre-allocated `result.Categorizations` to `len(items)` and tracked `uncachedIndices` so rules, cache hits, and LLM outputs always land at their exact input indices.
- Validated cached `category_id` against `categoryByID`, treating missing/disabled/excluded IDs as cache misses.
- Keyed cache writes and set `ItemName` from the original input item.

**Verification:**
- All three regression tests failed before the fix and pass after it. `go test -race ./...` passes.

**Commit:** Included in the pull request for this fix.

### 2026-11-19: Amazon multi-shipment order stuck on "Waiting for remaining Amazon charges to post"

**Description:**
Order `112-8585165-6989818` (dated Nov 5, $492.65) was charged in two shipments: $294.46 on Nov 6 and $198.19 on Nov 11. Both had posted to Monarch, but every sync logged `Waiting for remaining Amazon charges to post expected=2 found=1` and left the transactions uncategorized.

**Test Case:**
- `TestMatcher_FindMultipleMatchesWithDates_UsesChargeDate`
- `TestMatcher_FindMultipleMatchesWithDates_ZeroDateFallsBackToOrderDate`
- `TestOrder_GetFinalChargeDates_AlignedWithCharges`
- `TestAmazonHandler_ProcessOrder_LateShipmentChargeMatchesByChargeDate`

**Root Cause:**
`FindMultipleMatches` checked every charge against the order date ±`DateTolerance` (5 days). The Nov 11 charge was 6 days after the order, so it was never a candidate. Amazon reports each charge's own date, but `GetFinalCharges` returned only the amounts, so that date was lost.

**Fix Applied:**
- Added `Order.GetFinalChargeDates()` (Amazon provider), aligned index for index with `GetFinalCharges`.
- Added `Matcher.FindMultipleMatchesWithDates`. A transaction is eligible when it is within tolerance of the order date or of that charge's own date, and a known charge date is used for scoring. `FindMultipleMatches` delegates with no dates, so Walmart's behavior is unchanged.
- The Amazon handler passes the charge dates through.

**Verification:**
- `go test -race ./...` passes. A dry run of the order now matches both charges and consolidates them.

**Commit:** Included in the pull request for this fix.

### 2026-11-17: CI vulnerability scan failed on Go 1.26.10

**Description:**
`govulncheck` failed with GO-2026-6859 in `net/http`, which is reachable through the API server and every HTTP client. The vulnerability was published after main's last green run and is fixed in Go 1.26.11.

**Fix Applied:**
- Raised the module, CI, and release workflow toolchain to Go 1.26.11.

**Verification:**
- With Go 1.26.11, `govulncheck ./...` reports no vulnerabilities and `go test -race ./...` passes.

**Commit:** Included in the pull request for this fix.

### 2026-11-13: Walmart order failed with "load processing record: sql: Scan error ... order_date"

**Description:**
Every sync reported order `02796073446817290005` as an error: `load processing record: sql: Scan error on column index 4, name "order_date": unsupported Scan, storing driver.Value type string into type *time.Time`. That order had already been processed successfully.

**Test Case:**
- `TestStorage_SaveRecord_UnnamedFixedZoneRoundTrips`
- `TestMigrations_RepairUnnamedZoneTimestamps`

**Root Cause:**
By default `modernc.org/sqlite` writes a `time.Time` using `time.Time.String()`. The order's timestamp had offset -07:00, but the local zone was MDT (-06:00), so Go parsed it into an unnamed fixed zone, and `String()` rendered that zone as `2026-10-31 19:11:53 -0700 -0700`. When reading, the driver only recognizes `-0700 MST`-style suffixes and SQLite's ISO formats. It handed the value back as a string, and scanning that into `time.Time` failed. Offsets that match the local zone (e.g. `-0700 MST` in winter) were unaffected, which is why only this one row broke.

**Fix Applied:**
- `NewStorage` opens the DB with `_time_format=sqlite`, so times are written as `2006-01-02 15:04:05.999999999-07:00`. The driver always parses this format, and SQLite's date functions understand it.
- Migration `00011_repair_unnamed_zone_timestamps.sql` rewrites existing `... -0700 -0700` values in every timestamp column to that form. The instant stays the same.

**Commit:** Included in the pull request for this fix.

### 2026-10-30: CI vulnerability scan failed on Go 1.26.9 and x/net v0.60.0

**Description:**
`govulncheck` failed on main with GO-2026-6860 (`golang.org/x/net` html parsing, reached through goquery in the Amazon returns parser) and GO-2026-6809 (`crypto/x509`, reached through the API server). Both were published after the last green run.

**Fix Applied:**
- Raised the module, CI, and release workflow toolchain to Go 1.26.10.
- Upgraded `golang.org/x/net` to `v0.62.0`.

**Verification:**
- `govulncheck ./...` reports no vulnerabilities and `go test -race ./...` passes.

**Commit:** Included in the pull request for this fix.

### 2026-10-14: CI and release builds used a Go release with unpatched net/http, crypto/tls, and x/net vulnerabilities

**Description:**
The pull-request vulnerability scan failed with seven reachable vulnerabilities (GO-2026-6607, -6608, -6610, -6611, -6612, -6613, -6617) in `net/http`, `mime/multipart`, `crypto/tls`, and `golang.org/x/net v0.58.0`. They were published after main's last green CI run. Go 1.25 received no patch; the fixes are in Go 1.26.9 and `golang.org/x/net v0.60.0`.

**Fix Applied:**
- Raised the module, CI, and release workflow toolchain to Go 1.26.9.
- Upgraded `golang.org/x/net` to `v0.60.0`.
- Raised CI's golangci-lint from v2.4.0, which was built with Go 1.25 and refuses to lint a Go 1.26 module, to v2.14.0.
- Applied its two new staticcheck QF1012 suggestions in the categorizer prompt builder.

**Verification:**
- With Go 1.26.9, `govulncheck ./...` reports no vulnerabilities.
- `go test -race ./...` passes and golangci-lint v2.14.0 reports 0 issues.

**Commit:** Included in the pull request for this fix.

### 2026-10-13: Amazon refunds split between a card and points were never categorized

**Description:**
A +$31.24 Amazon credit stayed in `[TEMP] Amazon`. It refunded order `112-8070743-2513824`, which was paid with $31.24 on a card plus $11.15 in Amazon Visa points. Every sync logged `Amazon refund left untouched ... no unique temporary Amazon credit found for $42.39`.

**Test Case:**
- `TestRefundOrderUsesCardPortionWhenRefundWasSplitAcrossTenders`, `TestAttachRefundTendersAssignsOrderRefundRowsToReturns`, and `TestRefundedOrderDoesNotCountRefundRowsAsCharges` (Amazon provider)
- `TestAmazonHandler_ProcessRefundMatchesCardPortionOfSplitTenderRefund`, `TestAmazonHandler_ProcessRefundSkipsRefundWithNoBankCredit`, and `TestAmazonHandler_ProcessRefundGroupUsesCardPortion` (handler)
- `TestProcessAmazonReturnsMatchesCardPortionOfSplitTenderRefund` (orchestrator)

**Root Cause:**
The Return Center reports only the refund total across all payment methods ($42.39), and the matcher used that total as the expected bank credit. The per-tender split appears only on Amazon's payment transactions page, and `amazon-go v0.4.0` discarded it there: it dropped the `+` sign and the `Refund:` label, so refund rows looked like extra charges, and it gave every row the page's last date.

**Fix Applied:**
- `amazon-go v0.5.0` adds `Transaction.IsRefund` and dates each row from its own heading.
- Itemize maps `IsRefund` to refund transactions, so a refunded order no longer appears to have duplicate card charges.
- `FetchReturns` fetches each refunded order's transactions and attaches a `RefundTenders` breakdown to the return. It does this only when the refund rows can be tied to that return unambiguously and add up to the Return Center total.
- Refund matching, item pricing, and same-day grouping now use `BankRefundAmount()`, the card portion of the refund. A refund that went entirely to points or gift-card balance is skipped with an explicit reason. A return without a breakdown keeps the previous behavior.

**Verification:**
- With the fix disabled, all seven new tests failed; with it enabled, they pass. `go test ./... -race` passes.
- `./itemize amazon -account wife -dry-run -days 14` now reports `Categorized Amazon refund order_id=112-8070743-2513824 ... refund_amount=42.39 bank_refund_amount=31.24` against the +$31.24 Monarch credit.

**Commit:** See PR.

### 2026-10-12: `-order-id` syncs could claim another order's Monarch charge

**Description:**
While checking the exchanged order in the next entry, an `-order-id` dry run for it matched the replacement order's $34.42 charge, which that order had already itemized, alongside the order's own $58.11. A real run would have overwritten the replacement charge's notes and category with the original order's items, scaled down to $34.42.

**Test Cases:**
- `TestReserveClaimedTransactions_OrderIDRunReservesOtherOrdersCharges` (`internal/application/sync/order_filter_test.go`)
- `TestReserveClaimedTransactions_FullRunLeavesReservationToReconciliation`
- `TestStorage_ClaimedTransactionIDs`, `TestMockRepository_ClaimedTransactionIDs`

**Root Cause:**
In a full sync, each stored order reserves its Monarch transaction in `usedTransactionIDs` as `reconcileStoredOrder` resolves it. With `-order-id`, the loop skips every other order before that step, so nothing is reserved and the one order can match any charge in the window.

**Fix Applied:**
- New `OrderRepository.ClaimedTransactionIDs(excludeOrderID)` returns the transaction IDs held by other synced orders (status `success` or `provisional`, not dry runs): each record's transaction plus every transaction a real run recorded for it in `order_transactions`, so all charges of a multi-charge order are included.
- `Run` reserves them before processing when `-order-id` is set. Full syncs are unchanged.

**Verification:**
- The reservation test fails before the fix (the helper didn't exist) and passes after it. With the fix, the `-order-id` dry run matched only the $58.11 charge.
- `go test -race ./...` and `golangci-lint run` (v2.14.0) pass.

**Commit:** See the pull request.

### 2026-10-12: Monarch-side discovery missed an order's own charge on busy accounts

**Description:**
A $58.11 Amazon order was skipped on every sync with "bank charges ($92.53) exceed expected ($58.11) by $34.42 - possible duplicate or extra charge". Its mattress pad had been exchanged, and Amazon lists the replacement order's $34.42 charge under the original order as well. The replacement order had already claimed that charge, so the handler fell back to Monarch-side discovery, which should have found the order's own $58.11 charge on its own. It never did.

**Test Cases:**
- `TestAmazonHandler_ProcessOrder_ExchangeReplacementChargeListedUnderOriginal`
- `TestFindSubsetByTotalIncluding_IgnoresChargesLargerThanTotal` (`internal/domain/matcher/subset_test.go`)
- `TestFindSubsetByTotalIncluding_PrefersChargesClosestToOrderDate` (`internal/domain/matcher/subset_test.go`)

**Root Cause:**
`subsetSummingTo` searches at most the first 20 candidates. `FindSubsetByTotalIncluding` passed the candidates in Monarch's order, newest first, so on an account with many Amazon charges inside the discovery window the order's own charges could fall past the cutoff. The account in question had 56 Amazon charges in the window, and the $58.11 was candidate 33.

**Fix Applied:**
- Candidates larger than the order total are left out, since they can't be part of a subset summing to it.
- The remaining candidates are ordered by distance from the order date (stable sort) before the 20-candidate cap.

**Verification:**
- All three tests fail before the fix and pass after it.
- `go test -race ./...` and `golangci-lint run` (v2.14.0) pass.

**Commit:** See the pull request.

### 2026-10-03: Amazon multi-category splits added allocated tax twice

**Description:**
For Amazon orders split across multiple categories, each item's allocated cost already included its share of the final charge, including tax. The splitter also read the original order tax and added it again. Its balancing adjustment then hid the overage by reducing the largest category split, so split amounts did not match the item prices in their notes.

**Test Case:**
`TestAllocatedAmazonOrderSplitsDoNotAddTaxTwice` reproduces the reported $148.84 charge with $141.44 subtotal, $10.70 tax, and items assigned across Clothing and Home & Garden.

**Root Cause:**
`allocatedAmazonOrder` replaced the order's items with charge-allocated costs but inherited `GetTax()` from the original order. The shared splitter interpreted those final allocated costs as pre-tax subtotals and applied tax again.

**Fix Applied:**
The allocated Amazon order now returns zero tax to the splitter because its item costs are pro-rata shares of the final charge, which already includes tax, fees, discounts, and other charge adjustments. Amazon data here provides only order-level tax, not per-item tax, so the category amounts are a proportional allocation rather than an exact tax breakdown.

**Verification:**
- The regression failed before the fix (`Home & Garden` was -$79.22 and Clothing was -$69.62) and passes after it (`-$73.65` and `-$75.19`).
- `go test ./...` passes.

**Commit:** Not committed.

### 2026-09-26: Amazon orders misreported, missed, or matched to other orders' charges

**Description:**
An Amazon sync reported two errors:
- `112-3421348-5157859` was skipped with "could not find all transactions: expected 2, found 2". Only the $19.48 of its $13.77 + $19.48 charges had posted to Monarch.
- `112-7815140-3755432` (order total $55.31) was skipped because Amazon charged the card $59.36; a $4.05 discount on the order was not applied to the charge. The exact $59.36 transaction was in Monarch.

When `112-7815140-3755432` was synced on its own, Monarch-side discovery matched $25.44 + $29.87, two charges belonging to other orders that happened to sum to $55.31.

**Test Cases:**
- `TestAmazonHandler_ProcessOrder_PartialMultiChargeMatchIsPending`
- `TestAmazonHandler_ProcessOrder_NoMultiChargeMatchesReportsActualFoundCount`
- `TestAmazonHandler_ProcessOrder_OverchargeMatchesReportedCardCharge`
- `TestAmazonHandler_ProcessOrder_DiscoveryIgnoresSubsetsWithoutOrderCharge`
- `TestFindSubsetByTotalIncluding_RejectsSubsetWithoutOrderCharge` (`internal/domain/matcher/subset_test.go`)

**Root Cause:**
- `FindMultipleMatches` keeps `nil` placeholders for unmatched charges, and the Amazon handler counted `len(Matches)` as the number found.
- A partial multi-charge match was reported as an error instead of waiting for the remaining charges to post.
- When charges failed validation, the handler went straight to discovery by order total and never tried the card charges Amazon reported for the order.
- Discovery accepted any Monarch subset summing to the order total, so the only guard against using other orders' charges was the processing order of `usedTxnIDs`.

**Fix Applied:**
- The Amazon handler counts only non-nil matches, and a partial multi-charge match is skipped as `payment pending`.
- When card charges meet or exceed the expected amount, they are matched against Monarch directly and allocated using the charged amount.
- Discovery uses `FindSubsetByTotalIncluding`, which requires the subset to contain at least one charge Amazon reported for the order.

**Commit:** Included in the pull request for this fix.

### 2026-09-23: GPT-6 models would be sent `temperature` instead of `reasoning_effort`

**Description:**
The categorizer detected reasoning models with a `gpt-5` prefix check. Any `gpt-6-*` model (e.g. `OPENAI_MODEL=gpt-6-luna`) fell through to the non-reasoning path and was sent `temperature: 0.1` with no `reasoning_effort`.

**Test Case:**
`TestIsReasoningModel` in `internal/domain/categorizer/categorizer_test.go` — the `gpt-6-luna`, `gpt-6-sol`, and ` GPT-6-Luna ` cases failed against the old prefix check.

**Fix Applied:**
Replaced `isGPT5Model` with `isReasoningModel`, which parses the generation number after `gpt-` and treats generation 5 and later as reasoning models. The default OpenAI model moves to `gpt-6-luna` in the same change.

**Commit:** Included in the pull request for this fix.

### 2026-08-23: CI and release builds used a vulnerable Go patch release

**Description:**
The pull-request vulnerability scan failed with five reachable standard-library vulnerabilities because CI and release builds were pinned to Go 1.25.12. All five are fixed in Go 1.25.13.

**Fix Applied:**
Raised the module, CI, and release workflow toolchain to Go 1.25.13 so tests and published binaries use the patched standard library.

**Verification:**
- `govulncheck` reports the affected standard-library symbols as fixed with Go 1.25.13.
- CI and GoReleaser now select Go 1.25.13.

**Commit:** Included in the pull request for this fix.

### 2026-08-23: Direct Monarch transaction updates did not retry transient failures

**Description:**
An Amazon order matched and categorized successfully, but its final Monarch category-and-notes update received a `502 Bad Gateway`. Itemize recorded the order as failed after one request, leaving the posted transaction in its temporary Amazon category. Multi-delivery consolidation already retried transient Monarch update failures, but direct updates used by provider handlers and reconciliation did not.

**Test Case:**
```go
// internal/application/sync/process_order_test.go:
// TestMonarchAdapter_UpdateTransactionRetriesRetryableError
// TestMonarchAdapter_UpdateTransactionDoesNotRetryPermanentError
```

**Root Cause:**
The shared `monarchAdapter.UpdateTransaction` method made exactly one API call. Although `monarch-go` classifies 5xx responses as retryable, the adapter never consulted that classification, and Itemize intentionally does not enable blanket client-level retries for every GraphQL operation.

**Fix Applied:**
The shared Itemize transaction-update adapter now retries the same idempotent update once when Monarch reports a retryable error or the network request times out. Caller cancellation and permanent errors return immediately. Each attempt records its own intent and completion in the API audit trail.

**Verification:**
- The retry regression test failed before the fix and passes afterward.
- A retryable 502 results in two update attempts and four audit records (intent/completion for each attempt).
- A permanent Monarch validation error results in one update attempt.
- `go test ./...` passes.

**Commit:** Included in the pull request for this fix.

### 2026-07-30: Pending purchase categorization disappeared when transactions posted

**Description:**
Amazon purchases showed the AI-selected item notes but remained in `[TEMP] Amazon`, and multi-category purchases lost their splits. SQLite showed that Monarch had accepted the original category and split mutations successfully.

**Test Case:**
```go
// internal/application/sync/reconciliation_test.go:
// TestRecordSuccessWithResult_PendingTransactionIsProvisional
// TestProcessOrder_ReconcilesRedirectedSingleCategoryFromCachedRecord
// TestProcessOrder_ReconcilesRedirectedSplitsFromCachedRecord
// TestProcessOrder_LegacySuccessStillPendingBecomesProvisional
// TestProcessOrder_FinalizesProvisionalWhenPostedStateAlreadyMatches
// TestProcessOrder_UsesUniquePostedFallbackWhenRedirectIsMissing
// TestProcessOrder_AmbiguousPostedFallbackMakesNoWrite
// TestProcessOrder_DoesNotOverwriteSameIDFinalManualCategory
// TestProcessOrder_RepairsSameIDTemporaryCategoryButNotOtherCategories
// TestProcessOrder_ReconciliationDryRunMakesNoWrites

// internal/application/sync/handlers/amazon_test.go:
// TestAmazonHandler_ProcessOrder_DoesNotConsolidatePendingMultiChargeTransactions

// internal/application/sync/handlers/walmart_test.go:
// TestWalmartHandler_ProcessOrder_MultiDelivery_DoesNotConsolidatePendingTransactions

// internal/infrastructure/storage/storage_test.go:
// TestStorage_SaveRecord_AllowsSuccessToBecomeProvisional
```

**Root Cause:**
Itemize treated pending Monarch rows as durable transaction identities. When the bank feed posted an Amazon charge, Monarch replaced its pending ID with a new posted ID. Notes sometimes migrated, but categories and splits did not. Order-level dedup then skipped the Amazon order forever because SQLite already contained `status='success'`. The update mutation audit was also misleading: that GraphQL selection does not request `pending`, so the decoded Go transaction serialized its zero value `false` even though the transaction-list snapshot from the same run recorded `pending=true`.

**Fix Applied:**
Pending single-charge mutations are now cached as `provisional`, not final successes. Later syncs first use the current transaction-list snapshot and then Monarch's `redirectPosted` lookup to resolve the stored pending ID to its posted replacement. Itemize compares the posted state with the exact category, notes, or splits saved in SQLite, reapplies only missing state without another LLM call, records the replacement ID, and promotes the order to `success`. A missing redirect falls back only to a unique posted amount/date match, with an exact cached-note match as a disambiguator; ambiguous candidates remain untouched. Final same-ID transactions with a non-temporary category are treated as possible manual edits and are not overwritten. Legacy successes that are still pending are converted to provisional records. Multi-charge Amazon and Walmart rows are never consolidated while any source transaction is pending.

**Verification:**
- The pending-to-posted regression and storage-transition tests failed before their fixes and pass afterward.
- Focused application, handler, and SQLite storage suites pass.
- `go test ./...` passes.
- `go test ./... -race` passes.
- `go build -o /tmp/itemize-reconciliation-check ./cmd/itemize/` passes.
- A live `-account wife -dry-run -order-id 112-6349422-6177822 -verbose` resolved pending transaction `250478322775591224` to posted replacement `250663215190083762`, detected that the cached `Auto Maintenance` state needed reapplication, and completed with `Processed=1 Skipped=0 Errors=0` without writing to Monarch or repeating categorization.

---

### 2026-07-25: Amazon sessions appeared to expire after every sync day

**Description:**
An Amazon account repeatedly failed its first sync with a sign-in redirect, then worked immediately after `itemize amazon setup -account <name>` reopened the same persistent browser profile. The saved authentication cookies were still present and their core expiration dates were months away.

**Test Case:**
```go
// internal/adapters/providers/amazon/provider_test.go:
// TestProvider_UsesGuidedSetupBrowserVersionForHealthCheck
// TestProvider_IgnoresExpiredCookiesDuringHealthCheck

// internal/adapters/providers/amazon/returns_test.go:
// TestReturnHistoryClient_UsesBrowserFingerprintAndSkipsExpiredCookies

// internal/cli/amazon_auth_test.go:
// TestSaveImportedAmazonCookies_ReplacesStaleDestinationSnapshot
// TestSaveImportedAmazonCookies_ValidatesAndPersistsBrowserFingerprintWithRefreshedCookies
```

**Root Cause:**
The guided browser profile ran Chromium 143, but `amazon-go v0.3.0` identified every later HTTP request as Chrome 120 and omitted the browser's User-Agent Client Hints. Amazon intermittently redirected that mismatched fingerprint to sign-in even while accepting the same cookie values from the current browser identity. Setup appeared to refresh expired authentication only because its real browser visit restored session trust. Cookie import also merged the browser snapshot into the previous JSON file, retaining six cookies the browser had deleted or expired, and successful validation discarded response-refreshed session tokens.

**Fix Applied:**
The reusable session fix now lives in `amazon-go v0.4.0`: browser fingerprints are saved with their cookie snapshot and replayed on later requests, expired and inapplicable cookies are excluded, browser imports replace stale snapshots, and a failed auth check cannot poison the saved session. Itemize now captures and persists the complete browser fingerprint during setup, validates with that same identity, keeps response-refreshed cookies, and atomically replaces the destination file. Order, health-check, and Return Center requests all reuse the saved fingerprint; legacy guided profiles fall back to a fingerprint derived from their validated Chromium `Last Version` file.

**Verification:**
- All five Itemize regression tests failed against the previous implementation and pass after the fix.
- `amazon-go v0.4.0` passed `make check`, its release workflow, and public Go module resolution.
- `go test ./...` passes.
- `go test ./... -race` passes.
- The unchanged `main` binary reproduced the sign-in failure immediately before the rebuilt binary ran with the same account and saved session.
- `itemize amazon -account wife -dry-run -days 14 -max 1 -verbose` with the fix fetched one order, its payment transaction, and 22 Return Center records, matched the `$18.02` Monarch transaction, and completed with `Processed=1 Skipped=0 Errors=0` without rerunning setup or writing to Monarch.

---

### 2026-07-22: Reachable infinite-loop vulnerability in `golang.org/x/text`

**Description:**
The `govulncheck` gate on PR #76 reported GO-2026-5970, an infinite loop on invalid input in `golang.org/x/text`. Itemize resolved `v0.37.0`, and the scanner found a reachable path through the CLI's Sentry-backed telemetry dependencies.

**Test Case:**
```bash
go run golang.org/x/vuln/cmd/govulncheck@v1.3.0 ./...
# Before: reports reachable GO-2026-5970 and exits nonzero.
# After: reports zero reachable vulnerabilities.
```

**Root Cause:**
The module graph selected `golang.org/x/text v0.37.0`, which predates the upstream fix in `v0.39.0`.

**Fix Applied:**
Upgraded the indirect `golang.org/x/text` dependency to `v0.39.0`.

**Verification:**
- The same `govulncheck` command that failed in CI passes locally.
- Full pre-commit and race suites pass.

---

### 2026-07-22: Transient Walmart and Monarch timeouts caused avoidable order failures

**Description:**
A production Walmart sync hit one 30-second Monarch update timeout and one 30-second Walmart ledger timeout. The Monarch multi-delivery consolidation stopped after its first idempotent update attempt. The Walmart handler then triggered a second ledger request while checking refunds; that request succeeded, but the original charge lookup had already returned an error, so the order fell back to its summary total and failed to match. The CLI nevertheless ended with `Sync completed successfully.` while reporting two errors.

**Test Case:**
```go
// internal/adapters/providers/walmart/order_multi_delivery_test.go:
// TestOrder_GetFinalCharges/retries_a_transient_ledger_timeout

// internal/application/sync/consolidator_test.go:
// TestConsolidator_ConsolidateTransactions/retries_a_transient_primary_update_timeout
// TestConsolidator_ConsolidateTransactions/resumed_consolidation_preserves_the_original_charge_note

// internal/application/sync/handlers/walmart_test.go:
// TestWalmartHandler_ProcessOrder_MultiDelivery_ResumesInterruptedConsolidation

// internal/cli/output_test.go:
// TestPrintSyncSummaryDoesNotReportSuccessWhenOrdersFailed
```

**Root Cause:**
The Walmart adapter relied on the upstream client's retry policy, which retries rate limits but not HTTP client timeouts. Consolidation made only one Monarch update attempt even though it sets the same amount and note on every attempt. Summary wording depended only on whether at least one order was processed, not whether any other order failed.

**Fix Applied:**
Walmart ledger reads and the idempotent Monarch consolidation update now retry once for network timeouts, while respecting caller cancellation and returning permanent errors immediately. Every Monarch update attempt remains in the API audit log. If an update reached Monarch but its response timed out, a later run recognizes the exact original consolidation note, finds any still-posted component transactions, preserves the note, and finishes deleting those extras before applying splits. Production summaries now say `Sync completed with N errors.` whenever the result contains errors and reserve the success message for error-free runs.

**Verification:**
- All five regression tests failed before the fix and pass after it.
- `go test ./...` passes.
- A rebuilt live dry-run recognized the interrupted `$70.28` consolidation and identified its still-posted `$64.22` component transaction.
- The authorized production repair preserved the `$70.28` primary, deleted its `$64.22` leftover, and applied two splits. It also consolidated the `$75.66` order from `$6.16 + $9.51 + $58.99`, deleted both extras, and applied two splits.
- Direct Monarch read-back returned both primary amounts, notes, and two splits each; all three deleted component IDs returned `ErrNotFound`.

---

### 2026-07-16: Completed Walmart in-store receipts were treated as payment pending

**Description:**
Walmart returned completed in-store receipts with a credit-card payment method and final total, but its separate order-ledger endpoint returned no payment methods for those receipts. Itemize treated every empty ledger as an uncharged online order and skipped the in-store purchases indefinitely as `payment pending`.

**Test Case:**
```go
// internal/adapters/providers/walmart/order_multi_delivery_test.go:
// TestOrder_GetFinalCharges/completed_in-store_order_falls_back_to_its_credit-card_total_when_ledger_is_empty
// Expected: a completed IN_STORE order with one CREDITCARD payment returns its receipt total as the bank charge.
```

**Root Cause:**
`GetFinalCharges()` assumed Walmart's order-ledger endpoint was populated for every fulfillment type. Live completed in-store orders retain their payment metadata on the order payload but have an empty ledger response.

**Fix Applied:**
When the ledger is empty, Itemize now uses the receipt total only for an `IN_STORE` order with exactly one `CREDITCARD` payment method and a positive total. Other empty-ledger orders keep the existing payment-pending behavior, avoiding unsafe guesses for split-tender or gift-card purchases.

**Verification:**
- The regression test failed before the fix with `order not yet charged (payment pending)` and passes after it.
- A live run of the rebuilt v0.2.1 source reproduced all three completed in-store receipts being skipped with an empty ledger before the fix.
- The fixed binary dry-ran all three affected receipts against live Walmart and Monarch data, matched `$9.88`, `$32.10`, and `$10.69` transactions, and finished with `Processed=3 Skipped=0 Errors=0` without writing to Monarch.

---

### 2026-07-17: Amazon refund credits remained in the temporary category

**Description:**
Amazon refund credits could be fetched from Monarch but Itemize did not have an authoritative source connecting a refund amount to its returned item. The Amazon provider claimed refund support while its normal payment-transaction endpoint supplied no usable refund entries, leaving positive credits in the temporary Amazon category.

**Root Cause:**
Amazon exposes return-created date, refund total, order ID, RMA, ASIN, item, and status in the Return Center rather than the normal order-payment ledger. The refund-issued date is on each return status page and its sentence is split across HTML elements. Monarch also stored the temporary category with repeated whitespace, which a literal category-name comparison rejected.

**Fix Applied:**
Itemize now reads the Return Center and status pages directly with saved account cookies, parses the explicit refund-issued date, and adapts a single-item return into a refund order. Normal Amazon sync matches only positive, non-pending, unsplit, temporary/uncategorized Monarch credits using amount and issued date. A unique credit is categorized from the returned item. Indistinguishable same-date/same-amount credits are updated only when Amazon record count equals Monarch credit count and every returned item independently resolves to the same category; their shared note explicitly says the bank feed cannot identify the individual credit-to-item mapping. Multi-item returns without an Amazon allocation and all other ambiguous cases remain untouched.

**Verification:**
- Issued-date extraction, quoted-cookie normalization, whitespace-normalized temporary categories, unique matching, ambiguity rejection, calendar-day lookback, and invariant-category groups have regression tests that failed before their fixes.
- A full wife-account dry-run reported `Amazon refunds: Categorized=4 Left untouched=0` before production writes.
- The production run categorized the `$11.36` credit as `Kid Needs`, the `$165.95` credit as `Kid Wants`, and both `$14.41` credits as `Kid Needs` with a truthful two-return group note.
- A fresh Monarch query after the run confirmed all four transaction IDs, categories, and notes.

---

### 2026-07-16: Browser-exported Amazon cookie produced an invalid Cookie header warning

**Description:**
Amazon's browser profile can export a cookie whose value retains surrounding quotes. Go's HTTP client stripped those bytes while constructing the direct Return Center request and emitted a warning on every return-ledger fetch.

**Test Case:**
`TestNormalizeReturnCookieValueUnquotesBrowserCookie` reproduces the quoted browser-cookie value and requires the normalized HTTP cookie to retain the exact inner value.

**Fix Applied:**
The read-only Amazon return-history client now decodes a syntactically quoted cookie value before adding it to the request. Ordinary unquoted cookie values are unchanged.

**Verification:**
The regression test failed before the helper existed and passes after the fix. A live `itemize amazon returns -account wife` fetch completed without the invalid-cookie warning.

---

### 2026-07-15: Walmart detail requests were rejected with HTTP 456

**Description:**
Walmart purchase history succeeded, but itemize then sent an obsolete request profile for every order-detail lookup. Walmart rejected those calls with HTTP 456, and itemize continued through the remaining history, repeating a session-level failure for orders it would later discard because of `-max`.

**Test Case:**
```go
// internal/adapters/providers/walmart/provider_test.go:
// TestProvider_FetchOrders_WithMaxOrders
// Expected: -max truncates summaries before any detail requests.

// TestProvider_FetchOrders_PassesPurchaseHistoryGroupID
// Expected: the summary groupId is forwarded to getOrder.

// TestProvider_FetchOrders_StopsOnBotChallenge
// Expected: ErrBotChallenge stops the detail loop after one request.
```

**Root Cause:**
Itemize used `walmart-client-go/v2 v2.1.0`, whose `getOrder` hash, GraphQL variables, user agent, Walmart platform version, and tracing headers no longer matched the web client. Cookie refresh merged snapshots, so expired WAF cookies could also survive. The itemize provider ignored each HTTP 456 as an order-specific failure, did not pass the purchase-history `groupId`, and applied `MaxOrders` only after fetching every detail response.

**Fix Applied:**
Upgraded to `walmart-client-go/v2 v2.2.1`, which captures the live browser request profile, replaces stale cookie snapshots, preserves response-cookie path scope, forwards group IDs, and exposes `ErrBotChallenge`. Itemize now removes active/unfinalized summaries and truncates the remaining deduplicated summaries before detail calls, calls `GetOrderWithGroup`, and returns immediately when Walmart challenges the browser session.

**Verification:**
- The four regression tests failed before their fixes and pass after them.
- The walmart client performed a live read-only `getOrder` with the captured order/group ID and returned 17 items.
- A second live client sequence fetched purchase history and then a completed in-store order with 4 items, confirming path-scoped history cookies no longer poison detail requests.
- `./itemize walmart -dry-run -days 14 -max 1 -verbose` skipped the active `PLACED` summary, issued exactly one completed-order detail request, exited successfully, and logged no HTTP 456 response.

---

### 2026-07-16: Amazon setup rejected fresh logins and failed auth checks corrupted saved cookies

**Description:**
`itemize amazon setup -account <name>` could open an authenticated Amazon browser profile but fail before saving its cookies with `unexpected end of JSON input`. A later sync with stale cookies then allowed `amazon-go` to auto-save cookies from Amazon's sign-in response before the health check reported the authentication failure, overwriting part of the previously saved cookie set.

**Root Cause:**
The setup validator created an empty temporary file and passed that existing file to `amazon-go`, whose cookie store attempted to parse it as JSON. The provider also used `amazon-go`'s default auto-save behavior during health checks, even though a sign-in response is not a successful cookie refresh.

**Fix Applied:**
The validator now removes the reserved temporary file before constructing its isolated validation client. The provider disables automatic cookie persistence and explicitly saves updated cookies only after successful order or order-detail fetches, leaving failed health checks read-only.

**Verification:**
- `TestValidateImportedAmazonCookies_ReachesAuthCheck` reproduces the empty-file parse failure.
- `TestProvider_FailedHealthCheckDoesNotOverwriteSavedCookies` simulates an Amazon sign-in response that attempts to replace the session token.
- Successful fetch and detail tests verify that legitimate cookie refreshes are still persisted.

---

### 2026-07-10: Walmart refunds lacked item-level categorization

**Description:**
Walmart ledger credits were ignored, leaving the matching Monarch refund uncategorized. The typed Walmart client also discarded the `returnId` metadata that identifies the refunded item in the order response.

**Fix Applied:**
Match a supported single refund to its positive Monarch credit, use `walmart-client-go/v2 v2.1.0` to extract its typed `returnId` item from the existing order response, and categorize/note only that item. Ambiguous or multi-refund orders remain untouched.

**Verification:**
- Regression tests cover `returnId` extraction and item-only categorization.
- `./itemize walmart -dry-run -force -days 14 -order-id 200014872726122 -verbose` identified the Chobani Coffee Creamer and dry-ran the `$5.58` credit update.

---

### 2026-07-11: Walmart ledger charge lines did not always match Monarch posting groups

**Description:**
Two Walmart orders were repeatedly skipped even though their card transactions had posted in Monarch. Walmart's order ledger reported multiple `FINAL_CHARGES`, but Monarch/Plaid posted the same card activity as a combined transaction or as a different grouping. The strict Walmart multi-delivery path required every ledger charge line to have its own Monarch transaction, so it skipped posted orders as if transactions were missing.

The same sync also processed byte-identical duplicate Walmart order summaries, producing duplicate ledger snapshots and duplicate errors for the same order IDs.

**Test Case:**
```go
// internal/application/sync/handlers/walmart_test.go:
// TestWalmartHandler_ProcessOrder_MultiDelivery_FallsBackToAggregateTransaction
// Ledger charges $42.16 + $8.99 should match a single Monarch transaction for $51.15.

// internal/application/sync/handlers/walmart_test.go:
// TestWalmartHandler_ProcessOrder_MultiDelivery_FallsBackToAggregateSubset
// Ledger charges $0.01 + $4.08 + $71.52 should match Monarch transactions $0.01 + $75.60.

// internal/adapters/providers/walmart/provider_test.go:
// TestDedupeOrderSummariesByID
// Duplicate Walmart order summaries should be collapsed before fetching/processing details.

// internal/domain/matcher/subset_test.go:
// TestSubsetSummingTo_PrefersExactTotalOverSmallerToleratedSubset
// An exact $9.99 + $0.01 subset must beat a single $9.99 transaction for a $10.00 target.
```

**Root Cause:**
The Walmart handler assumed `FINAL_CHARGES` ledger lines were always one-to-one with Monarch/Plaid transactions. In practice, the ledger lines are Walmart-side final charge entries, while the bank feed can post the same total as one card transaction or a different subset grouping. The Walmart purchase-history response can also include duplicate summaries for the same `orderId`. The subset matcher also returned the first valid, smallest subset, which could select a one-cent-off singleton before considering a later exact aggregate.

**Fix Applied:**
The Walmart multi-delivery path still tries exact per-charge matching first. If that fails, it now falls back to matching Monarch purchase transaction(s) whose absolute amounts sum to the ledger charge total. A single aggregate match is split directly; multiple aggregate matches are consolidated using the ledger charge total, then split. The subset matcher now ranks valid candidates by amount difference before transaction count, so exact totals beat tolerated near-matches. Walmart order summaries are deduped by `orderId` before fetching full order details.

**Verification:**
- New regression tests fail before the fix and pass after.
- `go test ./internal/application/sync/handlers ./internal/adapters/providers/walmart -run 'TestWalmartHandler_ProcessOrder_MultiDelivery_FallsBack|TestDedupeOrderSummariesByID' -count=1` passes.
- `go test ./...` passes.
- `go build -o itemize ./cmd/itemize/` passes.
- A live read-only Monarch query confirmed the affected transactions were posted, unsplit, and grouped as `$51.15` and `$75.60 + $0.01`, with no hidden `$42.16`, `$8.99`, `$71.52`, or `$4.08` transactions.
- Temp-DB live dry-runs for `200015335172701` and `200015072601480` both completed with `Processed=1 Skipped=0 Errors=0`. The fetch logs showed Walmart still returned 9 order summaries, deduped to 7 fetched orders.

---

### 2026-07-08: Amazon auth recovery leaked amazon-go and ignored positional accounts

**Description:**
Running `./itemize amazon amazon-wife` looked like it selected the `amazon-wife` cookie account, but the extra positional argument was silently ignored and the sync used the default Amazon account. When cookies were expired, the recovery message then told users to run `amazon-go import-browser-profile`, a command that is not available in a fresh itemize checkout or binary install.

**Test Case:**
```go
// internal/cli/providers_test.go: TestResolveAmazonAccount_UsesSinglePositionalAccount
// internal/adapters/providers/amazon/provider_test.go: TestProvider_FetchOrdersReturnsHealthCheckError
// Expected: positional Amazon account is honored, ambiguous extras are rejected,
// and auth failures point at `itemize amazon -import-browser-profile`.
```

**Fix Applied:**
Added an itemize-native Amazon cookie import path:
`itemize amazon -import-browser-profile <profile-dir> [-account <name>]`.
The CLI now resolves a single positional Amazon account as shorthand for `-account`, rejects ambiguous extra arguments, and lets `-cookie-file` override `AMAZON_COOKIE_FILE` so suggested recovery commands are runnable.

**Verification:**
- `go test ./internal/adapters/providers/amazon ./internal/cli` passes.
- `go test ./...` passes.

---

### 2026-07-08: Costco split success could be overwritten by later no-match failure

**Description:**
A Costco receipt could mutate Monarch successfully, then later appear in SQLite as `failed: no matching transaction found`. After Monarch splits a parent transaction, the original one-row `$total` transaction may no longer be visible to the simple exact matcher, and a retry could replace the local success summary with a failed row. That destroyed the audit trail needed to prove what happened.

**Test Case:**
```go
// internal/infrastructure/storage/storage_test.go: TestStorage_SaveRecord_DoesNotDowngradeSuccessWithFailure
// Expected: a later failed retry cannot overwrite an existing non-dry-run success summary.

// internal/infrastructure/storage/storage_test.go: TestStorage_SaveRecord_AppendsAttemptHistory
// Expected: both the original success and later failure remain queryable in processing_attempts.

// internal/application/sync/handlers/simple_test.go: TestSimpleHandler_ProcessOrder_ReconcilesAlreadySplitTransactions
// Expected: if same-day Costco rows sum to the receipt total and notes match receipt items,
// itemize records the order as already processed instead of reporting no match.
```

**Root Cause:**
`processing_records` was a single mutable row per order and `SaveRecord` used `INSERT OR REPLACE`. Normal handler mutations (`UpdateTransaction` and `UpdateSplits`) were not logged in `api_calls`, and failure records did not store the same raw order/debug payload as success records. The system could therefore reach a split/updated state in Monarch while retaining only a later failed local summary.

**Fix Applied:**
Added append-only `processing_attempts`, `order_transactions`, match diagnostics, and mutation metadata. `SaveRecord` now appends every attempt and refuses to downgrade an existing real success to failed/pending. Failure and pending records now include raw order audit data. The Monarch adapter logs all transaction updates/split updates, and the simple handler can reconcile already-split Costco-style rows before emitting a no-match failure.

**Verification:**
- `go test ./internal/infrastructure/storage ./internal/application/sync/handlers ./internal/application/sync -run 'TestStorage_SaveRecord_DoesNotDowngradeSuccessWithFailure|TestStorage_SaveRecord_AppendsAttemptHistory|TestStorage_OrderTransactions_MultipleRowsPerOrder|TestSimpleHandler_ProcessOrder_ReconcilesAlreadySplitTransactions|TestMonarchAdapter_LogAPICallIncludesOrderAndTransaction' -count=1` passes.
- `go test ./...` passes.

**Follow-up Audit Hardening:**
Added provider fetch snapshots and pre-call Monarch mutation intent logs so future investigations can distinguish "we intended to write this" from "the write completed" and can inspect the provider/Monarch fetch payloads that led to a decision.

**Follow-up Verification:**
- `TestStorage_ProviderFetchLog_RoundTrip` verifies provider fetch logs are durable.
- `TestOrchestrator_fetchOrders_LogsProviderFetch` verifies provider order fetches are logged by the orchestrator.
- `TestMonarchAdapter_LogAPICallRecordsIntentAndCompletion` verifies mutation intent and completion are recorded separately.

---

### 2026-07-02: Dependabot PR tests failed because Codecov upload required a token

**Description:**
Dependabot PRs showed the `Test` CI job as failed even when the Go test command passed. The failure came from the Codecov upload step, which ran with `fail_ci_if_error: true` but did not receive `CODECOV_TOKEN` on Dependabot pull requests, causing Codecov to return `Token required because branch is protected`.

**Test Case:**
```go
// internal/ci/workflow_test.go: TestCodecovUploadSkippedForDependabotPRs
// Expected: the Codecov upload step is guarded so Dependabot pull requests skip it.
// Actual before fix: the step only checked matrix.go-version and ran on Dependabot PRs.
```

**Root Cause:**
The workflow treated coverage upload as part of the `Test` job for every pull request. Dependabot PRs do not have the normal repository secret available for Codecov token-authenticated uploads, so an auxiliary reporting step made the test job look red despite passing tests.

**Fix Applied:**
Updated `.github/workflows/ci.yml` so the Codecov upload step still runs on pushes and normal PRs, but skips pull requests opened by `dependabot[bot]`.

**Verification:**
- `TestCodecovUploadSkippedForDependabotPRs` failed before the workflow change and passes after.
- `go test ./...` passes.

---

### 2026-07-05: Amazon shipment matching double-counted quantities

**Description:**
During review of the Amazon Go provider swap, `GetItemsForCharge` treated `ParsedOrderItem.Price` as a unit price when estimating shipment subtotals. The Amazon adapter stores `Price` as the line total, so quantity greater than 1 could cause shipment matching to choose the wrong shipment for a bank charge once shipment data is present.

**Test Case:**
```go
// internal/adapters/providers/amazon/order_test.go: TestGetItemsForChargeUsesLineTotalsForShipmentMatching
// A shipment with Price=80 and Quantity=2 should estimate from $80, not $160.
// Expected: a charge near $84.80 matches the repeated-item shipment.
```

**Fix Applied:**
Shipment matching now sums item line totals directly instead of multiplying by quantity again.

**Verification:**
- `go test ./internal/adapters/providers/amazon -run TestGetItemsForChargeUsesLineTotalsForShipmentMatching -count=1` passes.
- `go test ./...`, `go test ./... -race`, and an Amazon dry-run pass.

---

### 2026-07-01: Amazon Go provider could silently treat expired cookies as zero orders

**Description:**
While swapping Amazon from the npm scraper to `amazon-go`, a dry-run over 365 days returned `Processed=0 Skipped=0 Errors=0` even though Monarch had Amazon transactions in the same window. The underlying Amazon page was an `Amazon Sign-In` response, so itemize should fail clearly instead of reporting an apparently successful empty sync.

**Test Case:**
```go
// internal/adapters/providers/amazon/provider_test.go: TestProvider_FetchOrdersReturnsHealthCheckError
// HealthCheck() returns an auth error before fetching orders.
// Expected: FetchOrders returns the auth error and login command.
```

**Root Cause:**
The provider fetch path trusted `FetchOrders` directly. The Go client can return no orders when a cookie jar is stale unless auth is checked first, which hides the stale-session problem from the CLI.

**Fix Applied:**
The Amazon provider now calls `HealthCheck()` before order fetches and wraps failures with the relevant browser-profile import command. Itemize now consumes `amazon-go v0.3.0`, which includes the parser/auth detection fix for the `Amazon Sign-In` title variant.

**Verification:**
- `TestProvider_FetchOrdersReturnsHealthCheckError` passes.
- With `amazon-go v0.3.0`, `./itemize amazon -dry-run -days 365 -max 1 -account erick -verbose` now fails with an expired-cookie auth message instead of reporting zero orders.
- `go test ./...` and `go test ./... -race` pass.

---

### 2026-07-01: Release binaries would panic on startup — cgo sqlite driver incompatible with cross-compiled builds

**Description:**
While building a GoReleaser release pipeline, discovered that setting `CGO_ENABLED=0` (required to cross-compile darwin/linux × amd64/arm64 binaries from a single build host) causes `mattn/go-sqlite3` to compile a no-op stub instead of failing the build. The resulting binary builds successfully but panics the instant it tries to open the database:
```
Failed to initialize storage: failed to enable foreign keys: Binary was compiled with 'CGO_ENABLED=0', go-sqlite3 requires cgo to work. This is a stub
```
Every release binary built this way would have been completely non-functional.

**Test Case:**
```bash
CGO_ENABLED=0 go build -o itemize-nocgo ./cmd/itemize/   # builds without error
./itemize-nocgo walmart -dry-run -days 1                  # panics on storage init
```

**Root Cause:**
`mattn/go-sqlite3` wraps the SQLite C library via cgo. When cgo is disabled it falls back to a stub implementation (guarded by Go build tags) that compiles but is non-functional at runtime. Since Go's `go build` doesn't fail on this, the bug is silent until the binary actually runs.

**Fix Applied:**
Replaced `github.com/mattn/go-sqlite3` with `modernc.org/sqlite`, a pure-Go SQLite implementation that requires no cgo. Changed the `database/sql` driver name from `"sqlite3"` to `"sqlite"` in `internal/infrastructure/storage/sqlite.go` and `migrations_test.go` (the goose dialect string stays `"sqlite3"` — that's the SQL-syntax dialect, unrelated to the driver name). This also surfaced a second, pre-existing bug: `modernc.org/sqlite` is stricter than `mattn/go-sqlite3` about scanning SQL `NULL` into a non-nullable Go `string` field — `SearchItems`'s `date(p.order_date)` could return `NULL` and was previously silently coerced to `""` by the old driver. Fixed by wrapping with `COALESCE(date(p.order_date), '')` in the query.

**Verification:**
- `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ./cmd/itemize/` now cross-compiles cleanly.
- `go test ./... -race` passes, including the previously-failing `TestStorage_SearchItems` subtests.
- Manually reproduced the original panic against the old driver before the fix, confirmed it's gone after.

---

### 2026-05-31: Amazon charge validation incorrectly rejects orders with non-reducing non-bank entries

**Description:**
`itemize amazon -dry-run` emitted `WARN: Charge validation failed ... bank charges ($68.86) exceed expected ($61.87) by $6.99` and skipped the order. The $6.99 was a non-bank transaction entry (promotional credit / reward earned) that appears in Amazon's transaction list with no card digits but does NOT actually reduce the card charge. The validator subtracted it from the order total to compute `expectedSum`, making the real bank charge look like an overcharge.

**Test Case:**
```go
// validator/charges_test.go: TestValidateCharges_BankMatchesOrderTotalWithNonBankEntry
// bankCharges=[68.86], orderTotal=68.86, nonBankAmount=6.99
// Expected: valid (bank charge equals full order total)
// Actual before fix: invalid ("bank charges exceed expected by $6.99")
```

**Root Cause:**
`ValidateCharges` only checked `bankSum ≈ orderTotal - nonBankAmount`. When a non-bank entry doesn't reduce the card charge (e.g. rewards earned, promotional accounting), the formula underestimates what the bank should receive.

**Fix Applied:**
Added a secondary check in `ValidateCharges`: if `bankSum ≈ orderTotal` (within 2¢ tolerance), the validation passes regardless of the non-bank amount. The bank charged the full order total, which is a valid scenario.

**Verification:**
- `TestValidateCharges_BankMatchesOrderTotalWithNonBankEntry` now passes.
- All existing validator tests continue to pass.

---

### 2026-05-31: Amazon gift-card-only orders cause handler error instead of skip

**Description:**
`itemize amazon -dry-run` emitted `ERROR: Handler error order_id=112-4444156-8489869 error=failed to get bank charges: no bank charges found (order paid entirely with gift cards/points)`. Orders paid entirely with gift cards/points have no bank transaction in Monarch to match, so they should be silently skipped — not crash the handler.

**Test Case:**
```go
// handlers/amazon_test.go: TestAmazonHandler_ProcessOrder_FullyGiftCardOrder
// GetFinalCharges() returns ErrGiftCardOrder
// Expected: result.Skipped=true, no error returned
// Actual before fix: returned a fatal error, logged as ERROR
```

**Root Cause:**
`GetFinalCharges()` returned a plain `fmt.Errorf(...)` for this case instead of a sentinel error. The handler only checked `errors.Is(err, ErrPaymentPending)` and treated everything else as a fatal error.

**Fix Applied:**
Introduced `ErrGiftCardOrder` sentinel in `amazon/order.go` and updated `GetFinalCharges()` to return it. The handler now checks `errors.Is(err, ErrGiftCardOrder)` and skips the order with reason `"paid entirely with gift cards/points"`.

**Verification:**
- `TestAmazonHandler_ProcessOrder_FullyGiftCardOrder` now passes.
- `TestOrder_GetFinalCharges_OnlyGiftCard` updated to use `errors.Is(err, ErrGiftCardOrder)`.
- All existing tests continue to pass.

---

### 2026-05-31: Costco mixed-tender receipts matched against full receipt total

**Description:**
Costco in-warehouse receipts can be paid with multiple tenders, such as part Costco Visa and part cash/rebate. Itemize matched the full receipt total against Monarch, so mixed-tender receipts were skipped when Monarch only had the card-funded portion.

**Test Case:**
```go
// provider_test.go: TestConvertReceipt_MixedTenderUsesCardAmount
// Receipt total is $150.00, paid $100.00 by COSTCO VISA and $50.00 cash.
// Expected: order total is $100.00 and items/subtotal/tax are scaled to the card-paid portion.
// Actual before fix: order total remained $150.00, so no Monarch transaction matched.
```

**Root Cause:**
`convertReceipt` always used `receipt.Total` for `Order.GetTotal()`. For mixed tender purchases, the matchable Monarch transaction is the bank-card tender amount, not the full Costco receipt total.

**Fix Applied:**
Added Costco tender detection for bank-card payments, use the card tender total as the order total when present, and proportionally allocate item prices, subtotal, and tax to that card-paid amount.

**Verification:**
- New test `TestConvertReceipt_MixedTenderUsesCardAmount` fails before the fix and passes after.
- Existing Costco discount-netting tests pass.
- `go test ./...` passes.
- Temporary-db dry-run for receipt `21134300601232605091211` matched Monarch transaction `243571290918193554` at `$209.65`.

---

### 2026-05-24: Costco discount applied by description instead of item number

**Description:**
Some Costco receipt line items reference their parent via description (e.g. `/AAA BATTERY`) rather than item number (e.g. `/1234567`). The discount lookup only checked the item-number map, so these discounts were logged as "orphaned" and silently dropped, leaving the item price too high.

**Test Case:**
```go
// provider_test.go: "discount references parent by description instead of item number"
// Discount item has ItemDescription01 = "/AAA BATTERY"; parent has ItemNumber "379938"
// Expected: discount of -$2.50 applied → price $12.49
// Actual before fix: price remained $14.99, WARN logged
```

**Root Cause:**
`convertReceipt` built a single `itemMap` keyed by `ItemNumber`. `GetParentItemNumber()` strips the leading `/`, returning `"AAA BATTERY"` — a string that never matches a numeric key.

**Fix Applied:**
Added a parallel `descMap` keyed by uppercased `ItemDescription01`. When the item-number lookup misses, fall back to the description map before declaring the discount orphaned.

**Verification:**
- New test `discount references parent by description instead of item number` passes.
- All existing discount-netting tests continue to pass.
- `go test ./... -race` green.

---

### 2026-07-17: Imported Amazon cookies lacked explicit request security attributes

**Description:**
The Amazon Return Center client correctly reused browser-exported cookies over HTTPS, but the imported `http.Cookie` values did not explicitly carry `Secure`, `HttpOnly`, or `SameSite` attributes. The security scan therefore rejected the release candidate.

**Test Case:**
`TestNormalizeReturnCookieValueSecuresAndUnquotesBrowserCookie` first reproduced the issue by asserting that a quoted browser cookie is both normalized and marked with conservative security attributes.

**Root Cause:**
The normalization helper only unquoted the stored value. Browser-export metadata is not guaranteed to include every Go security field even though this client sends the cookie only to Amazon over HTTPS.

**Fix Applied:**
The helper now marks imported cookies `Secure`, `HttpOnly`, and `SameSite=Lax` before adding them to Return Center requests. `http.Request.AddCookie` still serializes only the cookie name and value, so authentication behavior is unchanged.

**Verification:**
- The regression test failed before the fix and passes after it.
- gosec v2.27.1 reports zero findings.
- Return Center error-path and refund safety tests cover authentication, malformed data, ambiguity, grouping, and write failures.

---

### 2026-07-17: Indistinguishable Amazon refund groups were not deduplicated

**Description:**
Successfully categorized same-day, same-amount Amazon refund groups were counted but not saved to Itemize's processing ledger. Later syncs therefore reconsidered the same returns and warned that no temporary credits remained.

**Test Case:**
`TestProcessAmazonReturnsGroupsIndistinguishableCredits` first reproduced the issue by requiring both Amazon RMA IDs to be marked processed while verifying that no individual credit-to-item association was stored.

**Root Cause:**
The single-refund path called `recordSuccessWithResult`, but the group path only incremented `RefundProcessedCount`.

**Fix Applied:**
The group path now records each authoritative Amazon return as successfully processed. It deliberately removes the individual transaction from the audit result so the database does not claim a mapping that Amazon and the bank feed cannot prove.

**Verification:**
- The regression test failed before the fix and passes after it.
- Both RMA IDs participate in normal deduplication.
- No Monarch transaction association is stored for either indistinguishable item.

---

### 2026-07-17: Amazon order-id runs fetched every order before filtering

**Description:**
An `itemize amazon -order-id ...` run still paginated the entire Amazon order history and fetched transaction details for every order. Targeted recovery runs took minutes and could cause Amazon to expire the session before reaching the requested order.

**Test Case:**
`TestOrchestrator_fetchOrdersUsesDirectLookupForOrderID` first reproduced the issue by requiring `GetOrderDetails` for the requested ID and proving `FetchOrders` was not called.

**Root Cause:**
The order-id filter was applied in the processing loop, after the bulk provider fetch had already completed.

**Fix Applied:**
The orchestrator now uses the provider's direct `GetOrderDetails` operation whenever `Options.OrderID` is set, while preserving provider-fetch audit logging.

**Verification:**
- The regression test failed before the fix and passes after it.
- Existing bulk-fetch and provider-fetch audit tests remain green.

---

### 2025-09-01: No bugs discovered yet
The project was developed using strict TDD methodology from the start, preventing bugs through test-first development.

---

## Template for Future Bug Fixes

### Date: YYYY-MM-DD: Bug Title

**Description:**
Brief description of the bug and its impact.

**Test Case:**
```go
func TestBugScenario(t *testing.T) {
    // Test that reproduces the bug
}
```

**Root Cause:**
Explanation of why the bug occurred.

**Fix Applied:**
```go
// Code changes that fixed the bug
```

**Verification:**
- Test now passes
- No regression in other tests
- Manual testing confirmed

**Commit:** `commit-hash`

---

## Bug Prevention Strategies

1. **Always write tests first** (TDD)
2. **Test edge cases and error conditions**
3. **Use static analysis tools**
4. **Code reviews before merging**
5. **Integration testing for complex flows**
6. **Monitor production for unexpected errors**

## Common Bug Categories to Watch

### Input Validation
- Missing validation
- Incorrect validation rules
- Type conversion errors

### Concurrency
- Race conditions
- Deadlocks
- Incorrect mutex usage

### Error Handling
- Unhandled errors
- Incorrect error types
- Missing error context

### Integration
- API contract mismatches
- Timeout issues
- Retry logic failures

### Performance
- Memory leaks
- Inefficient queries
- N+1 problems
