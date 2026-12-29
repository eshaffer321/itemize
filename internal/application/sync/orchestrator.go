package sync

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// handleResult processes the result from a provider handler and records success/error
// Returns (processed, skipped, report, error)
func (o *Orchestrator) handleResult(
	order providers.Order,
	result *handlers.ProcessResult,
	err error,
	monarchCategories []*monarch.TransactionCategory,
	opts Options,
) (bool, bool, *OrderReport, error) {
	now := o.nowTime()
	report := buildOrderReportAt(order, result, err, categoryNameLookup(monarchCategories), now)
	report.ReviewThreshold = o.reviewThreshold()

	if err != nil {
		o.logger.Error("Handler error", "order_id", order.GetID(), "error", err)
		if result != nil && result.Processed {
			// Primary purchase already wrote to Monarch (for example a mixed
			// Walmart order whose refund subsequently failed). Persist the
			// committed purchase so dedup and `itemize undo` stay accurate,
			// while still returning err so the run fails loudly.
			if saveErr := o.persistCommittedResult(order, result, opts, now); saveErr != nil {
				err = errors.Join(err, wrapLedgerSaveError(opts.DryRun, saveErr))
				report.Reason = singleLineError(err)
				return false, false, &report, err
			}
			return true, false, &report, err
		}
		if !opts.DryRun {
			var unfinished *handlers.UnfinishedMergeError
			var merge *handlers.UnfinishedMerge
			if errors.As(err, &unfinished) {
				merge = &unfinished.UnfinishedMerge
			}
			o.recordError(order, err.Error(), nil, merge)
		}
		return false, false, &report, err
	}
	if result != nil {
		for _, sr := range result.SkippedReviews {
			o.rollbackReview(sr)
		}
	}
	if result.QuitRequested {
		o.quit = true
	}
	if handlers.IsUserSkip(result) {
		// A user skip is not an error and must not be recorded as processed:
		// the order stays eligible for the next run.
		o.logger.Info("Order skipped during review", "order_id", order.GetID())
		o.rollbackReview(result.Review)
		return false, true, &report, nil
	}
	if result.Skipped {
		if handlers.IsAlreadySplit(result) {
			o.logger.Debug("Order skipped (already has splits)", "order_id", order.GetID())
			if !opts.DryRun {
				txID := ""
				if result.Transaction != nil {
					txID = result.Transaction.ID
				}
				o.resolveUnmatched(order.GetID(), txID, now)
			}
			return false, true, &report, nil
		}
		if IsPermanentSkipReason(result.SkipReason) {
			o.logger.Info("Order skipped (no bank transaction expected)", "order_id", order.GetID(), "reason", result.SkipReason)
			if !opts.DryRun && o.storage != nil && result.FullNonBankCoverage {
				stored, err := o.storage.GetRecord(order.GetID())
				if err != nil {
					wrapped := fmt.Errorf("load processing record: %w", err)
					report.Outcome = OutcomeError
					report.Reason = wrapped.Error()
					return false, false, &report, wrapped
				}
				if stored != nil {
					info, infoErr := stored.GetMultiDeliveryInfo()
					if infoErr != nil {
						wrapped := fmt.Errorf("decode processing record merge info: %w", infoErr)
						report.Outcome = OutcomeError
						report.Reason = wrapped.Error()
						return false, false, &report, wrapped
					}
					if info != nil && info.UnfinishedMerge {
						o.logger.Warn("Keeping record/unmatched state on permanent skip because order has an unfinished merge",
							"order_id", order.GetID(),
							"reason", result.SkipReason)
						return false, true, &report, nil
					}
				}
				orderTxns, err := o.storage.GetOrderTransactions(order.GetID())
				if err != nil {
					wrapped := fmt.Errorf("load order transactions: %w", err)
					report.Outcome = OutcomeError
					report.Reason = wrapped.Error()
					return false, false, &report, wrapped
				}
				if hasActiveOrderTransaction(orderTxns) {
					o.logger.Warn("Keeping pending/unmatched state on permanent skip because order has active Monarch transaction rows",
						"order_id", order.GetID(),
						"reason", result.SkipReason)
					return false, true, &report, nil
				}
				// Transition processing_records before dismissing unmatched_orders so a failed
				// SaveRecord keeps both retryable; if dismissal fails after SaveRecord succeeds,
				// skipped records are not suppressed by Layer 1 dedup so the next sync retries it.
				if stored != nil && !stored.DryRun && stored.Status == "pending" &&
					IsUnmatchedSkipReason(stored.ErrorMessage) {
					if err := o.recordSkipped(order, result.SkipReason); err != nil {
						wrapped := fmt.Errorf("save skipped processing record: %w", err)
						report.Outcome = OutcomeError
						report.Reason = wrapped.Error()
						return false, false, &report, wrapped
					}
				}
				if err := o.dismissUnmatched(order.GetID(), result.SkipReason, now); err != nil {
					wrapped := fmt.Errorf("dismiss unmatched order: %w", err)
					report.Outcome = OutcomeError
					report.Reason = wrapped.Error()
					return false, false, &report, wrapped
				}
			}
			return false, true, &report, nil
		}
		if IsUnmatchedSkipReason(result.SkipReason) {
			if o.isDismissedUnmatched(order.GetID(), opts.Force) {
				o.logger.Debug("Order skipped (dismissed unmatched)", "order_id", order.GetID())
				report.Outcome = OutcomeSkipped
				report.Reason = "dismissed unmatched"
				return false, true, &report, nil
			}
			if report.Outcome == OutcomeUnmatched {
				o.logger.Info("Order unmatched past grace window", "order_id", order.GetID(), "reason", result.SkipReason)
			} else {
				o.logger.Info("Order awaiting Monarch transaction", "order_id", order.GetID(), "reason", result.SkipReason)
			}
			// Persist refund review choices before the dry-run gate and any
			// ledger-save error return, matching persistCommittedResult: the
			// refund credit was already categorized (and written on live runs).
			for _, refund := range result.Refunds {
				o.persistReview(refund.Review)
			}
			if !opts.DryRun {
				alreadySynced := false
				if o.storage != nil {
					stored, err := o.storage.GetRecord(order.GetID())
					if err != nil {
						wrapped := fmt.Errorf("load processing record: %w", err)
						report.Outcome = OutcomeError
						report.Reason = wrapped.Error()
						return false, false, &report, wrapped
					}
					alreadySynced = isSynced(stored)
				}
				if !alreadySynced {
					o.recordUnmatched(order, opts.Account, opts.Force, result, now)
					o.recordPending(order, result.SkipReason)
				}
				if len(result.Refunds) > 0 {
					if saveErr := o.recordPendingRefundTransactions(order, result); saveErr != nil {
						wrapped := wrapLedgerSaveError(opts.DryRun, saveErr)
						report.Outcome = OutcomeError
						report.Reason = wrapped.Error()
						return false, false, &report, wrapped
					}
				}
			}
			return false, true, &report, nil
		}
		o.logger.Warn("Order skipped", "order_id", order.GetID(), "reason", result.SkipReason)
		if !opts.DryRun {
			o.recordError(order, result.SkipReason, result, nil)
		}
		return false, false, &report, fmt.Errorf("skipped: %s", result.SkipReason)
	}
	if result.Processed {
		if saveErr := o.persistCommittedResult(order, result, opts, now); saveErr != nil {
			wrapped := wrapLedgerSaveError(opts.DryRun, saveErr)
			report.Outcome = OutcomeError
			report.Reason = wrapped.Error()
			return false, false, &report, wrapped
		}
	}
	return result.Processed, result.Skipped, &report, nil
}

