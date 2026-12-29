package handlers

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/matcher"
	"github.com/eshaffer321/itemize/internal/domain/splitter"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

const temporaryAmazonCategory = "[TEMP] Amazon"

// ProcessRefund categorizes one directly reported Amazon refund only when its
// item and matching Monarch credit are both unambiguous.
func (h *AmazonHandler) ProcessRefund(
	ctx context.Context,
	refund *amazonprovider.RefundOrder,
	monarchTxns []*monarch.Transaction,
	usedTxnIDs map[string]bool,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	dryRun bool,
) (*ProcessResult, error) {
	result := &ProcessResult{}
	if refund == nil {
		result.Skipped = true
		result.SkipReason = "missing Amazon refund record"
		return result, nil
	}
	record := refund.Record()
	switch {
	case !record.HasRefundTotal || record.RefundAmount <= 0:
		result.Skipped = true
		result.SkipReason = "Amazon did not report a refund total"
		return result, nil
	case record.RefundIssuedAt == nil:
		result.Skipped = true
		result.SkipReason = "Amazon did not report a refund-issued date"
		return result, nil
	case record.RMAID == "":
		result.Skipped = true
		result.SkipReason = "Amazon did not report an RMA ID"
		return result, nil
	case len(record.Items) != 1:
		result.Skipped = true
		result.SkipReason = "multiple returned items lack an authoritative item-level refund allocation"
		return result, nil
	}
	// The bank feed shows only the card portion of a refund; anything returned
	// to points or gift-card balance never appears in Monarch.
	bankAmount := record.BankRefundAmount()
	if bankAmount <= 0 {
		result.Skipped = true
		result.SkipReason = fmt.Sprintf("Amazon refunded $%.2f to points or gift-card balance; there is no bank credit to categorize", record.RefundAmount)
		return result, nil
	}

	eligible := eligibleAmazonRefundTransactions(monarchTxns)

	matchResult, err := h.matcher.FindUniqueMatch(refund, eligible, usedTxnIDs)
	if errors.Is(err, matcher.ErrAmbiguousMatch) {
		result.Skipped = true
		result.SkipReason = fmt.Sprintf("ambiguous Amazon refund credit for $%.2f on %s", bankAmount, record.RefundIssuedAt.Format("2006-01-02"))
		return result, nil
	}
	if err != nil {
		return nil, fmt.Errorf("amazon refund match error: %w", err)
	}
	if matchResult == nil {
		result.Skipped = true
		result.SkipReason = fmt.Sprintf("no unique temporary Amazon credit found for $%.2f", bankAmount)
		return result, nil
	}

	transaction := matchResult.Transaction
	splitRes, outcome, skip, err := h.splitForApply(ctx, h.splitter, refund, transaction, catCategories, monarchCategories, ReviewKindRefund, dryRun)
	if err != nil {
		return nil, fmt.Errorf("amazon refund %w", err)
	}
	if skip != nil {
		return skip, nil
	}
	result.Review = outcome
	result.Splits = splitRes.Splits
	result.CategorizedItems = splitRes.Items
	result.Categorizations = splitRes.Categorizations
	result.MatchedTransactionCount = 1
	meta := h.syncMeta
	meta.RequireSnapshot = true
	if splitRes.Splits == nil {
		categoryID := splitRes.CategoryID
		notes := splitRes.Notes
		if categoryID == "" {
			result.Skipped = true
			result.SkipReason = "categorizer did not return a valid Monarch category"
			return result, nil
		}
		result.CategoryID = categoryID
		result.CategoryName = splitRes.CategoryName
		if result.CategoryName == "" {
			result.CategoryName = splitter.ExtractSingleCategoryHeader(notes)
		}
		result.MonarchNotes = notes
		if !dryRun {
			needsReview := ShouldReviewOrder(result.Categorizations, true, meta)
			if updateErr := ApplySingleTransaction(ctx, h.monarch, transaction, &monarch.UpdateTransactionParams{
				CategoryID: &categoryID,
				Notes:      &notes,
			}, needsReview, meta, h.logger, refund.GetID()); updateErr != nil {
				return nil, fmt.Errorf("amazon refund transaction update error: %w", updateErr)
			}
		}
	} else if !dryRun {
		needsReview := ShouldReviewOrder(result.Categorizations, true, meta)
		if updateErr := ApplySplitTransaction(ctx, h.monarch, transaction, splitRes.Splits, needsReview, meta, h.logger, refund.GetID()); updateErr != nil {
			return nil, fmt.Errorf("amazon refund split update error: %w", updateErr)
		}
	}

	usedTxnIDs[transaction.ID] = true
	result.Transaction = transaction
	result.Processed = true
	h.logger.Info("Categorized Amazon refund",
		"order_id", record.OrderID,
		"rma_id", record.RMAID,
		"transaction_id", transaction.ID,
		"refund_amount", record.RefundAmount,
		"bank_refund_amount", bankAmount,
		"item_asin", record.Items[0].ASIN,
		"dry_run", dryRun)
	return result, nil
}

