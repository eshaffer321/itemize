package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	"github.com/eshaffer321/itemize/internal/domain/allocator"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/matcher"
	"github.com/eshaffer321/itemize/internal/domain/splitter"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// toMonarchDate converts time.Time to monarch.Date
func toMonarchDate(t time.Time) monarch.Date {
	return monarch.Date{Time: t}
}

// mockAmazonOrder implements AmazonOrder for testing
type mockAmazonOrder struct {
	id             string
	date           time.Time
	total          float64
	subtotal       float64
	tax            float64
	items          []providers.OrderItem
	bankCharges    []float64
	chargeDates    []time.Time
	nonBankAmount  float64
	bankChargesErr error
	nonBankErr     error
}

func (m *mockAmazonOrder) GetID() string                   { return m.id }
func (m *mockAmazonOrder) GetDate() time.Time              { return m.date }
func (m *mockAmazonOrder) GetTotal() float64               { return m.total }
func (m *mockAmazonOrder) GetSubtotal() float64            { return m.subtotal }
func (m *mockAmazonOrder) GetTax() float64                 { return m.tax }
func (m *mockAmazonOrder) GetTip() float64                 { return 0 }
func (m *mockAmazonOrder) GetFees() float64                { return 0 }
func (m *mockAmazonOrder) GetItems() []providers.OrderItem { return m.items }
func (m *mockAmazonOrder) GetProviderName() string         { return "Amazon" }
func (m *mockAmazonOrder) GetRawData() interface{}         { return nil }
func (m *mockAmazonOrder) GetFinalCharges() ([]float64, error) {
	return m.bankCharges, m.bankChargesErr
}
func (m *mockAmazonOrder) GetFinalChargeDates() []time.Time {
	return m.chargeDates
}
func (m *mockAmazonOrder) GetNonBankAmount() (float64, error) {
	return m.nonBankAmount, m.nonBankErr
}
func (m *mockAmazonOrder) GetItemsForCharge(_ float64) []providers.OrderItem {
	return m.items
}

// mockItem implements providers.OrderItem
type mockItem struct {
	name  string
	price float64
	sku   string
}

func (m *mockItem) GetName() string       { return m.name }
func (m *mockItem) GetPrice() float64     { return m.price }
func (m *mockItem) GetQuantity() float64  { return 1 }
func (m *mockItem) GetUnitPrice() float64 { return m.price }
func (m *mockItem) GetSKU() string        { return m.sku }
func (m *mockItem) GetCategory() string   { return "" }

// mockConsolidator implements TransactionConsolidator
type mockConsolidator struct {
	result    *ConsolidationResult
	err       error
	lastOrder providers.Order
}

func (m *mockConsolidator) ConsolidateTransactions(ctx context.Context, transactions []*monarch.Transaction, order providers.Order, dryRun bool) (*ConsolidationResult, error) {
	m.lastOrder = order
	if m.err != nil {
		return nil, m.err
	}
	if m.result != nil {
		return m.result, nil
	}
	// Default: return first transaction as consolidated
	if len(transactions) > 0 {
		return &ConsolidationResult{
			ConsolidatedTransaction: transactions[0],
		}, nil
	}
	return nil, nil
}

// splitResultDefaults gives a test splitter the real splitter's re-split
// behavior with order links enabled.
type splitResultDefaults struct{}

func (splitResultDefaults) BuildSplitResult(order providers.Order, transaction *monarch.Transaction, items []categorizer.Item, categorizations []categorizer.ItemCategorization) (*splitter.SplitResult, error) {
	return splitter.BuildSplitResult(order, transaction, items, categorizations)
}

func (splitResultDefaults) IncludeOrderLinks() bool { return true }

// mockSplitter implements CategorySplitter
type mockSplitter struct {
	splitResultDefaults
	splits            []*monarch.TransactionSplit
	categoryID        string
	notes             string
	err               error
	lastOrder         providers.Order
	categoryIDByOrder map[string]string
	notesByOrder      map[string]string
}

func (m *mockSplitter) SplitOrder(ctx context.Context, order providers.Order, transaction *monarch.Transaction, catCategories []categorizer.Category, monarchCategories []*monarch.TransactionCategory) (*splitter.SplitResult, error) {
	m.lastOrder = order
	if m.err != nil {
		return nil, m.err
	}
	if m.splits != nil {
		return &splitter.SplitResult{Splits: m.splits}, nil
	}
	categoryID, notes := m.categoryID, m.notes
	if id, ok := m.categoryIDByOrder[order.GetID()]; ok {
		categoryID, notes = id, m.notesByOrder[order.GetID()]
	}
	return &splitter.SplitResult{CategoryID: categoryID, Notes: notes}, nil
}

// mockMonarch implements MonarchClient
type mockMonarch struct {
	updateCalled       bool
	updateSplitsCalled bool
	updateErr          error
	errByTxnID         map[string]error
	updateSplitsErr    error
	getSplitsErr       error
	setTagsErr         error
	updatedID          string
	updatedParams      *monarch.UpdateTransactionParams
	updatedIDs         []string
	updateCalls        []simpleUpdateCall
	splitsByTxnID      map[string][]*monarch.TransactionSplit
	tagsByTxnID        map[string][]string
}

func (m *mockMonarch) UpdateTransaction(ctx context.Context, id string, params *monarch.UpdateTransactionParams) error {
	m.updateCalled = true
	m.updatedID = id
	m.updatedParams = params
	m.updatedIDs = append(m.updatedIDs, id)
	m.updateCalls = append(m.updateCalls, simpleUpdateCall{id: id, params: params})
	if err := m.errByTxnID[id]; err != nil {
		return err
	}
	return m.updateErr
}

func (m *mockMonarch) UpdateSplits(ctx context.Context, id string, splits []*monarch.TransactionSplit) error {
	m.updateSplitsCalled = true
	return m.updateSplitsErr
}

func (m *mockMonarch) GetSplits(ctx context.Context, id string) ([]*monarch.TransactionSplit, error) {
	if m.getSplitsErr != nil {
		return nil, m.getSplitsErr
	}
	return m.splitsByTxnID[id], nil
}

func (m *mockMonarch) SetTransactionTags(ctx context.Context, id string, tagIDs ...string) error {
	if m.setTagsErr != nil {
		return m.setTagsErr
	}
	if m.tagsByTxnID == nil {
		m.tagsByTxnID = make(map[string][]string)
	}
	m.tagsByTxnID[id] = append([]string(nil), tagIDs...)
	return nil
}

func TestAmazonHandler_ProcessOrder_ValidOrder(t *testing.T) {
	// Setup: Real order 112-4559127-2161020
	// Items sum to $107.26, bank charges sum to $103.27
	order := &mockAmazonOrder{
		id:       "112-4559127-2161020",
		date:     time.Now(),
		total:    103.27, // Order total after points
		subtotal: 107.26,
		tax:      0,
		items: []providers.OrderItem{
			&mockItem{name: "Hot Wheels", price: 19.99},
			&mockItem{name: "Item 2", price: 12.72},
			&mockItem{name: "Item 3", price: 16.99},
			&mockItem{name: "Item 4", price: 7.99},
			&mockItem{name: "Peppa Pig", price: 6.49},
			&mockItem{name: "Paw Patrol Stickers", price: 26.99},
			&mockItem{name: "Paw Patrol Racers", price: 16.09},
		},
		bankCharges:   []float64{52.55, 50.72},
		nonBankAmount: 0, // Points already deducted from order total
	}

	// Create matching transactions
	monarchTxns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -52.55, Date: toMonarchDate(time.Now())},
		{ID: "txn-2", Amount: -50.72, Date: toMonarchDate(time.Now())},
	}

	consolidator := &mockConsolidator{
		result: &ConsolidationResult{
			ConsolidatedTransaction: &monarch.Transaction{
				ID:     "consolidated-txn",
				Amount: -103.27,
			},
		},
	}

	splitter := &mockSplitter{
		splits: []*monarch.TransactionSplit{
			{Amount: 50.00, CategoryID: "cat-1"},
			{Amount: 53.27, CategoryID: "cat-2"},
		},
	}

	monarch := &mockMonarch{}

	matcherCfg := matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}
	handler := NewAmazonHandler(
		matcher.NewMatcher(matcherCfg),
		consolidator,
		splitter,
		monarch,
		nil, // logger
	)

	usedTxnIDs := make(map[string]bool)
	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		monarchTxns,
		usedTxnIDs,
		nil,   // catCategories
		nil,   // monarchCategories
		false, // dryRun
	)

	require.NoError(t, err)
	require.True(t, result.Processed)
	assert.False(t, result.Skipped)
	assert.NotNil(t, result.Allocations)
	assert.Len(t, result.Splits, 2)
	assert.True(t, monarch.updateSplitsCalled)

	// Verify allocation multiplier is ~0.9628 (103.27 / 107.26)
	assert.InDelta(t, 0.9628, result.Allocations.Multiplier, 0.001)
}

func TestAmazonHandler_ProcessOrder_InvalidCharges(t *testing.T) {
	// Order with missing bank charge and no Monarch transactions to discover from.
	// The handler should attempt Monarch-side discovery, find nothing, and skip.
	order := &mockAmazonOrder{
		id:            "test-missing-charge",
		date:          time.Now(),
		total:         103.27,
		items:         []providers.OrderItem{&mockItem{name: "Item", price: 107.26}},
		bankCharges:   []float64{52.55}, // Missing $50.72
		nonBankAmount: 0,
	}

	matcherCfg := matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}
	handler := NewAmazonHandler(matcher.NewMatcher(matcherCfg), nil, nil, nil, nil)

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		nil, // no Monarch transactions — discovery will find nothing
		make(map[string]bool),
		nil, nil,
		false,
	)

	require.NoError(t, err)
	assert.True(t, result.Skipped)
	assert.Equal(t, "only $52.55 of $103.27 billed; $50.72 remaining", result.SkipReason)
}

func TestAmazonHandler_ProcessOrder_PaymentPendingNotYetCharged(t *testing.T) {
	order := &mockAmazonOrder{
		id:             "unbilled-order",
		date:           time.Now(),
		total:          18.65,
		items:          []providers.OrderItem{&mockItem{name: "Book", price: 18.65}},
		bankChargesErr: amazonprovider.ErrPaymentPending,
	}
	handler := NewAmazonHandler(
		matcher.NewMatcher(matcher.DefaultConfig()),
		nil, nil, nil, nil,
	)

	result, err := handler.ProcessOrder(context.Background(), order, nil, make(map[string]bool), nil, nil, false)
	require.NoError(t, err)
	assert.True(t, result.Skipped)
	assert.Equal(t, SkipReasonNotCharged, result.SkipReason)
}

func TestAmazonHandler_ProcessOrder_TransactionsUnavailable(t *testing.T) {
	order := &mockAmazonOrder{
		id:             "tx-fetch-failed-order",
		date:           time.Now(),
		total:          42.50,
		items:          []providers.OrderItem{&mockItem{name: "Book", price: 42.50}},
		bankChargesErr: fmt.Errorf("%w: %w", amazonprovider.ErrTransactionsUnavailable, errors.New("upstream parse glitch")),
	}
	handler := NewAmazonHandler(
		matcher.NewMatcher(matcher.DefaultConfig()),
		nil, nil, nil, nil,
	)

	result, err := handler.ProcessOrder(context.Background(), order, nil, make(map[string]bool), nil, nil, false)
	require.NoError(t, err)
	assert.True(t, result.Skipped)
	assert.Equal(t, SkipReasonTransactionsUnavailable, result.SkipReason)
}

func TestAmazonHandler_ProcessOrder_MissingTransactions(t *testing.T) {
	order := &mockAmazonOrder{
		id:            "test-order",
		date:          time.Now(),
		total:         100.00,
		items:         []providers.OrderItem{&mockItem{name: "Item", price: 100.00}},
		bankCharges:   []float64{50.00, 50.00}, // Multi-delivery
		nonBankAmount: 0,
	}

	// Only one transaction available
	monarchTxns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -50.00, Date: toMonarchDate(time.Now())},
	}

	matcherCfg := matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}
	handler := NewAmazonHandler(
		matcher.NewMatcher(matcherCfg),
		nil, nil, nil, nil,
	)

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		monarchTxns,
		make(map[string]bool),
		nil, nil,
		false,
	)

	require.NoError(t, err)
	assert.True(t, result.Skipped)
	// One of two charges matched, so the other has not posted yet.
	assert.Equal(t, FormatPartialChargesSkipReason(1, 2), result.SkipReason)
}

