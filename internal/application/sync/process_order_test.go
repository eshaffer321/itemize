package sync

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/matcher"
	"github.com/eshaffer321/itemize/internal/domain/splitter"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Tests for processOrder's generic path
// Provider-specific behavior (Walmart, Amazon) is tested in handlers/ package

// =============================================================================
// Test Helpers and Mocks
// =============================================================================

// toMonarchDate converts time.Time to monarch.Date
func toMonarchDate(t time.Time) monarch.Date {
	return monarch.Date{Time: t}
}

// mockSimpleOrder implements providers.Order for basic orders (no multi-delivery)
// This simulates providers like Costco that don't have special handling
type mockSimpleOrder struct {
	id           string
	date         time.Time
	total        float64
	subtotal     float64
	tax          float64
	items        []providers.OrderItem
	providerName string
}

func (m *mockSimpleOrder) GetID() string                   { return m.id }
func (m *mockSimpleOrder) GetDate() time.Time              { return m.date }
func (m *mockSimpleOrder) GetTotal() float64               { return m.total }
func (m *mockSimpleOrder) GetSubtotal() float64            { return m.subtotal }
func (m *mockSimpleOrder) GetTax() float64                 { return m.tax }
func (m *mockSimpleOrder) GetTip() float64                 { return 0 }
func (m *mockSimpleOrder) GetFees() float64                { return 0 }
func (m *mockSimpleOrder) GetItems() []providers.OrderItem { return m.items }
func (m *mockSimpleOrder) GetProviderName() string         { return m.providerName }
func (m *mockSimpleOrder) GetRawData() interface{}         { return nil }

// mockOrderItem implements providers.OrderItem
type mockOrderItem struct {
	name     string
	price    float64
	quantity float64
	sku      string
}

func (m *mockOrderItem) GetName() string       { return m.name }
func (m *mockOrderItem) GetPrice() float64     { return m.price }
func (m *mockOrderItem) GetQuantity() float64  { return m.quantity }
func (m *mockOrderItem) GetUnitPrice() float64 { return m.price / m.quantity }
func (m *mockOrderItem) GetSKU() string        { return m.sku }
func (m *mockOrderItem) GetCategory() string   { return "" }

// mockCategorizer implements splitter.Categorizer for testing
type mockCategorizer struct {
	categoryID   string
	categoryName string
}

func (m *mockCategorizer) CategorizeItems(ctx context.Context, items []categorizer.Item, categories []categorizer.Category) (*categorizer.CategorizationResult, error) {
	result := &categorizer.CategorizationResult{
		Categorizations: make([]categorizer.ItemCategorization, len(items)),
	}

	catID := m.categoryID
	catName := m.categoryName
	if catID == "" {
		if len(categories) > 0 {
			catID = categories[0].ID
			catName = categories[0].Name
		} else {
			catID = "default-category"
			catName = "Default"
		}
	}

	for i, item := range items {
		result.Categorizations[i] = categorizer.ItemCategorization{
			ItemName:     item.Name,
			CategoryID:   catID,
			CategoryName: catName,
			Confidence:   1.0,
		}
	}
	return result, nil
}

// processOrderTestMonarch implements handlers.MonarchClient for testing
type processOrderTestMonarch struct{}

func (m *processOrderTestMonarch) UpdateTransaction(ctx context.Context, id string, params *monarch.UpdateTransactionParams) error {
	return nil
}

func (m *processOrderTestMonarch) UpdateSplits(ctx context.Context, id string, splits []*monarch.TransactionSplit) error {
	return nil
}

func (m *processOrderTestMonarch) GetSplits(ctx context.Context, id string) ([]*monarch.TransactionSplit, error) {
	return nil, nil
}

func (m *processOrderTestMonarch) SetTransactionTags(ctx context.Context, id string, tagIDs ...string) error {
	return nil
}

