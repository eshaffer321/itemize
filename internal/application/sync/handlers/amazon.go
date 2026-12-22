// Package handlers provides provider-specific order processing logic.
package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	"github.com/eshaffer321/itemize/internal/domain/allocator"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/matcher"
	"github.com/eshaffer321/itemize/internal/domain/splitter"
	"github.com/eshaffer321/itemize/internal/domain/validator"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// AmazonOrder extends providers.Order with Amazon-specific methods
type AmazonOrder interface {
	providers.Order
	GetFinalCharges() ([]float64, error)
	// GetFinalChargeDates returns each bank charge's date, aligned with
	// GetFinalCharges. Zero or missing entries mean the date is unknown.
	GetFinalChargeDates() []time.Time
	GetNonBankAmount() (float64, error)
	IsMultiDelivery() (bool, error)
	// GetItemsForCharge returns only the items that belong to the shipment
	// matching the given charge amount. Falls back to all items when shipment
	// data is unavailable or the order has a single shipment.
	GetItemsForCharge(chargeAmount float64) []providers.OrderItem
}

// TransactionConsolidator consolidates multiple transactions into one
type TransactionConsolidator interface {
	ConsolidateTransactions(ctx context.Context, transactions []*monarch.Transaction, order providers.Order, dryRun bool) (*ConsolidationResult, error)
}

// ConsolidationResult holds the result of consolidating transactions
type ConsolidationResult struct {
	ConsolidatedTransaction *monarch.Transaction
	FailedDeletions         []string
}

// CategorySplitter categorizes an order's items and builds its Monarch splits
// or single-category update. *splitter.Splitter implements it.
type CategorySplitter interface {
	// SplitOrder categorizes the order's items and returns the splits or
	// single-category metadata with per-item provenance.
	SplitOrder(ctx context.Context, order providers.Order, transaction *monarch.Transaction, catCategories []categorizer.Category, monarchCategories []*monarch.TransactionCategory) (*splitter.SplitResult, error)
	// BuildSplitResult re-splits already-categorized items without calling the
	// categorizer, e.g. after a review edit or a deferred consolidation.
	BuildSplitResult(order providers.Order, transaction *monarch.Transaction, items []categorizer.Item, categorizations []categorizer.ItemCategorization) (*splitter.SplitResult, error)
	// IncludeOrderLinks reports whether notes append the order link footer.
	IncludeOrderLinks() bool
}

// extractCategoryNameFromNotes returns the notes' category header ("Groceries:"
// -> "Groceries") when notes describe a single category section. Multi-section
// grouped notes (mixed unassigned or unpriced multi-category) return "" so
// handlers do not mislabel the whole transaction with the first group's name.
func extractCategoryNameFromNotes(notes string) string {
	sections := strings.Split(notes, "\n\n")
	var header string
	sectionCount := 0
	for _, section := range sections {
		firstLine, rest, hasNewline := strings.Cut(section, "\n")
		if !hasNewline || !strings.HasPrefix(rest, "- ") {
			continue
		}
		if idx := strings.Index(firstLine, ":"); idx > 0 {
			name := strings.TrimSpace(firstLine[:idx])
			if name != "" {
				sectionCount++
				if sectionCount > 1 {
					return ""
				}
				header = name
			}
		}
	}
	if sectionCount == 1 {
		return header
	}
	if len(sections) == 1 {
		if idx := strings.Index(notes, ":"); idx > 0 {
			return strings.TrimSpace(notes[:idx])
		}
	}
	return ""
}

// MonarchClient provides access to Monarch API
type MonarchClient interface {
	UpdateTransaction(ctx context.Context, id string, params *monarch.UpdateTransactionParams) error
	UpdateSplits(ctx context.Context, id string, splits []*monarch.TransactionSplit) error
	GetSplits(ctx context.Context, id string) ([]*monarch.TransactionSplit, error)
	SetTransactionTags(ctx context.Context, id string, tagIDs ...string) error
}

