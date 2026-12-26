package sync

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	walmartprovider "github.com/eshaffer321/itemize/internal/adapters/providers/walmart"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/application/undo"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	walmartclient "github.com/eshaffer321/walmart-client-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failingMonarchTxService embeds integTxService and injects per-transaction
// write errors so end-to-end Orchestrator.Run tests exercise the real
// MonarchAdapter, WalmartHandler, SQLite storage, and undo service.
type failingMonarchTxService struct {
	*integTxService
	updateErrByID       map[string]error
	updateSplitsErrByID map[string]error
}

func (s *failingMonarchTxService) Update(ctx context.Context, id string, params *monarch.UpdateTransactionParams) (*monarch.Transaction, error) {
	if err := s.updateErrByID[id]; err != nil {
		s.calls = append(s.calls, "update_err:"+id)
		return nil, err
	}
	return s.integTxService.Update(ctx, id, params)
}

func (s *failingMonarchTxService) UpdateSplits(ctx context.Context, id string, splits []*monarch.TransactionSplit) error {
	if err := s.updateSplitsErrByID[id]; err != nil {
		s.calls = append(s.calls, "update_splits_err:"+id)
		return err
	}
	return s.integTxService.UpdateSplits(ctx, id, splits)
}

func newTestWalmartOrder(id string, date time.Time, total float64, charges []float64, purchaseItems, refundedItems []walmartclient.OrderItem) *walmartprovider.Order {
	allItems := make([]walmartclient.OrderItem, 0, len(purchaseItems)+len(refundedItems))
	allItems = append(allItems, purchaseItems...)
	allItems = append(allItems, refundedItems...)

	wmOrder := &walmartclient.Order{
		ID:        id,
		OrderDate: date.Format(time.RFC3339),
		PriceDetails: &walmartclient.OrderPriceDetails{
			SubTotal:   &walmartclient.PriceLineItem{Value: total},
			GrandTotal: &walmartclient.PriceLineItem{Value: total},
		},
		Groups: []walmartclient.OrderGroup{{
			Items: allItems,
			Categories: []walmartclient.OrderCategory{{
				Items: refundedItems,
			}},
		}},
	}
	ledger := &walmartclient.OrderLedger{
		OrderID: id,
		PaymentMethods: []walmartclient.PaymentMethodCharges{{
			PaymentType:  "CREDITCARD",
			FinalCharges: charges,
		}},
	}
	return walmartprovider.NewOrder(wmOrder, ledger, reconciliationTestLogger())
}

func walmartFixtureItem(id, name string, price float64, returnID string) walmartclient.OrderItem {
	return walmartclient.OrderItem{
		ID:          id,
		ReturnID:    returnID,
		Quantity:    1,
		ProductInfo: &walmartclient.ProductInfo{Name: name},
		PriceInfo: &walmartclient.ItemPrice{
			LinePrice: &walmartclient.Price{Value: price},
			UnitPrice: &walmartclient.Price{Value: price},
		},
	}
}

func newWalmartRefundSyncEnv(
	t *testing.T,
	orders []providers.Order,
	txns map[string]*monarch.Transaction,
	updateErrByID map[string]error,
	updateSplitsErrByID map[string]error,
	llmResp string,
) (*Orchestrator, *storage.Storage, *failingMonarchTxService, *monarch.Client) {
	t.Helper()
	testenv.Isolate(t)

	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "itemize.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	cats := []*monarch.TransactionCategory{
		{ID: "cat-uncat", Name: "Uncategorized", Group: &monarch.CategoryGroup{Type: "expense"}},
		{ID: "cat-home", Name: "Home", Group: &monarch.CategoryGroup{Type: "expense"}},
		{ID: "cat-groc", Name: "Groceries", Group: &monarch.CategoryGroup{Type: "expense"}},
	}
	baseSvc := &integTxService{
		categories: cats,
		splits:     map[string][]*monarch.TransactionSplit{},
		txns:       txns,
	}
	txSvc := &failingMonarchTxService{
		integTxService:      baseSvc,
		updateErrByID:       updateErrByID,
		updateSplitsErrByID: updateSplitsErrByID,
	}
	mClient := &monarch.Client{
		Transactions: txSvc,
		Tags:         &integTagService{txns: txns, calls: &baseSvc.calls},
	}
	llm := &stubLLMChat{response: llmResp}
	prov := &integProvider{name: "walmart", display: "Walmart", orders: orders}
	orch := NewOrchestrator(prov, &clients.Clients{
		Monarch:     mClient,
		Categorizer: newTestCategorizer(llm, nil, "test-model"),
	}, store, reconciliationTestLogger())
	return orch, store, txSvc, mClient
}

func TestRun_WalmartRefundOnly_WriteAndAuthFailures(t *testing.T) {
	orderDate := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	now := orderDate.AddDate(0, 0, 2)
	llmResp := `{"categorizations":[{"item_name":"Kettle","category_id":"cat-home","category_name":"Home","confidence":0.95}]}`

	t.Run("Monarch write failure reports wrapped error instead of skipped string", func(t *testing.T) {
		writeErr := errors.New("monarch 500 internal error")
		order := newTestWalmartOrder(
			"WM-REF-500",
			orderDate,
			15.00,
			[]float64{-15.00},
			nil,
			[]walmartclient.OrderItem{walmartFixtureItem("i1", "Kettle", 15.00, "ret-1")},
		)
		txns := map[string]*monarch.Transaction{
			"TXN-REF": {
				ID: "TXN-REF", Date: monarch.Date{Time: orderDate}, Amount: 15.00,
				Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
				Merchant: &monarch.Merchant{Name: "Walmart"},
			},
		}
		orch, store, _, _ := newWalmartRefundSyncEnv(t, []providers.Order{order}, txns, map[string]error{"TXN-REF": writeErr}, nil, llmResp)
		orch.now = func() time.Time { return now }

		res, err := orch.Run(context.Background(), Options{LookbackDays: 14})
		require.NoError(t, err)
		assert.Equal(t, 1, res.ErrorCount)
		assert.Equal(t, 0, res.ProcessedCount)
		assert.Equal(t, 0, res.SkippedCount)
		require.Len(t, res.Errors, 1)
		assert.ErrorIs(t, res.Errors[0], writeErr)
		assert.NotContains(t, res.Errors[0].Error(), "skipped:")
		assert.False(t, IsMonarchAuthError(res.Errors[0]))
		require.Len(t, res.OrderReports, 1)
		assert.Equal(t, OutcomeError, res.OrderReports[0].Outcome)
		isProcessed, procErr := store.IsProcessed("WM-REF-500")
		require.NoError(t, procErr)
		assert.False(t, isProcessed)
	})

	t.Run("raw Monarch auth failure on refund write maps to ErrMonarchAuth", func(t *testing.T) {
		// Simulate monarch-go's raw transport error whose message omits "monarch".
		rawAuthErr := errors.New("not authenticated")
		order := newTestWalmartOrder(
			"WM-REF-401",
			orderDate,
			15.00,
			[]float64{-15.00},
			nil,
			[]walmartclient.OrderItem{walmartFixtureItem("i1", "Kettle", 15.00, "ret-1")},
		)
		txns := map[string]*monarch.Transaction{
			"TXN-REF": {
				ID: "TXN-REF", Date: monarch.Date{Time: orderDate}, Amount: 15.00,
				Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
				Merchant: &monarch.Merchant{Name: "Walmart"},
			},
		}
		orch, store, _, _ := newWalmartRefundSyncEnv(t, []providers.Order{order}, txns, map[string]error{"TXN-REF": rawAuthErr}, nil, llmResp)
		orch.now = func() time.Time { return now }

		res, err := orch.Run(context.Background(), Options{LookbackDays: 14})
		require.NoError(t, err)
		assert.Equal(t, 1, res.ErrorCount)
		require.Len(t, res.Errors, 1)
		assert.ErrorIs(t, res.Errors[0], ErrMonarchAuth)
		assert.True(t, IsMonarchAuthError(res.Errors[0]))
		isProcessed, procErr := store.IsProcessed("WM-REF-401")
		require.NoError(t, procErr)
		assert.False(t, isProcessed)
	})
}

func TestRun_WalmartRefundOnly_NotPostedYetSkipsCleanlyAndTracksUnmatched(t *testing.T) {
	orderDate := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	llmResp := `{"categorizations":[{"item_name":"Kettle","category_id":"cat-home","category_name":"Home","confidence":0.95}]}`
	order := newTestWalmartOrder(
		"WM-REF-PENDING",
		orderDate,
		15.00,
		[]float64{-15.00},
		nil,
		[]walmartclient.OrderItem{walmartFixtureItem("i1", "Kettle", 15.00, "ret-1")},
	)

	orch, store, _, _ := newWalmartRefundSyncEnv(t, []providers.Order{order}, map[string]*monarch.Transaction{}, nil, nil, llmResp)

	// 1. Dry-run at 2 days old: pending skip, zero errors, unmatched_orders untouched.
	orch.now = func() time.Time { return orderDate.AddDate(0, 0, 2) }
	dryRes, err := orch.Run(context.Background(), Options{LookbackDays: 14, DryRun: true})
	require.NoError(t, err)
	assert.Equal(t, 0, dryRes.ErrorCount)
	assert.Equal(t, 1, dryRes.SkippedCount)
	assert.Equal(t, 1, dryRes.PendingCount)
	require.Len(t, dryRes.OrderReports, 1)
	assert.Equal(t, OutcomePending, dryRes.OrderReports[0].Outcome)
	dryUnmatched, err := store.GetUnmatchedOrder("WM-REF-PENDING")
	require.NoError(t, err)
	assert.Nil(t, dryUnmatched, "dry-run must not write unmatched_orders")

	// 2. Live run at 2 days old: pending skip, zero errors, queued in unmatched_orders with negative expected amount.
	liveFresh, err := orch.Run(context.Background(), Options{LookbackDays: 14})
	require.NoError(t, err)
	assert.Equal(t, 0, liveFresh.ErrorCount)
	assert.Equal(t, 1, liveFresh.SkippedCount)
	assert.Equal(t, 1, liveFresh.PendingCount)
	require.Len(t, liveFresh.OrderReports, 1)
	assert.Equal(t, OutcomePending, liveFresh.OrderReports[0].Outcome)
	unmatched, err := store.GetUnmatchedOrder("WM-REF-PENDING")
	require.NoError(t, err)
	require.NotNil(t, unmatched)
	assert.Equal(t, storage.UnmatchedStateOpen, unmatched.State)
	assert.InDelta(t, -15.00, unmatched.ExpectedAmount, 0.001)
	rec, err := store.GetRecord("WM-REF-PENDING")
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, "pending", rec.Status)

	// 3. Live run at 8 days old (>5d grace window): escalates to OutcomeUnmatched, still zero errors.
	orch.now = func() time.Time { return orderDate.AddDate(0, 0, 8) }
	liveStale, err := orch.Run(context.Background(), Options{LookbackDays: 14})
	require.NoError(t, err)
	assert.Equal(t, 0, liveStale.ErrorCount)
	assert.Equal(t, 1, liveStale.SkippedCount)
	assert.Equal(t, 1, liveStale.UnmatchedCount)
	require.Len(t, liveStale.OrderReports, 1)
	assert.Equal(t, OutcomeUnmatched, liveStale.OrderReports[0].Outcome)
}