// ProcessRefundGroup handles indistinguishable same-day/same-amount credits
// only when the group cardinality matches and every returned item resolves to
// the same category. No transaction-to-ASIN assignment is asserted.
func (h *AmazonHandler) ProcessRefundGroup(
	ctx context.Context,
	refunds []*amazonprovider.RefundOrder,
	monarchTxns []*monarch.Transaction,
	usedTxnIDs map[string]bool,
	catCategories []categorizer.Category,
	monarchCategories []*monarch.TransactionCategory,
	dryRun bool,
) ([]*ProcessResult, string, error) {
	if len(refunds) < 2 {
		return nil, "refund group requires at least two records", nil
	}
	base := refunds[0].Record()
	if base.RefundIssuedAt == nil {
		return nil, "Amazon did not report a refund-issued date", nil
	}
	issuedDate := base.RefundIssuedAt.Format("2006-01-02")
	bankAmount := base.BankRefundAmount()
	for _, refund := range refunds {
		if refund == nil {
			return nil, "missing Amazon refund record", nil
		}
		record := refund.Record()
		if !record.HasRefundTotal || record.RefundIssuedAt == nil || record.RMAID == "" || len(record.Items) != 1 {
			return nil, "refund group lacks authoritative single-item detail", nil
		}
		if math.Abs(record.BankRefundAmount()-bankAmount) > 0.001 || record.RefundIssuedAt.Format("2006-01-02") != issuedDate {
			return nil, "refund group does not share one amount and issued date", nil
		}
	}

	summaryLine := fmt.Sprintf("- %d indistinguishable Amazon refunds of $%.2f issued %s", len(refunds), bankAmount, issuedDate)
	returnedLines := make([]string, len(refunds))
	for i, refund := range refunds {
		record := refund.Record()
		returnedLines[i] = fmt.Sprintf("- Returned: %s (ASIN %s)", record.Items[0].Name, record.Items[0].ASIN)
	}

	candidates := make([]*monarch.Transaction, 0, len(refunds))
	appliedCandidates := make([]*monarch.Transaction, 0)
	for _, tx := range monarchTxns {
		if tx == nil || tx.Pending || tx.Amount <= 0 || tx.HasSplits {
			continue
		}
		if usedTxnIDs[tx.ID] || math.Abs(tx.Amount-bankAmount) > 0.011 || tx.Date.Format("2006-01-02") != issuedDate {
			continue
		}
		if tx.Category == nil || strings.EqualFold(normalizedCategoryName(tx.Category.Name), temporaryAmazonCategory) {
			candidates = append(candidates, tx)
			continue
		}
		if matchesAppliedRefundGroup(tx.Notes, summaryLine, returnedLines) {
			appliedCandidates = append(appliedCandidates, tx)
		}
	}
	totalCandidates := len(candidates) + len(appliedCandidates)
	if totalCandidates != len(refunds) {
		if len(appliedCandidates) == 0 {
			return nil, fmt.Sprintf("refund group has %d Amazon records but %d exact temporary credits", len(refunds), len(candidates)), nil
		}
		return nil, fmt.Sprintf("refund group has %d Amazon records but %d matching credits (%d temporary, %d already applied)", len(refunds), totalCandidates, len(candidates), len(appliedCandidates)), nil
	}
	allCandidates := make([]*monarch.Transaction, 0, totalCandidates)
	allCandidates = append(allCandidates, appliedCandidates...)
	allCandidates = append(allCandidates, candidates...)
	candidates = allCandidates

	perRefundCats := make([][]categorizer.ItemCategorization, len(refunds))
	perRefundItems := make([][]categorizer.Item, len(refunds))
	var flatOrderItems []providers.OrderItem
	var flatItems []categorizer.Item
	var flatCats []categorizer.ItemCategorization
	var allLLMItems []string

	bailWithRollback := func(reason string) ([]*ProcessResult, string, error) {
		if !h.reviewing() || len(allLLMItems) == 0 {
			return nil, reason, nil
		}
		return []*ProcessResult{{Skipped: true, SkipReason: reason, Review: &ReviewOutcome{LLMItems: allLLMItems}}}, reason, nil
	}

	for i, refund := range refunds {
		splitRes, err := h.splitter.SplitOrder(ctx, refund, candidates[0], catCategories, monarchCategories)
		if err != nil {
			return nil, "", fmt.Errorf("amazon refund group categorization failed: %w", err)
		}
		allLLMItems = append(allLLMItems, llmItemNames(splitRes.Categorizations)...)
		if splitRes.Splits != nil {
			return bailWithRollback("returned item did not resolve to one category")
		}
		perRefundItems[i] = splitRes.Items
		catEntry := categorizer.ItemCategorization{
			CategoryID:   splitRes.CategoryID,
			CategoryName: splitRes.CategoryName,
			Confidence:   1.0,
		}
		if catEntry.CategoryName == "" {
			catEntry.CategoryName = splitter.ExtractSingleCategoryHeader(splitRes.Notes)
		}
		if catEntry.CategoryName == "" {
			catEntry.CategoryName = splitRes.Notes
		}
		if len(splitRes.Categorizations) > 0 {
			catEntry = splitRes.Categorizations[0]
			if catEntry.CategoryID == "" {
				catEntry.CategoryID = splitRes.CategoryID
			}
			if catEntry.CategoryName == "" {
				catEntry.CategoryName = splitter.ExtractSingleCategoryHeader(splitRes.Notes)
			}
			perRefundCats[i] = splitRes.Categorizations
		} else {
			if len(splitRes.Items) > 0 {
				catEntry.ItemName = splitRes.Items[0].Name
			}
			perRefundCats[i] = []categorizer.ItemCategorization{catEntry}
		}
		orderItems := refund.GetItems()
		flatOrderItems = append(flatOrderItems, orderItems...)
		if len(splitRes.Items) > 0 {
			flatItems = append(flatItems, splitRes.Items[0])
		}
		flatCats = append(flatCats, catEntry)
	}

	var groupOutcome *ReviewOutcome
	if h.reviewing() && len(flatItems) == len(refunds) {
		totalCredit := math.Round(float64(len(candidates))*bankAmount*100) / 100
		groupView := &refundGroupOrderView{
			id:    fmt.Sprintf("refund-group-%s-$%.2f", issuedDate, bankAmount),
			date:  *base.RefundIssuedAt,
			total: totalCredit,
			items: flatOrderItems,
		}
		previewTx := &monarch.Transaction{
			ID:     candidates[0].ID,
			Amount: totalCredit,
			Date:   candidates[0].Date,
		}
		groupSplit, err := h.splitter.BuildSplitResult(groupView, previewTx, flatItems, flatCats)
		if err != nil {
			return nil, "", fmt.Errorf("amazon refund group preview failed: %w", err)
		}
		memberOrderIDs := make([]string, 0, len(refunds))
		for _, rf := range refunds {
			if id := rf.GetID(); id != "" {
				memberOrderIDs = append(memberOrderIDs, id)
			}
		}
		var skip *ProcessResult
		groupSplit, groupOutcome, skip, err = h.gate(ctx, h.splitter, groupView, previewTx, sortedTransactionIDs(candidates...), memberOrderIDs, groupSplit, catCategories, ReviewKindRefund, false, len(candidates), dryRun)
		if err != nil {
			return nil, "", err
		}
		if skip != nil {
			if skip.Review != nil {
				skip.Review.LLMItems = allLLMItems
			}
			return []*ProcessResult{skip}, skip.SkipReason, nil
		}
		if groupSplit != nil && len(groupSplit.Categorizations) == len(refunds) {
			for i := range refunds {
				flatCats[i] = groupSplit.Categorizations[i]
				perRefundCats[i] = []categorizer.ItemCategorization{groupSplit.Categorizations[i]}
			}
		}
	}

	categoryID := ""
	categoryName := ""
	for _, catEntry := range flatCats {
		if catEntry.CategoryID == "" {
			return bailWithRollback("categorizer did not return a valid Monarch category")
		}
		if categoryID == "" {
			categoryID = catEntry.CategoryID
			categoryName = catEntry.CategoryName
			continue
		}
		if catEntry.CategoryID != categoryID {
			return bailWithRollback("indistinguishable refund items have different categories")
		}
	}

	noteLines := []string{fmt.Sprintf("%s:", categoryName), summaryLine}
	noteLines = append(noteLines, returnedLines...)
	noteLines = append(noteLines, "- Amazon identifies the return group; the bank feed does not identify the individual credit-to-item mapping.")
	if h.splitter.IncludeOrderLinks() {
		if refs := collectOrderReferences(refunds); len(refs) > 0 {
			noteLines = append(noteLines, "", strings.Join(refs, "\n"))
		}
	}
	notes := strings.Join(noteLines, "\n")

	var groupCats []categorizer.ItemCategorization
	for _, cats := range perRefundCats {
		groupCats = append(groupCats, cats...)
	}
	groupNeedsReview := ShouldReviewOrder(groupCats, true, h.syncMeta)

	appliedSet := make(map[string]bool, len(appliedCandidates))
	for _, tx := range appliedCandidates {
		appliedSet[tx.ID] = true
	}
	// Require snapshot only before the first Monarch write for this group.
	wroteAny := len(appliedCandidates) > 0

	results := make([]*ProcessResult, 0, len(candidates))
	for i, transaction := range candidates {
		alreadyApplied := appliedSet[transaction.ID] && transaction.Category != nil && transaction.Category.ID == categoryID && transaction.Notes == notes
		if !dryRun && !alreadyApplied {
			meta := h.syncMeta
			meta.RequireSnapshot = !wroteAny
			if err := ApplySingleTransaction(ctx, h.monarch, transaction, &monarch.UpdateTransactionParams{
				CategoryID: &categoryID,
				Notes:      &notes,
			}, groupNeedsReview, meta, h.logger, "amazon-refund-group"); err != nil {
				return results, "", fmt.Errorf("amazon refund group transaction update failed: %w", err)
			}
			wroteAny = true
		}
		usedTxnIDs[transaction.ID] = true
		var rev *ReviewOutcome
		if i == 0 {
			rev = groupOutcome
		}
		results = append(results, &ProcessResult{
			Processed:               true,
			Transaction:             transaction,
			MatchedTransactionCount: 1,
			CategoryID:              categoryID,
			CategoryName:            categoryName,
			MonarchNotes:            notes,
			CategorizedItems:        perRefundItems[i],
			Categorizations:         perRefundCats[i],
			Review:                  rev,
		})
	}
	h.logger.Info("Categorized indistinguishable Amazon refund group",
		"refund_count", len(refunds),
		"refund_amount", bankAmount,
		"issued_date", issuedDate,
		"category_id", categoryID,
		"dry_run", dryRun)
	return results, "", nil
}