// LedgerData represents ledger data that can be saved
type LedgerData struct {
	OrderID            string
	Provider           string
	RawJSON            string
	PaymentMethods     []PaymentMethodData
	TotalCharged       float64
	ChargeCount        int
	PaymentMethodTypes string
	HasRefunds         bool
	IsValid            bool
	ValidationNotes    string
}

// PaymentMethodData represents a single payment method's charges
type PaymentMethodData struct {
	PaymentType  string
	CardType     string
	CardLastFour string
	FinalCharges []float64
	ChargedDates []time.Time
	TotalCharged float64
}

// LedgerStorage provides access to ledger persistence
type LedgerStorage interface {
	SaveLedger(ledger *LedgerData, syncRunID int64) error
}

// ProcessResult holds the result of processing an order
type ProcessResult struct {
	Processed   bool
	Skipped     bool
	SkipReason  string
	Allocations *allocator.Result
	Splits      []*monarch.TransactionSplit
	Refunds     []RefundProcessResult

	// Transaction tracking for audit trail - the matched/consolidated transaction
	Transaction             *monarch.Transaction
	MatchedTransactionCount int

	// Audit trail fields for single-category orders
	CategoryID   string // Category ID assigned (for single-category updates)
	CategoryName string // Human-readable category name
	MonarchNotes string // Notes sent to Monarch

	// Per-item categorization provenance captured from the splitter
	CategorizedItems []categorizer.Item
	Categorizations  []categorizer.ItemCategorization

	// Debug/reconciliation audit fields
	ExpectedAmount         float64
	MatchDiagnosticsJSON   string
	ReconciledTransactions []*monarch.Transaction

	// Review is set when the order went through interactive review.
	Review *ReviewOutcome
	// SkippedReviews holds review outcomes from skipped sub-charges (e.g. an
	// inline refund skipped after the parent purchase was approved) so their
	// fresh LLM cache guesses are still rolled back.
	SkippedReviews []*ReviewOutcome
	// RecordedItems, when non-empty, overrides order.GetItems() when persisting
	// the processing record (e.g. a refund-only Walmart order so the parent
	// purchase's items are not recorded against the refund transaction).
	RecordedItems []providers.OrderItem
	// QuitRequested is set when the user chose to stop processing further orders.
	QuitRequested bool
}

// RefundProcessResult describes a refund transaction categorized for an order.
type RefundProcessResult struct {
	Amount           float64
	Transaction      *monarch.Transaction
	Splits           []*monarch.TransactionSplit
	CategoryID       string
	CategoryName     string
	MonarchNotes     string
	CategorizedItems []categorizer.Item
	Categorizations  []categorizer.ItemCategorization
	Review           *ReviewOutcome
}

// AmazonHandler processes Amazon orders with pro-rata allocation
type AmazonHandler struct {
	matcher      *matcher.Matcher
	consolidator TransactionConsolidator
	splitter     CategorySplitter
	monarch      MonarchClient
	syncMeta     SyncMetadataConfig
	logger       *slog.Logger
	reviewer
}

// SetSyncMetadata configures NeedsReview and optional sync-tag behavior.
func (h *AmazonHandler) SetSyncMetadata(cfg SyncMetadataConfig) {
	h.syncMeta = cfg
}

// NewAmazonHandler creates a new Amazon order handler
func NewAmazonHandler(
	matcher *matcher.Matcher,
	consolidator TransactionConsolidator,
	splitter CategorySplitter,
	monarch MonarchClient,
	logger *slog.Logger,
) *AmazonHandler {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &AmazonHandler{
		matcher:      matcher,
		consolidator: consolidator,
		splitter:     splitter,
		monarch:      monarch,
		logger:       logger,
	}
}