// Regression: order 112-3421348-5157859 split into $13.77 + $19.48 card charges.
// Only $19.48 had posted to Monarch. The skip was reported as an error saying
// "expected 2, found 2" because nil placeholders were counted as matches.
func TestAmazonHandler_ProcessOrder_PartialMultiChargeMatchIsPending(t *testing.T) {
	orderDate := time.Now()
	order := &mockAmazonOrder{
		id:            "112-3421348-5157859",
		date:          orderDate,
		total:         33.25,
		items:         []providers.OrderItem{&mockItem{name: "Item A", price: 14.00}, &mockItem{name: "Item B", price: 19.25}},
		bankCharges:   []float64{13.77, 19.48},
		nonBankAmount: 1.50, // Visa points earned, not a payment
	}
	monarchTxns := []*monarch.Transaction{
		{ID: "posted", Amount: -19.48, Date: toMonarchDate(orderDate), Pending: true},
	}
	splitter := &mockSplitter{}
	monarchClient := &mockMonarch{}
	handler := NewAmazonHandler(
		matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}),
		&mockConsolidator{}, splitter, monarchClient, nil,
	)
	usedTxnIDs := make(map[string]bool)

	result, err := handler.ProcessOrder(context.Background(), order, monarchTxns, usedTxnIDs, nil, nil, false)

	require.NoError(t, err)
	assert.True(t, result.Skipped)
	assert.Equal(t, FormatPartialChargesSkipReason(1, 2), result.SkipReason)
	assert.False(t, usedTxnIDs["posted"], "a pending order must not claim transactions")
	assert.Nil(t, splitter.lastOrder)
	assert.False(t, monarchClient.updateCalled)
}

func TestAmazonHandler_ProcessOrder_NoMultiChargeMatchesReportsActualFoundCount(t *testing.T) {
	order := &mockAmazonOrder{
		id:          "no-charges-posted",
		date:        time.Now(),
		total:       33.25,
		items:       []providers.OrderItem{&mockItem{name: "Item", price: 33.25}},
		bankCharges: []float64{13.77, 19.48},
	}
	handler := NewAmazonHandler(
		matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}),
		nil, nil, nil, nil,
	)

	result, err := handler.ProcessOrder(context.Background(), order, nil, make(map[string]bool), nil, nil, false)

	require.NoError(t, err)
	assert.True(t, result.Skipped)
	assert.Equal(t, "could not find all transactions: expected 2, found 0", result.SkipReason)
}

// Regression: order 112-7815140-3755432 had an order total of $55.31 but Amazon
// charged the card $59.36 (a $4.05 discount was not applied to the charge).
// The exact $59.36 transaction was in Monarch but was never tried.
func TestAmazonHandler_ProcessOrder_OverchargeMatchesReportedCardCharge(t *testing.T) {
	orderDate := time.Date(2026, 9, 24, 0, 0, 0, 0, time.UTC)
	order := &mockAmazonOrder{
		id:       "112-7815140-3755432",
		date:     orderDate,
		total:    55.31,
		subtotal: 56.00,
		tax:      3.36,
		items: []providers.OrderItem{
			&mockItem{name: "Leggings", price: 32.00},
			&mockItem{name: "T-Shirt", price: 24.00},
		},
		bankCharges: []float64{59.36},
	}
	monarchTxns := []*monarch.Transaction{
		{ID: "other-order-a", Amount: -25.44, Date: toMonarchDate(orderDate)},
		{ID: "other-order-b", Amount: -29.87, Date: toMonarchDate(orderDate)},
		{ID: "own-charge", Amount: -59.36, Date: toMonarchDate(orderDate.AddDate(0, 0, 1))},
	}
	splitter := &mockSplitter{categoryID: "clothing", notes: "Clothing:\n- Leggings\n- T-Shirt"}
	monarchClient := &mockMonarch{}
	handler := NewAmazonHandler(
		matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}),
		&mockConsolidator{}, splitter, monarchClient, nil,
	)
	usedTxnIDs := make(map[string]bool)

	result, err := handler.ProcessOrder(context.Background(), order, monarchTxns, usedTxnIDs, nil, nil, false)

	require.NoError(t, err)
	require.True(t, result.Processed, "skip reason: %s", result.SkipReason)
	assert.Equal(t, "own-charge", result.Transaction.ID)
	assert.Equal(t, "own-charge", monarchClient.updatedID)
	assert.InDelta(t, 59.36, result.Allocations.TotalAllocated, 0.001)
	assert.False(t, usedTxnIDs["other-order-a"])
	assert.False(t, usedTxnIDs["other-order-b"])
}

func TestAmazonHandler_ProcessOrder_DiscoveryIgnoresSubsetsWithoutOrderCharge(t *testing.T) {
	orderDate := time.Date(2026, 9, 24, 0, 0, 0, 0, time.UTC)
	order := &mockAmazonOrder{
		id:          "112-7815140-3755432",
		date:        orderDate,
		total:       55.31,
		items:       []providers.OrderItem{&mockItem{name: "Leggings", price: 56.00}},
		bankCharges: []float64{59.36}, // not yet in Monarch
	}
	monarchTxns := []*monarch.Transaction{
		{ID: "other-order-a", Amount: -25.44, Date: toMonarchDate(orderDate)},
		{ID: "other-order-b", Amount: -29.87, Date: toMonarchDate(orderDate)},
	}
	handler := NewAmazonHandler(
		matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}),
		&mockConsolidator{}, &mockSplitter{}, &mockMonarch{}, nil,
	)
	usedTxnIDs := make(map[string]bool)

	result, err := handler.ProcessOrder(context.Background(), order, monarchTxns, usedTxnIDs, nil, nil, false)

	require.NoError(t, err)
	assert.True(t, result.Skipped)
	assert.Equal(t, "billed $59.36 exceeds expected $55.31 by $4.05", result.SkipReason)
	assert.Empty(t, usedTxnIDs, "unrelated transactions must not be claimed")
}

func TestAmazonHandler_ProcessOrder_DoesNotConsolidatePendingMultiChargeTransactions(t *testing.T) {
	orderDate := time.Now()
	order := &mockAmazonOrder{
		id:            "test-pending-multi-charge",
		date:          orderDate,
		total:         50.00,
		items:         []providers.OrderItem{&mockItem{name: "Item", price: 50.00}},
		bankCharges:   []float64{30.00, 20.00},
		nonBankAmount: 0,
	}
	monarchTxns := []*monarch.Transaction{
		{ID: "pending-1", Amount: -30.00, Date: toMonarchDate(orderDate), Pending: true},
		{ID: "pending-2", Amount: -20.00, Date: toMonarchDate(orderDate), Pending: true},
	}
	splitter := &mockSplitter{
		categoryID: "household",
		notes:      "Household Supplies:\n- Item $50.00",
	}
	monarchClient := &mockMonarch{}
	handler := NewAmazonHandler(
		matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}),
		&mockConsolidator{},
		splitter,
		monarchClient,
		nil,
	)

	usedTxnIDs := make(map[string]bool)
	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		monarchTxns,
		usedTxnIDs,
		nil,
		nil,
		false,
	)

	require.NoError(t, err)
	assert.True(t, result.Skipped)
	assert.Equal(t, SkipReasonAwaitingPosting, result.SkipReason)
	assert.Empty(t, usedTxnIDs, "pending multi-charge order must not claim transactions")
	assert.Nil(t, splitter.lastOrder, "pending feed rows must not be consolidated or categorized")
	assert.False(t, monarchClient.updateCalled)
	assert.False(t, monarchClient.updateSplitsCalled)
}

func TestAmazonHandler_ProcessOrder_DryRun(t *testing.T) {
	order := &mockAmazonOrder{
		id:            "test-dry-run",
		date:          time.Now(),
		total:         100.00,
		items:         []providers.OrderItem{&mockItem{name: "Item", price: 100.00}},
		bankCharges:   []float64{100.00},
		nonBankAmount: 0,
	}

	monarchTxns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -100.00, Date: toMonarchDate(time.Now())},
	}

	splitter := &mockSplitter{
		splits: []*monarch.TransactionSplit{
			{Amount: 100.00, CategoryID: "cat-1"},
		},
	}

	monarchClient := &mockMonarch{}

	matcherCfg := matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}
	handler := NewAmazonHandler(
		matcher.NewMatcher(matcherCfg),
		nil,
		splitter,
		monarchClient,
		nil,
	)

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		monarchTxns,
		make(map[string]bool),
		nil, nil,
		true, // dryRun = true
	)

	require.NoError(t, err)
	assert.True(t, result.Processed)
	assert.False(t, monarchClient.updateSplitsCalled, "Should not call Monarch API in dry-run")
}

func TestAmazonHandler_ProcessOrder_SingleCategory(t *testing.T) {
	order := &mockAmazonOrder{
		id:            "test-single-category",
		date:          time.Now(),
		total:         50.00,
		items:         []providers.OrderItem{&mockItem{name: "Toy", price: 50.00}},
		bankCharges:   []float64{50.00},
		nonBankAmount: 0,
	}

	monarchTxns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -50.00, Date: toMonarchDate(time.Now())},
	}

	splitter := &mockSplitter{
		splits:     nil, // nil means single category
		categoryID: "toys-category",
		notes:      "Toy",
	}

	monarchClient := &mockMonarch{}

	matcherCfg := matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}
	handler := NewAmazonHandler(
		matcher.NewMatcher(matcherCfg),
		nil,
		splitter,
		monarchClient,
		nil,
	)

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		monarchTxns,
		make(map[string]bool),
		nil, nil,
		false,
	)

	require.NoError(t, err)
	assert.True(t, result.Processed)
	assert.True(t, monarchClient.updateCalled, "Should update transaction category")
	assert.False(t, monarchClient.updateSplitsCalled, "Should not create splits for single category")
}

func TestAmazonHandler_ProcessOrder_WithGiftCard(t *testing.T) {
	// Order total $150, paid with $50 gift card + $100 bank charge
	order := &mockAmazonOrder{
		id:            "test-gift-card",
		date:          time.Now(),
		total:         150.00,
		items:         []providers.OrderItem{&mockItem{name: "Item", price: 150.00}},
		bankCharges:   []float64{100.00},
		nonBankAmount: 50.00, // Gift card
	}

	monarchTxns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -100.00, Date: toMonarchDate(time.Now())},
	}

	splitter := &mockSplitter{
		splits: []*monarch.TransactionSplit{
			{Amount: 100.00, CategoryID: "cat-1"},
		},
	}

	monarchClient := &mockMonarch{}

	matcherCfg := matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}
	handler := NewAmazonHandler(
		matcher.NewMatcher(matcherCfg),
		nil,
		splitter,
		monarchClient,
		nil,
	)

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		monarchTxns,
		make(map[string]bool),
		nil, nil,
		false,
	)

	require.NoError(t, err)
	if result.Skipped {
		t.Fatalf("Order was skipped: %s", result.SkipReason)
	}
	assert.True(t, result.Processed)
	require.NotNil(t, result.Allocations, "Allocations should not be nil")
	// Allocation should be based on bank charges ($100), not order total ($150)
	assert.InDelta(t, 100.00, result.Allocations.TotalAllocated, 0.01)
}

func TestAmazonHandler_ProcessOrder_FullyGiftCardOrder(t *testing.T) {
	// Reproduces order 112-4444156-8489869:
	// Order paid entirely with gift cards/points — no bank transaction exists in Monarch.
	// Handler must skip (not error) so the sync continues.
	order := &mockAmazonOrder{
		id:             "112-4444156-8489869",
		date:           time.Now(),
		total:          50.00,
		items:          []providers.OrderItem{&mockItem{name: "Item", price: 50.00}},
		bankChargesErr: amazonprovider.ErrGiftCardOrder,
	}

	handler := NewAmazonHandler(nil, nil, nil, nil, nil)

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		nil,
		make(map[string]bool),
		nil, nil,
		false,
	)

	require.NoError(t, err)
	assert.True(t, result.Skipped)
	assert.Contains(t, result.SkipReason, "gift card")
}

func TestAmazonHandler_ProcessRefundCategorizesUniqueTemporaryCredit(t *testing.T) {
	issuedAt := time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC)
	refund := amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
		OrderID:        "112-1111111-2222222",
		RMAID:          "D8ExampleRRMA",
		RefundAmount:   11.36,
		HasRefundTotal: true,
		RefundIssuedAt: &issuedAt,
		Items:          []amazonprovider.ReturnedItem{{ASIN: "B0EXAMPLE1", Name: "Insulated Sporty Cup", Price: 10.72}},
	})
	temporary := &monarch.TransactionCategory{ID: "temp-amazon", Name: "[TEMP]  Amazon  "}
	alreadyCategorized := &monarch.TransactionCategory{ID: "kid-needs", Name: "Kid Needs"}
	transactions := []*monarch.Transaction{
		{ID: "target", Amount: 11.36, Date: toMonarchDate(issuedAt), Category: temporary},
		{ID: "do-not-overwrite", Amount: 11.36, Date: toMonarchDate(issuedAt), Category: alreadyCategorized},
	}
	splitter := &mockSplitter{categoryID: "kid-needs", notes: "Kid Needs:\n- Insulated Sporty Cup $11.36"}
	monarchClient := &mockMonarch{}
	handler := NewAmazonHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), nil, splitter, monarchClient, nil)
	used := map[string]bool{}

	result, err := handler.ProcessRefund(context.Background(), refund, transactions, used, nil, nil, false)

	require.NoError(t, err)
	assert.True(t, result.Processed)
	assert.Equal(t, "target", result.Transaction.ID)
	assert.True(t, used["target"])
	assert.Equal(t, "target", monarchClient.updatedID)
	require.NotNil(t, monarchClient.updatedParams)
	require.NotNil(t, monarchClient.updatedParams.CategoryID)
	assert.Equal(t, "kid-needs", *monarchClient.updatedParams.CategoryID)
	require.NotNil(t, splitter.lastOrder)
	assert.Equal(t, "Insulated Sporty Cup", splitter.lastOrder.GetItems()[0].GetName())
	assert.Equal(t, 11.36, splitter.lastOrder.GetItems()[0].GetPrice())
}