// createTestOrchestrator creates an orchestrator with mocked dependencies
func createTestOrchestrator(t *testing.T) *Orchestrator {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))

	transactionMatcher := matcher.NewMatcher(matcher.DefaultConfig())

	// Create a real splitter with a mock categorizer
	mockCat := &mockCategorizer{categoryID: "groceries", categoryName: "Groceries"}
	spl := splitter.NewSplitter(mockCat)

	// Create SimpleHandler for the orchestrator
	simpleHandler := handlers.NewSimpleHandler(
		transactionMatcher,
		spl,
		&processOrderTestMonarch{},
		logger,
	)

	return &Orchestrator{
		matcher:       transactionMatcher,
		splitter:      spl,
		simpleHandler: simpleHandler,
		logger:        logger,
	}
}

func TestMonarchAdapter_LogAPICallIncludesOrderAndTransaction(t *testing.T) {
	store := storage.NewMockRepository()
	orch := &Orchestrator{
		storage: store,
		runID:   42,
	}

	ctx := withAuditContext(context.Background(), "ORDER-AUDIT", false)
	orch.logMonarchAPICall(ctx, clients.MonarchCallEvent{
		Phase:         clients.MonarchCallPhaseCompleted,
		Method:        "Transactions.UpdateSplits",
		TransactionID: "txn-123",
		Response:      map[string]any{"ok": true},
		Duration:      150 * time.Millisecond,
	})

	calls, err := store.GetAPICallsByOrderID("ORDER-AUDIT")
	require.NoError(t, err)
	require.Len(t, calls, 1)
	assert.Equal(t, int64(42), calls[0].RunID)
	assert.Equal(t, "ORDER-AUDIT", calls[0].OrderID)
	assert.Equal(t, "txn-123", calls[0].TransactionID)
	assert.Equal(t, "Transactions.UpdateSplits", calls[0].Method)
	assert.Equal(t, "completed", calls[0].Phase)
	assert.Equal(t, int64(150), calls[0].DurationMs)
	assert.False(t, calls[0].DryRun)
	assert.Contains(t, calls[0].ResponseJSON, "ok")

	t.Run("preserves dry-run metadata and handles audit storage failure gracefully", func(t *testing.T) {
		var logBuf bytes.Buffer
		dryStore := storage.NewMockRepository()
		dryOrch := &Orchestrator{
			storage: dryStore,
			logger:  slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})),
			runID:   55,
		}
		dryCtx := withAuditContext(context.Background(), "ORDER-DRY", true)
		dryOrch.logMonarchAPICall(dryCtx, clients.MonarchCallEvent{
			Phase:         clients.MonarchCallPhaseCompleted,
			Method:        "Transactions.Get",
			TransactionID: "txn-dry",
			Response:      map[string]any{"id": "txn-dry"},
			Duration:      10 * time.Millisecond,
		})
		dryCalls, err := dryStore.GetAPICallsByOrderID("ORDER-DRY")
		require.NoError(t, err)
		require.Len(t, dryCalls, 1)
		assert.True(t, dryCalls[0].DryRun)
		assert.Equal(t, int64(55), dryCalls[0].RunID)

		dryStore.LogAPICallErr = errors.New("sqlite locked")
		txSvc := &mockMonarchClient{}
		wired := NewOrchestrator(nil, &clients.Clients{
			Monarch: &monarch.Client{Transactions: txSvc},
		}, dryStore, slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
		wired.runID = 56
		amount := -12.34
		notes := "still succeeds"
		err = wired.reconciliationClient.UpdateTransaction(dryCtx, "txn-err-audit", &monarch.UpdateTransactionParams{Amount: &amount, Notes: &notes})
		require.NoError(t, err, "audit storage error must not fail the Monarch call")
		assert.Equal(t, 1, txSvc.updateCalled)
		assert.Contains(t, logBuf.String(), "Failed to log Monarch API call")
		assert.Contains(t, logBuf.String(), "sqlite locked")
	})
}