// ProcessOrder processes an Amazon order with pro-rata allocation
func (h *AmazonHandler) ProcessOrder(
	ctx context.Context,
	order AmazonOrder,
	monarchTxns []*monarch.Transaction,
	usedTxnIDs map[string]bool,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	dryRun bool,
) (_ *ProcessResult, err error) {
	result := &ProcessResult{}
	// merged is set once the order's charges are merged in Monarch, so a later
	// failure records it for the next sync to split by ID.
	var merged *monarch.Transaction
	defer func() { err = failedAfterMerge(merged, err) }()

	// An earlier sync may have merged the order's charges and stopped before
	// the split, or before deleting every merged charge. resumed is the merged
	// transaction followed by the charges left to delete. Finishing it needs
	// none of Amazon's charge data, so a missing answer doesn't skip it.
	resumed, err := recordedMerge(recordedMergeFrom(ctx), h.logger, usedTxnIDs)
	if err != nil {
		return nil, err
	}

	// Step 1: Get bank charges
	bankCharges, err := order.GetFinalCharges()
	if err != nil && resumed == nil {
		switch {
		case errors.Is(err, amazonprovider.ErrTransactionsUnavailable):
			h.logger.Warn("Order transactions unavailable; skipping without marking pending",
				"order_id", order.GetID(),
				"order_total", order.GetTotal(),
				"error", err)
			result.Skipped = true
			result.SkipReason = SkipReasonTransactionsUnavailable
			return result, nil
		case errors.Is(err, amazonprovider.ErrPaymentPending):
			h.logger.Info("Order payment pending (not yet shipped)",
				"order_id", order.GetID(),
				"order_total", order.GetTotal())
			result.Skipped = true
			result.SkipReason = SkipReasonNotCharged
			return result, nil
		case errors.Is(err, amazonprovider.ErrGiftCardOrder):
			h.logger.Info("Order paid entirely with gift cards/points — no bank transaction to match",
				"order_id", order.GetID(),
				"order_total", order.GetTotal())
			result.Skipped = true
			result.SkipReason = "paid entirely with gift cards/points"
			return result, nil
		default:
			return nil, fmt.Errorf("failed to get bank charges: %w", err)
		}
	}

	h.logger.Debug("Got bank charges",
		"order_id", order.GetID(),
		"charges", bankCharges,
		"charge_count", len(bankCharges))

	// Step 2: Get non-bank amount (points, gift cards, etc.)
	nonBankAmount, err := order.GetNonBankAmount()
	if err != nil && resumed == nil {
		return nil, fmt.Errorf("failed to get non-bank amount: %w", err)
	}

	h.logger.Debug("Got non-bank amount",
		"order_id", order.GetID(),
		"non_bank_amount", nonBankAmount)

	// Step 3: Validate charges
	validation := validator.ValidateCharges(bankCharges, order.GetTotal(), nonBankAmount)

	// Step 4: Match to Monarch transactions
	var matchedTxns []*monarch.Transaction
	var consolidatedTxn *monarch.Transaction
	monarchDiscovered := false // true when we matched via subset search rather than provider charges

	// Charges that meet or exceed the expected amount fully cover the order, so
	// the card charges Amazon attributes to it are the ground truth for what
	// hit the bank. Overcharges happen when a discount shown on the order is
	// not applied to the card charge.
	chargesCoverOrder := validation.Valid || validation.Difference > 0
	var reportedTxns []*monarch.Transaction
	reportedFound := 0
	if resumed == nil && chargesCoverOrder {
		reportedTxns, reportedFound, err = h.matchReportedCharges(order, monarchTxns, usedTxnIDs, bankCharges)
		if err != nil {
			return nil, err
		}
	}
	if resumed == nil && chargesCoverOrder && reportedTxns == nil && len(bankCharges) > 1 {
		if mergedTxn := h.findMergedTransaction(order, monarchTxns, usedTxnIDs, bankCharges); mergedTxn != nil {
			skip, checkErr := checkUnrecordedMerge(h.logger, h.matcher, order, mergedTxn, monarchTxns, usedTxnIDs, bankCharges, order.GetFinalChargeDates())
			if checkErr != nil {
				return nil, checkErr
			}
			if skip != nil {
				return skip, nil
			}
			resumed = []*monarch.Transaction{mergedTxn}
		}
	}

	switch {
	case resumed != nil:
		if skip := beginRecordedMerge(h.logger, order.GetID(), usedTxnIDs, resumed); skip != nil {
			return skip, nil
		}
		matchedTxns = resumed
		if len(resumed) == 1 {
			merged = resumed[0]
		}

	case reportedTxns != nil:
		matchedTxns = reportedTxns
		if validation.Valid {
			h.logger.Debug("Matched reported charges",
				"order_id", order.GetID(),
				"transaction_count", len(matchedTxns))
		} else {
			h.logger.Info("Matched reported card charges that differ from order total",
				"order_id", order.GetID(),
				"bank_sum", validation.BankChargesSum,
				"expected", validation.ExpectedSum,
				"difference", validation.Difference)
		}
		if len(matchedTxns) > 1 {
			h.logger.Info("Matched all transactions for multi-delivery order",
				"order_id", order.GetID(),
				"transaction_count", len(matchedTxns))
		}

	case validation.Valid && len(bankCharges) == 1:
		result.Skipped = true
		result.SkipReason = "no matching transaction found"
		result.ExpectedAmount = bankCharges[0]
		result.MatchDiagnosticsJSON = BuildMatchDiagnostics(order.GetID(), order.GetDate(), bankCharges[0], monarchTxns, usedTxnIDs)
		h.logger.Info("No matching transaction found",
			"order_id", order.GetID(),
			"expected_amount", bankCharges[0])
		return result, nil

	case validation.Valid && reportedFound > 0:
		// Some of the order's charges are in Monarch; the rest have not posted yet.
		result.Skipped = true
		result.SkipReason = FormatPartialChargesSkipReason(reportedFound, len(bankCharges))
		h.logger.Info("Waiting for remaining Amazon charges to post",
			"order_id", order.GetID(),
			"expected", len(bankCharges),
			"found", reportedFound)
		return result, nil

	case validation.Valid:
		result.Skipped = true
		result.SkipReason = fmt.Sprintf("could not find all transactions: expected %d, found %d",
			len(bankCharges), reportedFound)
		h.logger.Info("Not all transactions found",
			"order_id", order.GetID(),
			"expected", len(bankCharges),
			"found", reportedFound)
		return result, nil

	default:
		// Provider charges don't reconcile with the order total (common for
		// multi-shipment orders where later charges post after the provider
		// visited the order details page, or exchange orders where Amazon lists
		// a replacement charge under the original order). Search Monarch for a
		// subset summing to the expected bank charge total.
		h.logger.Debug("Provider charges incomplete, attempting Monarch-side discovery",
			"order_id", order.GetID(),
			"provider_charge_sum", validation.BankChargesSum,
			"expected", validation.ExpectedSum)

		discovered, discoverErr := h.discoverMonarchTransactions(order, validation, nonBankAmount, monarchTxns, usedTxnIDs, bankCharges)
		if discoverErr != nil {
			logFn := h.logger.Info
			if validation.Difference > 0 {
				logFn = h.logger.Warn
			}
			logFn("Charge validation failed and Monarch discovery found no match",
				"order_id", order.GetID(),
				"reason", validation.Reason,
				"bank_sum", validation.BankChargesSum,
				"expected", validation.ExpectedSum,
				"difference", validation.Difference,
				"discovery_error", discoverErr.Error())
			result.Skipped = true
			result.SkipReason = validation.Reason
			return result, nil
		}

		matchedTxns = discovered
		monarchDiscovered = true
		h.logger.Info("Monarch-side discovery found matching transactions",
			"order_id", order.GetID(),
			"count", len(matchedTxns))
	}

	// Never consolidate multiple pending bank-feed rows. Pending transactions
	// can be replaced when they post, so deleting or merging them would create
	// unstable transaction history that cannot be reconciled by a single stored
	// transaction ID. Single pending charges remain safe to categorize
	// provisionally and are reconciled by the orchestrator after posting.
	// Return before claiming usedTxnIDs so a skipped pending order does not lock
	// transactions across the sync run.
	if len(matchedTxns) > 1 && hasPendingTransaction(matchedTxns) {
		result.Skipped = true
		result.SkipReason = SkipReasonAwaitingPosting
		h.logger.Info("Waiting for all Amazon charges to post before consolidation",
			"order_id", order.GetID(),
			"transaction_count", len(matchedTxns))
		return result, nil
	}
	if skip := skipIfAlreadySplit(h.logger, order.GetID(), usedTxnIDs, matchedTxns...); skip != nil {
		return skip, nil
	}

	for _, t := range matchedTxns {
		usedTxnIDs[t.ID] = true
	}

	// Step 5: Prepare to consolidate multi-transaction matches. Run allocation
	// before merging charges, and wait for approval when reviewing interactively.
	result.MatchedTransactionCount = len(matchedTxns)
	deferConsolidation := h.reviewing() && len(matchedTxns) > 1
	mergeTotal := sumMatchedTransactions(matchedTxns)
	var preview *monarch.Transaction // what review shows before the merge; nil sums matchedTxns
	if resumed != nil {
		// The merged transaction already carries the total; the rest are leftovers.
		mergeTotal = math.Abs(resumed[0].Amount)
		preview = resumed[0]
	}
	consolidate := func() error {
		consolidationOrder := providers.Order(order)
		if mergeTotal > 0 {
			consolidationOrder = &bankChargeOrder{
				Order:      order,
				bankCharge: mergeTotal,
			}
		}
		mergedTxn, err := mergeCharges(ctx, h.consolidator, matchedTxns, consolidationOrder, dryRun)
		if err != nil {
			return fmt.Errorf("consolidation error: %w", err)
		}
		consolidatedTxn = mergedTxn
		merged = mergedTxn
		h.logger.Info("Consolidated transactions",
			"order_id", order.GetID(),
			"consolidated_id", consolidatedTxn.ID,
			"original_count", len(matchedTxns))
		return nil
	}
	// Step 6: Pro-rata allocation
	// For Monarch-discovered charges, use the order total and all items since we
	// don't have per-shipment mapping. For provider-validated charges, use the
	// per-shipment breakdown when available.
	var chargeAmount float64
	var allocationTotal float64
	switch {
	case resumed != nil:
		// The merged transaction carries the total; the rest are leftovers.
		chargeAmount = mergeTotal
		allocationTotal = mergeTotal
	case monarchDiscovered:
		for _, t := range matchedTxns {
			allocationTotal += math.Abs(t.Amount)
		}
		chargeAmount = allocationTotal
	default:
		chargeAmount = validation.BankChargesSum
		if len(bankCharges) == 1 {
			chargeAmount = bankCharges[0]
		}
		allocationTotal = validation.BankChargesSum
	}
	orderItems := order.GetItemsForCharge(chargeAmount)
	items := make([]allocator.Item, len(orderItems))
	for i, item := range orderItems {
		items[i] = allocator.Item{
			Name:      item.GetName(),
			ListPrice: item.GetPrice(),
		}
	}

	allocResult, err := allocator.Allocate(items, allocationTotal)
	if err != nil {
		return nil, fmt.Errorf("allocation error: %w", err)
	}

	result.Allocations = allocResult

	h.logger.Debug("Allocated costs",
		"order_id", order.GetID(),
		"multiplier", allocResult.Multiplier,
		"total_allocated", allocResult.TotalAllocated,
		"monarch_discovered", monarchDiscovered)

	if !deferConsolidation {
		if len(matchedTxns) > 1 {
			if err := consolidate(); err != nil {
				return nil, err
			}
		} else if len(matchedTxns) == 1 {
			consolidatedTxn = matchedTxns[0]
		}
	}

	// Step 7: Create an allocated order for the splitter using the per-shipment items
	allocatedOrder := &allocatedAmazonOrder{
		Order:       order,
		allocations: allocResult.Allocations,
		baseItems:   orderItems,
	}

	// Step 8: Categorize and create splits (reviewed interactively when enabled)
	var splitRes *splitter.SplitResult
	var outcome *ReviewOutcome
	if deferConsolidation {
		approved, skip, reviewErr := h.reviewBeforeConsolidation(ctx, h.splitter, allocatedOrder, matchedTxns, preview, usedTxnIDs, catCategories, monarchCategories, ReviewKindOrder, dryRun)
		if reviewErr != nil {
			return nil, reviewErr
		}
		if skip != nil {
			return skip, nil
		}
		if err := consolidate(); err != nil {
			return nil, err
		}
		splitRes, err = h.splitter.BuildSplitResult(allocatedOrder, consolidatedTxn, approved.items, approved.categorizations)
		if err != nil {
			return nil, err
		}
		outcome = approved.review
	} else {
		var skip *ProcessResult
		splitRes, outcome, skip, err = h.splitForApply(ctx, h.splitter, allocatedOrder, consolidatedTxn, catCategories, monarchCategories, ReviewKindOrder, dryRun)
		if err != nil {
			return nil, err
		}
		if skip != nil {
			releaseTransactions(usedTxnIDs, matchedTxns...)
			return skip, nil
		}
	}
	result.Review = outcome

	result.Splits = splitRes.Splits
	result.CategorizedItems = splitRes.Items
	result.Categorizations = splitRes.Categorizations

	// Step 9: Apply to Monarch
	if splitRes.Splits == nil {
		categoryID := splitRes.CategoryID
		notes := splitRes.Notes

		// Populate audit trail fields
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
			// Only set category if the LLM returned a valid Monarch category ID.
			// An empty ID means the categorizer couldn't map to a known category —
			// we still write notes so the order is recorded, but skip the category
			// update to avoid a Monarch API error.
			if categoryID != "" {
				params.CategoryID = &categoryID
			} else {
				h.logger.Warn("Skipping category update — no valid Monarch category ID returned by LLM",
					"order_id", order.GetID(),
					"transaction_id", consolidatedTxn.ID,
					"category_name", result.CategoryName)
			}
			if err := ApplySingleTransaction(ctx, h.monarch, consolidatedTxn, params, needsReview, h.syncMeta, h.logger, order.GetID()); err != nil {
				return nil, fmt.Errorf("update transaction error: %w", err)
			}
			h.logger.Debug("Updated transaction notes",
				"order_id", order.GetID(),
				"transaction_id", consolidatedTxn.ID,
				"category_id", categoryID,
				"needs_review", needsReview)
		} else {
			h.logger.Debug("[DRY RUN] Would update transaction",
				"order_id", order.GetID(),
				"category_id", categoryID)
		}
	} else {
		// Multiple categories - apply splits
		if !dryRun {
			needsReview := ShouldReviewOrder(result.Categorizations, true, h.syncMeta)
			if err := ApplySplitTransaction(ctx, h.monarch, consolidatedTxn, splitRes.Splits, needsReview, h.syncMeta, h.logger, order.GetID()); err != nil {
				return nil, fmt.Errorf("update splits error: %w", err)
			}
			h.logger.Debug("Applied splits",
				"order_id", order.GetID(),
				"transaction_id", consolidatedTxn.ID,
				"split_count", len(splitRes.Splits),
				"needs_review", needsReview)
		} else {
			h.logger.Debug("[DRY RUN] Would apply splits",
				"order_id", order.GetID(),
				"split_count", len(splitRes.Splits))
		}
	}

	result.Transaction = consolidatedTxn
	result.Processed = true
	return result, nil
}