type refundGroupOrderView struct {
	id    string
	date  time.Time
	total float64
	items []providers.OrderItem
}

func (g *refundGroupOrderView) GetID() string                   { return g.id }
func (g *refundGroupOrderView) GetDate() time.Time              { return g.date }
func (g *refundGroupOrderView) GetTotal() float64               { return g.total }
func (g *refundGroupOrderView) GetSubtotal() float64            { return g.total }
func (g *refundGroupOrderView) GetTax() float64                 { return 0 }
func (g *refundGroupOrderView) GetTip() float64                 { return 0 }
func (g *refundGroupOrderView) GetFees() float64                { return 0 }
func (g *refundGroupOrderView) GetItems() []providers.OrderItem { return g.items }
func (g *refundGroupOrderView) GetProviderName() string         { return "Amazon" }
func (g *refundGroupOrderView) GetRawData() interface{}         { return nil }

func eligibleAmazonRefundTransactions(monarchTxns []*monarch.Transaction) []*monarch.Transaction {
	eligible := make([]*monarch.Transaction, 0, len(monarchTxns))
	for _, tx := range monarchTxns {
		if tx == nil || tx.Pending || tx.Amount <= 0 || tx.HasSplits {
			continue
		}
		if tx.Category != nil && !strings.EqualFold(normalizedCategoryName(tx.Category.Name), temporaryAmazonCategory) {
			continue
		}
		eligible = append(eligible, tx)
	}
	return eligible
}

func matchesAppliedRefundGroup(notes, summaryLine string, returnedLines []string) bool {
	if !strings.Contains(notes, summaryLine) {
		return false
	}
	for _, line := range returnedLines {
		if !strings.Contains(notes, line) {
			return false
		}
	}
	return true
}

func normalizedCategoryName(name string) string {
	return strings.Join(strings.Fields(name), " ")
}

func collectOrderReferences(refunds []*amazonprovider.RefundOrder) []string {
	seen := make(map[string]bool, len(refunds))
	refs := make([]string, 0, len(refunds))
	for _, refund := range refunds {
		ref := providers.OrderReference(refund)
		if ref == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		refs = append(refs, ref)
	}
	return refs
}
