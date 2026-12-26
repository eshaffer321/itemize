package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	walmartprovider "github.com/eshaffer321/itemize/internal/adapters/providers/walmart"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/matcher"
	"github.com/eshaffer321/itemize/internal/domain/splitter"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// =============================================================================
// Test Mocks (Walmart-specific, prefixed to avoid collision with amazon_test.go)
// =============================================================================

// walmartTestOrder implements WalmartOrder for testing
type walmartTestOrder struct {
	id            string
	date          time.Time
	total         float64
	subtotal      float64
	tax           float64
	items         []providers.OrderItem
	charges       []float64
	refundCharges []float64
	refundItems   []providers.OrderItem
	chargesErr    error
	refundsErr    error
}

func (m *walmartTestOrder) GetID() string                   { return m.id }
func (m *walmartTestOrder) GetDate() time.Time              { return m.date }
func (m *walmartTestOrder) GetTotal() float64               { return m.total }
func (m *walmartTestOrder) GetSubtotal() float64            { return m.subtotal }
func (m *walmartTestOrder) GetTax() float64                 { return m.tax }
func (m *walmartTestOrder) GetTip() float64                 { return 0 }
func (m *walmartTestOrder) GetFees() float64                { return 0 }
func (m *walmartTestOrder) GetItems() []providers.OrderItem { return m.items }
func (m *walmartTestOrder) GetProviderName() string         { return "walmart" }
func (m *walmartTestOrder) GetRawData() interface{}         { return nil }

func (m *walmartTestOrder) GetFinalCharges() ([]float64, error) {
	if m.chargesErr != nil {
		return nil, m.chargesErr
	}
	return m.charges, nil
}

func (m *walmartTestOrder) GetRefundCharges() ([]float64, error) {
	if m.refundsErr != nil {
		return nil, m.refundsErr
	}
	return m.refundCharges, nil
}

func (m *walmartTestOrder) GetRefundItems() ([]providers.OrderItem, error) {
	return m.refundItems, nil
}

// walmartTestItem implements providers.OrderItem
type walmartTestItem struct {
	name     string
	price    float64
	quantity float64
}

func (m *walmartTestItem) GetName() string       { return m.name }
func (m *walmartTestItem) GetPrice() float64     { return m.price }
func (m *walmartTestItem) GetQuantity() float64  { return m.quantity }
func (m *walmartTestItem) GetUnitPrice() float64 { return m.price / m.quantity }
func (m *walmartTestItem) GetSKU() string        { return "" }
func (m *walmartTestItem) GetCategory() string   { return "" }

// walmartTestSplitter implements CategorySplitter
type walmartTestSplitter struct {
	splitResultDefaults
	splits     []*monarch.TransactionSplit
	categoryID string
	notes      string
	err        error
	calls      []walmartSplitterCall
}

type walmartSplitterCall struct {
	orderTotal        float64
	transactionID     string
	transactionAmount float64
	itemTotal         float64
	itemNames         []string
}

func (m *walmartTestSplitter) SplitOrder(ctx context.Context, order providers.Order, transaction *monarch.Transaction, catCategories []categorizer.Category, monarchCategories []*monarch.TransactionCategory) (*splitter.SplitResult, error) {
	if m.err != nil {
		return nil, m.err
	}
	itemTotal := 0.0
	itemNames := make([]string, 0, len(order.GetItems()))
	for _, item := range order.GetItems() {
		itemTotal += item.GetPrice()
		itemNames = append(itemNames, item.GetName())
	}
	m.calls = append(m.calls, walmartSplitterCall{
		orderTotal:        order.GetTotal(),
		transactionID:     transaction.ID,
		transactionAmount: transaction.Amount,
		itemTotal:         itemTotal,
		itemNames:         itemNames,
	})
	if m.splits != nil {
		return &splitter.SplitResult{Splits: m.splits}, nil
	}
	return &splitter.SplitResult{CategoryID: m.categoryID, Notes: m.notes}, nil
}

// walmartTestMonarch implements MonarchClient
type walmartTestMonarch struct {
	updateCalled      bool
	updateSplitsCaled bool
	updateCount       int
	updateSplitsCount int
	lastUpdateParams  *monarch.UpdateTransactionParams
	updateCalls       []simpleUpdateCall
	splitsByTxnID     map[string][]*monarch.TransactionSplit
	tagsByTxnID       map[string][]string
	err               error
	errByTxnID        map[string]error
	splitErrByTxnID   map[string]error
}

func (m *walmartTestMonarch) UpdateTransaction(ctx context.Context, id string, params *monarch.UpdateTransactionParams) error {
	m.updateCalled = true
	m.updateCount++
	m.lastUpdateParams = params
	m.updateCalls = append(m.updateCalls, simpleUpdateCall{id: id, params: params})
	if err := m.errByTxnID[id]; err != nil {
		return err
	}
	return m.err
}

func (m *walmartTestMonarch) UpdateSplits(ctx context.Context, id string, splits []*monarch.TransactionSplit) error {
	m.updateSplitsCaled = true
	m.updateSplitsCount++
	if err := m.splitErrByTxnID[id]; err != nil {
		return err
	}
	if err := m.errByTxnID[id]; err != nil {
		return err
	}
	return m.err
}

func (m *walmartTestMonarch) GetSplits(ctx context.Context, id string) ([]*monarch.TransactionSplit, error) {
	return m.splitsByTxnID[id], nil
}

func (m *walmartTestMonarch) SetTransactionTags(ctx context.Context, id string, tagIDs ...string) error {
	if m.tagsByTxnID == nil {
		m.tagsByTxnID = make(map[string][]string)
	}
	m.tagsByTxnID[id] = append([]string(nil), tagIDs...)
	return nil
}

// walmartTestConsolidator implements TransactionConsolidator
type walmartTestConsolidator struct {
	result               *ConsolidationResult
	err                  error
	receivedTransactions []*monarch.Transaction
	receivedOrderTotal   float64
}

func (m *walmartTestConsolidator) ConsolidateTransactions(ctx context.Context, transactions []*monarch.Transaction, order providers.Order, dryRun bool) (*ConsolidationResult, error) {
	m.receivedTransactions = transactions
	m.receivedOrderTotal = order.GetTotal()
	if m.err != nil {
		return nil, m.err
	}
	return m.result, nil
}

// =============================================================================
// Test Helpers
// =============================================================================

func walmartToMonarchDate(t time.Time) monarch.Date {
	return monarch.Date{Time: t}
}

func createTestWalmartHandler(t *testing.T, splitter *walmartTestSplitter, consolidator *walmartTestConsolidator, monarch *walmartTestMonarch) *WalmartHandler {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	matcherCfg := matcher.Config{
		AmountTolerance: 0.01,
		DateTolerance:   5,
	}
	return NewWalmartHandler(
		matcher.NewMatcher(matcherCfg),
		consolidator,
		splitter,
		monarch,
		logger,
	)
}

// =============================================================================
// Tests: Regular Order Processing
// =============================================================================

func TestWalmartHandler_ProcessOrder_SingleCharge_Success(t *testing.T) {
	splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries: Milk, Bread"}
	monarchClient := &walmartTestMonarch{}
	handler := createTestWalmartHandler(t, splitter, nil, monarchClient)

	orderDate := time.Now()
	order := &walmartTestOrder{
		id:       "ORDER-001",
		date:     orderDate,
		total:    50.00,
		subtotal: 45.00,
		tax:      5.00,
		items:    []providers.OrderItem{&walmartTestItem{name: "Milk", price: 5.00, quantity: 1}},
		charges:  []float64{50.00}, // Single charge = order total
	}

	txns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -50.00, Date: walmartToMonarchDate(orderDate)},
	}

	usedTxnIDs := make(map[string]bool)

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		txns,
		usedTxnIDs,
		nil, nil,
		true, // dry run
	)

	require.NoError(t, err)
	assert.True(t, result.Processed)
	assert.False(t, result.Skipped)
	assert.True(t, usedTxnIDs["txn-1"])
}

func TestWalmartHandler_ProcessOrder_PendingOrder_Skipped(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{
			name: "unwrapped sentinel",
			err:  walmartprovider.ErrPaymentPending,
		},
		{
			name: "wrapped sentinel",
			err:  fmt.Errorf("order not yet charged (%w)", walmartprovider.ErrPaymentPending),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := createTestWalmartHandler(t, nil, nil, nil)

			order := &walmartTestOrder{
				id:         "ORDER-PENDING",
				date:       time.Now(),
				total:      50.00,
				chargesErr: tt.err,
			}

			result, err := handler.ProcessOrder(
				context.Background(),
				order,
				nil,
				make(map[string]bool),
				nil, nil,
				true,
			)

			require.NoError(t, err)
			assert.False(t, result.Processed)
			assert.True(t, result.Skipped)
			assert.Equal(t, SkipReasonNotCharged, result.SkipReason)
		})
	}

	t.Run("plain string error without sentinel falls back to order total", func(t *testing.T) {
		splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries"}
		monarchClient := &walmartTestMonarch{}
		handler := createTestWalmartHandler(t, splitter, nil, monarchClient)

		orderDate := time.Now()
		order := &walmartTestOrder{
			id:         "ORDER-PENDING-TEXT-ONLY",
			date:       orderDate,
			total:      50.00,
			subtotal:   45.00,
			tax:        5.00,
			items:      []providers.OrderItem{&walmartTestItem{name: "Item", price: 45.00, quantity: 1}},
			chargesErr: errors.New("order not yet charged (payment pending)"),
		}
		txns := []*monarch.Transaction{
			{ID: "txn-fallback", Amount: -50.00, Date: walmartToMonarchDate(orderDate)},
		}

		result, err := handler.ProcessOrder(context.Background(), order, txns, make(map[string]bool), nil, nil, true)
		require.NoError(t, err)
		assert.True(t, result.Processed)
		assert.False(t, result.Skipped)
	})
}