func TestMonarchAdapter_LogAPICallRecordsIntentAndCompletion(t *testing.T) {
	store := storage.NewMockRepository()
	orch := &Orchestrator{
		storage: store,
		runID:   99,
	}

	ctx := withAuditContext(context.Background(), "ORDER-INTENT", false)
	orch.logMonarchAPICall(ctx, clients.MonarchCallEvent{
		Phase:         clients.MonarchCallPhaseIntent,
		Method:        "Transactions.Update",
		TransactionID: "txn-intent",
		Request:       map[string]any{"category": "groceries"},
	})
	orch.logMonarchAPICall(ctx, clients.MonarchCallEvent{
		Phase:         clients.MonarchCallPhaseCompleted,
		Method:        "Transactions.Update",
		TransactionID: "txn-intent",
		Response:      map[string]any{"id": "txn-intent"},
		Duration:      25 * time.Millisecond,
	})

	calls, err := store.GetAPICallsByOrderID("ORDER-INTENT")
	require.NoError(t, err)
	require.Len(t, calls, 2)
	assert.Equal(t, "intent", calls[0].Phase)
	assert.Equal(t, "completed", calls[1].Phase)
	assert.Equal(t, "txn-intent", calls[0].TransactionID)
	assert.Contains(t, calls[0].RequestJSON, "groceries")
	assert.Contains(t, calls[1].ResponseJSON, "txn-intent")
}

func TestMonarchAdapter_UpdateTransactionRetriesRetryableError(t *testing.T) {
	store := storage.NewMockRepository()
	transactions := &mockMonarchClient{
		updateErrors: []error{
			monarch.WrapError(monarch.ErrServerError, "SERVER_ERROR", "server error: 502 (Bad Gateway)"),
			nil,
		},
	}
	orch := NewOrchestrator(
		nil,
		&clients.Clients{Monarch: &monarch.Client{Transactions: transactions}},
		store,
		slog.New(slog.NewTextHandler(os.Stderr, nil)),
	)
	// Simulate Run() assigning runID after NewOrchestrator constructs the shared adapter.
	orch.runID = 100

	amount := -24.38
	notes := "Personal Care/Toiletries"
	err := orch.reconciliationClient.UpdateTransaction(
		withAuditContext(context.Background(), "ORDER-RETRY", false),
		"txn-retry",
		&monarch.UpdateTransactionParams{Amount: &amount, Notes: &notes},
	)

	require.NoError(t, err)
	assert.Equal(t, 2, transactions.updateCalled)

	calls, callErr := store.GetAPICallsByOrderID("ORDER-RETRY")
	require.NoError(t, callErr)
	require.Len(t, calls, 4)
	assert.Equal(t, int64(100), calls[0].RunID)
	assert.Equal(t, "intent", calls[0].Phase)
	assert.Equal(t, "completed", calls[1].Phase)
	assert.Contains(t, calls[1].Error, "502")
	assert.Equal(t, int64(100), calls[2].RunID)
	assert.Equal(t, "intent", calls[2].Phase)
	assert.Equal(t, "completed", calls[3].Phase)
	assert.Empty(t, calls[3].Error)
}

func TestMonarchAdapter_UpdateTransactionDoesNotRetryPermanentError(t *testing.T) {
	transactions := &mockMonarchClient{
		updateError: monarch.NewError("INVALID_REQUEST", "invalid category"),
	}
	orch := NewOrchestrator(
		nil,
		&clients.Clients{Monarch: &monarch.Client{Transactions: transactions}},
		nil,
		nil,
	)

	amount := -24.38
	notes := "Personal Care/Toiletries"
	err := orch.reconciliationClient.UpdateTransaction(
		context.Background(),
		"txn-permanent",
		&monarch.UpdateTransactionParams{Amount: &amount, Notes: &notes},
	)

	require.Error(t, err)
	assert.Equal(t, 1, transactions.updateCalled)
}

// =============================================================================
// Test: Generic Order Matching (Costco-like providers)
// =============================================================================

