// Package handlers provides provider-specific order processing logic.
package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	walmartprovider "github.com/eshaffer321/itemize/internal/adapters/providers/walmart"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/matcher"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// WalmartOrder extends providers.Order with Walmart-specific methods
type WalmartOrder interface {
	providers.Order
	GetFinalCharges() ([]float64, error)
	IsMultiDelivery() (bool, error)
}

// WalmartOrderWithRefunds extends WalmartOrder with refund ledger access.
type WalmartOrderWithRefunds interface {
	WalmartOrder
	GetRefundCharges() ([]float64, error)
}

type WalmartOrderWithRefundItems interface {
	WalmartOrder
	GetRefundItems() ([]providers.OrderItem, error)
}

// WalmartHandler processes Walmart orders with multi-delivery and gift card support
type WalmartHandler struct {
	matcher       *matcher.Matcher
	consolidator  TransactionConsolidator
	splitter      CategorySplitter
	monarch       MonarchClient
	ledgerStorage LedgerStorage
	syncRunID     int64
	syncMeta      SyncMetadataConfig
	logger        *slog.Logger
	reviewer
}

// SetSyncMetadata configures NeedsReview and optional sync-tag behavior.
func (h *WalmartHandler) SetSyncMetadata(cfg SyncMetadataConfig) {
	h.syncMeta = cfg
}

// NewWalmartHandler creates a new Walmart order handler
func NewWalmartHandler(
	matcher *matcher.Matcher,
	consolidator TransactionConsolidator,
	splitter CategorySplitter,
	monarch MonarchClient,
	logger *slog.Logger,
) *WalmartHandler {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &WalmartHandler{
		matcher:      matcher,
		consolidator: consolidator,
		splitter:     splitter,
		monarch:      monarch,
		logger:       logger,
	}
}

// SetLedgerStorage sets the ledger storage for persisting ledger data
func (h *WalmartHandler) SetLedgerStorage(storage LedgerStorage, syncRunID int64) {
	h.ledgerStorage = storage
	h.syncRunID = syncRunID
}

