package sync

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type reconciliationTestClient struct {
	detailsByID map[string]*monarch.TransactionDetails
	splitsByID  map[string][]*monarch.TransactionSplit
	getErr      error

	updatedTransactionID string
	updatedParams        *monarch.UpdateTransactionParams
	updatedCalls         map[string]*monarch.UpdateTransactionParams
	updatedSplitsID      string
	updatedSplits        []*monarch.TransactionSplit
	tagsByID             map[string][]string
	updateErrByID        map[string]error
	tagsErrByID          map[string]error
	getSplitsErr         error
}

func (c *reconciliationTestClient) GetTransaction(_ context.Context, id string) (*monarch.TransactionDetails, error) {
	if c.getErr != nil {
		return nil, c.getErr
	}
	return c.detailsByID[id], nil
}

func (c *reconciliationTestClient) GetSplits(_ context.Context, id string) ([]*monarch.TransactionSplit, error) {
	if c.getSplitsErr != nil {
		return nil, c.getSplitsErr
	}
	return c.splitsByID[id], nil
}

func (c *reconciliationTestClient) UpdateTransaction(_ context.Context, id string, params *monarch.UpdateTransactionParams) error {
	if err := c.updateErrByID[id]; err != nil {
		return err
	}
	c.updatedTransactionID = id
	c.updatedParams = params
	if c.updatedCalls == nil {
		c.updatedCalls = make(map[string]*monarch.UpdateTransactionParams)
	}
	c.updatedCalls[id] = params
	return nil
}

func (c *reconciliationTestClient) UpdateSplits(_ context.Context, id string, splits []*monarch.TransactionSplit) error {
	c.updatedSplitsID = id
	c.updatedSplits = splits
	return nil
}

func (c *reconciliationTestClient) SetTransactionTags(_ context.Context, id string, tagIDs ...string) error {
	if err := c.tagsErrByID[id]; err != nil {
		return err
	}
	if c.tagsByID == nil {
		c.tagsByID = make(map[string][]string)
	}
	c.tagsByID[id] = append([]string(nil), tagIDs...)
	return nil
}

func reconciliationTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func reconciliationTestOrder(id string, date time.Time, total float64) *mockSimpleOrder {
	return &mockSimpleOrder{
		id:           id,
		date:         date,
		total:        total,
		subtotal:     total,
		providerName: "Amazon",
	}
}

func TestRecordSuccessWithResult_PendingTransactionIsProvisional(t *testing.T) {
	store := storage.NewMockRepository()
	orch := &Orchestrator{storage: store, logger: reconciliationTestLogger()}
	order := reconciliationTestOrder("ORDER-PENDING", time.Now(), 25.75)
	transaction := &monarch.Transaction{
		ID:      "pending-txn",
		Amount:  -25.75,
		Pending: true,
	}
	result := &handlers.ProcessResult{
		Processed:    true,
		Transaction:  transaction,
		CategoryID:   "auto",
		CategoryName: "Auto Maintenance",
		MonarchNotes: "Auto Maintenance:\n- Air filter $25.75",
	}

	orch.recordSuccessWithResult(order, transaction, nil, false, result)

	record, err := store.GetRecord(order.GetID())
	require.NoError(t, err)
	require.NotNil(t, record)
	assert.Equal(t, "provisional", record.Status)
	isProcessed, err := store.IsProcessed(order.GetID())
	require.NoError(t, err)
	assert.False(t, isProcessed)
}

func TestProcessOrder_ReconcilesRedirectedSingleCategoryFromCachedRecord(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	order := reconciliationTestOrder("ORDER-AIR-FILTER", orderDate, 25.75)
	store := storage.NewMockRepository()
	store.AddRecord(&storage.ProcessingRecord{
		OrderID:           order.GetID(),
		Provider:          "Amazon",
		TransactionID:     "pending-txn",
		OrderDate:         orderDate,
		ProcessedAt:       orderDate,
		TransactionAmount: -25.75,
		Status:            "provisional",
		CategoryID:        "auto",
		CategoryName:      "Auto Maintenance",
		MonarchNotes:      "Auto Maintenance:\n- Air filter $25.75",
	})
	client := &reconciliationTestClient{
		detailsByID: map[string]*monarch.TransactionDetails{
			"pending-txn": {
				Transaction: &monarch.Transaction{
					ID:      "posted-txn",
					Amount:  -25.75,
					Pending: false,
					Category: &monarch.TransactionCategory{
						ID:   "amazon-temp",
						Name: "[TEMP] Amazon",
					},
				},
			},
		},
	}
	orch := &Orchestrator{
		storage:              store,
		reconciliationClient: client,
		logger:               reconciliationTestLogger(),
	}
	used := make(map[string]bool)

	processed, skipped, err := orch.processOrder(
		context.Background(),
		order,
		[]*monarch.Transaction{client.detailsByID["pending-txn"].Transaction},
		used,
		nil,
		nil,
		Options{},
	)

	require.NoError(t, err)
	assert.True(t, processed)
	assert.False(t, skipped)
	assert.Equal(t, "posted-txn", client.updatedTransactionID)
	require.NotNil(t, client.updatedParams)
	require.NotNil(t, client.updatedParams.CategoryID)
	assert.Equal(t, "auto", *client.updatedParams.CategoryID)
	require.NotNil(t, client.updatedParams.Notes)
	assert.Contains(t, *client.updatedParams.Notes, "Air filter")
	assert.True(t, used["posted-txn"])

	record, getErr := store.GetRecord(order.GetID())
	require.NoError(t, getErr)
	assert.Equal(t, "success", record.Status)
	assert.Equal(t, "posted-txn", record.TransactionID)
}

func TestProcessOrder_ReconcilesRedirectedSplitsFromCachedRecord(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	order := reconciliationTestOrder("ORDER-SPLIT", orderDate, 58.28)
	store := storage.NewMockRepository()
	store.AddRecord(&storage.ProcessingRecord{
		OrderID:           order.GetID(),
		Provider:          "Amazon",
		TransactionID:     "pending-split",
		OrderDate:         orderDate,
		ProcessedAt:       orderDate,
		TransactionAmount: -58.28,
		SplitCount:        2,
		Status:            "success",
		Splits: []storage.SplitDetail{
			{CategoryID: "home", Amount: -33.57, Notes: "Home Spending:\n- Vase $33.57"},
			{CategoryID: "household", Amount: -24.71, Notes: "Household Supplies:\n- Dispenser $24.71"},
		},
	})
	client := &reconciliationTestClient{
		detailsByID: map[string]*monarch.TransactionDetails{
			"pending-split": {
				Transaction: &monarch.Transaction{
					ID:      "posted-split",
					Amount:  -58.28,
					Pending: false,
				},
			},
		},
	}
	orch := &Orchestrator{
		storage:              store,
		reconciliationClient: client,
		logger:               reconciliationTestLogger(),
	}

	processed, skipped, err := orch.processOrder(
		context.Background(),
		order,
		[]*monarch.Transaction{client.detailsByID["pending-split"].Transaction},
		make(map[string]bool),
		nil,
		nil,
		Options{},
	)

	require.NoError(t, err)
	assert.True(t, processed)
	assert.False(t, skipped)
	assert.Equal(t, "posted-split", client.updatedSplitsID)
	require.Len(t, client.updatedSplits, 2)
	assert.Equal(t, "home", client.updatedSplits[0].CategoryID)
	assert.Equal(t, -33.57, client.updatedSplits[0].Amount)
	assert.Equal(t, "posted-split", client.updatedTransactionID)
	require.NotNil(t, client.updatedParams)
	assert.Nil(t, client.updatedParams.CategoryID)
	assert.Nil(t, client.updatedParams.Notes)
	require.NotNil(t, client.updatedParams.NeedsReview)
	assert.False(t, *client.updatedParams.NeedsReview)
}

func TestProcessOrder_DoesNotOverwriteSameIDFinalManualCategory(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	order := reconciliationTestOrder("ORDER-MANUAL", orderDate, 25.75)
	store := storage.NewMockRepository()
	store.AddRecord(&storage.ProcessingRecord{
		OrderID:           order.GetID(),
		Provider:          "Amazon",
		TransactionID:     "posted-txn",
		OrderDate:         orderDate,
		ProcessedAt:       orderDate,
		TransactionAmount: -25.75,
		Status:            "success",
		CategoryID:        "auto",
		CategoryName:      "Auto Maintenance",
	})
	client := &reconciliationTestClient{
		detailsByID: map[string]*monarch.TransactionDetails{
			"posted-txn": {
				Transaction: &monarch.Transaction{
					ID:      "posted-txn",
					Amount:  -25.75,
					Pending: false,
					Category: &monarch.TransactionCategory{
						ID:   "manual",
						Name: "His Fund",
					},
				},
			},
		},
	}
	orch := &Orchestrator{
		storage:              store,
		reconciliationClient: client,
		logger:               reconciliationTestLogger(),
	}

	processed, skipped, err := orch.processOrder(
		context.Background(),
		order,
		[]*monarch.Transaction{client.detailsByID["posted-txn"].Transaction},
		make(map[string]bool),
		nil,
		nil,
		Options{},
	)

	require.NoError(t, err)
	assert.False(t, processed)
	assert.True(t, skipped)
	assert.Empty(t, client.updatedTransactionID)
	assert.Empty(t, client.updatedSplitsID)
}

func TestProcessOrder_LegacySuccessStillPendingBecomesProvisional(t *testing.T) {
	orderDate := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	order := reconciliationTestOrder("ORDER-LEGACY-PENDING", orderDate, 37.58)
	store := storage.NewMockRepository()
	store.AddRecord(&storage.ProcessingRecord{
		OrderID:           order.GetID(),
		Provider:          "Amazon",
		TransactionID:     "pending-txn",
		OrderDate:         orderDate,
		ProcessedAt:       orderDate,
		TransactionAmount: -37.58,
		Status:            "success",
		CategoryID:        "kid-needs",
		CategoryName:      "Kid Needs",
		MonarchNotes:      "Kid Needs:\n- Pajamas $37.58",
	})
	client := &reconciliationTestClient{
		detailsByID: map[string]*monarch.TransactionDetails{
			"pending-txn": {
				Transaction: &monarch.Transaction{
					ID:      "pending-txn",
					Amount:  -37.58,
					Pending: true,
				},
			},
		},
	}
	orch := &Orchestrator{
		storage:              store,
		reconciliationClient: client,
		logger:               reconciliationTestLogger(),
	}

	processed, skipped, err := orch.processOrder(
		context.Background(),
		order,
		nil,
		make(map[string]bool),
		nil,
		nil,
		Options{},
	)

	require.NoError(t, err)
	assert.False(t, processed)
	assert.True(t, skipped)
	record, getErr := store.GetRecord(order.GetID())
	require.NoError(t, getErr)
	assert.Equal(t, "provisional", record.Status)
	isProcessed, procErr := store.IsProcessed(order.GetID())
	require.NoError(t, procErr)
	assert.False(t, isProcessed)
	assert.Empty(t, client.updatedTransactionID)
}

func TestProcessOrder_FinalizesProvisionalWhenPostedStateAlreadyMatches(t *testing.T) {
	orderDate := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	order := reconciliationTestOrder("ORDER-ALREADY-CORRECT", orderDate, 37.58)
	notes := "Kid Needs:\n- Pajamas $37.58"
	store := storage.NewMockRepository()
	store.AddRecord(&storage.ProcessingRecord{
		OrderID:           order.GetID(),
		Provider:          "Amazon",
		TransactionID:     "same-txn",
		OrderDate:         orderDate,
		ProcessedAt:       orderDate,
		TransactionAmount: -37.58,
		Status:            "provisional",
		CategoryID:        "kid-needs",
		CategoryName:      "Kid Needs",
		MonarchNotes:      notes,
	})
	client := &reconciliationTestClient{
		detailsByID: map[string]*monarch.TransactionDetails{
			"same-txn": {
				Transaction: &monarch.Transaction{
					ID:      "same-txn",
					Amount:  -37.58,
					Pending: false,
					Notes:   notes,
					Category: &monarch.TransactionCategory{
						ID:   "kid-needs",
						Name: "Kid Needs",
					},
				},
			},
		},
	}
	orch := &Orchestrator{
		storage:              store,
		reconciliationClient: client,
		logger:               reconciliationTestLogger(),
	}

	processed, skipped, err := orch.processOrder(
		context.Background(),
		order,
		nil,
		make(map[string]bool),
		nil,
		nil,
		Options{},
	)

	require.NoError(t, err)
	assert.True(t, processed)
	assert.False(t, skipped)
	assert.Empty(t, client.updatedTransactionID)
	record, getErr := store.GetRecord(order.GetID())
	require.NoError(t, getErr)
	assert.Equal(t, "success", record.Status)
}

