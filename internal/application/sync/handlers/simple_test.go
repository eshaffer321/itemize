package handlers

import (
	"context"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/matcher"
	"github.com/eshaffer321/itemize/internal/domain/splitter"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// =============================================================================
// Test Mocks (Simple-specific, prefixed to avoid collision)
// =============================================================================

// simpleTestOrder implements providers.Order for testing
type simpleTestOrder struct {
	id           string
	date         time.Time
	total        float64
	subtotal     float64
	tax          float64
	items        []providers.OrderItem
	providerName string
}

func (m *simpleTestOrder) GetID() string                   { return m.id }
func (m *simpleTestOrder) GetDate() time.Time              { return m.date }
func (m *simpleTestOrder) GetTotal() float64               { return m.total }
func (m *simpleTestOrder) GetSubtotal() float64            { return m.subtotal }
func (m *simpleTestOrder) GetTax() float64                 { return m.tax }
func (m *simpleTestOrder) GetTip() float64                 { return 0 }
func (m *simpleTestOrder) GetFees() float64                { return 0 }
func (m *simpleTestOrder) GetItems() []providers.OrderItem { return m.items }
func (m *simpleTestOrder) GetProviderName() string         { return m.providerName }
func (m *simpleTestOrder) GetRawData() interface{}         { return nil }

// simpleTestItem implements providers.OrderItem
type simpleTestItem struct {
	name     string
	price    float64
	quantity float64
}

func (m *simpleTestItem) GetName() string       { return m.name }
func (m *simpleTestItem) GetPrice() float64     { return m.price }
func (m *simpleTestItem) GetQuantity() float64  { return m.quantity }
func (m *simpleTestItem) GetUnitPrice() float64 { return m.price / m.quantity }
func (m *simpleTestItem) GetSKU() string        { return "" }
func (m *simpleTestItem) GetCategory() string   { return "" }

// simpleTestSplitter implements CategorySplitter
type simpleTestSplitter struct {
	splitResultDefaults
	splits     []*monarch.TransactionSplit
	categoryID string
	notes      string
	err        error
}

func (m *simpleTestSplitter) SplitOrder(ctx context.Context, order providers.Order, transaction *monarch.Transaction, catCategories []categorizer.Category, monarchCategories []*monarch.TransactionCategory) (*splitter.SplitResult, error) {
	if m.err != nil {
		return nil, m.err
	}
	if m.splits != nil {
		return &splitter.SplitResult{Splits: m.splits}, nil
	}
	return &splitter.SplitResult{CategoryID: m.categoryID, Notes: m.notes}, nil
}

// simpleTestMonarch implements MonarchClient
type simpleTestMonarch struct {
	updateCalled      bool
	updateSplitsCaled bool
	lastUpdateID      string
	lastUpdateParams  *monarch.UpdateTransactionParams
	updateCalls       []simpleUpdateCall
	splitsByTxnID     map[string][]*monarch.TransactionSplit
	tagsByTxnID       map[string][]string
	getSplitsErr      error
	setTagsErr        error
	updateErr         error
	updateErrByID     map[string]error
	setTagsErrByID    map[string]error
	err               error
}

type simpleUpdateCall struct {
	id     string
	params *monarch.UpdateTransactionParams
}

func (m *simpleTestMonarch) UpdateTransaction(ctx context.Context, id string, params *monarch.UpdateTransactionParams) error {
	m.updateCalled = true
	m.lastUpdateID = id
	m.lastUpdateParams = params
	m.updateCalls = append(m.updateCalls, simpleUpdateCall{id: id, params: params})
	if err := m.updateErrByID[id]; err != nil {
		return err
	}
	if m.updateErr != nil {
		return m.updateErr
	}
	return m.err
}

func (m *simpleTestMonarch) UpdateSplits(ctx context.Context, id string, splits []*monarch.TransactionSplit) error {
	m.updateSplitsCaled = true
	return m.err
}

func (m *simpleTestMonarch) GetSplits(ctx context.Context, id string) ([]*monarch.TransactionSplit, error) {
	if m.getSplitsErr != nil {
		return nil, m.getSplitsErr
	}
	return m.splitsByTxnID[id], nil
}

func (m *simpleTestMonarch) SetTransactionTags(ctx context.Context, id string, tagIDs ...string) error {
	if err := m.setTagsErrByID[id]; err != nil {
		return err
	}
	if m.setTagsErr != nil {
		return m.setTagsErr
	}
	if m.tagsByTxnID == nil {
		m.tagsByTxnID = make(map[string][]string)
	}
	m.tagsByTxnID[id] = append([]string(nil), tagIDs...)
	return nil
}

// =============================================================================
// Test Helpers
// =============================================================================

func simpleToMonarchDate(t time.Time) monarch.Date {
	return monarch.Date{Time: t}
}

func createTestSimpleHandler(t *testing.T, splitter *simpleTestSplitter, monarch *simpleTestMonarch) *SimpleHandler {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	matcherCfg := matcher.Config{
		AmountTolerance: 0.01,
		DateTolerance:   5,
	}
	return NewSimpleHandler(
		matcher.NewMatcher(matcherCfg),
		splitter,
		monarch,
		logger,
	)
}

// =============================================================================
// Tests: Basic Order Processing
// =============================================================================

func TestSimpleHandler_ProcessOrder_Success(t *testing.T) {
	splitter := &simpleTestSplitter{categoryID: "groceries", notes: "Groceries: Milk, Bread"}
	monarchClient := &simpleTestMonarch{}
	handler := createTestSimpleHandler(t, splitter, monarchClient)

	orderDate := time.Now()
	order := &simpleTestOrder{
		id:           "ORDER-001",
		date:         orderDate,
		total:        50.00,
		subtotal:     45.00,
		tax:          5.00,
		providerName: "Costco",
		items:        []providers.OrderItem{&simpleTestItem{name: "Milk", price: 5.00, quantity: 1}},
	}

	txns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -50.00, Date: simpleToMonarchDate(orderDate)},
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

func TestSimpleHandler_ProcessOrder_NoMatch_Skipped(t *testing.T) {
	handler := createTestSimpleHandler(t, nil, nil)

	order := &simpleTestOrder{
		id:           "ORDER-NOMATCH",
		date:         time.Now(),
		total:        50.00,
		providerName: "Costco",
	}

	// No matching transactions (wrong amount)
	txns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -100.00, Date: simpleToMonarchDate(time.Now())},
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

func TestSimpleHandler_ProcessOrder_ReconcilesAlreadySplitTransactions(t *testing.T) {
	splitter := &simpleTestSplitter{}
	monarchClient := &simpleTestMonarch{}
	handler := createTestSimpleHandler(t, splitter, monarchClient)

	orderDate := time.Now()
	order := &simpleTestOrder{
		id:           "ORDER-RECONCILE",
		date:         orderDate,
		total:        307.79,
		subtotal:     290.37,
		tax:          17.42,
		providerName: "Costco",
		items: []providers.OrderItem{
			&simpleTestItem{name: "CANTALOUPE", price: 6.99, quantity: 1},
			&simpleTestItem{name: "HYDRORAIL", price: 99.97, quantity: 1},
			&simpleTestItem{name: "KSDIAPER SZ5", price: 39.99, quantity: 1},
			&simpleTestItem{name: "HOTO SCRUB", price: 29.99, quantity: 1},
		},
	}

	transactions := []*monarch.Transaction{
		{ID: "txn-grocery", Amount: -127.64, Date: simpleToMonarchDate(orderDate), Notes: "Groceries:\n- CANTALOUPE $6.99"},
		{ID: "txn-home", Amount: -105.97, Date: simpleToMonarchDate(orderDate), Notes: "Home Spending:\n- HYDRORAIL $99.97"},
		{ID: "txn-kids", Amount: -42.39, Date: simpleToMonarchDate(orderDate), Notes: "Kid Needs:\n- KSDIAPER SZ5 $39.99"},
		{ID: "txn-house", Amount: -31.79, Date: simpleToMonarchDate(orderDate), Notes: "Household Supplies:\n- HOTO SCRUB $29.99"},
	}

	usedTxnIDs := make(map[string]bool)
	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		transactions,
		usedTxnIDs,
		nil,
		nil,
		false,
	)

	require.NoError(t, err)
	assert.True(t, result.Processed)
	assert.False(t, result.Skipped)
	require.Len(t, result.ReconciledTransactions, 4)
	assert.False(t, monarchClient.updateCalled)
	assert.False(t, monarchClient.updateSplitsCaled)
	assert.True(t, usedTxnIDs["txn-grocery"])
	assert.NotEmpty(t, result.MatchDiagnosticsJSON)
}