// ProcessOrder processes a Walmart order
func (h *WalmartHandler) ProcessOrder(
	ctx context.Context,
	order WalmartOrder,
	monarchTxns []*monarch.Transaction,
	usedTxnIDs map[string]bool,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	dryRun bool,
) (finalRes *ProcessResult, finalErr error) {
	defer func() {
		if !dryRun && (finalErr == nil || (finalRes != nil && finalRes.Processed)) && !IsUserSkip(finalRes) {
			h.saveLedgerIfAvailable(order)
		}
	}()

	// A recorded unfinished merge is finished whatever the ledger reports now:
	// the merge is in Monarch, and a match by any other route would overwrite
	// the record of the charges it left behind.
	recorded, err := recordedMerge(recordedMergeFrom(ctx), h.logger, usedTxnIDs)
	if err != nil {
		return nil, err
	}

	// Step 1: Get bank charges from ledger
	bankCharges, bankChargesErr := order.GetFinalCharges()

	if bankChargesErr != nil && recorded == nil {
		// Check if this is a pending order (not yet charged)
		if errors.Is(bankChargesErr, walmartprovider.ErrPaymentPending) {
			refundCharges, refundErr := h.getRefundCharges(order)
			if refundErr != nil {
				return nil, refundErr
			}
			if len(refundCharges) == 0 {
				h.logger.Info("Skipping order - not yet charged", "order_id", order.GetID())
				result := &ProcessResult{
					Skipped:    true,
					SkipReason: SkipReasonNotCharged,
				}
				return result, nil
			}
		} else if errors.Is(bankChargesErr, walmartprovider.ErrNoPositiveCharges) {
			refundCharges, refundErr := h.getRefundCharges(order)
			if refundErr != nil {
				return nil, refundErr
			}
			if len(refundCharges) > 0 {
				refundItems, refundItemsErr := h.getRefundItems(order, len(refundCharges))
				if refundItemsErr != nil {
					return nil, refundItemsErr
				}
				h.logger.Info("Processing refund-only order",
					"order_id", order.GetID(),
					"refund_count", len(refundCharges),
					"refunds", refundCharges)
				return h.processRefundOnlyOrder(ctx, order, monarchTxns, usedTxnIDs, catCategories, monarchCategories, refundCharges, refundItems, dryRun)
			}
		}
		// For other ledger errors, fall through to regular matching using order total
		h.logger.Warn("Failed to get ledger charges, falling back to order total",
			"order_id", order.GetID(),
			"error", bankChargesErr)
		return h.processWithOrderTotal(ctx, order, monarchTxns, usedTxnIDs, catCategories, monarchCategories, dryRun)
	}

	h.logger.Debug("Got bank charges",
		"order_id", order.GetID(),
		"charges", bankCharges,
		"charge_count", len(bankCharges))

	var result *ProcessResult
	switch {
	case recorded != nil:
		result, err = h.finishRecordedMerge(ctx, order, recorded, usedTxnIDs, catCategories, monarchCategories, dryRun)
	case len(bankCharges) > 1:
		result, err = h.processMultiDeliveryOrder(ctx, order, monarchTxns, usedTxnIDs, catCategories, monarchCategories, bankCharges, dryRun)
	case len(bankCharges) == 1:
		result, err = h.processSingleChargeOrder(ctx, order, monarchTxns, usedTxnIDs, catCategories, monarchCategories, bankCharges[0], dryRun)
	default:
		h.logger.Warn("Ledger returned no bank charges, falling back to order total", "order_id", order.GetID())
		result, err = h.processWithOrderTotal(ctx, order, monarchTxns, usedTxnIDs, catCategories, monarchCategories, dryRun)
	}
	if err != nil {
		return result, err
	}
	if IsUserSkip(result) || IsAlreadySplit(result) || awaitingPosting(result) {
		// An already-split purchase means this order was synced before (or split
		// by hand): its refunds are left alone too. A purchase waiting for a
		// charge to post, such as an unfinished merge, gets its refunds when it
		// posts: a refund now would save the order as a success first, erasing a
		// recorded merge while a leftover is still counted twice.
		return result, nil
	}
	if recorded != nil && bankChargesErr != nil &&
		!errors.Is(bankChargesErr, walmartprovider.ErrPaymentPending) &&
		!errors.Is(bankChargesErr, walmartprovider.ErrNoPositiveCharges) {
		return result, nil
	}

	refundCharges, refundErr := h.getRefundCharges(order)
	if refundErr != nil {
		return h.handleMixedOrderRefundError(order, result, refundErr)
	}
	if len(refundCharges) == 0 {
		return result, nil
	}
	refundItems, refundErr := h.getRefundItems(order, len(refundCharges))
	if refundErr != nil {
		return h.handleMixedOrderRefundError(order, result, refundErr)
	}
	if len(refundItems) == 0 {
		h.logger.Info("Skipping refund without item-level Walmart detail", "order_id", order.GetID())
		return result, nil
	}

	refundResults, _, refundErr := h.processRefundCharges(ctx, order, monarchTxns, usedTxnIDs, catCategories, monarchCategories, refundCharges, refundItems, dryRun)
	if len(refundResults) > 0 {
		result.Refunds = refundResults
	}
	var refundSkip *reviewSkipError
	if errors.As(refundErr, &refundSkip) {
		h.logger.Info("Refund skipped during review", "order_id", order.GetID(), "reason", refundSkip.res.SkipReason)
		if !result.Processed {
			return refundSkip.res, nil
		}
		result.QuitRequested = refundSkip.res.QuitRequested
		if refundSkip.res.Review != nil {
			result.SkippedReviews = append(result.SkippedReviews, refundSkip.res.Review)
		}
		return result, nil
	}
	if refundErr != nil {
		if errors.Is(refundErr, errRefundNotMatched) {
			h.logger.Info("Refund credit not yet matched in Monarch",
				"order_id", order.GetID(),
				"reason", refundErr.Error())
			return result, nil
		}
		return h.handleMixedOrderRefundError(order, result, refundErr)
	}
	if result.Skipped && len(refundResults) > 0 {
		result.Skipped = false
		result.SkipReason = ""
		result.Processed = true
		copyPrimaryRefundToResult(result, refundResults[0])
		result.RecordedItems = scaleRefundItems(refundItems, refundResults[0].Amount)
	}
	return result, nil
}

func (h *WalmartHandler) handleMixedOrderRefundError(order WalmartOrder, result *ProcessResult, refundErr error) (*ProcessResult, error) {
	if result != nil && result.Processed {
		h.logger.Error("Purchase succeeded, but refund processing failed",
			"order_id", order.GetID(),
			"error", refundErr)
		return result, refundErr
	}
	return nil, refundErr
}