func wrapLedgerSaveError(dryRun bool, err error) error {
	if dryRun {
		return fmt.Errorf("record dry-run result: %w", err)
	}
	return fmt.Errorf("monarch updated, but %w", err)
}

func singleLineError(err error) string {
	return strings.ReplaceAll(err.Error(), "\n", "; ")
}

func hasActiveOrderTransaction(txns []storage.OrderTransaction) bool {
	for _, ot := range txns {
		if ot.SupersededAt == "" && ot.TransactionID != "" {
			return true
		}
	}
	return false
}

func (o *Orchestrator) persistCommittedResult(
	order providers.Order,
	result *handlers.ProcessResult,
	opts Options,
	now time.Time,
) error {
	// Pass the full result to capture audit trail data (category, notes, transaction, etc.)
	saveErr := o.recordSuccessWithResult(order, result.Transaction, result.Splits, opts.DryRun, result)
	if saveErr == nil && !opts.DryRun {
		txID := ""
		if result.Transaction != nil {
			txID = result.Transaction.ID
		}
		o.resolveUnmatched(order.GetID(), txID, now)
	}
	// Persist overrides only now that the Monarch write succeeded.
	o.persistReview(result.Review)
	for _, refund := range result.Refunds {
		o.persistReview(refund.Review)
	}
	return saveErr
}