func TestProcessOrder_UsesUniquePostedFallbackWhenRedirectIsMissing(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	order := reconciliationTestOrder("ORDER-FALLBACK", orderDate, 25.75)
	store := storage.NewMockRepository()
	store.AddRecord(&storage.ProcessingRecord{
		OrderID:           order.GetID(),
		Provider:          "Amazon",
		TransactionID:     "missing-pending",
		OrderDate:         orderDate,
		ProcessedAt:       orderDate,
		TransactionAmount: -25.75,
		Status:            "provisional",
		CategoryID:        "auto",
		CategoryName:      "Auto Maintenance",
		MonarchNotes:      "Auto Maintenance:\n- Air filter $25.75",
	})
	client := &reconciliationTestClient{getErr: monarch.ErrNotFound}
	posted := &monarch.Transaction{
		ID:      "unique-posted",
		Amount:  -25.75,
		Date:    monarch.Date{Time: orderDate.AddDate(0, 0, 1)},
		Pending: false,
		Category: &monarch.TransactionCategory{
			ID:   "amazon-temp",
			Name: "[TEMP] Amazon",
		},
	}
	orch := &Orchestrator{
		storage:              store,
		reconciliationClient: client,
		logger:               reconciliationTestLogger(),
	}

	processed, skipped, err := orch.processOrder(
		context.Background(),
		order,
		[]*monarch.Transaction{posted},
		make(map[string]bool),
		nil,
		nil,
		Options{},
	)

	require.NoError(t, err)
	assert.True(t, processed)
	assert.False(t, skipped)
	assert.Equal(t, "unique-posted", client.updatedTransactionID)
	record, getErr := store.GetRecord(order.GetID())
	require.NoError(t, getErr)
	assert.Equal(t, "unique-posted", record.TransactionID)
	assert.Equal(t, "success", record.Status)
}

func TestProcessOrder_AmbiguousPostedFallbackMakesNoWrite(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	order := reconciliationTestOrder("ORDER-AMBIGUOUS", orderDate, 11.01)
	store := storage.NewMockRepository()
	store.AddRecord(&storage.ProcessingRecord{
		OrderID:           order.GetID(),
		Provider:          "Amazon",
		TransactionID:     "missing-pending",
		OrderDate:         orderDate,
		ProcessedAt:       orderDate,
		TransactionAmount: -11.01,
		Status:            "provisional",
		CategoryID:        "kid-needs",
		CategoryName:      "Kid Needs",
	})
	client := &reconciliationTestClient{getErr: monarch.ErrNotFound}
	transactions := []*monarch.Transaction{
		{ID: "posted-one", Amount: -11.01, Date: monarch.Date{Time: orderDate}, Pending: false},
		{ID: "posted-two", Amount: -11.01, Date: monarch.Date{Time: orderDate}, Pending: false},
	}
	orch := &Orchestrator{
		storage:              store,
		reconciliationClient: client,
		logger:               reconciliationTestLogger(),
	}

	processed, skipped, err := orch.processOrder(
		context.Background(),
		order,
		transactions,
		make(map[string]bool),
		nil,
		nil,
		Options{},
	)

	require.NoError(t, err)
	assert.False(t, processed)
	assert.True(t, skipped)
	assert.Empty(t, client.updatedTransactionID)
	assert.Empty(t, client.updatedSplitsID)
	record, getErr := store.GetRecord(order.GetID())
	require.NoError(t, getErr)
	assert.Equal(t, "provisional", record.Status)
	assert.Equal(t, "missing-pending", record.TransactionID)
}

// A posted transaction that already has other splits is someone else's: the
// user's, or another order's. Replaying the cached splits would overwrite them.
func TestProcessOrder_PostedFallbackWithOtherSplitsMakesNoWrite(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	order := reconciliationTestOrder("ORDER-SPLIT-FALLBACK", orderDate, 42.17)
	store := storage.NewMockRepository()
	store.AddRecord(&storage.ProcessingRecord{
		OrderID:           order.GetID(),
		Provider:          "Amazon",
		TransactionID:     "missing-pending",
		OrderDate:         orderDate,
		ProcessedAt:       orderDate,
		TransactionAmount: -42.17,
		Status:            "provisional",
		SplitCount:        2,
		Splits: []storage.SplitDetail{
			{CategoryID: "tools", Amount: -30, Notes: "Tools"},
			{CategoryID: "home", Amount: -12.17, Notes: "Home"},
		},
	})
	posted := &monarch.Transaction{ID: "posted-split", Amount: -42.17, Date: monarch.Date{Time: orderDate}, HasSplits: true}
	client := &reconciliationTestClient{
		getErr: monarch.ErrNotFound,
		splitsByID: map[string][]*monarch.TransactionSplit{"posted-split": {
			{CategoryID: "groceries", Amount: -40, Notes: "mine"},
			{CategoryID: "gifts", Amount: -2.17, Notes: "mine"},
		}},
	}
	orch := &Orchestrator{storage: store, reconciliationClient: client, logger: reconciliationTestLogger()}
	used := make(map[string]bool)

	processed, skipped, err := orch.processOrder(context.Background(), order, []*monarch.Transaction{posted}, used, nil, nil, Options{})

	require.NoError(t, err)
	assert.False(t, processed)
	assert.True(t, skipped)
	assert.Empty(t, client.updatedSplitsID)
	assert.Empty(t, client.updatedTransactionID)
	assert.False(t, used["posted-split"], "the transaction stays free for the order it belongs to")
	record, getErr := store.GetRecord(order.GetID())
	require.NoError(t, getErr)
	assert.Equal(t, "provisional", record.Status)
	assert.Equal(t, "missing-pending", record.TransactionID)
}

func TestProcessOrder_RepairsSameIDTemporaryCategoryButNotOtherCategories(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	order := reconciliationTestOrder("ORDER-SAME-ID-TEMP", orderDate, 25.75)
	store := storage.NewMockRepository()
	store.AddRecord(&storage.ProcessingRecord{
		OrderID:           order.GetID(),
		Provider:          "Amazon",
		TransactionID:     "posted-txn",
		OrderDate:         orderDate,
		ProcessedAt:       orderDate,
		TransactionAmount: -25.75,
		Status:            "success",
		CategoryID:        "auto",
		CategoryName:      "Auto Maintenance",
		MonarchNotes:      "Auto Maintenance:\n- Air filter $25.75",
	})
	client := &reconciliationTestClient{
		detailsByID: map[string]*monarch.TransactionDetails{
			"posted-txn": {
				Transaction: &monarch.Transaction{
					ID:      "posted-txn",
					Amount:  -25.75,
					Pending: false,
					Category: &monarch.TransactionCategory{
						ID:   "amazon-temp",
						Name: "[TEMP] Amazon",
					},
				},
			},
		},
	}
	orch := &Orchestrator{
		storage:              store,
		reconciliationClient: client,
		logger:               reconciliationTestLogger(),
	}

	processed, skipped, err := orch.processOrder(
		context.Background(),
		order,
		nil,
		make(map[string]bool),
		nil,
		nil,
		Options{},
	)

	require.NoError(t, err)
	assert.True(t, processed)
	assert.False(t, skipped)
	assert.Equal(t, "posted-txn", client.updatedTransactionID)
	require.NotNil(t, client.updatedParams)
	require.NotNil(t, client.updatedParams.CategoryID)
	assert.Equal(t, "auto", *client.updatedParams.CategoryID)
}

func TestProcessOrder_ReconciliationDryRunMakesNoWrites(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	order := reconciliationTestOrder("ORDER-DRY-RUN", orderDate, 25.75)
	store := storage.NewMockRepository()
	store.AddRecord(&storage.ProcessingRecord{
		OrderID:           order.GetID(),
		Provider:          "Amazon",
		TransactionID:     "pending-txn",
		OrderDate:         orderDate,
		ProcessedAt:       orderDate,
		TransactionAmount: -25.75,
		Status:            "provisional",
		CategoryID:        "auto",
		CategoryName:      "Auto Maintenance",
	})
	client := &reconciliationTestClient{
		detailsByID: map[string]*monarch.TransactionDetails{
			"pending-txn": {
				Transaction: &monarch.Transaction{
					ID:      "posted-txn",
					Amount:  -25.75,
					Pending: false,
					Category: &monarch.TransactionCategory{
						ID:   "amazon-temp",
						Name: "[TEMP] Amazon",
					},
				},
			},
		},
	}
	orch := &Orchestrator{
		storage:              store,
		reconciliationClient: client,
		logger:               reconciliationTestLogger(),
	}

	processed, skipped, err := orch.processOrder(
		context.Background(),
		order,
		nil,
		make(map[string]bool),
		nil,
		nil,
		Options{DryRun: true},
	)

	require.NoError(t, err)
	assert.True(t, processed)
	assert.False(t, skipped)
	assert.Empty(t, client.updatedTransactionID)
	assert.Empty(t, client.updatedSplitsID)
	record, getErr := store.GetRecord(order.GetID())
	require.NoError(t, getErr)
	assert.Equal(t, "provisional", record.Status)
	assert.Equal(t, "pending-txn", record.TransactionID)
}

