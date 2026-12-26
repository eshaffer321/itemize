package sync

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/matcher"
	"github.com/eshaffer321/itemize/internal/domain/splitter"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubLLMChat struct {
	calls    int
	response string
}

func (s *stubLLMChat) CreateChatCompletion(_ context.Context, _ categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
	s.calls++
	return &categorizer.ChatCompletionResponse{
		Choices: []categorizer.Choice{{Message: categorizer.Message{Content: s.response}}},
	}, nil
}

type stubHandlerMonarch struct {
	updateErr    error
	updatedTxnID string
	updatedParam *monarch.UpdateTransactionParams
	updatedSplit []*monarch.TransactionSplit
}

func (m *stubHandlerMonarch) UpdateTransaction(_ context.Context, id string, params *monarch.UpdateTransactionParams) error {
	if m.updateErr != nil {
		return m.updateErr
	}
	m.updatedTxnID = id
	m.updatedParam = params
	return nil
}

func (m *stubHandlerMonarch) UpdateSplits(_ context.Context, id string, splits []*monarch.TransactionSplit) error {
	if m.updateErr != nil {
		return m.updateErr
	}
	m.updatedTxnID = id
	m.updatedSplit = splits
	return nil
}

func (m *stubHandlerMonarch) GetSplits(_ context.Context, _ string) ([]*monarch.TransactionSplit, error) {
	return nil, nil
}

func (m *stubHandlerMonarch) SetTransactionTags(_ context.Context, _ string, _ ...string) error {
	return nil
}

func newReviewTestOrchestrator(store storage.Repository, llm *stubLLMChat, hm *stubHandlerMonarch, rc transactionReconciliationClient) *Orchestrator {
	logger := reconciliationTestLogger()
	catCache := clients.NewStorageCache(store, logger)
	cat := newTestCategorizer(llm, catCache, "test-model")
	spl := splitter.NewSplitter(cat)
	m := matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5})
	simple := handlers.NewSimpleHandler(m, spl, hm, logger)
	amazon := handlers.NewAmazonHandler(m, nil, spl, hm, logger)
	return &Orchestrator{
		splitter:             spl,
		matcher:              m,
		simpleHandler:        simple,
		amazonHandler:        amazon,
		reconciliationClient: rc,
		storage:              store,
		logger:               logger,
	}
}

var reviewTestCatList = []categorizer.Category{
	{ID: "groc", Name: "Groceries"},
	{ID: "elec", Name: "Electronics"},
}

var reviewTestMonarchCats = []*monarch.TransactionCategory{
	{ID: "groc", Name: "Groceries"},
	{ID: "elec", Name: "Electronics"},
}

