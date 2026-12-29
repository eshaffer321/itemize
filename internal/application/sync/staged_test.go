package sync

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/splitter"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

type stagedTestOrder struct {
	id           string
	date         time.Time
	total        float64
	subtotal     float64
	tax          float64
	providerName string
	items        []providers.OrderItem
}

func (o stagedTestOrder) GetID() string                   { return o.id }
func (o stagedTestOrder) GetDate() time.Time              { return o.date }
func (o stagedTestOrder) GetTotal() float64               { return o.total }
func (o stagedTestOrder) GetSubtotal() float64            { return o.subtotal }
func (o stagedTestOrder) GetTax() float64                 { return o.tax }
func (o stagedTestOrder) GetTip() float64                 { return 0 }
func (o stagedTestOrder) GetFees() float64                { return 0 }
func (o stagedTestOrder) GetItems() []providers.OrderItem { return o.items }
func (o stagedTestOrder) GetProviderName() string         { return o.providerName }
func (o stagedTestOrder) GetRawData() interface{}         { return nil }

type stagedTestItem struct {
	name  string
	price float64
	qty   float64
}

func (i stagedTestItem) GetName() string      { return i.name }
func (i stagedTestItem) GetPrice() float64    { return i.price }
func (i stagedTestItem) GetQuantity() float64 { return i.qty }
func (i stagedTestItem) GetUnitPrice() float64 {
	if i.qty > 0 {
		return i.price / i.qty
	}
	return i.price
}
func (i stagedTestItem) GetSKU() string      { return "" }
func (i stagedTestItem) GetCategory() string { return "" }

type countingBackend struct {
	calls int
	resp  func(items []categorizer.Item) []categorizer.ItemDecision
}

func (b *countingBackend) Info() categorizer.BackendInfo {
	return categorizer.BackendInfo{Provider: "test-llm", Model: "test-model", DefaultReviewThreshold: 0.75}
}

func (b *countingBackend) Classify(_ context.Context, req categorizer.ClassifyRequest) (*categorizer.ClassifyResponse, error) {
	b.calls++
	return &categorizer.ClassifyResponse{Decisions: b.resp(req.Items)}, nil
}

func TestValidateOverrides_AndHashDeterminism(t *testing.T) {
	idx0 := 0
	idx1 := 1
	idxOut := 9

	staged := []StagedTargetData{
		{
			Target: targets.Target{Provider: "costco", Account: "default"},
			Categories: []categorizer.Category{
				{ID: "cat_groc", Name: "Groceries"},
				{ID: "cat_home", Name: "Household"},
			},
			Entries: []StagedOrderEntry{
				{
					OrderID:           "ORD-1",
					Kind:              handlers.ReviewKindOrder,
					TransactionID:     "tx-1",
					TransactionAmount: -30.00,
					TransactionCount:  1,
					Items: []categorizer.Item{
						{Name: "Gift Box", Price: 10.00, Quantity: 1},
						{Name: "Gift Box", Price: 20.00, Quantity: 1},
					},
					Categorizations: []categorizer.ItemCategorization{
						{ItemName: "Gift Box", CategoryID: "cat_groc", CategoryName: "Groceries", Source: categorizer.SourceLLM, Confidence: 0.60},
						{ItemName: "Gift Box", CategoryID: "cat_groc", CategoryName: "Groceries", Source: categorizer.SourceLLM, Confidence: 0.60},
					},
				},
			},
		},
	}

	h1 := ComputeProposalHash("job-1", "costco", "default", false, false, staged)
	h2 := ComputeProposalHash("job-1", "costco", "default", false, false, staged)
	assert.Equal(t, h1, h2)
	assert.Len(t, h1, 64)

	// Changing a staged category changes the proposal hash.
	mutated := []StagedTargetData{staged[0]}
	mutated[0].Entries = append([]StagedOrderEntry(nil), staged[0].Entries...)
	mutated[0].Entries[0].Categorizations = append([]categorizer.ItemCategorization(nil), staged[0].Entries[0].Categorizations...)
	mutated[0].Entries[0].Categorizations[1].CategoryID = "cat_home"
	assert.NotEqual(t, h1, ComputeProposalHash("job-1", "costco", "default", false, false, mutated))

	// Ambiguous duplicate item name without item_index is rejected.
	_, err := ValidateOverrides(staged, []ItemOverrideInput{
		{OrderID: "ORD-1", ItemName: "Gift Box", CategoryID: "cat_home"},
	})
	require.ErrorIs(t, err, ErrInvalidOverride)
	assert.Contains(t, err.Error(), "ambiguous")

	// Disambiguated with item_index succeeds.
	resolved, err := ValidateOverrides(staged, []ItemOverrideInput{
		{OrderID: "ORD-1", ItemName: "Gift Box", ItemIndex: &idx1, CategoryID: "cat_home"},
	})
	require.NoError(t, err)
	require.Len(t, resolved, 1)
	assert.Equal(t, ResolvedOverride{TargetIdx: 0, EntryIdx: 0, ItemIdx: 1, CategoryID: "cat_home", CategoryName: "Household"}, resolved[0])

	// Duplicate target rejected.
	_, err = ValidateOverrides(staged, []ItemOverrideInput{
		{OrderID: "ORD-1", ItemName: "Gift Box", ItemIndex: &idx0, CategoryID: "cat_home"},
		{OrderID: "ORD-1", ItemName: "Gift Box", ItemIndex: &idx0, CategoryID: "cat_groc"},
	})
	require.ErrorIs(t, err, ErrInvalidOverride)
	assert.Contains(t, err.Error(), "duplicate")

	// Invalid category, unknown order, out-of-range index rejected.
	for _, bad := range []ItemOverrideInput{
		{OrderID: "", ItemName: "Gift Box", CategoryID: "cat_home"},
		{OrderID: "ORD-1", ItemName: "", CategoryID: "cat_home"},
		{OrderID: "ORD-1", ItemName: "Gift Box", ItemIndex: &idx0, CategoryID: ""},
		{OrderID: "ORD-UNKNOWN", ItemName: "Gift Box", CategoryID: "cat_home"},
		{OrderID: "ORD-1", ItemName: "Gift Box", ItemIndex: &idx0, CategoryID: "cat_ineligible"},
		{OrderID: "ORD-1", ItemName: "Gift Box", ItemIndex: &idxOut, CategoryID: "cat_home"},
		{OrderID: "ORD-1", ItemName: "Nonexistent", CategoryID: "cat_home"},
	} {
		_, err := ValidateOverrides(staged, []ItemOverrideInput{bad})
		require.ErrorIs(t, err, ErrInvalidOverride, "override=%+v", bad)
	}
}

