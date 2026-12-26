package handlers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	walmartprovider "github.com/eshaffer321/itemize/internal/adapters/providers/walmart"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/matcher"
	"github.com/eshaffer321/itemize/internal/domain/splitter"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rvCategorizer returns fixed categorizations and counts calls so tests can
// prove an edit never triggers a second LLM round trip.
type rvCategorizer struct {
	cats  []categorizer.ItemCategorization
	calls int
}

func (c *rvCategorizer) CategorizeItems(_ context.Context, _ []categorizer.Item, _ []categorizer.Category) (*categorizer.CategorizationResult, error) {
	c.calls++
	return &categorizer.CategorizationResult{Categorizations: append([]categorizer.ItemCategorization(nil), c.cats...)}, nil
}

type rvMonarch struct {
	updateTxn    []string
	updateSplits []string
	lastParams   *monarch.UpdateTransactionParams
	lastSplits   []*monarch.TransactionSplit
}

func (m *rvMonarch) UpdateTransaction(_ context.Context, id string, p *monarch.UpdateTransactionParams) error {
	m.updateTxn = append(m.updateTxn, id)
	m.lastParams = p
	return nil
}

func (m *rvMonarch) UpdateSplits(_ context.Context, id string, s []*monarch.TransactionSplit) error {
	m.updateSplits = append(m.updateSplits, id)
	m.lastSplits = s
	return nil
}

func (m *rvMonarch) GetSplits(_ context.Context, _ string) ([]*monarch.TransactionSplit, error) {
	return nil, nil
}

func (m *rvMonarch) SetTransactionTags(_ context.Context, _ string, _ ...string) error {
	return nil
}

type rvConsolidator struct {
	calls  int
	result *monarch.Transaction
}

func (c *rvConsolidator) ConsolidateTransactions(_ context.Context, txns []*monarch.Transaction, _ providers.Order, _ bool) (*ConsolidationResult, error) {
	c.calls++
	return &ConsolidationResult{ConsolidatedTransaction: c.result}, nil
}

func rvCats(llmConfidence float64) []categorizer.ItemCategorization {
	return []categorizer.ItemCategorization{
		{ItemName: "Milk", CategoryID: "groc", CategoryName: "Groceries", Confidence: llmConfidence, Source: categorizer.SourceLLM},
		{ItemName: "Charger", CategoryID: "elec", CategoryName: "Electronics", Confidence: llmConfidence, Source: categorizer.SourceLLM},
	}
}

func rvSimpleSetup(t *testing.T, conf float64) (*SimpleHandler, *rvMonarch, *rvCategorizer, *simpleTestOrder, []*monarch.Transaction) {
	t.Helper()
	cat := &rvCategorizer{cats: rvCats(conf)}
	mon := &rvMonarch{}
	h := NewSimpleHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), splitter.NewSplitter(cat), mon, nil)
	now := time.Now()
	order := &simpleTestOrder{
		id: "O1", date: now, total: 110, subtotal: 100, tax: 10, providerName: "Costco",
		items: []providers.OrderItem{
			&simpleTestItem{name: "Milk", price: 40, quantity: 1},
			&simpleTestItem{name: "Charger", price: 60, quantity: 1},
		},
	}
	txns := []*monarch.Transaction{{ID: "t1", Amount: -110, Date: simpleToMonarchDate(now)}}
	return h, mon, cat, order, txns
}

var rvCategories = []categorizer.Category{{ID: "groc", Name: "Groceries"}, {ID: "elec", Name: "Electronics"}}

func TestReview_Disabled_NoReviewerCalled(t *testing.T) {
	h, mon, _, order, txns := rvSimpleSetup(t, 0.5)
	res, err := h.ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)
	require.NoError(t, err)
	assert.True(t, res.Processed)
	assert.Nil(t, res.Review)
	assert.Equal(t, []string{"t1"}, mon.updateSplits)
}

