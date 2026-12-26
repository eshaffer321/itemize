package handlers

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	walmartprovider "github.com/eshaffer321/itemize/internal/adapters/providers/walmart"
	"github.com/eshaffer321/itemize/internal/domain/matcher"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testSnapshotLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
}

func testSnapshotMatcher() *matcher.Matcher {
	return matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5})
}

func twoCategorySplits(a, b float64) []*monarch.TransactionSplit {
	return []*monarch.TransactionSplit{
		{CategoryID: "cat-1", Amount: a, Notes: "Category 1"},
		{CategoryID: "cat-2", Amount: b, Notes: "Category 2"},
	}
}

func TestAmazonHandler_FirstWrite_SnapshotFailureAborts(t *testing.T) {
	errSnap := errors.New("snapshot disk full")
	orderDate := time.Date(2026, time.January, 10, 0, 0, 0, 0, time.UTC)

	cases := []struct {
		name       string
		splits     []*monarch.TransactionSplit
		categoryID string
		notes      string
	}{
		{name: "single category", categoryID: "cat-1", notes: "Category 1:\n- Widget A $50.00"},
		{name: "split", splits: twoCategorySplits(-30, -20)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			order := &mockAmazonOrder{
				id:          "AMZ-SNAP-1",
				date:        orderDate,
				total:       50.00,
				subtotal:    50.00,
				bankCharges: []float64{50.00},
				chargeDates: []time.Time{orderDate},
				items:       []providers.OrderItem{&mockItem{name: "Widget A", price: 50.00}},
			}
			txs := []*monarch.Transaction{
				{ID: "amz-tx-1", Amount: -50.00, Date: toMonarchDate(orderDate)},
			}
			sp := &mockSplitter{splits: tc.splits, categoryID: tc.categoryID, notes: tc.notes}
			mc := &mockMonarch{}
			snapshotCalls := 0
			h := NewAmazonHandler(testSnapshotMatcher(), &mockConsolidator{}, sp, mc, nil)
			h.SetSyncMetadata(SyncMetadataConfig{
				RecordSnapshot: func(context.Context, TransactionSnapshotData) error {
					snapshotCalls++
					return errSnap
				},
			})

			res, err := h.ProcessOrder(context.Background(), order, txs, map[string]bool{}, nil, nil, false)

			require.ErrorIs(t, err, errSnap)
			var unfinished *UnfinishedMergeError
			assert.False(t, errors.As(err, &unfinished), "single-charge abort must not be wrapped as unfinished merge")
			assert.Nil(t, res)
			assert.Equal(t, 1, snapshotCalls)
			assert.False(t, mc.updateCalled)
			assert.False(t, mc.updateSplitsCalled)
		})
	}
}

