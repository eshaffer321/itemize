package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	walmartprovider "github.com/eshaffer321/itemize/internal/adapters/providers/walmart"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	walmartclient "github.com/eshaffer321/walmart-client-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubLedgerStorage struct {
	saved      []*LedgerData
	syncRunIDs []int64
	err        error
}

func (s *stubLedgerStorage) SaveLedger(ledger *LedgerData, syncRunID int64) error {
	if s.err != nil {
		return s.err
	}
	s.saved = append(s.saved, ledger)
	s.syncRunIDs = append(s.syncRunIDs, syncRunID)
	return nil
}

type richTestItem struct {
	name, desc, sku, cat string
	price, qty           float64
}

func (r richTestItem) GetName() string        { return r.name }
func (r richTestItem) GetPrice() float64      { return r.price }
func (r richTestItem) GetQuantity() float64   { return r.qty }
func (r richTestItem) GetUnitPrice() float64  { return r.price / r.qty }
func (r richTestItem) GetDescription() string { return r.desc }
func (r richTestItem) GetSKU() string         { return r.sku }
func (r richTestItem) GetCategory() string    { return r.cat }

type refundErrorOrder struct {
	walmartTestOrder
	refundItemsErr error
}

func (r *refundErrorOrder) GetRefundItems() ([]providers.OrderItem, error) {
	if r.refundItemsErr != nil {
		return nil, r.refundItemsErr
	}
	return r.refundItems, nil
}

func TestWalmartHandler_ConvertToLedgerDataAndSaveLedger(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler := NewWalmartHandler(nil, nil, nil, nil, logger)

	storage := &stubLedgerStorage{}
	handler.SetLedgerStorage(storage, 42)
	assert.Equal(t, int64(42), handler.syncRunID)

	chargedAt := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	rawLedger := &walmartclient.OrderLedger{
		OrderID: "WM-123",
		PaymentMethods: []walmartclient.PaymentMethodCharges{
			{
				PaymentType:  "CREDITCARD",
				CardType:     "VISA",
				LastFour:     "1234",
				FinalCharges: []float64{25.50, -5.00},
				ChargedDates: []time.Time{chargedAt},
				TotalCharged: 20.50,
			},
			{
				PaymentType:  "GIFTCARD",
				FinalCharges: []float64{10.00},
				TotalCharged: 10.00,
			},
		},
	}
	wantRawJSON, err := json.Marshal(rawLedger)
	require.NoError(t, err)

	data := handler.convertToLedgerData("WM-123", rawLedger)
	require.NotNil(t, data)
	assert.Equal(t, "WM-123", data.OrderID)
	assert.Equal(t, "walmart", data.Provider)
	assert.True(t, data.IsValid)
	assert.InDelta(t, 30.50, data.TotalCharged, 0.001)
	assert.Equal(t, 2, data.ChargeCount)
	assert.True(t, data.HasRefunds)
	assert.Equal(t, "CREDITCARD,GIFTCARD", data.PaymentMethodTypes)
	require.Len(t, data.PaymentMethods, 2)
	assert.Equal(t, "CREDITCARD", data.PaymentMethods[0].PaymentType)
	assert.Equal(t, "VISA", data.PaymentMethods[0].CardType)
	assert.Equal(t, "1234", data.PaymentMethods[0].CardLastFour)
	assert.Equal(t, []float64{25.50, -5.00}, data.PaymentMethods[0].FinalCharges)
	assert.Equal(t, []time.Time{chargedAt}, data.PaymentMethods[0].ChargedDates)
	assert.InDelta(t, 20.50, data.PaymentMethods[0].TotalCharged, 0.001)
	assert.Equal(t, string(wantRawJSON), data.RawJSON)

	// Mutating the source ledger does not alias persisted slices.
	rawLedger.PaymentMethods[0].FinalCharges[0] = 999.99
	assert.Equal(t, 25.50, data.PaymentMethods[0].FinalCharges[0])

	// Nil ledger returns partial LedgerData safely.
	nilData := handler.convertToLedgerData("WM-NIL", nil)
	assert.Equal(t, "WM-NIL", nilData.OrderID)
	assert.Empty(t, nilData.PaymentMethods)
	assert.Empty(t, nilData.RawJSON)

	// Non-JSON-marshalable float (NaN) logs warning and returns early without panicking.
	unmarshalable := handler.convertToLedgerData("WM-NAN", &walmartclient.OrderLedger{
		OrderID: "WM-NAN",
		PaymentMethods: []walmartclient.PaymentMethodCharges{
			{PaymentType: "CREDITCARD", TotalCharged: math.NaN()},
		},
	})
	assert.Equal(t, "WM-NAN", unmarshalable.OrderID)
	assert.Empty(t, unmarshalable.RawJSON)
	assert.Empty(t, unmarshalable.PaymentMethods)

	// saveLedgerIfAvailable edge cases: non-walmartprovider order and zero-value provider order (nil raw ledger).
	handler.saveLedgerIfAvailable(&walmartTestOrder{id: "NON-PROVIDER"})
	handler.saveLedgerIfAvailable(&walmartprovider.Order{})
	assert.Empty(t, storage.saved)

	// Nil storage is a no-op.
	handlerNoStorage := NewWalmartHandler(nil, nil, nil, nil, logger)
	handlerNoStorage.saveLedgerIfAvailable(&walmartprovider.Order{})
}