func TestRun_WalmartMixedOrder_PurchaseCommittedWhenRefundFails(t *testing.T) {
	orderDate := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	now := orderDate.AddDate(0, 0, 2)
	llmResp := `{"categorizations":[` +
		`{"item_name":"Blender","category_id":"cat-home","category_name":"Home","confidence":0.95},` +
		`{"item_name":"Kettle","category_id":"cat-home","category_name":"Home","confidence":0.95}]}`

	t.Run("purchase recorded and undoable while refund auth error surfaces on run result", func(t *testing.T) {
		rawAuthErr := errors.New("not authenticated")
		order := newTestWalmartOrder(
			"WM-MIXED-401",
			orderDate,
			50.00,
			[]float64{50.00, -15.00},
			[]walmartclient.OrderItem{walmartFixtureItem("i1", "Blender", 35.00, "")},
			[]walmartclient.OrderItem{walmartFixtureItem("i2", "Kettle", 15.00, "ret-1")},
		)
		txns := map[string]*monarch.Transaction{
			"TXN-PURCH": {
				ID: "TXN-PURCH", Date: monarch.Date{Time: orderDate}, Amount: -50.00,
				Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
				Notes:    "orig-note",
				Merchant: &monarch.Merchant{Name: "Walmart"},
			},
			"TXN-REF": {
				ID: "TXN-REF", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}, Amount: 15.00,
				Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
				Merchant: &monarch.Merchant{Name: "Walmart"},
			},
		}
		orch, store, txSvc, mClient := newWalmartRefundSyncEnv(t, []providers.Order{order}, txns, map[string]error{"TXN-REF": rawAuthErr}, nil, llmResp)
		orch.now = func() time.Time { return now }

		res, err := orch.Run(context.Background(), Options{LookbackDays: 14})
		require.NoError(t, err)
		assert.Equal(t, 1, res.ErrorCount)
		require.Len(t, res.Errors, 1)
		assert.ErrorIs(t, res.Errors[0], ErrMonarchAuth)
		assert.True(t, IsMonarchAuthError(res.Errors[0]))
		require.Len(t, res.OrderReports, 1)
		assert.Equal(t, OutcomeError, res.OrderReports[0].Outcome)
		assert.Equal(t, "TXN-PURCH", res.OrderReports[0].TransactionID)
		require.Len(t, res.OrderReports[0].Splits, 1, "committed purchase categorization must remain visible on partial-error report")
		assert.Equal(t, "Home", res.OrderReports[0].Splits[0].CategoryName)
		assert.Equal(t, 2, res.Sources.LLM, "committed purchase item source counts must not be dropped")

		// Purchase write succeeded and is persisted for dedup and undo.
		assert.Equal(t, "cat-home", txns["TXN-PURCH"].Category.ID)
		isProcessed, procErr := store.IsProcessed("WM-MIXED-401")
		require.NoError(t, procErr)
		assert.True(t, isProcessed)
		rec, err := store.GetRecord("WM-MIXED-401")
		require.NoError(t, err)
		require.NotNil(t, rec)
		assert.Equal(t, "success", rec.Status)
		assert.Equal(t, "TXN-PURCH", rec.TransactionID)

		orderTxns, err := store.GetOrderTransactions("WM-MIXED-401")
		require.NoError(t, err)
		require.Len(t, orderTxns, 1)
		assert.Equal(t, "TXN-PURCH", orderTxns[0].TransactionID)
		assert.Equal(t, "matched", orderTxns[0].Role)

		// Second run without -force must not double-write TXN-PURCH (per-order dedup
		// stays intact; users recover the failed refund via `itemize undo` or `-force`).
		txSvc.calls = nil
		again, err := orch.Run(context.Background(), Options{LookbackDays: 14})
		require.NoError(t, err)
		assert.Equal(t, 0, again.ErrorCount)
		assert.Empty(t, txSvc.calls)

		// Pre-mutation snapshot is intact so `itemize undo` (after re-auth) restores TXN-PURCH cleanly.
		txSvc.updateErrByID = nil
		undoSvc := &undo.Service{Monarch: clients.NewMonarchAdapter(mClient, clients.MonarchAdapterOptions{}), Store: store}
		plan, err := undoSvc.Plan(context.Background(), undo.Options{OrderID: "WM-MIXED-401"})
		require.NoError(t, err)
		applyRes, err := undoSvc.Apply(context.Background(), plan)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, applyRes.TransactionsRestored, 1)
		assert.Equal(t, "cat-uncat", txns["TXN-PURCH"].Category.ID)
		assert.Equal(t, "orig-note", txns["TXN-PURCH"].Notes)
		isProcessed, procErr = store.IsProcessed("WM-MIXED-401")
		require.NoError(t, procErr)
		assert.False(t, isProcessed)
	})

	t.Run("mixed order -dry-run with refund categorization failure never writes Monarch, snapshots, or success record", func(t *testing.T) {
		order := newTestWalmartOrder(
			"WM-MIXED-DRY-ERR",
			orderDate,
			50.00,
			[]float64{50.00, -15.00},
			[]walmartclient.OrderItem{walmartFixtureItem("i1", "Blender", 35.00, "")},
			[]walmartclient.OrderItem{walmartFixtureItem("i2", "Kettle", 15.00, "ret-1")},
		)
		txns := map[string]*monarch.Transaction{
			"TXN-PURCH": {
				ID: "TXN-PURCH", Date: monarch.Date{Time: orderDate}, Amount: -50.00,
				Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
				Merchant: &monarch.Merchant{Name: "Walmart"},
			},
			"TXN-REF": {
				ID: "TXN-REF", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}, Amount: 15.00,
				Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
				Merchant: &monarch.Merchant{Name: "Walmart"},
			},
		}
		// Succeed on first LLM call (purchase), fail on second LLM call (refund).
		llmCalls := 0
		llmErr := errors.New("llm backend unavailable")
		seqLLM := &sequenceLLMChat{fn: func() (string, error) {
			llmCalls++
			if llmCalls == 1 {
				return llmResp, nil
			}
			return "", llmErr
		}}

		testenv.Isolate(t)
		store, err := storage.NewStorage(filepath.Join(t.TempDir(), "itemize_dry.db"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		cats := []*monarch.TransactionCategory{
			{ID: "cat-uncat", Name: "Uncategorized", Group: &monarch.CategoryGroup{Type: "expense"}},
			{ID: "cat-home", Name: "Home", Group: &monarch.CategoryGroup{Type: "expense"}},
		}
		txSvc := &integTxService{categories: cats, splits: map[string][]*monarch.TransactionSplit{}, txns: txns}
		orch := NewOrchestrator(
			&integProvider{name: "walmart", display: "Walmart", orders: []providers.Order{order}},
			&clients.Clients{
				Monarch:     &monarch.Client{Transactions: txSvc},
				Categorizer: newTestCategorizer(seqLLM, nil, "test-model"),
			},
			store,
			reconciliationTestLogger(),
		)
		orch.now = func() time.Time { return now }

		res, err := orch.Run(context.Background(), Options{LookbackDays: 14, DryRun: true})
		require.NoError(t, err)
		assert.Equal(t, 1, res.ErrorCount)
		require.Len(t, res.Errors, 1)
		assert.ErrorIs(t, res.Errors[0], llmErr)
		assert.Empty(t, txSvc.calls, "dry-run must never write to Monarch")
		isProcessed, procErr := store.IsProcessed("WM-MIXED-DRY-ERR")
		require.NoError(t, procErr)
		assert.False(t, isProcessed, "dry-run must never mark order success")
		snaps, err := store.GetTransactionSnapshots("WM-MIXED-DRY-ERR")
		require.NoError(t, err)
		assert.Empty(t, snaps, "dry-run must never record snapshots")
		unmatched, err := store.GetUnmatchedOrder("WM-MIXED-DRY-ERR")
		require.NoError(t, err)
		assert.Nil(t, unmatched, "dry-run must never write unmatched_orders")
	})

	t.Run("purchase succeeds and refund credit not posted yet finishes with zero errors", func(t *testing.T) {
		order := newTestWalmartOrder(
			"WM-MIXED-WAIT",
			orderDate,
			50.00,
			[]float64{50.00, -15.00},
			[]walmartclient.OrderItem{walmartFixtureItem("i1", "Blender", 35.00, "")},
			[]walmartclient.OrderItem{walmartFixtureItem("i2", "Kettle", 15.00, "ret-1")},
		)
		txns := map[string]*monarch.Transaction{
			"TXN-PURCH": {
				ID: "TXN-PURCH", Date: monarch.Date{Time: orderDate}, Amount: -50.00,
				Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
				Merchant: &monarch.Merchant{Name: "Walmart"},
			},
		}
		orch, store, _, _ := newWalmartRefundSyncEnv(t, []providers.Order{order}, txns, nil, nil, llmResp)
		orch.now = func() time.Time { return now }

		res, err := orch.Run(context.Background(), Options{LookbackDays: 14})
		require.NoError(t, err)
		assert.Equal(t, 0, res.ErrorCount)
		assert.Equal(t, 1, res.ProcessedCount)
		require.Len(t, res.OrderReports, 1)
		assert.Equal(t, OutcomeProcessed, res.OrderReports[0].Outcome)
		isProcessed, procErr := store.IsProcessed("WM-MIXED-WAIT")
		require.NoError(t, procErr)
		assert.True(t, isProcessed)
	})

	t.Run("purchase unmatched and refund write fails reports error instead of hiding behind purchase skip", func(t *testing.T) {
		rawAuthErr := errors.New("not authenticated")
		order := newTestWalmartOrder(
			"WM-MIXED-UNMATCHED-401",
			orderDate,
			50.00,
			[]float64{50.00, -15.00},
			[]walmartclient.OrderItem{walmartFixtureItem("i1", "Blender", 35.00, "")},
			[]walmartclient.OrderItem{walmartFixtureItem("i2", "Kettle", 15.00, "ret-1")},
		)
		txns := map[string]*monarch.Transaction{
			"TXN-REF": {
				ID: "TXN-REF", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}, Amount: 15.00,
				Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
				Merchant: &monarch.Merchant{Name: "Walmart"},
			},
		}
		orch, store, _, _ := newWalmartRefundSyncEnv(t, []providers.Order{order}, txns, map[string]error{"TXN-REF": rawAuthErr}, nil, llmResp)
		orch.now = func() time.Time { return now }

		res, err := orch.Run(context.Background(), Options{LookbackDays: 14})
		require.NoError(t, err)
		assert.Equal(t, 1, res.ErrorCount)
		assert.Equal(t, 0, res.SkippedCount)
		require.Len(t, res.Errors, 1)
		assert.ErrorIs(t, res.Errors[0], ErrMonarchAuth)
		isProcessed, procErr := store.IsProcessed("WM-MIXED-UNMATCHED-401")
		require.NoError(t, procErr)
		assert.False(t, isProcessed)
	})
}