func TestOrchestratorReview_EditSaveTrue_PersistsOverrideAndPendingRepairKeepsEdit(t *testing.T) {
	store := storage.NewMockRepository()
	llm := &stubLLMChat{
		response: `{"categorizations":[{"item_name":"USB Cable","category_id":"groc","category_name":"Groceries","confidence":0.45}]}`,
	}
	hm := &stubHandlerMonarch{}
	rc := &reconciliationTestClient{detailsByID: map[string]*monarch.TransactionDetails{}}
	orch := newReviewTestOrchestrator(store, llm, hm, rc)

	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	order := &mockSimpleOrder{
		id: "ORD-EDIT-PENDING", date: now, total: 19.99, subtotal: 19.99, providerName: "Costco",
		items: []providers.OrderItem{&mockOrderItem{name: "USB Cable", price: 19.99, quantity: 1}},
	}
	pendingTx := &monarch.Transaction{ID: "pending-1", Amount: -19.99, Pending: true, Date: toMonarchDate(now)}

	opts := Options{
		Reviewer: func(_ context.Context, req handlers.ReviewRequest) (handlers.ReviewDecision, error) {
			edited := append([]categorizer.ItemCategorization(nil), req.Result.Categorizations...)
			edited[0].CategoryID = "elec"
			edited[0].CategoryName = "Electronics"
			edited[0].Source = categorizer.SourceUser
			edited[0].Confidence = 1.0
			return handlers.ReviewDecision{Action: handlers.ReviewApprove, Categorizations: edited, SaveOverrides: true}, nil
		},
	}
	orch.configureReview(opts)

	var syncRes Result
	used := map[string]bool{}
	processed, skipped, report, err := orch.processOrderWithReport(
		context.Background(), order, []*monarch.Transaction{pendingTx}, used, reviewTestCatList, reviewTestMonarchCats, opts,
	)
	require.NoError(t, err)
	assert.True(t, processed)
	assert.False(t, skipped)
	require.NotNil(t, report)
	orch.recordOrderReport(&syncRes, opts, *report)
	assert.Equal(t, 1, syncRes.Sources.User)

	// Monarch got the edited category, and cache was upgraded from llm -> user.
	require.NotNil(t, hm.updatedParam)
	assert.Equal(t, "elec", *hm.updatedParam.CategoryID)
	cached, err := store.PeekCachedCategory("usb cable")
	require.NoError(t, err)
	require.NotNil(t, cached)
	assert.Equal(t, categorizer.SourceUser, cached.Source)
	assert.Equal(t, "elec", cached.CategoryID)

	// Provisional record stores the user-approved category, not the initial LLM guess.
	rec, err := store.GetRecord(order.id)
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, "provisional", rec.Status)
	assert.Equal(t, "elec", rec.CategoryID)

	// Simulate pending -> posted redirect with temporary bank category.
	rc.detailsByID["pending-1"] = &monarch.TransactionDetails{
		Transaction: &monarch.Transaction{
			ID:       "posted-1",
			Amount:   -19.99,
			Pending:  false,
			Category: &monarch.TransactionCategory{ID: "temp", Name: "[TEMP] Amazon"},
		},
	}
	orch.configureReview(Options{}) // non-interactive follow-up sync
	processed2, skipped2, _, err := orch.processOrderWithReport(
		context.Background(), order, []*monarch.Transaction{rc.detailsByID["pending-1"].Transaction}, map[string]bool{}, reviewTestCatList, reviewTestMonarchCats, Options{},
	)
	require.NoError(t, err)
	assert.True(t, processed2)
	assert.False(t, skipped2)
	assert.Equal(t, 1, llm.calls, "repair must not re-call the LLM")
	assert.Equal(t, "posted-1", rc.updatedTransactionID)
	require.NotNil(t, rc.updatedParams)
	assert.Equal(t, "elec", *rc.updatedParams.CategoryID, "pending->posted repair must preserve the user edit")
	isProcessed, err := store.IsProcessed(order.id)
	require.NoError(t, err)
	assert.True(t, isProcessed)
}

func TestOrchestratorReview_EditSaveFalse_EvictsRejectedLLMGuess(t *testing.T) {
	store := storage.NewMockRepository()
	// Pre-populate a user entry on another item to ensure it is never evicted.
	require.NoError(t, store.UpsertCachedCategory(&storage.CategoryCacheEntry{
		CacheKey: "milk", ItemName: "Milk", CategoryID: "groc", CategoryName: "Groceries", Source: storage.CacheSourceUser,
	}))
	llm := &stubLLMChat{
		response: `{"categorizations":[{"item_name":"Mystery Gadget","category_id":"groc","category_name":"Groceries","confidence":0.40}]}`,
	}
	hm := &stubHandlerMonarch{}
	orch := newReviewTestOrchestrator(store, llm, hm, nil)

	now := time.Now()
	order := &mockSimpleOrder{
		id: "ORD-NOSAVE", date: now, total: 35, subtotal: 35, providerName: "Costco",
		items: []providers.OrderItem{
			&mockOrderItem{name: "Milk", price: 5, quantity: 1},
			&mockOrderItem{name: "Mystery Gadget", price: 30, quantity: 1},
		},
	}
	tx := &monarch.Transaction{ID: "tx-1", Amount: -35, Date: toMonarchDate(now)}

	opts := Options{
		Reviewer: func(_ context.Context, req handlers.ReviewRequest) (handlers.ReviewDecision, error) {
			// Verify the LLM had already written its guess to cache before review.
			pre, _ := store.PeekCachedCategory("mystery gadget")
			require.NotNil(t, pre)
			assert.Equal(t, storage.CacheSourceLLM, pre.Source)

			edited := append([]categorizer.ItemCategorization(nil), req.Result.Categorizations...)
			edited[1].CategoryID = "elec"
			edited[1].CategoryName = "Electronics"
			return handlers.ReviewDecision{Action: handlers.ReviewApprove, Categorizations: edited, SaveOverrides: false}, nil
		},
	}
	orch.configureReview(opts)

	processed, _, _, err := orch.processOrderWithReport(
		context.Background(), order, []*monarch.Transaction{tx}, map[string]bool{}, reviewTestCatList, reviewTestMonarchCats, opts,
	)
	require.NoError(t, err)
	assert.True(t, processed)
	assert.Len(t, hm.updatedSplit, 2)

	// Rejected LLM guess was evicted; pre-existing user entry stays intact.
	after, err := store.PeekCachedCategory("mystery gadget")
	require.NoError(t, err)
	assert.Nil(t, after, "rejected LLM guess must be evicted when SaveOverrides is false")
	milk, _ := store.PeekCachedCategory("milk")
	require.NotNil(t, milk)
	assert.Equal(t, storage.CacheSourceUser, milk.Source)
}