func TestProcessOrder_ReconcilesLowConfidenceAndPreservesTags(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)

	t.Run("single category low-confidence record preserves NeedsReview=true and merges sync tag", func(t *testing.T) {
		order := reconciliationTestOrder("ORDER-LOWCONF-RECON", orderDate, 25.75)
		store := storage.NewMockRepository()
		orch := &Orchestrator{
			storage:  store,
			syncMeta: handlers.SyncMetadataConfig{SyncTagID: "tag-itemized"},
			logger:   reconciliationTestLogger(),
		}

		// Record while pending via recordSuccessWithResult so item provenance round-trips
		pendingTx := &monarch.Transaction{ID: "pending-low", Amount: -25.75, Pending: true}
		orderWithItems := &mockSimpleOrder{
			id:           order.GetID(),
			date:         orderDate,
			total:        25.75,
			subtotal:     25.75,
			providerName: "Amazon",
			items:        []providers.OrderItem{&mockOrderItem{name: "Mystery Box", price: 25.75, quantity: 1}},
		}
		orch.recordSuccessWithResult(orderWithItems, pendingTx, nil, false, &handlers.ProcessResult{
			Processed:        true,
			Transaction:      pendingTx,
			CategoryID:       "misc",
			CategoryName:     "Misc",
			MonarchNotes:     "Misc:\n- Mystery Box $25.75",
			CategorizedItems: []categorizer.Item{{Name: "Mystery Box", Price: 25.75, Quantity: 1}},
			Categorizations: []categorizer.ItemCategorization{{
				ItemName:     "Mystery Box",
				CategoryID:   "misc",
				CategoryName: "Misc",
				Confidence:   0.52,
				Source:       categorizer.SourceLLM,
			}},
		})

		client := &reconciliationTestClient{
			detailsByID: map[string]*monarch.TransactionDetails{
				"pending-low": {
					Transaction: &monarch.Transaction{
						ID:       "posted-low",
						Amount:   -25.75,
						Pending:  false,
						Category: &monarch.TransactionCategory{ID: "temp", Name: "[TEMP] Amazon"},
						Tags:     []*monarch.Tag{{ID: "user-tag"}},
					},
				},
			},
		}
		orch.reconciliationClient = client

		processed, skipped, err := orch.processOrder(context.Background(), orderWithItems, nil, make(map[string]bool), nil, nil, Options{})
		require.NoError(t, err)
		assert.True(t, processed)
		assert.False(t, skipped)
		require.NotNil(t, client.updatedParams)
		require.NotNil(t, client.updatedParams.NeedsReview)
		assert.True(t, *client.updatedParams.NeedsReview)
		assert.Equal(t, []string{"user-tag", "tag-itemized"}, client.tagsByID["posted-low"])
	})

	t.Run("split low-confidence record applies NeedsReview=true and sync tag to parent and split children", func(t *testing.T) {
		order := reconciliationTestOrder("ORDER-SPLIT-LOWCONF", orderDate, 50.00)
		store := storage.NewMockRepository()
		store.AddRecord(&storage.ProcessingRecord{
			OrderID:           order.GetID(),
			Provider:          "Amazon",
			TransactionID:     "pending-split-low",
			OrderDate:         orderDate,
			ProcessedAt:       orderDate,
			TransactionAmount: -50.00,
			SplitCount:        2,
			Status:            "provisional",
			Items: []storage.OrderItem{
				{Name: "Milk", Quantity: 1, UnitPrice: 20, TotalPrice: 20, Category: "Groceries", Source: categorizer.SourceCache, Confidence: 1.0},
				{Name: "Mystery", Quantity: 1, UnitPrice: 30, TotalPrice: 30, Category: "Misc", Source: categorizer.SourceLLM, Confidence: 0.45},
			},
			Splits: []storage.SplitDetail{
				{CategoryID: "groc", Amount: -20.00, Notes: "Groceries:\n- Milk $20.00"},
				{CategoryID: "misc", Amount: -30.00, Notes: "Misc:\n- Mystery $30.00"},
			},
		})
		client := &reconciliationTestClient{
			detailsByID: map[string]*monarch.TransactionDetails{
				"pending-split-low": {
					Transaction: &monarch.Transaction{
						ID:      "posted-split-low",
						Amount:  -50.00,
						Pending: false,
						Tags:    []*monarch.Tag{{ID: "user-tag"}},
					},
				},
				"posted-child-1": {
					Transaction: &monarch.Transaction{
						ID:     "posted-child-1",
						Amount: -20.00,
						Tags:   []*monarch.Tag{{ID: "user-tag"}},
					},
				},
				"posted-child-2": {
					Transaction: &monarch.Transaction{
						ID:     "posted-child-2",
						Amount: -30.00,
						Tags:   []*monarch.Tag{{ID: "user-tag"}},
					},
				},
			},
			splitsByID: map[string][]*monarch.TransactionSplit{
				"posted-split-low": {
					{ID: "posted-child-1", CategoryID: "groc", Amount: -20.00, Notes: "Groceries:\n- Milk $20.00"},
					{ID: "posted-child-2", CategoryID: "misc", Amount: -30.00, Notes: "Misc:\n- Mystery $30.00"},
				},
			},
		}
		orch := &Orchestrator{
			storage:              store,
			reconciliationClient: client,
			syncMeta:             handlers.SyncMetadataConfig{SyncTagID: "tag-itemized"},
			logger:               reconciliationTestLogger(),
		}

		processed, skipped, err := orch.processOrder(context.Background(), order, nil, make(map[string]bool), nil, nil, Options{})
		require.NoError(t, err)
		assert.True(t, processed)
		assert.False(t, skipped)
		require.NotNil(t, client.updatedCalls["posted-split-low"])
		assert.True(t, *client.updatedCalls["posted-split-low"].NeedsReview)
		require.NotNil(t, client.updatedCalls["posted-child-1"])
		assert.True(t, *client.updatedCalls["posted-child-1"].NeedsReview)
		require.NotNil(t, client.updatedCalls["posted-child-2"])
		assert.True(t, *client.updatedCalls["posted-child-2"].NeedsReview)
		assert.Equal(t, []string{"user-tag", "tag-itemized"}, client.tagsByID["posted-split-low"])
		assert.Equal(t, []string{"user-tag", "tag-itemized"}, client.tagsByID["posted-child-1"])
		assert.Equal(t, []string{"user-tag", "tag-itemized"}, client.tagsByID["posted-child-2"])
	})

	t.Run("redirected transaction with already-matching state still ensures sync tag", func(t *testing.T) {
		order := reconciliationTestOrder("ORDER-REDIRECTED-MATCH", orderDate, 25.75)
		store := storage.NewMockRepository()
		store.AddRecord(&storage.ProcessingRecord{
			OrderID:           order.GetID(),
			Provider:          "Amazon",
			TransactionID:     "pending-same",
			OrderDate:         orderDate,
			ProcessedAt:       orderDate,
			TransactionAmount: -25.75,
			Status:            "provisional",
			CategoryID:        "auto",
			CategoryName:      "Auto Maintenance",
			MonarchNotes:      "Auto Maintenance:\n- Air filter $25.75",
		})
		client := &reconciliationTestClient{
			detailsByID: map[string]*monarch.TransactionDetails{
				"pending-same": {
					Transaction: &monarch.Transaction{
						ID:       "posted-same",
						Amount:   -25.75,
						Pending:  false,
						Category: &monarch.TransactionCategory{ID: "auto", Name: "Auto Maintenance"},
						Notes:    "Auto Maintenance:\n- Air filter $25.75",
						Tags:     []*monarch.Tag{{ID: "existing-tag"}},
					},
				},
			},
		}
		orch := &Orchestrator{
			storage:              store,
			reconciliationClient: client,
			syncMeta:             handlers.SyncMetadataConfig{SyncTagID: "tag-itemized"},
			logger:               reconciliationTestLogger(),
		}

		processed, skipped, err := orch.processOrder(context.Background(), order, nil, make(map[string]bool), nil, nil, Options{})
		require.NoError(t, err)
		assert.True(t, processed)
		assert.False(t, skipped)
		assert.Empty(t, client.updatedTransactionID, "category/notes already matched")
		assert.Equal(t, []string{"existing-tag", "tag-itemized"}, client.tagsByID["posted-same"])
	})
}

func TestAttachItemCategorizationsAndRedirectedSplitTags(t *testing.T) {
	// Empty inputs
	assert.Nil(t, attachItemCategorizations(nil, nil, nil))

	// Partial-shipment name matching (len(cats) != len(stored))
	stored := []storage.OrderItem{
		{Name: "Item A", TotalPrice: 10},
		{Name: "Item B", TotalPrice: 20},
		{Name: "Item B", TotalPrice: 20},
	}
	catItems := []categorizer.Item{{Name: "Item B", Price: 20}}
	cats := []categorizer.ItemCategorization{{
		ItemName: "Item B", CategoryID: "toys", CategoryName: "Toys",
		Confidence: 0.65, Source: categorizer.SourceLLM,
	}}
	got := attachItemCategorizations(stored, catItems, cats)
	assert.Empty(t, got[0].Source)
	assert.Equal(t, categorizer.SourceLLM, got[1].Source)
	assert.Equal(t, 0.65, got[1].Confidence)
	assert.Equal(t, "Toys", got[1].Category)
	assert.Empty(t, got[2].Source, "each categorization entry should match at most once")

	// Redirected split transaction whose splits already match still ensures sync tag on parent + children
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	order := reconciliationTestOrder("ORDER-REDIRECTED-SPLIT-MATCH", orderDate, 30.00)
	store := storage.NewMockRepository()
	store.AddRecord(&storage.ProcessingRecord{
		OrderID:           order.GetID(),
		Provider:          "Amazon",
		TransactionID:     "pending-sp",
		OrderDate:         orderDate,
		ProcessedAt:       orderDate,
		TransactionAmount: -30.00,
		SplitCount:        2,
		Status:            "provisional",
		Splits: []storage.SplitDetail{
			{CategoryID: "groc", Amount: -10.00, Notes: "Groceries"},
			{CategoryID: "home", Amount: -20.00, Notes: "Home"},
		},
	})
	client := &reconciliationTestClient{
		detailsByID: map[string]*monarch.TransactionDetails{
			"pending-sp": {
				Transaction: &monarch.Transaction{
					ID:      "posted-sp",
					Amount:  -30.00,
					Pending: false,
					Tags:    []*monarch.Tag{{ID: "u-tag"}},
				},
			},
			"sp-c1": {
				Transaction: &monarch.Transaction{ID: "sp-c1", Amount: -10.00},
			},
			"sp-c2": {
				Transaction: &monarch.Transaction{ID: "sp-c2", Amount: -20.00},
			},
		},
		splitsByID: map[string][]*monarch.TransactionSplit{
			"posted-sp": {
				{ID: "sp-c1", CategoryID: "groc", Amount: -10.00, Notes: "Groceries"},
				{ID: "sp-c2", CategoryID: "home", Amount: -20.00, Notes: "Home"},
			},
		},
	}
	orch := &Orchestrator{
		storage:              store,
		reconciliationClient: client,
		syncMeta:             handlers.SyncMetadataConfig{SyncTagID: "tag-itemized"},
		logger:               reconciliationTestLogger(),
	}
	processed, skipped, err := orch.processOrder(context.Background(), order, nil, make(map[string]bool), nil, nil, Options{})
	require.NoError(t, err)
	assert.True(t, processed)
	assert.False(t, skipped)
	assert.Equal(t, []string{"u-tag", "tag-itemized"}, client.tagsByID["posted-sp"])
	assert.Equal(t, []string{"u-tag", "tag-itemized"}, client.tagsByID["sp-c1"])
	assert.Equal(t, []string{"u-tag", "tag-itemized"}, client.tagsByID["sp-c2"])

	// NewOrchestrator with full clients wires syncMeta across all three handlers
	reviewFalse := false
	fullOrch := NewOrchestrator(
		&MockProvider{},
		&clients.Clients{
			Monarch:             &monarch.Client{},
			Categorizer:         newTestCategorizer(nil, nil, ""),
			ReviewLowConfidence: &reviewFalse,
		},
		store,
		reconciliationTestLogger(),
	)
	require.NotNil(t, fullOrch.amazonHandler)
	require.NotNil(t, fullOrch.walmartHandler)
	require.NotNil(t, fullOrch.simpleHandler)
	assert.False(t, fullOrch.syncMeta.ShouldReviewLowConfidence())
}