func TestAmazonHandler_ProcessRefundMatchesCardPortionOfSplitTenderRefund(t *testing.T) {
	issuedAt := time.Date(2026, time.October, 3, 0, 0, 0, 0, time.UTC)
	refund := amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
		OrderID:        "112-1111111-2222222",
		RMAID:          "DsplitRRMA",
		RefundAmount:   42.39,
		HasRefundTotal: true,
		RefundIssuedAt: &issuedAt,
		Items:          []amazonprovider.ReturnedItem{{ASIN: "B0EXAMPLE1", Name: "Tumbler", Price: 39.99}},
		RefundTenders: []amazonprovider.RefundTender{
			{Date: issuedAt, Amount: 31.24, Last4: "4242", Description: "Prime Visa ****4242"},
			{Date: issuedAt, Amount: 11.15, Description: "Amazon Visa points"},
		},
	})
	temporary := &monarch.TransactionCategory{ID: "temp-amazon", Name: "[TEMP] Amazon"}
	transactions := []*monarch.Transaction{
		{ID: "card-credit", Amount: 31.24, Date: toMonarchDate(issuedAt), Category: temporary},
		{ID: "other-credit", Amount: 87.68, Date: toMonarchDate(issuedAt), Category: temporary},
	}
	splitter := &mockSplitter{categoryID: "home", notes: "Home Spending:\n- Tumbler $31.24"}
	monarchClient := &mockMonarch{}
	handler := NewAmazonHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), nil, splitter, monarchClient, nil)

	result, err := handler.ProcessRefund(context.Background(), refund, transactions, map[string]bool{}, nil, nil, false)

	require.NoError(t, err)
	require.True(t, result.Processed, result.SkipReason)
	assert.Equal(t, "card-credit", result.Transaction.ID)
	assert.Equal(t, "card-credit", monarchClient.updatedID)
	require.NotNil(t, splitter.lastOrder)
	assert.InDelta(t, 31.24, splitter.lastOrder.GetItems()[0].GetPrice(), 0.001)
}

func TestAmazonHandler_ProcessRefundSkipsRefundWithNoBankCredit(t *testing.T) {
	issuedAt := time.Date(2026, time.October, 3, 0, 0, 0, 0, time.UTC)
	refund := amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
		OrderID:        "112-1111111-2222222",
		RMAID:          "DpointsRRMA",
		RefundAmount:   11.15,
		HasRefundTotal: true,
		RefundIssuedAt: &issuedAt,
		Items:          []amazonprovider.ReturnedItem{{ASIN: "B0EXAMPLE1", Name: "Tumbler", Price: 11.15}},
		RefundTenders:  []amazonprovider.RefundTender{{Date: issuedAt, Amount: 11.15, Description: "Amazon Visa points"}},
	})
	temporary := &monarch.TransactionCategory{ID: "temp-amazon", Name: "[TEMP] Amazon"}
	transactions := []*monarch.Transaction{{ID: "unrelated", Amount: 11.15, Date: toMonarchDate(issuedAt), Category: temporary}}
	monarchClient := &mockMonarch{}
	handler := NewAmazonHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), nil, &mockSplitter{}, monarchClient, nil)

	result, err := handler.ProcessRefund(context.Background(), refund, transactions, map[string]bool{}, nil, nil, false)

	require.NoError(t, err)
	assert.True(t, result.Skipped)
	assert.Contains(t, result.SkipReason, "no bank credit")
	assert.False(t, monarchClient.updateCalled)
}

func TestAmazonHandler_ProcessRefundGroupUsesCardPortion(t *testing.T) {
	issuedAt := time.Date(2026, time.October, 3, 0, 0, 0, 0, time.UTC)
	record := func(rma string, total float64) *amazonprovider.RefundOrder {
		return amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
			OrderID: "order-" + rma, RMAID: rma, RefundAmount: total, HasRefundTotal: true, RefundIssuedAt: &issuedAt,
			Items: []amazonprovider.ReturnedItem{{ASIN: "B0" + rma, Name: "Cup " + rma, Price: 14.41}},
			RefundTenders: []amazonprovider.RefundTender{
				{Date: issuedAt, Amount: 14.41, Last4: "4242"},
				{Date: issuedAt, Amount: total - 14.41},
			},
		})
	}
	temporary := &monarch.TransactionCategory{ID: "temp-amazon", Name: "[TEMP] Amazon"}
	transactions := []*monarch.Transaction{
		{ID: "refund-1", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: temporary},
		{ID: "refund-2", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: temporary},
	}
	monarchClient := &mockMonarch{}
	splitter := &mockSplitter{categoryID: "kid-needs", notes: "Kid Needs:\n- Cup"}
	handler := NewAmazonHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), nil, splitter, monarchClient, nil)

	// Different Return Center totals, identical card credits.
	results, skipReason, err := handler.ProcessRefundGroup(context.Background(), []*amazonprovider.RefundOrder{record("A", 16.41), record("B", 19.41)}, transactions, map[string]bool{}, nil, nil, false)

	require.NoError(t, err)
	assert.Empty(t, skipReason)
	require.Len(t, results, 2)
	assert.Contains(t, results[0].MonarchNotes, "$14.41")
}

func TestAmazonHandler_ProcessRefundSkipsIndistinguishableCredits(t *testing.T) {
	issuedAt := time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC)
	refund := amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
		OrderID:        "112-1111111-2222222",
		RMAID:          "DfExampleRRMA",
		RefundAmount:   14.41,
		HasRefundTotal: true,
		RefundIssuedAt: &issuedAt,
		Items:          []amazonprovider.ReturnedItem{{ASIN: "B0EXAMPLE2", Name: "Kids Cup", Price: 13.59}},
	})
	temporary := &monarch.TransactionCategory{ID: "temp-amazon", Name: "[TEMP] Amazon"}
	transactions := []*monarch.Transaction{
		{ID: "refund-1", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: temporary},
		{ID: "refund-2", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: temporary},
	}
	monarchClient := &mockMonarch{}
	handler := NewAmazonHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), nil, &mockSplitter{}, monarchClient, nil)

	result, err := handler.ProcessRefund(context.Background(), refund, transactions, map[string]bool{}, nil, nil, false)

	require.NoError(t, err)
	assert.True(t, result.Skipped)
	assert.Contains(t, result.SkipReason, "ambiguous")
	assert.False(t, monarchClient.updateCalled)
}

func TestAmazonHandler_ProcessRefundSkipsMultipleItemsWithoutAllocation(t *testing.T) {
	issuedAt := time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC)
	refund := amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
		OrderID:        "112-1111111-2222222",
		RMAID:          "DmultiRRMA",
		RefundAmount:   30.00,
		HasRefundTotal: true,
		RefundIssuedAt: &issuedAt,
		Items: []amazonprovider.ReturnedItem{
			{ASIN: "B0EXAMPLE1", Name: "Item one", Price: 10},
			{ASIN: "B0EXAMPLE2", Name: "Item two", Price: 15},
		},
	})
	handler := NewAmazonHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), nil, &mockSplitter{}, &mockMonarch{}, nil)

	result, err := handler.ProcessRefund(context.Background(), refund, nil, map[string]bool{}, nil, nil, false)

	require.NoError(t, err)
	assert.True(t, result.Skipped)
	assert.Contains(t, result.SkipReason, "multiple returned items")
}

func TestAmazonHandler_ProcessRefundValidatesAuthoritativeFields(t *testing.T) {
	issuedAt := time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		refund *amazonprovider.RefundOrder
		reason string
	}{
		{name: "missing record", reason: "missing Amazon refund record"},
		{name: "missing total", refund: amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{RefundIssuedAt: &issuedAt, RMAID: "DtotalRRMA", Items: []amazonprovider.ReturnedItem{{Name: "item"}}}), reason: "refund total"},
		{name: "missing issued date", refund: amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{HasRefundTotal: true, RefundAmount: 9.99, RMAID: "DdateRRMA", Items: []amazonprovider.ReturnedItem{{Name: "item"}}}), reason: "refund-issued date"},
		{name: "missing RMA", refund: amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{HasRefundTotal: true, RefundAmount: 9.99, RefundIssuedAt: &issuedAt, Items: []amazonprovider.ReturnedItem{{Name: "item"}}}), reason: "RMA ID"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler := NewAmazonHandler(nil, nil, nil, nil, nil)
			result, err := handler.ProcessRefund(context.Background(), test.refund, nil, map[string]bool{}, nil, nil, false)
			require.NoError(t, err)
			assert.True(t, result.Skipped)
			assert.Contains(t, result.SkipReason, test.reason)
		})
	}
}

func TestAmazonHandler_ProcessRefundHandlesNoMatchAndCategorizationFailures(t *testing.T) {
	issuedAt := time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC)
	refund := amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
		RMAID: "DsafeRRMA", RefundAmount: 9.99, HasRefundTotal: true, RefundIssuedAt: &issuedAt,
		Items: []amazonprovider.ReturnedItem{{ASIN: "B0SAFE", Name: "Safe item", Price: 9.99}},
	})
	transactionMatcher := matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5})

	t.Run("no matching temporary credit", func(t *testing.T) {
		handler := NewAmazonHandler(transactionMatcher, nil, &mockSplitter{}, &mockMonarch{}, nil)
		result, err := handler.ProcessRefund(context.Background(), refund, nil, map[string]bool{}, nil, nil, false)
		require.NoError(t, err)
		assert.True(t, result.Skipped)
		assert.Contains(t, result.SkipReason, "no unique temporary Amazon credit")
	})

	temporary := &monarch.TransactionCategory{ID: "temp-amazon", Name: "[TEMP] Amazon"}
	transactions := []*monarch.Transaction{{ID: "credit", Amount: 9.99, Date: toMonarchDate(issuedAt), Category: temporary}}
	t.Run("splitter error", func(t *testing.T) {
		unavailable := errors.New("categorizer unavailable")
		handler := NewAmazonHandler(transactionMatcher, nil, &mockSplitter{err: unavailable}, &mockMonarch{}, nil)
		result, err := handler.ProcessRefund(context.Background(), refund, transactions, map[string]bool{}, nil, nil, false)
		assert.Nil(t, result)
		require.ErrorIs(t, err, unavailable)
		assert.EqualError(t, err, "amazon refund categorizer unavailable")
	})

	t.Run("invalid category", func(t *testing.T) {
		handler := NewAmazonHandler(transactionMatcher, nil, &mockSplitter{}, &mockMonarch{}, nil)
		result, err := handler.ProcessRefund(context.Background(), refund, transactions, map[string]bool{}, nil, nil, false)
		require.NoError(t, err)
		assert.True(t, result.Skipped)
		assert.Contains(t, result.SkipReason, "valid Monarch category")
	})
}

func TestAmazonHandler_ProcessRefundUpdatesSplitsAndReportsWriteFailure(t *testing.T) {
	issuedAt := time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC)
	refund := amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
		RMAID: "DsplitRRMA", RefundAmount: 20, HasRefundTotal: true, RefundIssuedAt: &issuedAt,
		Items: []amazonprovider.ReturnedItem{{ASIN: "B0SPLIT", Name: "Split item", Price: 20}},
	})
	temporary := &monarch.TransactionCategory{ID: "temp-amazon", Name: "[TEMP] Amazon"}
	transactions := []*monarch.Transaction{{ID: "credit", Amount: 20, Date: toMonarchDate(issuedAt), Category: temporary}}
	monarchClient := &mockMonarch{updateSplitsErr: errors.New("write failed")}
	handler := NewAmazonHandler(
		matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), nil,
		&mockSplitter{splits: []*monarch.TransactionSplit{{Amount: 20}}}, monarchClient, nil,
	)

	result, err := handler.ProcessRefund(context.Background(), refund, transactions, map[string]bool{}, nil, nil, false)
	assert.Nil(t, result)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "split update")
	assert.True(t, monarchClient.updateSplitsCalled)
}