func TestOrchestratorReview_Skip_LeavesUnprocessedRollsBackLLMAndReleasesTxn(t *testing.T) {
	store := storage.NewMockRepository()
	llm := &stubLLMChat{
		response: `{"categorizations":[{"item_name":"Widget","category_id":"groc","category_name":"Groceries","confidence":0.50}]}`,
	}
	hm := &stubHandlerMonarch{}
	orch := newReviewTestOrchestrator(store, llm, hm, nil)

	now := time.Now()
	o1 := &mockSimpleOrder{
		id: "ORD-SKIP-1", date: now, total: 25, subtotal: 25, providerName: "Costco",
		items: []providers.OrderItem{&mockOrderItem{name: "Widget", price: 25, quantity: 1}},
	}
	o2 := &mockSimpleOrder{
		id: "ORD-APPROVE-2", date: now, total: 25, subtotal: 25, providerName: "Costco",
		items: []providers.OrderItem{&mockOrderItem{name: "Widget", price: 25, quantity: 1}},
	}
	sharedTx := &monarch.Transaction{ID: "tx-shared", Amount: -25, Date: toMonarchDate(now)}

	opts := Options{
		Reviewer: func(_ context.Context, req handlers.ReviewRequest) (handlers.ReviewDecision, error) {
			if req.Order.GetID() == "ORD-SKIP-1" {
				return handlers.ReviewDecision{Action: handlers.ReviewSkip}, nil
			}
			return handlers.ReviewDecision{Action: handlers.ReviewApprove}, nil
		},
	}
	orch.configureReview(opts)

	used := map[string]bool{}
	p1, s1, rep1, err1 := orch.processOrderWithReport(
		context.Background(), o1, []*monarch.Transaction{sharedTx}, used, reviewTestCatList, reviewTestMonarchCats, opts,
	)
	require.NoError(t, err1)
	assert.False(t, p1)
	assert.True(t, s1)
	assert.Equal(t, OutcomeSkippedByUser, rep1.Outcome)
	isProcessed, err := store.IsProcessed("ORD-SKIP-1")
	require.NoError(t, err)
	assert.False(t, isProcessed)
	rec1, _ := store.GetRecord("ORD-SKIP-1")
	assert.Nil(t, rec1, "skipped order must not record an error or success row")
	cachedAfterSkip, _ := store.PeekCachedCategory("widget")
	assert.Nil(t, cachedAfterSkip, "fresh LLM guess rolled back on skip")
	assert.False(t, used["tx-shared"], "shared transaction released")

	// Second order can now claim tx-shared and succeed.
	p2, s2, _, err2 := orch.processOrderWithReport(
		context.Background(), o2, []*monarch.Transaction{sharedTx}, used, reviewTestCatList, reviewTestMonarchCats, opts,
	)
	require.NoError(t, err2)
	assert.True(t, p2)
	assert.False(t, s2)
	isProcessed, err = store.IsProcessed("ORD-APPROVE-2")
	require.NoError(t, err)
	assert.True(t, isProcessed)
}