func TestReviewFindings_ReconciliationEdgeCases(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)

	t.Run("redirected matching split preserves existing tags on split children", func(t *testing.T) {
		order := reconciliationTestOrder("ORDER-CHILD-TAG-PRESERVE", orderDate, 30.00)
		store := storage.NewMockRepository()
		store.AddRecord(&storage.ProcessingRecord{
			OrderID:           order.GetID(),
			Provider:          "Amazon",
			TransactionID:     "pending-sp2",
			OrderDate:         orderDate,
			ProcessedAt:       orderDate,
			TransactionAmount: -30.00,
			SplitCount:        2,
			Status:            "provisional",
			Splits: []storage.SplitDetail{
				{CategoryID: "groc", Amount: -10.00, Notes: "Groceries"},
				{CategoryID: "home", Amount: -20.00, Notes: "Home"},
			},
		})
		client := &reconciliationTestClient{
			detailsByID: map[string]*monarch.TransactionDetails{
				"pending-sp2": {
					Transaction: &monarch.Transaction{
						ID: "posted-sp2", Amount: -30.00, Pending: false,
						Tags: []*monarch.Tag{{ID: "parent-tag"}},
					},
				},
				"child-sp1": {
					Transaction: &monarch.Transaction{
						ID: "child-sp1", Amount: -10.00,
						Tags: []*monarch.Tag{{ID: "child-user-tag"}},
					},
				},
				"child-sp2": {
					Transaction: &monarch.Transaction{
						ID: "child-sp2", Amount: -20.00,
						Tags: []*monarch.Tag{{ID: "parent-tag"}, {ID: "tag-itemized"}},
					},
				},
			},
			splitsByID: map[string][]*monarch.TransactionSplit{
				"posted-sp2": {
					{ID: "child-sp1", CategoryID: "groc", Amount: -10.00, Notes: "Groceries"},
					{ID: "child-sp2", CategoryID: "home", Amount: -20.00, Notes: "Home"},
				},
			},
		}
		orch := &Orchestrator{
			storage:              store,
			reconciliationClient: client,
			syncMeta:             handlers.SyncMetadataConfig{SyncTagID: "tag-itemized"},
			logger:               reconciliationTestLogger(),
		}

		processed, skipped, err := orch.processOrder(context.Background(), order, nil, make(map[string]bool), nil, nil, Options{})
		require.NoError(t, err)
		assert.True(t, processed)
		assert.False(t, skipped)
		assert.Equal(t, []string{"child-user-tag", "parent-tag", "tag-itemized"}, client.tagsByID["child-sp1"], "must preserve child-user-tag")
		assert.NotContains(t, client.tagsByID, "child-sp2", "child-sp2 already has both parent-tag and tag-itemized")
	})

	t.Run("unmapped provisional single-category order restores MonarchNotes and NeedsReview=true", func(t *testing.T) {
		store := storage.NewMockRepository()
		orch := &Orchestrator{
			storage:  store,
			syncMeta: handlers.SyncMetadataConfig{SyncTagID: "tag-itemized"},
			logger:   reconciliationTestLogger(),
		}
		orderWithItems := &mockSimpleOrder{
			id:           "ORDER-UNMAPPED-PROV",
			date:         orderDate,
			total:        18.00,
			subtotal:     18.00,
			providerName: "Amazon",
			items:        []providers.OrderItem{&mockOrderItem{name: "Weird Widget", price: 18.00, quantity: 1}},
		}
		pendingTx := &monarch.Transaction{ID: "pending-unmapped", Amount: -18.00, Pending: true}
		orch.recordSuccessWithResult(orderWithItems, pendingTx, nil, false, &handlers.ProcessResult{
			Processed:        true,
			Transaction:      pendingTx,
			CategoryID:       "",
			CategoryName:     "Bogus Category",
			MonarchNotes:     "Bogus Category:\n- Weird Widget $18.00",
			CategorizedItems: []categorizer.Item{{Name: "Weird Widget", Price: 18.00, Quantity: 1}},
			Categorizations: []categorizer.ItemCategorization{{
				ItemName: "Weird Widget", CategoryID: "", CategoryName: "Bogus Category",
				Confidence: 0.96, Source: categorizer.SourceLLM,
			}},
		})

		client := &reconciliationTestClient{
			detailsByID: map[string]*monarch.TransactionDetails{
				"pending-unmapped": {
					Transaction: &monarch.Transaction{
						ID: "posted-unmapped", Amount: -18.00, Pending: false,
					},
				},
			},
		}
		orch.reconciliationClient = client

		processed, skipped, err := orch.processOrder(context.Background(), orderWithItems, nil, make(map[string]bool), nil, nil, Options{})
		require.NoError(t, err)
		assert.True(t, processed)
		assert.False(t, skipped)
		require.NotNil(t, client.updatedParams)
		assert.Nil(t, client.updatedParams.CategoryID, "unmapped category ID must remain unset")
		require.NotNil(t, client.updatedParams.Notes)
		assert.Equal(t, "Bogus Category:\n- Weird Widget $18.00", *client.updatedParams.Notes)
		require.NotNil(t, client.updatedParams.NeedsReview)
		assert.True(t, *client.updatedParams.NeedsReview, "unmapped LLM item must keep NeedsReview=true")
		assert.Equal(t, []string{"tag-itemized"}, client.tagsByID["posted-unmapped"])
	})

	t.Run("redirected matching state still reconciles NeedsReview when posted row differs", func(t *testing.T) {
		order := reconciliationTestOrder("ORDER-REDIRECTED-REVIEW", orderDate, 25.75)
		store := storage.NewMockRepository()
		store.AddRecord(&storage.ProcessingRecord{
			OrderID:           order.GetID(),
			Provider:          "Amazon",
			TransactionID:     "pending-rev",
			OrderDate:         orderDate,
			ProcessedAt:       orderDate,
			TransactionAmount: -25.75,
			Status:            "provisional",
			CategoryID:        "auto",
			CategoryName:      "Auto Maintenance",
			MonarchNotes:      "Auto Maintenance:\n- Air filter $25.75",
			Items: []storage.OrderItem{{
				Name: "Air filter", Quantity: 1, UnitPrice: 25.75, TotalPrice: 25.75,
				CategoryID: "auto", Category: "Auto Maintenance", Source: categorizer.SourceLLM, Confidence: 0.50,
			}},
		})
		client := &reconciliationTestClient{
			detailsByID: map[string]*monarch.TransactionDetails{
				"pending-rev": {
					Transaction: &monarch.Transaction{
						ID:          "posted-rev",
						Amount:      -25.75,
						Pending:     false,
						NeedsReview: false, // Monarch cleared review on redirect even though item had 0.50 confidence
						Category:    &monarch.TransactionCategory{ID: "auto", Name: "Auto Maintenance"},
						Notes:       "Auto Maintenance:\n- Air filter $25.75",
					},
				},
			},
		}
		orch := &Orchestrator{
			storage:              store,
			reconciliationClient: client,
			logger:               reconciliationTestLogger(),
		}

		processed, skipped, err := orch.processOrder(context.Background(), order, nil, make(map[string]bool), nil, nil, Options{})
		require.NoError(t, err)
		assert.True(t, processed)
		assert.False(t, skipped)
		require.NotNil(t, client.updatedCalls["posted-rev"], "must update NeedsReview when posted replacement differs")
		require.NotNil(t, client.updatedCalls["posted-rev"].NeedsReview)
		assert.True(t, *client.updatedCalls["posted-rev"].NeedsReview)
	})

	t.Run("sameIDSafeRepairNeeded skips legitimate target category whose name contains temp", func(t *testing.T) {
		order := reconciliationTestOrder("ORDER-TEMP-HOUSING", orderDate, 200.00)
		store := storage.NewMockRepository()
		store.AddRecord(&storage.ProcessingRecord{
			OrderID:           order.GetID(),
			Provider:          "Amazon",
			TransactionID:     "posted-temp-housing",
			OrderDate:         orderDate,
			ProcessedAt:       orderDate,
			TransactionAmount: -200.00,
			Status:            "success",
			CategoryID:        "cat-temp-housing",
			CategoryName:      "Temp Housing",
			MonarchNotes:      "Temp Housing:\n- Bedding $200.00",
		})
		tx := &monarch.Transaction{
			ID:       "posted-temp-housing",
			Amount:   -200.00,
			Pending:  false,
			Category: &monarch.TransactionCategory{ID: "cat-temp-housing", Name: "Temp Housing"},
			Notes:    "Temp Housing:\n- Bedding $200.00",
		}
		orch := &Orchestrator{
			storage:              store,
			reconciliationClient: &reconciliationTestClient{},
			logger:               reconciliationTestLogger(),
		}

		processed, skipped, err := orch.processOrder(context.Background(), order, []*monarch.Transaction{tx}, make(map[string]bool), nil, nil, Options{})
		require.NoError(t, err)
		assert.False(t, processed, "already in target Temp Housing category -> should skip as already processed")
		assert.True(t, skipped)
	})

	t.Run("reconciles OwnerUserID on redirected single and split transactions", func(t *testing.T) {
		ownerID := "user-wife"

		// Single transaction with matching category/notes but missing owner
		singleOrder := reconciliationTestOrder("ORDER-OWN-SINGLE", orderDate, 19.99)
		store := storage.NewMockRepository()
		store.AddRecord(&storage.ProcessingRecord{
			OrderID:           singleOrder.GetID(),
			Provider:          "Amazon",
			TransactionID:     "pending-own-1",
			OrderDate:         orderDate,
			ProcessedAt:       orderDate,
			TransactionAmount: -19.99,
			Status:            "provisional",
			CategoryID:        "auto",
			CategoryName:      "Auto Maintenance",
			MonarchNotes:      "Auto Maintenance:\n- Wiper $19.99",
		})
		client := &reconciliationTestClient{
			detailsByID: map[string]*monarch.TransactionDetails{
				"pending-own-1": {
					Transaction: &monarch.Transaction{
						ID:       "posted-own-1",
						Amount:   -19.99,
						Pending:  false,
						Category: &monarch.TransactionCategory{ID: "auto", Name: "Auto Maintenance"},
						Notes:    "Auto Maintenance:\n- Wiper $19.99",
					},
				},
			},
		}
		orch := &Orchestrator{
			storage:              store,
			reconciliationClient: client,
			syncMeta:             handlers.SyncMetadataConfig{OwnerUserID: &ownerID},
			logger:               reconciliationTestLogger(),
		}

		processed, skipped, err := orch.processOrder(context.Background(), singleOrder, nil, make(map[string]bool), nil, nil, Options{})
		require.NoError(t, err)
		assert.True(t, processed)
		assert.False(t, skipped)
		require.NotNil(t, client.updatedCalls["posted-own-1"])
		require.NotNil(t, client.updatedCalls["posted-own-1"].OwnerUserID)
		assert.Equal(t, "user-wife", *client.updatedCalls["posted-own-1"].OwnerUserID)

		// Split transaction with matching splits reconciles parent + mismatched child owner
		splitOrder := reconciliationTestOrder("ORDER-OWN-SPLIT", orderDate, 30.00)
		store.AddRecord(&storage.ProcessingRecord{
			OrderID:           splitOrder.GetID(),
			Provider:          "Amazon",
			TransactionID:     "pending-own-2",
			OrderDate:         orderDate,
			ProcessedAt:       orderDate,
			TransactionAmount: -30.00,
			Status:            "provisional",
			Splits: []storage.SplitDetail{
				{CategoryID: "groc", Amount: -20.00, Notes: "Milk"},
				{CategoryID: "home", Amount: -10.00, Notes: "Soap"},
			},
		})
		splitClient := &reconciliationTestClient{
			detailsByID: map[string]*monarch.TransactionDetails{
				"pending-own-2": {
					Transaction: &monarch.Transaction{ID: "posted-own-2", Amount: -30.00, Pending: false},
				},
				"child-1": {
					Transaction: &monarch.Transaction{ID: "child-1", Amount: -20.00, OwnedByUser: &monarch.HouseholdUser{ID: "user-wife"}},
				},
				"child-2": {
					Transaction: &monarch.Transaction{ID: "child-2", Amount: -10.00, OwnedByUser: nil},
				},
			},
			splitsByID: map[string][]*monarch.TransactionSplit{
				"posted-own-2": {
					{ID: "child-1", CategoryID: "groc", Amount: -20.00, Notes: "Milk"},
					{ID: "child-2", CategoryID: "home", Amount: -10.00, Notes: "Soap"},
				},
			},
		}
		orch.reconciliationClient = splitClient

		processed, skipped, err = orch.processOrder(context.Background(), splitOrder, nil, make(map[string]bool), nil, nil, Options{})
		require.NoError(t, err)
		assert.True(t, processed)
		assert.False(t, skipped)
		require.NotNil(t, splitClient.updatedCalls["posted-own-2"])
		assert.Equal(t, "user-wife", *splitClient.updatedCalls["posted-own-2"].OwnerUserID)
		assert.Nil(t, splitClient.updatedCalls["child-1"], "child-1 already matches owner")
		require.NotNil(t, splitClient.updatedCalls["child-2"])
		assert.Equal(t, "user-wife", *splitClient.updatedCalls["child-2"].OwnerUserID)
	})
}

func TestRecordCategorizations_SourceNoneAndEmptyCategoryPreserved(t *testing.T) {
	// Even if a stored SourceNone item has a retailer Category string and Unmapped=false,
	// recordCategorizations must keep CategoryID == "" rather than substituting item.Category.
	rec := &storage.ProcessingRecord{
		CategoryID: "should-not-bleed-into-source-none",
		Items: []storage.OrderItem{
			{
				Name:     "Mystery Item",
				Category: "Home & Kitchen",
				Source:   categorizer.SourceNone,
				Unmapped: false,
			},
		},
	}
	cats := recordCategorizations(rec)
	require.Len(t, cats, 1)
	assert.Empty(t, cats[0].CategoryID)
	assert.Equal(t, categorizer.SourceNone, cats[0].Source)

	// attachItemCategorizations must mark SourceNone with empty CategoryID as Unmapped=true
	// and persist NeedsReview and CacheSource.
	stored := []storage.OrderItem{
		{Name: "Mystery Item", Category: "Home & Kitchen"},
		{Name: "Cached Low", Category: "Electronics"},
	}
	attached := attachItemCategorizations(stored, []categorizer.Item{
		{Name: "Mystery Item"},
		{Name: "Cached Low"},
	}, []categorizer.ItemCategorization{
		{ItemName: "Mystery Item", CategoryID: "", Source: categorizer.SourceNone, NeedsReview: true},
		{ItemName: "Cached Low", CategoryID: "elec", CategoryName: "Electronics", Confidence: 0.52, Source: categorizer.SourceCache, CacheSource: categorizer.SourceLLM, NeedsReview: true},
	})
	require.Len(t, attached, 2)
	assert.True(t, attached[0].Unmapped)
	assert.True(t, attached[0].NeedsReview)
	assert.True(t, attached[1].NeedsReview)
	assert.Equal(t, categorizer.SourceLLM, attached[1].CacheSource)

	roundTrip := recordCategorizations(&storage.ProcessingRecord{Items: attached})
	require.Len(t, roundTrip, 2)
	assert.Empty(t, roundTrip[0].CategoryID)
	assert.True(t, roundTrip[0].NeedsReview)
	assert.Equal(t, categorizer.SourceNone, roundTrip[0].Source)
	assert.Equal(t, "elec", roundTrip[1].CategoryID)
	assert.True(t, roundTrip[1].NeedsReview)
	assert.Equal(t, categorizer.SourceLLM, roundTrip[1].CacheSource)
}

