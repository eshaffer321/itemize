package handlers

import (
	"context"
	"fmt"
	"math"

	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/matcher"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// processMultiDeliveryOrder handles orders split into multiple bank charges
func (h *WalmartHandler) processMultiDeliveryOrder(
	ctx context.Context,
	order WalmartOrder,
	monarchTxns []*monarch.Transaction,
	usedTxnIDs map[string]bool,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	charges []float64,
	dryRun bool,
) (*ProcessResult, error) {
	result := &ProcessResult{}

	h.logInfo("Processing multi-delivery order",
		"order_id", order.GetID(),
		"charge_count", len(charges),
		"charges", charges)

	recorded, err := recordedMerge(ctx, usedTxnIDs)
	if err != nil {
		return nil, err
	}
	if recorded != nil {
		return h.finishRecordedMerge(ctx, order, recorded, usedTxnIDs, catCategories, monarchCategories, dryRun)
	}

	// Find matching transactions for each charge
	multiResult, err := h.matcher.FindMultipleMatches(order, monarchTxns, usedTxnIDs, charges)
	if err != nil {
		return nil, fmt.Errorf("multi-match error: %w", err)
	}

	if !multiResult.AllFound {
		aggregateResult, aggregateErr := h.processMultiDeliveryAggregateFallback(
			ctx,
			order,
			monarchTxns,
			usedTxnIDs,
			catCategories,
			monarchCategories,
			charges,
			dryRun,
		)
		if aggregateErr != nil {
			return nil, aggregateErr
		}
		if aggregateResult != nil {
			return aggregateResult, nil
		}

		// Count actual non-nil matches (len(Matches) includes nil entries for index alignment)
		foundCount := countFoundMatches(multiResult.Matches)
		result.Skipped = true
		if foundCount > 0 {
			result.SkipReason = FormatPartialChargesSkipReason(foundCount, len(charges))
		} else {
			result.SkipReason = fmt.Sprintf("could not find all transactions: expected %d, found %d",
				len(charges), foundCount)
		}
		h.logInfo("Not all transactions found",
			"order_id", order.GetID(),
			"expected", len(charges),
			"found", foundCount)
		return result, nil
	}

	// Extract matched transactions without claiming usedTxnIDs until we confirm
	// none are pending (a skipped pending order must not lock transactions).
	var matchedTxns []*monarch.Transaction
	for _, match := range multiResult.Matches {
		matchedTxns = append(matchedTxns, match.Transaction)
	}
	if hasPendingTransaction(matchedTxns) {
		result.Skipped = true
		result.SkipReason = SkipReasonAwaitingPosting
		h.logInfo("Waiting for all Walmart charges to post before consolidation",
			"order_id", order.GetID(),
			"transaction_count", len(matchedTxns))
		return result, nil
	}
	if skip := skipIfAlreadySplit(h.logger, order.GetID(), usedTxnIDs, matchedTxns...); skip != nil {
		return skip, nil
	}
	for _, tx := range matchedTxns {
		usedTxnIDs[tx.ID] = true
	}

	h.logInfo("Matched all transactions for multi-delivery order",
		"order_id", order.GetID(),
		"transaction_count", len(matchedTxns))

	// Review before anything is merged or deleted in Monarch.
	approved, skip, err := h.reviewBeforeConsolidation(ctx, h.splitter, order, matchedTxns, nil, usedTxnIDs, catCategories, monarchCategories, ReviewKindOrder, dryRun)
	if err != nil {
		return nil, err
	}
	if skip != nil {
		return skip, nil
	}
	ctx = withApproved(ctx, approved)

	// Consolidate transactions into one
	consolidatedTxn, err := mergeCharges(ctx, h.consolidator, matchedTxns, order, dryRun)
	if err != nil {
		return nil, fmt.Errorf("consolidation error: %w", err)
	}

	h.logInfo("Consolidated transactions",
		"order_id", order.GetID(),
		"consolidated_id", consolidatedTxn.ID,
		"original_count", len(matchedTxns))

	// Categorize and apply splits to consolidated transaction
	res, err := h.categorizeAndApplySplits(ctx, ReviewKindOrder, order, consolidatedTxn, catCategories, monarchCategories, dryRun)
	if err != nil {
		return nil, failedAfterMerge(consolidatedTxn, err)
	}
	res.MatchedTransactionCount = len(matchedTxns)
	return res, nil
}

// finishRecordedMerge finishes the merge an earlier sync recorded for the
// order: it deletes the recorded charges Monarch still has, then splits the
// merged transaction. set is the merged transaction followed by those charges.
func (h *WalmartHandler) finishRecordedMerge(
	ctx context.Context,
	order WalmartOrder,
	set []*monarch.Transaction,
	usedTxnIDs map[string]bool,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	dryRun bool,
) (*ProcessResult, error) {
	if hasPendingTransaction(set) {
		return &ProcessResult{Skipped: true, SkipReason: SkipReasonAwaitingPosting}, nil
	}
	if skip := holdMergeIfSplit(h.logger, order.GetID(), usedTxnIDs, set); skip != nil {
		return skip, nil
	}
	if len(set) > 1 && h.consolidator == nil {
		return nil, fmt.Errorf("unfinished merge left %d charges to delete but consolidator is not configured", len(set)-1)
	}
	for _, txn := range set {
		usedTxnIDs[txn.ID] = true
	}
	merged := set[0]
	h.logInfo("Finishing unfinished multi-delivery merge",
		"order_id", order.GetID(),
		"merged_transaction_id", merged.ID,
		"undeleted_count", len(set)-1)

	// The merged transaction already carries the total, so it is the preview.
	// Skipping leaves the order unprocessed, with its merge still recorded.
	approved, skip, err := h.reviewBeforeConsolidation(ctx, h.splitter, order, set, merged, usedTxnIDs, catCategories, monarchCategories, ReviewKindOrder, dryRun)
	if err != nil {
		return nil, err
	}
	if skip != nil {
		return skip, nil
	}
	ctx = withApproved(ctx, approved)

	if len(set) > 1 {
		mergeOrder := &ledgerAmountOrder{Order: order, ledgerAmount: math.Abs(merged.Amount)}
		merged, err = mergeCharges(ctx, h.consolidator, set, mergeOrder, dryRun)
		if err != nil {
			return nil, fmt.Errorf("finish unfinished merge: %w", err)
		}
	}
	res, err := h.categorizeAndApplySplits(ctx, ReviewKindOrder, order, merged, catCategories, monarchCategories, dryRun)
	if err != nil {
		return nil, failedAfterMerge(merged, err)
	}
	res.MatchedTransactionCount = len(set)
	return res, nil
}

func (h *WalmartHandler) processMultiDeliveryAggregateFallback(
	ctx context.Context,
	order WalmartOrder,
	monarchTxns []*monarch.Transaction,
	usedTxnIDs map[string]bool,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	charges []float64,
	dryRun bool,
) (*ProcessResult, error) {
	ledgerTotal := sumCharges(charges)
	if ledgerTotal <= 0 {
		return nil, nil
	}

	matchOrder := &ledgerAmountOrder{
		Order:        order,
		ledgerAmount: ledgerTotal,
	}

	matchedTxns, err := h.matcher.FindSubsetByTotal(matchOrder, monarchTxns, usedTxnIDs)
	if err != nil {
		h.logDebug("No aggregate transaction fallback match",
			"order_id", order.GetID(),
			"ledger_total", ledgerTotal,
			"error", err)
		return nil, nil
	}

	if len(matchedTxns) == 1 {
		// The match may be a merge of the order's charges that nothing records
		// (it predates the record, or the database was reset).
		skip, err := checkUnrecordedMerge(h.logger, h.matcher, order, matchedTxns[0], monarchTxns, usedTxnIDs, nil, nil)
		if err != nil {
			return nil, err
		}
		if skip != nil {
			return skip, nil
		}

		usedTxnIDs[matchedTxns[0].ID] = true
		h.logInfo("Matched multi-delivery order by aggregate ledger total",
			"order_id", order.GetID(),
			"ledger_charge_count", len(charges),
			"ledger_total", ledgerTotal,
			"transaction_id", matchedTxns[0].ID)
		return h.applySingleTransaction(ctx, order, matchedTxns[0], usedTxnIDs, catCategories, monarchCategories, dryRun)
	}

	if h.consolidator == nil {
		return nil, fmt.Errorf("aggregate match found %d transactions but consolidator is not configured", len(matchedTxns))
	}
	if hasPendingTransaction(matchedTxns) {
		return &ProcessResult{Skipped: true, SkipReason: SkipReasonAwaitingPosting}, nil
	}
	if skip := skipIfAlreadySplit(h.logger, order.GetID(), usedTxnIDs, matchedTxns...); skip != nil {
		return skip, nil
	}
	for _, txn := range matchedTxns {
		usedTxnIDs[txn.ID] = true
	}

	h.logInfo("Matched multi-delivery order by aggregate transaction subset",
		"order_id", order.GetID(),
		"ledger_charge_count", len(charges),
		"ledger_total", ledgerTotal,
		"transaction_count", len(matchedTxns))

	approved, skip, reviewErr := h.reviewBeforeConsolidation(ctx, h.splitter, order, matchedTxns, nil, usedTxnIDs, catCategories, monarchCategories, ReviewKindOrder, dryRun)
	if reviewErr != nil {
		return nil, reviewErr
	}
	if skip != nil {
		return skip, nil
	}
	ctx = withApproved(ctx, approved)

	merged, err := mergeCharges(ctx, h.consolidator, matchedTxns, matchOrder, dryRun)
	if err != nil {
		return nil, fmt.Errorf("aggregate fallback consolidation error: %w", err)
	}

	res, err := h.categorizeAndApplySplits(ctx, ReviewKindOrder, order, merged, catCategories, monarchCategories, dryRun)
	if err != nil {
		return nil, failedAfterMerge(merged, err)
	}
	res.MatchedTransactionCount = len(matchedTxns)
	return res, nil
}

func countFoundMatches(matches []*matcher.MatchResult) int {
	foundCount := 0
	for _, match := range matches {
		if match != nil {
			foundCount++
		}
	}
	return foundCount
}

func sumCharges(charges []float64) float64 {
	total := 0.0
	for _, charge := range charges {
		total += charge
	}
	return math.Round(total*100) / 100
}

func hasPendingTransaction(transactions []*monarch.Transaction) bool {
	for _, transaction := range transactions {
		if transaction != nil && transaction.Pending {
			return true
		}
	}
	return false
}