func TestRun_WalmartUnmatchedRefund_DoesNotContestSameAmountPurchase(t *testing.T) {
	orderDate := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	now := orderDate.AddDate(0, 0, 2)
	llmResp := `{"categorizations":[{"item_name":"Kettle","category_id":"cat-home","category_name":"Home","confidence":0.95}]}`

	refundOrder := newTestWalmartOrder(
		"WM-REF-UNMATCHED",
		orderDate,
		15.00,
		[]float64{-15.00},
		nil,
		[]walmartclient.OrderItem{walmartFixtureItem("i1", "Kettle", 15.00, "ret-1")},
	)
	purchaseOrder := newTestWalmartOrder(
		"WM-PURCH-PENDING",
		orderDate,
		15.00,
		[]float64{15.00},
		[]walmartclient.OrderItem{walmartFixtureItem("i2", "Kettle", 15.00, "")},
		nil,
	)

	txns := map[string]*monarch.Transaction{
		"TXN-PEND": {
			ID: "TXN-PEND", Date: monarch.Date{Time: orderDate}, Amount: -15.00, Pending: true,
			Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
			Merchant: &monarch.Merchant{Name: "Walmart"},
		},
	}
	orch, store, txSvc, _ := newWalmartRefundSyncEnv(t, []providers.Order{refundOrder, purchaseOrder}, txns, nil, nil, llmResp)
	orch.now = func() time.Time { return now }

	// Run 1: WM-REF-UNMATCHED is persisted to unmatched_orders with OrderTotal=+15, ExpectedAmount=-15;
	// WM-PURCH-PENDING syncs provisionally onto TXN-PEND (-15).
	res1, err := orch.Run(context.Background(), Options{LookbackDays: 14})
	require.NoError(t, err)
	assert.Equal(t, 0, res1.ErrorCount)
	assert.Equal(t, 1, res1.ProcessedCount)
	assert.Equal(t, 1, res1.PendingCount)
	unmatched, err := store.GetUnmatchedOrder("WM-REF-UNMATCHED")
	require.NoError(t, err)
	require.NotNil(t, unmatched)
	assert.InDelta(t, 15.00, unmatched.OrderTotal, 0.001)
	assert.InDelta(t, -15.00, unmatched.ExpectedAmount, 0.001)

	// Run 2: TXN-PEND vanishes and posts as TXN-POSTED (-15, notes cleared by bank feed).
	// Only WM-PURCH-PENDING is fetched (so WM-REF-UNMATCHED is loaded from unmatched_orders).
	// The unmatched refund must NOT contest the negative purchase debit.
	delete(txSvc.txns, "TXN-PEND")
	txSvc.txns["TXN-POSTED"] = &monarch.Transaction{
		ID: "TXN-POSTED", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}, Amount: -15.00, Pending: false,
		Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
		Merchant: &monarch.Merchant{Name: "Walmart"},
	}
	orch.provider.(*integProvider).orders = []providers.Order{purchaseOrder}

	res2, err := orch.Run(context.Background(), Options{LookbackDays: 14})
	require.NoError(t, err)
	assert.Equal(t, 0, res2.ErrorCount)
	require.Len(t, res2.OrderReports, 1)
	assert.Equal(t, OutcomeReconciled, res2.OrderReports[0].Outcome, "unmatched refund must not falsely contest a same-amount purchase debit")
	assert.Equal(t, "TXN-POSTED", res2.OrderReports[0].TransactionID)
	assert.Equal(t, "cat-home", txSvc.txns["TXN-POSTED"].Category.ID)
}

func TestRun_WalmartMixedOrder_ForceRematchAndClaimsOnRefundFailure(t *testing.T) {
	orderDate := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	now := orderDate.AddDate(0, 0, 2)
	llmResp := `{"categorizations":[` +
		`{"item_name":"Blender","category_id":"cat-home","category_name":"Home","confidence":0.95},` +
		`{"item_name":"Kettle","category_id":"cat-home","category_name":"Home","confidence":0.95}]}`

	order := newTestWalmartOrder(
		"WM-FORCE-PARTIAL",
		orderDate,
		50.00,
		[]float64{50.00, -15.00},
		[]walmartclient.OrderItem{walmartFixtureItem("i1", "Blender", 35.00, "")},
		[]walmartclient.OrderItem{walmartFixtureItem("i2", "Kettle", 15.00, "ret-1")},
	)

	// Initial run syncs purchase onto TXN-OLD (2 days after orderDate); refund has not posted yet.
	txns := map[string]*monarch.Transaction{
		"TXN-OLD": {
			ID: "TXN-OLD", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 2)}, Amount: -50.00,
			Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
			Merchant: &monarch.Merchant{Name: "Walmart"},
		},
	}
	orch, store, txSvc, _ := newWalmartRefundSyncEnv(t, []providers.Order{order}, txns, nil, nil, llmResp)
	orch.now = func() time.Time { return now }

	firstRes, err := orch.Run(context.Background(), Options{LookbackDays: 14})
	require.NoError(t, err)
	assert.Equal(t, 0, firstRes.ErrorCount)
	assert.Equal(t, 1, firstRes.ProcessedCount)

	// Force run: TXN-NEW (same day as order -> strictly closer match than TXN-OLD) appears,
	// and TXN-REF appears with a failing Monarch write.
	writeErr := errors.New("monarch 500 refund write")
	txSvc.txns["TXN-NEW"] = &monarch.Transaction{
		ID: "TXN-NEW", Date: monarch.Date{Time: orderDate}, Amount: -50.00,
		Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
		Merchant: &monarch.Merchant{Name: "Walmart"},
	}
	txSvc.txns["TXN-REF"] = &monarch.Transaction{
		ID: "TXN-REF", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}, Amount: 15.00,
		Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
		Merchant: &monarch.Merchant{Name: "Walmart"},
	}
	txSvc.updateErrByID = map[string]error{"TXN-REF": writeErr}

	claims := NewTransactionClaims()
	forceRes, err := orch.Run(context.Background(), Options{LookbackDays: 14, Force: true, Claims: claims})
	require.NoError(t, err)
	assert.Equal(t, 1, forceRes.ErrorCount)
	require.Len(t, forceRes.Errors, 1)
	assert.ErrorIs(t, forceRes.Errors[0], writeErr)

	// SQLite persisted the rematched purchase TXN-NEW.
	rec, err := store.GetRecord("WM-FORCE-PARTIAL")
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, "success", rec.Status)
	assert.Equal(t, "TXN-NEW", rec.TransactionID)

	// TransactionClaims settled the rematch despite the refund error:
	// TXN-OLD is released (fails if orchestrator drops rematched when err != nil),
	// TXN-NEW is owned, and claims.processed marks the order settled.
	assert.False(t, claims.owners["TXN-OLD"]["WM-FORCE-PARTIAL"], "rematched purchase must release old transaction claim even when refund fails")
	assert.True(t, claims.owners["TXN-NEW"]["WM-FORCE-PARTIAL"])
	assert.True(t, claims.processed["WM-FORCE-PARTIAL"], "processed purchase must mark claims.processed true even when refund fails")

	// Verify claims.processed keeps an inferred main-transaction resolution settled across
	// a subsequent resolveRecords call sharing the same TransactionClaims (claims.go:528):
	// if claims.processed were false, resolveRecords would drop ownership of TXN-NEW when
	// TXN-GONE is re-resolved against an empty transaction slice.
	goneRec := *rec
	goneRec.TransactionID = "TXN-GONE"
	claims.claim("WM-FORCE-PARTIAL", "TXN-GONE")
	claims.resolved[recordedKey{orderID: "WM-FORCE-PARTIAL", transactionID: "TXN-GONE"}] = resolution{
		state:       resolutionFound,
		transaction: txSvc.txns["TXN-NEW"],
		inferred:    true,
	}
	require.NoError(t, orch.resolveRecords(context.Background(), claims, []*storage.ProcessingRecord{&goneRec}, nil, false))
	assert.True(t, claims.owners["TXN-NEW"]["WM-FORCE-PARTIAL"], "inferred resolution must stay settled when claims.processed is true")
}