func TestProcessOrder_GenericMatching_Success(t *testing.T) {
	// A simple order with matching transaction should match
	orch := createTestOrchestrator(t)

	orderDate := time.Now()
	order := &mockSimpleOrder{
		id:           "ORDER-001",
		date:         orderDate,
		total:        50.00,
		subtotal:     45.00,
		tax:          5.00,
		providerName: "Costco",
		items: []providers.OrderItem{
			&mockOrderItem{name: "Milk", price: 5.00, quantity: 1},
			&mockOrderItem{name: "Bread", price: 40.00, quantity: 1},
		},
	}

	transactions := []*monarch.Transaction{
		{ID: "txn-1", Amount: -50.00, Date: toMonarchDate(orderDate)},
	}

	usedTxnIDs := make(map[string]bool)
	catCategories := []categorizer.Category{{ID: "cat-1", Name: "Groceries"}}
	monarchCategories := []*monarch.TransactionCategory{{ID: "cat-1", Name: "Groceries"}}
	opts := Options{DryRun: true}

	processed, skipped, err := orch.processOrder(
		context.Background(),
		order,
		transactions,
		usedTxnIDs,
		catCategories,
		monarchCategories,
		opts,
	)

	assert.NoError(t, err)
	assert.True(t, processed, "Order should be marked as processed")
	assert.False(t, skipped)
	assert.True(t, usedTxnIDs["txn-1"], "Transaction should be marked as used after matching")
}

func TestProcessOrder_GenericMatching_NoMatch(t *testing.T) {
	// Order with no matching transaction returns error
	orch := createTestOrchestrator(t)

	orderDate := time.Now()
	order := &mockSimpleOrder{
		id:           "ORDER-002",
		date:         orderDate,
		total:        50.00,
		subtotal:     45.00,
		tax:          5.00,
		providerName: "Costco",
		items:        []providers.OrderItem{&mockOrderItem{name: "Item", price: 45.00, quantity: 1}},
	}

	// Transaction with wrong amount
	transactions := []*monarch.Transaction{
		{ID: "txn-1", Amount: -100.00, Date: toMonarchDate(orderDate)},
	}

	usedTxnIDs := make(map[string]bool)
	opts := Options{DryRun: true}

	processed, skipped, err := orch.processOrder(
		context.Background(),
		order,
		transactions,
		usedTxnIDs,
		nil, nil,
		opts,
	)

	require.NoError(t, err)
	assert.False(t, processed)
	assert.True(t, skipped)
	assert.False(t, usedTxnIDs["txn-1"])
}

func TestProcessOrder_GenericMatching_DateTolerance(t *testing.T) {
	// Orders within date tolerance should match
	orch := createTestOrchestrator(t)

	orderDate := time.Now()
	// Transaction is 3 days after order (within 5 day tolerance)
	txnDate := orderDate.AddDate(0, 0, 3)

	order := &mockSimpleOrder{
		id:           "ORDER-003",
		date:         orderDate,
		total:        75.00,
		subtotal:     70.00,
		tax:          5.00,
		providerName: "Costco",
		items:        []providers.OrderItem{&mockOrderItem{name: "Item", price: 70.00, quantity: 1}},
	}

	transactions := []*monarch.Transaction{
		{ID: "txn-1", Amount: -75.00, Date: toMonarchDate(txnDate)},
	}

	usedTxnIDs := make(map[string]bool)
	opts := Options{DryRun: true}

	_, _, err := orch.processOrder(
		context.Background(),
		order,
		transactions,
		usedTxnIDs,
		nil, nil,
		opts,
	)

	assert.True(t, usedTxnIDs["txn-1"], "Transaction within date tolerance should match")
	assert.NoError(t, err)
}

