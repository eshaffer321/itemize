package sync

import (
	"context"
	"fmt"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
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
		if !opts.DryRun {
			o.recordError(order, err.Error(), nil)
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
		if result.SkipReason == "transaction already has splits" {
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
				o.logger.Warn("Order unmatched past grace window", "order_id", order.GetID(), "reason", result.SkipReason)
			} else {
				o.logger.Info("Order awaiting Monarch transaction", "order_id", order.GetID(), "reason", result.SkipReason)
			}
			if !opts.DryRun {
				o.recordUnmatched(order, opts.Account, opts.Force, result, now)
				o.recordPending(order, result.SkipReason)
			}
			return false, true, &report, nil
		}
		o.logger.Warn("Order skipped", "order_id", order.GetID(), "reason", result.SkipReason)
		if !opts.DryRun {
			o.recordError(order, result.SkipReason, result)
		}
		return false, false, &report, fmt.Errorf("skipped: %s", result.SkipReason)
	}
	if result.Processed {
		// Pass the full result to capture audit trail data (category, notes, transaction, etc.)
		o.recordSuccessWithResult(order, result.Transaction, result.Splits, 0, opts.DryRun, result, nil)
		if !opts.DryRun {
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
	}
	return result.Processed, result.Skipped, &report, nil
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
	// order-level deduplication guard.
	if !opts.Force && o.storage != nil {
		record, err := o.storage.GetRecord(order.GetID())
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
		if o.storage.IsProcessed(order.GetID()) {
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

		// An earlier run may have split a transaction without recording the order.
		recovered, notOurs, err := o.findStartedSplit(ctx, order, usedTransactionIDs)
		if err == nil && recovered != nil {
			usedTransactionIDs[recovered.transaction.ID] = true
			delete(o.skippedSplits, recovered.transaction.ID) // now this order's, also in a dry run
			record := o.recoveredRecord(order, recovered)
			if !opts.DryRun {
				err = o.finishRecoveredSplit(ctx, order, recovered, record)
			}
			if err == nil {
				o.logger.Info("Recovered a split from an interrupted sync", "order_id", order.GetID(), "transaction_id", recovered.transaction.ID)
				r := buildReconciledRecordReport(order, record, recovered.transaction, categoryNameLookup(monarchCategories))
				r.ReviewThreshold = o.reviewThreshold()
				return true, false, &r, nil
			}
		}
		if err != nil {
			r := OrderReport{
				OrderID:    order.GetID(),
				OrderDate:  order.GetDate(),
				OrderTotal: order.GetTotal(),
				Outcome:    OutcomeError,
				Reason:     fmt.Sprintf("recover interrupted split: %v", err),
			}
			return false, false, &r, fmt.Errorf("recover interrupted split: %w", err)
		}
		if notOurs != nil {
			if !usedTransactionIDs[notOurs.ID] {
				usedTransactionIDs[notOurs.ID] = true
				o.markSkippedSplit(notOurs)
			}
			o.logger.Warn("Cannot confirm that itemize made these splits; leaving them alone and skipping the order", "order_id", order.GetID(), "transaction_id", notOurs.ID)
			result := &handlers.ProcessResult{Transaction: notOurs, Skipped: true, SkipReason: "transaction already has splits"}
			return o.handleResult(order, result, nil, monarchCategories, opts)
		}
	}

	// Use Amazon handler for Amazon orders (uses pro-rata allocation)
	if amazonOrder, ok := handlers.AsAmazonOrder(order); ok && o.amazonHandler != nil {
		o.logger.Debug("Using Amazon handler for order", "order_id", order.GetID())
		result, err := o.amazonHandler.ProcessOrder(ctx, amazonOrder, providerTransactions, usedTransactionIDs, catCategories, monarchCategories, opts.DryRun)
		return o.handleResult(order, result, err, monarchCategories, opts)
	}

	// Use Walmart handler for Walmart orders (handles multi-delivery and gift cards)
	if walmartOrder, ok := handlers.AsWalmartOrder(order); ok && o.walmartHandler != nil {
		o.logger.Debug("Using Walmart handler for order", "order_id", order.GetID())
		result, err := o.walmartHandler.ProcessOrder(ctx, walmartOrder, providerTransactions, usedTransactionIDs, catCategories, monarchCategories, opts.DryRun)
		return o.handleResult(order, result, err, monarchCategories, opts)
	}

	// Use Simple handler for all other providers (Costco, etc.)
	if o.simpleHandler != nil {
		o.logger.Debug("Using Simple handler for order", "order_id", order.GetID())
		result, err := o.simpleHandler.ProcessOrder(ctx, order, providerTransactions, usedTransactionIDs, catCategories, monarchCategories, opts.DryRun)
		if err == nil && result.Skipped && result.SkipReason == "transaction already has splits" {
			o.markSkippedSplit(result.Transaction)
		}
		return o.handleResult(order, result, err, monarchCategories, opts)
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

// reserveClaimedTransactions marks the Monarch transactions that other synced
// orders own as used before matching begins. Orders fetched in the current run
// are left unreserved so they reconcile normally (or re-match when -force is set),
// while any stored order NOT fetched in this run — such as orders belonging to
// another account of the same retailer, orders excluded by -order-id, or older
// orders outside the current lookback/max window — keeps its Monarch transactions
// protected against accidental re-claiming.
func (o *Orchestrator) reserveClaimedTransactions(
	orders []providers.Order,
	amazonReturns []amazonprovider.ReturnRecord,
	opts Options,
	used map[string]bool,
) error {
	if o.storage == nil {
		return nil
	}
	claimed, err := o.storage.ClaimedTransactionIDs(opts.OrderID)
	if err != nil {
		return fmt.Errorf("load transactions claimed by other orders: %w", err)
	}
	if len(claimed) == 0 {
		return nil
	}

	unreserveOrder := func(orderID string) {
		if rec, err := o.storage.GetRecord(orderID); err == nil && rec != nil && !rec.DryRun && rec.TransactionID != "" {
			delete(claimed, rec.TransactionID)
		}
		if txns, err := o.storage.GetOrderTransactions(orderID); err == nil {
			for _, ot := range txns {
				delete(claimed, ot.TransactionID)
			}
		}
	}

	for _, ord := range orders {
		if opts.OrderID != "" && ord.GetID() != opts.OrderID {
			continue
		}
		unreserveOrder(ord.GetID())
	}
	for _, ret := range amazonReturns {
		if opts.OrderID != "" && ret.OrderID != opts.OrderID && ret.RMAID != opts.OrderID {
			continue
		}
		unreserveOrder(amazonprovider.NewRefundOrder(ret).GetID())
	}

	for id := range claimed {
		used[id] = true
	}
	if len(claimed) > 0 {
		o.logger.Debug("Reserved transactions claimed by other orders", "count", len(claimed))
	}
	return nil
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
		if o.monarchAdapter != nil {
			o.monarchAdapter.runID = o.runID
		}
		// Set up ledger storage for Walmart handler
		if o.walmartHandler != nil {
			o.walmartHandler.SetLedgerStorage(&ledgerStorageAdapter{repo: o.storage}, o.runID)
		}
	}

	// Testing mode (no Monarch/LLM clients configured): exercise provider order fetch only.
	if o.clients == nil {
		if _, err := o.fetchOrders(ctx, opts); err != nil {
			o.completeFailedRun(1)
			return nil, err
		}
		return result, nil
	}

	// 2. Verify Monarch session & load categories/transactions BEFORE scraping slow,
	// rate-limited retail providers so an expired MONARCH_COOKIE fails in ~250ms.
	catCategories, monarchCategories, err := o.fetchCategories(ctx)
	if err != nil {
		o.completeFailedRun(1)
		return nil, err
	}
	if len(catCategories) == 0 {
		o.completeFailedRun(1)
		return nil, fmt.Errorf("0 eligible Monarch expense categories found (check categorizer.exclude_categories)")
	}

	providerTransactions, err := o.fetchMonarchTransactions(ctx, opts)
	if err != nil {
		o.completeFailedRun(1)
		return nil, err
	}

	// 2b. Resolve optional Monarch sync tag (no-op when disabled or in dry-run)
	if err := o.resolveSyncTag(ctx, opts); err != nil {
		o.completeFailedRun(1)
		return nil, err
	}

	// 3. Fetch orders from provider
	orders, err := o.fetchOrders(ctx, opts)
	if err != nil {
		o.completeFailedRun(1)
		return nil, err
	}

	// 4c. Resolve optional Monarch transaction owner (read-only lookup, also validated in dry-run)
	resolvedOwnerLabel, err := o.resolveOwner(ctx, opts)
	if err != nil {
		o.completeFailedRun(1)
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
		result.ErrorCount++
		result.Errors = append(result.Errors, returnsErr)
		result.NonOrderErrors = append(result.NonOrderErrors, returnsErr)
		o.logger.Error("Amazon return ledger unavailable; continuing with order sync", "error", returnsErr)
	}

	// 5. Process orders
	usedTransactionIDs := opts.SharedUsedTransactionIDs
	if usedTransactionIDs == nil {
		usedTransactionIDs = make(map[string]bool)
	}
	if err := o.reserveClaimedTransactions(orders, amazonReturns, opts, usedTransactionIDs); err != nil {
		o.completeFailedRun(1)
		return nil, err
	}

	for i, order := range orders {
		if opts.OrderID != "" && order.GetID() != opts.OrderID {
			o.logger.Debug("Skipping order (not matching -order-id filter)",
				"order_id", order.GetID(),
				"filter", opts.OrderID,
			)
			continue
		}

		o.logger.Debug("Processing order", "index", i+1, "total", len(orders))

		processed, skipped, report, err := o.processOrderWithReport(ctx, order, providerTransactions, usedTransactionIDs, catCategories, monarchCategories, opts)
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
		o.processAmazonReturns(ctx, amazonReturns, providerTransactions, usedTransactionIDs, catCategories, monarchCategories, opts, time.Now(), result)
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

func (o *Orchestrator) completeFailedRun(errorCount int) {
	if o.storage == nil || o.runID <= 0 {
		return
	}
	if err := o.storage.CompleteSyncRun(o.runID, 0, 0, 0, errorCount); err != nil {
		o.logger.Warn("Failed to complete failed sync run tracking", "error", err)
	}
}