func TestProcessOrder_PreservesManualSplitEditsOnPostedTransaction(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name           string
		orderID        string
		recordedTxnID  string
		postedTxnID    string
		hiddenParent   bool
		hasSplitsFlag  bool
		initialStatus  string
		cachedSplits   []storage.SplitDetail
		liveSplits     []*monarch.TransactionSplit
		wantReapply    bool
		wantFinalTxnID string
	}{
		{
			name:          "same-ID hidden parent with edited child category preserves edits",
			orderID:       "ORDER-EDIT-CAT",
			recordedTxnID: "txn-cat",
			postedTxnID:   "txn-cat",
			hiddenParent:  true,
			hasSplitsFlag: false,
			initialStatus: "provisional",
			cachedSplits: []storage.SplitDetail{
				{CategoryID: "home", Amount: -33.57, Notes: "Home:\n- Vase $33.57"},
				{CategoryID: "household", Amount: -24.71, Notes: "Household:\n- Soap $24.71"},
			},
			liveSplits: []*monarch.TransactionSplit{
				{ID: "child-1", CategoryID: "gifts", Amount: -33.57, Notes: "Home:\n- Vase $33.57"},
				{ID: "child-2", CategoryID: "household", Amount: -24.71, Notes: "Household:\n- Soap $24.71"},
			},
			wantReapply:    false,
			wantFinalTxnID: "txn-cat",
		},
		{
			name:          "same-ID listed credit with edited child note preserves edits",
			orderID:       "ORDER-EDIT-NOTE",
			recordedTxnID: "txn-note",
			postedTxnID:   "txn-note",
			hiddenParent:  false,
			hasSplitsFlag: true,
			initialStatus: "provisional",
			cachedSplits: []storage.SplitDetail{
				{CategoryID: "home", Amount: 20.00, Notes: "Home:\n- Return A $20.00"},
				{CategoryID: "pets", Amount: 10.00, Notes: "Pets:\n- Return B $10.00"},
			},
			liveSplits: []*monarch.TransactionSplit{
				{ID: "child-1", CategoryID: "home", Amount: 20.00, Notes: "my manual note"},
				{ID: "child-2", CategoryID: "pets", Amount: 10.00, Notes: "Pets:\n- Return B $10.00"},
			},
			wantReapply:    false,
			wantFinalTxnID: "txn-note",
		},
		{
			name:          "Monarch-redirected posted transaction with edited splits preserves edits and retargets",
			orderID:       "ORDER-REDIRECT-EDIT",
			recordedTxnID: "pending-redir",
			postedTxnID:   "posted-redir",
			hiddenParent:  false,
			hasSplitsFlag: true,
			initialStatus: "provisional",
			cachedSplits: []storage.SplitDetail{
				{CategoryID: "home", Amount: -33.57, Notes: "Home:\n- Vase $33.57"},
				{CategoryID: "household", Amount: -24.71, Notes: "Household:\n- Soap $24.71"},
			},
			liveSplits: []*monarch.TransactionSplit{
				{ID: "child-1", CategoryID: "decor", Amount: -33.57, Notes: "edited"},
				{ID: "child-2", CategoryID: "household", Amount: -24.71, Notes: "Household:\n- Soap $24.71"},
			},
			wantReapply:    false,
			wantFinalTxnID: "posted-redir",
		},
		{
			name:          "same-ID posted transaction that lost all splits reapplies cached splits",
			orderID:       "ORDER-LOST-SAME",
			recordedTxnID: "txn-lost-same",
			postedTxnID:   "txn-lost-same",
			hiddenParent:  false,
			hasSplitsFlag: false,
			initialStatus: "provisional",
			cachedSplits: []storage.SplitDetail{
				{CategoryID: "home", Amount: -33.57, Notes: "Home:\n- Vase $33.57"},
				{CategoryID: "household", Amount: -24.71, Notes: "Household:\n- Soap $24.71"},
			},
			liveSplits:     nil,
			wantReapply:    true,
			wantFinalTxnID: "txn-lost-same",
		},
		{
			name:          "redirected posted transaction that lost all splits reapplies cached splits",
			orderID:       "ORDER-LOST-REDIR",
			recordedTxnID: "pending-lost",
			postedTxnID:   "posted-lost",
			hiddenParent:  false,
			hasSplitsFlag: false,
			initialStatus: "provisional",
			cachedSplits: []storage.SplitDetail{
				{CategoryID: "home", Amount: -33.57, Notes: "Home:\n- Vase $33.57"},
				{CategoryID: "household", Amount: -24.71, Notes: "Household:\n- Soap $24.71"},
			},
			liveSplits:     nil,
			wantReapply:    true,
			wantFinalTxnID: "posted-lost",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			total := 58.28
			amount := -58.28
			if len(tc.cachedSplits) > 0 && tc.cachedSplits[0].Amount > 0 {
				total = -30.00
				amount = 30.00
			}
			order := reconciliationTestOrder(tc.orderID, orderDate, total)
			store := storage.NewMockRepository()
			store.AddRecord(&storage.ProcessingRecord{
				OrderID:           order.GetID(),
				Provider:          "Amazon",
				TransactionID:     tc.recordedTxnID,
				OrderDate:         orderDate,
				ProcessedAt:       orderDate,
				TransactionAmount: amount,
				SplitCount:        len(tc.cachedSplits),
				Status:            tc.initialStatus,
				Splits:            tc.cachedSplits,
			})
			require.NoError(t, store.ReplaceOrderTransactions(order.GetID(), []storage.OrderTransaction{
				{OrderID: order.GetID(), TransactionID: tc.recordedTxnID, Role: "matched", Amount: amount},
			}))
			require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
				OrderID:       order.GetID(),
				TransactionID: tc.recordedTxnID,
				Role:          storage.SnapshotRoleMatched,
			}))

			posted := &monarch.Transaction{
				ID:        tc.postedTxnID,
				Amount:    amount,
				Date:      monarch.Date{Time: orderDate},
				Pending:   false,
				HasSplits: tc.hasSplitsFlag,
			}
			client := &reconciliationTestClient{
				detailsByID: map[string]*monarch.TransactionDetails{
					tc.recordedTxnID: {Transaction: posted},
				},
				splitsByID: map[string][]*monarch.TransactionSplit{
					tc.postedTxnID: tc.liveSplits,
				},
			}
			var listed []*monarch.Transaction
			if !tc.hiddenParent {
				listed = []*monarch.Transaction{posted}
			}

			orch := &Orchestrator{
				storage:              store,
				reconciliationClient: client,
				logger:               reconciliationTestLogger(),
			}

			processed, skipped, report, err := orch.processOrderWithReport(
				context.Background(),
				order,
				listed,
				make(map[string]bool),
				nil,
				nil,
				Options{},
			)
			require.NoError(t, err)
			assert.True(t, processed)
			assert.False(t, skipped)
			require.NotNil(t, report)

			if tc.wantReapply {
				assert.Equal(t, tc.postedTxnID, client.updatedSplitsID)
				require.Len(t, client.updatedSplits, len(tc.cachedSplits))
			} else {
				assert.Empty(t, client.updatedSplitsID, "must not overwrite manually edited splits")
				assert.Empty(t, client.updatedCalls, "must not mutate parent or child when preserving manual edits")
				assert.Contains(t, report.Reason, "preserved existing splits")
			}

			record, getErr := store.GetRecord(order.GetID())
			require.NoError(t, getErr)
			assert.Equal(t, "success", record.Status)
			assert.Equal(t, tc.wantFinalTxnID, record.TransactionID)

			if tc.recordedTxnID != tc.postedTxnID {
				snaps, snapErr := store.GetTransactionSnapshots(order.GetID())
				require.NoError(t, snapErr)
				require.Len(t, snaps, 1)
				assert.Equal(t, tc.postedTxnID, snaps[0].TransactionID)
				txns, txnErr := store.GetOrderTransactions(order.GetID())
				require.NoError(t, txnErr)
				var active []storage.OrderTransaction
				for _, tx := range txns {
					if tx.SupersededAt == "" {
						active = append(active, tx)
					}
				}
				require.Len(t, active, 1)
				assert.Equal(t, tc.postedTxnID, active[0].TransactionID)
			}

			// Subsequent sync skips cleanly without touching Monarch.
			client.updatedSplitsID = ""
			client.updatedCalls = nil
			processed, skipped, nextReport, nextErr := orch.processOrderWithReport(
				context.Background(),
				order,
				listed,
				make(map[string]bool),
				nil,
				nil,
				Options{},
			)
			require.NoError(t, nextErr)
			assert.False(t, processed)
			assert.True(t, skipped)
			require.NotNil(t, nextReport)
			assert.Equal(t, OutcomeSkippedProcessed, nextReport.Outcome)
			assert.Empty(t, client.updatedSplitsID)
			assert.Empty(t, client.updatedCalls)
		})
	}
}

func TestProcessOrder_PreservesManualSplitsOnSingleCategoryProvisional(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	order := reconciliationTestOrder("ORDER-SINGLE-MANUAL-SPLIT", orderDate, 25.75)
	store := storage.NewMockRepository()
	store.AddRecord(&storage.ProcessingRecord{
		OrderID:           order.GetID(),
		Provider:          "Amazon",
		TransactionID:     "txn-single-split",
		OrderDate:         orderDate,
		ProcessedAt:       orderDate,
		TransactionAmount: -25.75,
		Status:            "provisional",
		CategoryID:        "auto",
		CategoryName:      "Auto Maintenance",
		MonarchNotes:      "Auto Maintenance:\n- Air filter $25.75",
	})
	// Decode from Monarch's GraphQL JSON shape to verify monarch-go v2.4.1
	// populates HasSplits from hasSplitTransactions end-to-end.
	var posted monarch.Transaction
	require.NoError(t, json.Unmarshal([]byte(`{
		"id": "txn-single-split",
		"amount": -25.75,
		"date": "2026-07-26",
		"pending": false,
		"hasSplitTransactions": true,
		"category": {"id": "split", "name": "Split"}
	}`), &posted))
	require.True(t, posted.HasSplits)
	client := &reconciliationTestClient{
		detailsByID: map[string]*monarch.TransactionDetails{
			"txn-single-split": {Transaction: &posted},
		},
	}
	orch := &Orchestrator{
		storage:              store,
		reconciliationClient: client,
		logger:               reconciliationTestLogger(),
	}

	processed, skipped, report, err := orch.processOrderWithReport(
		context.Background(),
		order,
		[]*monarch.Transaction{&posted},
		make(map[string]bool),
		nil,
		nil,
		Options{},
	)
	require.NoError(t, err)
	assert.True(t, processed)
	assert.False(t, skipped)
	require.NotNil(t, report)
	assert.Contains(t, report.Reason, "preserved existing splits")
	assert.Empty(t, client.updatedCalls)
	assert.Empty(t, client.updatedSplitsID)
	record, getErr := store.GetRecord(order.GetID())
	require.NoError(t, getErr)
	assert.Equal(t, "success", record.Status)
}

func TestProcessOrder_StaleHasSplitsFlagWithNoChildrenReappliesSplits(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	order := reconciliationTestOrder("ORDER-STALE-FLAG", orderDate, 58.28)
	store := storage.NewMockRepository()
	store.AddRecord(&storage.ProcessingRecord{
		OrderID:           order.GetID(),
		Provider:          "Amazon",
		TransactionID:     "txn-stale",
		OrderDate:         orderDate,
		ProcessedAt:       orderDate,
		TransactionAmount: -58.28,
		SplitCount:        2,
		Status:            "provisional",
		Splits: []storage.SplitDetail{
			{CategoryID: "home", Amount: -33.57, Notes: "Home"},
			{CategoryID: "household", Amount: -24.71, Notes: "Household"},
		},
	})
	posted := &monarch.Transaction{
		ID:        "txn-stale",
		Amount:    -58.28,
		Date:      monarch.Date{Time: orderDate},
		Pending:   false,
		HasSplits: true, // stale flag while live child list is empty
	}
	client := &reconciliationTestClient{
		detailsByID: map[string]*monarch.TransactionDetails{
			"txn-stale": {Transaction: posted},
		},
		splitsByID: map[string][]*monarch.TransactionSplit{},
	}
	orch := &Orchestrator{
		storage:              store,
		reconciliationClient: client,
		logger:               reconciliationTestLogger(),
	}

	processed, skipped, _, err := orch.processOrderWithReport(
		context.Background(), order, []*monarch.Transaction{posted}, make(map[string]bool), nil, nil, Options{},
	)
	require.NoError(t, err)
	assert.True(t, processed)
	assert.False(t, skipped)
	assert.Equal(t, "txn-stale", client.updatedSplitsID)
	require.Len(t, client.updatedSplits, 2)
}