func TestProcessOrder_GenericMatching_OutsideDateTolerance(t *testing.T) {
	// Orders outside date tolerance should NOT match
	orch := createTestOrchestrator(t)

	orderDate := time.Now()
	// Transaction is 10 days after order (outside 5 day tolerance)
	txnDate := orderDate.AddDate(0, 0, 10)

	order := &mockSimpleOrder{
		id:           "ORDER-004",
		date:         orderDate,
		total:        75.00,
		subtotal:     70.00,
		tax:          5.00,
		providerName: "Costco",
		items:        []providers.OrderItem{&mockOrderItem{name: "Item", price: 70.00, quantity: 1}},
	}

	transactions := []*monarch.Transaction{
		{ID: "txn-1", Amount: -75.00, Date: toMonarchDate(txnDate)},
	}

	usedTxnIDs := make(map[string]bool)
	opts := Options{DryRun: true}

	processed, skipped, err := orch.processOrder(
		context.Background(),
		order,
		transactions,
		usedTxnIDs,
		nil, nil,
		opts,
	)

	require.NoError(t, err)
	assert.False(t, processed)
	assert.True(t, skipped)
	assert.False(t, usedTxnIDs["txn-1"], "Transaction outside date tolerance should not match")
}

func TestProcessOrder_GenericMatching_AmountTolerance(t *testing.T) {
	// Orders within amount tolerance should match
	orch := createTestOrchestrator(t)

	orderDate := time.Now()
	order := &mockSimpleOrder{
		id:           "ORDER-005",
		date:         orderDate,
		total:        50.00,
		subtotal:     45.00,
		tax:          5.00,
		providerName: "Costco",
		items:        []providers.OrderItem{&mockOrderItem{name: "Item", price: 45.00, quantity: 1}},
	}

	// Transaction is $0.005 off (within $0.01 tolerance)
	transactions := []*monarch.Transaction{
		{ID: "txn-1", Amount: -50.005, Date: toMonarchDate(orderDate)},
	}

	usedTxnIDs := make(map[string]bool)
	opts := Options{DryRun: true}

	_, _, _ = orch.processOrder(
		context.Background(),
		order,
		transactions,
		usedTxnIDs,
		nil, nil,
		opts,
	)

	assert.True(t, usedTxnIDs["txn-1"], "Transaction within amount tolerance should match")
}

func TestProcessOrder_GenericMatching_TransactionAlreadyUsed(t *testing.T) {
	// Already-used transactions should not be matched again
	orch := createTestOrchestrator(t)

	orderDate := time.Now()
	order := &mockSimpleOrder{
		id:           "ORDER-006",
		date:         orderDate,
		total:        50.00,
		subtotal:     45.00,
		tax:          5.00,
		providerName: "Costco",
		items:        []providers.OrderItem{&mockOrderItem{name: "Item", price: 45.00, quantity: 1}},
	}

	transactions := []*monarch.Transaction{
		{ID: "txn-1", Amount: -50.00, Date: toMonarchDate(orderDate)},
	}

	// Mark transaction as already used
	usedTxnIDs := map[string]bool{"txn-1": true}
	opts := Options{DryRun: true}

	processed, skipped, err := orch.processOrder(
		context.Background(),
		order,
		transactions,
		usedTxnIDs,
		nil, nil,
		opts,
	)

	require.NoError(t, err)
	assert.False(t, processed)
	assert.True(t, skipped)
	assert.True(t, usedTxnIDs["txn-1"])
}

type mockMonarchTagService struct {
	tags         []*monarch.Tag
	listErr      error
	createTag    *monarch.Tag
	createErr    error
	setTagErrors []error
	setCalls     int
	lastSetID    string
	lastSetTags  []string
}

func (m *mockMonarchTagService) List(context.Context) ([]*monarch.Tag, error) {
	return m.tags, m.listErr
}

func (m *mockMonarchTagService) Create(_ context.Context, name, color string) (*monarch.Tag, error) {
	if m.createErr != nil {
		return nil, m.createErr
	}
	if m.createTag != nil {
		return m.createTag, nil
	}
	return &monarch.Tag{ID: "new-tag", Name: name, Color: color}, nil
}

func (m *mockMonarchTagService) SetTransactionTags(_ context.Context, id string, tagIDs ...string) error {
	m.setCalls++
	m.lastSetID = id
	m.lastSetTags = append([]string(nil), tagIDs...)
	if len(m.setTagErrors) >= m.setCalls && m.setTagErrors[m.setCalls-1] != nil {
		return m.setTagErrors[m.setCalls-1]
	}
	return nil
}