func TestReview_Approve_WritesProposedSplits(t *testing.T) {
	h, mon, _, order, txns := rvSimpleSetup(t, 0.5)
	h.SetReviewer(func(_ context.Context, req ReviewRequest) (ReviewDecision, error) {
		assert.Equal(t, ReviewKindOrder, req.Kind)
		assert.False(t, req.Consolidating)
		return ReviewDecision{Action: ReviewApprove}, nil
	}, ReviewPolicy{})
	res, err := h.ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)
	require.NoError(t, err)
	assert.True(t, res.Processed)
	require.NotNil(t, res.Review)
	assert.Empty(t, res.Review.Overrides)
	assert.Len(t, mon.lastSplits, 2)
}

func TestReview_Edit_ResplitsWithoutSecondLLMCall(t *testing.T) {
	h, mon, cat, order, txns := rvSimpleSetup(t, 0.5)
	h.SetReviewer(func(_ context.Context, req ReviewRequest) (ReviewDecision, error) {
		edited := append([]categorizer.ItemCategorization(nil), req.Result.Categorizations...)
		edited[1].CategoryID, edited[1].CategoryName = "groc", "Groceries" // Charger -> Groceries
		return ReviewDecision{Action: ReviewApprove, Categorizations: edited, SaveOverrides: true}, nil
	}, ReviewPolicy{})
	res, err := h.ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)
	require.NoError(t, err)

	assert.Equal(t, 1, cat.calls, "edit must not re-call the categorizer")
	assert.True(t, res.Processed)
	assert.Nil(t, res.Splits, "all items now share one category, so no split")
	assert.Equal(t, "groc", res.CategoryID)
	assert.Empty(t, mon.updateSplits)
	assert.Equal(t, []string{"t1"}, mon.updateTxn)
	require.NotNil(t, res.Review)
	assert.True(t, res.Review.SaveOverrides)
	assert.Equal(t, []ItemOverride{{ItemName: "Charger", CategoryID: "groc", CategoryName: "Groceries"}}, res.Review.Overrides)
	assert.Equal(t, []string{"Milk", "Charger"}, res.Review.LLMItems)
}

func TestReview_Skip_WritesNothingAndReleasesTransaction(t *testing.T) {
	h, mon, _, order, txns := rvSimpleSetup(t, 0.5)
	h.SetReviewer(func(context.Context, ReviewRequest) (ReviewDecision, error) {
		return ReviewDecision{Action: ReviewSkip}, nil
	}, ReviewPolicy{})
	used := map[string]bool{}
	res, err := h.ProcessOrder(context.Background(), order, txns, used, rvCategories, nil, false)
	require.NoError(t, err)
	assert.True(t, res.Skipped)
	assert.False(t, res.Processed)
	assert.Equal(t, SkipReasonUser, res.SkipReason)
	assert.True(t, IsUserSkip(res))
	assert.False(t, res.QuitRequested)
	assert.Empty(t, mon.updateTxn)
	assert.Empty(t, mon.updateSplits)
	assert.False(t, used["t1"], "skipped order must release its transaction")
}

func TestReview_Quit_SetsQuitRequested(t *testing.T) {
	h, mon, _, order, txns := rvSimpleSetup(t, 0.5)
	h.SetReviewer(func(context.Context, ReviewRequest) (ReviewDecision, error) {
		return ReviewDecision{Action: ReviewQuit}, nil
	}, ReviewPolicy{})
	res, err := h.ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)
	require.NoError(t, err)
	assert.True(t, res.QuitRequested)
	assert.Equal(t, SkipReasonQuit, res.SkipReason)
	assert.Empty(t, mon.updateSplits)
}

func TestReview_ReviewerError_Propagates(t *testing.T) {
	h, mon, _, order, txns := rvSimpleSetup(t, 0.5)
	h.SetReviewer(func(context.Context, ReviewRequest) (ReviewDecision, error) {
		return ReviewDecision{}, errors.New("boom")
	}, ReviewPolicy{})
	_, err := h.ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)
	assert.ErrorContains(t, err, "boom")
	assert.Empty(t, mon.updateSplits)
}