func TestStagedDryRunAndApply_WritesExactOverridesSnapshotsAndCache(t *testing.T) {
	testenv.Isolate(t)

	dbPath := filepath.Join(t.TempDir(), "staged_apply.db")
	store, err := storage.NewStorage(dbPath)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	orderDate := time.Now().AddDate(0, 0, -1).Truncate(24 * time.Hour)
	order := stagedTestOrder{
		id:           "COSTCO-101",
		date:         orderDate,
		total:        30.00,
		subtotal:     30.00,
		providerName: "Costco",
		items: []providers.OrderItem{
			stagedTestItem{name: "Organic Milk", price: 10.00, qty: 1},
			stagedTestItem{name: "Mystery Box", price: 20.00, qty: 1},
		},
	}

	txSvc := &integTxService{
		txns: map[string]*monarch.Transaction{
			"tx-costco-101": {
				ID:          "tx-costco-101",
				Amount:      -30.00,
				Date:        monarch.Date{Time: orderDate},
				Merchant:    &monarch.Merchant{ID: "m-costco", Name: "Costco"},
				Category:    &monarch.TransactionCategory{ID: "cat_shop", Name: "Shopping"},
				Account:     &monarch.Account{ID: "acct-1"},
				Notes:       "original note",
				NeedsReview: false,
			},
		},
		splits: make(map[string][]*monarch.TransactionSplit),
		categories: []*monarch.TransactionCategory{
			{ID: "cat_groc", Name: "Groceries", Group: &monarch.CategoryGroup{ID: "g1", Name: "Food", Type: "expense"}},
			{ID: "cat_home", Name: "Household", Group: &monarch.CategoryGroup{ID: "g2", Name: "Home", Type: "expense"}},
			{ID: "cat_shop", Name: "Shopping", Group: &monarch.CategoryGroup{ID: "g3", Name: "Shopping", Type: "expense"}},
		},
	}
	mClient := &monarch.Client{
		Transactions: txSvc,
		Tags:         &integTagService{},
	}

	backend := &countingBackend{
		resp: func(items []categorizer.Item) []categorizer.ItemDecision {
			return []categorizer.ItemDecision{
				{CategoryID: "cat_groc", Confidence: 0.95},
				{CategoryID: "cat_groc", Confidence: 0.45}, // low-confidence guess -> user will override to Household
			}
		},
	}
	catCache := clients.NewStorageCache(store, slog.New(slog.DiscardHandler))
	cat := categorizer.NewCategorizerWithBackend(backend, catCache)
	serviceClients := &clients.Clients{
		Monarch:     mClient,
		Categorizer: cat,
	}

	provider := &integProvider{name: "costco", display: "Costco", orders: []providers.Order{order}}
	target := targets.Target{Provider: "costco", DisplayName: "Costco", LookbackDays: 14, Configured: true}
	recorder := NewStageRecorder(target, false, false, "")
	recorder.SetProvider(provider)

	// Step 1: Run dry-run with staging recorder.
	dryOrch := NewOrchestrator(provider, serviceClients, store, slog.New(slog.DiscardHandler))
	dryRes, err := dryOrch.Run(context.Background(), Options{
		DryRun:          true,
		LookbackDays:    14,
		OnOrdersFetched: recorder.OnOrdersFetched,
		Reviewer:        recorder.ReviewFunc,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, dryRes.ProcessedCount)
	assert.Equal(t, 1, backend.calls, "LLM called once during dry-run")
	assert.Empty(t, txSvc.calls, "dry-run must not write to Monarch")

	stagedData := recorder.Finalize(dryRes)
	require.NotNil(t, stagedData)
	require.Len(t, stagedData.Entries, 1)

	// Step 2: Override item 1 ("Mystery Box") from Groceries -> Household and apply.
	idx1 := 1
	resolved, err := ValidateOverrides([]StagedTargetData{*stagedData}, []ItemOverrideInput{
		{OrderID: "COSTCO-101", ItemName: "Mystery Box", ItemIndex: &idx1, CategoryID: "cat_home"},
	})
	require.NoError(t, err)

	replay := BuildStagedReplay(*stagedData, 0, resolved, true)
	applyOrch := newOrchestratorWithCategorizer(replay.Provider, serviceClients, store, slog.New(slog.DiscardHandler), replay.Categorizer)
	applyRes, err := applyOrch.Run(context.Background(), Options{
		DryRun:       false,
		LookbackDays: 14,
		Reviewer:     replay.Reviewer,
	})
	require.NoError(t, err)
	assert.Equal(t, 1, applyRes.ProcessedCount)
	assert.Equal(t, 0, applyRes.ErrorCount)
	assert.Equal(t, 1, backend.calls, "apply must NOT invoke the LLM again")

	// Verify exact overridden splits were written to Monarch.
	writtenSplits := txSvc.splits["tx-costco-101"]
	require.Len(t, writtenSplits, 2)
	byCat := map[string]float64{}
	for _, sp := range writtenSplits {
		byCat[sp.CategoryID] = sp.Amount
	}
	assert.InDelta(t, -10.00, byCat["cat_groc"], 0.001)
	assert.InDelta(t, -20.00, byCat["cat_home"], 0.001)

	// Verify pre-mutation snapshot was persisted for undo.
	snaps, err := store.GetTransactionSnapshots("COSTCO-101")
	require.NoError(t, err)
	require.Len(t, snaps, 1)
	assert.Equal(t, "tx-costco-101", snaps[0].TransactionID)
	assert.True(t, snaps[0].WasSplit)
	assert.Equal(t, "cat_shop", snaps[0].OriginalCategoryID)
	assert.Equal(t, "original note", snaps[0].OriginalNotes)

	// Verify processing record & dedup claims were saved.
	rec, err := store.GetRecord("COSTCO-101")
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, "success", rec.Status)
	assert.False(t, rec.DryRun)
	assert.Equal(t, 2, rec.SplitCount)

	// Verify user override was persisted to item_category_cache with user provenance.
	cached, err := store.PeekCachedCategory("mystery box")
	require.NoError(t, err)
	require.NotNil(t, cached)
	assert.Equal(t, "cat_home", cached.CategoryID)
	assert.Equal(t, "Household", cached.CategoryName)
	assert.Equal(t, storage.CacheSourceUser, cached.Source)
}

