package handlers

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	walmartprovider "github.com/eshaffer321/itemize/internal/adapters/providers/walmart"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/splitter"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

const processedRefundIDsContextKey walmartContextKey = "walmart_processed_refund_ids"

// WithProcessedRefundIDs records refund transaction IDs already written for a
// pending order on an earlier sync so retries do not re-categorize or overwrite them.
func WithProcessedRefundIDs(ctx context.Context, ids map[string]bool) context.Context {
	if len(ids) == 0 {
		return ctx
	}
	return context.WithValue(ctx, processedRefundIDsContextKey, ids)
}

func processedRefundIDsFrom(ctx context.Context) map[string]bool {
	ids, _ := ctx.Value(processedRefundIDsContextKey).(map[string]bool)
	return ids
}

func copyPrimaryRefundToResult(result *ProcessResult, primary RefundProcessResult) {
	result.Transaction = primary.Transaction
	result.MatchedTransactionCount = 1
	result.Splits = primary.Splits
	result.CategoryID = primary.CategoryID
	result.CategoryName = primary.CategoryName
	result.MonarchNotes = primary.MonarchNotes
	result.CategorizedItems = primary.CategorizedItems
	result.Categorizations = primary.Categorizations
}

// errRefundNotMatched marks a Walmart refund credit that has not posted in Monarch yet.
var errRefundNotMatched = errors.New(SkipReasonRefundNotPosted)

type refundNotMatchedError struct {
	amount float64
}

func (e *refundNotMatchedError) Error() string {
	return fmt.Sprintf("%s for amount %.2f", SkipReasonRefundNotPosted, e.amount)
}

func (e *refundNotMatchedError) Unwrap() error {
	return errRefundNotMatched
}

func (h *WalmartHandler) getRefundItems(order WalmartOrder, refundCount int) ([]providers.OrderItem, error) {
	if refundCount != 1 {
		return nil, nil
	}
	items, err := order.GetRefundItems()
	if err != nil {
		h.logger.Warn("Failed to get refunded Walmart items", "order_id", order.GetID(), "error", err)
		return nil, fmt.Errorf("get Walmart refund items: %w", err)
	}
	return items, nil
}

func (h *WalmartHandler) getRefundCharges(order WalmartOrder) ([]float64, error) {
	refunds, err := order.GetRefundCharges()
	if err != nil {
		if errors.Is(err, walmartprovider.ErrPaymentPending) {
			h.logger.Debug("No refund charges available for pending order",
				"order_id", order.GetID())
			return nil, nil
		}
		h.logger.Warn("Failed to get refund charges",
			"order_id", order.GetID(),
			"error", err)
		return nil, fmt.Errorf("get Walmart refund charges: %w", err)
	}

	if len(refunds) > 0 {
		h.logger.Info("Got refund charges",
			"order_id", order.GetID(),
			"refund_count", len(refunds),
			"refunds", refunds)
	}

	return refunds, nil
}

func (h *WalmartHandler) processRefundOnlyOrder(ctx context.Context, order WalmartOrder, monarchTxns []*monarch.Transaction, usedTxnIDs map[string]bool, catCategories []categorizer.Category, monarchCategories []*monarch.TransactionCategory, refundCharges []float64, refundItems []providers.OrderItem, dryRun bool) (*ProcessResult, error) {
	result := &ProcessResult{}
	if len(refundItems) == 0 {
		result.Skipped = true
		result.SkipReason = "refund item not identified"
		return result, nil
	}
	refunds, splitCredit, err := h.processRefundCharges(ctx, order, monarchTxns, usedTxnIDs, catCategories, monarchCategories, refundCharges, refundItems, false, false, dryRun)
	var refundSkip *reviewSkipError
	if errors.As(err, &refundSkip) {
		return refundSkip.res, nil
	}
	var notMatched *refundNotMatchedError
	if errors.As(err, &notMatched) {
		expected := -math.Abs(notMatched.amount)
		result.Skipped = true
		result.SkipReason = SkipReasonRefundNotPosted
		result.ExpectedAmount = expected
		result.MatchDiagnosticsJSON = BuildMatchDiagnostics(order.GetID(), order.GetDate(), expected, monarchTxns, usedTxnIDs)
		h.logger.Info("No matching refund transaction found",
			"order_id", order.GetID(),
			"refund_amount", notMatched.amount)
		return result, nil
	}
	if err != nil {
		return nil, err
	}
	if len(refunds) == 0 && splitCredit != nil {
		// Every credit already has splits: nothing was written.
		return &ProcessResult{Transaction: splitCredit, Skipped: true, SkipReason: SkipReasonAlreadySplit}, nil
	}
	result.Processed = true
	result.Refunds = refunds
	if len(refunds) > 0 {
		copyPrimaryRefundToResult(result, refunds[0])
		result.RecordedItems = scaleRefundItems(refundItems, refunds[0].Amount)
	}
	return result, nil
}

