package sync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockOrder is a minimal Order implementation for testing
type mockOrder struct {
	id    string
	date  time.Time
	total float64
}

func (m *mockOrder) GetID() string                   { return m.id }
func (m *mockOrder) GetDate() time.Time              { return m.date }
func (m *mockOrder) GetTotal() float64               { return m.total }
func (m *mockOrder) GetSubtotal() float64            { return 0 }
func (m *mockOrder) GetTax() float64                 { return 0 }
func (m *mockOrder) GetTip() float64                 { return 0 }
func (m *mockOrder) GetFees() float64                { return 0 }
func (m *mockOrder) GetItems() []providers.OrderItem { return nil }
func (m *mockOrder) GetProviderName() string         { return "test" }
func (m *mockOrder) GetRawData() interface{}         { return nil }

// mockMonarchClient simulates the Monarch client for testing
type mockMonarchClient struct {
	updateCalled    int
	deleteCalled    int
	updateError     error
	updateErrors    []error
	deleteError     error
	deleteFailAfter int // Fail after N deletes (for partial failure testing)
}

// mockTransactionQueryBuilder implements monarch.TransactionQueryBuilder
type mockTransactionQueryBuilder struct{}

func (m *mockTransactionQueryBuilder) Between(start, end time.Time) monarch.TransactionQueryBuilder {
	return m
}
func (m *mockTransactionQueryBuilder) WithAccounts(accountIDs ...string) monarch.TransactionQueryBuilder {
	return m
}
func (m *mockTransactionQueryBuilder) WithCategories(categoryIDs ...string) monarch.TransactionQueryBuilder {
	return m
}
func (m *mockTransactionQueryBuilder) WithTags(tagIDs ...string) monarch.TransactionQueryBuilder {
	return m
}
func (m *mockTransactionQueryBuilder) WithMinAmount(amount float64) monarch.TransactionQueryBuilder {
	return m
}
func (m *mockTransactionQueryBuilder) WithMaxAmount(amount float64) monarch.TransactionQueryBuilder {
	return m
}
func (m *mockTransactionQueryBuilder) WithMerchant(merchant string) monarch.TransactionQueryBuilder {
	return m
}
func (m *mockTransactionQueryBuilder) Search(query string) monarch.TransactionQueryBuilder {
	return m
}
func (m *mockTransactionQueryBuilder) Limit(limit int) monarch.TransactionQueryBuilder {
	return m
}
func (m *mockTransactionQueryBuilder) Offset(offset int) monarch.TransactionQueryBuilder {
	return m
}
func (m *mockTransactionQueryBuilder) Execute(ctx context.Context) (*monarch.TransactionList, error) {
	return nil, nil
}
func (m *mockTransactionQueryBuilder) Stream(ctx context.Context) (<-chan *monarch.Transaction, <-chan error) {
	return nil, nil
}

// Query returns a mock query builder
func (m *mockMonarchClient) Query() monarch.TransactionQueryBuilder {
	return &mockTransactionQueryBuilder{}
}

// Get retrieves a transaction (returns nil for mock)
func (m *mockMonarchClient) Get(ctx context.Context, id string) (*monarch.TransactionDetails, error) {
	return nil, nil
}

// Create is not used in consolidator
func (m *mockMonarchClient) Create(ctx context.Context, params *monarch.CreateTransactionParams) (*monarch.Transaction, error) {
	return nil, nil
}

// Update updates a transaction
func (m *mockMonarchClient) Update(ctx context.Context, id string, params *monarch.UpdateTransactionParams) (*monarch.Transaction, error) {
	m.updateCalled++
	if len(m.updateErrors) >= m.updateCalled && m.updateErrors[m.updateCalled-1] != nil {
		return nil, m.updateErrors[m.updateCalled-1]
	}
	if m.updateError != nil {
		return nil, m.updateError
	}

	// Return updated transaction
	return &monarch.Transaction{
		ID:     id,
		Amount: *params.Amount,
		Notes:  *params.Notes,
	}, nil
}

// Delete deletes a transaction
func (m *mockMonarchClient) Delete(ctx context.Context, id string) error {
	m.deleteCalled++
	if m.deleteFailAfter > 0 && m.deleteCalled > m.deleteFailAfter {
		return fmt.Errorf("mock delete error after %d deletions", m.deleteFailAfter)
	}
	if m.deleteError != nil {
		return m.deleteError
	}
	return nil
}