func TestWalmartHandler_ProcessOrder_LedgerError_FallbackToOrderTotal(t *testing.T) {
	splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries"}
	monarchClient := &walmartTestMonarch{}
	handler := createTestWalmartHandler(t, splitter, nil, monarchClient)

	orderDate := time.Now()
	order := &walmartTestOrder{
		id:         "ORDER-ERR",
		date:       orderDate,
		total:      50.00,
		subtotal:   45.00,
		tax:        5.00,
		items:      []providers.OrderItem{&walmartTestItem{name: "Item", price: 45.00, quantity: 1}},
		chargesErr: errors.New("network error"), // Non-pending error
	}

	txns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -50.00, Date: walmartToMonarchDate(orderDate)},
	}

	usedTxnIDs := make(map[string]bool)

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		txns,
		usedTxnIDs,
		nil, nil,
		true,
	)

	require.NoError(t, err)
	assert.True(t, result.Processed)
	assert.True(t, usedTxnIDs["txn-1"])
}

// =============================================================================
// Tests: Gift Card / Ledger Amount Matching
// =============================================================================

func TestWalmartHandler_ProcessOrder_GiftCard_UsesLedgerAmount(t *testing.T) {
	splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries"}
	monarchClient := &walmartTestMonarch{}
	handler := createTestWalmartHandler(t, splitter, nil, monarchClient)

	orderDate := time.Now()
	// Order total is $100, but only $70 charged to bank (rest was gift card)
	order := &walmartTestOrder{
		id:       "ORDER-GC",
		date:     orderDate,
		total:    100.00,
		subtotal: 90.00,
		tax:      10.00,
		items:    []providers.OrderItem{&walmartTestItem{name: "Item", price: 90.00, quantity: 1}},
		charges:  []float64{70.00}, // Only $70 charged
	}

	txns := []*monarch.Transaction{
		{ID: "txn-gc", Amount: -70.00, Date: walmartToMonarchDate(orderDate)},     // Matches ledger amount
		{ID: "txn-other", Amount: -100.00, Date: walmartToMonarchDate(orderDate)}, // Would match order total
	}

	usedTxnIDs := make(map[string]bool)

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		txns,
		usedTxnIDs,
		nil, nil,
		true,
	)

	require.NoError(t, err)
	assert.True(t, result.Processed)
	// Should match the $70 transaction, not the $100 one
	assert.True(t, usedTxnIDs["txn-gc"], "Should match using ledger amount")
	assert.False(t, usedTxnIDs["txn-other"], "Should not match order total amount")
}

func TestWalmartHandler_ProcessOrder_ProcessesRefundCharge(t *testing.T) {
	splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries"}
	monarchClient := &walmartTestMonarch{}
	handler := createTestWalmartHandler(t, splitter, nil, monarchClient)

	orderDate := time.Now()
	order := &walmartTestOrder{
		id:            "ORDER-REFUND",
		date:          orderDate,
		total:         86.06,
		subtotal:      80.00,
		tax:           6.06,
		items:         []providers.OrderItem{&walmartTestItem{name: "Milk", price: 50.00, quantity: 1}, &walmartTestItem{name: "Bread", price: 30.00, quantity: 1}},
		charges:       []float64{86.06},
		refundCharges: []float64{5.58},
		refundItems:   []providers.OrderItem{&walmartTestItem{name: "Milk", price: 5.00, quantity: 1}},
	}

	txns := []*monarch.Transaction{
		{ID: "purchase-txn", Amount: -86.06, Date: walmartToMonarchDate(orderDate)},
		{ID: "refund-txn", Amount: 5.58, Date: walmartToMonarchDate(orderDate.AddDate(0, 0, 1))},
	}

	usedTxnIDs := make(map[string]bool)

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		txns,
		usedTxnIDs,
		nil, nil,
		false,
	)

	require.NoError(t, err)
	assert.True(t, result.Processed)
	assert.True(t, usedTxnIDs["purchase-txn"], "purchase transaction should be matched")
	assert.True(t, usedTxnIDs["refund-txn"], "refund credit transaction should be matched")
	require.Len(t, result.Refunds, 1)
	assert.Equal(t, "refund-txn", result.Refunds[0].Transaction.ID)
	assert.Equal(t, 2, monarchClient.updateCount, "purchase and refund should both be categorized")
	require.Len(t, splitter.calls, 2)
	assert.Equal(t, -5.58, splitter.calls[1].orderTotal, "refund order view should match positive Monarch credits")
	assert.InDelta(t, 5.58, splitter.calls[1].itemTotal, 0.01, "refund item prices should be scaled to the refund amount")
}

func TestWalmartHandler_ProcessOrder_CategorizesIdentifiedRefundItemOnly(t *testing.T) {
	splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries: Chobani creamer"}
	monarchClient := &walmartTestMonarch{}
	handler := createTestWalmartHandler(t, splitter, nil, monarchClient)

	orderDate := time.Now()
	order := &walmartTestOrder{
		id:            "ORDER-REFUND-ITEM",
		date:          orderDate,
		total:         20,
		items:         []providers.OrderItem{&walmartTestItem{name: "Unrelated item", price: 14.74, quantity: 1}, &walmartTestItem{name: "Chobani Coffee Creamer", price: 5.26, quantity: 1}},
		charges:       []float64{20},
		refundCharges: []float64{5.58},
		refundItems:   []providers.OrderItem{&walmartTestItem{name: "Chobani Coffee Creamer", price: 5.26, quantity: 1}},
	}
	txns := []*monarch.Transaction{
		{ID: "purchase", Amount: -20, Date: walmartToMonarchDate(orderDate)},
		{ID: "refund", Amount: 5.58, Date: walmartToMonarchDate(orderDate)},
	}

	_, err := handler.ProcessOrder(context.Background(), order, txns, map[string]bool{}, nil, nil, true)
	require.NoError(t, err)
	require.Len(t, splitter.calls, 2)
	assert.Equal(t, []string{"Chobani Coffee Creamer"}, splitter.calls[1].itemNames)
	assert.InDelta(t, 5.58, splitter.calls[1].itemTotal, 0.01, "refund amount should include the refunded item's tax")
}

func TestWalmartHandler_ProcessOrder_ProcessesRefundOnlyLedger(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{
			name: "unwrapped sentinel",
			err:  walmartprovider.ErrNoPositiveCharges,
		},
		{
			name: "wrapped sentinel",
			err:  fmt.Errorf("%w (order may be fully refunded or paid entirely with gift card)", walmartprovider.ErrNoPositiveCharges),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries"}
			monarchClient := &walmartTestMonarch{}
			handler := createTestWalmartHandler(t, splitter, nil, monarchClient)

			orderDate := time.Now()
			order := &walmartTestOrder{
				id:            "ORDER-FULL-REFUND",
				date:          orderDate,
				total:         15.00,
				subtotal:      15.00,
				items:         []providers.OrderItem{&walmartTestItem{name: "Returned item", price: 15.00, quantity: 1}},
				chargesErr:    tt.err,
				refundCharges: []float64{15.00},
				refundItems:   []providers.OrderItem{&walmartTestItem{name: "Returned item", price: 15.00, quantity: 1}},
			}

			txns := []*monarch.Transaction{
				{ID: "refund-only-txn", Amount: 15.00, Date: walmartToMonarchDate(orderDate)},
			}

			usedTxnIDs := make(map[string]bool)

			result, err := handler.ProcessOrder(
				context.Background(),
				order,
				txns,
				usedTxnIDs,
				nil, nil,
				false,
			)

			require.NoError(t, err)
			assert.True(t, result.Processed)
			assert.False(t, result.Skipped)
			assert.True(t, usedTxnIDs["refund-only-txn"])
			require.Len(t, result.Refunds, 1)
			assert.Equal(t, "refund-only-txn", result.Transaction.ID)
			assert.Equal(t, 1, monarchClient.updateCount)
		})
	}

	t.Run("plain string error without sentinel falls back to order total", func(t *testing.T) {
		splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries"}
		monarchClient := &walmartTestMonarch{}
		handler := createTestWalmartHandler(t, splitter, nil, monarchClient)

		orderDate := time.Now()
		order := &walmartTestOrder{
			id:            "ORDER-REFUND-TEXT-ONLY",
			date:          orderDate,
			total:         15.00,
			subtotal:      15.00,
			items:         []providers.OrderItem{&walmartTestItem{name: "Returned item", price: 15.00, quantity: 1}},
			chargesErr:    errors.New("no positive charges found"),
			refundCharges: []float64{15.00},
			refundItems:   []providers.OrderItem{&walmartTestItem{name: "Returned item", price: 15.00, quantity: 1}},
		}
		txns := []*monarch.Transaction{
			{ID: "refund-only-txn", Amount: 15.00, Date: walmartToMonarchDate(orderDate)},
			{ID: "purchase-txn", Amount: -15.00, Date: walmartToMonarchDate(orderDate)},
		}

		usedTxnIDs := make(map[string]bool)
		result, err := handler.ProcessOrder(context.Background(), order, txns, usedTxnIDs, nil, nil, false)
		require.NoError(t, err)
		assert.True(t, result.Processed)
		assert.Equal(t, "purchase-txn", result.Transaction.ID)
		assert.Empty(t, result.Refunds)
	})
}