func TestStagedApply_RespectsSkipIfAlreadySplitAndDetectsDrift(t *testing.T) {
	testenv.Isolate(t)

	orderDate := time.Now().AddDate(0, 0, -1).Truncate(24 * time.Hour)
	order := stagedTestOrder{
		id:           "COSTCO-202",
		date:         orderDate,
		total:        25.00,
		subtotal:     25.00,
		providerName: "Costco",
		items: []providers.OrderItem{
			stagedTestItem{name: "Coffee", price: 25.00, qty: 1},
		},
	}

	makeEnv := func(tx *monarch.Transaction) (*integTxService, *clients.Clients, *storage.MockRepository) {
		txSvc := &integTxService{
			txns:   map[string]*monarch.Transaction{tx.ID: tx},
			splits: make(map[string][]*monarch.TransactionSplit),
			categories: []*monarch.TransactionCategory{
				{ID: "cat_groc", Name: "Groceries", Group: &monarch.CategoryGroup{ID: "g1", Name: "Food", Type: "expense"}},
			},
		}
		mClient := &monarch.Client{Transactions: txSvc, Tags: &integTagService{}}
		backend := &countingBackend{
			resp: func(_ []categorizer.Item) []categorizer.ItemDecision {
				return []categorizer.ItemDecision{{CategoryID: "cat_groc", Confidence: 0.90}}
			},
		}
		return txSvc, &clients.Clients{
			Monarch:     mClient,
			Categorizer: categorizer.NewCategorizerWithBackend(backend, nil),
		}, storage.NewMockRepository()
	}

	t.Run("skips without writing when transaction becomes HasSplits before apply", func(t *testing.T) {
		tx := &monarch.Transaction{
			ID:       "tx-split",
			Amount:   -25.00,
			Date:     monarch.Date{Time: orderDate},
			Merchant: &monarch.Merchant{ID: "m1", Name: "Costco"},
		}
		txSvc, sc, repo := makeEnv(tx)
		provider := &integProvider{name: "costco", display: "Costco", orders: []providers.Order{order}}
		target := targets.Target{Provider: "costco", DisplayName: "Costco", LookbackDays: 14, Configured: true}
		recorder := NewStageRecorder(target, false, false, "")
		recorder.SetProvider(provider)

		dryRes, err := NewOrchestrator(provider, sc, repo, slog.New(slog.DiscardHandler)).Run(context.Background(), Options{
			DryRun:          true,
			LookbackDays:    14,
			OnOrdersFetched: recorder.OnOrdersFetched,
			Reviewer:        recorder.ReviewFunc,
		})
		require.NoError(t, err)
		staged := recorder.Finalize(dryRes)
		require.NotNil(t, staged)

		// External split occurs in Monarch before apply.
		tx.HasSplits = true

		replay := BuildStagedReplay(*staged, 0, nil, true)
		applyRes, err := newOrchestratorWithCategorizer(replay.Provider, sc, repo, slog.New(slog.DiscardHandler), replay.Categorizer).Run(context.Background(), Options{
			DryRun:       false,
			LookbackDays: 14,
			Reviewer:     replay.Reviewer,
		})
		require.NoError(t, err)
		assert.Equal(t, 0, applyRes.ProcessedCount)
		assert.Equal(t, 1, applyRes.SkippedCount)
		assert.Empty(t, txSvc.calls, "must not overwrite an already-split Monarch transaction")
	})

	t.Run("rejects with ErrStagedProposalDrift if Monarch transaction ID changed before apply", func(t *testing.T) {
		tx := &monarch.Transaction{
			ID:       "tx-orig",
			Amount:   -25.00,
			Date:     monarch.Date{Time: orderDate},
			Merchant: &monarch.Merchant{ID: "m1", Name: "Costco"},
		}
		txSvc, sc, repo := makeEnv(tx)
		provider := &integProvider{name: "costco", display: "Costco", orders: []providers.Order{order}}
		target := targets.Target{Provider: "costco", DisplayName: "Costco", LookbackDays: 14, Configured: true}
		recorder := NewStageRecorder(target, false, false, "")
		recorder.SetProvider(provider)

		dryRes, err := NewOrchestrator(provider, sc, repo, slog.New(slog.DiscardHandler)).Run(context.Background(), Options{
			DryRun:          true,
			LookbackDays:    14,
			OnOrdersFetched: recorder.OnOrdersFetched,
			Reviewer:        recorder.ReviewFunc,
		})
		require.NoError(t, err)
		staged := recorder.Finalize(dryRes)
		require.NotNil(t, staged)

		// Replace Monarch transaction with a different ID of same amount before apply.
		delete(txSvc.txns, "tx-orig")
		txSvc.txns["tx-different"] = &monarch.Transaction{
			ID:       "tx-different",
			Amount:   -25.00,
			Date:     monarch.Date{Time: orderDate},
			Merchant: &monarch.Merchant{ID: "m1", Name: "Costco"},
		}

		replay := BuildStagedReplay(*staged, 0, nil, true)
		applyRes, err := newOrchestratorWithCategorizer(replay.Provider, sc, repo, slog.New(slog.DiscardHandler), replay.Categorizer).Run(context.Background(), Options{
			DryRun:       false,
			LookbackDays: 14,
			Reviewer:     replay.Reviewer,
		})
		require.NoError(t, err)
		assert.Equal(t, 0, applyRes.ProcessedCount)
		assert.Equal(t, 1, applyRes.ErrorCount)
		require.Len(t, applyRes.Errors, 1)
		assert.True(t, errors.Is(applyRes.Errors[0], ErrStagedProposalDrift))
		assert.Empty(t, txSvc.calls, "must not mutate drifted Monarch transaction")
	})
}