func TestProcessOrder_MatchingOwnerDoesNotMarkSnapshotOwnerModified(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	ownerID := "user-wife"
	order := reconciliationTestOrder("ORDER-OWN-ALREADY-MATCH", orderDate, 25.75)
	store := storage.NewMockRepository()
	store.AddRecord(&storage.ProcessingRecord{
		OrderID:           order.GetID(),
		Provider:          "Amazon",
		TransactionID:     "txn-own-match",
		OrderDate:         orderDate,
		ProcessedAt:       orderDate,
		TransactionAmount: -25.75,
		Status:            "provisional",
		CategoryID:        "auto",
		CategoryName:      "Auto Maintenance",
		MonarchNotes:      "Auto Maintenance:\n- Air filter $25.75",
	})
	require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
		OrderID:       order.GetID(),
		TransactionID: "txn-own-match",
		Role:          storage.SnapshotRoleMatched,
		OwnerModified: false,
	}))
	posted := &monarch.Transaction{
		ID:          "txn-own-match",
		Amount:      -25.75,
		Date:        monarch.Date{Time: orderDate},
		Category:    &monarch.TransactionCategory{ID: "auto", Name: "Auto Maintenance"},
		Notes:       "Auto Maintenance:\n- Air filter $25.75",
		OwnedByUser: &monarch.HouseholdUser{ID: ownerID},
	}
	client := &reconciliationTestClient{
		detailsByID: map[string]*monarch.TransactionDetails{
			"txn-own-match": {Transaction: posted},
		},
	}
	orch := &Orchestrator{
		storage:              store,
		reconciliationClient: client,
		syncMeta:             handlers.SyncMetadataConfig{OwnerUserID: &ownerID},
		logger:               reconciliationTestLogger(),
	}

	processed, _, _, err := orch.processOrderWithReport(
		context.Background(), order, []*monarch.Transaction{posted}, make(map[string]bool), nil, nil, Options{},
	)
	require.NoError(t, err)
	assert.True(t, processed)
	assert.Empty(t, client.updatedCalls)
	snaps, snapErr := store.GetTransactionSnapshots(order.GetID())
	require.NoError(t, snapErr)
	require.Len(t, snaps, 1)
	assert.False(t, snaps[0].OwnerModified, "must not mark OwnerModified when no owner write was attempted")
}

func TestProcessOrder_RetriesFailedMetadataDuringReconciliation(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	ownerID := "user-wife"

	t.Run("provisional order stays provisional and retries owner update without rewriting splits", func(t *testing.T) {
		order := reconciliationTestOrder("ORDER-META-RETRY", orderDate, 30.00)
		store := storage.NewMockRepository()
		store.AddRecord(&storage.ProcessingRecord{
			OrderID:           order.GetID(),
			Provider:          "Amazon",
			TransactionID:     "txn-meta-retry",
			OrderDate:         orderDate,
			ProcessedAt:       orderDate,
			TransactionAmount: -30.00,
			SplitCount:        2,
			Status:            "provisional",
			Splits: []storage.SplitDetail{
				{CategoryID: "groc", Amount: -20.00, Notes: "Milk"},
				{CategoryID: "home", Amount: -10.00, Notes: "Soap"},
			},
		})
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			OrderID:       order.GetID(),
			TransactionID: "txn-meta-retry",
			Role:          storage.SnapshotRoleMatched,
			OwnerModified: false,
		}))

		posted := &monarch.Transaction{ID: "txn-meta-retry", Amount: -30.00, Date: monarch.Date{Time: orderDate}}
		client := &reconciliationTestClient{
			detailsByID: map[string]*monarch.TransactionDetails{
				"txn-meta-retry": {Transaction: posted},
				"child-1":        {Transaction: &monarch.Transaction{ID: "child-1", Amount: -20.00, OwnedByUser: nil}},
				"child-2":        {Transaction: &monarch.Transaction{ID: "child-2", Amount: -10.00, OwnedByUser: nil}},
			},
			splitsByID: map[string][]*monarch.TransactionSplit{
				"txn-meta-retry": {
					{ID: "child-1", CategoryID: "groc", Amount: -20.00, Notes: "Milk"},
					{ID: "child-2", CategoryID: "home", Amount: -10.00, Notes: "Soap"},
				},
			},
			updateErrByID: map[string]error{
				"child-2": assert.AnError,
			},
		}
		orch := &Orchestrator{
			storage:              store,
			reconciliationClient: client,
			syncMeta:             handlers.SyncMetadataConfig{OwnerUserID: &ownerID},
			logger:               reconciliationTestLogger(),
		}

		// Run 1: child-2 owner update fails.
		processed, skipped, report, err := orch.processOrderWithReport(
			context.Background(), order, []*monarch.Transaction{posted}, make(map[string]bool), nil, nil, Options{},
		)
		require.Error(t, err)
		assert.False(t, processed)
		assert.False(t, skipped)
		require.NotNil(t, report)
		assert.Equal(t, OutcomeError, report.Outcome)
		assert.Empty(t, client.updatedSplitsID)

		record, getErr := store.GetRecord(order.GetID())
		require.NoError(t, getErr)
		assert.Equal(t, "provisional", record.Status, "failed metadata must keep record retryable")

		snaps, snapErr := store.GetTransactionSnapshots(order.GetID())
		require.NoError(t, snapErr)
		require.Len(t, snaps, 1)
		assert.True(t, snaps[0].OwnerModified, "snapshot must record owner mutation before mutating owner")

		// Run 2: clear injected error, mark parent+child-1 as already updated; only child-2 is retried.
		delete(client.updateErrByID, "child-2")
		posted.OwnedByUser = &monarch.HouseholdUser{ID: ownerID}
		client.detailsByID["child-1"].Transaction.OwnedByUser = &monarch.HouseholdUser{ID: ownerID}
		client.updatedCalls = nil

		processed, skipped, report, err = orch.processOrderWithReport(
			context.Background(), order, []*monarch.Transaction{posted}, make(map[string]bool), nil, nil, Options{},
		)
		require.NoError(t, err)
		assert.True(t, processed)
		assert.False(t, skipped)
		require.NotNil(t, report)
		assert.Equal(t, OutcomeReconciled, report.Outcome)
		assert.Empty(t, client.updatedSplitsID)
		assert.Nil(t, client.updatedCalls["txn-meta-retry"])
		assert.Nil(t, client.updatedCalls["child-1"])
		require.NotNil(t, client.updatedCalls["child-2"])
		require.NotNil(t, client.updatedCalls["child-2"].OwnerUserID)
		assert.Equal(t, ownerID, *client.updatedCalls["child-2"].OwnerUserID)

		record, getErr = store.GetRecord(order.GetID())
		require.NoError(t, getErr)
		assert.Equal(t, "success", record.Status)
	})

	t.Run("redirected legacy success stays unfinalized on metadata failure and retries", func(t *testing.T) {
		order := reconciliationTestOrder("ORDER-REDIR-META-RETRY", orderDate, 25.75)
		store := storage.NewMockRepository()
		store.AddRecord(&storage.ProcessingRecord{
			OrderID:           order.GetID(),
			Provider:          "Amazon",
			TransactionID:     "pending-legacy",
			OrderDate:         orderDate,
			ProcessedAt:       orderDate,
			TransactionAmount: -25.75,
			Status:            "success",
			CategoryID:        "auto",
			CategoryName:      "Auto Maintenance",
			MonarchNotes:      "Auto Maintenance:\n- Air filter $25.75",
		})
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			OrderID:       order.GetID(),
			TransactionID: "pending-legacy",
			Role:          storage.SnapshotRoleMatched,
			OwnerModified: false,
		}))

		posted := &monarch.Transaction{
			ID:       "posted-legacy",
			Amount:   -25.75,
			Date:     monarch.Date{Time: orderDate},
			Category: &monarch.TransactionCategory{ID: "auto", Name: "Auto Maintenance"},
			Notes:    "Auto Maintenance:\n- Air filter $25.75",
		}
		client := &reconciliationTestClient{
			detailsByID: map[string]*monarch.TransactionDetails{
				"pending-legacy": {Transaction: posted},
			},
			updateErrByID: map[string]error{"posted-legacy": assert.AnError},
		}
		orch := &Orchestrator{
			storage:              store,
			reconciliationClient: client,
			syncMeta:             handlers.SyncMetadataConfig{OwnerUserID: &ownerID},
			logger:               reconciliationTestLogger(),
		}

		// Run 1 fails metadata update; record still points to pending-legacy so Run 2 retries.
		processed, _, report, err := orch.processOrderWithReport(
			context.Background(), order, []*monarch.Transaction{posted}, make(map[string]bool), nil, nil, Options{},
		)
		require.Error(t, err)
		assert.False(t, processed)
		require.NotNil(t, report)
		assert.Equal(t, OutcomeError, report.Outcome)
		record, getErr := store.GetRecord(order.GetID())
		require.NoError(t, getErr)
		assert.Equal(t, "pending-legacy", record.TransactionID)

		// Run 2 succeeds and finalizes to posted-legacy.
		delete(client.updateErrByID, "posted-legacy")
		processed, _, report, err = orch.processOrderWithReport(
			context.Background(), order, []*monarch.Transaction{posted}, make(map[string]bool), nil, nil, Options{},
		)
		require.NoError(t, err)
		assert.True(t, processed)
		require.NotNil(t, report)
		assert.Equal(t, OutcomeReconciled, report.Outcome)
		record, getErr = store.GetRecord(order.GetID())
		require.NoError(t, getErr)
		assert.Equal(t, "posted-legacy", record.TransactionID)
		assert.Equal(t, "success", record.Status)
		assert.Nil(t, client.updatedCalls["posted-legacy"].CategoryID)
		assert.Nil(t, client.updatedCalls["posted-legacy"].Notes)
		require.NotNil(t, client.updatedCalls["posted-legacy"].OwnerUserID)
		assert.Equal(t, ownerID, *client.updatedCalls["posted-legacy"].OwnerUserID)
	})

	t.Run("user edit between failed metadata retry and next run is preserved", func(t *testing.T) {
		order := reconciliationTestOrder("ORDER-META-THEN-EDIT", orderDate, 30.00)
		store := storage.NewMockRepository()
		store.AddRecord(&storage.ProcessingRecord{
			OrderID:           order.GetID(),
			Provider:          "Amazon",
			TransactionID:     "txn-meta-edit",
			OrderDate:         orderDate,
			ProcessedAt:       orderDate,
			TransactionAmount: -30.00,
			SplitCount:        2,
			Status:            "provisional",
			Splits: []storage.SplitDetail{
				{CategoryID: "groc", Amount: -20.00, Notes: "Milk"},
				{CategoryID: "home", Amount: -10.00, Notes: "Soap"},
			},
		})
		posted := &monarch.Transaction{ID: "txn-meta-edit", Amount: -30.00, Date: monarch.Date{Time: orderDate}}
		client := &reconciliationTestClient{
			detailsByID: map[string]*monarch.TransactionDetails{
				"txn-meta-edit": {Transaction: posted},
			},
			splitsByID: map[string][]*monarch.TransactionSplit{
				"txn-meta-edit": {
					{ID: "child-1", CategoryID: "groc", Amount: -20.00, Notes: "Milk"},
					{ID: "child-2", CategoryID: "home", Amount: -10.00, Notes: "Soap"},
				},
			},
			updateErrByID: map[string]error{"txn-meta-edit": assert.AnError},
		}
		orch := &Orchestrator{
			storage:              store,
			reconciliationClient: client,
			syncMeta:             handlers.SyncMetadataConfig{OwnerUserID: &ownerID},
			logger:               reconciliationTestLogger(),
		}

		// Run 1 fails owner update.
		_, _, _, err := orch.processOrderWithReport(
			context.Background(), order, []*monarch.Transaction{posted}, make(map[string]bool), nil, nil, Options{},
		)
		require.Error(t, err)

		// User manually edits child-1 category before Run 2.
		delete(client.updateErrByID, "txn-meta-edit")
		client.splitsByID["txn-meta-edit"][0].CategoryID = "gifts"
		client.updatedCalls = nil

		processed, _, report, err := orch.processOrderWithReport(
			context.Background(), order, []*monarch.Transaction{posted}, make(map[string]bool), nil, nil, Options{},
		)
		require.NoError(t, err)
		assert.True(t, processed)
		require.NotNil(t, report)
		assert.Contains(t, report.Reason, "preserved existing splits")
		assert.Empty(t, client.updatedSplitsID)
		assert.Empty(t, client.updatedCalls)
		record, getErr := store.GetRecord(order.GetID())
		require.NoError(t, getErr)
		assert.Equal(t, "success", record.Status)
	})
}