func TestAmazonHandler_PostMerge_SnapshotFailureWarnsAndCompletes(t *testing.T) {
	errSnap := errors.New("snapshot disk full")
	orderDate := time.Date(2026, time.January, 11, 0, 0, 0, 0, time.UTC)

	writeModes := []struct {
		name       string
		splits     []*monarch.TransactionSplit
		categoryID string
		notes      string
	}{
		{name: "single category", categoryID: "cat-1", notes: "Category 1:\n- Widget A $50.00"},
		{name: "split", splits: twoCategorySplits(-30, -20)},
	}

	mergeModes := []string{"fresh consolidation", "resumed recorded merge", "unrecorded merge"}

	for _, mergeMode := range mergeModes {
		for _, wm := range writeModes {
			t.Run(mergeMode+"/"+wm.name, func(t *testing.T) {
				var logBuf bytes.Buffer
				order := &mockAmazonOrder{
					id:          "AMZ-MERGE-1",
					date:        orderDate,
					total:       50.00,
					subtotal:    50.00,
					bankCharges: []float64{30.00, 20.00},
					chargeDates: []time.Time{orderDate, orderDate},
					items: []providers.OrderItem{
						&mockItem{name: "Widget A", price: 30.00},
						&mockItem{name: "Widget B", price: 20.00},
					},
				}
				ctx := context.Background()
				var txs []*monarch.Transaction
				mergedTx := &monarch.Transaction{
					ID:     "amz-merged-1",
					Amount: -50.00,
					Date:   toMonarchDate(orderDate),
					Notes:  MergeNote([]float64{30.00, 20.00}),
				}
				var cons *mockConsolidator

				switch mergeMode {
				case "fresh consolidation":
					tx1 := &monarch.Transaction{ID: "amz-c1", Amount: -30.00, Date: toMonarchDate(orderDate)}
					tx2 := &monarch.Transaction{ID: "amz-c2", Amount: -20.00, Date: toMonarchDate(orderDate)}
					txs = []*monarch.Transaction{tx1, tx2}
					cons = &mockConsolidator{result: &ConsolidationResult{ConsolidatedTransaction: mergedTx}}
				case "resumed recorded merge":
					txs = []*monarch.Transaction{mergedTx}
					ctx = WithUnfinishedMerge(ctx, UnfinishedMerge{Merged: mergedTx.ID, Total: 50.00}, map[string]*monarch.Transaction{
						mergedTx.ID: mergedTx,
					})
				case "unrecorded merge":
					txs = []*monarch.Transaction{mergedTx}
				}

				sp := &mockSplitter{splits: wm.splits, categoryID: wm.categoryID, notes: wm.notes}
				mc := &mockMonarch{}
				snapshotCalls := 0
				h := NewAmazonHandler(testSnapshotMatcher(), cons, sp, mc, testSnapshotLogger(&logBuf))
				// Set RequireSnapshot true on cfg to prove post-merge explicitly overrides it to false.
				h.SetSyncMetadata(SyncMetadataConfig{
					RequireSnapshot: true,
					RecordSnapshot: func(context.Context, TransactionSnapshotData) error {
						snapshotCalls++
						return errSnap
					},
				})

				res, err := h.ProcessOrder(ctx, order, txs, map[string]bool{}, nil, nil, false)

				require.NoError(t, err)
				require.NotNil(t, res)
				assert.True(t, res.Processed)
				assert.Equal(t, mergedTx.ID, res.Transaction.ID)
				assert.Equal(t, 1, snapshotCalls)
				assert.Contains(t, logBuf.String(), "Failed to record pre-sync")
				if wm.splits != nil {
					assert.True(t, mc.updateSplitsCalled)
				} else {
					assert.True(t, mc.updateCalled)
				}
			})
		}
	}
}

func TestAmazonHandler_ProcessRefund_SnapshotFailureAborts(t *testing.T) {
	errSnap := errors.New("snapshot disk full")
	issuedAt := time.Date(2026, time.January, 12, 0, 0, 0, 0, time.UTC)

	cases := []struct {
		name       string
		splits     []*monarch.TransactionSplit
		categoryID string
		notes      string
	}{
		{name: "single category", categoryID: "cat-1", notes: "Category 1:\n- Widget A $15.00"},
		{name: "split", splits: twoCategorySplits(10, 5)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			refund := amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
				OrderID:        "111-0000001-0000001",
				RMAID:          "RMA-SNAP-1",
				RefundAmount:   15.00,
				HasRefundTotal: true,
				RefundIssuedAt: &issuedAt,
				Items:          []amazonprovider.ReturnedItem{{ASIN: "B0SYNTH001", Name: "Widget A", Price: 15.00}},
			})
			tempCat := &monarch.TransactionCategory{ID: "temp-amz", Name: temporaryAmazonCategory}
			txs := []*monarch.Transaction{
				{ID: "amz-ref-tx-1", Amount: 15.00, Date: toMonarchDate(issuedAt), Category: tempCat},
			}
			sp := &mockSplitter{splits: tc.splits, categoryID: tc.categoryID, notes: tc.notes}
			mc := &mockMonarch{}
			snapshotCalls := 0
			h := NewAmazonHandler(testSnapshotMatcher(), nil, sp, mc, nil)
			h.SetSyncMetadata(SyncMetadataConfig{
				RecordSnapshot: func(context.Context, TransactionSnapshotData) error {
					snapshotCalls++
					return errSnap
				},
			})
			used := map[string]bool{}

			res, err := h.ProcessRefund(context.Background(), refund, txs, used, nil, nil, false)

			require.ErrorIs(t, err, errSnap)
			assert.Nil(t, res)
			assert.Equal(t, 1, snapshotCalls)
			assert.False(t, mc.updateCalled)
			assert.False(t, mc.updateSplitsCalled)
			assert.False(t, used["amz-ref-tx-1"])
		})
	}
}