func TestSimpleHandler_ProcessOrder_TransactionAlreadyHasSplits_Skipped(t *testing.T) {
	handler := createTestSimpleHandler(t, nil, nil)

	orderDate := time.Now()
	order := &simpleTestOrder{
		id:           "ORDER-SPLITS",
		date:         orderDate,
		total:        50.00,
		providerName: "Costco",
	}

	txns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -50.00, Date: simpleToMonarchDate(orderDate), HasSplits: true},
	}

	used := make(map[string]bool)
	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		txns,
		used,
		nil, nil,
		true,
	)

	require.NoError(t, err)
	assert.False(t, result.Processed)
	assert.True(t, result.Skipped)
	assert.Equal(t, SkipReasonAlreadySplit, result.SkipReason)
	assert.Equal(t, map[string]bool{"txn-1": true}, used, "the split transaction stays reserved for this run")
}

// =============================================================================
// Tests: Date and Amount Tolerance
// =============================================================================

func TestSimpleHandler_ProcessOrder_DateTolerance(t *testing.T) {
	splitter := &simpleTestSplitter{categoryID: "groceries", notes: "Groceries"}
	handler := createTestSimpleHandler(t, splitter, &simpleTestMonarch{})

	orderDate := time.Now()
	// Transaction is 3 days after order (within 5 day tolerance)
	txnDate := orderDate.AddDate(0, 0, 3)

	order := &simpleTestOrder{
		id:           "ORDER-DATE",
		date:         orderDate,
		total:        50.00,
		providerName: "Costco",
		items:        []providers.OrderItem{&simpleTestItem{name: "Item", price: 45.00, quantity: 1}},
	}

	txns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -50.00, Date: simpleToMonarchDate(txnDate)},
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