// matchReportedCharges finds a Monarch transaction for each card charge Amazon
// reported for the order. It returns the matches only when every charge was
// found, along with how many were found, and does not mark anything as used.
func (h *AmazonHandler) matchReportedCharges(
	order AmazonOrder,
	monarchTxns []*monarch.Transaction,
	usedTxnIDs map[string]bool,
	bankCharges []float64,
) ([]*monarch.Transaction, int, error) {
	if len(bankCharges) == 1 {
		chargeDates := order.GetFinalChargeDates()
		if len(chargeDates) > 0 && !chargeDates[0].IsZero() && bankCharges[0] > 0 {
			multiResult, err := h.matcher.FindMultipleMatchesWithDates(order, monarchTxns, usedTxnIDs, bankCharges, chargeDates)
			if err != nil {
				return nil, 0, fmt.Errorf("match error: %w", err)
			}
			if !multiResult.AllFound || len(multiResult.Matches) == 0 || multiResult.Matches[0] == nil {
				return nil, 0, nil
			}
			tx := multiResult.Matches[0].Transaction
			h.logger.Debug("Matched single transaction",
				"order_id", order.GetID(),
				"transaction_id", tx.ID,
				"amount", math.Abs(tx.Amount))
			return []*monarch.Transaction{tx}, 1, nil
		}
		// Match on the bank charge rather than the order total, which can differ
		// for gift card, points, and discount adjustments.
		matchOrder := &bankChargeOrder{
			Order:      order,
			bankCharge: bankCharges[0],
		}
		matchResult, err := h.matcher.FindMatch(matchOrder, monarchTxns, usedTxnIDs)
		if err != nil {
			return nil, 0, fmt.Errorf("match error: %w", err)
		}
		if matchResult == nil {
			return nil, 0, nil
		}
		h.logger.Debug("Matched single transaction",
			"order_id", order.GetID(),
			"transaction_id", matchResult.Transaction.ID,
			"amount", math.Abs(matchResult.Transaction.Amount))
		return []*monarch.Transaction{matchResult.Transaction}, 1, nil
	}

	multiResult, err := h.matcher.FindMultipleMatchesWithDates(order, monarchTxns, usedTxnIDs, bankCharges, order.GetFinalChargeDates())
	if err != nil {
		return nil, 0, fmt.Errorf("multi-match error: %w", err)
	}
	found := countFoundMatches(multiResult.Matches)
	if !multiResult.AllFound {
		return nil, found, nil
	}
	matched := make([]*monarch.Transaction, 0, len(multiResult.Matches))
	for _, match := range multiResult.Matches {
		matched = append(matched, match.Transaction)
	}
	return matched, found, nil
}