func TestReview_BadCategorizationCount_Errors(t *testing.T) {
	h, _, _, order, txns := rvSimpleSetup(t, 0.5)
	h.SetReviewer(func(context.Context, ReviewRequest) (ReviewDecision, error) {
		return ReviewDecision{Action: ReviewApprove, Categorizations: []categorizer.ItemCategorization{{}}}, nil
	}, ReviewPolicy{})
	_, err := h.ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)
	assert.ErrorContains(t, err, "expected 2")
}

func TestReview_Policy_ReviewLowOnlyPromptsForLowConfidenceLLM(t *testing.T) {
	for _, tc := range []struct {
		name      string
		conf      float64
		wantPromt bool
	}{
		{"low confidence prompts", 0.5, true},
		{"high confidence silent", 0.95, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, mon, _, order, txns := rvSimpleSetup(t, tc.conf)
			prompted := false
			h.SetReviewer(func(context.Context, ReviewRequest) (ReviewDecision, error) {
				prompted = true
				return ReviewDecision{Action: ReviewApprove}, nil
			}, ReviewPolicy{OnlyLowConfidence: true})
			res, err := h.ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)
			require.NoError(t, err)
			assert.Equal(t, tc.wantPromt, prompted)
			assert.True(t, res.Processed)
			assert.Len(t, mon.updateSplits, 1)
		})
	}
}

func TestReview_Policy_CachedAndRuleItemsAreNotLow(t *testing.T) {
	cats := []categorizer.ItemCategorization{
		{CategoryID: "a", Confidence: 0.1, Source: categorizer.SourceCache},
		{CategoryID: "b", Confidence: 0.1, Source: categorizer.SourceRule},
	}
	assert.False(t, hasLowConfidenceLLMItem(cats, LowConfidenceThreshold))
}

func TestReview_DryRun_NeverWritesAndFlagsRequest(t *testing.T) {
	h, mon, _, order, txns := rvSimpleSetup(t, 0.5)
	var sawDry bool
	h.SetReviewer(func(_ context.Context, req ReviewRequest) (ReviewDecision, error) {
		sawDry = req.DryRun
		return ReviewDecision{Action: ReviewApprove}, nil
	}, ReviewPolicy{})
	res, err := h.ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, true)
	require.NoError(t, err)
	assert.True(t, sawDry)
	assert.True(t, res.Processed)
	assert.Empty(t, mon.updateTxn)
	assert.Empty(t, mon.updateSplits)
}

// --- Walmart multi-delivery: nothing may be consolidated before approval ----

func rvWalmartSetup(conf float64) (*WalmartHandler, *rvMonarch, *rvConsolidator, *rvCategorizer, *walmartTestOrder, []*monarch.Transaction) {
	cat := &rvCategorizer{cats: rvCats(conf)}
	mon := &rvMonarch{}
	con := &rvConsolidator{result: &monarch.Transaction{ID: "merged", Amount: -150}}
	h := NewWalmartHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), con, splitter.NewSplitter(cat), mon, nil)
	now := time.Now()
	order := &walmartTestOrder{
		id: "W1", date: now, total: 150, subtotal: 140, tax: 10,
		charges: []float64{80, 70},
		items: []providers.OrderItem{
			&walmartTestItem{name: "Milk", price: 60, quantity: 1},
			&walmartTestItem{name: "Charger", price: 80, quantity: 1},
		},
	}
	txns := []*monarch.Transaction{
		{ID: "a", Amount: -80, Date: walmartToMonarchDate(now)},
		{ID: "b", Amount: -70, Date: walmartToMonarchDate(now.AddDate(0, 0, 1))},
	}
	return h, mon, con, cat, order, txns
}

func TestReview_WalmartMultiDelivery_SkipNeverConsolidates(t *testing.T) {
	h, mon, con, _, order, txns := rvWalmartSetup(0.5)
	var seen ReviewRequest
	h.SetReviewer(func(_ context.Context, req ReviewRequest) (ReviewDecision, error) {
		seen = req
		return ReviewDecision{Action: ReviewSkip}, nil
	}, ReviewPolicy{})
	used := map[string]bool{}
	res, err := h.ProcessOrder(context.Background(), order, txns, used, rvCategories, nil, false)
	require.NoError(t, err)

	assert.True(t, IsUserSkip(res))
	assert.Equal(t, 0, con.calls, "skip must not consolidate (or delete) any transaction")
	assert.Empty(t, mon.updateSplits)
	assert.Empty(t, used, "every claimed transaction is released")
	assert.True(t, seen.Consolidating)
	assert.Equal(t, 2, seen.TransactionCount)
	assert.InDelta(t, -150.0, seen.Transaction.Amount, 0.001, "preview shows the merged amount")
}