func TestSimpleHandler_ProcessOrder_OutsideDateTolerance(t *testing.T) {
	handler := createTestSimpleHandler(t, nil, nil)

	orderDate := time.Now()
	// Transaction is 10 days after order (outside 5 day tolerance)
	txnDate := orderDate.AddDate(0, 0, 10)

	order := &simpleTestOrder{
		id:           "ORDER-DATE-OUT",
		date:         orderDate,
		total:        50.00,
		providerName: "Costco",
	}

	txns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -50.00, Date: simpleToMonarchDate(txnDate)},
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
}

func TestSimpleHandler_ProcessOrder_AmountTolerance(t *testing.T) {
	splitter := &simpleTestSplitter{categoryID: "groceries", notes: "Groceries"}
	handler := createTestSimpleHandler(t, splitter, &simpleTestMonarch{})

	orderDate := time.Now()
	order := &simpleTestOrder{
		id:           "ORDER-AMT",
		date:         orderDate,
		total:        50.00,
		providerName: "Costco",
		items:        []providers.OrderItem{&simpleTestItem{name: "Item", price: 45.00, quantity: 1}},
	}

	// Transaction is $0.005 off (within $0.01 tolerance)
	txns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -50.005, Date: simpleToMonarchDate(orderDate)},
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
// Tests: Split Application
// =============================================================================

func TestSimpleHandler_ProcessOrder_AppliesSplits(t *testing.T) {
	splits := []*monarch.TransactionSplit{
		{CategoryID: "cat-1", Amount: 30.00, Notes: "Groceries"},
		{CategoryID: "cat-2", Amount: 20.00, Notes: "Household"},
	}
	splitter := &simpleTestSplitter{splits: splits}
	monarchClient := &simpleTestMonarch{}
	handler := createTestSimpleHandler(t, splitter, monarchClient)

	orderDate := time.Now()
	order := &simpleTestOrder{
		id:           "ORDER-SPLITS",
		date:         orderDate,
		total:        50.00,
		providerName: "Costco",
		items:        []providers.OrderItem{&simpleTestItem{name: "Item", price: 45.00, quantity: 1}},
	}

	txns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -50.00, Date: simpleToMonarchDate(orderDate)},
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

func TestSimpleHandler_ProcessOrder_DryRun_DoesNotApply(t *testing.T) {
	splitter := &simpleTestSplitter{categoryID: "groceries", notes: "Groceries"}
	monarchClient := &simpleTestMonarch{}
	handler := createTestSimpleHandler(t, splitter, monarchClient)

	orderDate := time.Now()
	order := &simpleTestOrder{
		id:           "ORDER-DRYRUN",
		date:         orderDate,
		total:        50.00,
		providerName: "Costco",
		items:        []providers.OrderItem{&simpleTestItem{name: "Item", price: 45.00, quantity: 1}},
	}

	txns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -50.00, Date: simpleToMonarchDate(orderDate)},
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