// findMergedTransaction looks for a transaction that an earlier sync merged
// this order's charges into: unclaimed, with a merge note listing the order's
// charges to the cent, carrying their total and dated from the note's first
// charge. It returns the closest by date, or nil.
func (h *AmazonHandler) findMergedTransaction(
	order AmazonOrder,
	monarchTxns []*monarch.Transaction,
	usedTxnIDs map[string]bool,
	bankCharges []float64,
) *monarch.Transaction {
	chargeDates := order.GetFinalChargeDates()
	var best *matcher.MatchResult
	for _, t := range monarchTxns {
		if t == nil {
			continue
		}
		charges, ok := mergeNoteCharges(t.Notes)
		if !ok || !sameCharges(charges, bankCharges) {
			continue
		}
		// Dated from the note's first charge, near any date that charge can have.
		for _, date := range searchDates(chargeDateCandidates(charges, bankCharges, chargeDates), 0) {
			match, err := h.matcher.FindMultipleMatchesWithDates(order, []*monarch.Transaction{t}, usedTxnIDs, []float64{sumCharges(charges)}, []time.Time{date})
			if err != nil || !match.AllFound {
				continue
			}
			if best == nil || match.Matches[0].DateDiff < best.DateDiff {
				best = match.Matches[0]
			}
		}
	}
	if best == nil {
		return nil
	}
	return best.Transaction
}