// GetSummary is not used in consolidator
func (m *mockMonarchClient) GetSummary(ctx context.Context) (*monarch.TransactionSummary, error) {
	return nil, nil
}

// GetSplits is not used in consolidator
func (m *mockMonarchClient) GetSplits(ctx context.Context, id string) ([]*monarch.TransactionSplit, error) {
	return nil, nil
}

// UpdateSplits updates transaction splits
func (m *mockMonarchClient) UpdateSplits(ctx context.Context, id string, splits []*monarch.TransactionSplit) error {
	return nil
}

// mockTransactionCategoryService implements monarch.TransactionCategoryService
type mockTransactionCategoryService struct{}

func (m *mockTransactionCategoryService) List(ctx context.Context) ([]*monarch.TransactionCategory, error) {
	return nil, nil
}

func (m *mockTransactionCategoryService) Create(ctx context.Context, params *monarch.CreateCategoryParams) (*monarch.TransactionCategory, error) {
	return nil, nil
}

func (m *mockTransactionCategoryService) Delete(ctx context.Context, categoryID string) error {
	return nil
}

func (m *mockTransactionCategoryService) DeleteMultiple(ctx context.Context, categoryIDs ...string) error {
	return nil
}

func (m *mockTransactionCategoryService) GetGroups(ctx context.Context) ([]*monarch.CategoryGroup, error) {
	return nil, nil
}

// Categories returns mock category service
func (m *mockMonarchClient) Categories() monarch.TransactionCategoryService {
	return &mockTransactionCategoryService{}
}