func TestSimpleHandler_ProcessOrder_TransactionAlreadyUsed(t *testing.T) {
	handler := createTestSimpleHandler(t, nil, nil)

	orderDate := time.Now()
	order := &simpleTestOrder{
		id:           "ORDER-USED",
		date:         orderDate,
		total:        50.00,
		providerName: "Costco",
	}

	txns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -50.00, Date: simpleToMonarchDate(orderDate)},
	}

	// Mark transaction as already used
	usedTxnIDs := map[string]bool{"txn-1": true}

	result, err := handler.ProcessOrder(
		context.Background(),
		order,
		txns,
		usedTxnIDs,
		nil, nil,
		true,
	)

	require.NoError(t, err)
	assert.False(t, result.Processed)
	assert.True(t, result.Skipped)
	assert.Contains(t, result.SkipReason, "no matching transaction")
}

// richTestSplitter returns a fixed SplitResult, including per-item provenance,
// for testing provenance-driven NeedsReview.
type richTestSplitter struct {
	splitResultDefaults
	splitResult *splitter.SplitResult
	err         error
}

func (r *richTestSplitter) SplitOrder(ctx context.Context, order providers.Order, transaction *monarch.Transaction, catCategories []categorizer.Category, monarchCategories []*monarch.TransactionCategory) (*splitter.SplitResult, error) {
	return r.splitResult, r.err
}

func TestSimpleHandler_SingleCategory_SetsNeedsReviewFalseWhenConfident(t *testing.T) {
	sp := &simpleTestSplitter{categoryID: "groceries", notes: "Groceries:\n- Milk $5.00"}
	monarchClient := &simpleTestMonarch{}
	handler := createTestSimpleHandler(t, sp, monarchClient)

	orderDate := time.Now()
	order := &simpleTestOrder{
		id:           "ORDER-CONFIDENT-SINGLE",
		date:         orderDate,
		total:        5.00,
		providerName: "Costco",
		items:        []providers.OrderItem{&simpleTestItem{name: "Milk", price: 5.00, quantity: 1}},
	}
	txns := []*monarch.Transaction{
		{ID: "txn-1", Amount: -5.00, Date: simpleToMonarchDate(orderDate)},
	}

	result, err := handler.ProcessOrder(context.Background(), order, txns, make(map[string]bool), nil, nil, false)
	require.NoError(t, err)
	require.True(t, result.Processed)
	require.NotNil(t, monarchClient.lastUpdateParams)
	require.NotNil(t, monarchClient.lastUpdateParams.NeedsReview, "SimpleHandler must set NeedsReview explicitly")
	assert.False(t, *monarchClient.lastUpdateParams.NeedsReview)
}

func TestSimpleHandler_MultiCategory_MarksParentNeedsReviewFalseWhenConfident(t *testing.T) {
	splits := []*monarch.TransactionSplit{
		{CategoryID: "groceries", Amount: -30.00, Notes: "Groceries:\n- Milk $30.00"},
		{CategoryID: "household", Amount: -20.00, Notes: "Household:\n- Soap $20.00"},
	}
	sp := &simpleTestSplitter{splits: splits}
	monarchClient := &simpleTestMonarch{}
	handler := createTestSimpleHandler(t, sp, monarchClient)

	orderDate := time.Now()
	order := &simpleTestOrder{
		id:           "ORDER-CONFIDENT-SPLIT",
		date:         orderDate,
		total:        50.00,
		providerName: "Costco",
		items: []providers.OrderItem{
			&simpleTestItem{name: "Milk", price: 30.00, quantity: 1},
			&simpleTestItem{name: "Soap", price: 20.00, quantity: 1},
		},
	}
	txns := []*monarch.Transaction{
		{ID: "txn-split", Amount: -50.00, Date: simpleToMonarchDate(orderDate)},
	}

	result, err := handler.ProcessOrder(context.Background(), order, txns, make(map[string]bool), nil, nil, false)
	require.NoError(t, err)
	require.True(t, result.Processed)
	assert.True(t, monarchClient.updateSplitsCaled)
	require.NotNil(t, monarchClient.lastUpdateParams, "SimpleHandler must mark parent split transaction NeedsReview")
	require.NotNil(t, monarchClient.lastUpdateParams.NeedsReview)
	assert.False(t, *monarchClient.lastUpdateParams.NeedsReview)
}

