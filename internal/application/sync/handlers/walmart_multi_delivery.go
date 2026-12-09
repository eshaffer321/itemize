package handlers

import (
	"context"
	"fmt"
	"math"
	"strings"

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
			multiResult.Matches,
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
	consolidationResult, err := h.consolidator.ConsolidateTransactions(ctx, matchedTxns, order, dryRun)
	if err != nil {
		return nil, fmt.Errorf("consolidation error: %w", err)
	}

	consolidatedTxn := consolidationResult.ConsolidatedTransaction

	h.logInfo("Consolidated transactions",
		"order_id", order.GetID(),
		"consolidated_id", consolidatedTxn.ID,
		"original_count", len(matchedTxns))

	// Categorize and apply splits to consolidated transaction
	res, err := h.categorizeAndApplySplits(ctx, ReviewKindOrder, order, consolidatedTxn, catCategories, monarchCategories, dryRun)
	if err != nil {
		return nil, err
	}
	res.MatchedTransactionCount = len(matchedTxns)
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
	partialMatches []*matcher.MatchResult,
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
		recoveryTxns := interruptedConsolidationTransactions(matchedTxns[0], partialMatches, charges, ledgerTotal)
		if len(recoveryTxns) > 1 {
			if hasPendingTransaction(recoveryTxns) {
				return &ProcessResult{Skipped: true, SkipReason: SkipReasonAwaitingPosting}, nil
			}
			if skip := skipIfAlreadySplit(h.logger, order.GetID(), usedTxnIDs, recoveryTxns...); skip != nil {
				// The primary carries this order's merge note. The rest only match
				// its original charges by amount and date: undeleted charges, or
				// unrelated ones. Hold them all this run, as the resume path does:
				// a wrongly held charge only goes unmatched, while a released
				// leftover could be split for another order.
				candidates := make([]string, 0, len(recoveryTxns)-1)
				for i, txn := range recoveryTxns {
					usedTxnIDs[txn.ID] = true
					if i > 0 {
						candidates = append(candidates, txn.ID)
					}
				}
				// A real leftover is counted twice next to the merged amount, and
				// itemize won't touch a set with splits, so the user has to check.
				h.logWarn("Merged multi-delivery charge already has splits, so itemize is leaving it alone; these charges match the original ones by amount and date and may be leftovers counted twice: check each in Monarch and delete only true duplicates",
					"order_id", order.GetID(),
					"merged_transaction_id", recoveryTxns[0].ID,
					"possible_leftover_transaction_ids", candidates)
				return skip, nil
			}
			if h.consolidator == nil {
				return nil, fmt.Errorf("interrupted consolidation found %d undeleted transactions but consolidator is not configured", len(recoveryTxns)-1)
			}
			for _, txn := range recoveryTxns {
				usedTxnIDs[txn.ID] = true
			}
			h.logInfo("Resuming interrupted multi-delivery consolidation",
				"order_id", order.GetID(),
				"consolidated_id", matchedTxns[0].ID,
				"undeleted_count", len(recoveryTxns)-1)
			// The primary already carries the consolidated amount, so it is the
			// preview. Skipping leaves the order unprocessed and resumable.
			approved, skip, reviewErr := h.reviewBeforeConsolidation(ctx, h.splitter, order, recoveryTxns, matchedTxns[0], usedTxnIDs, catCategories, monarchCategories, ReviewKindOrder, dryRun)
			if reviewErr != nil {
				return nil, reviewErr
			}
			if skip != nil {
				return skip, nil
			}
			ctx = withApproved(ctx, approved)
			consolidationResult, err := h.consolidator.ConsolidateTransactions(ctx, recoveryTxns, matchOrder, dryRun)
			if err != nil {
				return nil, fmt.Errorf("interrupted consolidation recovery error: %w", err)
			}
			res, err := h.categorizeAndApplySplits(ctx, ReviewKindOrder, order, consolidationResult.ConsolidatedTransaction, catCategories, monarchCategories, dryRun)
			if err != nil {
				return nil, err
			}
			res.MatchedTransactionCount = len(recoveryTxns)
			return res, nil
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

	consolidationResult, err := h.consolidator.ConsolidateTransactions(ctx, matchedTxns, matchOrder, dryRun)
	if err != nil {
		return nil, fmt.Errorf("aggregate fallback consolidation error: %w", err)
	}

	res, err := h.categorizeAndApplySplits(ctx, ReviewKindOrder, order, consolidationResult.ConsolidatedTransaction, catCategories, monarchCategories, dryRun)
	if err != nil {
		return nil, err
	}
	res.MatchedTransactionCount = len(matchedTxns)
	return res, nil
}

func interruptedConsolidationTransactions(
	primary *monarch.Transaction,
	partialMatches []*matcher.MatchResult,
	charges []float64,
	ledgerTotal float64,
) []*monarch.Transaction {
	if primary == nil || math.Abs(math.Abs(primary.Amount)-math.Abs(ledgerTotal)) > 0.01 {
		return nil
	}
	if primary.Notes != multiDeliveryConsolidationNote(charges) {
		return nil
	}

	transactions := []*monarch.Transaction{primary}
	seen := map[string]bool{primary.ID: true}
	for _, match := range partialMatches {
		if match == nil || match.Transaction == nil || seen[match.Transaction.ID] {
			continue
		}
		seen[match.Transaction.ID] = true
		transactions = append(transactions, match.Transaction)
	}
	return transactions
}

func multiDeliveryConsolidationNote(charges []float64) string {
	formatted := make([]string, len(charges))
	for i, charge := range charges {
		formatted[i] = fmt.Sprintf("$%.2f", math.Abs(charge))
	}
	return fmt.Sprintf("Multi-delivery order (%d charges: %s)", len(charges), strings.Join(formatted, ", "))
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