// B2 (sub-claim 1): On redirected !stateMatches writes, the pending snapshot's
// pre-itemize baseline must be retargeted to the posted ID BEFORE applyCachedState
// runs so post-itemize/reset fields on postedTxn do not replace the baseline.
func TestProcessOrder_RedirectedMismatchPreservesBaselineSnapshot(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	ownerNew := "user-new"

	tests := []struct {
		name      string
		splits    []storage.SplitDetail
		catID     string
		notes     string
		wantSplit bool
	}{
		{
			name: "split transaction",
			splits: []storage.SplitDetail{
				{CategoryID: "home", Amount: -33.57, Notes: "Home:\n- Vase $33.57"},
				{CategoryID: "household", Amount: -24.71, Notes: "Household:\n- Soap $24.71"},
			},
			wantSplit: true,
		},
		{
			name:      "single category transaction",
			catID:     "auto",
			notes:     "Auto:\n- Filter $58.28",
			wantSplit: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			order := reconciliationTestOrder("ORDER-B2-BASE-"+tc.name, orderDate, 58.28)
			store := storage.NewMockRepository()
			store.AddRecord(&storage.ProcessingRecord{
				OrderID:           order.GetID(),
				Provider:          "Amazon",
				TransactionID:     "pending-1",
				OrderDate:         orderDate,
				ProcessedAt:       orderDate,
				TransactionAmount: -58.28,
				SplitCount:        len(tc.splits),
				CategoryID:        tc.catID,
				MonarchNotes:      tc.notes,
				Status:            "provisional",
				Splits:            tc.splits,
			})
			require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
				OrderID:              order.GetID(),
				TransactionID:        "pending-1",
				Role:                 storage.SnapshotRoleMatched,
				WasSplit:             tc.wantSplit,
				OriginalAmount:       -58.28,
				OriginalCategoryID:   "cat-orig",
				OriginalCategoryName: "Original",
				OriginalNotes:        "my pre-sync note",
				OriginalTagIDs:       []string{"tag-orig"},
				OriginalOwnerUserID:  "user-orig",
				OwnerModified:        false,
			}))

			posted := &monarch.Transaction{
				ID:          "posted-1",
				Amount:      -58.28,
				Date:        monarch.Date{Time: orderDate},
				Category:    &monarch.TransactionCategory{ID: "cat-reset", Name: "Reset"},
				Notes:       "bank reset note",
				Tags:        []*monarch.Tag{{ID: "tag-post"}},
				OwnedByUser: &monarch.HouseholdUser{ID: "user-other"},
			}
			client := &reconciliationTestClient{
				detailsByID: map[string]*monarch.TransactionDetails{
					"pending-1": {Transaction: posted},
				},
			}
			orch := &Orchestrator{
				storage:              store,
				reconciliationClient: client,
				syncMeta:             handlers.SyncMetadataConfig{OwnerUserID: &ownerNew},
				logger:               reconciliationTestLogger(),
			}
			orch.syncMeta.RecordSnapshot = orch.recordTransactionSnapshot

			processed, skipped, err := orch.processOrder(
				context.Background(),
				order,
				[]*monarch.Transaction{posted},
				make(map[string]bool),
				nil,
				nil,
				Options{},
			)
			require.NoError(t, err)
			assert.True(t, processed)
			assert.False(t, skipped)

			snaps, err := store.GetTransactionSnapshots(order.GetID())
			require.NoError(t, err)
			require.Len(t, snaps, 1)
			assert.Equal(t, "posted-1", snaps[0].TransactionID)
			assert.Equal(t, storage.SnapshotRolePostedReplacement, snaps[0].Role)
			assert.Equal(t, "cat-orig", snaps[0].OriginalCategoryID)
			assert.Equal(t, "Original", snaps[0].OriginalCategoryName)
			assert.Equal(t, "my pre-sync note", snaps[0].OriginalNotes)
			assert.Equal(t, []string{"tag-orig"}, snaps[0].OriginalTagIDs)
			assert.Equal(t, "user-orig", snaps[0].OriginalOwnerUserID)
			assert.Equal(t, tc.wantSplit, snaps[0].WasSplit)
			assert.True(t, snaps[0].OwnerModified)
		})
	}

	t.Run("baseline snapshot stays intact when applyCachedState fails and retries", func(t *testing.T) {
		order := reconciliationTestOrder("ORDER-B2-RETRY", orderDate, 58.28)
		store := storage.NewMockRepository()
		store.AddRecord(&storage.ProcessingRecord{
			OrderID:           order.GetID(),
			Provider:          "Amazon",
			TransactionID:     "pending-retry",
			OrderDate:         orderDate,
			ProcessedAt:       orderDate,
			TransactionAmount: -58.28,
			SplitCount:        2,
			Status:            "provisional",
			Splits: []storage.SplitDetail{
				{CategoryID: "home", Amount: -33.57, Notes: "Home:\n- Vase $33.57"},
				{CategoryID: "household", Amount: -24.71, Notes: "Household:\n- Soap $24.71"},
			},
		})
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			OrderID:            order.GetID(),
			TransactionID:      "pending-retry",
			Role:               storage.SnapshotRoleMatched,
			WasSplit:           true,
			OriginalCategoryID: "cat-orig",
			OriginalNotes:      "my pre-sync note",
			OriginalTagIDs:     []string{"tag-orig"},
		}))

		posted := &monarch.Transaction{
			ID:       "posted-retry",
			Amount:   -58.28,
			Date:     monarch.Date{Time: orderDate},
			Category: &monarch.TransactionCategory{ID: "cat-reset", Name: "Reset"},
			Notes:    "bank reset note",
		}
		client := &reconciliationTestClient{
			detailsByID: map[string]*monarch.TransactionDetails{
				"pending-retry": {Transaction: posted},
			},
			tagsErrByID: map[string]error{"posted-retry": errors.New("tag api down")},
		}
		orch := &Orchestrator{
			storage:              store,
			reconciliationClient: client,
			syncMeta:             handlers.SyncMetadataConfig{SyncTagID: "sync-tag"},
			logger:               reconciliationTestLogger(),
		}
		orch.syncMeta.RecordSnapshot = orch.recordTransactionSnapshot

		// Run 1 fails post-primary tag write; baseline snapshot must already be preserved on posted-retry.
		processed, _, err := orch.processOrder(context.Background(), order, []*monarch.Transaction{posted}, make(map[string]bool), nil, nil, Options{})
		require.Error(t, err)
		assert.False(t, processed)
		rec, err := store.GetRecord(order.GetID())
		require.NoError(t, err)
		assert.Equal(t, "provisional", rec.Status)

		snaps, err := store.GetTransactionSnapshots(order.GetID())
		require.NoError(t, err)
		require.Len(t, snaps, 1)
		assert.Equal(t, "posted-retry", snaps[0].TransactionID)
		assert.Equal(t, "cat-orig", snaps[0].OriginalCategoryID)
		assert.Equal(t, "my pre-sync note", snaps[0].OriginalNotes)

		// Run 2 clears tag error and exposes the applied splits; reconciliation finishes via metadata without re-splitting.
		delete(client.tagsErrByID, "posted-retry")
		client.updatedSplitsID = ""
		client.splitsByID = map[string][]*monarch.TransactionSplit{
			"posted-retry": {
				{ID: "c1", CategoryID: "home", Amount: -33.57, Notes: "Home:\n- Vase $33.57"},
				{ID: "c2", CategoryID: "household", Amount: -24.71, Notes: "Household:\n- Soap $24.71"},
			},
		}
		processed, _, err = orch.processOrder(context.Background(), order, []*monarch.Transaction{posted}, make(map[string]bool), nil, nil, Options{})
		require.NoError(t, err)
		assert.True(t, processed)
		assert.Empty(t, client.updatedSplitsID, "must not re-send UpdateSplits on metadata retry")
		assert.Equal(t, []string{"sync-tag"}, client.tagsByID["posted-retry"])

		rec, err = store.GetRecord(order.GetID())
		require.NoError(t, err)
		assert.Equal(t, "success", rec.Status)
		assert.Equal(t, "posted-retry", rec.TransactionID)
	})

	t.Run("retargeted retry with OwnerUserID configured later still marks owner_modified on posted snapshot", func(t *testing.T) {
		order := reconciliationTestOrder("ORDER-B2-OWNER-RETRY", orderDate, 58.28)
		store := storage.NewMockRepository()
		store.AddRecord(&storage.ProcessingRecord{
			OrderID:           order.GetID(),
			Provider:          "Amazon",
			TransactionID:     "pending-owner",
			OrderDate:         orderDate,
			ProcessedAt:       orderDate,
			TransactionAmount: -58.28,
			SplitCount:        2,
			Status:            "provisional",
			Splits: []storage.SplitDetail{
				{CategoryID: "home", Amount: -33.57, Notes: "Home:\n- Vase $33.57"},
				{CategoryID: "household", Amount: -24.71, Notes: "Household:\n- Soap $24.71"},
			},
		})
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			OrderID:             order.GetID(),
			TransactionID:       "pending-owner",
			Role:                storage.SnapshotRoleMatched,
			WasSplit:            true,
			OriginalCategoryID:  "cat-orig",
			OriginalNotes:       "my pre-sync note",
			OriginalOwnerUserID: "user-orig",
			OwnerModified:       false,
		}))

		posted := &monarch.Transaction{
			ID:          "posted-owner",
			Amount:      -58.28,
			Date:        monarch.Date{Time: orderDate},
			Category:    &monarch.TransactionCategory{ID: "cat-reset", Name: "Reset"},
			Notes:       "bank reset note",
			OwnedByUser: &monarch.HouseholdUser{ID: "user-orig"},
		}
		client := &reconciliationTestClient{
			detailsByID: map[string]*monarch.TransactionDetails{
				"pending-owner": {Transaction: posted},
			},
			tagsErrByID: map[string]error{"posted-owner": errors.New("tag api down")},
		}
		orch := &Orchestrator{
			storage:              store,
			reconciliationClient: client,
			syncMeta:             handlers.SyncMetadataConfig{SyncTagID: "sync-tag"},
			logger:               reconciliationTestLogger(),
		}
		orch.syncMeta.RecordSnapshot = orch.recordTransactionSnapshot

		// Run 1: OwnerUserID is nil; retargets pending-owner -> posted-owner and fails on tag write.
		_, _, err := orch.processOrder(context.Background(), order, []*monarch.Transaction{posted}, make(map[string]bool), nil, nil, Options{})
		require.Error(t, err)

		// Run 2: OwnerUserID is now configured; stateMatches is true and owner update runs.
		delete(client.tagsErrByID, "posted-owner")
		client.splitsByID = map[string][]*monarch.TransactionSplit{
			"posted-owner": {
				{ID: "c1", CategoryID: "home", Amount: -33.57, Notes: "Home:\n- Vase $33.57"},
				{ID: "c2", CategoryID: "household", Amount: -24.71, Notes: "Household:\n- Soap $24.71"},
			},
		}
		orch.syncMeta.OwnerUserID = &ownerNew
		processed, _, err := orch.processOrder(context.Background(), order, []*monarch.Transaction{posted}, make(map[string]bool), nil, nil, Options{})
		require.NoError(t, err)
		assert.True(t, processed)

		snaps, err := store.GetTransactionSnapshots(order.GetID())
		require.NoError(t, err)
		require.Len(t, snaps, 1)
		assert.Equal(t, "posted-owner", snaps[0].TransactionID)
		assert.Equal(t, "cat-orig", snaps[0].OriginalCategoryID)
		assert.Equal(t, "my pre-sync note", snaps[0].OriginalNotes)
		assert.Equal(t, "user-orig", snaps[0].OriginalOwnerUserID)
		assert.True(t, snaps[0].OwnerModified, "posted snapshot must record owner_modified=true for undo")
	})

	t.Run("split total validation abort leaves pending snapshot unretargeted", func(t *testing.T) {
		order := reconciliationTestOrder("ORDER-B2-MISMATCH-ABORT", orderDate, 100.05)
		store := storage.NewMockRepository()
		store.AddRecord(&storage.ProcessingRecord{
			OrderID:           order.GetID(),
			Provider:          "Amazon",
			TransactionID:     "pending-abort",
			OrderDate:         orderDate,
			ProcessedAt:       orderDate,
			TransactionAmount: -100.05,
			SplitCount:        2,
			Status:            "provisional",
			Splits: []storage.SplitDetail{
				{CategoryID: "home", Amount: -30.00, Notes: "Home"},
				{CategoryID: "groc", Amount: -70.00, Notes: "Groceries"},
			},
		})
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			OrderID:            order.GetID(),
			TransactionID:      "pending-abort",
			Role:               storage.SnapshotRoleMatched,
			WasSplit:           true,
			OriginalCategoryID: "cat-orig",
			OriginalNotes:      "my pre-sync note",
		}))

		posted := &monarch.Transaction{
			ID:     "posted-abort",
			Amount: -100.05,
			Date:   monarch.Date{Time: orderDate},
		}
		client := &reconciliationTestClient{
			detailsByID: map[string]*monarch.TransactionDetails{
				"pending-abort": {Transaction: posted},
			},
		}
		orch := &Orchestrator{
			storage:              store,
			reconciliationClient: client,
			logger:               reconciliationTestLogger(),
		}
		orch.syncMeta.RecordSnapshot = orch.recordTransactionSnapshot

		_, _, err := orch.processOrder(context.Background(), order, []*monarch.Transaction{posted}, make(map[string]bool), nil, nil, Options{})
		require.ErrorContains(t, err, "does not match posted transaction")
		assert.Empty(t, client.updatedSplitsID)

		snaps, err := store.GetTransactionSnapshots(order.GetID())
		require.NoError(t, err)
		require.Len(t, snaps, 1)
		assert.Equal(t, "pending-abort", snaps[0].TransactionID, "must not retarget snapshot when applyCachedState aborts before writing")
		assert.Equal(t, "cat-orig", snaps[0].OriginalCategoryID)
	})
}