// TestConsolidator_ConsolidateTransactions tests transaction consolidation
func TestConsolidator_ConsolidateTransactions(t *testing.T) {
	ctx := context.Background()
	logger := slog.Default()

	t.Run("consolidates two transactions successfully", func(t *testing.T) {
		mockClient := &mockMonarchClient{}
		client := &monarch.Client{
			Transactions: mockClient,
		}
		consolidator := NewConsolidator(client, logger, nil, 0)

		order := &mockOrder{
			id:    "ORDER123",
			date:  time.Now(),
			total: 126.98,
		}

		transactions := []*monarch.Transaction{
			{ID: "txn1", Amount: -118.67},
			{ID: "txn2", Amount: -8.31},
		}

		result, err := consolidator.ConsolidateTransactions(ctx, transactions, order, false)
		require.NoError(t, err)

		// Verify result
		assert.NotNil(t, result.ConsolidatedTransaction)
		assert.Equal(t, "txn1", result.ConsolidatedTransaction.ID)
		assert.Equal(t, -126.98, result.ConsolidatedTransaction.Amount)
		assert.Contains(t, result.ConsolidatedTransaction.Notes, "Multi-delivery order")
		assert.Contains(t, result.ConsolidatedTransaction.Notes, "2 charges")
		assert.Nil(t, result.FailedDeletions)

		// Verify API calls
		assert.Equal(t, 1, mockClient.updateCalled, "Should update primary transaction")
		assert.Equal(t, 1, mockClient.deleteCalled, "Should delete extra transaction")
	})

	t.Run("consolidates three transactions", func(t *testing.T) {
		mockClient := &mockMonarchClient{}
		client := &monarch.Client{
			Transactions: mockClient,
		}
		consolidator := NewConsolidator(client, logger, nil, 0)

		order := &mockOrder{
			id:    "ORDER456",
			total: 100.00,
		}

		transactions := []*monarch.Transaction{
			{ID: "txn1", Amount: -50.00},
			{ID: "txn2", Amount: -30.00},
			{ID: "txn3", Amount: -20.00},
		}

		result, err := consolidator.ConsolidateTransactions(ctx, transactions, order, false)
		require.NoError(t, err)

		assert.Equal(t, "txn1", result.ConsolidatedTransaction.ID)
		assert.Equal(t, -100.00, result.ConsolidatedTransaction.Amount)
		assert.Nil(t, result.FailedDeletions)

		assert.Equal(t, 1, mockClient.updateCalled)
		assert.Equal(t, 2, mockClient.deleteCalled, "Should delete 2 extra transactions")
	})

	t.Run("dry-run mode does not call API", func(t *testing.T) {
		mockClient := &mockMonarchClient{}
		client := &monarch.Client{
			Transactions: mockClient,
		}
		consolidator := NewConsolidator(client, logger, nil, 0)

		order := &mockOrder{
			id:    "ORDER789",
			total: 126.98,
		}

		transactions := []*monarch.Transaction{
			{ID: "txn1", Amount: -118.67},
			{ID: "txn2", Amount: -8.31},
		}

		result, err := consolidator.ConsolidateTransactions(ctx, transactions, order, true) // DRY RUN
		require.NoError(t, err)

		// Should return updated transaction (dry-run copy)
		assert.NotNil(t, result.ConsolidatedTransaction)
		assert.Equal(t, -126.98, result.ConsolidatedTransaction.Amount)

		// Should NOT call API
		assert.Equal(t, 0, mockClient.updateCalled, "Should not update in dry-run")
		assert.Equal(t, 0, mockClient.deleteCalled, "Should not delete in dry-run")
	})

	t.Run("resumed consolidation preserves the original charge note", func(t *testing.T) {
		mockClient := &mockMonarchClient{}
		client := &monarch.Client{Transactions: mockClient}
		consolidator := NewConsolidator(client, logger, nil, 0)
		originalNote := "Multi-delivery order (2 charges: $6.06, $64.22)"

		order := &mockOrder{id: "RESUME", total: 70.28}
		transactions := []*monarch.Transaction{
			{ID: "primary", Amount: -70.28, Notes: originalNote},
			{ID: "extra", Amount: -64.22},
		}

		result, err := consolidator.ConsolidateTransactions(ctx, transactions, order, true)

		require.NoError(t, err)
		assert.Equal(t, originalNote, result.ConsolidatedTransaction.Notes)
		assert.NotContains(t, result.ConsolidatedTransaction.Notes, "$70.28")
	})

	t.Run("handles positive transaction amounts (returns)", func(t *testing.T) {
		mockClient := &mockMonarchClient{}
		client := &monarch.Client{
			Transactions: mockClient,
		}
		consolidator := NewConsolidator(client, logger, nil, 0)

		order := &mockOrder{
			id:    "ORDER999",
			total: -126.98, // Negative order total (return)
		}

		transactions := []*monarch.Transaction{
			{ID: "txn1", Amount: 118.67}, // Positive (return)
			{ID: "txn2", Amount: 8.31},   // Positive (return)
		}

		result, err := consolidator.ConsolidateTransactions(ctx, transactions, order, false)
		require.NoError(t, err)

		// Should match sign of primary transaction (positive)
		assert.Equal(t, 126.98, result.ConsolidatedTransaction.Amount)
	})

	t.Run("single transaction - no consolidation needed", func(t *testing.T) {
		mockClient := &mockMonarchClient{}
		client := &monarch.Client{
			Transactions: mockClient,
		}
		consolidator := NewConsolidator(client, logger, nil, 0)

		order := &mockOrder{
			id:    "ORDER111",
			total: 100.00,
		}

		transactions := []*monarch.Transaction{
			{ID: "txn1", Amount: -100.00},
		}

		result, err := consolidator.ConsolidateTransactions(ctx, transactions, order, false)
		require.NoError(t, err)

		// Should return original transaction without modifications
		assert.Equal(t, "txn1", result.ConsolidatedTransaction.ID)
		assert.Nil(t, result.FailedDeletions)

		// Should not call API
		assert.Equal(t, 0, mockClient.updateCalled)
		assert.Equal(t, 0, mockClient.deleteCalled)
	})

	t.Run("error - no transactions provided", func(t *testing.T) {
		mockClient := &mockMonarchClient{}
		client := &monarch.Client{
			Transactions: mockClient,
		}
		consolidator := NewConsolidator(client, logger, nil, 0)

		order := &mockOrder{id: "ORDER", total: 100}
		transactions := []*monarch.Transaction{}

		_, err := consolidator.ConsolidateTransactions(ctx, transactions, order, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no transactions to consolidate")
	})

	t.Run("error - update fails", func(t *testing.T) {
		mockClient := &mockMonarchClient{
			updateError: fmt.Errorf("API error"),
		}
		client := &monarch.Client{
			Transactions: mockClient,
		}
		consolidator := NewConsolidator(client, logger, nil, 0)

		order := &mockOrder{total: 126.98}
		transactions := []*monarch.Transaction{
			{ID: "txn1", Amount: -118.67},
			{ID: "txn2", Amount: -8.31},
		}

		_, err := consolidator.ConsolidateTransactions(ctx, transactions, order, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to update primary transaction")
	})

	t.Run("retries a transient primary update timeout", func(t *testing.T) {
		mockClient := &mockMonarchClient{
			updateErrors: []error{
				&url.Error{Op: "Post", URL: "https://api.monarch.com/graphql", Err: context.DeadlineExceeded},
				nil,
			},
		}
		client := &monarch.Client{Transactions: mockClient}
		consolidator := NewConsolidator(client, logger, nil, 0)

		order := &mockOrder{id: "RETRY-UPDATE", total: 70.28}
		transactions := []*monarch.Transaction{
			{ID: "txn1", Amount: -6.06},
			{ID: "txn2", Amount: -64.22},
		}

		result, err := consolidator.ConsolidateTransactions(ctx, transactions, order, false)

		require.NoError(t, err)
		assert.Equal(t, 2, mockClient.updateCalled)
		assert.Equal(t, 1, mockClient.deleteCalled)
		assert.Equal(t, -70.28, result.ConsolidatedTransaction.Amount)
	})

	t.Run("partial failure - some deletions fail", func(t *testing.T) {
		mockClient := &mockMonarchClient{
			deleteFailAfter: 1, // First delete succeeds, second fails
		}
		client := &monarch.Client{
			Transactions: mockClient,
		}
		consolidator := NewConsolidator(client, logger, nil, 0)

		order := &mockOrder{total: 100.00}
		transactions := []*monarch.Transaction{
			{ID: "txn1", Amount: -50.00},
			{ID: "txn2", Amount: -30.00},
			{ID: "txn3", Amount: -20.00},
		}

		result, err := consolidator.ConsolidateTransactions(ctx, transactions, order, false)
		require.NoError(t, err, "Should not fail on partial deletion failure")

		// Update should succeed
		assert.NotNil(t, result.ConsolidatedTransaction)
		assert.Equal(t, "txn1", result.ConsolidatedTransaction.ID)

		// Should report failed deletion
		assert.NotNil(t, result.FailedDeletions)
		assert.Len(t, result.FailedDeletions, 1, "Should report 1 failed deletion")
		assert.Equal(t, "txn3", result.FailedDeletions[0])

		// Should have attempted all deletes
		assert.Equal(t, 1, mockClient.updateCalled)
		assert.Equal(t, 2, mockClient.deleteCalled)
	})

	t.Run("skips transactions with splits", func(t *testing.T) {
		mockClient := &mockMonarchClient{}
		client := &monarch.Client{
			Transactions: mockClient,
		}
		consolidator := NewConsolidator(client, logger, nil, 0)

		order := &mockOrder{total: 126.98}
		transactions := []*monarch.Transaction{
			{ID: "txn1", Amount: -118.67},
			{ID: "txn2", Amount: -8.31, HasSplits: true}, // Has splits - should not delete
		}

		result, err := consolidator.ConsolidateTransactions(ctx, transactions, order, false)
		require.NoError(t, err)

		// Should report failed deletion
		assert.Len(t, result.FailedDeletions, 1)
		assert.Equal(t, "txn2", result.FailedDeletions[0])

		// Should only call update, not delete
		assert.Equal(t, 1, mockClient.updateCalled)
		assert.Equal(t, 0, mockClient.deleteCalled, "Should not delete transaction with splits")
	})

	t.Run("preserves and deduplicates user tags across merged transactions", func(t *testing.T) {
		mockClient := &mockMonarchClient{}
		client := &monarch.Client{
			Transactions: mockClient,
		}
		consolidator := NewConsolidator(client, logger, nil, 0)

		order := &mockOrder{
			id:    "ORDER-TAGS",
			date:  time.Now(),
			total: 126.98,
		}
		transactions := []*monarch.Transaction{
			{
				ID:     "txn1",
				Amount: -118.67,
				Tags:   []*monarch.Tag{{ID: "tag-user", Name: "Household"}, {ID: "tag-shared", Name: "Shared"}},
			},
			{
				ID:     "txn2",
				Amount: -8.31,
				Tags:   []*monarch.Tag{{ID: "tag-shared", Name: "Shared"}, {ID: "tag-extra", Name: "Trip"}},
			},
		}

		result, err := consolidator.ConsolidateTransactions(ctx, transactions, order, false)
		require.NoError(t, err)
		require.NotNil(t, result.ConsolidatedTransaction)
		require.Len(t, result.ConsolidatedTransaction.Tags, 3)
		assert.Equal(t, "tag-user", result.ConsolidatedTransaction.Tags[0].ID)
		assert.Equal(t, "tag-shared", result.ConsolidatedTransaction.Tags[1].ID)
		assert.Equal(t, "tag-extra", result.ConsolidatedTransaction.Tags[2].ID)
	})
}

// TestConsolidator_buildConsolidationNote tests note generation
func TestConsolidator_buildConsolidationNote(t *testing.T) {
	consolidator := NewConsolidator(nil, nil, nil, 0)

	t.Run("two charges", func(t *testing.T) {
		transactions := []*monarch.Transaction{
			{Amount: -118.67},
			{Amount: -8.31},
		}

		note := consolidator.buildConsolidationNote(transactions)
		assert.Equal(t, "Multi-delivery order (2 charges: $118.67, $8.31)", note)
	})

	t.Run("three charges", func(t *testing.T) {
		transactions := []*monarch.Transaction{
			{Amount: -50.00},
			{Amount: -30.00},
			{Amount: -20.00},
		}

		note := consolidator.buildConsolidationNote(transactions)
		assert.Equal(t, "Multi-delivery order (3 charges: $50.00, $30.00, $20.00)", note)
	})

	t.Run("positive amounts (returns)", func(t *testing.T) {
		transactions := []*monarch.Transaction{
			{Amount: 118.67},
			{Amount: 8.31},
		}

		note := consolidator.buildConsolidationNote(transactions)
		assert.Equal(t, "Multi-delivery order (2 charges: $118.67, $8.31)", note)
	})

	t.Run("empty transactions", func(t *testing.T) {
		transactions := []*monarch.Transaction{}

		note := consolidator.buildConsolidationNote(transactions)
		assert.Equal(t, "", note)
	})
}

func TestReviewFindings_ConsolidatorWritesExtraTagsBeforeDelete(t *testing.T) {
	ctx := context.Background()

	t.Run("persists extra transaction tags onto primary via SetTransactionTags before deleting extras", func(t *testing.T) {
		var callOrder []string
		txSvc := &orderTrackingMonarchTxService{
			mockMonarchClient: &mockMonarchClient{},
			onUpdate:          func(id string) { callOrder = append(callOrder, "update:"+id) },
			onDelete:          func(id string) { callOrder = append(callOrder, "delete:"+id) },
		}
		tagSvc := &mockMonarchTagService{}
		client := &monarch.Client{
			Transactions: txSvc,
			Tags:         &trackingTagService{mockMonarchTagService: tagSvc, onSet: func(id string) { callOrder = append(callOrder, "set_tags:"+id) }},
		}
		consolidator := NewConsolidator(client, reconciliationTestLogger(), nil, 0)

		txns := []*monarch.Transaction{
			{ID: "p1", Amount: -50.00, Tags: []*monarch.Tag{{ID: "tag-primary"}}},
			{ID: "e1", Amount: -25.00, Tags: []*monarch.Tag{{ID: "tag-extra"}}},
		}
		res, err := consolidator.ConsolidateTransactions(ctx, txns, &mockOrder{id: "ORD-1", total: 75.00}, false)
		require.NoError(t, err)
		require.NotNil(t, res.ConsolidatedTransaction)
		assert.Equal(t, []string{"tag-primary", "tag-extra"}, tagSvc.lastSetTags)
		assert.Equal(t, []string{"update:p1", "set_tags:p1", "delete:e1"}, callOrder)
	})

	t.Run("aborts before deleting extras when SetTransactionTags fails", func(t *testing.T) {
		txSvc := &mockMonarchClient{}
		tagSvc := &mockMonarchTagService{
			setTagErrors: []error{fmt.Errorf("permanent tag error")},
		}
		client := &monarch.Client{
			Transactions: txSvc,
			Tags:         tagSvc,
		}
		consolidator := NewConsolidator(client, reconciliationTestLogger(), nil, 0)

		txns := []*monarch.Transaction{
			{ID: "p1", Amount: -50.00},
			{ID: "e1", Amount: -25.00, Tags: []*monarch.Tag{{ID: "tag-extra"}}},
		}
		_, err := consolidator.ConsolidateTransactions(ctx, txns, &mockOrder{id: "ORD-ERR", total: 75.00}, false)
		require.Error(t, err)
		assert.Equal(t, 0, txSvc.deleteCalled, "extras must not be deleted when tag copy to primary fails")
	})
}

type orderTrackingMonarchTxService struct {
	*mockMonarchClient
	onUpdate func(string)
	onDelete func(string)
}

func (s *orderTrackingMonarchTxService) Update(ctx context.Context, id string, params *monarch.UpdateTransactionParams) (*monarch.Transaction, error) {
	if s.onUpdate != nil {
		s.onUpdate(id)
	}
	return s.mockMonarchClient.Update(ctx, id, params)
}

func (s *orderTrackingMonarchTxService) Delete(ctx context.Context, id string) error {
	if s.onDelete != nil {
		s.onDelete(id)
	}
	return s.mockMonarchClient.Delete(ctx, id)
}

type trackingTagService struct {
	*mockMonarchTagService
	onSet func(string)
}

func (t *trackingTagService) SetTransactionTags(ctx context.Context, id string, tagIDs ...string) error {
	if t.onSet != nil {
		t.onSet(id)
	}
	return t.mockMonarchTagService.SetTransactionTags(ctx, id, tagIDs...)
}

func TestConsolidator_CapturesPreConsolidationSnapshotsOnlyOnLiveRun(t *testing.T) {
	ctx := context.Background()

	t.Run("live run captures consolidated_primary before update and consolidated_deleted only on delete success", func(t *testing.T) {
		store := storage.NewMockRepository()
		runID, err := store.StartSyncRun("walmart", 14, false)
		require.NoError(t, err)

		var events []string
		var primarySavedBeforeUpdate bool
		txSvc := &orderTrackingMonarchTxService{
			mockMonarchClient: &mockMonarchClient{},
			onUpdate: func(id string) {
				snaps, _ := store.GetTransactionSnapshots("ORD-CONS-1")
				primarySavedBeforeUpdate = len(snaps) == 1 && snaps[0].TransactionID == "p1"
				events = append(events, "update:"+id)
			},
			onDelete: func(id string) { events = append(events, "delete:"+id) },
		}
		client := &monarch.Client{
			Transactions: txSvc,
			Tags:         &mockMonarchTagService{},
		}
		consolidator := NewConsolidator(client, reconciliationTestLogger(), store, runID)

		txns := []*monarch.Transaction{
			{
				ID:          "p1",
				Amount:      -50.00,
				Merchant:    &monarch.Merchant{Name: "WALMART"},
				Category:    &monarch.TransactionCategory{ID: "cat-1", Name: "Shopping"},
				Notes:       "primary-note",
				NeedsReview: true,
				Tags:        []*monarch.Tag{{ID: "t1"}},
			},
			{
				ID:       "e1",
				Amount:   -25.00,
				Merchant: &monarch.Merchant{Name: "WALMART"},
				Category: &monarch.TransactionCategory{ID: "cat-1", Name: "Shopping"},
			},
		}
		_, err = consolidator.ConsolidateTransactions(withAuditContext(ctx, "ORD-CONS-1", false), txns, &mockOrder{id: "ORD-CONS-1", total: 75.00}, false)
		require.NoError(t, err)
		assert.True(t, primarySavedBeforeUpdate, "consolidated_primary must be saved before Update")
		assert.Equal(t, []string{"update:p1", "delete:e1"}, events)

		snaps, err := store.GetTransactionSnapshots("ORD-CONS-1")
		require.NoError(t, err)
		require.Len(t, snaps, 2)
		assert.Equal(t, storage.SnapshotRoleConsolidatedPrimary, snaps[0].Role)
		assert.True(t, snaps[0].WasConsolidated)
		assert.Equal(t, "p1", snaps[0].TransactionID)
		assert.Equal(t, -50.00, snaps[0].OriginalAmount)
		assert.Equal(t, "primary-note", snaps[0].OriginalNotes)
		assert.Equal(t, []string{"t1"}, snaps[0].OriginalTagIDs)

		assert.Equal(t, storage.SnapshotRoleConsolidatedDeleted, snaps[1].Role)
		assert.True(t, snaps[1].WasConsolidated)
		assert.Equal(t, "e1", snaps[1].TransactionID)
		assert.Equal(t, -25.00, snaps[1].OriginalAmount)
	})

	t.Run("failed or skipped delete does not record consolidated_deleted snapshot", func(t *testing.T) {
		store := storage.NewMockRepository()
		runID, err := store.StartSyncRun("walmart", 14, false)
		require.NoError(t, err)

		txSvc := &mockMonarchClient{deleteFailAfter: 1}
		client := &monarch.Client{Transactions: txSvc, Tags: &mockMonarchTagService{}}
		consolidator := NewConsolidator(client, reconciliationTestLogger(), store, runID)

		txns := []*monarch.Transaction{
			{ID: "p1", Amount: -50.00},
			{ID: "e-ok", Amount: -10.00},
			{ID: "e-split", Amount: -15.00, HasSplits: true},
			{ID: "e-fail", Amount: -20.00},
		}
		res, err := consolidator.ConsolidateTransactions(withAuditContext(ctx, "ORD-CONS-PARTIAL", false), txns, &mockOrder{id: "ORD-CONS-PARTIAL", total: 95.00}, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"e-split", "e-fail"}, res.FailedDeletions)

		snaps, err := store.GetTransactionSnapshots("ORD-CONS-PARTIAL")
		require.NoError(t, err)
		require.Len(t, snaps, 2)
		assert.Equal(t, "p1", snaps[0].TransactionID)
		assert.Equal(t, storage.SnapshotRoleConsolidatedPrimary, snaps[0].Role)
		assert.Equal(t, "e-ok", snaps[1].TransactionID)
		assert.Equal(t, storage.SnapshotRoleConsolidatedDeleted, snaps[1].Role)
	})

	t.Run("dry run writes zero snapshots", func(t *testing.T) {
		store := storage.NewMockRepository()
		client := &monarch.Client{Transactions: &mockMonarchClient{}, Tags: &mockMonarchTagService{}}
		consolidator := NewConsolidator(client, reconciliationTestLogger(), store, 1)

		txns := []*monarch.Transaction{
			{ID: "p1", Amount: -50.00},
			{ID: "e1", Amount: -25.00},
		}
		_, err := consolidator.ConsolidateTransactions(withAuditContext(ctx, "ORD-CONS-DRY", true), txns, &mockOrder{id: "ORD-CONS-DRY", total: 75.00}, true)
		require.NoError(t, err)

		snaps, err := store.GetTransactionSnapshots("ORD-CONS-DRY")
		require.NoError(t, err)
		assert.Empty(t, snaps)
	})
}

// If categorization fails after the merge, the retry sees the merged amount and
// note. It must keep the snapshot taken before the merge.
func TestConsolidator_RetryKeepsSnapshotFromBeforeMerge(t *testing.T) {
	store := storage.NewMockRepository()
	txns := map[string]*monarch.Transaction{
		"T1": {ID: "T1", Amount: -30, Notes: "mine"},
		"T2": {ID: "T2", Amount: -20},
	}
	runID, err := store.StartSyncRun("Walmart", 14, false)
	require.NoError(t, err)
	c := NewConsolidator(&monarch.Client{Transactions: &integTxService{txns: txns}}, reconciliationTestLogger(), store, runID)
	ctx := withAuditContext(context.Background(), "ORD", false)
	_, err = c.ConsolidateTransactions(ctx, []*monarch.Transaction{txns["T1"], txns["T2"]}, &mockSimpleOrder{id: "ORD", total: 50}, false)
	require.NoError(t, err)
	require.NotEqual(t, "mine", txns["T1"].Notes)

	retryID, err := store.StartSyncRun("Walmart", 14, false)
	require.NoError(t, err)
	require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
		RunID: retryID, OrderID: "ORD", TransactionID: "T1", OriginalNotes: txns["T1"].Notes,
	}))
	snaps, err := store.GetTransactionSnapshots("ORD")
	require.NoError(t, err)
	require.NotEmpty(t, snaps)
	assert.Equal(t, "T1", snaps[0].TransactionID)
	assert.Equal(t, "mine", snaps[0].OriginalNotes)
	assert.Equal(t, storage.SnapshotRoleConsolidatedPrimary, snaps[0].Role)
}