func (h *WalmartHandler) processSingleChargeOrder(
	ctx context.Context,
	order WalmartOrder,
	monarchTxns []*monarch.Transaction,
	usedTxnIDs map[string]bool,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	bankCharge float64,
	dryRun bool,
) (*ProcessResult, error) {
	// Single charge - check if it differs from order total (gift card scenario)
	orderTotal := order.GetTotal()

	const epsilon = 0.01 // Allow 1 cent difference for floating point
	if math.Abs(bankCharge-orderTotal) > epsilon {
		h.logger.Info("Using ledger amount for matching (differs from order total)",
			"order_id", order.GetID(),
			"order_total", orderTotal,
			"ledger_charge", bankCharge,
			"difference", math.Abs(bankCharge-orderTotal))

		return h.processWithLedgerAmount(ctx, order, monarchTxns, usedTxnIDs, catCategories, monarchCategories, bankCharge, dryRun)
	}

	// Ledger amount equals order total - use regular matching
	return h.processWithOrderTotal(ctx, order, monarchTxns, usedTxnIDs, catCategories, monarchCategories, dryRun)
}

// processWithOrderTotal handles standard orders using GetTotal() for matching
func (h *WalmartHandler) processWithOrderTotal(
	ctx context.Context,
	order WalmartOrder,
	monarchTxns []*monarch.Transaction,
	usedTxnIDs map[string]bool,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	dryRun bool,
) (*ProcessResult, error) {
	result := &ProcessResult{}

	matchResult, err := h.matcher.FindMatch(order, monarchTxns, usedTxnIDs)
	if err != nil {
		return nil, fmt.Errorf("match error: %w", err)
	}

	if matchResult == nil {
		result.Skipped = true
		result.SkipReason = "no matching transaction found"
		result.ExpectedAmount = order.GetTotal()
		result.MatchDiagnosticsJSON = BuildMatchDiagnostics(order.GetID(), order.GetDate(), order.GetTotal(), monarchTxns, usedTxnIDs)
		h.logger.Info("No matching transaction found",
			"order_id", order.GetID(),
			"expected_amount", order.GetTotal())
		return result, nil
	}

	usedTxnIDs[matchResult.Transaction.ID] = true

	h.logger.Debug("Matched transaction",
		"order_id", order.GetID(),
		"transaction_id", matchResult.Transaction.ID,
		"amount", math.Abs(matchResult.Transaction.Amount),
		"date_diff_days", matchResult.DateDiff)

	return h.applySingleTransaction(ctx, order, matchResult.Transaction, usedTxnIDs, catCategories, monarchCategories, dryRun)
}

// processWithLedgerAmount handles orders where bank charge differs from order total (gift cards)
func (h *WalmartHandler) processWithLedgerAmount(
	ctx context.Context,
	order WalmartOrder,
	monarchTxns []*monarch.Transaction,
	usedTxnIDs map[string]bool,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	ledgerAmount float64,
	dryRun bool,
) (*ProcessResult, error) {
	result := &ProcessResult{}

	// Create wrapper order that returns ledger amount for matching
	matchOrder := &ledgerAmountOrder{
		Order:        order,
		ledgerAmount: ledgerAmount,
	}

	matchResult, err := h.matcher.FindMatch(matchOrder, monarchTxns, usedTxnIDs)
	if err != nil {
		return nil, fmt.Errorf("match error: %w", err)
	}

	if matchResult == nil {
		result.Skipped = true
		result.SkipReason = "no matching transaction found for ledger amount"
		result.ExpectedAmount = ledgerAmount
		result.MatchDiagnosticsJSON = BuildMatchDiagnostics(order.GetID(), order.GetDate(), ledgerAmount, monarchTxns, usedTxnIDs)
		h.logger.Info("No matching transaction found for ledger amount",
			"order_id", order.GetID(),
			"ledger_amount", ledgerAmount)
		return result, nil
	}

	usedTxnIDs[matchResult.Transaction.ID] = true

	h.logger.Debug("Matched transaction using ledger amount",
		"order_id", order.GetID(),
		"transaction_id", matchResult.Transaction.ID,
		"ledger_amount", ledgerAmount,
		"transaction_amount", math.Abs(matchResult.Transaction.Amount),
		"date_diff_days", matchResult.DateDiff)

	// Use original order (not wrapper) for categorization
	return h.applySingleTransaction(ctx, order, matchResult.Transaction, usedTxnIDs, catCategories, monarchCategories, dryRun)
}

