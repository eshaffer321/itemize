package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"strings"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/matcher"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// SimpleHandler processes orders for simple providers like Costco
// that don't have multi-delivery, gift cards, or other special handling.
// It matches orders to transactions by total amount and applies categorization.
type SimpleHandler struct {
	matcher  *matcher.Matcher
	splitter CategorySplitter
	monarch  MonarchClient
	syncMeta SyncMetadataConfig
	logger   *slog.Logger
	reviewer
}

// SetSyncMetadata configures NeedsReview and optional sync-tag behavior.
func (h *SimpleHandler) SetSyncMetadata(cfg SyncMetadataConfig) {
	h.syncMeta = cfg
}

// NewSimpleHandler creates a new simple order handler
func NewSimpleHandler(
	matcher *matcher.Matcher,
	splitter CategorySplitter,
	monarch MonarchClient,
	logger *slog.Logger,
) *SimpleHandler {
	return &SimpleHandler{
		matcher:  matcher,
		splitter: splitter,
		monarch:  monarch,
		logger:   logger,
	}
}

// ProcessOrder processes a simple order by matching to a transaction and applying splits
func (h *SimpleHandler) ProcessOrder(
	ctx context.Context,
	order providers.Order,
	monarchTxns []*monarch.Transaction,
	usedTxnIDs map[string]bool,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	dryRun bool,
) (*ProcessResult, error) {
	result := &ProcessResult{}

	// Step 1: Match transaction using order total
	matchResult, err := h.matcher.FindMatch(order, monarchTxns, usedTxnIDs)
	if err != nil {
		return nil, fmt.Errorf("matching error: %w", err)
	}

	if matchResult == nil {
		diagnostics := buildSimpleMatchDiagnostics(order, monarchTxns, usedTxnIDs)
		result.MatchDiagnosticsJSON = diagnostics
		if reconciled := h.findAlreadySplitTransactions(order, monarchTxns, usedTxnIDs); len(reconciled) > 0 {
			for _, tx := range reconciled {
				usedTxnIDs[tx.ID] = true
			}
			result.Processed = true
			result.Transaction = reconciled[0]
			result.ReconciledTransactions = reconciled
			result.MonarchNotes = "Reconciled already-split Monarch transactions"
			h.logWarn("Order already appears split in Monarch",
				"order_id", order.GetID(),
				"transaction_count", len(reconciled),
				"expected_amount", order.GetTotal())
			return result, nil
		}

		result.Skipped = true
		result.SkipReason = "no matching transaction found"
		h.logWarn("No matching transaction found", "order_id", order.GetID())
		return result, nil
	}

	transaction := matchResult.Transaction
	usedTxnIDs[transaction.ID] = true

	h.logDebug("Matched transaction",
		"order_id", order.GetID(),
		"transaction_id", transaction.ID,
		"amount", math.Abs(transaction.Amount),
		"date_diff_days", matchResult.DateDiff,
	)

	// Step 2: Check if transaction already has splits
	if transaction.HasSplits {
		h.logDebug("Transaction already has splits", "transaction_id", transaction.ID)
		result.Skipped = true
		result.SkipReason = "transaction already has splits"
		return result, nil
	}

	// Step 3: Categorize and create splits
	splitRes, outcome, skip, err := h.splitForApply(ctx, h.splitter, order, transaction, catCategories, monarchCategories, ReviewKindOrder, dryRun)
	if err != nil {
		return nil, err
	}
	if skip != nil {
		releaseTransactions(usedTxnIDs, transaction)
		return skip, nil
	}
	result.Review = outcome

	result.Splits = splitRes.Splits
	result.CategorizedItems = splitRes.Items
	result.Categorizations = splitRes.Categorizations
	result.MatchedTransactionCount = 1

	// Step 4: Apply to Monarch
	if splitRes.Splits == nil {
		// Single category - update transaction category
		return h.applySingleCategory(ctx, order, transaction, splitRes.CategoryID, splitRes.CategoryName, splitRes.Notes, dryRun, result)
	}

	// Multiple categories - apply splits
	return h.applyMultiCategorySplits(ctx, order, transaction, splitRes.Splits, dryRun, result)
}

// applySingleCategory updates a transaction with a single category (no splits)
func (h *SimpleHandler) applySingleCategory(
	ctx context.Context,
	order providers.Order,
	transaction *monarch.Transaction,
	categoryID string,
	categoryName string,
	notes string,
	dryRun bool,
	result *ProcessResult,
) (*ProcessResult, error) {
	h.logDebug("Single category detected - updating transaction category", "order_id", order.GetID())

	// Populate audit trail fields
	result.CategoryID = categoryID
	result.MonarchNotes = notes
	if categoryName == "" {
		categoryName = extractCategoryNameFromNotes(notes)
	}
	result.CategoryName = categoryName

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
		h.logDebug("Updated transaction category",
			"order_id", order.GetID(),
			"transaction_id", transaction.ID,
			"category_id", categoryID,
			"needs_review", needsReview)
	} else {
		h.logDebug("[DRY RUN] Would update transaction category",
			"order_id", order.GetID(),
			"category_id", categoryID)
	}

	result.Transaction = transaction
	result.Processed = true
	return result, nil
}