type failingSnapshotStore struct {
	*storage.MockRepository
	err error
}

func (f *failingSnapshotStore) SaveTransactionSnapshot(*storage.TransactionSnapshot) error {
	return f.err
}

// B3 (2b): If the pre-update consolidated_primary snapshot fails, consolidation
// aborts before calling Transactions.Update or Transactions.Delete and returns
// handlers.ErrPreMergeSnapshot so mergeCharges does not record an unfinished merge.
func TestConsolidator_PreUpdateSnapshotFailureAbortsBeforeWrite(t *testing.T) {
	errDisk := errors.New("disk full")
	store := &failingSnapshotStore{MockRepository: storage.NewMockRepository(), err: errDisk}
	runID, err := store.StartSyncRun("walmart", 14, false)
	require.NoError(t, err)

	txSvc := &mockMonarchClient{}
	client := &monarch.Client{Transactions: txSvc, Tags: &mockMonarchTagService{}}
	consolidator := NewConsolidator(client, reconciliationTestLogger(), store, runID)

	txns := []*monarch.Transaction{
		{ID: "p1", Amount: -50.00},
		{ID: "e1", Amount: -25.00},
	}
	_, err = consolidator.ConsolidateTransactions(withAuditContext(context.Background(), "ORD-SNAP-ERR", false), txns, &mockOrder{id: "ORD-SNAP-ERR", total: 75.00}, false)
	require.Error(t, err)
	assert.ErrorIs(t, err, handlers.ErrPreMergeSnapshot)
	assert.ErrorIs(t, err, errDisk)
	assert.Zero(t, txSvc.updateCalled, "Update must not run when consolidated_primary snapshot fails")
	assert.Zero(t, txSvc.deleteCalled, "Delete must not run when consolidated_primary snapshot fails")
}