func TestAmazonHandler_ProcessRefundGroup_SnapshotFailure(t *testing.T) {
	errSnap := errors.New("snapshot disk full")
	issuedAt := time.Date(2026, time.January, 13, 0, 0, 0, 0, time.UTC)

	makeRefund := func(rma string) *amazonprovider.RefundOrder {
		return amazonprovider.NewRefundOrder(amazonprovider.ReturnRecord{
			OrderID:        "ORD-" + rma,
			RMAID:          rma,
			RefundAmount:   14.00,
			HasRefundTotal: true,
			RefundIssuedAt: &issuedAt,
			Items:          []amazonprovider.ReturnedItem{{ASIN: "B0" + rma, Name: "Item " + rma, Price: 14.00}},
		})
	}

	tempCat := &monarch.TransactionCategory{ID: "temp-amz", Name: temporaryAmazonCategory}

	t.Run("first credit failure aborts with zero writes", func(t *testing.T) {
		refunds := []*amazonprovider.RefundOrder{makeRefund("RMA-G1"), makeRefund("RMA-G2")}
		txs := []*monarch.Transaction{
			{ID: "grp-tx-1", Amount: 14.00, Date: toMonarchDate(issuedAt), Category: tempCat},
			{ID: "grp-tx-2", Amount: 14.00, Date: toMonarchDate(issuedAt), Category: tempCat},
		}
		sp := &mockSplitter{categoryID: "cat-1", notes: "Category 1"}
		mc := &mockMonarch{}
		snapshotCalls := 0
		h := NewAmazonHandler(testSnapshotMatcher(), nil, sp, mc, nil)
		h.SetSyncMetadata(SyncMetadataConfig{
			RecordSnapshot: func(context.Context, TransactionSnapshotData) error {
				snapshotCalls++
				return errSnap
			},
		})
		used := map[string]bool{}

		results, skipReason, err := h.ProcessRefundGroup(context.Background(), refunds, txs, used, nil, nil, false)

		require.ErrorIs(t, err, errSnap)
		assert.Empty(t, skipReason)
		assert.Empty(t, results)
		assert.Equal(t, 1, snapshotCalls)
		assert.Empty(t, mc.updatedIDs)
		assert.Empty(t, used)
	})

	t.Run("second credit failure after first succeeds completes group", func(t *testing.T) {
		var logBuf bytes.Buffer
		refunds := []*amazonprovider.RefundOrder{makeRefund("RMA-G3"), makeRefund("RMA-G4")}
		txs := []*monarch.Transaction{
			{ID: "grp-tx-3", Amount: 14.00, Date: toMonarchDate(issuedAt), Category: tempCat},
			{ID: "grp-tx-4", Amount: 14.00, Date: toMonarchDate(issuedAt), Category: tempCat},
		}
		sp := &mockSplitter{categoryID: "cat-1", notes: "Category 1"}
		mc := &mockMonarch{}
		snapshotCalls := 0
		h := NewAmazonHandler(testSnapshotMatcher(), nil, sp, mc, testSnapshotLogger(&logBuf))
		// Set RequireSnapshot true on cfg to prove i > 0 explicitly overrides it to false.
		h.SetSyncMetadata(SyncMetadataConfig{
			RequireSnapshot: true,
			RecordSnapshot: func(_ context.Context, snap TransactionSnapshotData) error {
				snapshotCalls++
				if snap.TransactionID == "grp-tx-4" {
					return errSnap
				}
				return nil
			},
		})
		used := map[string]bool{}

		results, skipReason, err := h.ProcessRefundGroup(context.Background(), refunds, txs, used, nil, nil, false)

		require.NoError(t, err)
		assert.Empty(t, skipReason)
		require.Len(t, results, 2)
		assert.True(t, results[0].Processed)
		assert.True(t, results[1].Processed)
		assert.Equal(t, 2, snapshotCalls)
		assert.Equal(t, []string{"grp-tx-3", "grp-tx-4"}, mc.updatedIDs)
		assert.True(t, used["grp-tx-3"])
		assert.True(t, used["grp-tx-4"])
		assert.Contains(t, logBuf.String(), "Failed to record pre-sync")
	})
}