// processOrderWithReport processes a single order, matching it to a transaction
// and creating splits, returning (processed, skipped, report, error).
func (o *Orchestrator) processOrderWithReport(
	ctx context.Context,
	order providers.Order,
	providerTransactions []*monarch.Transaction,
	usedTransactionIDs map[string]bool,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	opts Options,
) (bool, bool, *OrderReport, error) {
	ctx = withAuditContext(ctx, order.GetID(), opts.DryRun)

	o.logger.Debug("Processing order",
		"order_id", order.GetID(),
		"order_date", order.GetDate().Format("2006-01-02"),
		"order_total", order.GetTotal(),
		"item_count", len(order.GetItems()),
	)

	// A pending transaction may be replaced by a different posted transaction
	// ID. Resolve and verify the stored Monarch state before applying the
	// order-level deduplication guard. -force skips this, except for an order
	// whose transaction is or may be another order's: that is reported, not decided.
	contested := o.claims != nil && o.claims.contested[order.GetID()]
	var stored *storage.ProcessingRecord
	storedLoaded := false
	if (!opts.Force || contested) && o.storage != nil {
		record, err := o.storage.GetRecord(order.GetID())
		stored, storedLoaded = record, err == nil
		if err != nil {
			r := OrderReport{
				OrderID:    order.GetID(),
				OrderDate:  order.GetDate(),
				OrderTotal: order.GetTotal(),
				Outcome:    OutcomeError,
				Reason:     fmt.Sprintf("load processing record: %v", err),
			}
			return false, false, &r, fmt.Errorf("load processing record: %w", err)
		}
		if record != nil {
			handled, processed, skipped, recReport, reconcileErr := o.reconcileStoredOrder(
				ctx,
				order,
				record,
				providerTransactions,
				usedTransactionIDs,
				monarchCategories,
				opts.DryRun,
			)
			if handled {
				if recReport == nil && reconcileErr != nil {
					r := OrderReport{
						OrderID:    order.GetID(),
						OrderDate:  order.GetDate(),
						OrderTotal: order.GetTotal(),
						Outcome:    OutcomeError,
						Reason:     reconcileErr.Error(),
					}
					recReport = &r
				}
				return processed, skipped, recReport, reconcileErr
			}
		}
		processed, err := o.storage.IsProcessed(order.GetID())
		if err != nil {
			r := OrderReport{
				OrderID:    order.GetID(),
				OrderDate:  order.GetDate(),
				OrderTotal: order.GetTotal(),
				Outcome:    OutcomeError,
				Reason:     fmt.Sprintf("check processing status: %v", err),
			}
			return false, false, &r, fmt.Errorf("check processing status: %w", err)
		}
		if processed {
			o.logger.Debug("Skipping already processed order", "order_id", order.GetID())
			r := OrderReport{
				OrderID:    order.GetID(),
				OrderDate:  order.GetDate(),
				OrderTotal: order.GetTotal(),
				Outcome:    OutcomeSkippedProcessed,
				Reason:     "already processed",
			}
			return false, true, &r, nil
		}
	}

	if o.storage != nil {
		var err error
		if !storedLoaded {
			stored, err = o.storage.GetRecord(order.GetID())
		}
		// An earlier run may have split a transaction without recording the
		// order. -force skips this, but not for a contested order, nor for the
		// split of an unfinished merge that landed: the handler would skip the
		// order as already split and its holds would stay. Only the split itemize
		// logged is accepted.
		if err == nil && (!opts.Force || contested || storedUnfinishedMerge(stored) != nil) {
			if handled, processed, skipped, r, recErr := o.recoverStartedSplit(ctx, order, stored, usedTransactionIDs, monarchCategories, opts); handled {
				return processed, skipped, r, recErr
			}
		}
		// An earlier sync may have merged the order's charges and failed before
		// splitting it. -force does not skip this: the merge is in Monarch either way.
		if err == nil {
			ctx, err = o.withUnfinishedMerge(ctx, order, stored, providerTransactions)
		}
		if err != nil {
			r := OrderReport{
				OrderID:    order.GetID(),
				OrderDate:  order.GetDate(),
				OrderTotal: order.GetTotal(),
				Outcome:    OutcomeError,
				Reason:     fmt.Sprintf("load unfinished merge: %v", err),
			}
			return false, false, &r, fmt.Errorf("load unfinished merge: %w", err)
		}
	}

	// Use Amazon handler for Amazon orders (uses pro-rata allocation)
	if amazonOrder, ok := handlers.AsAmazonOrder(order); ok && o.amazonHandler != nil {
		o.logger.Debug("Using Amazon handler for order", "order_id", order.GetID())
		result, err := o.amazonHandler.ProcessOrder(ctx, amazonOrder, providerTransactions, usedTransactionIDs, catCategories, monarchCategories, opts.DryRun)
		return o.handleHandlerResult(order, result, err, monarchCategories, opts)
	}

	// Use Walmart handler for Walmart orders (handles multi-delivery and gift cards)
	if walmartOrder, ok := handlers.AsWalmartOrder(order); ok && o.walmartHandler != nil {
		if o.isDismissedUnmatched(order.GetID(), opts.Force) {
			ctx = handlers.WithSkipUnmatchedRefunds(ctx, true)
		}
		if !opts.Force && o.storage != nil && stored != nil && (stored.Status == "pending" || stored.Status == "failed") && !stored.DryRun {
			orderTxns, txErr := o.storage.GetOrderTransactions(order.GetID())
			if txErr != nil {
				r := OrderReport{
					OrderID:    order.GetID(),
					OrderDate:  order.GetDate(),
					OrderTotal: order.GetTotal(),
					Outcome:    OutcomeError,
					Reason:     fmt.Sprintf("load order transactions: %v", txErr),
				}
				return false, false, &r, fmt.Errorf("load order transactions: %w", txErr)
			}
			processedRefunds := make(map[string]bool)
			for _, ot := range orderTxns {
				if ot.SupersededAt == "" && ot.Role == storage.OrderTransactionRoleRefund && ot.TransactionID != "" {
					processedRefunds[ot.TransactionID] = true
				}
			}
			ctx = handlers.WithProcessedRefundIDs(ctx, processedRefunds)
		}
		o.logger.Debug("Using Walmart handler for order", "order_id", order.GetID())
		result, err := o.walmartHandler.ProcessOrder(ctx, walmartOrder, providerTransactions, usedTransactionIDs, catCategories, monarchCategories, opts.DryRun)
		return o.handleHandlerResult(order, result, err, monarchCategories, opts)
	}

	// Use Simple handler for all other providers (Costco, etc.)
	if o.simpleHandler != nil {
		o.logger.Debug("Using Simple handler for order", "order_id", order.GetID())
		result, err := o.simpleHandler.ProcessOrder(ctx, order, providerTransactions, usedTransactionIDs, catCategories, monarchCategories, opts.DryRun)
		return o.handleHandlerResult(order, result, err, monarchCategories, opts)
	}

	// No handler available (testing mode without clients)
	o.logger.Warn("No handler available for order", "order_id", order.GetID())
	r := OrderReport{
		OrderID:    order.GetID(),
		OrderDate:  order.GetDate(),
		OrderTotal: order.GetTotal(),
		Outcome:    OutcomeSkipped,
		Reason:     "no handler available",
	}
	return false, true, &r, nil
}