// B3 (3): Raw Monarch auth errors from Transactions.Update, Tags.SetTransactionTags,
// and Transactions.Delete must wrap clients.ErrMonarchAuth and never be retried.
func TestConsolidator_WrapsRawMonarchAuthErrors(t *testing.T) {
	ctx := context.Background()
	rawAuthErrors := map[string]error{
		"sentinel ErrNotAuthenticated": monarch.ErrNotAuthenticated,
		"raw not authenticated text":   errors.New("not authenticated"),
	}
	for name, rawErr := range rawAuthErrors {
		t.Run(name, func(t *testing.T) {
			t.Run("Transactions.Update", func(t *testing.T) {
				txSvc := &mockMonarchClient{updateError: rawErr}
				c := NewConsolidator(&monarch.Client{Transactions: txSvc}, reconciliationTestLogger(), nil, 0)
				_, err := c.ConsolidateTransactions(ctx, []*monarch.Transaction{
					{ID: "p1", Amount: -50},
					{ID: "e1", Amount: -25},
				}, &mockOrder{id: "ORD-AUTH-UPD", total: 75}, false)
				require.Error(t, err)
				assert.ErrorIs(t, err, clients.ErrMonarchAuth)
				assert.Equal(t, 1, txSvc.updateCalled)
				assert.Zero(t, txSvc.deleteCalled)
			})

			t.Run("Tags.SetTransactionTags", func(t *testing.T) {
				txSvc := &mockMonarchClient{}
				tagSvc := &mockMonarchTagService{setTagErrors: []error{rawErr}}
				c := NewConsolidator(&monarch.Client{Transactions: txSvc, Tags: tagSvc}, reconciliationTestLogger(), nil, 0)
				_, err := c.ConsolidateTransactions(ctx, []*monarch.Transaction{
					{ID: "p1", Amount: -50},
					{ID: "e1", Amount: -25, Tags: []*monarch.Tag{{ID: "t-extra"}}},
				}, &mockOrder{id: "ORD-AUTH-TAG", total: 75}, false)
				require.Error(t, err)
				assert.ErrorIs(t, err, clients.ErrMonarchAuth)
				assert.Equal(t, 1, tagSvc.setCalls)
				assert.Zero(t, txSvc.deleteCalled)
			})

			t.Run("Transactions.Delete", func(t *testing.T) {
				txSvc := &mockMonarchClient{deleteError: rawErr}
				c := NewConsolidator(&monarch.Client{Transactions: txSvc}, reconciliationTestLogger(), nil, 0)
				res, err := c.ConsolidateTransactions(ctx, []*monarch.Transaction{
					{ID: "p1", Amount: -50},
					{ID: "e1", Amount: -25},
					{ID: "e2", Amount: -10},
				}, &mockOrder{id: "ORD-AUTH-DEL", total: 85}, false)
				require.NoError(t, err)
				require.NotNil(t, res)
				assert.Equal(t, []string{"e1", "e2"}, res.FailedDeletions)
				require.ErrorIs(t, res.DeleteErr, clients.ErrMonarchAuth)
				assert.Equal(t, 1, txSvc.deleteCalled, "must stop issuing Delete calls after auth failure")
			})
		})
	}
}