func TestMonarchAdapter_TagOperationsAndRetry(t *testing.T) {
	store := storage.NewMockRepository()
	tagSvc := &mockMonarchTagService{
		tags: []*monarch.Tag{{ID: "t-1", Name: "itemized"}},
		setTagErrors: []error{
			monarch.WrapError(monarch.ErrServerError, "SERVER_ERROR", "server error: 502 (Bad Gateway)"),
			nil,
		},
	}
	orch := NewOrchestrator(
		nil,
		&clients.Clients{Monarch: &monarch.Client{Tags: tagSvc}},
		store,
		reconciliationTestLogger(),
	)
	orch.runID = 77

	ctx := withAuditContext(context.Background(), "ORDER-TAG-RETRY", false)

	tags, err := orch.tagClient.ListTags(ctx)
	require.NoError(t, err)
	require.Len(t, tags, 1)

	created, err := orch.tagClient.CreateTag(ctx, "itemized", "")
	require.NoError(t, err)
	assert.Equal(t, "new-tag", created.ID)
	assert.NotEmpty(t, created.Color)

	err = orch.reconciliationClient.SetTransactionTags(ctx, "txn-tag-1", "user-tag", "new-tag")
	require.NoError(t, err)
	assert.Equal(t, 2, tagSvc.setCalls, "should retry transient 502 once")
	assert.Equal(t, "txn-tag-1", tagSvc.lastSetID)
	assert.Equal(t, []string{"user-tag", "new-tag"}, tagSvc.lastSetTags)

	calls, err := store.GetAPICallsByOrderID("ORDER-TAG-RETRY")
	require.NoError(t, err)
	assert.Len(t, calls, 6, "2 for CreateTag + 4 for two SetTransactionTags attempts (ListTags uses provider_fetch_logs)")
}

type retryTagService struct {
	listErrors   []error
	createErrors []error
	listCalls    int
	createCalls  int
}

func (r *retryTagService) List(context.Context) ([]*monarch.Tag, error) {
	r.listCalls++
	if len(r.listErrors) >= r.listCalls && r.listErrors[r.listCalls-1] != nil {
		return nil, r.listErrors[r.listCalls-1]
	}
	return []*monarch.Tag{{ID: "t1", Name: "itemized"}}, nil
}

func (r *retryTagService) Create(_ context.Context, name, color string) (*monarch.Tag, error) {
	r.createCalls++
	if len(r.createErrors) >= r.createCalls && r.createErrors[r.createCalls-1] != nil {
		return nil, r.createErrors[r.createCalls-1]
	}
	return &monarch.Tag{ID: "t-created", Name: name, Color: color}, nil
}

func (r *retryTagService) SetTransactionTags(context.Context, string, ...string) error {
	return nil
}

func TestMonarchAdapter_ListAndCreateTagRetryAndNilGuard(t *testing.T) {
	nilAdapter := clients.NewMonarchAdapter(nil, clients.MonarchAdapterOptions{})
	_, err := nilAdapter.ListTags(context.Background())
	require.Error(t, err)
	_, err = nilAdapter.CreateTag(context.Background(), "itemized", "")
	require.Error(t, err)
	require.NoError(t, nilAdapter.SetTransactionTags(context.Background(), "txn-1", "tag-1"))

	svc := &retryTagService{
		listErrors: []error{
			monarch.WrapError(monarch.ErrServerError, "SERVER_ERROR", "server error: 503 (Service Unavailable)"),
			nil,
		},
		createErrors: []error{
			monarch.WrapError(monarch.ErrServerError, "SERVER_ERROR", "server error: 502 (Bad Gateway)"),
			nil,
		},
	}
	orch := NewOrchestrator(
		nil,
		&clients.Clients{Monarch: &monarch.Client{Tags: svc}},
		nil,
		reconciliationTestLogger(),
	)

	tags, err := orch.tagClient.ListTags(context.Background())
	require.NoError(t, err)
	require.Len(t, tags, 1)
	assert.Equal(t, 2, svc.listCalls)

	created, err := orch.tagClient.CreateTag(context.Background(), "itemized", "#123456")
	require.NoError(t, err)
	assert.Equal(t, "t-created", created.ID)
	assert.Equal(t, 2, svc.createCalls)
}