func TestStagedReplay_AmazonReturnsSingleOrderAndDriftErrors(t *testing.T) {
	issued := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	ret1 := amazonprovider.ReturnRecord{
		OrderID:        "AMZ-1",
		RMAID:          "RMA-1",
		RefundAmount:   14.99,
		HasRefundTotal: true,
		RefundIssuedAt: &issued,
	}
	ret2 := amazonprovider.ReturnRecord{
		OrderID:        "AMZ-2",
		RMAID:          "RMA-2",
		RefundAmount:   14.99,
		HasRefundTotal: true,
		RefundIssuedAt: &issued,
	}
	order := stagedTestOrder{
		id:           "AMZ-1",
		date:         issued,
		total:        20.00,
		providerName: "Amazon",
		items:        []providers.OrderItem{stagedTestItem{name: "Coffee Mug", price: 20.00, qty: 1}},
	}

	target := targets.Target{Provider: "amazon", DisplayName: "Amazon", LookbackDays: 14, Configured: true}
	rec := NewStageRecorder(target, false, false, "AMZ-1")
	rec.OnOrdersFetched([]providers.Order{order}, []amazonprovider.ReturnRecord{ret1, ret2})

	// Capture normal order + refund group entry.
	_, err := rec.ReviewFunc(context.Background(), handlers.ReviewRequest{
		Order:       order,
		Transaction: &monarch.Transaction{ID: "tx-amz-1", Amount: -20.00},
		Result: &splitter.SplitResult{
			Items:           []categorizer.Item{{Name: "Coffee Mug", Price: 20.00, Quantity: 1}},
			Categorizations: []categorizer.ItemCategorization{{ItemName: "Coffee Mug", CategoryID: "cat_home", CategoryName: "Household", Source: categorizer.SourceLLM, Confidence: 0.8}},
		},
		Categories:       []categorizer.Category{{ID: "cat_home", Name: "Household"}, {ID: "cat_groc", Name: "Groceries"}},
		Kind:             handlers.ReviewKindOrder,
		TransactionCount: 1,
	})
	require.NoError(t, err)

	groupView := stagedTestOrder{
		id:           "refund-group-2026-12-20-$14.99",
		date:         issued,
		total:        14.99,
		providerName: "Amazon",
	}
	_, err = rec.ReviewFunc(context.Background(), handlers.ReviewRequest{
		Order:       groupView,
		Transaction: &monarch.Transaction{ID: "tx-ref-1", Amount: 14.99},
		Result: &splitter.SplitResult{
			Items: []categorizer.Item{
				{Name: "Returned Mug", Price: 14.99, Quantity: 1},
				{Name: "Returned Bowl", Price: 14.99, Quantity: 1},
			},
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "Returned Mug", CategoryID: "cat_home", CategoryName: "Household", Source: categorizer.SourceLLM, Confidence: 0.7},
				{ItemName: "Returned Bowl", CategoryID: "cat_home", CategoryName: "Household", Source: categorizer.SourceLLM, Confidence: 0.7},
			},
		},
		Categories:       []categorizer.Category{{ID: "cat_home", Name: "Household"}, {ID: "cat_groc", Name: "Groceries"}},
		Kind:             handlers.ReviewKindRefund,
		TransactionCount: 2,
	})
	require.NoError(t, err)

	staged := rec.Finalize(&Result{
		OrderReports: []OrderReport{
			{OrderID: "AMZ-1", Outcome: OutcomeProcessed},
			{OrderID: "2026-12-20|14.99", OrderDate: issued, OrderTotal: 14.99, Outcome: OutcomeRefundGroup},
		},
	})
	require.NotNil(t, staged)
	assert.Equal(t, 2, CountStagedOrders([]StagedTargetData{*staged}))
	assert.Len(t, staged.Orders, 1)
	assert.Len(t, staged.AmazonReturns, 2)

	// Alias lookup in ValidateOverrides resolves groupKey ("2026-12-20|14.99").
	resolved, err := ValidateOverrides([]StagedTargetData{*staged}, []ItemOverrideInput{
		{OrderID: "2026-12-20|14.99", ItemName: "Returned Bowl", CategoryID: "cat_groc"},
	})
	require.NoError(t, err)
	require.Len(t, resolved, 1)
	assert.Equal(t, 1, resolved[0].EntryIdx)
	assert.Equal(t, 1, resolved[0].ItemIdx)

	replay := BuildStagedReplay(*staged, 0, resolved, true)
	assert.Equal(t, "amazon", replay.Provider.Name())
	assert.Equal(t, "Amazon", replay.Provider.DisplayName())
	require.NoError(t, replay.Provider.HealthCheck(context.Background()))

	gotOrder, err := replay.Provider.GetOrderDetails(context.Background(), "AMZ-1")
	require.NoError(t, err)
	assert.Equal(t, "AMZ-1", gotOrder.GetID())

	_, err = replay.Provider.GetOrderDetails(context.Background(), "MISSING")
	require.ErrorIs(t, err, ErrStagedProposalDrift)

	retProvider, ok := replay.Provider.(amazonReturnProvider)
	require.True(t, ok)
	gotReturns, err := retProvider.FetchReturns(context.Background())
	require.NoError(t, err)
	assert.Len(t, gotReturns, 2)

	// Staged categorizer matches refund-group single-item sub-call and rejects unknown items.
	subCat, err := replay.Categorizer.CategorizeItems(context.Background(), []categorizer.Item{{Name: "Returned Mug", Price: 14.99}}, nil)
	require.NoError(t, err)
	require.Len(t, subCat.Categorizations, 1)
	assert.Equal(t, "cat_home", subCat.Categorizations[0].CategoryID)

	_, err = replay.Categorizer.CategorizeItems(context.Background(), []categorizer.Item{{Name: "Unexpected", Price: 99.00}}, nil)
	require.ErrorIs(t, err, ErrStagedProposalDrift)

	// Reviewer rejects amount drift and ineligible live category before writing.
	_, err = replay.Reviewer(context.Background(), handlers.ReviewRequest{
		Order:            order,
		Transaction:      &monarch.Transaction{ID: "tx-amz-1", Amount: -99.99},
		Result:           &splitter.SplitResult{Items: staged.Entries[0].Items, Categorizations: staged.Entries[0].Categorizations},
		Categories:       staged.Categories,
		Kind:             handlers.ReviewKindOrder,
		TransactionCount: 1,
	})
	require.ErrorIs(t, err, ErrStagedProposalDrift)

	_, err = replay.Reviewer(context.Background(), handlers.ReviewRequest{
		Order:            groupView,
		Transaction:      &monarch.Transaction{ID: "tx-ref-1", Amount: 14.99},
		Result:           &splitter.SplitResult{Items: staged.Entries[1].Items, Categorizations: staged.Entries[1].Categorizations},
		Categories:       []categorizer.Category{{ID: "cat_home", Name: "Household"}}, // cat_groc removed in live Monarch
		Kind:             handlers.ReviewKindRefund,
		TransactionCount: 2,
	})
	require.ErrorIs(t, err, ErrStagedProposalDrift)
}