// applyMultiCategorySplits creates splits for a transaction with multiple categories
func (h *SimpleHandler) applyMultiCategorySplits(
	ctx context.Context,
	order providers.Order,
	transaction *monarch.Transaction,
	splits []*monarch.TransactionSplit,
	dryRun bool,
	result *ProcessResult,
) (*ProcessResult, error) {
	h.logDebug("Multiple categories detected - creating splits",
		"order_id", order.GetID(),
		"split_count", len(splits))

	// Log detailed split information
	for i, split := range splits {
		categoryName := ""
		if split.Category != nil {
			categoryName = split.Category.Name
		} else if colonIdx := strings.Index(split.Notes, ":"); colonIdx > 0 {
			categoryName = split.Notes[:colonIdx]
		}

		h.logDebug("Split details",
			"split_index", i+1,
			"category_id", split.CategoryID,
			"category_name", categoryName,
			"amount", split.Amount,
			"notes", split.Notes,
		)
	}

	if !dryRun {
		needsReview := ShouldReviewOrder(result.Categorizations, true, h.syncMeta)
		if err := ApplySplitTransaction(ctx, h.monarch, transaction, splits, needsReview, h.syncMeta, h.logger, order.GetID()); err != nil {
			return nil, fmt.Errorf("update splits error: %w", err)
		}
		h.logDebug("Applied splits",
			"order_id", order.GetID(),
			"transaction_id", transaction.ID,
			"split_count", len(splits),
			"needs_review", needsReview)
	} else {
		h.logDebug("[DRY RUN] Would apply splits",
			"order_id", order.GetID(),
			"split_count", len(splits))
	}

	result.Transaction = transaction
	result.Processed = true
	return result, nil
}

type simpleMatchCandidate struct {
	ID         string  `json:"id"`
	Date       string  `json:"date"`
	Amount     float64 `json:"amount"`
	AmountDiff float64 `json:"amount_diff"`
	DateDiff   float64 `json:"date_diff_days"`
	Used       bool    `json:"used"`
	HasSplits  bool    `json:"has_splits"`
	Reason     string  `json:"reason"`
}

type simpleMatchDiagnostics struct {
	OrderID        string                 `json:"order_id"`
	OrderDate      string                 `json:"order_date"`
	ExpectedAmount float64                `json:"expected_amount"`
	CandidateCount int                    `json:"candidate_count"`
	Candidates     []simpleMatchCandidate `json:"candidates"`
}

func buildSimpleMatchDiagnostics(order providers.Order, txns []*monarch.Transaction, usedTxnIDs map[string]bool) string {
	const dateTolerance = 5.0
	const amountTolerance = 0.01

	diagnostics := simpleMatchDiagnostics{
		OrderID:        order.GetID(),
		OrderDate:      order.GetDate().Format("2006-01-02"),
		ExpectedAmount: order.GetTotal(),
		CandidateCount: len(txns),
		Candidates:     make([]simpleMatchCandidate, 0, len(txns)),
	}

	for _, tx := range txns {
		dateDiff := math.Abs(tx.Date.Time.Sub(order.GetDate()).Hours() / 24)
		amountDiff := math.Abs(math.Abs(tx.Amount) - math.Abs(order.GetTotal()))
		candidate := simpleMatchCandidate{
			ID:         tx.ID,
			Date:       tx.Date.Format("2006-01-02"),
			Amount:     tx.Amount,
			AmountDiff: amountDiff,
			DateDiff:   dateDiff,
			Used:       usedTxnIDs[tx.ID],
			HasSplits:  tx.HasSplits,
			Reason:     "candidate",
		}
		switch {
		case candidate.Used:
			candidate.Reason = "already_used"
		case tx.Amount > 0 && order.GetTotal() > 0:
			candidate.Reason = "wrong_sign"
		case dateDiff > dateTolerance:
			candidate.Reason = "date_out_of_range"
		case amountDiff > amountTolerance:
			candidate.Reason = "amount_mismatch"
		}
		diagnostics.Candidates = append(diagnostics.Candidates, candidate)
	}

	data, err := json.Marshal(diagnostics)
	if err != nil {
		return ""
	}
	return string(data)
}

func (h *SimpleHandler) findAlreadySplitTransactions(order providers.Order, txns []*monarch.Transaction, usedTxnIDs map[string]bool) []*monarch.Transaction {
	matches, err := h.matcher.FindSubsetByTotal(order, txns, usedTxnIDs)
	if err != nil || len(matches) < 2 {
		return nil
	}
	if !notesMatchOrderItems(matches, order.GetItems()) {
		return nil
	}
	return matches
}

func notesMatchOrderItems(txns []*monarch.Transaction, items []providers.OrderItem) bool {
	if len(items) == 0 {
		return false
	}

	notes := strings.Builder{}
	for _, tx := range txns {
		notes.WriteString(" ")
		notes.WriteString(strings.ToUpper(tx.Notes))
	}
	joinedNotes := notes.String()
	if strings.TrimSpace(joinedNotes) == "" {
		return false
	}

	matches := 0
	for _, item := range items {
		name := strings.ToUpper(strings.TrimSpace(item.GetName()))
		if len(name) < 4 {
			continue
		}
		if strings.Contains(joinedNotes, name) {
			matches++
		}
	}
	return matches >= 1
}

// Nil-safe logging helpers
func (h *SimpleHandler) logDebug(msg string, args ...any) {
	if h.logger != nil {
		h.logger.Debug(msg, args...)
	}
}

func (h *SimpleHandler) logWarn(msg string, args ...any) {
	if h.logger != nil {
		h.logger.Warn(msg, args...)
	}
}
