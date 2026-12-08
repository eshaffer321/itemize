package sync

import (
	"context"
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
}

func (c *reconciliationTestClient) GetTransaction(_ context.Context, id string) (*monarch.TransactionDetails, error) {
	if c.getErr != nil {
		return nil, c.getErr
	}
	return c.detailsByID[id], nil
}

func (c *reconciliationTestClient) GetSplits(_ context.Context, id string) ([]*monarch.TransactionSplit, error) {
	return c.splitsByID[id], nil
}

func (c *reconciliationTestClient) UpdateTransaction(_ context.Context, id string, params *monarch.UpdateTransactionParams) error {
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

	orch.recordSuccessWithResult(order, transaction, nil, 1, false, result, nil)

	record, err := store.GetRecord(order.GetID())
	require.NoError(t, err)
	require.NotNil(t, record)
	assert.Equal(t, "provisional", record.Status)
	assert.False(t, store.IsProcessed(order.GetID()))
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
	assert.False(t, store.IsProcessed(order.GetID()))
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
		orch.recordSuccessWithResult(orderWithItems, pendingTx, nil, 1, false, &handlers.ProcessResult{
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
		}, nil)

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
			},
			splitsByID: map[string][]*monarch.TransactionSplit{
				"posted-split-low": {
					{ID: "posted-child-1", CategoryID: "groc", Amount: -20.00},
					{ID: "posted-child-2", CategoryID: "misc", Amount: -30.00},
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
			Categorizer:         categorizer.NewCategorizer(nil, nil, ""),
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
		orch.recordSuccessWithResult(orderWithItems, pendingTx, nil, 1, false, &handlers.ProcessResult{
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
		}, nil)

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