func TestReview_WalmartMultiDelivery_ApproveConsolidatesThenWritesWithoutSecondLLMCall(t *testing.T) {
	h, mon, con, cat, order, txns := rvWalmartSetup(0.5)
	h.SetReviewer(func(_ context.Context, req ReviewRequest) (ReviewDecision, error) {
		edited := append([]categorizer.ItemCategorization(nil), req.Result.Categorizations...)
		edited[0].CategoryID, edited[0].CategoryName = "elec", "Electronics"
		return ReviewDecision{Action: ReviewApprove, Categorizations: edited, SaveOverrides: true}, nil
	}, ReviewPolicy{})
	res, err := h.ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)
	require.NoError(t, err)

	assert.Equal(t, 1, con.calls)
	assert.Equal(t, 1, cat.calls)
	assert.True(t, res.Processed)
	assert.Equal(t, 2, res.MatchedTransactionCount)
	// Both items now Electronics -> single-category update on the merged txn.
	assert.Equal(t, []string{"merged"}, mon.updateTxn)
	assert.Equal(t, "elec", *mon.lastParams.CategoryID)
	require.NotNil(t, res.Review)
	assert.Len(t, res.Review.Overrides, 1)
}

func TestReview_WalmartMultiDelivery_QuitReleasesAndFlags(t *testing.T) {
	h, _, con, _, order, txns := rvWalmartSetup(0.5)
	h.SetReviewer(func(context.Context, ReviewRequest) (ReviewDecision, error) {
		return ReviewDecision{Action: ReviewQuit}, nil
	}, ReviewPolicy{})
	used := map[string]bool{}
	res, err := h.ProcessOrder(context.Background(), order, txns, used, rvCategories, nil, false)
	require.NoError(t, err)
	assert.True(t, res.QuitRequested)
	assert.Equal(t, 0, con.calls)
	assert.Empty(t, used)
}

func TestReview_WalmartRecovery_SkipLeavesOrderResumable(t *testing.T) {
	h, mon, con, _, order, _ := rvWalmartSetup(0.5)
	h.SetReviewer(func(context.Context, ReviewRequest) (ReviewDecision, error) {
		return ReviewDecision{Action: ReviewSkip}, nil
	}, ReviewPolicy{})
	now := time.Now()
	// Primary already carries the consolidated total and the multi-delivery
	// note; an undeleted original is still present: an interrupted consolidation.
	primary := &monarch.Transaction{ID: "a", Amount: -150, Notes: MergeNote(order.charges), Date: walmartToMonarchDate(now)}
	leftover := &monarch.Transaction{ID: "b", Amount: -70, Date: walmartToMonarchDate(now)}
	used := map[string]bool{}
	ctx := WithUnfinishedMerge(context.Background(), UnfinishedMerge{Merged: "a", Undeleted: []string{"b"}, Total: 150}, byID(primary, leftover))
	res, err := h.ProcessOrder(ctx, order, []*monarch.Transaction{primary, leftover}, used, rvCategories, nil, false)
	require.NoError(t, err)
	assert.True(t, IsUserSkip(res))
	assert.Equal(t, 0, con.calls, "skip must not resume consolidation")
	assert.Empty(t, mon.updateSplits)
	assert.Empty(t, used, "all recovery transactions released")
}