func TestOrchestratorReview_WriteFailureDoesNotPersistOverride(t *testing.T) {
	store := storage.NewMockRepository()
	llm := &stubLLMChat{
		response: `{"categorizations":[{"item_name":"Drill","category_id":"groc","category_name":"Groceries","confidence":0.40}]}`,
	}
	hm := &stubHandlerMonarch{updateErr: errors.New("monarch 502")}
	orch := newReviewTestOrchestrator(store, llm, hm, nil)

	now := time.Now()
	order := &mockSimpleOrder{
		id: "ORD-FAIL", date: now, total: 99, subtotal: 99, providerName: "Costco",
		items: []providers.OrderItem{&mockOrderItem{name: "Drill", price: 99, quantity: 1}},
	}
	tx := &monarch.Transaction{ID: "tx-fail", Amount: -99, Date: toMonarchDate(now)}

	opts := Options{
		Reviewer: func(_ context.Context, req handlers.ReviewRequest) (handlers.ReviewDecision, error) {
			edited := append([]categorizer.ItemCategorization(nil), req.Result.Categorizations...)
			edited[0].CategoryID = "elec"
			edited[0].CategoryName = "Electronics"
			return handlers.ReviewDecision{Action: handlers.ReviewApprove, Categorizations: edited, SaveOverrides: true}, nil
		},
	}
	orch.configureReview(opts)

	_, _, _, err := orch.processOrderWithReport(
		context.Background(), order, []*monarch.Transaction{tx}, map[string]bool{}, reviewTestCatList, reviewTestMonarchCats, opts,
	)
	require.Error(t, err)
	cached, _ := store.PeekCachedCategory("drill")
	if cached != nil {
		assert.NotEqual(t, categorizer.SourceUser, cached.Source, "override must not be saved when Monarch write fails")
	}
}

func TestOrchestratorReview_AmazonReturns_SkipEditAndQuit(t *testing.T) {
	store := storage.NewMockRepository()
	llm := &stubLLMChat{
		response: `{"categorizations":[{"item_name":"Cable","category_id":"groc","category_name":"Groceries","confidence":0.40}]}`,
	}
	hm := &stubHandlerMonarch{}
	orch := newReviewTestOrchestrator(store, llm, hm, nil)

	issued1 := time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)
	issued2 := time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)
	issued3 := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	returns := []amazonprovider.ReturnRecord{
		{
			OrderID: "AMZ-1", RMAID: "RMA-1", HasRefundTotal: true, RefundAmount: 12.50, RefundIssuedAt: &issued1,
			Items: []amazonprovider.ReturnedItem{{Name: "Cable", ASIN: "B001"}},
		},
		{
			OrderID: "AMZ-2", RMAID: "RMA-2", HasRefundTotal: true, RefundAmount: 18.00, RefundIssuedAt: &issued2,
			Items: []amazonprovider.ReturnedItem{{Name: "Adapter", ASIN: "B002"}},
		},
		{
			OrderID: "AMZ-3", RMAID: "RMA-3", HasRefundTotal: true, RefundAmount: 22.00, RefundIssuedAt: &issued3,
			Items: []amazonprovider.ReturnedItem{{Name: "Case", ASIN: "B003"}},
		},
	}
	txns := []*monarch.Transaction{
		{ID: "cr-1", Amount: 12.50, Date: toMonarchDate(issued1), Category: &monarch.TransactionCategory{Name: "[TEMP] Amazon"}},
		{ID: "cr-2", Amount: 18.00, Date: toMonarchDate(issued2), Category: &monarch.TransactionCategory{Name: "[TEMP] Amazon"}},
		{ID: "cr-3", Amount: 22.00, Date: toMonarchDate(issued3), Category: &monarch.TransactionCategory{Name: "[TEMP] Amazon"}},
	}

	var visited []string
	opts := Options{
		LookbackDays: 14,
		Reviewer: func(_ context.Context, req handlers.ReviewRequest) (handlers.ReviewDecision, error) {
			visited = append(visited, req.Order.GetID())
			switch len(visited) {
			case 1:
				return handlers.ReviewDecision{Action: handlers.ReviewSkip}, nil
			case 2:
				edited := append([]categorizer.ItemCategorization(nil), req.Result.Categorizations...)
				edited[0].CategoryID = "elec"
				edited[0].CategoryName = "Electronics"
				return handlers.ReviewDecision{Action: handlers.ReviewApprove, Categorizations: edited, SaveOverrides: true}, nil
			default:
				return handlers.ReviewDecision{Action: handlers.ReviewQuit}, nil
			}
		},
	}
	orch.configureReview(opts)
	llm.response = `{"categorizations":[{"item_name":"x","category_id":"groc","category_name":"Groceries","confidence":0.40}]}`

	var res Result
	orch.processAmazonReturns(context.Background(), returns, txns, NewTransactionClaims(), reviewTestCatList, reviewTestMonarchCats, opts, issued3, &res)

	assert.Equal(t, 1, res.RefundProcessedCount)
	assert.Equal(t, 2, res.RefundSkippedCount)
	assert.True(t, orch.quit)
	require.Len(t, res.OrderReports, 3)
	assert.Equal(t, OutcomeSkippedByUser, res.OrderReports[0].Outcome)
	assert.Equal(t, OutcomeRefund, res.OrderReports[1].Outcome)
	assert.Equal(t, OutcomeSkippedByUser, res.OrderReports[2].Outcome)

	adapterCache, _ := store.PeekCachedCategory("adapter")
	require.NotNil(t, adapterCache)
	assert.Equal(t, categorizer.SourceUser, adapterCache.Source)
	assert.Equal(t, "elec", adapterCache.CategoryID)
}