func TestWalmartHandler_ProcessOrder_ProcessesRefundWhenPurchaseAlreadyConsolidated(t *testing.T) {
	splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries"}
	monarchClient := &walmartTestMonarch{}
	handler := createTestWalmartHandler(t, splitter, nil, monarchClient)

	orderDate := time.Now()
	order := &walmartTestOrder{
		id:            "ORDER-REFUND-AFTER-CONSOLIDATION",
		date:          orderDate,
		total:         86.06,
		subtotal:      80.00,
		tax:           6.06,
		items:         []providers.OrderItem{&walmartTestItem{name: "Milk", price: 50.00, quantity: 1}, &walmartTestItem{name: "Bread", price: 30.00, quantity: 1}},
		charges:       []float64{4.63, 3.48, 16.90, 5.80, 47.73, 5.27, 2.25},
		refundCharges: []float64{5.58},
		refundItems:   []providers.OrderItem{&walmartTestItem{name: "Milk", price: 5.00, quantity: 1}},
	}

	txns := []*monarch.Transaction{
		// This is the already-consolidated purchase. Aggregate matching recognizes
		// it when the individual ledger charge rows no longer exist in Monarch.
		{ID: "consolidated-purchase", Amount: -86.06, Date: walmartToMonarchDate(orderDate)},
		{ID: "refund-txn", Amount: 5.58, Date: walmartToMonarchDate(orderDate.AddDate(0, 0, 1))},
	}

	usedTxnIDs := make(map[string]bool)

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		txns,
		usedTxnIDs,
		nil, nil,
		false,
	)

	require.NoError(t, err)
	assert.True(t, result.Processed)
	assert.False(t, result.Skipped)
	assert.True(t, usedTxnIDs["consolidated-purchase"], "aggregate fallback should match the consolidated purchase")
	assert.True(t, usedTxnIDs["refund-txn"], "refund should still be processed")
	require.Len(t, result.Refunds, 1)
	assert.Equal(t, "consolidated-purchase", result.Transaction.ID)
	assert.Equal(t, 2, monarchClient.updateCount)
}

func TestWalmartHandler_ProcessOrder_NoMatch_ReturnsSkipped(t *testing.T) {
	handler := createTestWalmartHandler(t, nil, nil, nil)

	order := &walmartTestOrder{
		id:      "ORDER-NOMATCH",
		date:    time.Now(),
		total:   50.00,
		charges: []float64{50.00},
	}

	// No matching transactions
	txns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -100.00, Date: walmartToMonarchDate(time.Now())},
	}

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		txns,
		make(map[string]bool),
		nil, nil,
		true,
	)

	require.NoError(t, err)
	assert.False(t, result.Processed)
	assert.True(t, result.Skipped)
	assert.Contains(t, result.SkipReason, "no matching transaction")
}

// =============================================================================
// Tests: Multi-Delivery Orders
// =============================================================================

func TestWalmartHandler_ProcessOrder_MultiDelivery_Success(t *testing.T) {
	splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries"}
	monarchClient := &walmartTestMonarch{}
	consolidator := &walmartTestConsolidator{
		result: &ConsolidationResult{
			ConsolidatedTransaction: &monarch.Transaction{ID: "consolidated-txn", Amount: -150.00},
		},
	}
	handler := createTestWalmartHandler(t, splitter, consolidator, monarchClient)

	orderDate := time.Now()
	order := &walmartTestOrder{
		id:       "ORDER-MD",
		date:     orderDate,
		total:    150.00,
		subtotal: 140.00,
		tax:      10.00,
		items:    []providers.OrderItem{&walmartTestItem{name: "Item", price: 140.00, quantity: 1}},
		charges:  []float64{80.00, 70.00}, // Two charges
	}

	txns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -80.00, Date: walmartToMonarchDate(orderDate)},
		{ID: "txn-2", Amount: -70.00, Date: walmartToMonarchDate(orderDate.AddDate(0, 0, 1))},
	}

	usedTxnIDs := make(map[string]bool)

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		txns,
		usedTxnIDs,
		nil, nil,
		true,
	)

	require.NoError(t, err)
	assert.True(t, result.Processed)
	assert.True(t, usedTxnIDs["txn-1"])
	assert.True(t, usedTxnIDs["txn-2"])
}

func TestWalmartHandler_ProcessOrder_MultiDelivery_DoesNotConsolidatePendingTransactions(t *testing.T) {
	orderDate := time.Now()
	order := &walmartTestOrder{
		id:       "ORDER-MULTI-PENDING",
		date:     orderDate,
		total:    100.00,
		subtotal: 95.00,
		tax:      5.00,
		items:    []providers.OrderItem{&walmartTestItem{name: "Item", price: 95.00, quantity: 1}},
		charges:  []float64{60.00, 40.00},
	}
	txns := []*monarch.Transaction{
		{ID: "pending-1", Amount: -60.00, Date: walmartToMonarchDate(orderDate), Pending: true},
		{ID: "pending-2", Amount: -40.00, Date: walmartToMonarchDate(orderDate), Pending: true},
	}
	splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries:\n- Item $100.00"}
	consolidator := &walmartTestConsolidator{
		result: &ConsolidationResult{
			ConsolidatedTransaction: &monarch.Transaction{ID: "consolidated", Amount: -100},
		},
	}
	monarchClient := &walmartTestMonarch{}
	handler := createTestWalmartHandler(t, splitter, consolidator, monarchClient)

	usedTxnIDs := make(map[string]bool)
	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		txns,
		usedTxnIDs,
		nil,
		nil,
		false,
	)

	require.NoError(t, err)
	assert.True(t, result.Skipped)
	assert.Equal(t, SkipReasonAwaitingPosting, result.SkipReason)
	assert.Empty(t, usedTxnIDs, "pending multi-delivery order must not claim transactions")
	assert.Empty(t, consolidator.receivedTransactions)
	assert.Empty(t, splitter.calls)
	assert.False(t, monarchClient.updateCalled)
	assert.False(t, monarchClient.updateSplitsCaled)
}

func TestWalmartHandler_ProcessOrder_MultiDelivery_AggregateFallbackPendingDoesNotLeakUsedTxnIDs(t *testing.T) {
	orderDate := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	order := &walmartTestOrder{
		id:       "ORDER-AGG-PENDING",
		date:     orderDate,
		total:    100.00,
		subtotal: 95.00,
		tax:      5.00,
		items:    []providers.OrderItem{&walmartTestItem{name: "Item", price: 95.00, quantity: 1}},
		charges:  []float64{60.00, 40.00},
	}
	// Bank re-split the $100 order into $70 + $30 (one pending), triggering subset fallback.
	txns := []*monarch.Transaction{
		{ID: "agg-1", Amount: -70.00, Date: walmartToMonarchDate(orderDate), Pending: false},
		{ID: "agg-2", Amount: -30.00, Date: walmartToMonarchDate(orderDate.AddDate(0, 0, 1)), Pending: true},
	}
	consolidator := &walmartTestConsolidator{}
	handler := createTestWalmartHandler(t, &walmartTestSplitter{}, consolidator, &walmartTestMonarch{})
	usedTxnIDs := make(map[string]bool)

	result, err := handler.ProcessOrder(context.Background(), order, txns, usedTxnIDs, nil, nil, false)

	require.NoError(t, err)
	assert.True(t, result.Skipped)
	assert.Equal(t, SkipReasonAwaitingPosting, result.SkipReason)
	assert.Empty(t, usedTxnIDs, "pending aggregate fallback must not claim transactions")
	assert.Empty(t, consolidator.receivedTransactions)
}

func TestWalmartHandler_ProcessOrder_MultiDelivery_FallsBackToAggregateTransaction(t *testing.T) {
	splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries"}
	monarchClient := &walmartTestMonarch{}
	handler := createTestWalmartHandler(t, splitter, nil, monarchClient)

	orderDate := time.Date(2026, 7, 6, 6, 25, 25, 0, time.FixedZone("MDT", -6*60*60))
	order := &walmartTestOrder{
		id:       "200015335172701",
		date:     orderDate,
		total:    51.15,
		subtotal: 47.00,
		tax:      4.15,
		items:    []providers.OrderItem{&walmartTestItem{name: "Item", price: 47.00, quantity: 1}},
		charges:  []float64{42.16, 8.99},
	}

	txns := []*monarch.Transaction{
		{ID: "txn-aggregate", Amount: -51.15, Date: walmartToMonarchDate(orderDate)},
	}
	usedTxnIDs := make(map[string]bool)

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		txns,
		usedTxnIDs,
		nil, nil,
		true,
	)

	require.NoError(t, err)
	assert.True(t, result.Processed)
	assert.False(t, result.Skipped)
	assert.Equal(t, "txn-aggregate", result.Transaction.ID)
	assert.True(t, usedTxnIDs["txn-aggregate"])
}

func TestWalmartHandler_ProcessOrder_MultiDelivery_ResumesInterruptedConsolidation(t *testing.T) {
	splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries"}
	monarchClient := &walmartTestMonarch{}
	orderDate := time.Now()
	consolidated := &monarch.Transaction{
		ID:     "partially-consolidated",
		Amount: -70.28,
		Notes:  "Multi-delivery order (2 charges: $6.06, $64.22)",
		Date:   walmartToMonarchDate(orderDate),
	}
	consolidator := &walmartTestConsolidator{
		result: &ConsolidationResult{ConsolidatedTransaction: consolidated},
	}
	handler := createTestWalmartHandler(t, splitter, consolidator, monarchClient)

	order := &walmartTestOrder{
		id:       "INTERRUPTED-CONSOLIDATION",
		date:     orderDate,
		total:    70.28,
		subtotal: 65.00,
		tax:      5.28,
		items:    []providers.OrderItem{&walmartTestItem{name: "Item", price: 65.00, quantity: 1}},
		charges:  []float64{6.06, 64.22},
	}
	txns := []*monarch.Transaction{
		consolidated,
		{ID: "undeleted-extra", Amount: -64.22, Date: walmartToMonarchDate(orderDate)},
	}
	usedTxnIDs := make(map[string]bool)
	// The interrupted sync recorded which charge its merge left undeleted.
	ctx := WithUnfinishedMerge(context.Background(), UnfinishedMerge{Merged: "partially-consolidated", Undeleted: []string{"undeleted-extra"}, Total: 70.28}, byID(txns...))

	result, err := handler.ProcessOrder(ctx, order, txns, usedTxnIDs, nil, nil, true)

	require.NoError(t, err)
	assert.True(t, result.Processed)
	require.Len(t, consolidator.receivedTransactions, 2)
	assert.Equal(t, "partially-consolidated", consolidator.receivedTransactions[0].ID)
	assert.Equal(t, "undeleted-extra", consolidator.receivedTransactions[1].ID)
	assert.True(t, usedTxnIDs["partially-consolidated"])
	assert.True(t, usedTxnIDs["undeleted-extra"])
}