// discoverMonarchTransactions runs Monarch-side subset discovery when Amazon's
// reported bank charges don't reconcile with the order total.
//
// For undercharges, every charge Amazon already reported must appear in the
// subset (FindSubsetByTotalIncludingAll). For overcharges (e.g. an exchange
// replacement charge listed under the original order), at least one reported
// charge must anchor the subset (FindSubsetByTotalIncluding).
//
// When nonBankAmount > 0, GetNonBankAmount includes both real payment
// reductions (gift cards, Visa points) and non-reducing entries (promotional
// credits/rewards). Because subset discovery cannot know whether the true bank
// total is ExpectedSum or order.GetTotal() while charges are still missing,
// discovery is skipped until Amazon reports all card charges.
func (h *AmazonHandler) discoverMonarchTransactions(
	order AmazonOrder,
	validation *validator.ChargeValidation,
	nonBankAmount float64,
	monarchTxns []*monarch.Transaction,
	usedTxnIDs map[string]bool,
	bankCharges []float64,
) ([]*monarch.Transaction, error) {
	if nonBankAmount > 0 {
		return nil, fmt.Errorf("skipping Monarch-side discovery with non-bank amount $%.2f (expected bank total is ambiguous between $%.2f and $%.2f)",
			nonBankAmount, validation.ExpectedSum, order.GetTotal())
	}
	if validation.BankChargesSum < order.GetTotal() {
		return h.matcher.FindSubsetByTotalIncludingAll(order, monarchTxns, usedTxnIDs, bankCharges)
	}
	return h.matcher.FindSubsetByTotalIncluding(order, monarchTxns, usedTxnIDs, bankCharges)
}