func TestRun_WalmartMixedOrder_UnpostedPurchaseWithPostedRefund_TwoRuns(t *testing.T) {
	orderDate := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	now := orderDate.AddDate(0, 0, 2)
	llmResp := `{"categorizations":[` +
		`{"item_name":"Blender","category_id":"cat-home","category_name":"Home","confidence":0.95},` +
		`{"item_name":"Kettle","category_id":"cat-home","category_name":"Home","confidence":0.95}]}`

	cases := []struct {
		name           string
		orderID        string
		charges        []float64
		run1Txns       map[string]*monarch.Transaction
		postRun2Txns   map[string]*monarch.Transaction
		wantPurchaseID string
	}{
		{
			name:    "single unposted purchase then posted",
			orderID: "WM-MIXED-C2-SINGLE",
			charges: []float64{50.00, -15.00},
			run1Txns: map[string]*monarch.Transaction{
				"TXN-REF": {
					ID: "TXN-REF", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}, Amount: 15.00,
					Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
					Merchant: &monarch.Merchant{Name: "Walmart"},
				},
			},
			postRun2Txns: map[string]*monarch.Transaction{
				"TXN-PURCH": {
					ID: "TXN-PURCH", Date: monarch.Date{Time: orderDate}, Amount: -50.00,
					Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
					Merchant: &monarch.Merchant{Name: "Walmart"},
				},
			},
			wantPurchaseID: "TXN-PURCH",
		},
		{
			name:    "partial multi-delivery charges then remaining charge posts",
			orderID: "WM-MIXED-C2-PARTIAL",
			charges: []float64{30.00, 20.00, -15.00},
			run1Txns: map[string]*monarch.Transaction{
				"TXN-PART-1": {
					ID: "TXN-PART-1", Date: monarch.Date{Time: orderDate}, Amount: -30.00,
					Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
					Merchant: &monarch.Merchant{Name: "Walmart"},
				},
				"TXN-REF": {
					ID: "TXN-REF", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}, Amount: 15.00,
					Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
					Merchant: &monarch.Merchant{Name: "Walmart"},
				},
			},
			postRun2Txns: map[string]*monarch.Transaction{
				"TXN-PART-2": {
					ID: "TXN-PART-2", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}, Amount: -20.00,
					Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
					Merchant: &monarch.Merchant{Name: "Walmart"},
				},
			},
			wantPurchaseID: "TXN-PART-1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			order := newTestWalmartOrder(
				tc.orderID,
				orderDate,
				50.00,
				tc.charges,
				[]walmartclient.OrderItem{walmartFixtureItem("i1", "Blender", 35.00, "")},
				[]walmartclient.OrderItem{walmartFixtureItem("i2", "Kettle", 15.00, "ret-1")},
			)
			orch, store, txSvc, _ := newWalmartRefundSyncEnv(t, []providers.Order{order}, tc.run1Txns, nil, nil, llmResp)
			orch.now = func() time.Time { return now }

			// Run 1: only refund (and optionally partial purchase charge) is posted.
			res1, err := orch.Run(context.Background(), Options{LookbackDays: 14})
			require.NoError(t, err)
			assert.Equal(t, 0, res1.ErrorCount)
			assert.Equal(t, 0, res1.ProcessedCount)
			assert.Equal(t, 1, res1.SkippedCount)
			isProcessed1, err := store.IsProcessed(tc.orderID)
			require.NoError(t, err)
			assert.False(t, isProcessed1, "parent order must NOT be finalized before purchase posts")

			rec1, err := store.GetRecord(tc.orderID)
			require.NoError(t, err)
			require.NotNil(t, rec1)
			assert.Equal(t, "pending", rec1.Status)

			unmatched1, err := store.GetUnmatchedOrder(tc.orderID)
			require.NoError(t, err)
			require.NotNil(t, unmatched1)
			assert.Equal(t, storage.UnmatchedStateOpen, unmatched1.State)

			assert.Equal(t, "cat-home", txSvc.txns["TXN-REF"].Category.ID)
			refUpdatesRun1 := 0
			for _, call := range txSvc.calls {
				if call == "update:TXN-REF" {
					refUpdatesRun1++
				}
			}
			assert.Equal(t, 1, refUpdatesRun1)

			// Run 2: remaining purchase charge(s) post; an unrelated same-amount refund order also runs first.
			otherRefund := newTestWalmartOrder(
				tc.orderID+"-OTHER-REF",
				orderDate.AddDate(0, 0, 1),
				15.00,
				[]float64{-15.00},
				nil,
				[]walmartclient.OrderItem{walmartFixtureItem("i9", "Kettle", 15.00, "ret-9")},
			)
			for id, txn := range tc.postRun2Txns {
				txSvc.txns[id] = txn
			}
			orch.provider.(*integProvider).orders = []providers.Order{otherRefund, order}
			txSvc.calls = nil

			res2, err := orch.Run(context.Background(), Options{LookbackDays: 14})
			require.NoError(t, err)
			assert.Equal(t, 0, res2.ErrorCount)
			assert.Equal(t, 1, res2.ProcessedCount)
			isProcessed2, err := store.IsProcessed(tc.orderID)
			require.NoError(t, err)
			assert.True(t, isProcessed2)
			otherProcessed, err := store.IsProcessed(otherRefund.GetID())
			require.NoError(t, err)
			assert.False(t, otherProcessed, "other order must not steal the already-claimed refund")

			for _, call := range txSvc.calls {
				assert.NotEqual(t, "update:TXN-REF", call, "already-processed refund must not be written a second time")
			}
			assert.Equal(t, "cat-home", txSvc.txns[tc.wantPurchaseID].Category.ID)

			unmatched2, err := store.GetUnmatchedOrder(tc.orderID)
			require.NoError(t, err)
			require.NotNil(t, unmatched2)
			assert.Equal(t, storage.UnmatchedStateResolved, unmatched2.State)

			orderTxns, err := store.GetOrderTransactions(tc.orderID)
			require.NoError(t, err)
			gotRoles := map[string]string{}
			for _, ot := range orderTxns {
				if ot.SupersededAt == "" {
					gotRoles[ot.TransactionID] = ot.Role
				}
			}
			assert.Equal(t, "matched", gotRoles[tc.wantPurchaseID])
			assert.Equal(t, storage.OrderTransactionRoleRefund, gotRoles["TXN-REF"])
		})
	}
}

func TestRun_WalmartMixedOrder_ForceWithUnmatchedPurchasePreservesMatchedClaim(t *testing.T) {
	orderDate := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	now := orderDate.AddDate(0, 0, 2)
	llmResp := `{"categorizations":[` +
		`{"item_name":"Blender","category_id":"cat-home","category_name":"Home","confidence":0.95},` +
		`{"item_name":"Kettle","category_id":"cat-home","category_name":"Home","confidence":0.95}]}`

	order := newTestWalmartOrder(
		"WM-FORCE-KEEP-MATCHED",
		orderDate,
		50.00,
		[]float64{50.00, -15.00},
		[]walmartclient.OrderItem{walmartFixtureItem("i1", "Blender", 35.00, "")},
		[]walmartclient.OrderItem{walmartFixtureItem("i2", "Kettle", 15.00, "ret-1")},
	)
	txns := map[string]*monarch.Transaction{
		"TXN-PURCH": {
			ID: "TXN-PURCH", Date: monarch.Date{Time: orderDate}, Amount: -50.00,
			Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
			Merchant: &monarch.Merchant{Name: "Walmart"},
		},
	}
	orch, store, txSvc, _ := newWalmartRefundSyncEnv(t, []providers.Order{order}, txns, nil, nil, llmResp)
	orch.now = func() time.Time { return now }

	// Run 1 syncs purchase normally (refund not yet posted).
	claims := NewTransactionClaims()
	res1, err := orch.Run(context.Background(), Options{LookbackDays: 14, Claims: claims})
	require.NoError(t, err)
	assert.Equal(t, 0, res1.ErrorCount)
	assert.Equal(t, 1, res1.ProcessedCount)

	// Run 2 runs with -force while TXN-PURCH is absent from fetched transactions
	// and TXN-REF is visible. The active matched claim must not be superseded.
	delete(txSvc.txns, "TXN-PURCH")
	txSvc.txns["TXN-REF"] = &monarch.Transaction{
		ID: "TXN-REF", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}, Amount: 15.00,
		Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
		Merchant: &monarch.Merchant{Name: "Walmart"},
	}

	res2, err := orch.Run(context.Background(), Options{LookbackDays: 14, Force: true, Claims: claims})
	require.NoError(t, err)
	assert.Equal(t, 0, res2.ErrorCount)

	rec, err := store.GetRecord("WM-FORCE-KEEP-MATCHED")
	require.NoError(t, err)
	require.NotNil(t, rec)
	assert.Equal(t, "success", rec.Status)
	assert.Equal(t, "TXN-PURCH", rec.TransactionID)

	orderTxns, err := store.GetOrderTransactions("WM-FORCE-KEEP-MATCHED")
	require.NoError(t, err)
	activeRoles := map[string]string{}
	for _, ot := range orderTxns {
		if ot.SupersededAt == "" {
			activeRoles[ot.TransactionID] = ot.Role
		}
	}
	assert.Equal(t, "matched", activeRoles["TXN-PURCH"], "active matched association must not be superseded")
	assert.Equal(t, storage.OrderTransactionRoleRefund, activeRoles["TXN-REF"])
	assert.True(t, claims.refunds["WM-FORCE-KEEP-MATCHED"]["TXN-REF"], "shared TransactionClaims.refunds must match persisted refund row")
	assert.True(t, claims.owners["TXN-REF"]["WM-FORCE-KEEP-MATCHED"])
	assert.True(t, claims.owners["TXN-PURCH"]["WM-FORCE-KEEP-MATCHED"])

	unmatched, err := store.GetUnmatchedOrder("WM-FORCE-KEEP-MATCHED")
	require.NoError(t, err)
	assert.Nil(t, unmatched, "already-synced order must not be recorded as unmatched on -force when purchase is outside fetched window")
	attempts, err := store.GetAttemptsByOrderID("WM-FORCE-KEEP-MATCHED")
	require.NoError(t, err)
	for _, attempt := range attempts {
		assert.NotEqual(t, "pending", attempt.Status, "already-synced order must not append a pending attempt")
	}
}