func TestWalmartHandler_ProcessOrder_MultiDelivery_FallsBackToAggregateSubset(t *testing.T) {
	splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries"}
	monarchClient := &walmartTestMonarch{}
	consolidator := &walmartTestConsolidator{
		result: &ConsolidationResult{
			ConsolidatedTransaction: &monarch.Transaction{ID: "txn-75-60", Amount: -75.61},
		},
	}
	handler := createTestWalmartHandler(t, splitter, consolidator, monarchClient)

	orderDate := time.Date(2026, 7, 1, 8, 37, 37, 0, time.FixedZone("MDT", -6*60*60))
	order := &walmartTestOrder{
		id:       "200015072601480",
		date:     orderDate,
		total:    75.61,
		subtotal: 70.00,
		tax:      5.61,
		items:    []providers.OrderItem{&walmartTestItem{name: "Item", price: 70.00, quantity: 1}},
		charges:  []float64{0.01, 4.08, 71.52},
	}

	txns := []*monarch.Transaction{
		{ID: "txn-75-60", Amount: -75.60, Date: walmartToMonarchDate(orderDate)},
		{ID: "txn-0-01", Amount: -0.01, Date: walmartToMonarchDate(orderDate)},
	}
	usedTxnIDs := make(map[string]bool)

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		txns,
		usedTxnIDs,
		nil, nil,
		true,
	)

	require.NoError(t, err)
	assert.True(t, result.Processed)
	assert.False(t, result.Skipped)
	assert.Equal(t, "txn-75-60", result.Transaction.ID)
	assert.True(t, usedTxnIDs["txn-75-60"])
	assert.True(t, usedTxnIDs["txn-0-01"])
	require.Len(t, consolidator.receivedTransactions, 2)
	assert.Equal(t, 75.61, consolidator.receivedOrderTotal)
}

func TestWalmartHandler_ProcessOrder_MultiDelivery_MissingTransaction(t *testing.T) {
	handler := createTestWalmartHandler(t, nil, nil, nil)

	orderDate := time.Now()
	order := &walmartTestOrder{
		id:      "ORDER-MD-MISSING",
		date:    orderDate,
		total:   150.00,
		charges: []float64{80.00, 70.00}, // Two charges expected
	}

	// Only one matching transaction
	txns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -80.00, Date: walmartToMonarchDate(orderDate)},
	}

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		txns,
		make(map[string]bool),
		nil, nil,
		true,
	)

	require.NoError(t, err)
	assert.False(t, result.Processed)
	assert.True(t, result.Skipped)
	assert.Equal(t, FormatPartialChargesSkipReason(1, 2), result.SkipReason)
}

func TestWalmartHandler_ProcessOrder_MultiDelivery_ErrorMessageReportsActualFoundCount(t *testing.T) {
	// This test verifies the bug fix: when some charges have no matching transactions,
	// the error message should report the actual number found, not len(Matches) which
	// includes nil entries for maintaining index alignment.
	handler := createTestWalmartHandler(t, nil, nil, nil)

	orderDate := time.Now()
	order := &walmartTestOrder{
		id:      "ORDER-MD-PARTIAL",
		date:    orderDate,
		total:   150.00,
		charges: []float64{80.00, 70.00}, // Two charges expected
	}

	// Only one matching transaction - should find 1 of 2
	txns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -80.00, Date: walmartToMonarchDate(orderDate)},
	}

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		txns,
		make(map[string]bool),
		nil, nil,
		true,
	)

	require.NoError(t, err)
	assert.True(t, result.Skipped)
	// The bug was reporting "expected 2, found 2" because len(Matches) includes nil entries.
	// The fix reports the actual count of non-nil matches.
	assert.Equal(t, FormatPartialChargesSkipReason(1, 2), result.SkipReason,
		"Skip reason should report actual found count (1 of 2), not slice length (2). Got: %s", result.SkipReason)

	// Zero matches retains the explicit expected/found count.
	zeroRes, err := handler.ProcessOrder(context.Background(), order, nil, make(map[string]bool), nil, nil, true)
	require.NoError(t, err)
	assert.True(t, zeroRes.Skipped)
	assert.Equal(t, "could not find all transactions: expected 2, found 0", zeroRes.SkipReason)
}

// =============================================================================
// Tests: Split Application
// =============================================================================

func TestWalmartHandler_ProcessOrder_AppliesSplits(t *testing.T) {
	splits := []*monarch.TransactionSplit{
		{CategoryID: "cat-1", Amount: 30.00, Notes: "Groceries"},
		{CategoryID: "cat-2", Amount: 20.00, Notes: "Household"},
	}
	splitter := &walmartTestSplitter{splits: splits}
	monarchClient := &walmartTestMonarch{}
	handler := createTestWalmartHandler(t, splitter, nil, monarchClient)

	orderDate := time.Now()
	order := &walmartTestOrder{
		id:      "ORDER-SPLITS",
		date:    orderDate,
		total:   50.00,
		charges: []float64{50.00},
		items:   []providers.OrderItem{&walmartTestItem{name: "Item", price: 45.00, quantity: 1}},
	}

	txns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -50.00, Date: walmartToMonarchDate(orderDate)},
	}

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		txns,
		make(map[string]bool),
		nil, nil,
		false, // Not dry run - should call monarch
	)

	require.NoError(t, err)
	assert.True(t, result.Processed)
	assert.Equal(t, splits, result.Splits)
	assert.True(t, monarchClient.updateSplitsCaled, "Should have called UpdateSplits")
}

func TestWalmartHandler_ProcessOrder_DryRun_DoesNotApply(t *testing.T) {
	splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries"}
	monarchClient := &walmartTestMonarch{}
	handler := createTestWalmartHandler(t, splitter, nil, monarchClient)

	orderDate := time.Now()
	order := &walmartTestOrder{
		id:      "ORDER-DRYRUN",
		date:    orderDate,
		total:   50.00,
		charges: []float64{50.00},
		items:   []providers.OrderItem{&walmartTestItem{name: "Item", price: 45.00, quantity: 1}},
	}

	txns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -50.00, Date: walmartToMonarchDate(orderDate)},
	}

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		txns,
		make(map[string]bool),
		nil, nil,
		true, // Dry run
	)

	require.NoError(t, err)
	assert.True(t, result.Processed)
	assert.False(t, monarchClient.updateCalled, "Should not have called UpdateTransaction in dry run")
	assert.False(t, monarchClient.updateSplitsCaled, "Should not have called UpdateSplits in dry run")
}

// =============================================================================
// Tests: Transaction Tracking in ProcessResult
// =============================================================================

func TestWalmartHandler_ProcessOrder_ReturnsMatchedTransaction(t *testing.T) {
	// This test verifies that ProcessResult includes the matched transaction
	// so the orchestrator can record transaction_id in the processing_records table.
	// Bug: Previously transaction_id was not being recorded because ProcessResult
	// didn't include the matched transaction.
	splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries"}
	monarchClient := &walmartTestMonarch{}
	handler := createTestWalmartHandler(t, splitter, nil, monarchClient)

	orderDate := time.Now()
	order := &walmartTestOrder{
		id:       "ORDER-TXN-TRACKING",
		date:     orderDate,
		total:    50.00,
		subtotal: 45.00,
		tax:      5.00,
		items:    []providers.OrderItem{&walmartTestItem{name: "Milk", price: 45.00, quantity: 1}},
		charges:  []float64{50.00},
	}

	expectedTxn := &monarch.Transaction{
		ID:     "txn-matched",
		Amount: -50.00,
		Date:   walmartToMonarchDate(orderDate),
	}

	txns := []*monarch.Transaction{expectedTxn}

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		txns,
		make(map[string]bool),
		nil, nil,
		true, // dry run
	)

	require.NoError(t, err)
	assert.True(t, result.Processed)
	require.NotNil(t, result.Transaction, "ProcessResult should include the matched transaction")
	assert.Equal(t, "txn-matched", result.Transaction.ID, "Transaction ID should match")
	assert.Equal(t, -50.00, result.Transaction.Amount, "Transaction amount should match")
}

type walmartStubCategorizer struct {
	calls int
}

func (c *walmartStubCategorizer) CategorizeItems(
	_ context.Context,
	items []categorizer.Item,
	_ []categorizer.Category,
) (*categorizer.CategorizationResult, error) {
	c.calls++
	res := &categorizer.CategorizationResult{
		Categorizations: make([]categorizer.ItemCategorization, len(items)),
	}
	for i, item := range items {
		if item.Name == "LEGO Set" {
			res.Categorizations[i] = categorizer.ItemCategorization{
				ItemName:     item.Name,
				CategoryID:   "cat_toys",
				CategoryName: "Toys",
				Confidence:   0.95,
			}
		} else {
			res.Categorizations[i] = categorizer.ItemCategorization{
				ItemName:     item.Name,
				CategoryID:   "cat_groc",
				CategoryName: "Groceries",
				Confidence:   0.95,
			}
		}
	}
	return res, nil
}