func TestWalmartHandler_FirstWrite_SnapshotFailureAborts(t *testing.T) {
	errSnap := errors.New("snapshot disk full")
	orderDate := time.Date(2026, time.January, 14, 0, 0, 0, 0, time.UTC)

	orderCases := []struct {
		name      string
		order     *walmartTestOrder
		txAmount  float64
		txNotes   string
		wantTxnID string
	}{
		{
			name: "order total",
			order: &walmartTestOrder{
				id:       "WM-TOTAL-1",
				date:     orderDate,
				total:    50.00,
				subtotal: 50.00,
				charges:  []float64{50.00},
				items:    []providers.OrderItem{&walmartTestItem{name: "Item A", price: 50.00, quantity: 1}},
			},
			txAmount:  -50.00,
			wantTxnID: "wm-tx-total",
		},
		{
			name: "ledger amount",
			order: &walmartTestOrder{
				id:       "WM-LEDGER-1",
				date:     orderDate,
				total:    50.00,
				subtotal: 50.00,
				charges:  []float64{35.00},
				items:    []providers.OrderItem{&walmartTestItem{name: "Item A", price: 50.00, quantity: 1}},
			},
			txAmount:  -35.00,
			wantTxnID: "wm-tx-ledger",
		},
		{
			name: "aggregate unmerged single tx",
			order: &walmartTestOrder{
				id:       "WM-AGG-UNMERGED-1",
				date:     orderDate,
				total:    50.00,
				subtotal: 50.00,
				charges:  []float64{30.00, 20.00},
				items:    []providers.OrderItem{&walmartTestItem{name: "Item A", price: 50.00, quantity: 1}},
			},
			txAmount:  -50.00,
			txNotes:   "Walmart",
			wantTxnID: "wm-tx-agg",
		},
		{
			name: "refund-only order",
			order: &walmartTestOrder{
				id:            "WM-REFONLY-1",
				date:          orderDate,
				total:         50.00,
				subtotal:      50.00,
				chargesErr:    walmartprovider.ErrNoPositiveCharges,
				refundCharges: []float64{15.00},
				refundItems:   []providers.OrderItem{&walmartTestItem{name: "Returned Item", price: 15.00, quantity: 1}},
				items:         []providers.OrderItem{&walmartTestItem{name: "Item A", price: 50.00, quantity: 1}},
			},
			txAmount:  15.00,
			wantTxnID: "wm-tx-refonly",
		},
	}

	writeModes := []struct {
		name       string
		splits     []*monarch.TransactionSplit
		categoryID string
		notes      string
	}{
		{name: "single category", categoryID: "cat-1", notes: "Category 1"},
		{name: "split", splits: twoCategorySplits(-30, -20)},
	}

	for _, oc := range orderCases {
		for _, wm := range writeModes {
			t.Run(oc.name+"/"+wm.name, func(t *testing.T) {
				txs := []*monarch.Transaction{
					{ID: oc.wantTxnID, Amount: oc.txAmount, Date: walmartToMonarchDate(orderDate), Notes: oc.txNotes},
				}
				sp := &walmartTestSplitter{splits: wm.splits, categoryID: wm.categoryID, notes: wm.notes}
				mc := &walmartTestMonarch{}
				snapshotCalls := 0
				h := createTestWalmartHandler(t, sp, &walmartTestConsolidator{}, mc)
				h.SetSyncMetadata(SyncMetadataConfig{
					RecordSnapshot: func(context.Context, TransactionSnapshotData) error {
						snapshotCalls++
						return errSnap
					},
				})

				res, err := h.ProcessOrder(context.Background(), oc.order, txs, map[string]bool{}, nil, nil, false)

				require.ErrorIs(t, err, errSnap)
				assert.Nil(t, res)
				assert.Equal(t, 1, snapshotCalls)
				assert.False(t, mc.updateCalled)
				assert.False(t, mc.updateSplitsCaled)
			})
		}
	}
}