func TestReview_WalmartRefundSkip_KeepsMainOrderProcessed(t *testing.T) {
	cat := &rvCategorizer{cats: []categorizer.ItemCategorization{{ItemName: "Milk", CategoryID: "groc", CategoryName: "Groceries", Confidence: 0.5, Source: categorizer.SourceLLM}}}
	mon := &rvMonarch{}
	h := NewWalmartHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), &rvConsolidator{}, splitter.NewSplitter(cat), mon, nil)
	calls := 0
	h.SetReviewer(func(_ context.Context, req ReviewRequest) (ReviewDecision, error) {
		calls++
		if req.Kind == ReviewKindRefund {
			return ReviewDecision{Action: ReviewQuit}, nil
		}
		return ReviewDecision{Action: ReviewApprove}, nil
	}, ReviewPolicy{})
	now := time.Now()
	item := &walmartTestItem{name: "Milk", price: 20, quantity: 1}
	order := &walmartTestOrder{
		id: "W2", date: now, total: 20, subtotal: 20, charges: []float64{20},
		items: []providers.OrderItem{item}, refundCharges: []float64{10}, refundItems: []providers.OrderItem{item},
	}
	txns := []*monarch.Transaction{
		{ID: "buy", Amount: -20, Date: walmartToMonarchDate(now)},
		{ID: "credit", Amount: 10, Date: walmartToMonarchDate(now)},
	}
	used := map[string]bool{}
	res, err := h.ProcessOrder(context.Background(), order, txns, used, rvCategories, nil, false)
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
	assert.True(t, res.Processed, "purchase was approved and written")
	assert.True(t, res.QuitRequested)
	assert.Empty(t, res.Refunds)
	assert.False(t, used["credit"], "skipped refund credit released")
	assert.True(t, used["buy"])
}

// --- Amazon: multi-shipment consolidation deferred until approval ------------

func TestPreviewTransaction(t *testing.T) {
	one := &monarch.Transaction{ID: "x", Amount: -5}
	assert.Same(t, one, previewTransaction([]*monarch.Transaction{one}))

	merged := previewTransaction([]*monarch.Transaction{
		{ID: "a", Amount: -80.004}, {ID: "b", Amount: -70.004}, nil,
	})
	assert.Equal(t, "a", merged.ID)
	assert.InDelta(t, -150.01, merged.Amount, 0.0001)

	refund := previewTransaction([]*monarch.Transaction{{ID: "r1", Amount: 5}, {ID: "r2", Amount: 6}})
	assert.InDelta(t, 11.0, refund.Amount, 0.0001)
}

func TestReview_ContextApprovedCarrier(t *testing.T) {
	assert.Nil(t, approvedFrom(context.Background()))
	ctx := context.Background()
	assert.Equal(t, ctx, withApproved(ctx, nil))
	a := &approvedSplit{}
	assert.Same(t, a, approvedFrom(withApproved(ctx, a)))
}

func TestReview_ReviewSkipError(t *testing.T) {
	err := &reviewSkipError{res: &ProcessResult{SkipReason: SkipReasonUser}}
	assert.Equal(t, SkipReasonUser, err.Error())
}

func rvAmazonSetup(conf float64) (*AmazonHandler, *rvMonarch, *rvConsolidator, *rvCategorizer, *mockAmazonOrder, []*monarch.Transaction) {
	cat := &rvCategorizer{cats: rvCats(conf)}
	mon := &rvMonarch{}
	con := &rvConsolidator{result: &monarch.Transaction{ID: "merged", Amount: -103.27}}
	h := NewAmazonHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), con, splitter.NewSplitter(cat), mon, nil)
	order := &mockAmazonOrder{
		id: "112-1", date: time.Now(), total: 103.27, subtotal: 103.27,
		items: []providers.OrderItem{
			&mockItem{name: "Milk", price: 50},
			&mockItem{name: "Charger", price: 53.27},
		},
		bankCharges: []float64{52.55, 50.72},
	}
	txns := []*monarch.Transaction{
		{ID: "t1", Amount: -52.55, Date: toMonarchDate(time.Now())},
		{ID: "t2", Amount: -50.72, Date: toMonarchDate(time.Now())},
	}
	return h, mon, con, cat, order, txns
}