func TestWalmartHandler_RefundOrderView_DoesNotCollideWithParentSplitterCache(t *testing.T) {
	stubCat := &walmartStubCategorizer{}
	realSplitter := splitter.NewSplitter(stubCat)
	monarchClient := &walmartTestMonarch{}
	handler := NewWalmartHandler(
		matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}),
		nil,
		realSplitter,
		monarchClient,
		slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError})),
	)

	orderDate := time.Now()
	order := &walmartTestOrder{
		id:            "ORDER-WITH-INLINE-REFUND",
		date:          orderDate,
		total:         30.00,
		subtotal:      30.00,
		tax:           0,
		items:         []providers.OrderItem{&walmartTestItem{name: "Milk", price: 10.00, quantity: 1}, &walmartTestItem{name: "LEGO Set", price: 20.00, quantity: 1}},
		charges:       []float64{30.00},
		refundCharges: []float64{-20.00},
		refundItems:   []providers.OrderItem{&walmartTestItem{name: "LEGO Set", price: 20.00, quantity: 1}},
	}

	txns := []*monarch.Transaction{
		{ID: "txn-purchase", Amount: -30.00, Date: walmartToMonarchDate(orderDate)},
		{ID: "txn-refund", Amount: 20.00, Date: walmartToMonarchDate(orderDate)},
	}
	cats := []categorizer.Category{
		{ID: "cat_groc", Name: "Groceries"},
		{ID: "cat_toys", Name: "Toys"},
	}

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		txns,
		make(map[string]bool),
		cats,
		nil,
		false,
	)
	require.NoError(t, err)
	assert.True(t, result.Processed)
	// Purchase has 2 categories -> splits; inline refund has only LEGO Set -> single category update!
	assert.Len(t, result.Splits, 2)
	require.Len(t, result.Refunds, 1)
	assert.Nil(t, result.Refunds[0].Splits, "single-item LEGO refund must not reuse parent's 2-category split cache")
	assert.Equal(t, 2, stubCat.calls, "refund must be categorized independently from parent purchase")
	assert.True(t, monarchClient.updateCalled, "single-category refund should update transaction category")
	assert.Equal(t, "cat_toys", *monarchClient.lastUpdateParams.CategoryID)
}

func TestWalmartHandler_SingleCategoryPopulatesAuditFields(t *testing.T) {
	testSplitter := &walmartTestSplitter{categoryID: "cat_groc", notes: "Groceries:\n- Milk $10.00"}
	monarchClient := &walmartTestMonarch{}
	handler := createTestWalmartHandler(t, testSplitter, nil, monarchClient)

	orderDate := time.Now()
	order := &walmartTestOrder{
		id:       "ORDER-SINGLE-AUDIT",
		date:     orderDate,
		total:    10.00,
		subtotal: 10.00,
		items:    []providers.OrderItem{&walmartTestItem{name: "Milk", price: 10.00, quantity: 1}},
		charges:  []float64{10.00},
	}

	txns := []*monarch.Transaction{
		{ID: "txn-single", Amount: -10.00, Date: walmartToMonarchDate(orderDate)},
	}

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		txns,
		make(map[string]bool),
		nil,
		nil,
		true,
	)
	require.NoError(t, err)
	assert.True(t, result.Processed)
	assert.Equal(t, "cat_groc", result.CategoryID)
	assert.Equal(t, "Groceries", result.CategoryName)
	assert.Equal(t, "Groceries:\n- Milk $10.00", result.MonarchNotes)
}

func TestWalmartHandler_SetsNeedsReviewFalseOnSingleAndSplitOrders(t *testing.T) {
	orderDate := time.Now()

	t.Run("single category sets NeedsReview=false", func(t *testing.T) {
		testSplitter := &walmartTestSplitter{categoryID: "cat_groc", notes: "Groceries:\n- Milk $10.00"}
		monarchClient := &walmartTestMonarch{}
		handler := createTestWalmartHandler(t, testSplitter, nil, monarchClient)

		order := &walmartTestOrder{
			id:       "ORDER-WM-SINGLE",
			date:     orderDate,
			total:    10.00,
			subtotal: 10.00,
			items:    []providers.OrderItem{&walmartTestItem{name: "Milk", price: 10.00, quantity: 1}},
			charges:  []float64{10.00},
		}
		txns := []*monarch.Transaction{{ID: "txn-wm-1", Amount: -10.00, Date: walmartToMonarchDate(orderDate)}}

		res, err := handler.ProcessOrder(context.Background(), order, txns, make(map[string]bool), nil, nil, false)
		require.NoError(t, err)
		require.True(t, res.Processed)
		require.NotNil(t, monarchClient.lastUpdateParams)
		require.NotNil(t, monarchClient.lastUpdateParams.NeedsReview, "WalmartHandler must set NeedsReview on single-category updates")
		assert.False(t, *monarchClient.lastUpdateParams.NeedsReview)
	})

	t.Run("multi category marks parent NeedsReview=false", func(t *testing.T) {
		splits := []*monarch.TransactionSplit{
			{CategoryID: "cat_groc", Amount: -10.00},
			{CategoryID: "cat_toys", Amount: -20.00},
		}
		testSplitter := &walmartTestSplitter{splits: splits}
		monarchClient := &walmartTestMonarch{}
		handler := createTestWalmartHandler(t, testSplitter, nil, monarchClient)

		order := &walmartTestOrder{
			id:       "ORDER-WM-SPLIT",
			date:     orderDate,
			total:    30.00,
			subtotal: 30.00,
			items:    []providers.OrderItem{&walmartTestItem{name: "Milk", price: 10.00, quantity: 1}, &walmartTestItem{name: "Toy", price: 20.00, quantity: 1}},
			charges:  []float64{30.00},
		}
		txns := []*monarch.Transaction{{ID: "txn-wm-split", Amount: -30.00, Date: walmartToMonarchDate(orderDate)}}

		res, err := handler.ProcessOrder(context.Background(), order, txns, make(map[string]bool), nil, nil, false)
		require.NoError(t, err)
		require.True(t, res.Processed)
		assert.True(t, monarchClient.updateSplitsCaled)
		require.NotNil(t, monarchClient.lastUpdateParams, "WalmartHandler must mark parent split transaction NeedsReview")
		require.NotNil(t, monarchClient.lastUpdateParams.NeedsReview)
		assert.False(t, *monarchClient.lastUpdateParams.NeedsReview)
	})
}

func TestWalmartHandler_LowConfidenceAndSyncTagPreservation(t *testing.T) {
	orderDate := time.Now()
	sp := &richTestSplitter{
		splitResult: &splitter.SplitResult{
			Splits: []*monarch.TransactionSplit{
				{CategoryID: "cat_groc", Amount: -10.00},
				{CategoryID: "cat_misc", Amount: -20.00},
			},
			Items: []categorizer.Item{
				{Name: "Milk", Price: 10.00, Quantity: 1},
				{Name: "Mystery", Price: 20.00, Quantity: 1},
			},
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "Milk", CategoryID: "cat_groc", Confidence: 1.0, Source: categorizer.SourceCache},
				{ItemName: "Mystery", CategoryID: "cat_misc", Confidence: 0.50, Source: categorizer.SourceLLM},
			},
		},
	}
	mc := &walmartTestMonarch{
		splitsByTxnID: map[string][]*monarch.TransactionSplit{
			"txn-wm-tag": {
				{ID: "wm-child-1", CategoryID: "cat_groc", Amount: -10.00},
				{ID: "wm-child-2", CategoryID: "cat_misc", Amount: -20.00},
			},
		},
	}
	handler := NewWalmartHandler(
		matcher.NewMatcher(matcher.DefaultConfig()),
		nil,
		sp,
		mc,
		nil,
	)
	handler.SetSyncMetadata(SyncMetadataConfig{SyncTagID: "tag-itemized"})

	order := &walmartTestOrder{
		id:       "ORDER-WM-LOW-TAG",
		date:     orderDate,
		total:    30.00,
		subtotal: 30.00,
		items:    []providers.OrderItem{&walmartTestItem{name: "Milk", price: 10.00, quantity: 1}, &walmartTestItem{name: "Mystery", price: 20.00, quantity: 1}},
		charges:  []float64{30.00},
	}
	txns := []*monarch.Transaction{{
		ID:     "txn-wm-tag",
		Amount: -30.00,
		Date:   walmartToMonarchDate(orderDate),
		Tags:   []*monarch.Tag{{ID: "tag-user"}},
	}}

	res, err := handler.ProcessOrder(context.Background(), order, txns, make(map[string]bool), nil, nil, false)
	require.NoError(t, err)
	require.True(t, res.Processed)
	require.Len(t, mc.updateCalls, 3)
	for _, call := range mc.updateCalls {
		require.NotNil(t, call.params.NeedsReview)
		assert.True(t, *call.params.NeedsReview)
	}
	assert.Equal(t, []string{"tag-user", "tag-itemized"}, mc.tagsByTxnID["txn-wm-tag"])
	assert.Equal(t, []string{"tag-user", "tag-itemized"}, mc.tagsByTxnID["wm-child-1"])
	assert.Equal(t, []string{"tag-user", "tag-itemized"}, mc.tagsByTxnID["wm-child-2"])
}