func TestOrchestratorReview_AmazonRefundGroup_EditUnifiesCategoriesAndSkipRollsBack(t *testing.T) {
	issued := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	returns := []amazonprovider.ReturnRecord{
		{
			OrderID: "AMZ-G1", RMAID: "RMA-G1", HasRefundTotal: true, RefundAmount: 15.00, RefundIssuedAt: &issued,
			Items: []amazonprovider.ReturnedItem{{Name: "Cable A", ASIN: "B001"}},
		},
		{
			OrderID: "AMZ-G2", RMAID: "RMA-G2", HasRefundTotal: true, RefundAmount: 15.00, RefundIssuedAt: &issued,
			Items: []amazonprovider.ReturnedItem{{Name: "Snack B", ASIN: "B002"}},
		},
	}

	t.Run("skip rolls back fresh LLM cache guesses and writes nothing", func(t *testing.T) {
		store := storage.NewMockRepository()
		llm := &stubLLMChat{
			response: `{"categorizations":[{"item_name":"x","category_id":"groc","category_name":"Groceries","confidence":0.40}]}`,
		}
		hm := &stubHandlerMonarch{}
		orch := newReviewTestOrchestrator(store, llm, hm, nil)
		txns := []*monarch.Transaction{
			{ID: "cg-1", Amount: 15.00, Date: toMonarchDate(issued), Category: &monarch.TransactionCategory{Name: "[TEMP] Amazon"}},
			{ID: "cg-2", Amount: 15.00, Date: toMonarchDate(issued), Category: &monarch.TransactionCategory{Name: "[TEMP] Amazon"}},
		}
		opts := Options{
			LookbackDays: 14,
			Reviewer: func(context.Context, handlers.ReviewRequest) (handlers.ReviewDecision, error) {
				return handlers.ReviewDecision{Action: handlers.ReviewSkip}, nil
			},
		}
		orch.configureReview(opts)
		var res Result
		orch.processAmazonReturns(context.Background(), returns, txns, NewTransactionClaims(), reviewTestCatList, reviewTestMonarchCats, opts, issued, &res)

		assert.Zero(t, res.RefundProcessedCount)
		assert.Equal(t, 2, res.RefundSkippedCount)
		require.Len(t, res.OrderReports, 1)
		assert.Equal(t, OutcomeSkippedByUser, res.OrderReports[0].Outcome)
		assert.Empty(t, hm.updatedTxnID)
		c1, _ := store.PeekCachedCategory("cable a")
		c2, _ := store.PeekCachedCategory("snack b")
		assert.Nil(t, c1)
		assert.Nil(t, c2)
	})

	t.Run("interactive edit unifies disagreeing categories and saves per-item overrides", func(t *testing.T) {
		store := storage.NewMockRepository()
		// Seed different initial cached categories so the two items initially disagree!
		conf := 0.9
		require.NoError(t, store.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey: "cable a", ItemName: "Cable A", CategoryID: "elec", CategoryName: "Electronics", Source: storage.CacheSourceLLM, Confidence: &conf,
		}))
		require.NoError(t, store.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey: "snack b", ItemName: "Snack B", CategoryID: "groc", CategoryName: "Groceries", Source: storage.CacheSourceLLM, Confidence: &conf,
		}))
		llm := &stubLLMChat{}
		hm := &stubHandlerMonarch{}
		orch := newReviewTestOrchestrator(store, llm, hm, nil)
		txns := []*monarch.Transaction{
			{ID: "cg-1", Amount: 15.00, Date: toMonarchDate(issued), Category: &monarch.TransactionCategory{Name: "[TEMP] Amazon"}},
			{ID: "cg-2", Amount: 15.00, Date: toMonarchDate(issued), Category: &monarch.TransactionCategory{Name: "[TEMP] Amazon"}},
		}
		opts := Options{
			LookbackDays: 14,
			Reviewer: func(_ context.Context, req handlers.ReviewRequest) (handlers.ReviewDecision, error) {
				edited := append([]categorizer.ItemCategorization(nil), req.Result.Categorizations...)
				for i := range edited {
					edited[i].CategoryID = "elec"
					edited[i].CategoryName = "Electronics"
					edited[i].Source = categorizer.SourceUser
				}
				return handlers.ReviewDecision{
					Action:          handlers.ReviewApprove,
					Categorizations: edited,
					SaveByIndex:     map[int]bool{0: false, 1: true},
				}, nil
			},
		}
		orch.configureReview(opts)
		var res Result
		orch.processAmazonReturns(context.Background(), returns, txns, NewTransactionClaims(), reviewTestCatList, reviewTestMonarchCats, opts, issued, &res)

		assert.Equal(t, 2, res.RefundProcessedCount)
		require.NotNil(t, hm.updatedParam)
		assert.Equal(t, "elec", *hm.updatedParam.CategoryID)

		// Index 0 had SaveByIndex[0]=false -> llm entry evicted; index 1 had SaveByIndex[1]=true -> saved as user!
		c1, _ := store.PeekCachedCategory("cable a")
		c2, _ := store.PeekCachedCategory("snack b")
		assert.Nil(t, c1, "SaveByIndex[0]=false evicts llm entry")
		require.NotNil(t, c2)
		assert.Equal(t, categorizer.SourceUser, c2.Source)
		assert.Equal(t, "elec", c2.CategoryID)
	})
}