func TestAmazonHandler_ProcessRefundGroupCategorizesWhenCategoryIsInvariant(t *testing.T) {
	issuedAt := time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC)
	first := amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
		OrderID: "112-1111111-2222222", RMAID: "DfirstRRMA", RefundAmount: 14.41, HasRefundTotal: true, RefundIssuedAt: &issuedAt,
		Items: []amazonprovider.ReturnedItem{{ASIN: "B0CUPONE", Name: "Sesame Street Kids Cup", Price: 13.59}},
	})
	second := amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
		OrderID: "112-1111111-2222222", RMAID: "DsecondRRMA", RefundAmount: 14.41, HasRefundTotal: true, RefundIssuedAt: &issuedAt,
		Items: []amazonprovider.ReturnedItem{{ASIN: "B0CUPTWO", Name: "Disney Kids Cup", Price: 13.59}},
	})
	temporary := &monarch.TransactionCategory{ID: "temp-amazon", Name: "[TEMP]  Amazon  "}
	transactions := []*monarch.Transaction{
		{ID: "refund-1", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: temporary},
		{ID: "refund-2", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: temporary},
	}
	splitter := &mockSplitter{
		categoryIDByOrder: map[string]string{first.GetID(): "kid-needs", second.GetID(): "kid-needs"},
		notesByOrder: map[string]string{
			first.GetID():  "Kid Needs:\n- Sesame Street Kids Cup $14.41",
			second.GetID(): "Kid Needs:\n- Disney Kids Cup $14.41",
		},
	}
	monarchClient := &mockMonarch{}
	handler := NewAmazonHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), nil, splitter, monarchClient, nil)
	used := map[string]bool{}

	results, skipReason, err := handler.ProcessRefundGroup(context.Background(), []*amazonprovider.RefundOrder{first, second}, transactions, used, nil, nil, false)

	require.NoError(t, err)
	assert.Empty(t, skipReason)
	require.Len(t, results, 2)
	assert.ElementsMatch(t, []string{"refund-1", "refund-2"}, monarchClient.updatedIDs)
	assert.True(t, used["refund-1"])
	assert.True(t, used["refund-2"])
	for _, result := range results {
		assert.Equal(t, "kid-needs", result.CategoryID)
		assert.Contains(t, result.MonarchNotes, "2 indistinguishable Amazon refunds")
		assert.Contains(t, result.MonarchNotes, "Sesame Street Kids Cup")
		assert.Contains(t, result.MonarchNotes, "Disney Kids Cup")
	}
}

func TestAmazonHandler_ProcessRefundGroupSkipsDifferentCategories(t *testing.T) {
	issuedAt := time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC)
	first := amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
		OrderID: "112-1111111-2222222", RMAID: "DfirstRRMA", RefundAmount: 14.41, HasRefundTotal: true, RefundIssuedAt: &issuedAt,
		Items: []amazonprovider.ReturnedItem{{ASIN: "B0ITEMONE", Name: "Kids Cup", Price: 13.59}},
	})
	second := amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
		OrderID: "112-1111111-2222222", RMAID: "DsecondRRMA", RefundAmount: 14.41, HasRefundTotal: true, RefundIssuedAt: &issuedAt,
		Items: []amazonprovider.ReturnedItem{{ASIN: "B0ITEMTWO", Name: "USB Cable", Price: 13.59}},
	})
	temporary := &monarch.TransactionCategory{ID: "temp-amazon", Name: "[TEMP] Amazon"}
	transactions := []*monarch.Transaction{
		{ID: "refund-1", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: temporary},
		{ID: "refund-2", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: temporary},
	}
	splitter := &mockSplitter{
		categoryIDByOrder: map[string]string{first.GetID(): "kid-needs", second.GetID(): "electronics"},
		notesByOrder:      map[string]string{first.GetID(): "Kid Needs:\n- Kids Cup", second.GetID(): "Electronics:\n- USB Cable"},
	}
	monarchClient := &mockMonarch{}
	handler := NewAmazonHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), nil, splitter, monarchClient, nil)

	results, skipReason, err := handler.ProcessRefundGroup(context.Background(), []*amazonprovider.RefundOrder{first, second}, transactions, map[string]bool{}, nil, nil, false)

	require.NoError(t, err)
	assert.Nil(t, results)
	assert.Contains(t, skipReason, "different categories")
	assert.False(t, monarchClient.updateCalled)
}

func TestAmazonHandler_ProcessRefundGroupValidatesAuthoritativeGrouping(t *testing.T) {
	issuedAt := time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC)
	nextDay := issuedAt.AddDate(0, 0, 1)
	valid := func(rma string, amount float64, date *time.Time) *amazonprovider.RefundOrder {
		return amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
			RMAID: rma, RefundAmount: amount, HasRefundTotal: true, RefundIssuedAt: date,
			Items: []amazonprovider.ReturnedItem{{ASIN: "B0VALID", Name: "Valid item", Price: amount}},
		})
	}
	tests := []struct {
		name    string
		refunds []*amazonprovider.RefundOrder
		reason  string
	}{
		{name: "too few records", refunds: []*amazonprovider.RefundOrder{valid("DoneRRMA", 14.41, &issuedAt)}, reason: "at least two"},
		{name: "missing issued date", refunds: []*amazonprovider.RefundOrder{valid("DoneRRMA", 14.41, nil), valid("DtwoRRMA", 14.41, &issuedAt)}, reason: "refund-issued date"},
		{name: "missing record", refunds: []*amazonprovider.RefundOrder{valid("DoneRRMA", 14.41, &issuedAt), nil}, reason: "missing Amazon refund record"},
		{name: "incomplete detail", refunds: []*amazonprovider.RefundOrder{valid("DoneRRMA", 14.41, &issuedAt), amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{RefundAmount: 14.41, RefundIssuedAt: &issuedAt})}, reason: "authoritative single-item detail"},
		{name: "different amount", refunds: []*amazonprovider.RefundOrder{valid("DoneRRMA", 14.41, &issuedAt), valid("DtwoRRMA", 14.42, &issuedAt)}, reason: "one amount and issued date"},
		{name: "different date", refunds: []*amazonprovider.RefundOrder{valid("DoneRRMA", 14.41, &issuedAt), valid("DtwoRRMA", 14.41, &nextDay)}, reason: "one amount and issued date"},
	}

	handler := NewAmazonHandler(nil, nil, nil, nil, nil)
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			results, reason, err := handler.ProcessRefundGroup(context.Background(), test.refunds, nil, map[string]bool{}, nil, nil, true)
			require.NoError(t, err)
			assert.Nil(t, results)
			assert.Contains(t, reason, test.reason)
		})
	}
}

func TestEligibleAmazonRefundTransactionsRejectsUnsafeCredits(t *testing.T) {
	temporary := &monarch.TransactionCategory{ID: "temp", Name: " [TEMP]   Amazon "}
	other := &monarch.TransactionCategory{ID: "other", Name: "Income"}
	eligible := &monarch.Transaction{ID: "eligible", Amount: 10, Category: temporary}

	got := eligibleAmazonRefundTransactions([]*monarch.Transaction{
		nil,
		{ID: "pending", Amount: 10, Pending: true, Category: temporary},
		{ID: "debit", Amount: -10, Category: temporary},
		{ID: "split", Amount: 10, HasSplits: true, Category: temporary},
		{ID: "categorized", Amount: 10, Category: other},
		eligible,
	})

	assert.Equal(t, []*monarch.Transaction{eligible}, got)
}

func TestAllocatedItem(t *testing.T) {
	item := &allocatedItem{
		name:  "Test Item",
		price: 42.50,
		sku:   "B0ALLOC001",
	}

	assert.Equal(t, "Test Item", item.GetName())
	assert.Equal(t, 42.50, item.GetPrice())
	assert.Equal(t, 1.0, item.GetQuantity())
	assert.Equal(t, 42.50, item.GetUnitPrice())
	assert.Equal(t, "B0ALLOC001", item.GetSKU())
	assert.Empty(t, item.GetCategory())

	allocOrder := &allocatedAmazonOrder{
		allocations: []allocator.Allocation{
			{Name: "Test Item", AllocatedCost: 42.50},
		},
		baseItems: []providers.OrderItem{
			&mockItem{name: "Test Item", price: 40.00, sku: "B0BASE0001"},
		},
	}
	gotItems := allocOrder.GetItems()
	require.Len(t, gotItems, 1)
	assert.Equal(t, "B0BASE0001", gotItems[0].GetSKU())
}

type fixedCategorizer struct {
	result *categorizer.CategorizationResult
}

func (c *fixedCategorizer) CategorizeItems(context.Context, []categorizer.Item, []categorizer.Category) (*categorizer.CategorizationResult, error) {
	return c.result, nil
}

func TestAllocatedAmazonOrderSplitsDoNotAddTaxTwice(t *testing.T) {
	listPrices := []float64{32.99, 9.98, 13.49, 69.99, 14.99}
	baseItems := make([]providers.OrderItem, len(listPrices))
	allocationItems := make([]allocator.Item, len(listPrices))
	for i, price := range listPrices {
		name := []string{"item 1", "item 2", "item 3", "sheet set", "item 5"}[i]
		baseItems[i] = &mockItem{name: name, price: price}
		allocationItems[i] = allocator.Item{Name: name, ListPrice: price}
	}

	allocation, err := allocator.Allocate(allocationItems, 148.84)
	require.NoError(t, err)
	order := &mockAmazonOrder{
		id:       "amazon-tax-regression",
		total:    148.84,
		subtotal: 141.44,
		tax:      10.70,
		items:    baseItems,
	}
	allocatedOrder := &allocatedAmazonOrder{
		Order:       order,
		allocations: allocation.Allocations,
		baseItems:   baseItems,
	}
	categorizer := &fixedCategorizer{result: &categorizer.CategorizationResult{Categorizations: []categorizer.ItemCategorization{
		{ItemName: "item 1", CategoryID: "clothing", CategoryName: "Clothing"},
		{ItemName: "item 2", CategoryID: "clothing", CategoryName: "Clothing"},
		{ItemName: "item 3", CategoryID: "clothing", CategoryName: "Clothing"},
		{ItemName: "sheet set", CategoryID: "home", CategoryName: "Home & Garden"},
		{ItemName: "item 5", CategoryID: "clothing", CategoryName: "Clothing"},
	}}}
	realSplitter := splitter.NewSplitter(categorizer)

	res, err := realSplitter.SplitOrder(
		context.Background(),
		allocatedOrder,
		&monarch.Transaction{ID: "txn", Amount: -148.84},
		nil,
		nil,
	)
	require.NoError(t, err)
	splits := res.Splits
	require.Len(t, splits, 2)

	amountsByCategory := make(map[string]float64, len(splits))
	notesByCategory := make(map[string]string, len(splits))
	for _, split := range splits {
		amountsByCategory[split.CategoryID] = split.Amount
		notesByCategory[split.CategoryID] = split.Notes
	}
	assert.Equal(t, -73.65, amountsByCategory["home"])
	assert.Equal(t, -75.19, amountsByCategory["clothing"])
	assert.Equal(t, -148.84, amountsByCategory["home"]+amountsByCategory["clothing"])
	assert.Contains(t, notesByCategory["home"], "$73.65")
}

// Regression: a $58.11 order whose mattress pad was exchanged. Amazon lists
// the replacement order's $34.42 charge under the original order too. The
// replacement order had already claimed that charge, so Monarch-side discovery
// had to find the $58.11 on its own, but it only searched the first 20 of the
// account's Amazon charges (newest first).
func TestAmazonHandler_ProcessOrder_ExchangeReplacementChargeListedUnderOriginal(t *testing.T) {
	orderDate := time.Date(2026, 9, 13, 0, 0, 0, 0, time.UTC)
	order := &mockAmazonOrder{
		id:       "112-1111111-1111111",
		date:     orderDate,
		total:    58.11,
		subtotal: 53.93,
		tax:      4.18,
		items: []providers.OrderItem{
			&mockItem{name: "Shower Curtain Rod", price: 21.99},
			&mockItem{name: "Twin Mattress Pad", price: 31.94},
		},
		bankCharges: []float64{34.42, 58.11},
	}
	var monarchTxns []*monarch.Transaction
	for i := 0; i < 30; i++ {
		monarchTxns = append(monarchTxns, &monarch.Transaction{
			ID: fmt.Sprintf("newer-%d", i), Amount: -12.00 - float64(i), Date: toMonarchDate(orderDate.AddDate(0, 0, 9-i%9)),
		})
	}
	monarchTxns = append(monarchTxns,
		&monarch.Transaction{ID: "replacement-charge", Amount: -34.42, Date: toMonarchDate(orderDate.AddDate(0, 0, 2))},
		&monarch.Transaction{ID: "pad-refund", Amount: 34.42, Date: toMonarchDate(orderDate.AddDate(0, 0, 1))},
		&monarch.Transaction{ID: "own-charge", Amount: -58.11, Date: toMonarchDate(orderDate)},
	)
	monarchClient := &mockMonarch{}
	handler := NewAmazonHandler(
		matcher.NewMatcher(matcher.DefaultConfig()),
		&mockConsolidator{}, &mockSplitter{categoryID: "home", notes: "Home & Garden"}, monarchClient, nil,
	)
	usedTxnIDs := map[string]bool{"replacement-charge": true}

	result, err := handler.ProcessOrder(context.Background(), order, monarchTxns, usedTxnIDs, nil, nil, false)

	require.NoError(t, err)
	require.True(t, result.Processed, "skip reason: %s", result.SkipReason)
	assert.Equal(t, []string{"own-charge"}, monarchClient.updatedIDs)
	assert.InDelta(t, 58.11, result.Allocations.TotalAllocated, 0.001)
}