func TestReview_AmazonMultiShipment_SkipLeavesTransactionsUntouched(t *testing.T) {
	h, mon, con, _, order, txns := rvAmazonSetup(0.5)
	var seen ReviewRequest
	h.SetReviewer(func(_ context.Context, req ReviewRequest) (ReviewDecision, error) {
		seen = req
		return ReviewDecision{Action: ReviewSkip}, nil
	}, ReviewPolicy{})
	used := map[string]bool{}
	res, err := h.ProcessOrder(context.Background(), order, txns, used, rvCategories, nil, false)
	require.NoError(t, err)
	assert.True(t, IsUserSkip(res))
	assert.Equal(t, 0, con.calls, "no partial consolidation left behind")
	assert.Empty(t, mon.updateSplits)
	assert.Empty(t, mon.updateTxn)
	assert.Empty(t, used)
	assert.True(t, seen.Consolidating)
	assert.InDelta(t, -103.27, seen.Transaction.Amount, 0.001)
}

func TestReview_AmazonMultiShipment_ApproveConsolidatesAfterReview(t *testing.T) {
	h, mon, con, cat, order, txns := rvAmazonSetup(0.5)
	h.SetReviewer(func(context.Context, ReviewRequest) (ReviewDecision, error) {
		return ReviewDecision{Action: ReviewApprove}, nil
	}, ReviewPolicy{})
	res, err := h.ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)
	require.NoError(t, err)
	assert.True(t, res.Processed)
	assert.Equal(t, 1, con.calls)
	assert.Equal(t, 1, cat.calls, "approved categorization is reused after consolidation")
	assert.Equal(t, 2, res.MatchedTransactionCount)
	assert.Equal(t, []string{"merged"}, mon.updateSplits)
	total := 0.0
	for _, s := range mon.lastSplits {
		total += s.Amount
	}
	assert.InDelta(t, -103.27, total, 0.001)
}

func TestReview_AmazonSingleCharge_SkipReleasesTransaction(t *testing.T) {
	h, mon, con, _, order, _ := rvAmazonSetup(0.5)
	order.bankCharges = []float64{103.27}
	txns := []*monarch.Transaction{{ID: "only", Amount: -103.27, Date: toMonarchDate(time.Now())}}
	h.SetReviewer(func(context.Context, ReviewRequest) (ReviewDecision, error) {
		return ReviewDecision{Action: ReviewSkip}, nil
	}, ReviewPolicy{})
	used := map[string]bool{}
	res, err := h.ProcessOrder(context.Background(), order, txns, used, rvCategories, nil, false)
	require.NoError(t, err)
	assert.True(t, IsUserSkip(res))
	assert.Equal(t, 0, con.calls)
	assert.Empty(t, mon.updateSplits)
	assert.False(t, used["only"])
}

func TestReview_UnmappedLLMCategoryTriggersReviewLow(t *testing.T) {
	cats := []categorizer.ItemCategorization{
		{ItemName: "Mystery", CategoryID: "", Confidence: 0.95, Source: categorizer.SourceLLM},
	}
	assert.True(t, hasLowConfidenceLLMItem(cats, LowConfidenceThreshold), "empty CategoryID from LLM must trigger -review-low")
}

func TestReview_WalmartSkippedPurchasePlusSkippedRefundReturnsUserSkip(t *testing.T) {
	cat := &rvCategorizer{cats: []categorizer.ItemCategorization{
		{ItemName: "Returned Toy", CategoryID: "elec", CategoryName: "Electronics", Confidence: 0.4, Source: categorizer.SourceLLM},
	}}
	mon := &rvMonarch{}
	h := NewWalmartHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), &rvConsolidator{}, splitter.NewSplitter(cat), mon, nil)
	h.SetReviewer(func(context.Context, ReviewRequest) (ReviewDecision, error) {
		return ReviewDecision{Action: ReviewSkip}, nil
	}, ReviewPolicy{})

	now := time.Now()
	refundItem := &walmartTestItem{name: "Returned Toy", price: 15, quantity: 1}
	order := &walmartTestOrder{
		id: "W-SKIP-BOTH", date: now, total: 80, subtotal: 80, charges: []float64{80},
		items: []providers.OrderItem{
			&walmartTestItem{name: "Milk", price: 65, quantity: 1},
			refundItem,
		},
		refundCharges: []float64{15},
		refundItems:   []providers.OrderItem{refundItem},
	}
	// Only the $15 refund credit is in Monarch (purchase was outside window).
	txns := []*monarch.Transaction{{ID: "ref-1", Amount: 15, Date: walmartToMonarchDate(now)}}
	used := map[string]bool{}
	res, err := h.ProcessOrder(context.Background(), order, txns, used, rvCategories, nil, false)
	require.NoError(t, err)
	assert.True(t, IsUserSkip(res), "skipping the refund when purchase was skipped must be a user skip, not an error")
	assert.Empty(t, used)
}