func TestNewOrchestrator_PropagatesCategorizerReviewThreshold(t *testing.T) {
	llm := &stubLLMChat{
		response: `{"categorizations":[{"item_name":"USB Cable","category_id":"groc","category_name":"Groceries","confidence":0.60}]}`,
	}
	cat := newTestCategorizer(llm, nil, "test-model")
	cat.SetReviewThreshold(0.46)
	orch := NewOrchestrator(
		&MockProvider{},
		&clients.Clients{
			Monarch:     &monarch.Client{},
			Categorizer: cat,
		},
		storage.NewMockRepository(),
		reconciliationTestLogger(),
	)
	assert.Equal(t, 0.46, orch.syncMeta.ReviewThreshold)
	assert.Equal(t, 0.46, orch.reviewThreshold())

	// Replace simpleHandler monarch client with stub to avoid real HTTP calls, keeping syncMeta from NewOrchestrator.
	hm := &stubHandlerMonarch{}
	orch.simpleHandler = handlers.NewSimpleHandler(orch.matcher, orch.splitter, hm, reconciliationTestLogger())
	orch.applySyncMetadataConfig()

	prompted := false
	opts := Options{
		ReviewLow: true,
		Reviewer: func(_ context.Context, _ handlers.ReviewRequest) (handlers.ReviewDecision, error) {
			prompted = true
			return handlers.ReviewDecision{Action: handlers.ReviewApprove}, nil
		},
	}
	orch.configureReview(opts)

	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	order := &mockSimpleOrder{
		id: "ORD-THRESH", date: now, total: 10, subtotal: 10, providerName: "Costco",
		items: []providers.OrderItem{&mockOrderItem{name: "USB Cable", price: 10, quantity: 1}},
	}
	tx := &monarch.Transaction{ID: "tx-thresh", Amount: -10, Date: toMonarchDate(now)}

	_, _, report, err := orch.processOrderWithReport(
		context.Background(), order, []*monarch.Transaction{tx}, map[string]bool{}, reviewTestCatList, reviewTestMonarchCats, opts,
	)
	require.NoError(t, err)
	assert.False(t, prompted, "0.60 >= 0.46 must not trigger -review-low")
	require.NotNil(t, report)
	assert.Equal(t, 0.46, report.ReviewThreshold)
	require.NotNil(t, hm.updatedParam)
	require.NotNil(t, hm.updatedParam.NeedsReview)
	assert.False(t, *hm.updatedParam.NeedsReview, "0.60 >= 0.46 must not set Monarch NeedsReview")

	res := &Result{ReviewThreshold: orch.reviewThreshold()}
	orch.recordOrderReport(res, opts, *report)
	assert.Equal(t, 0, res.Sources.LowConfidence)
}