// Regression: order 112-8585165-6989818 was dated Nov 5 but its second
// shipment was charged (and posted) Nov 11 — 6 days later. The handler must
// match each charge using the charge date Amazon reports.
func TestAmazonHandler_ProcessOrder_LateShipmentChargeMatchesByChargeDate(t *testing.T) {
	orderDate := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	order := &mockAmazonOrder{
		id:          "112-8585165-6989818",
		date:        orderDate,
		total:       492.65,
		items:       []providers.OrderItem{&mockItem{name: "Lamp", price: 200}, &mockItem{name: "Blanket", price: 292.65}},
		bankCharges: []float64{198.19, 294.46},
		chargeDates: []time.Time{orderDate.AddDate(0, 0, 6), orderDate.AddDate(0, 0, 1)},
	}
	late := &monarch.Transaction{ID: "late", Amount: -198.19, Date: toMonarchDate(orderDate.AddDate(0, 0, 6))}
	early := &monarch.Transaction{ID: "early", Amount: -294.46, Date: toMonarchDate(orderDate)}
	consolidated := &monarch.Transaction{ID: "early", Amount: -492.65, Date: toMonarchDate(orderDate)}
	handler := NewAmazonHandler(
		matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}),
		&mockConsolidator{result: &ConsolidationResult{ConsolidatedTransaction: consolidated}},
		&mockSplitter{}, &mockMonarch{}, nil,
	)
	usedTxnIDs := make(map[string]bool)

	result, err := handler.ProcessOrder(context.Background(), order, []*monarch.Transaction{late, early}, usedTxnIDs, nil, nil, true)

	require.NoError(t, err)
	assert.False(t, result.Skipped, "skip reason: %s", result.SkipReason)
	assert.True(t, usedTxnIDs["late"])
	assert.True(t, usedTxnIDs["early"])
}

// Regression: single-charge Amazon orders that ship more than 5 days after the
// order date must also match using Amazon's reported charge date.
func TestAmazonHandler_ProcessOrder_SingleChargeLateShipmentMatchesByChargeDate(t *testing.T) {
	orderDate := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	chargeDate := orderDate.AddDate(0, 0, 7)
	order := &mockAmazonOrder{
		id:          "112-SINGLE-LATE",
		date:        orderDate,
		total:       45.00,
		subtotal:    42.45,
		tax:         2.55,
		items:       []providers.OrderItem{&mockItem{name: "Toy Set", price: 42.45}},
		bankCharges: []float64{45.00},
		chargeDates: []time.Time{chargeDate},
	}
	lateTxn := &monarch.Transaction{ID: "single-late", Amount: -45.00, Date: toMonarchDate(chargeDate)}
	monarchClient := &mockMonarch{}
	handler := NewAmazonHandler(
		matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}),
		&mockConsolidator{},
		&mockSplitter{categoryID: "toys", notes: "Toys:\n- Toy Set $45.00"},
		monarchClient,
		nil,
	)
	usedTxnIDs := make(map[string]bool)

	result, err := handler.ProcessOrder(context.Background(), order, []*monarch.Transaction{lateTxn}, usedTxnIDs, nil, nil, false)

	require.NoError(t, err)
	assert.True(t, result.Processed, "skip reason: %s", result.SkipReason)
	assert.Equal(t, []string{"single-late"}, monarchClient.updatedIDs)
	assert.True(t, usedTxnIDs["single-late"])

	// When no transaction falls near either orderDate or chargeDate, skip cleanly.
	unmatched, err := handler.ProcessOrder(
		context.Background(),
		order,
		[]*monarch.Transaction{{ID: "too-far", Amount: -45.00, Date: toMonarchDate(chargeDate.AddDate(0, 0, 10))}},
		make(map[string]bool),
		nil, nil, false,
	)
	require.NoError(t, err)
	assert.True(t, unmatched.Skipped)
	assert.Equal(t, "no matching transaction found", unmatched.SkipReason)

	// One-cent tolerance on the dated single-charge path ($1.00 vs -$0.99 has
	// float64 diff 0.010000000000000009, which must still pass).
	pennyOrder := &mockAmazonOrder{
		id:          "112-SINGLE-PENNY",
		date:        orderDate,
		total:       1.00,
		subtotal:    1.00,
		items:       []providers.OrderItem{&mockItem{name: "Sticker", price: 1.00}},
		bankCharges: []float64{1.00},
		chargeDates: []time.Time{orderDate},
	}
	pennyMonarch := &mockMonarch{}
	pennyHandler := NewAmazonHandler(
		matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}),
		&mockConsolidator{},
		&mockSplitter{categoryID: "toys", notes: "Toys:\n- Sticker $1.00"},
		pennyMonarch,
		nil,
	)
	pennyRes, err := pennyHandler.ProcessOrder(
		context.Background(),
		pennyOrder,
		[]*monarch.Transaction{{ID: "penny-tx", Amount: -0.99, Date: toMonarchDate(orderDate)}},
		make(map[string]bool),
		nil, nil, false,
	)
	require.NoError(t, err)
	assert.True(t, pennyRes.Processed, "skip reason: %s", pennyRes.SkipReason)
	assert.Equal(t, []string{"penny-tx"}, pennyMonarch.updatedIDs)
}

// Regression: order 112-9102277-9319441 ($209.79 total) had $132.43 + $38.15
// charged with $39.21 unshipped. Undercharge Monarch discovery must require ALL
// reported charges instead of dropping $38.15 and stealing $61.46 + $15.89 from
// unrelated orders to hit $209.78.
func TestAmazonHandler_ProcessOrder_UnderchargeDiscoveryRequiresAllReportedCharges(t *testing.T) {
	orderDate := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	order := &mockAmazonOrder{
		id:          "112-9102277-9319441",
		date:        orderDate,
		total:       209.79,
		subtotal:    201.91,
		tax:         11.88,
		items:       []providers.OrderItem{&mockItem{name: "Unicorn Toys", price: 201.91}},
		bankCharges: []float64{38.15, 132.43},
	}
	monarchTxns := []*monarch.Transaction{
		{ID: "own-1", Amount: -132.43, Date: toMonarchDate(orderDate.AddDate(0, 0, 1))},
		{ID: "own-2", Amount: -38.15, Date: toMonarchDate(orderDate.AddDate(0, 0, 4))},
		{ID: "other-1", Amount: -61.46, Date: toMonarchDate(orderDate.AddDate(0, 0, 4))},
		{ID: "other-2", Amount: -15.89, Date: toMonarchDate(orderDate.AddDate(0, 0, 5))},
	}
	monarchClient := &mockMonarch{}
	handler := NewAmazonHandler(
		matcher.NewMatcher(matcher.DefaultConfig()),
		&mockConsolidator{},
		&mockSplitter{categoryID: "toys", notes: "Toys"},
		monarchClient,
		nil,
	)
	usedTxnIDs := make(map[string]bool)

	result, err := handler.ProcessOrder(context.Background(), order, monarchTxns, usedTxnIDs, nil, nil, false)

	require.NoError(t, err)
	assert.True(t, result.Skipped)
	assert.Equal(t, "only $170.58 of $209.79 billed; $39.21 remaining", result.SkipReason)
	assert.Empty(t, usedTxnIDs)
	assert.False(t, monarchClient.updateCalled)
}

type testCapturingLogHandler struct {
	records []slog.Record
}

func (h *testCapturingLogHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }
func (h *testCapturingLogHandler) Handle(_ context.Context, r slog.Record) error {
	h.records = append(h.records, r.Clone())
	return nil
}
func (h *testCapturingLogHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *testCapturingLogHandler) WithGroup(_ string) slog.Handler      { return h }

func TestAmazonHandler_UnmatchedAndDiscoveryMissLogAtInfoNotWarn(t *testing.T) {
	orderDate := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name        string
		total       float64
		bankCharges []float64
	}{
		{name: "single charge no match", total: 42.00, bankCharges: []float64{42.00}},
		{name: "multi charge zero matches", total: 50.00, bankCharges: []float64{20.00, 30.00}},
		{name: "undercharge discovery miss", total: 209.79, bankCharges: []float64{132.43, 38.15}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logs := &testCapturingLogHandler{}
			handler := NewAmazonHandler(
				matcher.NewMatcher(matcher.DefaultConfig()),
				&mockConsolidator{},
				&mockSplitter{},
				&mockMonarch{},
				slog.New(logs),
			)
			order := &mockAmazonOrder{
				id:          "112-LOG-LEVEL",
				date:        orderDate,
				total:       tc.total,
				items:       []providers.OrderItem{&mockItem{name: "Item", price: tc.total}},
				bankCharges: tc.bankCharges,
			}

			res, err := handler.ProcessOrder(context.Background(), order, nil, make(map[string]bool), nil, nil, false)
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
			assert.Equal(t, 0, warnCount, "unmatched Amazon order should not emit WARN logs")
			assert.GreaterOrEqual(t, infoCount, 1, "unmatched Amazon order should still emit INFO diagnostics")
		})
	}

	t.Run("overcharge discovery miss preserves WARN with discovery_error", func(t *testing.T) {
		logs := &testCapturingLogHandler{}
		handler := NewAmazonHandler(
			matcher.NewMatcher(matcher.DefaultConfig()),
			&mockConsolidator{},
			&mockSplitter{},
			&mockMonarch{},
			slog.New(logs),
		)
		order := &mockAmazonOrder{
			id:          "112-OVERCHARGE-WARN",
			date:        orderDate,
			total:       55.31,
			items:       []providers.OrderItem{&mockItem{name: "Item", price: 55.31}},
			bankCharges: []float64{59.36},
		}

		res, err := handler.ProcessOrder(context.Background(), order, nil, make(map[string]bool), nil, nil, false)
		require.NoError(t, err)
		assert.True(t, res.Skipped)

		var warnCount int
		var sawDiscoveryError bool
		for _, r := range logs.records {
			if r.Level == slog.LevelWarn {
				warnCount++
				r.Attrs(func(a slog.Attr) bool {
					if a.Key == "discovery_error" && a.Value.String() != "" {
						sawDiscoveryError = true
					}
					return true
				})
			}
		}
		assert.Equal(t, 1, warnCount, "unexpected overcharge discovery miss should preserve WARN log")
		assert.True(t, sawDiscoveryError, "WARN log should include discovery_error detail")
	})
}