// applySingleTransaction categorizes (and reviews) against one Monarch
// transaction, releasing the claim on it when the user skips.
func (h *WalmartHandler) applySingleTransaction(
	ctx context.Context,
	order providers.Order,
	tx *monarch.Transaction,
	used map[string]bool,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	dryRun bool,
) (*ProcessResult, error) {
	if skip := skipIfAlreadySplit(h.logger, order.GetID(), used, tx); skip != nil {
		return skip, nil
	}
	res, err := h.categorizeAndApplySplits(ctx, ReviewKindOrder, order, tx, catCategories, monarchCategories, dryRun)
	if err == nil && IsUserSkip(res) {
		releaseTransactions(used, tx)
	}
	return res, err
}

// categorizeAndApplySplits applies categorization and splits to a transaction
func (h *WalmartHandler) categorizeAndApplySplits(
	ctx context.Context,
	kind ReviewKind,
	order providers.Order,
	transaction *monarch.Transaction,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	dryRun bool,
) (*ProcessResult, error) {
	result := &ProcessResult{}

	// Create splits using the splitter (reviewed interactively when enabled)
	splitRes, outcome, skip, err := h.splitForApply(ctx, h.splitter, order, transaction, catCategories, monarchCategories, kind, dryRun)
	if err != nil {
		return nil, err
	}
	if skip != nil {
		return skip, nil
	}
	result.Review = outcome

	result.Splits = splitRes.Splits
	result.CategorizedItems = splitRes.Items
	result.Categorizations = splitRes.Categorizations
	result.MatchedTransactionCount = 1

	// Apply to Monarch
	if splitRes.Splits == nil {
		categoryID := splitRes.CategoryID
		notes := splitRes.Notes

		result.CategoryID = categoryID
		result.CategoryName = splitRes.CategoryName
		if result.CategoryName == "" {
			result.CategoryName = extractCategoryNameFromNotes(notes)
		}
		result.MonarchNotes = notes

		if !dryRun {
			needsReview := ShouldReviewOrder(result.Categorizations, categoryID != "", h.syncMeta)
			params := &monarch.UpdateTransactionParams{
				Notes: &notes,
			}
			if categoryID != "" {
				params.CategoryID = &categoryID
			}
			if err := ApplySingleTransaction(ctx, h.monarch, transaction, params, needsReview, h.syncMeta, h.logger, order.GetID()); err != nil {
				return nil, fmt.Errorf("update transaction error: %w", err)
			}
			h.logger.Debug("Updated transaction category",
				"order_id", order.GetID(),
				"transaction_id", transaction.ID,
				"category_id", categoryID,
				"needs_review", needsReview)
		} else {
			h.logger.Debug("[DRY RUN] Would update transaction category",
				"order_id", order.GetID(),
				"category_id", categoryID)
		}
	} else {
		// Multiple categories - apply splits
		if !dryRun {
			needsReview := ShouldReviewOrder(result.Categorizations, true, h.syncMeta)
			if err := ApplySplitTransaction(ctx, h.monarch, transaction, splitRes.Splits, needsReview, h.syncMeta, h.logger, order.GetID()); err != nil {
				return nil, fmt.Errorf("update splits error: %w", err)
			}
			h.logger.Debug("Applied splits",
				"order_id", order.GetID(),
				"transaction_id", transaction.ID,
				"split_count", len(splitRes.Splits),
				"needs_review", needsReview)
		} else {
			h.logger.Debug("[DRY RUN] Would apply splits",
				"order_id", order.GetID(),
				"split_count", len(splitRes.Splits))
		}
	}

	result.Transaction = transaction
	result.Processed = true
	return result, nil
}

// ledgerAmountOrder wraps an order to return a ledger amount for matching
type ledgerAmountOrder struct {
	providers.Order
	ledgerAmount float64
}

// GetTotal returns the ledger amount instead of order total
func (l *ledgerAmountOrder) GetTotal() float64 {
	return l.ledgerAmount
}

// GetOrderReference forwards the optional order reference from the wrapped order.
func (l *ledgerAmountOrder) GetOrderReference() string {
	return providers.OrderReference(l.Order)
}

// AsWalmartOrder converts a providers.Order to WalmartOrder if possible
func AsWalmartOrder(order providers.Order) (WalmartOrder, bool) {
	walmartOrder, ok := order.(*walmartprovider.Order)
	if !ok {
		return nil, false
	}
	return walmartOrder, true
}