func TestWalmartHandler_RefundOnlyAndInlineRefund_NeedsReviewAndSyncTag(t *testing.T) {
	orderDate := time.Now()

	t.Run("refund-only order with low-confidence LLM sets NeedsReview=true and merges sync tag", func(t *testing.T) {
		sp := &richTestSplitter{
			splitResult: &splitter.SplitResult{
				CategoryID:   "cat_toys",
				CategoryName: "Toys",
				Notes:        "Toys:\n- Returned Toy $15.00",
				Items:        []categorizer.Item{{Name: "Returned Toy", Price: 15.00, Quantity: 1}},
				Categorizations: []categorizer.ItemCategorization{{
					ItemName: "Returned Toy", CategoryID: "cat_toys", CategoryName: "Toys",
					Confidence: 0.55, Source: categorizer.SourceLLM,
				}},
			},
		}
		mc := &walmartTestMonarch{}
		handler := NewWalmartHandler(matcher.NewMatcher(matcher.DefaultConfig()), nil, sp, mc, nil)
		handler.SetSyncMetadata(SyncMetadataConfig{SyncTagID: "tag-itemized"})

		order := &walmartTestOrder{
			id:            "ORDER-WM-REFUND-ONLY",
			date:          orderDate,
			total:         0,
			chargesErr:    walmartprovider.ErrNoPositiveCharges,
			refundCharges: []float64{-15.00},
			refundItems:   []providers.OrderItem{&walmartTestItem{name: "Returned Toy", price: 15.00, quantity: 1}},
		}
		txns := []*monarch.Transaction{{
			ID:     "txn-wm-ref",
			Amount: 15.00,
			Date:   walmartToMonarchDate(orderDate),
			Tags:   []*monarch.Tag{{ID: "tag-user-ref"}},
		}}

		res, err := handler.ProcessOrder(context.Background(), order, txns, make(map[string]bool), nil, nil, false)
		require.NoError(t, err)
		require.True(t, res.Processed)
		require.NotNil(t, mc.lastUpdateParams)
		require.NotNil(t, mc.lastUpdateParams.NeedsReview)
		assert.True(t, *mc.lastUpdateParams.NeedsReview)
		assert.Equal(t, []string{"tag-user-ref", "tag-itemized"}, mc.tagsByTxnID["txn-wm-ref"])
	})

	t.Run("unassigned empty-CategoryID writes notes-only with NeedsReview=true", func(t *testing.T) {
		sp := &richTestSplitter{
			splitResult: &splitter.SplitResult{
				Splits:       nil,
				CategoryID:   "",
				CategoryName: "",
				Notes:        "Unassigned:\n- Mystery $25.00",
				Items:        []categorizer.Item{{Name: "Mystery", Price: 25.00, Quantity: 1}},
				Categorizations: []categorizer.ItemCategorization{{
					ItemName: "Mystery", CategoryID: "", Source: categorizer.SourceNone, NeedsReview: true,
				}},
			},
		}
		mc := &walmartTestMonarch{}
		handler := NewWalmartHandler(matcher.NewMatcher(matcher.DefaultConfig()), nil, sp, mc, nil)

		order := &walmartTestOrder{
			id:      "WM-UNASSIGNED",
			date:    orderDate,
			total:   25.00,
			charges: []float64{25.00},
			items:   []providers.OrderItem{&walmartTestItem{name: "Mystery", price: 25.00, quantity: 1}},
		}
		txns := []*monarch.Transaction{{ID: "txn-wm-unassigned", Amount: -25.00, Date: walmartToMonarchDate(orderDate)}}

		res, err := handler.ProcessOrder(context.Background(), order, txns, make(map[string]bool), nil, nil, false)
		require.NoError(t, err)
		require.True(t, res.Processed)
		assert.False(t, mc.updateSplitsCaled)
		require.NotNil(t, mc.lastUpdateParams)
		assert.Nil(t, mc.lastUpdateParams.CategoryID)
		require.NotNil(t, mc.lastUpdateParams.Notes)
		assert.Contains(t, *mc.lastUpdateParams.Notes, "Unassigned:")
		require.NotNil(t, mc.lastUpdateParams.NeedsReview)
		assert.True(t, *mc.lastUpdateParams.NeedsReview)
	})
}

func TestWalmartHandler_UnmatchedPathsLogAtInfoNotWarn(t *testing.T) {
	orderDate := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name  string
		order *walmartTestOrder
		txns  []*monarch.Transaction
	}{
		{
			name: "single charge no match by order total",
			order: &walmartTestOrder{
				id:      "WM-LOG-1",
				date:    orderDate,
				total:   50.00,
				charges: []float64{50.00},
			},
		},
		{
			name: "single charge no match by ledger amount",
			order: &walmartTestOrder{
				id:      "WM-LOG-2",
				date:    orderDate,
				total:   75.00,
				charges: []float64{50.00},
			},
		},
		{
			name: "multi delivery missing charges",
			order: &walmartTestOrder{
				id:      "WM-LOG-3",
				date:    orderDate,
				total:   150.00,
				charges: []float64{80.00, 70.00},
			},
			txns: []*monarch.Transaction{
				{ID: "txn-1", Amount: -80.00, Date: walmartToMonarchDate(orderDate)},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logs := &testCapturingLogHandler{}
			handler := NewWalmartHandler(
				matcher.NewMatcher(matcher.DefaultConfig()),
				&walmartTestConsolidator{},
				&walmartTestSplitter{},
				&walmartTestMonarch{},
				slog.New(logs),
			)

			res, err := handler.ProcessOrder(context.Background(), tc.order, tc.txns, make(map[string]bool), nil, nil, false)
			require.NoError(t, err)
			assert.True(t, res.Skipped)

			var warnCount, infoCount int
			for _, r := range logs.records {
				if r.Level >= slog.LevelWarn {
					warnCount++
				}
				if r.Level == slog.LevelInfo {
					infoCount++
				}
			}
			assert.Equal(t, 0, warnCount, "unmatched Walmart order should not emit WARN logs")
			assert.GreaterOrEqual(t, infoCount, 1, "unmatched Walmart order should still emit INFO diagnostics")
		})
	}
}

// walmartHandlerWithoutConsolidator is a Walmart handler that can't merge
// transactions (an untyped nil, so the handler sees no consolidator).
func walmartHandlerWithoutConsolidator(monarchClient *walmartTestMonarch) *WalmartHandler {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	return NewWalmartHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), nil,
		&walmartTestSplitter{categoryID: "groceries", notes: "Groceries"}, monarchClient, logger)
}

// Without a consolidator, neither a recorded merge with charges left to delete
// nor an aggregate match of several charges can be finished: the order fails
// and nothing is split.
func TestWalmartHandler_WithoutConsolidator_MergesNothing(t *testing.T) {
	orderDate := time.Now()
	t.Run("recorded merge", func(t *testing.T) {
		monarchClient := &walmartTestMonarch{}
		consolidated := &monarch.Transaction{ID: "partially-consolidated", Amount: -70.28, Notes: MergeNote([]float64{6.06, 64.22}), Date: walmartToMonarchDate(orderDate)}
		txns := []*monarch.Transaction{consolidated, {ID: "undeleted-extra", Amount: -64.22, Date: walmartToMonarchDate(orderDate)}}
		order := &walmartTestOrder{
			id: "NO-CONSOLIDATOR-RESUME", date: orderDate, total: 70.28, subtotal: 65.00, tax: 5.28,
			items:   []providers.OrderItem{&walmartTestItem{name: "Item", price: 65.00, quantity: 1}},
			charges: []float64{6.06, 64.22},
		}
		ctx := WithUnfinishedMerge(context.Background(), UnfinishedMerge{Merged: "partially-consolidated", Undeleted: []string{"undeleted-extra"}, Total: 70.28}, byID(txns...))

		result, err := walmartHandlerWithoutConsolidator(monarchClient).ProcessOrder(ctx, order, txns, map[string]bool{}, nil, nil, false)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "consolidator is not configured")
		assert.Nil(t, result)
		assert.False(t, monarchClient.updateSplitsCaled)
	})
	t.Run("aggregate match", func(t *testing.T) {
		monarchClient := &walmartTestMonarch{}
		order := &walmartTestOrder{
			id: "NO-CONSOLIDATOR-AGGREGATE", date: orderDate, total: 75.61, subtotal: 70.00, tax: 5.61,
			items:   []providers.OrderItem{&walmartTestItem{name: "Item", price: 70.00, quantity: 1}},
			charges: []float64{0.01, 4.08, 71.52},
		}
		txns := []*monarch.Transaction{
			{ID: "txn-75-60", Amount: -75.60, Date: walmartToMonarchDate(orderDate)},
			{ID: "txn-0-01", Amount: -0.01, Date: walmartToMonarchDate(orderDate)},
		}

		result, err := walmartHandlerWithoutConsolidator(monarchClient).ProcessOrder(context.Background(), order, txns, map[string]bool{}, nil, nil, false)

		require.Error(t, err)
		assert.Contains(t, err.Error(), "consolidator is not configured")
		assert.Nil(t, result)
		assert.False(t, monarchClient.updateSplitsCaled)
	})
}

func TestNewWalmartHandler_NilLoggerNormalizesAndLogsSafely(t *testing.T) {
	handler := NewWalmartHandler(matcher.NewMatcher(matcher.DefaultConfig()), nil, &walmartTestSplitter{}, &walmartTestMonarch{}, nil)
	require.NotNil(t, handler.logger)

	order := &walmartTestOrder{
		id:       "WMT-NIL-LOGGER",
		date:     time.Now(),
		total:    31.25,
		subtotal: 31.25,
		items:    []providers.OrderItem{&walmartTestItem{name: "Paper Towels", price: 31.25, quantity: 1}},
		charges:  []float64{31.25},
	}
	res, err := handler.ProcessOrder(context.Background(), order, nil, make(map[string]bool), nil, nil, false)
	require.NoError(t, err)
	assert.False(t, res.Processed)
	assert.True(t, res.Skipped)
	assert.Equal(t, "no matching transaction found", res.SkipReason)
	assert.Nil(t, res.Transaction)
	assert.Equal(t, 31.25, res.ExpectedAmount)
}