// Regression: when an order has nonBankAmount > 0, GetNonBankAmount lumps
// genuine payment reductions (gift cards/points) with non-reducing entries
// (promotional credits/rewards). While card charges are incomplete, subset
// discovery must skip instead of guessing between orderTotal-nonBankAmount and
// orderTotal (which could consolidate an unrelated debit when the real second
// charge has not posted yet). Once Amazon reports all card charges, normal
// matching + consolidation must pass the matched bank total to ConsolidateTransactions.
func TestAmazonHandler_ProcessOrder_DiscoveryRespectsNonBankAmount(t *testing.T) {
	orderDate := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)

	t.Run("skips discovery when nonBankAmount > 0 and second charge is missing", func(t *testing.T) {
		// $120 order with a non-reducing $20 promo entry and $60 charged so far;
		// the real second $60 charge is missing, while an unrelated $40 debit exists.
		order := &mockAmazonOrder{
			id:            "112-NONBANK-MISSING-SECOND",
			date:          orderDate,
			total:         120.00,
			subtotal:      113.21,
			tax:           6.79,
			items:         []providers.OrderItem{&mockItem{name: "Item A", price: 60.00}, &mockItem{name: "Item B", price: 53.21}},
			bankCharges:   []float64{60.00},
			nonBankAmount: 20.00,
		}
		monarchTxns := []*monarch.Transaction{
			{ID: "own-60", Amount: -60.00, Date: toMonarchDate(orderDate)},
			{ID: "unrelated-40", Amount: -40.00, Date: toMonarchDate(orderDate.AddDate(0, 0, 1))},
		}
		consolidator := &mockConsolidator{}
		monarchClient := &mockMonarch{}
		handler := NewAmazonHandler(
			matcher.NewMatcher(matcher.DefaultConfig()),
			consolidator,
			&mockSplitter{categoryID: "toys", notes: "Toys"},
			monarchClient,
			nil,
		)
		usedTxnIDs := make(map[string]bool)

		result, err := handler.ProcessOrder(context.Background(), order, monarchTxns, usedTxnIDs, nil, nil, false)

		require.NoError(t, err)
		assert.True(t, result.Skipped)
		assert.Equal(t, "only $60.00 of $100.00 billed; $40.00 remaining", result.SkipReason)
		assert.Empty(t, usedTxnIDs)
		assert.Nil(t, consolidator.lastOrder)
		assert.False(t, monarchClient.updateCalled)
	})

	t.Run("validated multi-charge gift card order passes bank total to consolidator", func(t *testing.T) {
		order := &mockAmazonOrder{
			id:            "112-POINTS-CONSOLIDATE",
			date:          orderDate,
			total:         120.00,
			subtotal:      113.21,
			tax:           6.79,
			items:         []providers.OrderItem{&mockItem{name: "Item A", price: 60.00}, &mockItem{name: "Item B", price: 53.21}},
			bankCharges:   []float64{60.00, 40.00},
			nonBankAmount: 20.00,
		}
		monarchTxns := []*monarch.Transaction{
			{ID: "own-1", Amount: -60.00, Date: toMonarchDate(orderDate)},
			{ID: "own-2", Amount: -40.00, Date: toMonarchDate(orderDate.AddDate(0, 0, 2))},
		}
		consolidated := &monarch.Transaction{ID: "own-1", Amount: -100.00, Date: toMonarchDate(orderDate)}
		consolidator := &mockConsolidator{result: &ConsolidationResult{ConsolidatedTransaction: consolidated}}
		handler := NewAmazonHandler(
			matcher.NewMatcher(matcher.DefaultConfig()),
			consolidator,
			&mockSplitter{categoryID: "toys", notes: "Toys"},
			&mockMonarch{},
			nil,
		)
		usedTxnIDs := make(map[string]bool)

		result, err := handler.ProcessOrder(context.Background(), order, monarchTxns, usedTxnIDs, nil, nil, false)

		require.NoError(t, err)
		assert.True(t, result.Processed, "skip reason: %s", result.SkipReason)
		assert.True(t, usedTxnIDs["own-1"])
		assert.True(t, usedTxnIDs["own-2"])
		require.NotNil(t, consolidator.lastOrder)
		assert.InDelta(t, 100.00, consolidator.lastOrder.GetTotal(), 0.001, "consolidator must receive bank total, not full order total")
		assert.InDelta(t, 100.00, result.Allocations.TotalAllocated, 0.001)
	})
}

// Regression: when Monarch-side discovery finds a subset containing a pending
// transaction, skipping must not leave those transactions claimed in usedTxnIDs.
func TestAmazonHandler_ProcessOrder_DiscoveredPendingDoesNotLeakUsedTxnIDs(t *testing.T) {
	orderDate := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	order := &mockAmazonOrder{
		id:          "112-DISCOVERED-PENDING",
		date:        orderDate,
		total:       209.79,
		items:       []providers.OrderItem{&mockItem{name: "Toys", price: 209.79}},
		bankCharges: []float64{38.15, 132.43},
	}
	monarchTxns := []*monarch.Transaction{
		{ID: "own-1", Amount: -132.43, Date: toMonarchDate(orderDate.AddDate(0, 0, 1))},
		{ID: "own-2", Amount: -38.15, Date: toMonarchDate(orderDate.AddDate(0, 0, 4))},
		{ID: "own-3-pending", Amount: -39.21, Date: toMonarchDate(orderDate.AddDate(0, 0, 6)), Pending: true},
	}
	handler := NewAmazonHandler(
		matcher.NewMatcher(matcher.DefaultConfig()),
		&mockConsolidator{},
		&mockSplitter{categoryID: "toys", notes: "Toys"},
		&mockMonarch{},
		nil,
	)
	usedTxnIDs := make(map[string]bool)

	result, err := handler.ProcessOrder(context.Background(), order, monarchTxns, usedTxnIDs, nil, nil, false)

	require.NoError(t, err)
	assert.True(t, result.Skipped)
	assert.Equal(t, SkipReasonAwaitingPosting, result.SkipReason)
	assert.Empty(t, usedTxnIDs, "pending discovered order must not claim transactions")
}

func TestAmazonHandler_LowConfidenceLLM_SetsNeedsReviewTrue(t *testing.T) {
	orderDate := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)

	t.Run("single category low-confidence LLM sets NeedsReview=true", func(t *testing.T) {
		order := &mockAmazonOrder{
			id:          "112-LOWCONF-SINGLE",
			date:        orderDate,
			total:       25.00,
			subtotal:    25.00,
			items:       []providers.OrderItem{&mockItem{name: "Mystery Gadget", price: 25.00}},
			bankCharges: []float64{25.00},
		}
		sp := &richTestSplitter{
			splitResult: &splitter.SplitResult{
				CategoryID:   "electronics",
				CategoryName: "Electronics",
				Notes:        "Electronics:\n- Mystery Gadget $25.00",
				Items:        []categorizer.Item{{Name: "Mystery Gadget", Price: 25.00, Quantity: 1}},
				Categorizations: []categorizer.ItemCategorization{{
					ItemName:     "Mystery Gadget",
					CategoryID:   "electronics",
					CategoryName: "Electronics",
					Confidence:   0.55,
					Source:       categorizer.SourceLLM,
				}},
			},
		}
		mc := &mockMonarch{}
		handler := NewAmazonHandler(matcher.NewMatcher(matcher.DefaultConfig()), &mockConsolidator{}, sp, mc, nil)

		res, err := handler.ProcessOrder(context.Background(), order, []*monarch.Transaction{
			{ID: "txn-low-1", Amount: -25.00, Date: toMonarchDate(orderDate)},
		}, make(map[string]bool), nil, nil, false)
		require.NoError(t, err)
		require.True(t, res.Processed)
		require.NotNil(t, mc.updatedParams)
		require.NotNil(t, mc.updatedParams.NeedsReview)
		assert.True(t, *mc.updatedParams.NeedsReview, "Low-confidence LLM item should flag NeedsReview=true")
	})

	t.Run("multi category low-confidence LLM sets NeedsReview=true on parent and split children", func(t *testing.T) {
		order := &mockAmazonOrder{
			id:          "112-LOWCONF-SPLIT",
			date:        orderDate,
			total:       45.00,
			subtotal:    45.00,
			items:       []providers.OrderItem{&mockItem{name: "Milk", price: 15.00}, &mockItem{name: "Mystery Gadget", price: 30.00}},
			bankCharges: []float64{45.00},
		}
		sp := &richTestSplitter{
			splitResult: &splitter.SplitResult{
				Splits: []*monarch.TransactionSplit{
					{CategoryID: "groceries", Amount: -15.00, Notes: "Groceries:\n- Milk $15.00"},
					{CategoryID: "electronics", Amount: -30.00, Notes: "Electronics:\n- Mystery Gadget $30.00"},
				},
				Items: []categorizer.Item{
					{Name: "Milk", Price: 15.00, Quantity: 1},
					{Name: "Mystery Gadget", Price: 30.00, Quantity: 1},
				},
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Milk", CategoryID: "groceries", CategoryName: "Groceries", Confidence: 1.0, Source: categorizer.SourceCache},
					{ItemName: "Mystery Gadget", CategoryID: "electronics", CategoryName: "Electronics", Confidence: 0.60, Source: categorizer.SourceLLM},
				},
			},
		}
		mc := &mockMonarch{
			splitsByTxnID: map[string][]*monarch.TransactionSplit{
				"txn-low-split": {
					{ID: "child-1", CategoryID: "groceries", Amount: -15.00},
					{ID: "child-2", CategoryID: "electronics", Amount: -30.00},
				},
			},
		}
		handler := NewAmazonHandler(matcher.NewMatcher(matcher.DefaultConfig()), &mockConsolidator{}, sp, mc, nil)

		res, err := handler.ProcessOrder(context.Background(), order, []*monarch.Transaction{
			{ID: "txn-low-split", Amount: -45.00, Date: toMonarchDate(orderDate)},
		}, make(map[string]bool), nil, nil, false)
		require.NoError(t, err)
		require.True(t, res.Processed)
		require.Equal(t, []string{"txn-low-split", "child-1", "child-2"}, mc.updatedIDs)
		for _, call := range mc.updateCalls {
			require.NotNil(t, call.params.NeedsReview)
			assert.True(t, *call.params.NeedsReview, "NeedsReview should be true on %s", call.id)
		}
	})
}

func TestAmazonHandler_RefundsAndRefundGroup_NeedsReviewAndSyncTag(t *testing.T) {
	issuedAt := time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC)

	t.Run("ProcessRefund low-confidence LLM sets NeedsReview=true and preserves existing tags", func(t *testing.T) {
		refund := amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
			OrderID:        "112-REFUND-1",
			RMAID:          "RMA-1",
			HasRefundTotal: true,
			RefundAmount:   25.00,
			RefundIssuedAt: &issuedAt,
			Items:          []amazonprovider.ReturnedItem{{Name: "Returned Gadget", ASIN: "B001"}},
		})
		sp := &richTestSplitter{
			splitResult: &splitter.SplitResult{
				CategoryID:   "electronics",
				CategoryName: "Electronics",
				Notes:        "Electronics:\n- Returned Gadget $25.00",
				Items:        []categorizer.Item{{Name: "Returned Gadget", Price: 25.00, Quantity: 1}},
				Categorizations: []categorizer.ItemCategorization{{
					ItemName: "Returned Gadget", CategoryID: "electronics", CategoryName: "Electronics",
					Confidence: 0.58, Source: categorizer.SourceLLM,
				}},
			},
		}
		mc := &mockMonarch{}
		handler := NewAmazonHandler(matcher.NewMatcher(matcher.DefaultConfig()), &mockConsolidator{}, sp, mc, nil)
		handler.SetSyncMetadata(SyncMetadataConfig{SyncTagID: "tag-itemized"})

		txns := []*monarch.Transaction{{
			ID:       "txn-ref-1",
			Amount:   25.00,
			Date:     toMonarchDate(issuedAt),
			Category: &monarch.TransactionCategory{ID: "temp", Name: "[TEMP] Amazon"},
			Tags:     []*monarch.Tag{{ID: "tag-return-watch"}},
		}}

		res, err := handler.ProcessRefund(context.Background(), refund, txns, make(map[string]bool), nil, nil, false)
		require.NoError(t, err)
		require.True(t, res.Processed)
		require.NotNil(t, mc.updatedParams)
		require.NotNil(t, mc.updatedParams.NeedsReview)
		assert.True(t, *mc.updatedParams.NeedsReview)
		assert.Equal(t, []string{"tag-return-watch", "tag-itemized"}, mc.tagsByTxnID["txn-ref-1"])
	})

	t.Run("ProcessRefundGroup propagates low-confidence NeedsReview=true and sync tag across group credits", func(t *testing.T) {
		r1 := amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
			OrderID: "112-GRP-1", RMAID: "RMA-G1", HasRefundTotal: true, RefundAmount: 19.99,
			RefundIssuedAt: &issuedAt, Items: []amazonprovider.ReturnedItem{{Name: "Item A", ASIN: "B01"}},
		})
		r2 := amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
			OrderID: "112-GRP-2", RMAID: "RMA-G2", HasRefundTotal: true, RefundAmount: 19.99,
			RefundIssuedAt: &issuedAt, Items: []amazonprovider.ReturnedItem{{Name: "Item B", ASIN: "B02"}},
		})
		sp := &richTestSplitter{
			splitResult: &splitter.SplitResult{
				CategoryID:   "clothing",
				CategoryName: "Clothing",
				Notes:        "Clothing:\n- Item $19.99",
				Items:        []categorizer.Item{{Name: "Item", Price: 19.99, Quantity: 1}},
				Categorizations: []categorizer.ItemCategorization{{
					ItemName: "Item", CategoryID: "clothing", CategoryName: "Clothing",
					Confidence: 0.62, Source: categorizer.SourceLLM,
				}},
			},
		}
		mc := &mockMonarch{}
		handler := NewAmazonHandler(matcher.NewMatcher(matcher.DefaultConfig()), &mockConsolidator{}, sp, mc, nil)
		handler.SetSyncMetadata(SyncMetadataConfig{SyncTagID: "tag-itemized"})

		txns := []*monarch.Transaction{
			{
				ID: "grp-tx-1", Amount: 19.99, Date: toMonarchDate(issuedAt),
				Category: &monarch.TransactionCategory{ID: "temp", Name: "[TEMP] Amazon"},
				Tags:     []*monarch.Tag{{ID: "tag-user"}},
			},
			{
				ID: "grp-tx-2", Amount: 19.99, Date: toMonarchDate(issuedAt),
				Category: &monarch.TransactionCategory{ID: "temp", Name: "[TEMP] Amazon"},
			},
		}

		results, skipReason, err := handler.ProcessRefundGroup(context.Background(), []*amazonprovider.RefundOrder{r1, r2}, txns, make(map[string]bool), nil, nil, false)
		require.NoError(t, err)
		assert.Empty(t, skipReason)
		require.Len(t, results, 2)
		require.Len(t, mc.updateCalls, 2)
		for _, call := range mc.updateCalls {
			require.NotNil(t, call.params.NeedsReview)
			assert.True(t, *call.params.NeedsReview)
		}
		assert.Equal(t, []string{"tag-user", "tag-itemized"}, mc.tagsByTxnID["grp-tx-1"])
		assert.Equal(t, []string{"tag-itemized"}, mc.tagsByTxnID["grp-tx-2"])
	})
}