// recoverStartedSplit recovers a split an earlier run made without recording
// the order, or one that landed while the run got an error (findStartedSplit).
// handled reports that it decided the order; the rest is the order's outcome.
func (o *Orchestrator) recoverStartedSplit(
	ctx context.Context,
	order providers.Order,
	stored *storage.ProcessingRecord,
	usedTransactionIDs map[string]bool,
	monarchCategories []*monarch.TransactionCategory,
	opts Options,
) (bool, bool, bool, *OrderReport, error) {
	recovered, notOurs, err := o.findStartedSplit(ctx, order, stored, usedTransactionIDs)
	var recoveredRecord *storage.ProcessingRecord
	if err == nil && recovered != nil {
		usedTransactionIDs[recovered.transaction.ID] = true
		if o.claims != nil {
			o.claims.claim(order.GetID(), recovered.transaction.ID)
		}
		delete(o.skippedSplits, recovered.transaction.ID) // now this order's, also in a dry run
		record := o.recoveredRecord(order, recovered)
		recoveredRecord = record
		if recovered.holdRefundCount > 0 {
			holdErr := fmt.Errorf(
				"confirmed itemize splits on transaction %s, but Walmart order has %d refund charge(s) that still need processing; leaving order unfinalized (remove splits in Monarch to redo purchase and refunds)",
				recovered.transaction.ID,
				recovered.holdRefundCount,
			)
			if !opts.DryRun {
				if o.syncMeta.OwnerUserID != nil {
					if ownerErr := o.markOwnerModifiedForUndo(order.GetID(), recovered.snapshotTxnID, recovered.transaction.ID); ownerErr != nil {
						err = errors.Join(holdErr, ownerErr)
					}
				}
				if err == nil {
					if _, metaErr := o.ensureReconciledMetadata(ctx, record, recovered.transaction); metaErr != nil {
						err = errors.Join(holdErr, fmt.Errorf("finish recovered split metadata: %w", metaErr))
					} else {
						err = holdErr
					}
				}
			} else {
				err = holdErr
			}
		} else {
			if !opts.DryRun {
				err = o.finishRecoveredSplit(ctx, order, recovered, record)
			}
			if err == nil {
				o.logger.Info("Recovered a split from an interrupted sync", "order_id", order.GetID(), "transaction_id", recovered.transaction.ID)
				r := buildReconciledRecordReport(order, record, recovered.transaction, categoryNameLookup(monarchCategories))
				r.ReviewThreshold = o.reviewThreshold()
				return true, true, false, &r, nil
			}
		}
	}
	if err != nil {
		var r OrderReport
		if recoveredRecord != nil && recovered != nil {
			r = buildReconciledRecordReport(order, recoveredRecord, recovered.transaction, categoryNameLookup(monarchCategories))
			r.ReviewThreshold = o.reviewThreshold()
		} else {
			r = OrderReport{
				OrderID:    order.GetID(),
				OrderDate:  order.GetDate(),
				OrderTotal: order.GetTotal(),
			}
		}
		r.Outcome = OutcomeError
		r.Reason = fmt.Sprintf("recover interrupted split: %v", err)
		return true, false, false, &r, fmt.Errorf("recover interrupted split: %w", err)
	}
	if notOurs != nil {
		if !usedTransactionIDs[notOurs.ID] {
			usedTransactionIDs[notOurs.ID] = true
			o.markSkippedSplit(notOurs)
		}
		o.logger.Warn("Cannot confirm that itemize made these splits; leaving them alone and skipping the order", "order_id", order.GetID(), "transaction_id", notOurs.ID)
		result := &handlers.ProcessResult{Transaction: notOurs, Skipped: true, SkipReason: handlers.SkipReasonAlreadySplit}
		processed, skipped, r, err := o.handleResult(order, result, nil, monarchCategories, opts)
		return true, processed, skipped, r, err
	}
	return false, false, false, nil, nil
}