type mockHouseholdClient struct {
	household *monarch.Household
	err       error
	calls     int
}

func (m *mockHouseholdClient) GetHousehold(context.Context) (*monarch.Household, error) {
	m.calls++
	return m.household, m.err
}

func TestOrchestrator_ResolveOwner(t *testing.T) {
	hhClient := &mockHouseholdClient{
		household: &monarch.Household{
			ID:   "hh-1",
			Name: "Home",
			Users: []*monarch.HouseholdUser{
				{ID: "u-1", DisplayName: "Erick", Email: "erick@example.com"},
				{ID: "u-2", DisplayName: "Jane", Email: "jane@example.com"},
			},
		},
	}

	orch := &Orchestrator{
		householdClient: hhClient,
		logger:          reconciliationTestLogger(),
	}

	// Empty owner leaves OwnerUserID nil without calling Monarch
	label, err := orch.resolveOwner(context.Background(), Options{DryRun: true})
	require.NoError(t, err)
	assert.Equal(t, "", label)
	assert.Nil(t, orch.syncMeta.OwnerUserID)
	assert.Equal(t, 0, hhClient.calls)

	// Shared resolves without calling Monarch
	label, err = orch.resolveOwner(context.Background(), Options{Owner: "shared", DryRun: true})
	require.NoError(t, err)
	assert.Equal(t, "Shared", label)
	require.NotNil(t, orch.syncMeta.OwnerUserID)
	assert.Equal(t, "", *orch.syncMeta.OwnerUserID)
	assert.Equal(t, 0, hhClient.calls)

	// Valid member resolves even in DryRun
	label, err = orch.resolveOwner(context.Background(), Options{Owner: "Jane", DryRun: true})
	require.NoError(t, err)
	assert.Equal(t, "Jane (jane@example.com)", label)
	require.NotNil(t, orch.syncMeta.OwnerUserID)
	assert.Equal(t, "u-2", *orch.syncMeta.OwnerUserID)
	assert.Equal(t, 1, hhClient.calls)

	// Unknown member fails fast in DryRun
	_, err = orch.resolveOwner(context.Background(), Options{Owner: "Nobody", DryRun: true})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `unknown Monarch owner "Nobody"`)
}

type retryHouseholdService struct {
	errs  []error
	calls int
}

func (r *retryHouseholdService) Get(context.Context) (*monarch.Household, error) {
	r.calls++
	if len(r.errs) >= r.calls && r.errs[r.calls-1] != nil {
		return nil, r.errs[r.calls-1]
	}
	return &monarch.Household{ID: "hh-1", Name: "Home"}, nil
}

func TestMonarchAdapter_GetHouseholdRetryAndNilGuard(t *testing.T) {
	nilAdapter := clients.NewMonarchAdapter(nil, clients.MonarchAdapterOptions{})
	_, err := nilAdapter.GetHousehold(context.Background())
	require.Error(t, err)

	store := storage.NewMockRepository()
	svc := &retryHouseholdService{
		errs: []error{
			monarch.WrapError(monarch.ErrServerError, "SERVER_ERROR", "server error: 502 (Bad Gateway)"),
			nil,
		},
	}
	orch := NewOrchestrator(
		nil,
		&clients.Clients{Monarch: &monarch.Client{Household: svc}},
		store,
		reconciliationTestLogger(),
	)

	ctx := withAuditContext(context.Background(), "ORDER-HH", false)
	hh, err := orch.householdClient.GetHousehold(ctx)
	require.NoError(t, err)
	assert.Equal(t, "hh-1", hh.ID)
	assert.Equal(t, 2, svc.calls)
	calls, err := store.GetAPICallsByOrderID("ORDER-HH")
	require.NoError(t, err)
	assert.Empty(t, calls, "Household.Get uses provider_fetch_logs rather than api_calls")
}