func TestRun_WalmartMixedOrder_PendingRefundWaitsUntilPosted_TwoRuns(t *testing.T) {
	orderDate := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	now := orderDate.AddDate(0, 0, 2)
	llmResp := `{"categorizations":[` +
		`{"item_name":"Blender","category_id":"cat-home","category_name":"Home","confidence":0.95},` +
		`{"item_name":"Kettle","category_id":"cat-home","category_name":"Home","confidence":0.95}]}`

	order := newTestWalmartOrder(
		"WM-MIXED-PEND-REF",
		orderDate,
		50.00,
		[]float64{50.00, -15.00},
		[]walmartclient.OrderItem{walmartFixtureItem("i1", "Blender", 35.00, "")},
		[]walmartclient.OrderItem{walmartFixtureItem("i2", "Kettle", 15.00, "ret-1")},
	)
	txns := map[string]*monarch.Transaction{
		"TXN-REF-PEND": {
			ID: "TXN-REF-PEND", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}, Amount: 15.00, Pending: true,
			Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
			Merchant: &monarch.Merchant{Name: "Walmart"},
		},
	}
	orch, store, txSvc, mClient := newWalmartRefundSyncEnv(t, []providers.Order{order}, txns, nil, nil, llmResp)
	orch.now = func() time.Time { return now }

	// Run 1: purchase unposted and refund credit is still Pending.
	res1, err := orch.Run(context.Background(), Options{LookbackDays: 14})
	require.NoError(t, err)
	assert.Equal(t, 0, res1.ErrorCount)
	assert.Equal(t, 0, res1.ProcessedCount)
	assert.Equal(t, 1, res1.SkippedCount)
	assert.Empty(t, txSvc.calls, "pending refund must not be written while purchase is unmatched")
	isProcessed1, err := store.IsProcessed("WM-MIXED-PEND-REF")
	require.NoError(t, err)
	assert.False(t, isProcessed1)

	orderTxns1, err := store.GetOrderTransactions("WM-MIXED-PEND-REF")
	require.NoError(t, err)
	assert.Empty(t, orderTxns1, "pending refund must not be claimed before it posts")

	snaps1, err := store.GetTransactionSnapshots("WM-MIXED-PEND-REF")
	require.NoError(t, err)
	assert.Empty(t, snaps1)

	// Run 2: TXN-REF-PEND vanishes and posts as TXN-REF-POSTED, and TXN-PURCH posts.
	delete(txSvc.txns, "TXN-REF-PEND")
	txSvc.txns["TXN-REF-POSTED"] = &monarch.Transaction{
		ID: "TXN-REF-POSTED", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 2)}, Amount: 15.00, Pending: false,
		Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
		Merchant: &monarch.Merchant{Name: "Walmart"},
	}
	txSvc.txns["TXN-PURCH"] = &monarch.Transaction{
		ID: "TXN-PURCH", Date: monarch.Date{Time: orderDate}, Amount: -50.00, Pending: false,
		Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
		Merchant: &monarch.Merchant{Name: "Walmart"},
	}
	txSvc.calls = nil

	res2, err := orch.Run(context.Background(), Options{LookbackDays: 14})
	require.NoError(t, err)
	assert.Equal(t, 0, res2.ErrorCount)
	assert.Equal(t, 1, res2.ProcessedCount)
	isProcessed2, err := store.IsProcessed("WM-MIXED-PEND-REF")
	require.NoError(t, err)
	assert.True(t, isProcessed2)
	assert.Equal(t, "cat-home", txSvc.txns["TXN-PURCH"].Category.ID)
	assert.Equal(t, "cat-home", txSvc.txns["TXN-REF-POSTED"].Category.ID)

	// Undo restores BOTH posted transactions cleanly using pre-mutation snapshots.
	undoSvc := &undo.Service{Monarch: clients.NewMonarchAdapter(mClient, clients.MonarchAdapterOptions{}), Store: store}
	plan, err := undoSvc.Plan(context.Background(), undo.Options{OrderID: "WM-MIXED-PEND-REF"})
	require.NoError(t, err)
	applyRes, err := undoSvc.Apply(context.Background(), plan)
	require.NoError(t, err)
	assert.Equal(t, 2, applyRes.TransactionsRestored)
	assert.Equal(t, "cat-uncat", txSvc.txns["TXN-PURCH"].Category.ID)
	assert.Equal(t, "cat-uncat", txSvc.txns["TXN-REF-POSTED"].Category.ID)
}

func TestRun_WalmartMixedOrder_PendingRefundClaimRemainsExpectedAndRival(t *testing.T) {
	orderDate := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	now := orderDate.AddDate(0, 0, 2)
	llmResp := `{"categorizations":[` +
		`{"item_name":"Blender","category_id":"cat-home","category_name":"Home","confidence":0.95},` +
		`{"item_name":"Kettle","category_id":"cat-home","category_name":"Home","confidence":0.95}]}`

	oldOrder := newTestWalmartOrder(
		"WM-OLD-SYNCED",
		orderDate,
		50.00,
		[]float64{50.00},
		[]walmartclient.OrderItem{walmartFixtureItem("i1", "Blender", 50.00, "")},
		nil,
	)
	pendingMixed := newTestWalmartOrder(
		"WM-MIXED-PEND",
		orderDate.AddDate(0, 0, 1),
		50.00,
		[]float64{50.00, -15.00},
		[]walmartclient.OrderItem{walmartFixtureItem("i2", "Blender", 35.00, "")},
		[]walmartclient.OrderItem{walmartFixtureItem("i3", "Kettle", 15.00, "ret-1")},
	)

	txns := map[string]*monarch.Transaction{
		"TXN-OLD-PEND": {
			ID: "TXN-OLD-PEND", Date: monarch.Date{Time: orderDate}, Amount: -50.00, Pending: true,
			Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
			Merchant: &monarch.Merchant{Name: "Walmart"},
		},
		"TXN-REF": {
			ID: "TXN-REF", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}, Amount: 15.00, Pending: false,
			Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
			Merchant: &monarch.Merchant{Name: "Walmart"},
		},
	}
	orch, store, txSvc, _ := newWalmartRefundSyncEnv(t, []providers.Order{oldOrder, pendingMixed}, txns, nil, nil, llmResp)
	orch.now = func() time.Time { return now }

	// Run 1: WM-OLD-SYNCED syncs provisionally onto TXN-OLD-PEND (-50);
	// WM-MIXED-PEND writes posted TXN-REF (+15) and remains status='pending'.
	res1, err := orch.Run(context.Background(), Options{LookbackDays: 14})
	require.NoError(t, err)
	assert.Equal(t, 0, res1.ErrorCount)
	assert.Equal(t, 1, res1.ProcessedCount)
	recMixed, err := store.GetRecord("WM-MIXED-PEND")
	require.NoError(t, err)
	require.NotNil(t, recMixed)
	assert.Equal(t, "pending", recMixed.Status)

	// Run 2 (fresh TransactionClaims loaded from SQLite): TXN-OLD-PEND disappears
	// and a posted -50 transaction appears on WM-MIXED-PEND's date.
	// WM-MIXED-PEND's refund claim must NOT make expectedCharges/rivalFor treat it as synced.
	delete(txSvc.txns, "TXN-OLD-PEND")
	posted := &monarch.Transaction{
		ID: "TXN-POSTED", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}, Amount: -50.00, Pending: false,
		Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
		Merchant: &monarch.Merchant{Name: "Walmart"},
	}
	txSvc.txns["TXN-POSTED"] = posted
	txList := []*monarch.Transaction{posted, txSvc.txns["TXN-REF"]}

	claims := NewTransactionClaims()
	claims, err = orch.prepareClaims(context.Background(), []providers.Order{oldOrder, pendingMixed}, txList, Options{LookbackDays: 14, Claims: claims})
	require.NoError(t, err)

	var foundPurchase bool
	for _, e := range claims.expectedCharges() {
		if e.orderID == "WM-MIXED-PEND" && e.fits(posted) {
			foundPurchase = true
		}
	}
	assert.True(t, foundPurchase, "pending mixed order's unmatched purchase charge must stay in expectedCharges()")

	oldRec, err := store.GetRecord("WM-OLD-SYNCED")
	require.NoError(t, err)
	require.NotNil(t, oldRec)
	assert.Equal(t, "WM-MIXED-PEND", claims.rivalFor(recordedTransaction{record: oldRec, orderDate: oldRec.OrderDate}, posted, txList))
	assert.Equal(t, resolutionContested, claims.resolved[recordedKey{orderID: "WM-OLD-SYNCED", transactionID: "TXN-OLD-PEND"}].state)
}