func TestAmazonHandler_ProcessRefund_MultiCategorySplitMetadata(t *testing.T) {
	issuedAt := time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC)
	refund := amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
		OrderID:        "112-REFUND-SPLIT",
		RMAID:          "RMA-SPLIT",
		HasRefundTotal: true,
		RefundAmount:   40.00,
		RefundIssuedAt: &issuedAt,
		Items:          []amazonprovider.ReturnedItem{{Name: "Combo Pack", ASIN: "B999"}},
	})
	sp := &richTestSplitter{
		splitResult: &splitter.SplitResult{
			Splits: []*monarch.TransactionSplit{
				{CategoryID: "groc", Amount: 15.00},
				{CategoryID: "home", Amount: 25.00},
			},
			Items: []categorizer.Item{{Name: "Combo Pack", Price: 40.00, Quantity: 1}},
			Categorizations: []categorizer.ItemCategorization{{
				ItemName: "Combo Pack", CategoryID: "home", CategoryName: "Home",
				Confidence: 0.60, Source: categorizer.SourceLLM,
			}},
		},
	}
	mc := &mockMonarch{
		splitsByTxnID: map[string][]*monarch.TransactionSplit{
			"txn-ref-split": {
				{ID: "ref-child-1", CategoryID: "groc", Amount: 15.00},
				{ID: "ref-child-2", CategoryID: "home", Amount: 25.00},
			},
		},
	}
	handler := NewAmazonHandler(matcher.NewMatcher(matcher.DefaultConfig()), &mockConsolidator{}, sp, mc, nil)
	handler.SetSyncMetadata(SyncMetadataConfig{SyncTagID: "tag-itemized"})

	txns := []*monarch.Transaction{{
		ID:       "txn-ref-split",
		Amount:   40.00,
		Date:     toMonarchDate(issuedAt),
		Category: &monarch.TransactionCategory{ID: "temp", Name: "[TEMP] Amazon"},
		Tags:     []*monarch.Tag{{ID: "tag-existing"}},
	}}

	res, err := handler.ProcessRefund(context.Background(), refund, txns, make(map[string]bool), nil, nil, false)
	require.NoError(t, err)
	require.True(t, res.Processed)
	assert.True(t, mc.updateSplitsCalled)
	assert.Equal(t, []string{"txn-ref-split", "ref-child-1", "ref-child-2"}, mc.updatedIDs)
	assert.Equal(t, []string{"tag-existing", "tag-itemized"}, mc.tagsByTxnID["txn-ref-split"])
	assert.Equal(t, []string{"tag-existing", "tag-itemized"}, mc.tagsByTxnID["ref-child-1"])
	assert.Equal(t, []string{"tag-existing", "tag-itemized"}, mc.tagsByTxnID["ref-child-2"])
}

func TestAmazonHandler_UnassignedEmptyCategoryID_WritesNotesOnlyWithNeedsReview(t *testing.T) {
	orderDate := time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC)
	order := &mockAmazonOrder{
		id:          "AMZ-UNASSIGNED",
		date:        orderDate,
		total:       30.00,
		bankCharges: []float64{30.00},
		items: []providers.OrderItem{
			&mockItem{name: "Mystery Item", price: 30.00},
		},
	}
	sp := &richTestSplitter{
		splitResult: &splitter.SplitResult{
			Splits:       nil,
			CategoryID:   "",
			CategoryName: "",
			Notes:        "Unassigned:\n- Mystery Item $30.00",
			Items:        []categorizer.Item{{Name: "Mystery Item", Price: 30.00, Quantity: 1}},
			Categorizations: []categorizer.ItemCategorization{{
				ItemName: "Mystery Item", CategoryID: "", Source: categorizer.SourceNone, NeedsReview: true,
			}},
		},
	}
	mc := &mockMonarch{}
	handler := NewAmazonHandler(matcher.NewMatcher(matcher.DefaultConfig()), &mockConsolidator{}, sp, mc, nil)
	txns := []*monarch.Transaction{{ID: "txn-amz-unassigned", Amount: -30.00, Date: toMonarchDate(orderDate)}}

	res, err := handler.ProcessOrder(context.Background(), order, txns, make(map[string]bool), nil, nil, false)
	require.NoError(t, err)
	require.True(t, res.Processed)
	assert.False(t, mc.updateSplitsCalled)
	require.True(t, mc.updateCalled)
	require.NotNil(t, mc.updatedParams)
	assert.Nil(t, mc.updatedParams.CategoryID)
	require.NotNil(t, mc.updatedParams.Notes)
	assert.Contains(t, *mc.updatedParams.Notes, "Unassigned:")
	require.NotNil(t, mc.updatedParams.NeedsReview)
	assert.True(t, *mc.updatedParams.NeedsReview)
}

type amazonOrderWithRef struct {
	mockAmazonOrder
	ref string
}

func (m *amazonOrderWithRef) GetOrderReference() string {
	return m.ref
}

type configurableLinkSplitter struct {
	real              *splitter.Splitter
	includeOrderLinks bool
}

func (c *configurableLinkSplitter) SplitOrder(ctx context.Context, order providers.Order, transaction *monarch.Transaction, catCategories []categorizer.Category, monarchCategories []*monarch.TransactionCategory) (*splitter.SplitResult, error) {
	c.real.SetIncludeOrderLinks(c.includeOrderLinks)
	return c.real.SplitOrder(ctx, order, transaction, catCategories, monarchCategories)
}

func (c *configurableLinkSplitter) BuildSplitResult(order providers.Order, transaction *monarch.Transaction, items []categorizer.Item, categorizations []categorizer.ItemCategorization) (*splitter.SplitResult, error) {
	c.real.SetIncludeOrderLinks(c.includeOrderLinks)
	return c.real.BuildSplitResult(order, transaction, items, categorizations)
}

func (c *configurableLinkSplitter) IncludeOrderLinks() bool {
	return c.includeOrderLinks
}

func TestAmazonHandler_OrderReferenceForwardingAndToggle(t *testing.T) {
	base := &amazonOrderWithRef{
		mockAmazonOrder: mockAmazonOrder{id: "112-1234567-8901234"},
		ref:             "https://www.amazon.com/gp/css/order-details?orderID=112-1234567-8901234",
	}
	assert.Equal(t, base.ref, (&bankChargeOrder{Order: base, bankCharge: 10}).GetOrderReference())
	assert.Equal(t, base.ref, (&allocatedAmazonOrder{Order: base}).GetOrderReference())

	t.Run("post-consolidation re-split respects IncludeOrderLinks=false", func(t *testing.T) {
		orderDate := time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC)
		order := &amazonOrderWithRef{
			mockAmazonOrder: mockAmazonOrder{
				id:          "112-CONSOL-LINK",
				date:        orderDate,
				total:       40.00,
				subtotal:    40.00,
				bankCharges: []float64{20.00, 20.00},
				chargeDates: []time.Time{orderDate, orderDate},
				items: []providers.OrderItem{
					&mockItem{name: "Book", price: 40.00},
				},
			},
			ref: "https://www.amazon.com/gp/css/order-details?orderID=112-CONSOL-LINK",
		}
		sp := &configurableLinkSplitter{
			real: splitter.NewSplitter(&stubCatAmazon{cats: []categorizer.ItemCategorization{
				{ItemName: "Book", CategoryID: "books", CategoryName: "Books", Confidence: 1.0, Source: categorizer.SourceCache},
			}}),
			includeOrderLinks: false,
		}
		mc := &mockMonarch{}
		mcConsolidator := &mockConsolidator{
			result: &ConsolidationResult{
				ConsolidatedTransaction: &monarch.Transaction{ID: "txn-consol", Amount: -40.00, Date: toMonarchDate(orderDate)},
			},
		}
		handler := NewAmazonHandler(matcher.NewMatcher(matcher.DefaultConfig()), mcConsolidator, sp, mc, nil)
		handler.SetReviewer(func(ctx context.Context, req ReviewRequest) (ReviewDecision, error) {
			return ReviewDecision{Action: ReviewApprove}, nil
		}, ReviewPolicy{})

		txns := []*monarch.Transaction{
			{ID: "txn-1", Amount: -20.00, Date: toMonarchDate(orderDate)},
			{ID: "txn-2", Amount: -20.00, Date: toMonarchDate(orderDate)},
		}
		res, err := handler.ProcessOrder(context.Background(), order, txns, make(map[string]bool), []categorizer.Category{{ID: "books", Name: "Books"}}, nil, false)
		require.NoError(t, err)
		require.True(t, res.Processed)
		assert.NotContains(t, res.MonarchNotes, "amazon.com")
	})

	t.Run("refund group notes honor IncludeOrderLinks toggle", func(t *testing.T) {
		issuedAt := time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC)
		r1 := amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
			OrderID: "112-GRP-1", RMAID: "RMA-G1", HasRefundTotal: true, RefundAmount: 19.99,
			RefundIssuedAt: &issuedAt, Items: []amazonprovider.ReturnedItem{{Name: "Item A", ASIN: "B01"}},
		})
		r2 := amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
			OrderID: "112-GRP-2", RMAID: "RMA-G2", HasRefundTotal: true, RefundAmount: 19.99,
			RefundIssuedAt: &issuedAt, Items: []amazonprovider.ReturnedItem{{Name: "Item B", ASIN: "B02"}},
		})
		rDup := amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
			OrderID: "112-GRP-1", RMAID: "RMA-G3", HasRefundTotal: true, RefundAmount: 19.99,
			RefundIssuedAt: &issuedAt, Items: []amazonprovider.ReturnedItem{{Name: "Item C", ASIN: "B03"}},
		})
		sp := &configurableLinkSplitter{
			real: splitter.NewSplitter(&stubCatAmazon{cats: []categorizer.ItemCategorization{
				{ItemName: "Item", CategoryID: "clothing", CategoryName: "Clothing", Confidence: 1.0, Source: categorizer.SourceCache},
			}}),
			includeOrderLinks: true,
		}
		mc := &mockMonarch{}
		handler := NewAmazonHandler(matcher.NewMatcher(matcher.DefaultConfig()), &mockConsolidator{}, sp, mc, nil)

		makeTxns := func() []*monarch.Transaction {
			return []*monarch.Transaction{
				{ID: "grp-1", Amount: 19.99, Date: toMonarchDate(issuedAt), Category: &monarch.TransactionCategory{ID: "temp", Name: "[TEMP] Amazon"}},
				{ID: "grp-2", Amount: 19.99, Date: toMonarchDate(issuedAt), Category: &monarch.TransactionCategory{ID: "temp", Name: "[TEMP] Amazon"}},
				{ID: "grp-3", Amount: 19.99, Date: toMonarchDate(issuedAt), Category: &monarch.TransactionCategory{ID: "temp", Name: "[TEMP] Amazon"}},
			}
		}

		resOn, skipReason, err := handler.ProcessRefundGroup(context.Background(), []*amazonprovider.RefundOrder{r1, r2, rDup}, makeTxns(), make(map[string]bool), nil, nil, false)
		require.NoError(t, err)
		assert.Empty(t, skipReason)
		require.Len(t, resOn, 3)
		assert.Contains(t, resOn[0].MonarchNotes, "\n\nhttps://www.amazon.com/gp/css/order-details?orderID=112-GRP-1\nhttps://www.amazon.com/gp/css/order-details?orderID=112-GRP-2")
		assert.Equal(t, 1, countSubstring(resOn[0].MonarchNotes, "112-GRP-1"))

		sp.includeOrderLinks = false
		resOff, skipReason, err := handler.ProcessRefundGroup(context.Background(), []*amazonprovider.RefundOrder{r1, r2, rDup}, makeTxns(), make(map[string]bool), nil, nil, false)
		require.NoError(t, err)
		assert.Empty(t, skipReason)
		require.Len(t, resOff, 3)
		assert.NotContains(t, resOff[0].MonarchNotes, "amazon.com")
	})
}

type stubCatAmazon struct {
	cats []categorizer.ItemCategorization
}

func (s *stubCatAmazon) CategorizeItems(_ context.Context, items []categorizer.Item, _ []categorizer.Category) (*categorizer.CategorizationResult, error) {
	out := make([]categorizer.ItemCategorization, len(items))
	for i, it := range items {
		if i < len(s.cats) {
			out[i] = s.cats[i]
			out[i].ItemName = it.Name
		} else if len(s.cats) > 0 {
			out[i] = s.cats[0]
			out[i].ItemName = it.Name
		}
	}
	return &categorizer.CategorizationResult{Categorizations: out}, nil
}