func TestWalmartHandler_PostMerge_SnapshotFailureWarnsAndCompletes(t *testing.T) {
	errSnap := errors.New("snapshot disk full")
	orderDate := time.Date(2026, time.January, 15, 0, 0, 0, 0, time.UTC)

	mergeModes := []string{
		"aggregate single tx with merge note",
		"multi-delivery consolidated",
		"finish recorded merge",
		"aggregate multi-tx subset consolidated",
	}
	writeModes := []struct {
		name       string
		splits     []*monarch.TransactionSplit
		categoryID string
		notes      string
	}{
		{name: "single category", categoryID: "cat-1", notes: "Category 1"},
		{name: "split", splits: twoCategorySplits(-30, -20)},
	}

	for _, mergeMode := range mergeModes {
		for _, wm := range writeModes {
			t.Run(mergeMode+"/"+wm.name, func(t *testing.T) {
				var logBuf bytes.Buffer
				order := &walmartTestOrder{
					id:       "WM-POSTMERGE-1",
					date:     orderDate,
					total:    50.00,
					subtotal: 50.00,
					charges:  []float64{30.00, 20.00},
					items:    []providers.OrderItem{&walmartTestItem{name: "Item A", price: 50.00, quantity: 1}},
				}
				mergedTx := &monarch.Transaction{
					ID:     "wm-merged-1",
					Amount: -50.00,
					Date:   walmartToMonarchDate(orderDate),
					Notes:  MergeNote([]float64{30.00, 20.00}),
				}
				ctx := context.Background()
				var txs []*monarch.Transaction
				var cons *walmartTestConsolidator

				switch mergeMode {
				case "aggregate single tx with merge note":
					txs = []*monarch.Transaction{mergedTx}
				case "multi-delivery consolidated":
					txs = []*monarch.Transaction{
						{ID: "wm-c1", Amount: -30.00, Date: walmartToMonarchDate(orderDate)},
						{ID: "wm-c2", Amount: -20.00, Date: walmartToMonarchDate(orderDate)},
					}
					cons = &walmartTestConsolidator{result: &ConsolidationResult{ConsolidatedTransaction: mergedTx}}
				case "finish recorded merge":
					txs = []*monarch.Transaction{mergedTx}
					ctx = WithUnfinishedMerge(ctx, UnfinishedMerge{Merged: mergedTx.ID, Total: 50.00}, map[string]*monarch.Transaction{
						mergedTx.ID: mergedTx,
					})
				case "aggregate multi-tx subset consolidated":
					// Charges don't match individual tx amounts, so aggregate subset search finds 25+25=50.
					txs = []*monarch.Transaction{
						{ID: "wm-s1", Amount: -25.00, Date: walmartToMonarchDate(orderDate)},
						{ID: "wm-s2", Amount: -25.00, Date: walmartToMonarchDate(orderDate)},
					}
					cons = &walmartTestConsolidator{result: &ConsolidationResult{ConsolidatedTransaction: mergedTx}}
				}

				sp := &walmartTestSplitter{splits: wm.splits, categoryID: wm.categoryID, notes: wm.notes}
				mc := &walmartTestMonarch{}
				snapshotCalls := 0
				h := NewWalmartHandler(testSnapshotMatcher(), cons, sp, mc, testSnapshotLogger(&logBuf))
				// Set RequireSnapshot true on cfg to prove post-merge explicitly overrides it to false.
				h.SetSyncMetadata(SyncMetadataConfig{
					RequireSnapshot: true,
					RecordSnapshot: func(context.Context, TransactionSnapshotData) error {
						snapshotCalls++
						return errSnap
					},
				})

				res, err := h.ProcessOrder(ctx, order, txs, map[string]bool{}, nil, nil, false)

				require.NoError(t, err)
				require.NotNil(t, res)
				assert.True(t, res.Processed)
				assert.Equal(t, mergedTx.ID, res.Transaction.ID)
				assert.Equal(t, 1, snapshotCalls)
				assert.Contains(t, logBuf.String(), "Failed to record pre-sync")
				if wm.splits != nil {
					assert.True(t, mc.updateSplitsCaled)
				} else {
					assert.True(t, mc.updateCalled)
				}
			})
		}
	}
}