func TestWalmartHandler_RefundErrorsAndWaitingSkips(t *testing.T) {
	orderDate := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	returnedItems := []providers.OrderItem{&walmartTestItem{name: "Returned Kettle", price: 15.00, quantity: 1}}
	purchaseItems := []providers.OrderItem{
		&walmartTestItem{name: "Blender", price: 35.00, quantity: 1},
		&walmartTestItem{name: "Returned Kettle", price: 15.00, quantity: 1},
	}

	t.Run("refund-only Monarch single-category write failure returns wrapped error instead of skip", func(t *testing.T) {
		writeErr := errors.New("monarch 500 internal error")
		mc := &walmartTestMonarch{errByTxnID: map[string]error{"txn-refund": writeErr}}
		handler := createTestWalmartHandler(t, &walmartTestSplitter{categoryID: "cat_home", notes: "Home"}, nil, mc)

		order := &walmartTestOrder{
			id:            "WM-REF-ERR",
			date:          orderDate,
			total:         15.00,
			subtotal:      15.00,
			items:         returnedItems,
			chargesErr:    walmartprovider.ErrNoPositiveCharges,
			refundCharges: []float64{15.00},
			refundItems:   returnedItems,
		}
		txns := []*monarch.Transaction{{ID: "txn-refund", Amount: 15.00, Date: walmartToMonarchDate(orderDate)}}

		res, err := handler.ProcessOrder(context.Background(), order, txns, map[string]bool{}, nil, nil, false)
		require.Error(t, err)
		assert.ErrorIs(t, err, writeErr)
		assert.Nil(t, res)
	})

	t.Run("refund-only Monarch split write auth failure preserves ErrMonarchAuth", func(t *testing.T) {
		authErr := fmt.Errorf("%w: not authenticated", clients.ErrMonarchAuth)
		mc := &walmartTestMonarch{splitErrByTxnID: map[string]error{"txn-refund": authErr}}
		sp := &walmartTestSplitter{
			splits: []*monarch.TransactionSplit{
				{CategoryID: "cat_home", Amount: 10.00},
				{CategoryID: "cat_groc", Amount: 5.00},
			},
		}
		handler := createTestWalmartHandler(t, sp, nil, mc)

		order := &walmartTestOrder{
			id:            "WM-REF-AUTH",
			date:          orderDate,
			total:         15.00,
			subtotal:      15.00,
			items:         returnedItems,
			chargesErr:    walmartprovider.ErrNoPositiveCharges,
			refundCharges: []float64{15.00},
			refundItems:   returnedItems,
		}
		txns := []*monarch.Transaction{{ID: "txn-refund", Amount: 15.00, Date: walmartToMonarchDate(orderDate)}}

		res, err := handler.ProcessOrder(context.Background(), order, txns, map[string]bool{}, nil, nil, false)
		require.Error(t, err)
		assert.ErrorIs(t, err, clients.ErrMonarchAuth)
		assert.Nil(t, res)
		assert.Equal(t, 1, mc.updateSplitsCount)
		assert.Zero(t, mc.updateCount)
	})

	t.Run("refund-only unmatched credit returns waiting skip with negative expected amount and diagnostics", func(t *testing.T) {
		mc := &walmartTestMonarch{}
		handler := createTestWalmartHandler(t, &walmartTestSplitter{categoryID: "cat_home", notes: "Home"}, nil, mc)

		order := &walmartTestOrder{
			id:            "WM-REF-WAIT",
			date:          orderDate,
			total:         15.00,
			subtotal:      15.00,
			items:         returnedItems,
			chargesErr:    walmartprovider.ErrNoPositiveCharges,
			refundCharges: []float64{15.00},
			refundItems:   returnedItems,
		}

		res, err := handler.ProcessOrder(context.Background(), order, nil, map[string]bool{}, nil, nil, false)
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.True(t, res.Skipped)
		assert.False(t, res.Processed)
		assert.Equal(t, "no matching refund transaction found", res.SkipReason)
		assert.InDelta(t, -15.00, res.ExpectedAmount, 0.001)
		assert.NotEmpty(t, res.MatchDiagnosticsJSON)
		assert.Zero(t, mc.updateCount)
	})

	t.Run("mixed order purchase succeeds and refund Monarch auth write fails returns processed purchase AND wrapped auth error", func(t *testing.T) {
		authErr := fmt.Errorf("%w: not authenticated", clients.ErrMonarchAuth)
		mc := &walmartTestMonarch{errByTxnID: map[string]error{"txn-refund": authErr}}
		handler := createTestWalmartHandler(t, &walmartTestSplitter{categoryID: "cat_home", notes: "Home"}, nil, mc)

		order := &walmartTestOrder{
			id:            "WM-MIXED-ERR",
			date:          orderDate,
			total:         50.00,
			subtotal:      50.00,
			items:         purchaseItems,
			charges:       []float64{50.00},
			refundCharges: []float64{15.00},
			refundItems:   returnedItems,
		}
		txns := []*monarch.Transaction{
			{ID: "txn-purchase", Amount: -50.00, Date: walmartToMonarchDate(orderDate)},
			{ID: "txn-refund", Amount: 15.00, Date: walmartToMonarchDate(orderDate.AddDate(0, 0, 1))},
		}

		res, err := handler.ProcessOrder(context.Background(), order, txns, map[string]bool{}, nil, nil, false)
		require.Error(t, err)
		assert.ErrorIs(t, err, clients.ErrMonarchAuth)
		require.NotNil(t, res, "already-written purchase result must be preserved for dedup and undo")
		assert.True(t, res.Processed)
		require.NotNil(t, res.Transaction)
		assert.Equal(t, "txn-purchase", res.Transaction.ID)
		assert.Empty(t, res.Refunds)
		assert.Equal(t, 2, mc.updateCount)
	})

	t.Run("mixed order purchase succeeds and refund credit not posted yet succeeds without error", func(t *testing.T) {
		mc := &walmartTestMonarch{}
		handler := createTestWalmartHandler(t, &walmartTestSplitter{categoryID: "cat_home", notes: "Home"}, nil, mc)

		order := &walmartTestOrder{
			id:            "WM-MIXED-WAIT",
			date:          orderDate,
			total:         50.00,
			subtotal:      50.00,
			items:         purchaseItems,
			charges:       []float64{50.00},
			refundCharges: []float64{15.00},
			refundItems:   returnedItems,
		}
		txns := []*monarch.Transaction{
			{ID: "txn-purchase", Amount: -50.00, Date: walmartToMonarchDate(orderDate)},
		}

		res, err := handler.ProcessOrder(context.Background(), order, txns, map[string]bool{}, nil, nil, false)
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.True(t, res.Processed)
		assert.False(t, res.Skipped)
		require.NotNil(t, res.Transaction)
		assert.Equal(t, "txn-purchase", res.Transaction.ID)
		assert.Empty(t, res.Refunds)
	})

	t.Run("mixed order purchase unmatched and refund Monarch write fails propagates error instead of hiding behind purchase skip", func(t *testing.T) {
		writeErr := errors.New("monarch timeout")
		mc := &walmartTestMonarch{errByTxnID: map[string]error{"txn-refund": writeErr}}
		handler := createTestWalmartHandler(t, &walmartTestSplitter{categoryID: "cat_home", notes: "Home"}, nil, mc)

		order := &walmartTestOrder{
			id:            "WM-UNMATCHED-PURCH-REF-ERR",
			date:          orderDate,
			total:         50.00,
			subtotal:      50.00,
			items:         purchaseItems,
			charges:       []float64{50.00},
			refundCharges: []float64{15.00},
			refundItems:   returnedItems,
		}
		txns := []*monarch.Transaction{
			{ID: "txn-refund", Amount: 15.00, Date: walmartToMonarchDate(orderDate.AddDate(0, 0, 1))},
		}

		res, err := handler.ProcessOrder(context.Background(), order, txns, map[string]bool{}, nil, nil, false)
		require.Error(t, err)
		assert.ErrorIs(t, err, writeErr)
		assert.Nil(t, res)
	})

	t.Run("refund lookup errors propagate loudly while ErrPaymentPending stays quiet", func(t *testing.T) {
		lookupErr := errors.New("ledger API 503")
		itemsErr := errors.New("refund items API 503")

		// Refund-only path: GetRefundCharges failure fails loudly.
		handler := createTestWalmartHandler(t, &walmartTestSplitter{categoryID: "cat_home", notes: "Home"}, nil, &walmartTestMonarch{})
		res, err := handler.ProcessOrder(context.Background(), &walmartTestOrder{
			id:         "WM-LOOKUP-1",
			date:       orderDate,
			total:      15.00,
			chargesErr: walmartprovider.ErrNoPositiveCharges,
			refundsErr: lookupErr,
		}, nil, map[string]bool{}, nil, nil, false)
		require.Error(t, err)
		assert.ErrorIs(t, err, lookupErr)
		assert.Nil(t, res)

		// Pending purchase path: non-ErrPaymentPending error from GetRefundCharges fails loudly.
		res, err = handler.ProcessOrder(context.Background(), &walmartTestOrder{
			id:         "WM-LOOKUP-2",
			date:       orderDate,
			total:      15.00,
			chargesErr: walmartprovider.ErrPaymentPending,
			refundsErr: lookupErr,
		}, nil, map[string]bool{}, nil, nil, false)
		require.Error(t, err)
		assert.ErrorIs(t, err, lookupErr)
		assert.Nil(t, res)

		// Refund-only path: GetRefundItems failure fails loudly.
		res, err = handler.ProcessOrder(context.Background(), &refundErrorOrder{
			walmartTestOrder: walmartTestOrder{
				id:            "WM-LOOKUP-3",
				date:          orderDate,
				total:         15.00,
				chargesErr:    walmartprovider.ErrNoPositiveCharges,
				refundCharges: []float64{15.00},
			},
			refundItemsErr: itemsErr,
		}, nil, map[string]bool{}, nil, nil, false)
		require.Error(t, err)
		assert.ErrorIs(t, err, itemsErr)
		assert.Nil(t, res)

		// Mixed order with unmatched purchase: GetRefundCharges non-pending failure propagates loudly.
		res, err = handler.ProcessOrder(context.Background(), &walmartTestOrder{
			id:         "WM-LOOKUP-4",
			date:       orderDate,
			total:      50.00,
			charges:    []float64{50.00},
			refundsErr: lookupErr,
		}, nil, map[string]bool{}, nil, nil, false)
		require.Error(t, err)
		assert.ErrorIs(t, err, lookupErr)
		assert.Nil(t, res)

		// Mixed order with matched purchase: GetRefundCharges non-pending failure preserves processed purchase and propagates error.
		purchaseTxn := &monarch.Transaction{ID: "txn-p", Amount: -50.00, Date: walmartToMonarchDate(orderDate)}
		res, err = handler.ProcessOrder(context.Background(), &walmartTestOrder{
			id:         "WM-LOOKUP-4A",
			date:       orderDate,
			total:      50.00,
			subtotal:   50.00,
			items:      purchaseItems,
			charges:    []float64{50.00},
			refundsErr: lookupErr,
		}, []*monarch.Transaction{purchaseTxn}, map[string]bool{}, nil, nil, false)
		require.Error(t, err)
		assert.ErrorIs(t, err, lookupErr)
		require.NotNil(t, res)
		assert.True(t, res.Processed)

		// Mixed order with matched purchase: GetRefundItems failure preserves processed purchase and propagates error.
		res, err = handler.ProcessOrder(context.Background(), &refundErrorOrder{
			walmartTestOrder: walmartTestOrder{
				id:            "WM-LOOKUP-4B",
				date:          orderDate,
				total:         50.00,
				subtotal:      50.00,
				items:         purchaseItems,
				charges:       []float64{50.00},
				refundCharges: []float64{15.00},
			},
			refundItemsErr: itemsErr,
		}, []*monarch.Transaction{purchaseTxn}, map[string]bool{}, nil, nil, false)
		require.Error(t, err)
		assert.ErrorIs(t, err, itemsErr)
		require.NotNil(t, res)
		assert.True(t, res.Processed)

		// Mixed order with matched purchase: GetRefundCharges returning ErrPaymentPending stays quiet.
		res, err = handler.ProcessOrder(context.Background(), &walmartTestOrder{
			id:         "WM-LOOKUP-5",
			date:       orderDate,
			total:      50.00,
			subtotal:   50.00,
			items:      purchaseItems,
			charges:    []float64{50.00},
			refundsErr: walmartprovider.ErrPaymentPending,
		}, []*monarch.Transaction{purchaseTxn}, map[string]bool{}, nil, nil, false)
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.True(t, res.Processed)
	})
}