// processClaimedOrder processes one order of the run against the run's claims,
// then settles what the order took.
func (o *Orchestrator) processClaimedOrder(
	ctx context.Context,
	claims *TransactionClaims,
	order providers.Order,
	transactions []*monarch.Transaction,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	opts Options,
) (bool, bool, *OrderReport, error) {
	used := claims.usedFor(order.GetID())
	merging := claims.holdsMerge(order.GetID())
	processed, skipped, report, err := o.processOrderWithReport(ctx, order, transactions, used, catCategories, monarchCategories, opts)
	// Without -force, or if contested, a synced order is only reconciled and keeps
	// what it owns. Finishing a recorded merge settles the order like a rematch.
	rematched := processed && (opts.Force && !claims.contested[order.GetID()] || merging)
	left := claims.settle(used, rematched, report != nil && len(report.Refunds) > 0, order.GetID())
	o.warnLeftBehind(opts.DryRun, left, order.GetID())
	if processed {
		claims.synced[order.GetID()] = true
	}
	claims.processed[order.GetID()] = processed || err == nil
	if report != nil {
		claims.reported[recordedKey{orderID: order.GetID()}] = true
	}
	return processed, skipped, report, err
}

// handleHandlerResult is handleResult for a provider handler's result. A
// handler matches only transactions no other order holds, so one it skipped as
// already split is reserved only because of the skip: the order that made the
// splits can still recover it this run.
func (o *Orchestrator) handleHandlerResult(
	order providers.Order,
	result *handlers.ProcessResult,
	err error,
	monarchCategories []*monarch.TransactionCategory,
	opts Options,
) (bool, bool, *OrderReport, error) {
	if err == nil && handlers.IsAlreadySplit(result) {
		o.markSkippedSplit(result.Transaction)
	}
	return o.handleResult(order, result, err, monarchCategories, opts)
}