func TestSimpleHandler_LowConfidenceAndSyncTagPreservation(t *testing.T) {
	orderDate := time.Now()

	t.Run("low-confidence LLM single-category sets NeedsReview=true and merges sync tag", func(t *testing.T) {
		sp := &richTestSplitter{
			splitResult: &splitter.SplitResult{
				CategoryID:   "misc",
				CategoryName: "Misc",
				Notes:        "Misc:\n- Mystery $12.00",
				Items:        []categorizer.Item{{Name: "Mystery", Price: 12.00, Quantity: 1}},
				Categorizations: []categorizer.ItemCategorization{{
					ItemName: "Mystery", CategoryID: "misc", CategoryName: "Misc",
					Confidence: 0.60, Source: categorizer.SourceLLM,
				}},
			},
		}
		mc := &simpleTestMonarch{}
		handler := createTestSimpleHandler(t, nil, mc)
		handler.splitter = sp
		handler.SetSyncMetadata(SyncMetadataConfig{SyncTagID: "tag-itemized"})

		order := &simpleTestOrder{
			id: "SIMPLE-LOW-1", date: orderDate, total: 12.00, providerName: "Target",
			items: []providers.OrderItem{&simpleTestItem{name: "Mystery", price: 12.00, quantity: 1}},
		}
		txns := []*monarch.Transaction{{
			ID: "txn-simple-low", Amount: -12.00, Date: simpleToMonarchDate(orderDate),
			Tags: []*monarch.Tag{{ID: "tag-existing"}},
		}}

		res, err := handler.ProcessOrder(context.Background(), order, txns, make(map[string]bool), nil, nil, false)
		require.NoError(t, err)
		require.True(t, res.Processed)
		require.NotNil(t, mc.lastUpdateParams.NeedsReview)
		assert.True(t, *mc.lastUpdateParams.NeedsReview)
		assert.Equal(t, []string{"tag-existing", "tag-itemized"}, mc.tagsByTxnID["txn-simple-low"])
	})

	t.Run("dry-run never writes NeedsReview or tags", func(t *testing.T) {
		sp := &simpleTestSplitter{categoryID: "groc", notes: "Groceries:\n- Milk $5.00"}
		mc := &simpleTestMonarch{}
		handler := createTestSimpleHandler(t, sp, mc)
		handler.SetSyncMetadata(SyncMetadataConfig{SyncTagID: "tag-itemized"})

		order := &simpleTestOrder{
			id: "SIMPLE-DRY-TAG", date: orderDate, total: 5.00, providerName: "Costco",
			items: []providers.OrderItem{&simpleTestItem{name: "Milk", price: 5.00, quantity: 1}},
		}
		txns := []*monarch.Transaction{{ID: "txn-dry", Amount: -5.00, Date: simpleToMonarchDate(orderDate)}}

		res, err := handler.ProcessOrder(context.Background(), order, txns, make(map[string]bool), nil, nil, true)
		require.NoError(t, err)
		require.True(t, res.Processed)
		assert.False(t, mc.updateCalled)
		assert.Empty(t, mc.tagsByTxnID)
	})

	t.Run("unassigned or mixed empty-CategoryID writes notes-only with NeedsReview=true", func(t *testing.T) {
		sp := &richTestSplitter{
			splitResult: &splitter.SplitResult{
				Splits:       nil,
				CategoryID:   "",
				CategoryName: "",
				Notes:        "Groceries:\n- Milk $5.00\n\nUnassigned:\n- Mystery $7.00",
				Items: []categorizer.Item{
					{Name: "Milk", Price: 5.00, Quantity: 1},
					{Name: "Mystery", Price: 7.00, Quantity: 1},
				},
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Milk", CategoryID: "groc", CategoryName: "Groceries", Confidence: 1.0, Source: categorizer.SourceRule},
					{ItemName: "Mystery", CategoryID: "", Source: categorizer.SourceNone, NeedsReview: true},
				},
			},
		}
		mc := &simpleTestMonarch{}
		handler := createTestSimpleHandler(t, nil, mc)
		handler.splitter = sp

		order := &simpleTestOrder{
			id: "SIMPLE-MIXED-UNASSIGNED", date: orderDate, total: 12.00, providerName: "Costco",
			items: []providers.OrderItem{
				&simpleTestItem{name: "Milk", price: 5.00, quantity: 1},
				&simpleTestItem{name: "Mystery", price: 7.00, quantity: 1},
			},
		}
		txns := []*monarch.Transaction{{ID: "txn-mixed", Amount: -12.00, Date: simpleToMonarchDate(orderDate)}}

		res, err := handler.ProcessOrder(context.Background(), order, txns, make(map[string]bool), nil, nil, false)
		require.NoError(t, err)
		require.True(t, res.Processed)
		assert.False(t, mc.updateSplitsCaled)
		require.True(t, mc.updateCalled)
		assert.Nil(t, mc.lastUpdateParams.CategoryID, "must omit CategoryID when empty")
		require.NotNil(t, mc.lastUpdateParams.Notes)
		assert.Contains(t, *mc.lastUpdateParams.Notes, "Unassigned:")
		require.NotNil(t, mc.lastUpdateParams.NeedsReview)
		assert.True(t, *mc.lastUpdateParams.NeedsReview)
	})
}