func TestWalmartHandler_MixedOrderInlineRefund_SnapshotFailure(t *testing.T) {
	errSnap := errors.New("snapshot disk full")
	orderDate := time.Date(2026, time.January, 16, 0, 0, 0, 0, time.UTC)

	writeModes := []struct {
		name       string
		splits     []*monarch.TransactionSplit
		categoryID string
		notes      string
	}{
		{name: "single category", categoryID: "cat-1", notes: "Category 1"},
		{name: "split", splits: twoCategorySplits(-30, -20)},
	}

	for _, wm := range writeModes {
		t.Run("purchase committed and refund aborted/"+wm.name, func(t *testing.T) {
			order := &walmartTestOrder{
				id:            "WM-MIXED-1",
				date:          orderDate,
				total:         50.00,
				subtotal:      50.00,
				charges:       []float64{50.00},
				refundCharges: []float64{15.00},
				refundItems:   []providers.OrderItem{&walmartTestItem{name: "Returned Item", price: 15.00, quantity: 1}},
				items:         []providers.OrderItem{&walmartTestItem{name: "Item A", price: 50.00, quantity: 1}},
			}
			txs := []*monarch.Transaction{
				{ID: "wm-purchase-tx", Amount: -50.00, Date: walmartToMonarchDate(orderDate)},
				{ID: "wm-refund-tx", Amount: 15.00, Date: walmartToMonarchDate(orderDate)},
			}
			sp := &walmartTestSplitter{splits: wm.splits, categoryID: wm.categoryID, notes: wm.notes}
			mc := &walmartTestMonarch{}
			var snapTxIDs []string
			h := createTestWalmartHandler(t, sp, &walmartTestConsolidator{}, mc)
			h.SetSyncMetadata(SyncMetadataConfig{
				RecordSnapshot: func(_ context.Context, snap TransactionSnapshotData) error {
					snapTxIDs = append(snapTxIDs, snap.TransactionID)
					if snap.TransactionID == "wm-refund-tx" {
						return errSnap
					}
					return nil
				},
			})

			res, err := h.ProcessOrder(context.Background(), order, txs, map[string]bool{}, nil, nil, false)

			require.ErrorIs(t, err, errSnap)
			require.NotNil(t, res)
			assert.True(t, res.Processed, "purchase write must remain committed")
			assert.Equal(t, "wm-purchase-tx", res.Transaction.ID)
			assert.Empty(t, res.Refunds)
			assert.Equal(t, []string{"wm-purchase-tx", "wm-refund-tx"}, snapTxIDs)
			for _, call := range mc.updateCalls {
				assert.NotEqual(t, "wm-refund-tx", call.id, "refund must not be written when its snapshot fails")
			}
			if wm.splits != nil {
				assert.Equal(t, 1, mc.updateSplitsCount, "only purchase split should have been written")
			} else {
				assert.Equal(t, 1, mc.updateCount, "only purchase update should have been written")
			}
		})
	}
}