// processRefundCharges matches and categorizes each refund credit. A credit
// that already has splits is left alone and stays reserved; the first one is
// returned as splitCredit.
func (h *WalmartHandler) processRefundCharges(ctx context.Context, order WalmartOrder, monarchTxns []*monarch.Transaction, usedTxnIDs map[string]bool, catCategories []categorizer.Category, monarchCategories []*monarch.TransactionCategory, refundCharges []float64, refundItems []providers.OrderItem, priorWritten bool, deferPending bool, dryRun bool) (refunds []RefundProcessResult, splitCredit *monarch.Transaction, err error) {
	refunds = make([]RefundProcessResult, 0, len(refundCharges))
	alreadyProcessed := processedRefundIDsFrom(ctx)
	wroteAny := priorWritten
	for _, amount := range refundCharges {
		refundOrder := newRefundOrderView(order, amount, refundItems)
		matchResult, err := h.matcher.FindMatch(refundOrder, monarchTxns, usedTxnIDs)
		if err != nil {
			return refunds, splitCredit, fmt.Errorf("refund match error: %w", err)
		}
		if matchResult == nil {
			return refunds, splitCredit, &refundNotMatchedError{amount: amount}
		}
		if deferPending && matchResult.Transaction.Pending {
			h.logger.Info("Deferring pending refund credit until it posts",
				"order_id", order.GetID(),
				"transaction_id", matchResult.Transaction.ID,
				"refund_amount", amount)
			continue
		}
		usedTxnIDs[matchResult.Transaction.ID] = true
		if alreadyProcessed[matchResult.Transaction.ID] {
			h.logger.Debug("Skipping already-written refund transaction for pending order",
				"order_id", order.GetID(),
				"transaction_id", matchResult.Transaction.ID,
				"refund_amount", amount)
			wroteAny = true
			refund, err := h.describeAlreadyProcessedRefund(ctx, amount, matchResult.Transaction)
			if err != nil {
				return refunds, splitCredit, err
			}
			refunds = append(refunds, refund)
			continue
		}
		h.logger.Info("Matched refund transaction", "order_id", order.GetID(), "transaction_id", matchResult.Transaction.ID, "refund_amount", amount, "date_diff_days", matchResult.DateDiff)
		if skip := skipIfAlreadySplit(h.logger, order.GetID(), usedTxnIDs, matchResult.Transaction); skip != nil {
			if splitCredit == nil {
				splitCredit = skip.Transaction
			}
			continue
		}
		refundResult, err := h.categorizeAndApplySplits(withRequireSnapshot(ctx, !wroteAny), ReviewKindRefund, refundOrder, matchResult.Transaction, catCategories, monarchCategories, dryRun)
		if err != nil {
			return refunds, splitCredit, fmt.Errorf("refund %w", err)
		}
		if IsUserSkip(refundResult) {
			releaseTransactions(usedTxnIDs, matchResult.Transaction)
			return refunds, splitCredit, &reviewSkipError{res: refundResult}
		}
		if !dryRun && refundResult.Processed {
			wroteAny = true
		}
		refunds = append(refunds, RefundProcessResult{
			Amount:           amount,
			Transaction:      matchResult.Transaction,
			Splits:           refundResult.Splits,
			CategoryID:       refundResult.CategoryID,
			CategoryName:     refundResult.CategoryName,
			MonarchNotes:     refundResult.MonarchNotes,
			CategorizedItems: refundResult.CategorizedItems,
			Categorizations:  refundResult.Categorizations,
			Review:           refundResult.Review,
		})
	}
	return refunds, splitCredit, nil
}