// B2 (sub-claim 3): applyCachedState adjusts the largest-magnitude split when a
// settled posted transaction differs from the cached split sum by up to ±$0.01.
func TestProcessOrder_ApplyCachedStateAdjustsOneCentSettledSplitDelta(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name         string
		cachedSplits []storage.SplitDetail
		postedAmount float64
		wantAmounts  []float64
		wantErr      bool
	}{
		{
			name: "purchase settles 1 cent higher",
			cachedSplits: []storage.SplitDetail{
				{CategoryID: "home", Amount: -30.00, Notes: "Home"},
				{CategoryID: "groc", Amount: -70.00, Notes: "Groceries"},
			},
			postedAmount: -100.01,
			wantAmounts:  []float64{-30.00, -70.01},
		},
		{
			name: "purchase settles 1 cent lower",
			cachedSplits: []storage.SplitDetail{
				{CategoryID: "home", Amount: -30.00, Notes: "Home"},
				{CategoryID: "groc", Amount: -70.00, Notes: "Groceries"},
			},
			postedAmount: -99.99,
			wantAmounts:  []float64{-30.00, -69.99},
		},
		{
			name: "refund settles 1 cent higher",
			cachedSplits: []storage.SplitDetail{
				{CategoryID: "home", Amount: 30.00, Notes: "Home"},
				{CategoryID: "groc", Amount: 70.00, Notes: "Groceries"},
			},
			postedAmount: 100.01,
			wantAmounts:  []float64{30.00, 70.01},
		},
		{
			name: "delta beyond 1 cent still errors",
			cachedSplits: []storage.SplitDetail{
				{CategoryID: "home", Amount: -30.00, Notes: "Home"},
				{CategoryID: "groc", Amount: -70.00, Notes: "Groceries"},
			},
			postedAmount: -100.05,
			wantErr:      true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store := storage.NewMockRepository()
			order := reconciliationTestOrder("ORDER-DELTA-"+tc.name, orderDate, -tc.postedAmount)
			cachedSum := 0.0
			for _, sp := range tc.cachedSplits {
				cachedSum += sp.Amount
			}
			recAmt := tc.postedAmount
			if !tc.wantErr {
				recAmt = cachedSum
			}
			store.AddRecord(&storage.ProcessingRecord{
				OrderID:           order.GetID(),
				Provider:          "Amazon",
				TransactionID:     "pending-delta",
				OrderDate:         orderDate,
				ProcessedAt:       orderDate,
				TransactionAmount: recAmt,
				SplitCount:        len(tc.cachedSplits),
				Status:            "provisional",
				Splits:            tc.cachedSplits,
			})
			posted := &monarch.Transaction{
				ID:     "posted-delta",
				Amount: tc.postedAmount,
				Date:   monarch.Date{Time: orderDate},
			}
			client := &reconciliationTestClient{
				detailsByID: map[string]*monarch.TransactionDetails{
					"pending-delta": {Transaction: posted},
				},
			}
			orch := &Orchestrator{
				storage:              store,
				reconciliationClient: client,
				logger:               reconciliationTestLogger(),
			}

			_, _, err := orch.processOrder(context.Background(), order, []*monarch.Transaction{posted}, make(map[string]bool), nil, nil, Options{})
			if tc.wantErr {
				require.ErrorContains(t, err, "does not match posted transaction")
				assert.Empty(t, client.updatedSplitsID)
				return
			}
			require.NoError(t, err)
			require.Len(t, client.updatedSplits, len(tc.wantAmounts))
			got := make([]float64, len(client.updatedSplits))
			for i, sp := range client.updatedSplits {
				got[i] = sp.Amount
			}
			assert.Equal(t, tc.wantAmounts, got)
		})
	}
}

// B4: When ApplySingleTransaction fails on a post-primary tag write inside
// applyCachedState, reconciliation keeps the record provisional and retries via
// ensureReconciledMetadata on the next sync.
func TestProcessOrder_ApplyCachedStateSingleTagFailureRemainsRetryable(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	order := reconciliationTestOrder("ORDER-B4-SINGLE", orderDate, 42.00)
	store := storage.NewMockRepository()
	store.AddRecord(&storage.ProcessingRecord{
		OrderID:           order.GetID(),
		Provider:          "Amazon",
		TransactionID:     "txn-b4-single",
		OrderDate:         orderDate,
		ProcessedAt:       orderDate,
		TransactionAmount: -42.00,
		Status:            "provisional",
		CategoryID:        "groc",
		CategoryName:      "Groceries",
		MonarchNotes:      "Groceries:\n- Milk $42.00",
	})
	posted := &monarch.Transaction{
		ID:       "txn-b4-single",
		Amount:   -42.00,
		Date:     monarch.Date{Time: orderDate},
		Category: &monarch.TransactionCategory{ID: "uncat", Name: "Uncategorized"},
	}
	client := &reconciliationTestClient{
		detailsByID: map[string]*monarch.TransactionDetails{
			"txn-b4-single": {Transaction: posted},
		},
		tagsErrByID: map[string]error{"txn-b4-single": errors.New("tag api down")},
	}
	orch := &Orchestrator{
		storage:              store,
		reconciliationClient: client,
		syncMeta:             handlers.SyncMetadataConfig{SyncTagID: "sync-tag"},
		logger:               reconciliationTestLogger(),
	}

	processed, _, err := orch.processOrder(context.Background(), order, []*monarch.Transaction{posted}, make(map[string]bool), nil, nil, Options{})
	require.Error(t, err)
	assert.False(t, processed)
	rec, err := store.GetRecord(order.GetID())
	require.NoError(t, err)
	assert.Equal(t, "provisional", rec.Status)

	delete(client.tagsErrByID, "txn-b4-single")
	posted.Category = &monarch.TransactionCategory{ID: "groc", Name: "Groceries"}
	posted.Notes = "Groceries:\n- Milk $42.00"
	processed, _, err = orch.processOrder(context.Background(), order, []*monarch.Transaction{posted}, make(map[string]bool), nil, nil, Options{})
	require.NoError(t, err)
	assert.True(t, processed)
	assert.Equal(t, []string{"sync-tag"}, client.tagsByID["txn-b4-single"])
	rec, err = store.GetRecord(order.GetID())
	require.NoError(t, err)
	assert.Equal(t, "success", rec.Status)
}

// When sameIDSafeRepairNeeded repairs a status="success" transaction with a
// [TEMP] category and fails on the post-primary sync-tag write, the record is
// downgraded to provisional so the next sync retries the tag via
// ensureReconciledMetadata instead of skipping as already processed.
func TestProcessOrder_SameIDSafeRepairTagFailureRemainsRetryable(t *testing.T) {
	orderDate := time.Date(2026, 7, 26, 0, 0, 0, 0, time.UTC)
	order := reconciliationTestOrder("ORDER-B4-REPAIR", orderDate, 42.00)
	store := storage.NewMockRepository()
	store.AddRecord(&storage.ProcessingRecord{
		OrderID:           order.GetID(),
		Provider:          "Amazon",
		TransactionID:     "txn-b4-repair",
		OrderDate:         orderDate,
		ProcessedAt:       orderDate,
		TransactionAmount: -42.00,
		Status:            "success",
		CategoryID:        "groc",
		CategoryName:      "Groceries",
		MonarchNotes:      "Groceries:\n- Milk $42.00",
	})
	posted := &monarch.Transaction{
		ID:       "txn-b4-repair",
		Amount:   -42.00,
		Date:     monarch.Date{Time: orderDate},
		Category: &monarch.TransactionCategory{ID: "temp", Name: "[TEMP] Pending"},
	}
	client := &reconciliationTestClient{
		detailsByID: map[string]*monarch.TransactionDetails{
			"txn-b4-repair": {Transaction: posted},
		},
		tagsErrByID: map[string]error{"txn-b4-repair": errors.New("tag api down")},
	}
	orch := &Orchestrator{
		storage:              store,
		reconciliationClient: client,
		syncMeta:             handlers.SyncMetadataConfig{SyncTagID: "sync-tag"},
		logger:               reconciliationTestLogger(),
	}

	processed, _, err := orch.processOrder(context.Background(), order, []*monarch.Transaction{posted}, make(map[string]bool), nil, nil, Options{})
	require.ErrorContains(t, err, "tag api down")
	assert.False(t, processed)
	require.NotNil(t, client.updatedCalls["txn-b4-repair"])
	require.NotNil(t, client.updatedCalls["txn-b4-repair"].CategoryID)
	assert.Equal(t, "groc", *client.updatedCalls["txn-b4-repair"].CategoryID)
	require.NotNil(t, client.updatedCalls["txn-b4-repair"].Notes)
	assert.Equal(t, "Groceries:\n- Milk $42.00", *client.updatedCalls["txn-b4-repair"].Notes)
	rec, err := store.GetRecord(order.GetID())
	require.NoError(t, err)
	assert.Equal(t, "provisional", rec.Status)
	assert.Contains(t, rec.ErrorMessage, "tag api down")

	// Simulate the primary update having landed on Monarch while the tag write failed.
	delete(client.tagsErrByID, "txn-b4-repair")
	client.updatedCalls = nil
	client.updatedTransactionID = ""
	posted.Category = &monarch.TransactionCategory{ID: "groc", Name: "Groceries"}
	posted.Notes = "Groceries:\n- Milk $42.00"
	processed, skipped, err := orch.processOrder(context.Background(), order, []*monarch.Transaction{posted}, make(map[string]bool), nil, nil, Options{})
	require.NoError(t, err)
	assert.True(t, processed)
	assert.False(t, skipped)
	assert.Empty(t, client.updatedCalls, "next sync should only apply missing metadata, not rewrite category/notes")
	assert.Equal(t, []string{"sync-tag"}, client.tagsByID["txn-b4-repair"])
	rec, err = store.GetRecord(order.GetID())
	require.NoError(t, err)
	assert.Equal(t, "success", rec.Status)
	assert.Empty(t, rec.ErrorMessage)
}