func TestWalmartHandler_ProcessOrder_GiftCardOnly_PermanentSkip(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "unwrapped sentinel", err: walmartprovider.ErrNoPositiveCharges},
		{name: "wrapped sentinel", err: fmt.Errorf("%w (order may be fully refunded or paid entirely with gift card)", walmartprovider.ErrNoPositiveCharges)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			splitter := &walmartTestSplitter{categoryID: "groceries", notes: "Groceries"}
			monarchClient := &walmartTestMonarch{}
			handler := createTestWalmartHandler(t, splitter, nil, monarchClient)

			orderDate := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
			order := &walmartTestOrder{
				id:         "ORDER-GIFT-CARD",
				date:       orderDate,
				total:      25.00,
				subtotal:   25.00,
				items:      []providers.OrderItem{&walmartTestItem{name: "Dish Soap", price: 25.00, quantity: 1}},
				chargesErr: tt.err,
			}
			// An unrelated bank debit of the exact same amount must never be claimed.
			txns := []*monarch.Transaction{
				{ID: "unrelated-txn", Amount: -25.00, Date: walmartToMonarchDate(orderDate)},
			}
			usedTxnIDs := make(map[string]bool)

			result, err := handler.ProcessOrder(context.Background(), order, txns, usedTxnIDs, nil, nil, false)
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.False(t, result.Processed)
			assert.True(t, result.Skipped)
			assert.Equal(t, "paid entirely with gift cards/points", result.SkipReason)
			assert.Empty(t, usedTxnIDs)
			assert.Zero(t, monarchClient.updateCount)
			assert.Empty(t, splitter.calls)
		})
	}
}

func TestWalmartHandler_ProcessOrder_RequireSnapshotPerWrite(t *testing.T) {
	orderDate := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	snapErr := errors.New("snapshot db full")
	items := []providers.OrderItem{&walmartTestItem{name: "Soap", price: 20.00, quantity: 1}}

	t.Run("single charge stops write when snapshot fails without mutating syncMeta", func(t *testing.T) {
		mc := &walmartTestMonarch{}
		handler := createTestWalmartHandler(t, &walmartTestSplitter{categoryID: "cat-home", notes: "Home"}, nil, mc)
		handler.SetSyncMetadata(SyncMetadataConfig{
			RecordSnapshot: func(context.Context, TransactionSnapshotData) error { return snapErr },
		})

		order := &walmartTestOrder{
			id: "WM-SNAP-SINGLE", date: orderDate, total: 20.00, subtotal: 20.00,
			items: items, charges: []float64{20.00},
		}
		txns := []*monarch.Transaction{{ID: "tx-single", Amount: -20.00, Date: walmartToMonarchDate(orderDate)}}

		res, err := handler.ProcessOrder(context.Background(), order, txns, map[string]bool{}, nil, nil, false)
		require.ErrorIs(t, err, snapErr)
		assert.Nil(t, res)
		assert.Zero(t, mc.updateCount)
		assert.False(t, handler.syncMeta.RequireSnapshot, "handler must not mutate shared syncMeta")
	})

	t.Run("refund-only single credit stops write when snapshot fails", func(t *testing.T) {
		mcFail := &walmartTestMonarch{}
		hFail := createTestWalmartHandler(t, &walmartTestSplitter{categoryID: "cat-home", notes: "Home"}, nil, mcFail)
		hFail.SetSyncMetadata(SyncMetadataConfig{
			RecordSnapshot: func(context.Context, TransactionSnapshotData) error { return snapErr },
		})
		order := &walmartTestOrder{
			id: "WM-SNAP-REF1", date: orderDate, total: 10.00, subtotal: 10.00,
			items: items, chargesErr: walmartprovider.ErrNoPositiveCharges,
			refundCharges: []float64{10.00},
			refundItems:   items,
		}
		txns := []*monarch.Transaction{
			{ID: "ref-1", Amount: 10.00, Date: walmartToMonarchDate(orderDate)},
		}
		res, err := hFail.ProcessOrder(context.Background(), order, txns, map[string]bool{}, nil, nil, false)
		require.ErrorIs(t, err, snapErr)
		assert.Nil(t, res)
		assert.Zero(t, mcFail.updateCount)
	})

	t.Run("processRefundCharges requires snapshot on first credit only", func(t *testing.T) {
		order := &walmartTestOrder{
			id: "WM-SNAP-REF2", date: orderDate, total: 20.00, subtotal: 20.00,
			items: items, chargesErr: walmartprovider.ErrNoPositiveCharges,
			refundCharges: []float64{10.00, 10.00},
			refundItems:   items,
		}
		txns := []*monarch.Transaction{
			{ID: "ref-1", Amount: 10.00, Date: walmartToMonarchDate(orderDate)},
			{ID: "ref-2", Amount: 10.00, Date: walmartToMonarchDate(orderDate)},
		}

		// First credit snapshot fails -> nothing written.
		mcFail := &walmartTestMonarch{}
		hFail := createTestWalmartHandler(t, &walmartTestSplitter{categoryID: "cat-home", notes: "Home"}, nil, mcFail)
		hFail.SetSyncMetadata(SyncMetadataConfig{
			RecordSnapshot: func(context.Context, TransactionSnapshotData) error { return snapErr },
		})
		_, _, err := hFail.processRefundCharges(context.Background(), order, txns, map[string]bool{}, nil, nil, []float64{10.00, 10.00}, items, false, false, false)
		require.ErrorIs(t, err, snapErr)
		assert.Zero(t, mcFail.updateCount)

		// First credit succeeds, second credit snapshot fails -> second credit still writes.
		mc2 := &walmartTestMonarch{}
		h2 := createTestWalmartHandler(t, &walmartTestSplitter{categoryID: "cat-home", notes: "Home"}, nil, mc2)
		snapCalls := 0
		h2.SetSyncMetadata(SyncMetadataConfig{
			RecordSnapshot: func(context.Context, TransactionSnapshotData) error {
				snapCalls++
				if snapCalls == 2 {
					return snapErr
				}
				return nil
			},
		})
		refunds, _, err2 := h2.processRefundCharges(context.Background(), order, txns, map[string]bool{}, nil, nil, []float64{10.00, 10.00}, items, false, false, false)
		require.NoError(t, err2)
		require.Len(t, refunds, 2)
		assert.Equal(t, 2, mc2.updateCount)
	})

	t.Run("mixed order refund proceeds when snapshot fails after purchase wrote", func(t *testing.T) {
		mc := &walmartTestMonarch{}
		handler := createTestWalmartHandler(t, &walmartTestSplitter{categoryID: "cat-home", notes: "Home"}, nil, mc)
		snapCalls := 0
		handler.SetSyncMetadata(SyncMetadataConfig{
			RecordSnapshot: func(context.Context, TransactionSnapshotData) error {
				snapCalls++
				if snapCalls == 2 {
					return snapErr
				}
				return nil
			},
		})
		order := &walmartTestOrder{
			id: "WM-SNAP-MIXED", date: orderDate, total: 50.00, subtotal: 50.00,
			items: items, charges: []float64{50.00}, refundCharges: []float64{10.00}, refundItems: items,
		}
		txns := []*monarch.Transaction{
			{ID: "tx-p", Amount: -50.00, Date: walmartToMonarchDate(orderDate)},
			{ID: "tx-r", Amount: 10.00, Date: walmartToMonarchDate(orderDate)},
		}
		res, err := handler.ProcessOrder(context.Background(), order, txns, map[string]bool{}, nil, nil, false)
		require.NoError(t, err)
		assert.True(t, res.Processed)
		assert.Equal(t, 2, mc.updateCount)
	})

	t.Run("multi-delivery order proceeds when snapshot fails after consolidation", func(t *testing.T) {
		mc := &walmartTestMonarch{}
		cons := &walmartTestConsolidator{
			result: &ConsolidationResult{
				ConsolidatedTransaction: &monarch.Transaction{ID: "tx-merged", Amount: -100.00},
			},
		}
		handler := createTestWalmartHandler(t, &walmartTestSplitter{categoryID: "cat-home", notes: "Home"}, cons, mc)
		handler.SetSyncMetadata(SyncMetadataConfig{
			RecordSnapshot: func(context.Context, TransactionSnapshotData) error { return snapErr },
		})
		order := &walmartTestOrder{
			id: "WM-SNAP-MULTI", date: orderDate, total: 100.00, subtotal: 100.00,
			items: items, charges: []float64{60.00, 40.00},
		}
		txns := []*monarch.Transaction{
			{ID: "tx-1", Amount: -60.00, Date: walmartToMonarchDate(orderDate)},
			{ID: "tx-2", Amount: -40.00, Date: walmartToMonarchDate(orderDate)},
		}
		res, err := handler.ProcessOrder(context.Background(), order, txns, map[string]bool{}, nil, nil, false)
		require.NoError(t, err)
		assert.True(t, res.Processed)
		assert.Equal(t, 1, mc.updateCount)
	})
}