func sumMatchedTransactions(txns []*monarch.Transaction) float64 {
	total := 0.0
	for _, t := range txns {
		if t != nil {
			total += math.Abs(t.Amount)
		}
	}
	return math.Round(total*100) / 100
}

// bankChargeOrder wraps an order to return the bank charge amount for matching
// This handles gift card orders where the order total differs from the bank charge
type bankChargeOrder struct {
	providers.Order
	bankCharge float64
}

// GetTotal returns the bank charge amount instead of order total
func (b *bankChargeOrder) GetTotal() float64 {
	return b.bankCharge
}

// GetOrderReference forwards the optional order reference from the wrapped order.
func (b *bankChargeOrder) GetOrderReference() string {
	return providers.OrderReference(b.Order)
}

// allocatedAmazonOrder wraps an Amazon order with allocated item prices
type allocatedAmazonOrder struct {
	providers.Order
	allocations []allocator.Allocation
	baseItems   []providers.OrderItem // the per-shipment items used for allocation
}

// GetItems returns items with allocated prices
func (a *allocatedAmazonOrder) GetItems() []providers.OrderItem {
	items := make([]providers.OrderItem, len(a.allocations))
	for i, alloc := range a.allocations {
		items[i] = &allocatedItem{
			name:  alloc.Name,
			price: alloc.AllocatedCost,
		}
	}
	return items
}