func TestStagedReplay_ConsolidatingTransactionSetDriftRejected(t *testing.T) {
	orderDate := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	order := stagedTestOrder{
		id:           "WM-CONSOL-1",
		date:         orderDate,
		total:        100.00,
		providerName: "Walmart",
		items:        []providers.OrderItem{stagedTestItem{name: "Groceries Bundle", price: 100.00, qty: 1}},
	}
	target := targets.Target{Provider: "walmart", DisplayName: "Walmart", LookbackDays: 14, Configured: true}
	rec := NewStageRecorder(target, false, false, "")
	rec.OnOrdersFetched([]providers.Order{order}, nil)

	items := []categorizer.Item{{Name: "Groceries Bundle", Price: 100.00, Quantity: 1}}
	cats := []categorizer.ItemCategorization{{ItemName: "Groceries Bundle", CategoryID: "cat_groc", CategoryName: "Groceries", Source: categorizer.SourceLLM, Confidence: 0.9}}
	eligible := []categorizer.Category{{ID: "cat_groc", Name: "Groceries"}}

	_, err := rec.ReviewFunc(context.Background(), handlers.ReviewRequest{
		Order:            order,
		Transaction:      &monarch.Transaction{ID: "tx-a", Amount: -100.00},
		TransactionIDs:   []string{"tx-a", "tx-b"},
		Result:           &splitter.SplitResult{Items: items, Categorizations: cats},
		Categories:       eligible,
		Kind:             handlers.ReviewKindOrder,
		Consolidating:    true,
		TransactionCount: 2,
	})
	require.NoError(t, err)

	staged := rec.Finalize(&Result{
		OrderReports: []OrderReport{{OrderID: "WM-CONSOL-1", Outcome: OutcomeProcessed}},
	})
	require.NotNil(t, staged)
	require.Len(t, staged.Entries, 1)
	assert.Equal(t, []string{"tx-a", "tx-b"}, staged.Entries[0].TransactionIDs)

	replay := BuildStagedReplay(*staged, 0, nil, true)

	// Same count (2) and same total (-100), but different Monarch transaction IDs -> must reject before consolidation.
	_, err = replay.Reviewer(context.Background(), handlers.ReviewRequest{
		Order:            order,
		Transaction:      &monarch.Transaction{ID: "tx-c", Amount: -100.00},
		TransactionIDs:   []string{"tx-c", "tx-d"},
		Result:           &splitter.SplitResult{Items: items, Categorizations: cats},
		Categories:       eligible,
		Kind:             handlers.ReviewKindOrder,
		Consolidating:    true,
		TransactionCount: 2,
	})
	require.ErrorIs(t, err, ErrStagedProposalDrift)

	// Exact same transaction IDs (even unsorted input) -> approved.
	replayOK := BuildStagedReplay(*staged, 0, nil, true)
	dec, err := replayOK.Reviewer(context.Background(), handlers.ReviewRequest{
		Order:            order,
		Transaction:      &monarch.Transaction{ID: "tx-a", Amount: -100.00},
		TransactionIDs:   []string{"tx-b", "tx-a"},
		Result:           &splitter.SplitResult{Items: items, Categorizations: cats},
		Categories:       eligible,
		Kind:             handlers.ReviewKindOrder,
		Consolidating:    true,
		TransactionCount: 2,
	})
	require.NoError(t, err)
	assert.Equal(t, handlers.ReviewApprove, dec.Action)
}