func TestReview_WalmartRefundOnlySetsRecordedItemsToRefundItemsOnly(t *testing.T) {
	cat := &rvCategorizer{cats: []categorizer.ItemCategorization{
		{ItemName: "Returned Toy", CategoryID: "elec", CategoryName: "Electronics", Confidence: 0.9, Source: categorizer.SourceLLM},
	}}
	mon := &rvMonarch{}
	h := NewWalmartHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), &rvConsolidator{}, splitter.NewSplitter(cat), mon, nil)
	now := time.Now()
	refundItem := &walmartTestItem{name: "Returned Toy", price: 15, quantity: 1}
	order := &walmartTestOrder{
		id: "W-REF-ONLY", date: now, total: 80, subtotal: 80,
		chargesErr: walmartprovider.ErrNoPositiveCharges,
		items: []providers.OrderItem{
			&walmartTestItem{name: "Milk", price: 65, quantity: 1},
			refundItem,
		},
		refundCharges: []float64{15},
		refundItems:   []providers.OrderItem{refundItem},
	}
	txns := []*monarch.Transaction{{ID: "ref-1", Amount: 15, Date: walmartToMonarchDate(now)}}
	res, err := h.ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)
	require.NoError(t, err)
	require.Len(t, res.RecordedItems, 1)
	assert.Equal(t, "Returned Toy", res.RecordedItems[0].GetName())
}

type rvStaticChatClient struct {
	payload string
}

func (c *rvStaticChatClient) CreateChatCompletion(_ context.Context, _ categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
	return &categorizer.ChatCompletionResponse{
		Choices: []categorizer.Choice{{Message: categorizer.Message{Content: c.payload}}},
	}, nil
}

func TestReview_Policy_CachedLowConfidenceLLMStillPrompts(t *testing.T) {
	cache := categorizer.NewMemoryCache()
	chat := &rvStaticChatClient{
		payload: `{"categorizations":[{"item_name":"Mystery Gadget","category_id":"elec","category_name":"Electronics","confidence":0.45}]}`,
	}
	cat := categorizer.NewCategorizerWithBackend(categorizer.NewChatBackendWithProvider(chat, "", "gpt-6-luna"), cache)
	mon := &rvMonarch{}
	h := NewSimpleHandler(matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5}), splitter.NewSplitter(cat), mon, nil)

	now := time.Now()
	makeOrder := func(id string) *simpleTestOrder {
		return &simpleTestOrder{
			id: id, date: now, total: 20, subtotal: 20, providerName: "Amazon",
			items: []providers.OrderItem{&simpleTestItem{name: "Mystery Gadget", price: 20, quantity: 1}},
		}
	}

	// First order caches the 0.45 LLM guess.
	res1, err := h.ProcessOrder(context.Background(), makeOrder("ORD-1"), []*monarch.Transaction{{ID: "tx-1", Amount: -20, Date: simpleToMonarchDate(now)}}, map[string]bool{}, rvCategories, nil, false)
	require.NoError(t, err)
	assert.True(t, res1.Processed)

	// Second order hits cache for the unconfirmed 0.45 LLM guess: OnlyLowConfidence MUST still prompt.
	prompted := false
	h.SetReviewer(func(_ context.Context, _ ReviewRequest) (ReviewDecision, error) {
		prompted = true
		return ReviewDecision{Action: ReviewApprove}, nil
	}, ReviewPolicy{OnlyLowConfidence: true})

	res2, err := h.ProcessOrder(context.Background(), makeOrder("ORD-2"), []*monarch.Transaction{{ID: "tx-2", Amount: -20, Date: simpleToMonarchDate(now)}}, map[string]bool{}, rvCategories, nil, false)
	require.NoError(t, err)
	assert.True(t, res2.Processed)
	assert.True(t, prompted, "repeat purchase of an unconfirmed low-confidence LLM cache hit must trigger review")
}