// Run executes the sync process for the configured provider
func (o *Orchestrator) Run(ctx context.Context, opts Options) (*Result, error) {
	result := &Result{
		Errors:          make([]error, 0),
		ReviewThreshold: o.reviewThreshold(),
	}

	o.logger.Debug("Starting sync",
		"provider", o.provider.DisplayName(),
		"lookback_days", opts.LookbackDays,
		"max_orders", opts.MaxOrders,
		"dry_run", opts.DryRun,
		"force", opts.Force,
	)

	o.quit = false
	o.skippedSplits = make(map[string]bool)
	o.configureReview(opts)

	// 1. Start sync run tracking before external fetches so fetch logs are tied to a run.
	if o.storage != nil {
		var err error
		o.runID, err = o.storage.StartSyncRun(o.provider.DisplayName(), opts.LookbackDays, opts.DryRun)
		if err != nil {
			o.logger.Warn("Failed to start sync run tracking", "error", err)
		}
		result.RunID = o.runID
		if o.consolidator != nil {
			o.consolidator.SetRunID(o.runID)
		}
		// Set up ledger storage for Walmart handler
		if o.walmartHandler != nil {
			o.walmartHandler.SetLedgerStorage(&ledgerStorageAdapter{repo: o.storage}, o.runID)
		}
	}

	// Testing mode (no Monarch/LLM clients configured): exercise provider order fetch only.
	if o.clients == nil {
		if _, err := o.fetchOrders(ctx, opts); err != nil {
			o.completeFailedRun()
			return nil, err
		}
		return result, nil
	}

	// 2. Verify Monarch session & load categories/transactions BEFORE scraping slow,
	// rate-limited retail providers so an expired MONARCH_COOKIE fails in ~250ms.
	catCategories, monarchCategories, err := o.fetchCategories(ctx)
	if err != nil {
		o.completeFailedRun()
		return nil, err
	}
	if len(catCategories) == 0 {
		o.completeFailedRun()
		return nil, fmt.Errorf("0 eligible Monarch expense categories found (check categorizer.exclude_categories)")
	}

	providerTransactions, err := o.fetchMonarchTransactions(ctx, opts)
	if err != nil {
		o.completeFailedRun()
		return nil, err
	}

	// 2b. Resolve optional Monarch sync tag (no-op when disabled or in dry-run)
	if err := o.resolveSyncTag(ctx, opts); err != nil {
		o.completeFailedRun()
		return nil, err
	}

	// 3. Fetch orders from provider
	fetched, err := o.fetchOrders(ctx, opts)
	if err != nil {
		o.completeFailedRun()
		return nil, err
	}
	orders := fetched.Orders
	for _, partialErr := range fetched.PartialErrors {
		result.ErrorCount++
		result.Errors = append(result.Errors, partialErr)
		result.NonOrderErrors = append(result.NonOrderErrors, partialErr)
		o.logger.Error("Provider fetch partially failed; continuing with fetched orders", "error", partialErr)
	}

	// 4c. Resolve optional Monarch transaction owner (read-only lookup, also validated in dry-run)
	resolvedOwnerLabel, err := o.resolveOwner(ctx, opts)
	if err != nil {
		o.completeFailedRun()
		return nil, err
	}

	result.FetchSummary = FetchSummary{
		OrdersFetched:      len(orders),
		TransactionsCount:  len(providerTransactions),
		TotalCategories:    len(monarchCategories),
		EligibleCategories: len(catCategories),
		Owner:              resolvedOwnerLabel,
	}
	if opts.FetchCallback != nil {
		opts.FetchCallback(result.FetchSummary)
	}

	amazonReturns, returnsErr := o.fetchAmazonReturns(ctx)
	if returnsErr != nil {
		if fatalErr := amazonprovider.FatalFetchError(ctx, returnsErr); fatalErr != nil {
			o.completeFailedRun()
			return nil, fatalErr
		}
		result.ErrorCount++
		result.Errors = append(result.Errors, returnsErr)
		result.NonOrderErrors = append(result.NonOrderErrors, returnsErr)
		o.logger.Error("Amazon return ledger unavailable; continuing with order sync", "error", returnsErr)
	}
	if opts.OnOrdersFetched != nil {
		opts.OnOrdersFetched(orders, amazonReturns)
	}

	// 5. Process orders
	claims, err := o.prepareClaims(ctx, orders, providerTransactions, opts)
	if err != nil {
		o.completeFailedRun()
		return nil, err
	}
	o.claims = claims
	defer func() { o.claims = nil }()

	for i, order := range orders {
		if opts.OrderID != "" && order.GetID() != opts.OrderID {
			o.logger.Debug("Skipping order (not matching -order-id filter)",
				"order_id", order.GetID(),
				"filter", opts.OrderID,
			)
			continue
		}

		o.logger.Debug("Processing order", "index", i+1, "total", len(orders))

		processed, skipped, report, err := o.processClaimedOrder(ctx, claims, order, providerTransactions, catCategories, monarchCategories, opts)
		if report != nil {
			o.recordOrderReport(result, opts, *report)
		}
		if err != nil {
			result.ErrorCount++
			result.Errors = append(result.Errors, fmt.Errorf("order %s (%s, $%.2f): %w",
				order.GetID(),
				order.GetDate().Format("2006-01-02"),
				order.GetTotal(),
				err))
			continue
		}

		if processed {
			result.ProcessedCount++
		}
		if skipped {
			result.SkippedCount++
		}
		if o.quit {
			o.logger.Info("Review quit; stopping before remaining orders")
			break
		}
	}

	if returnsErr == nil && len(amazonReturns) > 0 && !o.quit {
		o.processAmazonReturns(ctx, amazonReturns, providerTransactions, claims, catCategories, monarchCategories, opts, time.Now(), result)
	}

	if o.storage != nil {
		o.reportHolding(claims, opts, result)
	}

	result.Quit = o.quit

	// 6. Complete sync run
	if o.storage != nil && o.runID > 0 {
		if err := o.storage.CompleteSyncRun(o.runID, len(orders), result.ProcessedCount, result.SkippedCount, result.ErrorCount); err != nil {
			o.logger.Error("Failed to complete sync run", "run_id", o.runID, "error", err)
		}
	}

	return result, nil
}

func (o *Orchestrator) completeFailedRun() {
	if o.storage == nil || o.runID <= 0 {
		return
	}
	if err := o.storage.CompleteSyncRun(o.runID, 0, 0, 0, 1); err != nil {
		o.logger.Warn("Failed to complete failed sync run tracking", "error", err)
	}
}