func TestStagedReplay_SingleAmazonRefund_WalmartMixed_AndMultiTargetOverrides(t *testing.T) {
	issued := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	eligible := []categorizer.Category{
		{ID: "cat_groc", Name: "Groceries"},
		{ID: "cat_home", Name: "Household"},
	}

	t.Run("single Amazon return with order_id retains parent order for replay GetOrderDetails", func(t *testing.T) {
		ret := amazonprovider.ReturnRecord{
			OrderID:        "AMZ-900",
			RMAID:          "RMA-900",
			RefundAmount:   19.99,
			HasRefundTotal: true,
			RefundIssuedAt: &issued,
		}
		parentOrder := stagedTestOrder{
			id:           "AMZ-900",
			date:         issued,
			total:        19.99,
			providerName: "Amazon",
			items:        []providers.OrderItem{stagedTestItem{name: "Desk Lamp", price: 19.99, qty: 1}},
		}
		refundOrder := amazonprovider.NewRefundOrder(ret)

		rec := NewStageRecorder(targets.Target{Provider: "amazon", Account: "personal"}, false, false, "AMZ-900")
		rec.OnOrdersFetched([]providers.Order{parentOrder}, []amazonprovider.ReturnRecord{ret})
		_, err := rec.ReviewFunc(context.Background(), handlers.ReviewRequest{
			Order:          refundOrder,
			Transaction:    &monarch.Transaction{ID: "tx-amz-ref", Amount: 19.99},
			TransactionIDs: []string{"tx-amz-ref"},
			Result: &splitter.SplitResult{
				Items:           []categorizer.Item{{Name: "Desk Lamp", Price: 19.99, Quantity: 1}},
				Categorizations: []categorizer.ItemCategorization{{ItemName: "Desk Lamp", CategoryID: "cat_home", CategoryName: "Household", Source: categorizer.SourceLLM, Confidence: 0.7}},
			},
			Categories:       eligible,
			Kind:             handlers.ReviewKindRefund,
			TransactionCount: 1,
		})
		require.NoError(t, err)

		// Purchase AMZ-900 was already processed/skipped; only the single refund report is actionable.
		staged := rec.Finalize(&Result{
			OrderReports: []OrderReport{
				{OrderID: "AMZ-900", Outcome: OutcomeSkipped},
				{OrderID: "AMZ-900", TransactionID: "tx-amz-ref", Outcome: OutcomeRefund},
			},
		})
		require.NotNil(t, staged)
		require.Len(t, staged.Entries, 1)
		assert.Equal(t, refundOrder.GetID(), staged.Entries[0].OrderID)
		assert.Contains(t, staged.Entries[0].AliasOrderIDs, "AMZ-900")
		require.Len(t, staged.AmazonReturns, 1)
		require.Len(t, staged.Orders, 1, "parent purchase order must be retained so replay GetOrderDetails succeeds")

		replay := BuildStagedReplay(*staged, 0, nil, true)
		got, err := replay.Provider.GetOrderDetails(context.Background(), "AMZ-900")
		require.NoError(t, err)
		assert.Equal(t, "AMZ-900", got.GetID())

		// Override using report OrderID ("AMZ-900") + kind="refund" resolves cleanly.
		resolved, err := ValidateOverrides([]StagedTargetData{*staged}, []ItemOverrideInput{
			{OrderID: "AMZ-900", Kind: "refund", ItemName: "Desk Lamp", CategoryID: "cat_groc"},
		})
		require.NoError(t, err)
		require.Len(t, resolved, 1)
	})

	t.Run("mixed Walmart purchase and inline refund retain both entries and disambiguate overrides by kind", func(t *testing.T) {
		wmOrder := stagedTestOrder{
			id:           "WM-MIX-1",
			date:         issued,
			total:        25.00,
			providerName: "Walmart",
			items:        []providers.OrderItem{stagedTestItem{name: "Coffee", price: 25.00, qty: 1}},
		}
		wmRefund := stagedTestOrder{
			id:           "WM-MIX-1#refund",
			date:         issued,
			total:        -25.00,
			providerName: "Walmart",
			items:        []providers.OrderItem{stagedTestItem{name: "Coffee", price: 25.00, qty: 1}},
		}

		rec := NewStageRecorder(targets.Target{Provider: "walmart"}, false, false, "")
		rec.OnOrdersFetched([]providers.Order{wmOrder}, nil)

		items := []categorizer.Item{{Name: "Coffee", Price: 25.00, Quantity: 1}}
		cats := []categorizer.ItemCategorization{{ItemName: "Coffee", CategoryID: "cat_groc", CategoryName: "Groceries", Source: categorizer.SourceLLM, Confidence: 0.7}}

		_, err := rec.ReviewFunc(context.Background(), handlers.ReviewRequest{
			Order:            wmOrder,
			Transaction:      &monarch.Transaction{ID: "tx-wm-buy", Amount: -25.00},
			TransactionIDs:   []string{"tx-wm-buy"},
			Result:           &splitter.SplitResult{Items: items, Categorizations: cats},
			Categories:       eligible,
			Kind:             handlers.ReviewKindOrder,
			TransactionCount: 1,
		})
		require.NoError(t, err)
		_, err = rec.ReviewFunc(context.Background(), handlers.ReviewRequest{
			Order:            wmRefund,
			Transaction:      &monarch.Transaction{ID: "tx-wm-ref", Amount: 25.00},
			TransactionIDs:   []string{"tx-wm-ref"},
			Result:           &splitter.SplitResult{Items: items, Categorizations: cats},
			Categories:       eligible,
			Kind:             handlers.ReviewKindRefund,
			TransactionCount: 1,
		})
		require.NoError(t, err)

		staged := rec.Finalize(&Result{
			OrderReports: []OrderReport{
				{
					OrderID:       "WM-MIX-1",
					TransactionID: "tx-wm-buy",
					Outcome:       OutcomeProcessed,
					Refunds: []OrderReport{
						{OrderID: "WM-MIX-1", TransactionID: "tx-wm-ref", Outcome: OutcomeRefund},
					},
				},
			},
		})
		require.NotNil(t, staged)
		require.Len(t, staged.Entries, 2)
		assert.Equal(t, "WM-MIX-1", staged.Entries[0].OrderID)
		assert.Equal(t, "WM-MIX-1#refund", staged.Entries[1].OrderID)

		idx0 := 0
		resolved, err := ValidateOverrides([]StagedTargetData{*staged}, []ItemOverrideInput{
			{OrderID: "WM-MIX-1", Kind: "order", ItemName: "Coffee", ItemIndex: &idx0, CategoryID: "cat_home"},
			{OrderID: "WM-MIX-1", Kind: "refund", ItemName: "Coffee", ItemIndex: &idx0, CategoryID: "cat_groc"},
		})
		require.NoError(t, err)
		require.Len(t, resolved, 2)
		assert.Equal(t, 0, resolved[0].EntryIdx)
		assert.Equal(t, 1, resolved[1].EntryIdx)
	})

	t.Run("multi-target overrides scoped by provider and account avoid collisions including unnamed default account", func(t *testing.T) {
		mkTarget := func(account string) StagedTargetData {
			return StagedTargetData{
				Target: targets.Target{Provider: "amazon", Account: account},
				Entries: []StagedOrderEntry{
					{
						OrderID:       "refund-group-2026-12-20-$14.99",
						AliasOrderIDs: []string{"2026-12-20|14.99"},
						Kind:          handlers.ReviewKindRefund,
						Items:         []categorizer.Item{{Name: "Paper Towels", Price: 14.99, Quantity: 1}},
						Categorizations: []categorizer.ItemCategorization{
							{ItemName: "Paper Towels", CategoryID: "cat_home", CategoryName: "Household"},
						},
					},
				},
				Categories: eligible,
			}
		}

		idx0 := 0
		defaultAcct := ""
		wifeAcct := "wife"
		resolved, err := ValidateOverrides([]StagedTargetData{mkTarget(""), mkTarget("wife")}, []ItemOverrideInput{
			{OrderID: "2026-12-20|14.99", Provider: "amazon", Account: &defaultAcct, Kind: "refund", ItemName: "Paper Towels", ItemIndex: &idx0, CategoryID: "cat_groc"},
			{OrderID: "2026-12-20|14.99", Provider: "amazon", Account: &wifeAcct, Kind: "refund", ItemName: "Paper Towels", ItemIndex: &idx0, CategoryID: "cat_home"},
		})
		require.NoError(t, err)
		require.Len(t, resolved, 2)
		assert.Equal(t, 0, resolved[0].TargetIdx)
		assert.Equal(t, "cat_groc", resolved[0].CategoryID)
		assert.Equal(t, 1, resolved[1].TargetIdx)
		assert.Equal(t, "cat_home", resolved[1].CategoryID)

		// Omitting Account when item_index is already provided reports target ambiguity hint.
		_, err = ValidateOverrides([]StagedTargetData{mkTarget(""), mkTarget("wife")}, []ItemOverrideInput{
			{OrderID: "2026-12-20|14.99", Provider: "amazon", Kind: "refund", ItemName: "Paper Towels", ItemIndex: &idx0, CategoryID: "cat_groc"},
		})
		require.ErrorIs(t, err, ErrInvalidOverride)
		assert.Contains(t, err.Error(), "specify provider, account, or kind")
	})

	t.Run("refund group retains only constituent MemberOrderIDs and drops unstaged Amazon parent orders when order_id is empty", func(t *testing.T) {
		retStaged1 := amazonprovider.ReturnRecord{OrderID: "AMZ-P1", RMAID: "RMA-S1", RefundAmount: 14.99, HasRefundTotal: true, RefundIssuedAt: &issued}
		retStaged2 := amazonprovider.ReturnRecord{OrderID: "AMZ-P2", RMAID: "RMA-S2", RefundAmount: 14.99, HasRefundTotal: true, RefundIssuedAt: &issued}
		retAlreadyProcessedSibling := amazonprovider.ReturnRecord{OrderID: "AMZ-P3", RMAID: "RMA-OLD", RefundAmount: 14.99, HasRefundTotal: true, RefundIssuedAt: &issued}
		unstagedParent := stagedTestOrder{id: "AMZ-P1", date: issued, total: 14.99, providerName: "Amazon"}

		rec := NewStageRecorder(targets.Target{Provider: "amazon"}, false, false, "")
		rec.OnOrdersFetched(
			[]providers.Order{unstagedParent},
			[]amazonprovider.ReturnRecord{retStaged1, retStaged2, retAlreadyProcessedSibling},
		)

		groupView := stagedTestOrder{id: "refund-group-2026-12-20-$14.99", date: issued, total: 14.99, providerName: "Amazon"}
		_, err := rec.ReviewFunc(context.Background(), handlers.ReviewRequest{
			Order:          groupView,
			Transaction:    &monarch.Transaction{ID: "tx-g1", Amount: 29.98},
			TransactionIDs: []string{"tx-g1", "tx-g2"},
			MemberOrderIDs: []string{
				amazonprovider.NewRefundOrder(retStaged1).GetID(),
				amazonprovider.NewRefundOrder(retStaged2).GetID(),
			},
			Result: &splitter.SplitResult{
				Items: []categorizer.Item{
					{Name: "Item 1", Price: 14.99, Quantity: 1},
					{Name: "Item 2", Price: 14.99, Quantity: 1},
				},
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Item 1", CategoryID: "cat_home", CategoryName: "Household"},
					{ItemName: "Item 2", CategoryID: "cat_home", CategoryName: "Household"},
				},
			},
			Categories:       eligible,
			Kind:             handlers.ReviewKindRefund,
			TransactionCount: 2,
		})
		require.NoError(t, err)

		staged := rec.Finalize(&Result{
			OrderReports: []OrderReport{
				{OrderID: "2026-12-20|14.99", OrderDate: issued, OrderTotal: 14.99, Outcome: OutcomeRefundGroup},
			},
		})
		require.NotNil(t, staged)
		assert.Empty(t, staged.Orders, "unstaged Amazon parent orders must not leak into keptOrders on full-window syncs")
		require.Len(t, staged.AmazonReturns, 2, "already-processed sibling return must be excluded from staged AmazonReturns")
		assert.Equal(t, []string{"RMA-S1", "RMA-S2"}, []string{staged.AmazonReturns[0].RMAID, staged.AmazonReturns[1].RMAID})
	})

	t.Run("unchanged staged category removed in live Monarch fails drift unless replaced by eligible override", func(t *testing.T) {
		ord := stagedTestOrder{id: "COSTCO-CAT-1", date: issued, total: 15.00, providerName: "Costco"}
		staged := StagedTargetData{
			Target: targets.Target{Provider: "costco"},
			Entries: []StagedOrderEntry{
				{
					OrderID:           "COSTCO-CAT-1",
					Kind:              handlers.ReviewKindOrder,
					TransactionID:     "tx-c1",
					TransactionIDs:    []string{"tx-c1"},
					TransactionAmount: -15.00,
					TransactionCount:  1,
					Items:             []categorizer.Item{{Name: "Milk", Price: 15.00, Quantity: 1}},
					Categorizations:   []categorizer.ItemCategorization{{ItemName: "Milk", CategoryID: "cat_home", CategoryName: "Household", Source: categorizer.SourceLLM, Confidence: 0.9}},
				},
			},
			Categories: eligible,
		}

		// Without overrides: cat_home was disabled in live Monarch -> must reject before writing.
		replayNoOv := BuildStagedReplay(staged, 0, nil, true)
		_, err := replayNoOv.Reviewer(context.Background(), handlers.ReviewRequest{
			Order:            ord,
			Transaction:      &monarch.Transaction{ID: "tx-c1", Amount: -15.00},
			TransactionIDs:   []string{"tx-c1"},
			Result:           &splitter.SplitResult{Items: staged.Entries[0].Items, Categorizations: staged.Entries[0].Categorizations},
			Categories:       []categorizer.Category{{ID: "cat_groc", Name: "Groceries"}},
			Kind:             handlers.ReviewKindOrder,
			TransactionCount: 1,
		})
		require.ErrorIs(t, err, ErrStagedProposalDrift)
		assert.False(t, replayNoOv.AllEntriesApplied())

		// With an eligible override replacing obsolete cat_home -> cat_groc -> must succeed.
		resolved, err := ValidateOverrides([]StagedTargetData{staged}, []ItemOverrideInput{
			{OrderID: "COSTCO-CAT-1", ItemName: "Milk", CategoryID: "cat_groc"},
		})
		require.NoError(t, err)
		replayOv := BuildStagedReplay(staged, 0, resolved, true)
		dec, err := replayOv.Reviewer(context.Background(), handlers.ReviewRequest{
			Order:            ord,
			Transaction:      &monarch.Transaction{ID: "tx-c1", Amount: -15.00},
			TransactionIDs:   []string{"tx-c1"},
			Result:           &splitter.SplitResult{Items: staged.Entries[0].Items, Categorizations: staged.Entries[0].Categorizations},
			Categories:       []categorizer.Category{{ID: "cat_groc", Name: "Groceries"}},
			Kind:             handlers.ReviewKindOrder,
			TransactionCount: 1,
		})
		require.NoError(t, err)
		assert.Equal(t, "cat_groc", dec.Categorizations[0].CategoryID)
		assert.True(t, replayOv.AllEntriesApplied())
	})

	t.Run("two single Amazon returns from same parent order disambiguate via canonical staged_order_id", func(t *testing.T) {
		ret1 := amazonprovider.ReturnRecord{OrderID: "AMZ-DUP", RMAID: "RMA-A", RefundAmount: 10.00, HasRefundTotal: true, RefundIssuedAt: &issued}
		ret2 := amazonprovider.ReturnRecord{OrderID: "AMZ-DUP", RMAID: "RMA-B", RefundAmount: 12.00, HasRefundTotal: true, RefundIssuedAt: &issued}
		rf1 := amazonprovider.NewRefundOrder(ret1)
		rf2 := amazonprovider.NewRefundOrder(ret2)

		rec := NewStageRecorder(targets.Target{Provider: "amazon"}, false, false, "")
		rec.OnOrdersFetched(nil, []amazonprovider.ReturnRecord{ret1, ret2})
		for _, pair := range []struct {
			rf    *amazonprovider.RefundOrder
			txnID string
			amt   float64
		}{
			{rf1, "tx-ra", 10.00},
			{rf2, "tx-rb", 12.00},
		} {
			_, err := rec.ReviewFunc(context.Background(), handlers.ReviewRequest{
				Order:          pair.rf,
				Transaction:    &monarch.Transaction{ID: pair.txnID, Amount: pair.amt},
				TransactionIDs: []string{pair.txnID},
				Result: &splitter.SplitResult{
					Items:           []categorizer.Item{{Name: "Lamp", Price: pair.amt, Quantity: 1}},
					Categorizations: []categorizer.ItemCategorization{{ItemName: "Lamp", CategoryID: "cat_home", CategoryName: "Household"}},
				},
				Categories:       eligible,
				Kind:             handlers.ReviewKindRefund,
				TransactionCount: 1,
			})
			require.NoError(t, err)
		}

		staged := rec.Finalize(&Result{
			OrderReports: []OrderReport{
				{OrderID: "AMZ-DUP", StagedOrderID: rf1.GetID(), TransactionID: "tx-ra", Outcome: OutcomeRefund},
				{OrderID: "AMZ-DUP", StagedOrderID: rf2.GetID(), TransactionID: "tx-rb", Outcome: OutcomeRefund},
			},
		})
		require.NotNil(t, staged)
		require.Len(t, staged.Entries, 2)

		idx0 := 0
		// Using canonical staged_order_id disambiguates both returns cleanly.
		resolved, err := ValidateOverrides([]StagedTargetData{*staged}, []ItemOverrideInput{
			{OrderID: rf1.GetID(), Kind: "refund", ItemName: "Lamp", ItemIndex: &idx0, CategoryID: "cat_groc"},
			{OrderID: rf2.GetID(), Kind: "refund", ItemName: "Lamp", ItemIndex: &idx0, CategoryID: "cat_home"},
		})
		require.NoError(t, err)
		require.Len(t, resolved, 2)
		assert.Equal(t, 0, resolved[0].EntryIdx)
		assert.Equal(t, 1, resolved[1].EntryIdx)

		// Ambiguous parent order ID without canonical staged refund ID is still rejected.
		_, err = ValidateOverrides([]StagedTargetData{*staged}, []ItemOverrideInput{
			{OrderID: "AMZ-DUP", Kind: "refund", ItemName: "Lamp", ItemIndex: &idx0, CategoryID: "cat_groc"},
		})
		require.ErrorIs(t, err, ErrInvalidOverride)
	})
}