func (h *WalmartHandler) describeAlreadyProcessedRefund(ctx context.Context, amount float64, tx *monarch.Transaction) (RefundProcessResult, error) {
	res := RefundProcessResult{
		Amount:      amount,
		Transaction: tx,
	}
	if tx == nil {
		return res, nil
	}
	if tx.HasSplits && h.monarch != nil {
		splits, err := h.monarch.GetSplits(ctx, tx.ID)
		if err != nil {
			return RefundProcessResult{}, fmt.Errorf("load splits for already-processed refund %s: %w", tx.ID, err)
		}
		if len(splits) > 0 {
			res.Splits = splits
			return res, nil
		}
	}
	if tx.Category != nil {
		res.CategoryID = tx.Category.ID
		res.CategoryName = tx.Category.Name
	}
	res.MonarchNotes = tx.Notes
	if res.CategoryName == "" {
		res.CategoryName = splitter.ExtractSingleCategoryHeader(res.MonarchNotes)
	}
	return res, nil
}

type refundOrderView struct {
	WalmartOrder
	refundAmount float64
	items        []providers.OrderItem
}

func newRefundOrderView(order WalmartOrder, refundAmount float64, items []providers.OrderItem) *refundOrderView {
	return &refundOrderView{
		WalmartOrder: order,
		refundAmount: refundAmount,
		items:        scaleRefundItems(items, refundAmount),
	}
}

func (r *refundOrderView) GetID() string {
	return r.WalmartOrder.GetID() + "#refund"
}

func (r *refundOrderView) GetTotal() float64 {
	return -math.Abs(r.refundAmount)
}

func (r *refundOrderView) GetSubtotal() float64 {
	return math.Abs(r.refundAmount)
}

func (r *refundOrderView) GetTax() float64 {
	return 0
}

func (r *refundOrderView) GetTip() float64 {
	return 0
}

func (r *refundOrderView) GetFees() float64 {
	return 0
}

func (r *refundOrderView) GetItems() []providers.OrderItem {
	return r.items
}

func (r *refundOrderView) GetOrderReference() string {
	return providers.OrderReference(r.WalmartOrder)
}

func scaleRefundItems(items []providers.OrderItem, refundAmount float64) []providers.OrderItem {
	if len(items) == 0 {
		return []providers.OrderItem{refundOrderItem{name: "Walmart refund", price: math.Abs(refundAmount), quantity: 1}}
	}

	itemTotal := 0.0
	for _, item := range items {
		itemTotal += math.Abs(item.GetPrice())
	}
	if itemTotal == 0 {
		return []providers.OrderItem{refundOrderItem{name: "Walmart refund", price: math.Abs(refundAmount), quantity: 1}}
	}

	scaled := make([]providers.OrderItem, 0, len(items))
	for _, item := range items {
		scaledPrice := math.Abs(item.GetPrice()) / itemTotal * math.Abs(refundAmount)
		scaled = append(scaled, refundOrderItem{
			original: item,
			name:     item.GetName(),
			price:    scaledPrice,
			quantity: item.GetQuantity(),
		})
	}
	return scaled
}

type refundOrderItem struct {
	original providers.OrderItem
	name     string
	price    float64
	quantity float64
}

func (i refundOrderItem) GetName() string {
	return i.name
}

func (i refundOrderItem) GetPrice() float64 {
	return i.price
}

func (i refundOrderItem) GetQuantity() float64 {
	if i.quantity == 0 {
		return 1
	}
	return i.quantity
}

func (i refundOrderItem) GetUnitPrice() float64 {
	quantity := i.GetQuantity()
	if quantity == 0 {
		return i.price
	}
	return i.price / quantity
}

func (i refundOrderItem) GetSKU() string {
	if i.original == nil {
		return ""
	}
	return i.original.GetSKU()
}

func (i refundOrderItem) GetCategory() string {
	if i.original == nil {
		return ""
	}
	return i.original.GetCategory()
}