func TestRun_WalmartMixedOrder_ClaimedRefundDoesNotContestOtherProvisionalRefund(t *testing.T) {
	orderDate := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	now := orderDate.AddDate(0, 0, 2)
	llmResp := `{"categorizations":[` +
		`{"item_name":"Blender","category_id":"cat-home","category_name":"Home","confidence":0.95},` +
		`{"item_name":"Kettle","category_id":"cat-home","category_name":"Home","confidence":0.95}]}`

	otherRefund := newTestWalmartOrder(
		"WM-OTHER-PROV-REF",
		orderDate,
		15.00,
		[]float64{-15.00},
		nil,
		[]walmartclient.OrderItem{walmartFixtureItem("i1", "Kettle", 15.00, "ret-other")},
	)
	pendingMixed := newTestWalmartOrder(
		"WM-MIXED-CLAIMED-REF",
		orderDate.AddDate(0, 0, 1),
		50.00,
		[]float64{50.00, -15.00},
		[]walmartclient.OrderItem{walmartFixtureItem("i2", "Blender", 35.00, "")},
		[]walmartclient.OrderItem{walmartFixtureItem("i3", "Kettle", 15.00, "ret-mixed")},
	)

	txns := map[string]*monarch.Transaction{
		"TXN-OTHER-PEND": {
			ID: "TXN-OTHER-PEND", Date: monarch.Date{Time: orderDate}, Amount: 15.00, Pending: true,
			Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
			Merchant: &monarch.Merchant{Name: "Walmart"},
		},
		"TXN-MIXED-REF": {
			ID: "TXN-MIXED-REF", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}, Amount: 15.00, Pending: false,
			Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
			Merchant: &monarch.Merchant{Name: "Walmart"},
		},
	}
	orch, store, txSvc, _ := newWalmartRefundSyncEnv(t, []providers.Order{otherRefund, pendingMixed}, txns, nil, nil, llmResp)
	orch.now = func() time.Time { return now }

	// Run 1: WM-OTHER-PROV-REF syncs provisionally onto TXN-OTHER-PEND (+15);
	// WM-MIXED-CLAIMED-REF writes posted TXN-MIXED-REF (+15) and remains status='pending'.
	res1, err := orch.Run(context.Background(), Options{LookbackDays: 14})
	require.NoError(t, err)
	assert.Equal(t, 0, res1.ErrorCount)
	assert.Equal(t, 1, res1.ProcessedCount)
	recMixed, err := store.GetRecord("WM-MIXED-CLAIMED-REF")
	require.NoError(t, err)
	require.NotNil(t, recMixed)
	assert.Equal(t, "pending", recMixed.Status)

	// Run 2 (fresh TransactionClaims loaded from SQLite): TXN-OTHER-PEND vanishes and posts
	// as TXN-OTHER-POSTED (+15) on WM-MIXED-CLAIMED-REF's date.
	// WM-MIXED-CLAIMED-REF's purchase (-50) must stay in expectedCharges(), while its
	// already-claimed refund (+15) must NOT contest WM-OTHER-PROV-REF's replacement credit.
	delete(txSvc.txns, "TXN-OTHER-PEND")
	postedCredit := &monarch.Transaction{
		ID: "TXN-OTHER-POSTED", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}, Amount: 15.00, Pending: false,
		Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
		Merchant: &monarch.Merchant{Name: "Walmart"},
	}
	postedPurchase := &monarch.Transaction{
		ID: "TXN-MIXED-PURCH", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}, Amount: -50.00, Pending: false,
		Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
		Merchant: &monarch.Merchant{Name: "Walmart"},
	}
	txList := []*monarch.Transaction{postedCredit, txSvc.txns["TXN-MIXED-REF"], postedPurchase}

	claims := NewTransactionClaims()
	claims, err = orch.prepareClaims(context.Background(), []providers.Order{otherRefund, pendingMixed}, txList, Options{LookbackDays: 14, Claims: claims})
	require.NoError(t, err)

	var foundPurchase, foundRefund bool
	for _, e := range claims.expectedCharges() {
		if e.orderID == "WM-MIXED-CLAIMED-REF" && e.fits(postedPurchase) {
			foundPurchase = true
		}
		if e.orderID == "WM-MIXED-CLAIMED-REF" && e.fits(postedCredit) {
			foundRefund = true
		}
	}
	assert.True(t, foundPurchase, "pending mixed order's unmatched purchase charge must stay in expectedCharges()")
	assert.False(t, foundRefund, "already-claimed refund must be excluded from expectedCharges()")

	otherRec, err := store.GetRecord("WM-OTHER-PROV-REF")
	require.NoError(t, err)
	require.NotNil(t, otherRec)
	assert.Empty(t, claims.rivalFor(recordedTransaction{record: otherRec, orderDate: otherRec.OrderDate}, postedCredit, txList))
	resolved := claims.resolved[recordedKey{orderID: "WM-OTHER-PROV-REF", transactionID: "TXN-OTHER-PEND"}]
	assert.Equal(t, resolutionFound, resolved.state)
	require.NotNil(t, resolved.transaction)
	assert.Equal(t, "TXN-OTHER-POSTED", resolved.transaction.ID)
}

func TestRun_WalmartMixedOrder_DismissedUnmatchedSkipsRefundWrite(t *testing.T) {
	orderDate := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	now := orderDate.AddDate(0, 0, 2)
	llmResp := `{"categorizations":[` +
		`{"item_name":"Blender","category_id":"cat-home","category_name":"Home","confidence":0.95},` +
		`{"item_name":"Kettle","category_id":"cat-home","category_name":"Home","confidence":0.95}]}`

	order := newTestWalmartOrder(
		"WM-MIXED-DISMISSED",
		orderDate,
		50.00,
		[]float64{50.00, -15.00},
		[]walmartclient.OrderItem{walmartFixtureItem("i1", "Blender", 35.00, "")},
		[]walmartclient.OrderItem{walmartFixtureItem("i2", "Kettle", 15.00, "ret-1")},
	)
	orch, store, txSvc, _ := newWalmartRefundSyncEnv(t, []providers.Order{order}, map[string]*monarch.Transaction{}, nil, nil, llmResp)
	orch.now = func() time.Time { return now }

	// Run 1: unmatched mixed order queued in unmatched_orders, then dismissed by user.
	res1, err := orch.Run(context.Background(), Options{LookbackDays: 14})
	require.NoError(t, err)
	assert.Equal(t, 0, res1.ErrorCount)
	ok, err := store.DismissUnmatchedOrder("WM-MIXED-DISMISSED", "paid on unlinked card", now)
	require.NoError(t, err)
	require.True(t, ok)

	// Run 2: a posted refund credit appears, but order is dismissed unmatched.
	// Must NOT mutate Monarch or leave an unrecorded refund write.
	txSvc.txns["TXN-REF"] = &monarch.Transaction{
		ID: "TXN-REF", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}, Amount: 15.00, Pending: false,
		Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
		Merchant: &monarch.Merchant{Name: "Walmart"},
	}
	txSvc.calls = nil

	res2, err := orch.Run(context.Background(), Options{LookbackDays: 14})
	require.NoError(t, err)
	assert.Equal(t, 0, res2.ErrorCount)
	assert.Equal(t, 1, res2.SkippedCount)
	require.Len(t, res2.OrderReports, 1)
	assert.Equal(t, OutcomeSkipped, res2.OrderReports[0].Outcome)
	assert.Equal(t, "dismissed unmatched", res2.OrderReports[0].Reason)
	assert.Empty(t, txSvc.calls, "dismissed unmatched mixed order must not mutate Monarch refund credit")
	assert.Equal(t, "cat-uncat", txSvc.txns["TXN-REF"].Category.ID)

	orderTxns, err := store.GetOrderTransactions("WM-MIXED-DISMISSED")
	require.NoError(t, err)
	assert.Empty(t, orderTxns)
	unmatched, err := store.GetUnmatchedOrder("WM-MIXED-DISMISSED")
	require.NoError(t, err)
	require.NotNil(t, unmatched)
	assert.Equal(t, storage.UnmatchedStateDismissed, unmatched.State)
}

func TestRun_WalmartMixedOrder_PendingRefundTransientFailureRetry(t *testing.T) {
	orderDate := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	now := orderDate.AddDate(0, 0, 2)
	llmResp := `{"categorizations":[` +
		`{"item_name":"Blender","category_id":"cat-home","category_name":"Home","confidence":0.95},` +
		`{"item_name":"Kettle","category_id":"cat-home","category_name":"Home","confidence":0.95}]}`

	order := newTestWalmartOrder(
		"WM-MIXED-RETRY",
		orderDate,
		50.00,
		[]float64{50.00, -15.00},
		[]walmartclient.OrderItem{walmartFixtureItem("i1", "Blender", 35.00, "")},
		[]walmartclient.OrderItem{walmartFixtureItem("i2", "Kettle", 15.00, "ret-1")},
	)
	txns := map[string]*monarch.Transaction{
		"TXN-REF": {
			ID: "TXN-REF", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}, Amount: 15.00, Pending: false,
			Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
			Merchant: &monarch.Merchant{Name: "Walmart"},
		},
	}

	failLLM := false
	llmErr := errors.New("temporary llm outage")
	seqLLM := &sequenceLLMChat{fn: func() (string, error) {
		if failLLM {
			return "", llmErr
		}
		return llmResp, nil
	}}

	testenv.Isolate(t)
	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "itemize_retry.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	cats := []*monarch.TransactionCategory{
		{ID: "cat-uncat", Name: "Uncategorized", Group: &monarch.CategoryGroup{Type: "expense"}},
		{ID: "cat-home", Name: "Home", Group: &monarch.CategoryGroup{Type: "expense"}},
	}
	txSvc := &integTxService{categories: cats, splits: map[string][]*monarch.TransactionSplit{}, txns: txns}
	prov := &integProvider{name: "walmart", display: "Walmart", orders: []providers.Order{order}}
	orch := NewOrchestrator(prov, &clients.Clients{
		Monarch:     &monarch.Client{Transactions: txSvc},
		Categorizer: newTestCategorizer(seqLLM, nil, "test-model"),
	}, store, reconciliationTestLogger())
	orch.now = func() time.Time { return now }

	// Run 1: purchase unmatched, posted refund TXN-REF written -> status='pending' + role='refund'.
	res1, err := orch.Run(context.Background(), Options{LookbackDays: 14})
	require.NoError(t, err)
	assert.Equal(t, 0, res1.ErrorCount)
	assert.Equal(t, "cat-home", txSvc.txns["TXN-REF"].Category.ID)
	rec1, err := store.GetRecord("WM-MIXED-RETRY")
	require.NoError(t, err)
	assert.Equal(t, "pending", rec1.Status)

	// Run 2: purchase appears, transient LLM error fails SplitOrder before purchase commit,
	// flipping processing_records.status from 'pending' to 'failed'.
	txSvc.txns["TXN-PURCH"] = &monarch.Transaction{
		ID: "TXN-PURCH", Date: monarch.Date{Time: orderDate}, Amount: -50.00, Pending: false,
		Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
		Merchant: &monarch.Merchant{Name: "Walmart"},
	}
	failLLM = true
	res2, err := orch.Run(context.Background(), Options{LookbackDays: 14})
	require.NoError(t, err)
	assert.Equal(t, 1, res2.ErrorCount)
	rec2, err := store.GetRecord("WM-MIXED-RETRY")
	require.NoError(t, err)
	assert.Equal(t, "failed", rec2.Status)

	claimsAfterFail, err := store.TransactionClaims()
	require.NoError(t, err)
	var foundRefundClaim bool
	for _, c := range claimsAfterFail {
		if c.OrderID == "WM-MIXED-RETRY" && c.TransactionID == "TXN-REF" && c.Role == storage.OrderTransactionRoleRefund {
			foundRefundClaim = true
		}
	}
	assert.True(t, foundRefundClaim, "failed order must retain active role='refund' claim")

	// Run 3: LLM recovers; another same-amount refund order runs first.
	// WM-MIXED-RETRY must keep ownership of TXN-REF, skip rewriting it, and commit TXN-PURCH.
	otherRefund := newTestWalmartOrder(
		"WM-OTHER-REFUND",
		orderDate.AddDate(0, 0, 1),
		15.00,
		[]float64{-15.00},
		nil,
		[]walmartclient.OrderItem{walmartFixtureItem("i9", "Kettle", 15.00, "ret-9")},
	)
	prov.orders = []providers.Order{otherRefund, order}
	failLLM = false
	txSvc.calls = nil

	res3, err := orch.Run(context.Background(), Options{LookbackDays: 14})
	require.NoError(t, err)
	assert.Equal(t, 0, res3.ErrorCount)
	assert.Equal(t, 1, res3.ProcessedCount)
	retryProcessed, err := store.IsProcessed("WM-MIXED-RETRY")
	require.NoError(t, err)
	assert.True(t, retryProcessed)
	otherProcessed, err := store.IsProcessed("WM-OTHER-REFUND")
	require.NoError(t, err)
	assert.False(t, otherProcessed, "other order must not steal TXN-REF after transient failure")
	for _, call := range txSvc.calls {
		assert.NotEqual(t, "update:TXN-REF", call, "already-written refund must not be rewritten after transient failure")
	}
	assert.Equal(t, "cat-home", txSvc.txns["TXN-PURCH"].Category.ID)
	activeRoles := map[string]string{}
	orderTxns, err := store.GetOrderTransactions("WM-MIXED-RETRY")
	require.NoError(t, err)
	for _, ot := range orderTxns {
		if ot.SupersededAt == "" {
			activeRoles[ot.TransactionID] = ot.Role
		}
	}
	assert.Equal(t, "matched", activeRoles["TXN-PURCH"])
	assert.Equal(t, storage.OrderTransactionRoleRefund, activeRoles["TXN-REF"])
}