// GetTax returns zero because GetItems exposes pro-rata shares of the final
// charge, which already includes tax, fees, discounts, and other adjustments.
// Amazon provides only order-level tax here, so the splitter cannot calculate
// exact item-level tax and must not add the aggregate tax a second time.
func (a *allocatedAmazonOrder) GetTax() float64 {
	return 0
}

// GetOrderReference forwards the optional order reference from the wrapped order.
func (a *allocatedAmazonOrder) GetOrderReference() string {
	return providers.OrderReference(a.Order)
}

// allocatedItem represents an item with its allocated cost
type allocatedItem struct {
	name  string
	price float64
}

func (i *allocatedItem) GetName() string        { return i.name }
func (i *allocatedItem) GetPrice() float64      { return i.price }
func (i *allocatedItem) GetQuantity() float64   { return 1 }
func (i *allocatedItem) GetUnitPrice() float64  { return i.price }
func (i *allocatedItem) GetDescription() string { return "" }
func (i *allocatedItem) GetSKU() string         { return "" }
func (i *allocatedItem) GetCategory() string    { return "" }

// AsAmazonOrder converts a providers.Order to AmazonOrder if possible
func AsAmazonOrder(order providers.Order) (AmazonOrder, bool) {
	amazonOrder, ok := order.(*amazonprovider.Order)
	if !ok {
		return nil, false
	}
	return amazonOrder, true
}