func TestConvertOrderItemsAndSplitsPreserveSKU(t *testing.T) {
	items := convertOrderItems([]providers.OrderItem{
		&mockOrderItem{name: "Kirkland Coffee", price: 15.99, quantity: 1, sku: " 1553261 "},
	})
	require.Len(t, items, 1)
	assert.Equal(t, "1553261", items[0].SKU)

	splits := convertSplitsWithDetails(
		[]*monarch.TransactionSplit{
			{CategoryID: "cat-groc", Amount: -15.99, Notes: "Groceries:\n- Kirkland Coffee $15.99"},
		},
		&handlers.ProcessResult{
			CategorizedItems: []categorizer.Item{
				{Name: "Kirkland Coffee", Price: 15.99, Quantity: 1, SKU: " 1553261 "},
			},
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "Kirkland Coffee", CategoryID: "cat-groc", CategoryName: "Groceries"},
			},
		},
	)
	require.Len(t, splits, 1)
	require.Len(t, splits[0].Items, 1)
	assert.Equal(t, "1553261", splits[0].Items[0].SKU)
}

type isProcessedOnlyRepo struct {
	*storage.MockRepository
	processed bool
	err       error
}

func (r *isProcessedOnlyRepo) GetRecord(string) (*storage.ProcessingRecord, error) {
	r.GetRecordCalled = true
	return nil, nil
}

func (r *isProcessedOnlyRepo) IsProcessed(string) (bool, error) {
	r.IsProcessedCalled = true
	return r.processed, r.err
}

func TestProcessOrderWithReport_IsProcessedErrorFailsClosed(t *testing.T) {
	testenv.Isolate(t)

	dedupErr := errors.New("sqlite busy")
	orderDate := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name        string
		processed   bool
		err         error
		wantSkipped bool
		wantOutcome OrderOutcome
		wantReason  string
	}{
		{
			name:        "returns error and skips Monarch write when IsProcessed fails",
			processed:   false,
			err:         dedupErr,
			wantSkipped: false,
			wantOutcome: OutcomeError,
			wantReason:  "check processing status: sqlite busy",
		},
		{
			name:        "skips already processed order when IsProcessed returns true without error",
			processed:   true,
			err:         nil,
			wantSkipped: true,
			wantOutcome: OutcomeSkippedProcessed,
			wantReason:  "already processed",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := &isProcessedOnlyRepo{
				MockRepository: storage.NewMockRepository(),
				processed:      tc.processed,
				err:            tc.err,
			}
			hm := &stubHandlerMonarch{}
			orch := newReviewTestOrchestrator(store, &stubLLMChat{
				response: `{"categorizations":[{"item_name":"Coffee","category_id":"groc","category_name":"Groceries","confidence":0.95}]}`,
			}, hm, nil)

			order := &mockSimpleOrder{
				id:           "ORD-ISPROC-1",
				date:         orderDate,
				total:        20.00,
				subtotal:     20.00,
				providerName: "Costco",
				items:        []providers.OrderItem{&mockOrderItem{name: "Coffee", price: 20.00, quantity: 1}},
			}
			txns := []*monarch.Transaction{
				{ID: "txn-1", Amount: -20.00, Date: toMonarchDate(orderDate)},
			}
			used := make(map[string]bool)

			processed, skipped, report, err := orch.processOrderWithReport(
				context.Background(),
				order,
				txns,
				used,
				reviewTestCatList,
				reviewTestMonarchCats,
				Options{},
			)

			assert.True(t, store.GetRecordCalled)
			assert.True(t, store.IsProcessedCalled)
			assert.False(t, processed)
			assert.Equal(t, tc.wantSkipped, skipped)
			require.NotNil(t, report)
			assert.Equal(t, tc.wantOutcome, report.Outcome)
			assert.Equal(t, tc.wantReason, report.Reason)
			assert.Empty(t, hm.updatedTxnID)
			assert.False(t, used["txn-1"])
			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
				assert.Contains(t, err.Error(), "check processing status")
			} else {
				require.NoError(t, err)
			}
		})
	}
}