func TestRun_WalmartMixedOrder_UndoPendingRefund(t *testing.T) {
	orderDate := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	now := orderDate.AddDate(0, 0, 2)
	llmResp := `{"categorizations":[` +
		`{"item_name":"Blender","category_id":"cat-home","category_name":"Home","confidence":0.95},` +
		`{"item_name":"Kettle","category_id":"cat-home","category_name":"Home","confidence":0.95}]}`

	order := newTestWalmartOrder(
		"WM-MIXED-UNDO-PEND",
		orderDate,
		50.00,
		[]float64{50.00, -15.00},
		[]walmartclient.OrderItem{walmartFixtureItem("i1", "Blender", 35.00, "")},
		[]walmartclient.OrderItem{walmartFixtureItem("i2", "Kettle", 15.00, "ret-1")},
	)
	txns := map[string]*monarch.Transaction{
		"TXN-REF": {
			ID: "TXN-REF", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}, Amount: 15.00, Pending: false,
			Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
			Notes:    "orig-refund",
			Merchant: &monarch.Merchant{Name: "Walmart"},
		},
	}
	orch, store, _, mClient := newWalmartRefundSyncEnv(t, []providers.Order{order}, txns, nil, nil, llmResp)
	orch.now = func() time.Time { return now }

	res1, err := orch.Run(context.Background(), Options{LookbackDays: 14})
	require.NoError(t, err)
	assert.Equal(t, 0, res1.ErrorCount)
	assert.Equal(t, "cat-home", txns["TXN-REF"].Category.ID)
	rec, err := store.GetRecord("WM-MIXED-UNDO-PEND")
	require.NoError(t, err)
	assert.Equal(t, "pending", rec.Status)

	undoSvc := &undo.Service{Monarch: clients.NewMonarchAdapter(mClient, clients.MonarchAdapterOptions{}), Store: store}
	plan, err := undoSvc.Plan(context.Background(), undo.Options{OrderID: "WM-MIXED-UNDO-PEND"})
	require.NoError(t, err)
	require.Len(t, plan.Actions, 1)
	assert.Equal(t, "TXN-REF", plan.Actions[0].TransactionID)

	applyRes, err := undoSvc.Apply(context.Background(), plan)
	require.NoError(t, err)
	assert.Equal(t, 1, applyRes.TransactionsRestored)
	assert.Equal(t, "cat-uncat", txns["TXN-REF"].Category.ID)
	assert.Equal(t, "orig-refund", txns["TXN-REF"].Notes)

	claims, err := store.TransactionClaims()
	require.NoError(t, err)
	assert.Empty(t, claims)
}

func TestRun_WalmartMixedOrder_PendingRefundBecomesRefundOnlyOnRun2(t *testing.T) {
	orderDate := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	now := orderDate.AddDate(0, 0, 2)

	t.Run("single-category refund preserves audit fields and supersedes refund row", func(t *testing.T) {
		llmResp := `{"categorizations":[` +
			`{"item_name":"Blender","category_id":"cat-home","category_name":"Home","confidence":0.95},` +
			`{"item_name":"Kettle","category_id":"cat-home","category_name":"Home","confidence":0.95}]}`
		mixedOrder := newTestWalmartOrder(
			"WM-PROMO-SINGLE",
			orderDate,
			50.00,
			[]float64{50.00, -15.00},
			[]walmartclient.OrderItem{walmartFixtureItem("i1", "Blender", 35.00, "")},
			[]walmartclient.OrderItem{walmartFixtureItem("i2", "Kettle", 15.00, "ret-1")},
		)
		txns := map[string]*monarch.Transaction{
			"TXN-REF": {
				ID: "TXN-REF", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}, Amount: 15.00, Pending: false,
				Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
				Merchant: &monarch.Merchant{Name: "Walmart"},
			},
		}
		orch, store, txSvc, _ := newWalmartRefundSyncEnv(t, []providers.Order{mixedOrder}, txns, nil, nil, llmResp)
		orch.now = func() time.Time { return now }

		res1, err := orch.Run(context.Background(), Options{LookbackDays: 14})
		require.NoError(t, err)
		assert.Equal(t, 0, res1.ErrorCount)
		ot1, err := store.GetOrderTransactions("WM-PROMO-SINGLE")
		require.NoError(t, err)
		require.Len(t, ot1, 1)
		assert.Equal(t, storage.OrderTransactionRoleRefund, ot1[0].Role)
		assert.Equal(t, "cat-home", ot1[0].CategoryID)
		assert.Equal(t, "Home", ot1[0].CategoryName)
		assert.NotEmpty(t, ot1[0].Notes)

		// Run 2: purchase was canceled, so ledger reports only the refund (ErrNoPositiveCharges).
		refundOnly := newTestWalmartOrder(
			"WM-PROMO-SINGLE",
			orderDate,
			15.00,
			[]float64{-15.00},
			nil,
			[]walmartclient.OrderItem{walmartFixtureItem("i2", "Kettle", 15.00, "ret-1")},
		)
		orch.provider.(*integProvider).orders = []providers.Order{refundOnly}
		txSvc.calls = nil

		res2, err := orch.Run(context.Background(), Options{LookbackDays: 14})
		require.NoError(t, err)
		assert.Equal(t, 0, res2.ErrorCount)
		assert.Equal(t, 1, res2.ProcessedCount)
		assert.Empty(t, txSvc.calls, "already-written refund must not be rewritten on promotion")

		rec, err := store.GetRecord("WM-PROMO-SINGLE")
		require.NoError(t, err)
		require.NotNil(t, rec)
		assert.Equal(t, "success", rec.Status)
		assert.Equal(t, "TXN-REF", rec.TransactionID)
		assert.Equal(t, "cat-home", rec.CategoryID)
		assert.Equal(t, "Home", rec.CategoryName)
		assert.NotEmpty(t, rec.MonarchNotes)
		assert.Equal(t, 0, rec.SplitCount)

		require.Len(t, res2.OrderReports, 1)
		assert.Equal(t, OutcomeRefund, res2.OrderReports[0].Outcome)
		require.Len(t, res2.OrderReports[0].Splits, 1)
		assert.Equal(t, "cat-home", res2.OrderReports[0].Splits[0].CategoryID)
		assert.Equal(t, "Home", res2.OrderReports[0].Splits[0].CategoryName)

		ot2, err := store.GetOrderTransactions("WM-PROMO-SINGLE")
		require.NoError(t, err)
		var active []storage.OrderTransaction
		for _, ot := range ot2 {
			if ot.SupersededAt == "" {
				active = append(active, ot)
			}
		}
		require.Len(t, active, 1, "stale role='refund' row must be superseded by role='matched'")
		assert.Equal(t, "matched", active[0].Role)
		assert.Equal(t, "TXN-REF", active[0].TransactionID)
	})

	t.Run("split refund preserves split details and supersedes refund row", func(t *testing.T) {
		llmResp := `{"categorizations":[` +
			`{"item_name":"Kettle","category_id":"cat-home","category_name":"Home","confidence":0.95},` +
			`{"item_name":"Milk","category_id":"cat-groc","category_name":"Groceries","confidence":0.95}]}`
		mixedOrder := newTestWalmartOrder(
			"WM-PROMO-SPLIT",
			orderDate,
			50.00,
			[]float64{50.00, -15.00},
			[]walmartclient.OrderItem{walmartFixtureItem("i1", "Blender", 35.00, "")},
			[]walmartclient.OrderItem{
				walmartFixtureItem("i2", "Kettle", 10.00, "ret-1"),
				walmartFixtureItem("i3", "Milk", 5.00, "ret-1"),
			},
		)
		txns := map[string]*monarch.Transaction{
			"TXN-REF": {
				ID: "TXN-REF", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}, Amount: 15.00, Pending: false,
				Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
				Merchant: &monarch.Merchant{Name: "Walmart"},
			},
		}
		orch, store, txSvc, _ := newWalmartRefundSyncEnv(t, []providers.Order{mixedOrder}, txns, nil, nil, llmResp)
		orch.now = func() time.Time { return now }

		res1, err := orch.Run(context.Background(), Options{LookbackDays: 14})
		require.NoError(t, err)
		assert.Equal(t, 0, res1.ErrorCount)
		require.Len(t, txSvc.splits["TXN-REF"], 2)
		txns["TXN-REF"].HasSplits = true

		refundOnly := newTestWalmartOrder(
			"WM-PROMO-SPLIT",
			orderDate,
			15.00,
			[]float64{-15.00},
			nil,
			[]walmartclient.OrderItem{
				walmartFixtureItem("i2", "Kettle", 10.00, "ret-1"),
				walmartFixtureItem("i3", "Milk", 5.00, "ret-1"),
			},
		)
		orch.provider.(*integProvider).orders = []providers.Order{refundOnly}
		txSvc.calls = nil

		res2, err := orch.Run(context.Background(), Options{LookbackDays: 14})
		require.NoError(t, err)
		assert.Equal(t, 0, res2.ErrorCount)
		assert.Equal(t, 1, res2.ProcessedCount)
		assert.Empty(t, txSvc.calls, "already-written split refund must not be rewritten on promotion")

		rec, err := store.GetRecord("WM-PROMO-SPLIT")
		require.NoError(t, err)
		require.NotNil(t, rec)
		assert.Equal(t, "success", rec.Status)
		assert.Equal(t, "TXN-REF", rec.TransactionID)
		assert.Equal(t, 2, rec.SplitCount)
		require.Len(t, rec.Splits, 2)

		require.Len(t, res2.OrderReports, 1)
		assert.Equal(t, OutcomeRefund, res2.OrderReports[0].Outcome)
		require.Len(t, res2.OrderReports[0].Splits, 2)

		ot2, err := store.GetOrderTransactions("WM-PROMO-SPLIT")
		require.NoError(t, err)
		var active []storage.OrderTransaction
		for _, ot := range ot2 {
			if ot.SupersededAt == "" {
				active = append(active, ot)
			}
		}
		require.Len(t, active, 1)
		assert.Equal(t, "matched", active[0].Role)
	})
}