func countSubstring(haystack, needle string) int {
	count := 0
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			count++
		}
	}
	return count
}

func TestNewAmazonHandler_NilLoggerNormalizesAndLogsSafely(t *testing.T) {
	handler := NewAmazonHandler(matcher.NewMatcher(matcher.DefaultConfig()), nil, &mockSplitter{}, &mockMonarch{}, nil)
	require.NotNil(t, handler.logger)

	order := &mockAmazonOrder{
		id:          "AMZ-NIL-LOGGER",
		date:        time.Now(),
		total:       42.10,
		subtotal:    42.10,
		items:       []providers.OrderItem{&mockItem{name: "USB Cable", price: 42.10}},
		bankCharges: []float64{42.10},
	}
	res, err := handler.ProcessOrder(context.Background(), order, nil, make(map[string]bool), nil, nil, false)
	require.NoError(t, err)
	assert.False(t, res.Processed)
	assert.True(t, res.Skipped)
	assert.Equal(t, "no matching transaction found", res.SkipReason)
	assert.Nil(t, res.Transaction)
	assert.Equal(t, 42.10, res.ExpectedAmount)
}

func TestAmazonHandler_ProcessRefundGroup_PartialFailureRetry(t *testing.T) {
	issuedAt := time.Date(2026, time.July, 3, 0, 0, 0, 0, time.UTC)
	first := amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
		OrderID: "112-1111111-2222222", RMAID: "Dretry1", RefundAmount: 14.41, HasRefundTotal: true, RefundIssuedAt: &issuedAt,
		Items: []amazonprovider.ReturnedItem{{ASIN: "B0CUPONE", Name: "Cup One", Price: 13.59}},
	})
	second := amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
		OrderID: "112-1111111-2222222", RMAID: "Dretry2", RefundAmount: 14.41, HasRefundTotal: true, RefundIssuedAt: &issuedAt,
		Items: []amazonprovider.ReturnedItem{{ASIN: "B0CUPTWO", Name: "Cup Two", Price: 13.59}},
	})
	tempCat := &monarch.TransactionCategory{ID: "temp-amazon", Name: "[TEMP] Amazon"}
	kidCat := &monarch.TransactionCategory{ID: "kid-needs", Name: "Kid Needs"}
	tx1 := &monarch.Transaction{ID: "refund-1", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: tempCat}
	tx2 := &monarch.Transaction{ID: "refund-2", Amount: 14.41, Date: toMonarchDate(issuedAt), Category: tempCat}
	sp := &mockSplitter{
		categoryIDByOrder: map[string]string{first.GetID(): "kid-needs", second.GetID(): "kid-needs"},
		notesByOrder: map[string]string{
			first.GetID():  "Kid Needs:\n- Cup One",
			second.GetID(): "Kid Needs:\n- Cup Two",
		},
	}
	mc := &mockMonarch{errByTxnID: map[string]error{"refund-2": errors.New("monarch 502")}}
	handler := NewAmazonHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), nil, sp, mc, nil)

	res1, skip1, err1 := handler.ProcessRefundGroup(context.Background(), []*amazonprovider.RefundOrder{first, second}, []*monarch.Transaction{tx1, tx2}, map[string]bool{}, nil, nil, false)
	require.Error(t, err1)
	assert.Empty(t, skip1)
	require.Len(t, res1, 1)

	// Reflect Monarch state after credit 1 succeeded and credit 2 failed.
	tx1.Category = kidCat
	tx1.Notes = res1[0].MonarchNotes
	mc.errByTxnID = nil
	mc.updatedIDs = nil

	res2, skip2, err2 := handler.ProcessRefundGroup(context.Background(), []*amazonprovider.RefundOrder{first, second}, []*monarch.Transaction{tx1, tx2}, map[string]bool{}, nil, nil, false)
	require.NoError(t, err2)
	assert.Empty(t, skip2)
	require.Len(t, res2, 2)
	assert.Equal(t, []string{"refund-2"}, mc.updatedIDs, "already-applied credit 1 must not be rewritten")
}

func TestAmazonHandler_RequireSnapshotPerWrite(t *testing.T) {
	orderDate := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	snapErr := errors.New("snapshot db full")
	items := []providers.OrderItem{&mockItem{name: "Book", price: 25.00}}

	t.Run("single transaction stops write when snapshot fails without mutating syncMeta", func(t *testing.T) {
		mc := &mockMonarch{}
		handler := NewAmazonHandler(matcher.NewMatcher(matcher.DefaultConfig()), nil, &mockSplitter{categoryID: "cat-books", notes: "Books"}, mc, nil)
		handler.SetSyncMetadata(SyncMetadataConfig{
			RecordSnapshot: func(context.Context, TransactionSnapshotData) error { return snapErr },
		})
		order := &mockAmazonOrder{id: "AMZ-SNAP-1", date: orderDate, total: 25.00, items: items, bankCharges: []float64{25.00}}
		txns := []*monarch.Transaction{{ID: "tx-1", Amount: -25.00, Date: toMonarchDate(orderDate)}}

		res, err := handler.ProcessOrder(context.Background(), order, txns, map[string]bool{}, nil, nil, false)
		require.ErrorIs(t, err, snapErr)
		assert.Nil(t, res)
		assert.False(t, mc.updateCalled)
		assert.False(t, handler.syncMeta.RequireSnapshot, "handler must not mutate shared syncMeta")
	})

	t.Run("single transaction split stops write when snapshot fails", func(t *testing.T) {
		mc := &mockMonarch{}
		handler := NewAmazonHandler(matcher.NewMatcher(matcher.DefaultConfig()), nil, &mockSplitter{
			splits: []*monarch.TransactionSplit{{Amount: 15.00, CategoryID: "cat-a"}, {Amount: 10.00, CategoryID: "cat-b"}},
		}, mc, nil)
		handler.SetSyncMetadata(SyncMetadataConfig{
			RecordSnapshot: func(context.Context, TransactionSnapshotData) error { return snapErr },
		})
		order := &mockAmazonOrder{id: "AMZ-SNAP-SPLIT", date: orderDate, total: 25.00, items: items, bankCharges: []float64{25.00}}
		txns := []*monarch.Transaction{{ID: "tx-1", Amount: -25.00, Date: toMonarchDate(orderDate)}}

		res, err := handler.ProcessOrder(context.Background(), order, txns, map[string]bool{}, nil, nil, false)
		require.ErrorIs(t, err, snapErr)
		assert.Nil(t, res)
		assert.False(t, mc.updateSplitsCalled)
	})

	t.Run("consolidated multi-charge order proceeds when snapshot fails", func(t *testing.T) {
		mc := &mockMonarch{}
		cons := &mockConsolidator{result: &ConsolidationResult{ConsolidatedTransaction: &monarch.Transaction{ID: "tx-merged", Amount: -50.00}}}
		handler := NewAmazonHandler(matcher.NewMatcher(matcher.DefaultConfig()), cons, &mockSplitter{categoryID: "cat-books", notes: "Books"}, mc, nil)
		handler.SetSyncMetadata(SyncMetadataConfig{
			RecordSnapshot: func(context.Context, TransactionSnapshotData) error { return snapErr },
		})
		order := &mockAmazonOrder{id: "AMZ-SNAP-MULTI", date: orderDate, total: 50.00, items: items, bankCharges: []float64{30.00, 20.00}}
		txns := []*monarch.Transaction{
			{ID: "tx-1", Amount: -30.00, Date: toMonarchDate(orderDate)},
			{ID: "tx-2", Amount: -20.00, Date: toMonarchDate(orderDate)},
		}

		res, err := handler.ProcessOrder(context.Background(), order, txns, map[string]bool{}, nil, nil, false)
		require.NoError(t, err)
		assert.True(t, res.Processed)
		assert.True(t, mc.updateCalled)
	})

	t.Run("resumed merge proceeds when snapshot fails", func(t *testing.T) {
		mc := &mockMonarch{}
		handler := NewAmazonHandler(matcher.NewMatcher(matcher.DefaultConfig()), nil, &mockSplitter{categoryID: "cat-books", notes: "Books"}, mc, nil)
		handler.SetSyncMetadata(SyncMetadataConfig{
			RecordSnapshot: func(context.Context, TransactionSnapshotData) error { return snapErr },
		})
		order := &mockAmazonOrder{id: "AMZ-SNAP-RESUMED", date: orderDate, total: 50.00, items: items, bankCharges: []float64{30.00, 20.00}}
		mergedTx := &monarch.Transaction{ID: "tx-merged", Amount: -50.00, Date: toMonarchDate(orderDate), Notes: MergeNote([]float64{30.00, 20.00})}
		ctx := WithUnfinishedMerge(context.Background(), UnfinishedMerge{Merged: "tx-merged", Total: 50.00}, map[string]*monarch.Transaction{"tx-merged": mergedTx})

		res, err := handler.ProcessOrder(ctx, order, []*monarch.Transaction{mergedTx}, map[string]bool{}, nil, nil, false)
		require.NoError(t, err)
		assert.True(t, res.Processed)
		assert.True(t, mc.updateCalled)
	})

	t.Run("ProcessRefund stops write when snapshot fails", func(t *testing.T) {
		mc := &mockMonarch{}
		handler := NewAmazonHandler(matcher.NewMatcher(matcher.DefaultConfig()), nil, &mockSplitter{categoryID: "cat-books", notes: "Books"}, mc, nil)
		handler.SetSyncMetadata(SyncMetadataConfig{
			RecordSnapshot: func(context.Context, TransactionSnapshotData) error { return snapErr },
		})
		refund := amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
			RMAID: "DsnapRma", RefundAmount: 14.41, HasRefundTotal: true, RefundIssuedAt: &orderDate,
			Items: []amazonprovider.ReturnedItem{{ASIN: "B0BOOK", Name: "Book", Price: 14.41}},
		})
		txns := []*monarch.Transaction{{ID: "ref-1", Amount: 14.41, Date: toMonarchDate(orderDate), Category: &monarch.TransactionCategory{ID: "temp", Name: "[TEMP] Amazon"}}}

		res, err := handler.ProcessRefund(context.Background(), refund, txns, map[string]bool{}, nil, nil, false)
		require.ErrorIs(t, err, snapErr)
		assert.Nil(t, res)
		assert.False(t, mc.updateCalled)
	})

	t.Run("ProcessRefundGroup requires snapshot on first credit only", func(t *testing.T) {
		makeRefund := func(rma, name string) *amazonprovider.RefundOrder {
			return amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
				OrderID: "112-1111111-2222222", RMAID: rma, RefundAmount: 14.41, HasRefundTotal: true, RefundIssuedAt: &orderDate,
				Items: []amazonprovider.ReturnedItem{{ASIN: "B0" + rma, Name: name, Price: 14.41}},
			})
		}
		refunds := []*amazonprovider.RefundOrder{makeRefund("R1", "Cup 1"), makeRefund("R2", "Cup 2")}
		txns := []*monarch.Transaction{
			{ID: "ref-1", Amount: 14.41, Date: toMonarchDate(orderDate), Category: &monarch.TransactionCategory{ID: "temp", Name: "[TEMP] Amazon"}},
			{ID: "ref-2", Amount: 14.41, Date: toMonarchDate(orderDate), Category: &monarch.TransactionCategory{ID: "temp", Name: "[TEMP] Amazon"}},
		}
		mcFail := &mockMonarch{}
		hFail := NewAmazonHandler(matcher.NewMatcher(matcher.DefaultConfig()), nil, &mockSplitter{categoryID: "cat-home", notes: "Home"}, mcFail, nil)
		hFail.SetSyncMetadata(SyncMetadataConfig{
			RecordSnapshot: func(context.Context, TransactionSnapshotData) error { return snapErr },
		})
		res1, _, err1 := hFail.ProcessRefundGroup(context.Background(), refunds, txns, map[string]bool{}, nil, nil, false)
		require.ErrorIs(t, err1, snapErr)
		assert.Empty(t, res1)
		assert.False(t, mcFail.updateCalled)

		mc2 := &mockMonarch{}
		snapCalls := 0
		h2 := NewAmazonHandler(matcher.NewMatcher(matcher.DefaultConfig()), nil, &mockSplitter{categoryID: "cat-home", notes: "Home"}, mc2, nil)
		h2.SetSyncMetadata(SyncMetadataConfig{
			RecordSnapshot: func(context.Context, TransactionSnapshotData) error {
				snapCalls++
				if snapCalls == 2 {
					return snapErr
				}
				return nil
			},
		})
		res2, skip2, err2 := h2.ProcessRefundGroup(context.Background(), refunds, txns, map[string]bool{}, nil, nil, false)
		require.NoError(t, err2)
		assert.Empty(t, skip2)
		require.Len(t, res2, 2)
		assert.Equal(t, []string{"ref-1", "ref-2"}, mc2.updatedIDs)
	})
}