func TestApplyReviewEdits_ClearsNeedsReviewAndCacheSource(t *testing.T) {
	before := []categorizer.ItemCategorization{
		{
			ItemName:     "Mystery Gadget",
			CategoryID:   "elec",
			CategoryName: "Electronics",
			Confidence:   0.52,
			NeedsReview:  true,
			Source:       categorizer.SourceCache,
			CacheSource:  categorizer.SourceLLM,
		},
	}
	dec := ReviewDecision{
		Action: ReviewApprove,
		Categorizations: []categorizer.ItemCategorization{
			{
				ItemName:     "Mystery Gadget",
				CategoryID:   "home",
				CategoryName: "Home",
				Confidence:   0.52,
				NeedsReview:  true,
				Source:       categorizer.SourceCache,
				CacheSource:  categorizer.SourceLLM,
			},
		},
		SaveOverrides: true,
	}
	normalized, overrides, edited, _ := applyReviewEdits(before, dec)
	require.Len(t, normalized, 1)
	assert.Equal(t, categorizer.SourceUser, normalized[0].Source)
	assert.Equal(t, 1.0, normalized[0].Confidence)
	assert.False(t, normalized[0].NeedsReview, "NeedsReview must be cleared on user edit")
	assert.Empty(t, normalized[0].CacheSource, "CacheSource must be cleared on user edit")
	assert.Equal(t, []string{"Mystery Gadget"}, edited)
	assert.Len(t, overrides, 1)
}

func TestReview_CustomReviewThresholdPropagatesToPolicyAndRequest(t *testing.T) {
	h, _, _, order, txns := rvSimpleSetup(t, 0.55)
	// With default 0.75 threshold, 0.55 prompts; with custom 0.46 threshold, 0.55 is skipped by -review-low.
	prompted := false
	h.SetReviewer(func(_ context.Context, _ ReviewRequest) (ReviewDecision, error) {
		prompted = true
		return ReviewDecision{Action: ReviewApprove}, nil
	}, ReviewPolicy{OnlyLowConfidence: true, ReviewThreshold: 0.46})

	res, err := h.ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, true)
	require.NoError(t, err)
	assert.True(t, res.Processed)
	assert.False(t, prompted, "0.55 >= 0.46 should not prompt under -review-low")

	// When prompted (e.g. 0.40 < 0.46), ReviewRequest carries ReviewThreshold=0.46.
	h2, _, _, order2, txns2 := rvSimpleSetup(t, 0.40)
	var sawThreshold float64
	h2.SetReviewer(func(_ context.Context, req ReviewRequest) (ReviewDecision, error) {
		sawThreshold = req.ReviewThreshold
		return ReviewDecision{Action: ReviewApprove}, nil
	}, ReviewPolicy{OnlyLowConfidence: true, ReviewThreshold: 0.46})
	_, err = h2.ProcessOrder(context.Background(), order2, txns2, map[string]bool{}, rvCategories, nil, true)
	require.NoError(t, err)
	assert.Equal(t, 0.46, sawThreshold)
}

func TestReview_NegativeTotalOrderIsReviewedAsRefund(t *testing.T) {
	h, _, _, order, txns := rvSimpleSetup(t, 0.5)
	order.total, txns[0].Amount = -110, 110
	var kind ReviewKind
	h.SetReviewer(func(_ context.Context, req ReviewRequest) (ReviewDecision, error) {
		kind = req.Kind
		return ReviewDecision{Action: ReviewApprove}, nil
	}, ReviewPolicy{})
	_, err := h.ProcessOrder(context.Background(), order, txns, map[string]bool{}, rvCategories, nil, false)
	require.NoError(t, err)
	assert.Equal(t, ReviewKindRefund, kind)
}