type failingRetargetStorage struct {
	*storage.Storage
	err error
}

func (f *failingRetargetStorage) RetargetOrderTransaction(string, *storage.OrderTransaction) error {
	return f.err
}

func TestRun_WalmartMixedOrder_PendingRefundPersistsReview(t *testing.T) {
	orderDate := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	now := orderDate.AddDate(0, 0, 2)
	llmResp := `{"categorizations":[` +
		`{"item_name":"Kettle","category_id":"cat-home","category_name":"Home","confidence":0.95},` +
		`{"item_name":"Mystery Item","category_id":"cat-home","category_name":"Home","confidence":0.95}]}`

	newEnv := func(t *testing.T, orderID string, repo storage.Repository, store *storage.Storage) (*Orchestrator, *integTxService) {
		t.Helper()
		logger := reconciliationTestLogger()
		cats := []*monarch.TransactionCategory{
			{ID: "cat-uncat", Name: "Uncategorized", Group: &monarch.CategoryGroup{Type: "expense"}},
			{ID: "cat-home", Name: "Home", Group: &monarch.CategoryGroup{Type: "expense"}},
			{ID: "cat-groc", Name: "Groceries", Group: &monarch.CategoryGroup{Type: "expense"}},
		}
		txns := map[string]*monarch.Transaction{
			"TXN-REF": {
				ID: "TXN-REF", Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}, Amount: 15.00, Pending: false,
				Category: &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
				Merchant: &monarch.Merchant{Name: "Walmart"},
			},
		}
		txSvc := &integTxService{categories: cats, splits: map[string][]*monarch.TransactionSplit{}, txns: txns}
		order := newTestWalmartOrder(
			orderID,
			orderDate,
			50.00,
			[]float64{50.00, -15.00},
			[]walmartclient.OrderItem{walmartFixtureItem("i1", "Blender", 35.00, "")},
			[]walmartclient.OrderItem{
				walmartFixtureItem("i2", "Kettle", 10.00, "ret-1"),
				walmartFixtureItem("i3", "Mystery Item", 5.00, "ret-1"),
			},
		)
		catCache := clients.NewStorageCache(store, logger)
		orch := NewOrchestrator(
			&integProvider{name: "walmart", display: "Walmart", orders: []providers.Order{order}},
			&clients.Clients{
				Monarch:     &monarch.Client{Transactions: txSvc},
				Categorizer: newTestCategorizer(&stubLLMChat{response: llmResp}, catCache, "test-model"),
			},
			repo,
			logger,
		)
		orch.now = func() time.Time { return now }
		return orch, txSvc
	}

	editReviewer := func(t *testing.T, store *storage.Storage) handlers.ReviewFunc {
		t.Helper()
		return func(_ context.Context, req handlers.ReviewRequest) (handlers.ReviewDecision, error) {
			require.Equal(t, handlers.ReviewKindRefund, req.Kind)
			// Confirm SplitOrder already cached non-NeedsReview LLM guesses before review.
			preKettle, err := store.PeekCachedCategory("kettle")
			require.NoError(t, err)
			require.NotNil(t, preKettle)
			assert.Equal(t, storage.CacheSourceLLM, preKettle.Source)
			preMystery, err := store.PeekCachedCategory("mystery item")
			require.NoError(t, err)
			require.NotNil(t, preMystery)
			assert.Equal(t, storage.CacheSourceLLM, preMystery.Source)

			edited := append([]categorizer.ItemCategorization(nil), req.Result.Categorizations...)
			require.Len(t, edited, 2)
			saveByIdx := make(map[int]bool, len(edited))
			for i := range edited {
				edited[i].CategoryID = "cat-groc"
				edited[i].CategoryName = "Groceries"
				saveByIdx[i] = edited[i].ItemName == "Kettle"
			}
			return handlers.ReviewDecision{
				Action:          handlers.ReviewApprove,
				Categorizations: edited,
				SaveByIndex:     saveByIdx,
			}, nil
		}
	}

	t.Run("dry-run persists overrides and evicts rejected LLM guesses", func(t *testing.T) {
		testenv.Isolate(t)
		store, err := storage.NewStorage(filepath.Join(t.TempDir(), "itemize_dry_review.db"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		orch, txSvc := newEnv(t, "WM-MIXED-DRY-REVIEW", store, store)
		res, err := orch.Run(context.Background(), Options{
			LookbackDays: 14,
			DryRun:       true,
			Reviewer:     editReviewer(t, store),
		})
		require.NoError(t, err)
		assert.Equal(t, 0, res.ErrorCount)
		assert.Equal(t, 1, res.SkippedCount)

		// Dry-run isolation invariants remain intact.
		assert.Empty(t, txSvc.calls, "dry-run must never write to Monarch")
		dryProcessed, err := store.IsProcessed("WM-MIXED-DRY-REVIEW")
		require.NoError(t, err)
		assert.False(t, dryProcessed)
		unmatched, err := store.GetUnmatchedOrder("WM-MIXED-DRY-REVIEW")
		require.NoError(t, err)
		assert.Nil(t, unmatched, "dry-run must never write unmatched_orders")
		orderTxns, err := store.GetOrderTransactions("WM-MIXED-DRY-REVIEW")
		require.NoError(t, err)
		assert.Empty(t, orderTxns, "dry-run must never record order_transactions")
		snaps, err := store.GetTransactionSnapshots("WM-MIXED-DRY-REVIEW")
		require.NoError(t, err)
		assert.Empty(t, snaps, "dry-run must never record snapshots")

		// Review outcome persisted overrides and evicted rejected LLM guesses.
		kettle, err := store.PeekCachedCategory("kettle")
		require.NoError(t, err)
		require.NotNil(t, kettle)
		assert.Equal(t, categorizer.SourceUser, kettle.Source)
		assert.Equal(t, "cat-groc", kettle.CategoryID)

		mystery, err := store.PeekCachedCategory("mystery item")
		require.NoError(t, err)
		assert.Nil(t, mystery, "rejected fresh LLM guess must be evicted even during -dry-run")
	})

	t.Run("live run persists review even when recordPendingRefundTransactions fails", func(t *testing.T) {
		testenv.Isolate(t)
		store, err := storage.NewStorage(filepath.Join(t.TempDir(), "itemize_live_review_err.db"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		retargetErr := errors.New("sqlite retarget failed")
		repo := &failingRetargetStorage{Storage: store, err: retargetErr}
		orch, txSvc := newEnv(t, "WM-MIXED-LIVE-REVIEW-ERR", repo, store)

		res, err := orch.Run(context.Background(), Options{
			LookbackDays: 14,
			Reviewer:     editReviewer(t, store),
		})
		require.NoError(t, err)
		assert.Equal(t, 1, res.ErrorCount)
		require.Len(t, res.Errors, 1)
		assert.ErrorIs(t, res.Errors[0], retargetErr)
		assert.NotEmpty(t, txSvc.calls, "refund write already ran on Monarch")

		// Review outcome must still be persisted because the Monarch refund write succeeded.
		kettle, err := store.PeekCachedCategory("kettle")
		require.NoError(t, err)
		require.NotNil(t, kettle)
		assert.Equal(t, categorizer.SourceUser, kettle.Source)
		assert.Equal(t, "cat-groc", kettle.CategoryID)

		mystery, err := store.PeekCachedCategory("mystery item")
		require.NoError(t, err)
		assert.Nil(t, mystery, "rejected fresh LLM guess must be evicted even if recording refund row fails")
	})
}

type sequenceLLMChat struct {
	fn func() (string, error)
}

func (s *sequenceLLMChat) CreateChatCompletion(_ context.Context, _ categorizer.ChatCompletionRequest) (*categorizer.ChatCompletionResponse, error) {
	content, err := s.fn()
	if err != nil {
		return nil, err
	}
	return &categorizer.ChatCompletionResponse{
		Choices: []categorizer.Choice{{Message: categorizer.Message{Content: content}}},
	}, nil
}