func TestWalmartHandler_RefundViewsAndEdgeCases(t *testing.T) {
	handler := createTestWalmartHandler(t, nil, nil, nil)
	baseOrder := &walmartTestOrder{
		id:   "WM-REF",
		date: time.Now(),
	}

	// refundOrderView accessors
	rich := richTestItem{
		name:  "Coffee",
		desc:  "Ground roast",
		sku:   "SKU-9",
		cat:   "Grocery",
		price: 10.00,
		qty:   2,
	}
	view := newRefundOrderView(baseOrder, -12.00, []providers.OrderItem{rich})
	assert.Equal(t, "WM-REF#refund", view.GetID())
	assert.Equal(t, -12.00, view.GetTotal())
	assert.Equal(t, 12.00, view.GetSubtotal())
	assert.Equal(t, 0.0, view.GetTax())
	assert.Equal(t, 0.0, view.GetTip())
	assert.Equal(t, 0.0, view.GetFees())
	require.Len(t, view.GetItems(), 1)

	item := view.GetItems()[0]
	assert.Equal(t, "Coffee", item.GetName())
	assert.InDelta(t, 12.00, item.GetPrice(), 0.001)
	assert.Equal(t, 2.0, item.GetQuantity())
	assert.InDelta(t, 6.00, item.GetUnitPrice(), 0.001)
	assert.Equal(t, "Ground roast", item.GetDescription())
	assert.Equal(t, "SKU-9", item.GetSKU())
	assert.Equal(t, "Grocery", item.GetCategory())

	// Fallback item when original items are empty or zero-priced.
	emptyScaled := scaleRefundItems(nil, 7.50)
	require.Len(t, emptyScaled, 1)
	assert.Equal(t, "Walmart refund", emptyScaled[0].GetName())
	assert.Equal(t, 1.0, emptyScaled[0].GetQuantity())
	assert.Equal(t, 7.50, emptyScaled[0].GetUnitPrice())
	assert.Equal(t, "", emptyScaled[0].GetDescription())
	assert.Equal(t, "", emptyScaled[0].GetSKU())
	assert.Equal(t, "", emptyScaled[0].GetCategory())

	zeroScaled := scaleRefundItems([]providers.OrderItem{richTestItem{name: "Free", price: 0, qty: 0}}, 4.25)
	require.Len(t, zeroScaled, 1)
	assert.Equal(t, "Walmart refund", zeroScaled[0].GetName())

	zeroQtyItem := refundOrderItem{name: "Single", price: 5.00, quantity: 0}
	assert.Equal(t, 1.0, zeroQtyItem.GetQuantity())
	assert.Equal(t, 5.00, zeroQtyItem.GetUnitPrice())

	// getRefundCharges pending & error branches: ErrPaymentPending stays quiet while other errors propagate.
	refundErrCases := []struct {
		name      string
		err       error
		wantErr   bool
		wantLog   string
		forbidLog string
		wantLevel string
	}{
		{
			name:      "unwrapped ErrPaymentPending logs debug and returns nil",
			err:       walmartprovider.ErrPaymentPending,
			wantErr:   false,
			wantLog:   "No refund charges available for pending order",
			forbidLog: "Failed to get refund charges",
			wantLevel: "level=DEBUG",
		},
		{
			name:      "wrapped ErrPaymentPending logs debug and returns nil",
			err:       fmt.Errorf("order not yet charged (%w)", walmartprovider.ErrPaymentPending),
			wantErr:   false,
			wantLog:   "No refund charges available for pending order",
			forbidLog: "Failed to get refund charges",
			wantLevel: "level=DEBUG",
		},
		{
			name:      "plain payment pending text logs warn and returns wrapped error",
			err:       errors.New("payment pending"),
			wantErr:   true,
			wantLog:   "Failed to get refund charges",
			forbidLog: "No refund charges available for pending order",
			wantLevel: "level=WARN",
		},
		{
			name:      "network error logs warn and returns wrapped error",
			err:       errors.New("network error"),
			wantErr:   true,
			wantLog:   "Failed to get refund charges",
			forbidLog: "No refund charges available for pending order",
			wantLevel: "level=WARN",
		},
	}
	for _, tc := range refundErrCases {
		t.Run(tc.name, func(t *testing.T) {
			var logBuf bytes.Buffer
			logHandler := NewWalmartHandler(nil, nil, nil, nil, slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
			charges, err := logHandler.getRefundCharges(&walmartTestOrder{id: "P1", refundsErr: tc.err})
			assert.Nil(t, charges)
			if tc.wantErr {
				require.Error(t, err)
				assert.ErrorIs(t, err, tc.err)
			} else {
				require.NoError(t, err)
			}
			logs := logBuf.String()
			assert.Contains(t, logs, tc.wantLevel)
			assert.Contains(t, logs, tc.wantLog)
			assert.NotContains(t, logs, tc.forbidLog)
		})
	}

	// getRefundItems edge cases: count != 1 returns nil/nil; GetRefundItems errors propagate.
	items, err := handler.getRefundItems(baseOrder, 2)
	require.NoError(t, err)
	assert.Nil(t, items)

	itemsErr := errors.New("items failed")
	items, err = handler.getRefundItems(&refundErrorOrder{
		walmartTestOrder: *baseOrder,
		refundItemsErr:   itemsErr,
	}, 1)
	assert.Nil(t, items)
	require.Error(t, err)
	assert.ErrorIs(t, err, itemsErr)

	// processRefundOnlyOrder skipped when no refund items or no matching transaction
	res, err := handler.processRefundOnlyOrder(context.Background(), baseOrder, nil, map[string]bool{}, nil, nil, []float64{5.00}, nil, false)
	require.NoError(t, err)
	assert.True(t, res.Skipped)
	assert.Equal(t, "refund item not identified", res.SkipReason)

	res, err = handler.processRefundOnlyOrder(context.Background(), baseOrder, []*monarch.Transaction{}, map[string]bool{}, nil, nil, []float64{5.00}, []providers.OrderItem{rich}, false)
	require.NoError(t, err)
	assert.True(t, res.Skipped)
	assert.Equal(t, SkipReasonRefundNotPosted, res.SkipReason)
	assert.InDelta(t, -5.00, res.ExpectedAmount, 0.001)
}

type walmartOrderWithRef struct {
	walmartTestOrder
	ref string
}

func (w *walmartOrderWithRef) GetOrderReference() string {
	return w.ref
}

func TestWalmartOrderWrappers_ForwardOrderReference(t *testing.T) {
	base := &walmartOrderWithRef{
		walmartTestOrder: walmartTestOrder{id: "20001234567890"},
		ref:              "https://www.walmart.com/orders/20001234567890",
	}

	assert.Equal(t, base.ref, (&ledgerAmountOrder{Order: base, ledgerAmount: 10}).GetOrderReference())
	assert.Equal(t, base.ref, newRefundOrderView(base, 5.00, nil).GetOrderReference())
}

func TestWalmartHandler_SavesLedgerWhenPurchaseCommitsAndRefundFails(t *testing.T) {
	orderDate := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	makeProviderOrder := func(id string, charges []float64) *walmartprovider.Order {
		wmOrder := &walmartclient.Order{
			ID:        id,
			OrderDate: orderDate.Format(time.RFC3339),
			PriceDetails: &walmartclient.OrderPriceDetails{
				SubTotal:   &walmartclient.PriceLineItem{Value: 50.00},
				GrandTotal: &walmartclient.PriceLineItem{Value: 50.00},
			},
			Groups: []walmartclient.OrderGroup{{
				Items: []walmartclient.OrderItem{
					{
						ID:          "i1",
						Quantity:    1,
						ProductInfo: &walmartclient.ProductInfo{Name: "Blender"},
						PriceInfo:   &walmartclient.ItemPrice{LinePrice: &walmartclient.Price{Value: 35.00}},
					},
					{
						ID:          "i2",
						ReturnID:    "ret-1",
						Quantity:    1,
						ProductInfo: &walmartclient.ProductInfo{Name: "Kettle"},
						PriceInfo:   &walmartclient.ItemPrice{LinePrice: &walmartclient.Price{Value: 15.00}},
					},
				},
				Categories: []walmartclient.OrderCategory{{
					Items: []walmartclient.OrderItem{{
						ID:          "i2",
						ReturnID:    "ret-1",
						Quantity:    1,
						ProductInfo: &walmartclient.ProductInfo{Name: "Kettle"},
						PriceInfo:   &walmartclient.ItemPrice{LinePrice: &walmartclient.Price{Value: 15.00}},
					}},
				}},
			}},
		}
		ledger := &walmartclient.OrderLedger{
			OrderID: id,
			PaymentMethods: []walmartclient.PaymentMethodCharges{{
				PaymentType:  "CREDITCARD",
				FinalCharges: charges,
				TotalCharged: 35.00,
			}},
		}
		return walmartprovider.NewOrder(wmOrder, ledger, nil)
	}

	writeErr := errors.New("monarch refund write failed")
	txns := []*monarch.Transaction{
		{ID: "txn-purch", Amount: -50.00, Date: walmartToMonarchDate(orderDate)},
		{ID: "txn-ref", Amount: 15.00, Date: walmartToMonarchDate(orderDate.AddDate(0, 0, 1))},
	}

	t.Run("mixed order purchase commit + refund failure still persists ledger", func(t *testing.T) {
		ledgerStore := &stubLedgerStorage{}
		mc := &walmartTestMonarch{errByTxnID: map[string]error{"txn-ref": writeErr}}
		handler := createTestWalmartHandler(t, &walmartTestSplitter{categoryID: "cat_home", notes: "Home"}, nil, mc)
		handler.SetLedgerStorage(ledgerStore, 77)

		res, err := handler.ProcessOrder(context.Background(), makeProviderOrder("WM-LEDGER-PARTIAL", []float64{50.00, -15.00}), txns, map[string]bool{}, nil, nil, false)
		require.Error(t, err)
		assert.ErrorIs(t, err, writeErr)
		require.NotNil(t, res)
		assert.True(t, res.Processed)
		require.Len(t, ledgerStore.saved, 1, "committed purchase must still save its ledger snapshot")
		assert.Equal(t, "WM-LEDGER-PARTIAL", ledgerStore.saved[0].OrderID)
		assert.Equal(t, []int64{77}, ledgerStore.syncRunIDs)
	})

	t.Run("refund-only failure with nothing committed does not persist ledger", func(t *testing.T) {
		ledgerStore := &stubLedgerStorage{}
		mc := &walmartTestMonarch{errByTxnID: map[string]error{"txn-ref": writeErr}}
		handler := createTestWalmartHandler(t, &walmartTestSplitter{categoryID: "cat_home", notes: "Home"}, nil, mc)
		handler.SetLedgerStorage(ledgerStore, 78)

		res, err := handler.ProcessOrder(context.Background(), makeProviderOrder("WM-LEDGER-REF-FAIL", []float64{-15.00}), txns, map[string]bool{}, nil, nil, false)
		require.Error(t, err)
		assert.Nil(t, res)
		assert.Empty(t, ledgerStore.saved)
	})

	t.Run("dry-run never persists ledger even when purchase is processed", func(t *testing.T) {
		ledgerStore := &stubLedgerStorage{}
		handler := createTestWalmartHandler(t, &walmartTestSplitter{categoryID: "cat_home", notes: "Home"}, nil, &walmartTestMonarch{})
		handler.SetLedgerStorage(ledgerStore, 79)

		res, err := handler.ProcessOrder(context.Background(), makeProviderOrder("WM-LEDGER-DRY", []float64{50.00, -15.00}), txns, map[string]bool{}, nil, nil, true)
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.True(t, res.Processed)
		assert.Empty(t, ledgerStore.saved)
	})
}