func TestSimpleHandler_OrderLinkCompatibility(t *testing.T) {
	t.Run("ExtractSingleCategoryHeader ignores order link footer", func(t *testing.T) {
		notes := "Groceries:\n- Milk $5.00\n\nhttps://www.target.com/orders/912002749053897"
		assert.Equal(t, "Groceries", splitter.ExtractSingleCategoryHeader(notes))
	})

	t.Run("ExtractSingleCategoryHeader returns empty for multi-section notes", func(t *testing.T) {
		assert.Equal(t, "", splitter.ExtractSingleCategoryHeader("Groceries:\n- Coffee\n\nElectronics:\n- Router\n\nOrder #12345"))
		assert.Equal(t, "", splitter.ExtractSingleCategoryHeader("Groceries: (4 items)\n- A\n- B\n- C\n- D\n\nUnassigned:\n- Mystery\n\nOrder #12345"))
		assert.Equal(t, "Unassigned", splitter.ExtractSingleCategoryHeader("Unassigned:\n- Mystery\n\nOrder #12345"))
		assert.Equal(t, "Groceries", splitter.ExtractSingleCategoryHeader("Groceries: Milk"))
	})

	t.Run("reconciles already-split transactions containing order link footers", func(t *testing.T) {
		sp := &simpleTestSplitter{}
		monarchClient := &simpleTestMonarch{}
		handler := createTestSimpleHandler(t, sp, monarchClient)

		orderDate := time.Now()
		order := &simpleTestOrder{
			id:           "912002749053897",
			date:         orderDate,
			total:        15.00,
			subtotal:     15.00,
			providerName: "Target",
			items: []providers.OrderItem{
				&simpleTestItem{name: "Milk", price: 5.00, quantity: 1},
				&simpleTestItem{name: "Dog Food", price: 10.00, quantity: 1},
			},
		}
		transactions := []*monarch.Transaction{
			{ID: "txn-1", Amount: -5.00, Date: simpleToMonarchDate(orderDate), Notes: "Groceries:\n- Milk $5.00\n\nhttps://www.target.com/orders/912002749053897"},
			{ID: "txn-2", Amount: -10.00, Date: simpleToMonarchDate(orderDate), Notes: "Pets:\n- Dog Food $10.00\n\nhttps://www.target.com/orders/912002749053897"},
		}

		res, err := handler.ProcessOrder(context.Background(), order, transactions, make(map[string]bool), nil, nil, false)
		require.NoError(t, err)
		assert.True(t, res.Processed)
		assert.Len(t, res.ReconciledTransactions, 2)
		assert.False(t, monarchClient.updateCalled)
		assert.False(t, monarchClient.updateSplitsCaled)
	})
}

func TestNewSimpleHandler_NilLoggerNormalizesAndLogsSafely(t *testing.T) {
	handler := NewSimpleHandler(matcher.NewMatcher(matcher.DefaultConfig()), &simpleTestSplitter{}, &simpleTestMonarch{}, nil)
	require.NotNil(t, handler.logger)

	order := &simpleTestOrder{
		id:           "SIMPLE-NIL-LOGGER",
		date:         time.Now(),
		total:        24.50,
		subtotal:     24.50,
		providerName: "Costco",
		items:        []providers.OrderItem{&simpleTestItem{name: "Coffee", price: 24.50, quantity: 1}},
	}
	res, err := handler.ProcessOrder(context.Background(), order, nil, make(map[string]bool), nil, nil, false)
	require.NoError(t, err)
	assert.False(t, res.Processed)
	assert.True(t, res.Skipped)
	assert.Equal(t, "no matching transaction found", res.SkipReason)
	assert.Nil(t, res.Transaction)
	assert.Equal(t, 24.50, res.ExpectedAmount)
}