func TestWalmartHandler_ProcessRefundCharges_MultiCreditSnapshotFailure(t *testing.T) {
	errSnap := errors.New("snapshot disk full")
	orderDate := time.Date(2026, time.January, 17, 0, 0, 0, 0, time.UTC)
	order := &walmartTestOrder{
		id:    "WM-MULTIREF-1",
		date:  orderDate,
		total: 50.00,
		items: []providers.OrderItem{&walmartTestItem{name: "Item A", price: 50.00, quantity: 1}},
	}
	refundItems := []providers.OrderItem{&walmartTestItem{name: "Returned Item", price: 25.00, quantity: 1}}

	t.Run("first credit failure aborts with zero writes", func(t *testing.T) {
		txs := []*monarch.Transaction{
			{ID: "wm-r1", Amount: 12.00, Date: walmartToMonarchDate(orderDate)},
			{ID: "wm-r2", Amount: 13.00, Date: walmartToMonarchDate(orderDate)},
		}
		mc := &walmartTestMonarch{}
		h := createTestWalmartHandler(t, &walmartTestSplitter{categoryID: "cat-1", notes: "Cat 1"}, nil, mc)
		h.SetSyncMetadata(SyncMetadataConfig{
			RecordSnapshot: func(context.Context, TransactionSnapshotData) error { return errSnap },
		})

		refunds, _, err := h.processRefundCharges(context.Background(), order, txs, map[string]bool{}, nil, nil, []float64{12.00, 13.00}, refundItems, false, false)

		require.ErrorIs(t, err, errSnap)
		assert.Empty(t, refunds)
		assert.Equal(t, 0, mc.updateCount)
	})

	t.Run("second credit failure after first succeeds completes both", func(t *testing.T) {
		var logBuf bytes.Buffer
		txs := []*monarch.Transaction{
			{ID: "wm-r1", Amount: 12.00, Date: walmartToMonarchDate(orderDate)},
			{ID: "wm-r2", Amount: 13.00, Date: walmartToMonarchDate(orderDate)},
		}
		mc := &walmartTestMonarch{}
		h := NewWalmartHandler(testSnapshotMatcher(), nil, &walmartTestSplitter{categoryID: "cat-1", notes: "Cat 1"}, mc, testSnapshotLogger(&logBuf))
		h.SetSyncMetadata(SyncMetadataConfig{
			RequireSnapshot: true,
			RecordSnapshot: func(_ context.Context, snap TransactionSnapshotData) error {
				if snap.TransactionID == "wm-r2" {
					return errSnap
				}
				return nil
			},
		})

		refunds, _, err := h.processRefundCharges(context.Background(), order, txs, map[string]bool{}, nil, nil, []float64{12.00, 13.00}, refundItems, false, false)

		require.NoError(t, err)
		require.Len(t, refunds, 2)
		assert.Equal(t, 2, mc.updateCount)
		assert.Contains(t, logBuf.String(), "Failed to record pre-sync")
	})

	t.Run("already-split first credit still requires snapshot on first writable credit", func(t *testing.T) {
		txs := []*monarch.Transaction{
			{ID: "wm-r1", Amount: 12.00, Date: walmartToMonarchDate(orderDate), HasSplits: true},
			{ID: "wm-r2", Amount: 13.00, Date: walmartToMonarchDate(orderDate)},
		}
		mc := &walmartTestMonarch{}
		h := createTestWalmartHandler(t, &walmartTestSplitter{categoryID: "cat-1", notes: "Cat 1"}, nil, mc)
		h.SetSyncMetadata(SyncMetadataConfig{
			RecordSnapshot: func(context.Context, TransactionSnapshotData) error { return errSnap },
		})

		refunds, splitCredit, err := h.processRefundCharges(context.Background(), order, txs, map[string]bool{}, nil, nil, []float64{12.00, 13.00}, refundItems, false, false)

		require.ErrorIs(t, err, errSnap)
		assert.Empty(t, refunds)
		require.NotNil(t, splitCredit)
		assert.Equal(t, "wm-r1", splitCredit.ID)
		assert.Equal(t, 0, mc.updateCount)
	})
}
