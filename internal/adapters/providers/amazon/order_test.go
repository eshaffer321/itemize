package amazon

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOrder_GetFinalCharges_FilterNonBankTransactions(t *testing.T) {
	// Create an order with transactions
	parsedOrder := &ParsedOrder{
		ID:    "112-4559127-2161020",
		Date:  time.Now(),
		Total: 103.27,
		Transactions: []*ParsedTransaction{
			{
				Amount:      52.55,
				Description: "Prime Visa ****1211",
				Last4:       "1211",
				Type:        "charge",
				Date:        time.Now(),
			},
			{
				Amount:      50.72,
				Description: "Prime Visa ****1211",
				Last4:       "1211",
				Type:        "charge",
				Date:        time.Now(),
			},
			{
				Amount:      8.03,
				Description: "Amazon Visa points",
				Last4:       "", // No card digits = not a bank transaction
				Type:        "charge",
				Date:        time.Now(),
			},
		},
	}

	order := NewOrder(parsedOrder, nil)

	charges, err := order.GetFinalCharges()
	assert.NoError(t, err)

	// Should only return the two bank charges, not the points
	assert.Len(t, charges, 2, "Should filter out Amazon Visa points")
	assert.Contains(t, charges, 52.55)
	assert.Contains(t, charges, 50.72)
	assert.NotContains(t, charges, 8.03, "Should not include points transaction")
}

func TestOrder_GetFinalCharges_OnlyGiftCard(t *testing.T) {
	// Test order paid entirely with gift card
	parsedOrder := &ParsedOrder{
		ID:    "test-gift-card-order",
		Date:  time.Now(),
		Total: 50.00,
		Transactions: []*ParsedTransaction{
			{
				Amount:      50.00,
				Description: "Gift Card",
				Last4:       "", // No card digits
				Type:        "charge",
				Date:        time.Now(),
			},
		},
	}

	order := NewOrder(parsedOrder, nil)

	charges, err := order.GetFinalCharges()
	assert.ErrorIs(t, err, ErrGiftCardOrder, "Should return ErrGiftCardOrder when no bank charges found")
	assert.Nil(t, charges)
}

func TestOrder_GetFinalCharges_NoTransactions_ReturnsPending(t *testing.T) {
	// Test order with no transactions (not yet shipped/charged)
	parsedOrder := &ParsedOrder{
		ID:           "test-pending-order",
		Date:         time.Now(),
		Total:        50.00,
		Transactions: []*ParsedTransaction{}, // Empty - not charged yet
	}

	order := NewOrder(parsedOrder, nil)

	charges, err := order.GetFinalCharges()
	assert.Error(t, err, "Should return error when no transactions")
	assert.Nil(t, charges)
	assert.ErrorIs(t, err, ErrPaymentPending, "Should return ErrPaymentPending for orders not yet charged")
}

func TestOrder_GetFinalCharges_NilTransactions_ReturnsPending(t *testing.T) {
	// Test order with nil transactions slice
	parsedOrder := &ParsedOrder{
		ID:           "test-pending-order-nil",
		Date:         time.Now(),
		Total:        50.00,
		Transactions: nil, // Nil - not charged yet
	}

	order := NewOrder(parsedOrder, nil)

	charges, err := order.GetFinalCharges()
	assert.Error(t, err, "Should return error when no transactions")
	assert.Nil(t, charges)
	assert.ErrorIs(t, err, ErrPaymentPending, "Should return ErrPaymentPending for orders not yet charged")
}

func TestOrder_GetFinalChargesAndNonBankAmount_TransactionsUnavailable(t *testing.T) {
	cause := errors.New("upstream HTML parse glitch")
	parsedOrder := &ParsedOrder{
		ID:              "114-1234567-8901234",
		Date:            time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
		Total:           42.50,
		TransactionsErr: cause,
	}

	order := NewOrder(parsedOrder, nil)

	charges, err := order.GetFinalCharges()
	require.Error(t, err)
	assert.Nil(t, charges)
	assert.ErrorIs(t, err, ErrTransactionsUnavailable)
	assert.ErrorIs(t, err, cause)
	assert.NotErrorIs(t, err, ErrPaymentPending)

	nonBank, err := order.GetNonBankAmount()
	require.Error(t, err)
	assert.Zero(t, nonBank)
	assert.ErrorIs(t, err, ErrTransactionsUnavailable)
	assert.ErrorIs(t, err, cause)

	rawJSON, err := json.Marshal(order.GetRawData())
	require.NoError(t, err)
	assert.NotContains(t, string(rawJSON), "TransactionsErr")
}

func TestOrder_GetFinalCharges_SkipsRefunds(t *testing.T) {
	parsedOrder := &ParsedOrder{
		ID:    "test-with-refund",
		Date:  time.Now(),
		Total: 50.00,
		Transactions: []*ParsedTransaction{
			{
				Amount:      50.00,
				Description: "Prime Visa ****1211",
				Last4:       "1211",
				Type:        "charge",
				Date:        time.Now(),
			},
			{
				Amount:      25.00,
				Description: "Prime Visa ****1211",
				Last4:       "1211",
				Type:        "refund", // Should be skipped
				Date:        time.Now(),
			},
		},
	}

	order := NewOrder(parsedOrder, nil)

	charges, err := order.GetFinalCharges()
	assert.NoError(t, err)
	assert.Len(t, charges, 1, "Should skip refund transactions")
	assert.Equal(t, 50.00, charges[0])
}

func TestOrder_GetNonBankAmount_WithPoints(t *testing.T) {
	parsedOrder := &ParsedOrder{
		ID:    "112-4559127-2161020",
		Date:  time.Now(),
		Total: 111.30,
		Transactions: []*ParsedTransaction{
			{
				Amount: 52.55,
				Last4:  "1211",
				Type:   "charge",
			},
			{
				Amount: 50.72,
				Last4:  "1211",
				Type:   "charge",
			},
			{
				Amount:      8.03,
				Description: "Amazon Visa points",
				Last4:       "", // No card digits = non-bank
				Type:        "charge",
			},
		},
	}

	order := NewOrder(parsedOrder, nil)

	nonBankAmount, err := order.GetNonBankAmount()
	assert.NoError(t, err)
	assert.Equal(t, 8.03, nonBankAmount, "Should return points amount")
}

func TestOrder_GetNonBankAmount_NoNonBankPayments(t *testing.T) {
	parsedOrder := &ParsedOrder{
		ID:    "test-no-points",
		Date:  time.Now(),
		Total: 100.00,
		Transactions: []*ParsedTransaction{
			{
				Amount: 100.00,
				Last4:  "1211",
				Type:   "charge",
			},
		},
	}

	order := NewOrder(parsedOrder, nil)

	nonBankAmount, err := order.GetNonBankAmount()
	assert.NoError(t, err)
	assert.Equal(t, 0.0, nonBankAmount, "Should return 0 when no non-bank payments")
}

func TestOrder_GetNonBankAmount_GiftCardAndPoints(t *testing.T) {
	parsedOrder := &ParsedOrder{
		ID:    "test-gift-and-points",
		Date:  time.Now(),
		Total: 150.00,
		Transactions: []*ParsedTransaction{
			{
				Amount: 100.00,
				Last4:  "1211",
				Type:   "charge",
			},
			{
				Amount:      25.00,
				Description: "Gift Card",
				Last4:       "",
				Type:        "charge",
			},
			{
				Amount:      25.00,
				Description: "Amazon Visa points",
				Last4:       "",
				Type:        "charge",
			},
		},
	}

	order := NewOrder(parsedOrder, nil)

	nonBankAmount, err := order.GetNonBankAmount()
	assert.NoError(t, err)
	assert.Equal(t, 50.00, nonBankAmount, "Should sum gift card and points")
}

func TestOrder_GetNonBankAmount_SkipsRefunds(t *testing.T) {
	parsedOrder := &ParsedOrder{
		ID:    "test-with-refund",
		Date:  time.Now(),
		Total: 75.00,
		Transactions: []*ParsedTransaction{
			{
				Amount: 100.00,
				Last4:  "1211",
				Type:   "charge",
			},
			{
				Amount:      25.00,
				Description: "Gift Card",
				Last4:       "",
				Type:        "charge",
			},
			{
				Amount:      -50.00, // Refund - should be skipped
				Description: "Gift Card",
				Last4:       "",
				Type:        "refund",
			},
		},
	}

	order := NewOrder(parsedOrder, nil)

	nonBankAmount, err := order.GetNonBankAmount()
	assert.NoError(t, err)
	assert.Equal(t, 25.00, nonBankAmount, "Should skip refunds")
}

func TestOrder_GetItemsForChargeUsesLineTotalsForShipmentMatching(t *testing.T) {
	order := NewOrder(&ParsedOrder{
		Subtotal: 100,
		Tax:      6,
		Items: []*ParsedOrderItem{
			{Name: "Pair", Price: 80, Quantity: 2, SKU: "B0PAIR0001"},
			{Name: "Single", Price: 20, Quantity: 1, SKU: "B0SING0002"},
		},
		Shipments: []*ParsedShipment{
			{Items: []*ParsedOrderItem{{Name: "Pair", Price: 80, Quantity: 2, SKU: "B0PAIR0001"}}},
			{Items: []*ParsedOrderItem{{Name: "Single", Price: 20, Quantity: 1, SKU: "B0SING0002"}}},
		},
	}, nil)

	items := order.GetItemsForCharge(84.80)

	assert.Len(t, items, 1)
	assert.Equal(t, "Pair", items[0].GetName())
	assert.Equal(t, 80.0, items[0].GetPrice())
	assert.Equal(t, 2.0, items[0].GetQuantity())
	assert.Equal(t, "B0PAIR0001", items[0].GetSKU())
}

func TestOrder_GetFinalChargeDates_AlignedWithCharges(t *testing.T) {
	nov6 := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	nov11 := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
	order := NewOrder(&ParsedOrder{
		ID:    "112-8585165-6989818",
		Date:  time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC),
		Total: 492.65,
		Transactions: []*ParsedTransaction{
			{Amount: 74.19, Last4: "1211", Type: "refund", Date: nov11},
			{Amount: 198.19, Last4: "1211", Type: "charge", Date: nov11},
			{Amount: 5.00, Last4: "", Type: "charge", Date: nov6}, // points
			{Amount: 294.46, Last4: "1211", Type: "charge", Date: nov6},
		},
	}, nil)

	charges, err := order.GetFinalCharges()
	assert.NoError(t, err)
	assert.Equal(t, []float64{198.19, 294.46}, charges)
	assert.Equal(t, []time.Time{nov11, nov6}, order.GetFinalChargeDates())
}

func TestOrder_GetOrderReference(t *testing.T) {
	order := NewOrder(&ParsedOrder{ID: "112-8585165-6989818"}, nil)
	assert.Equal(t, "https://www.amazon.com/gp/css/order-details?orderID=112-8585165-6989818", order.GetOrderReference())

	assert.Equal(t, "", NewOrder(&ParsedOrder{ID: "  "}, nil).GetOrderReference())
	var nilOrder *Order
	assert.Equal(t, "", nilOrder.GetOrderReference())
}

func TestOrder_FullNonBankCoverage(t *testing.T) {
	t.Run("true when points cover subtotal+tax+shipping and total is zero", func(t *testing.T) {
		order := NewOrder(&ParsedOrder{
			Subtotal: 11.95,
			Tax:      0.72,
			Shipping: 0,
			Total:    0,
			Transactions: []*ParsedTransaction{
				{Amount: 12.67, Type: "charge", Last4: "", Description: "Reward points"},
			},
		}, nil)
		assert.True(t, order.FullNonBankCoverage())
	})

	t.Run("true when non-bank charges cover positive total within tolerance", func(t *testing.T) {
		order := NewOrder(&ParsedOrder{
			Total: 25.00,
			Transactions: []*ParsedTransaction{
				{Amount: 15.00, Type: "charge", Last4: "", Description: "Gift card"},
				{Amount: 9.99, Type: "charge", Last4: "", Description: "Reward points"},
			},
		}, nil)
		assert.True(t, order.FullNonBankCoverage())
	})

	t.Run("true for 2.01 non-bank against 2.02 expected (float64 cent rounding)", func(t *testing.T) {
		order := NewOrder(&ParsedOrder{
			Total: 2.02,
			Transactions: []*ParsedTransaction{
				{Amount: 2.01, Type: "charge", Last4: "", Description: "Gift card"},
			},
		}, nil)
		assert.True(t, order.FullNonBankCoverage())
	})

	t.Run("false when non-bank payment does not cover full total", func(t *testing.T) {
		order := NewOrder(&ParsedOrder{
			Subtotal: 33.19,
			Tax:      1.49,
			Shipping: 2.99,
			Total:    0,
			Transactions: []*ParsedTransaction{
				{Amount: 26.38, Type: "charge", Last4: "", Description: "Reward points"},
			},
		}, nil)
		assert.False(t, order.FullNonBankCoverage())
	})

	t.Run("false when a pending or non-charge transaction exists", func(t *testing.T) {
		order := NewOrder(&ParsedOrder{
			Total: 20.00,
			Transactions: []*ParsedTransaction{
				{Amount: 20.00, Type: "charge", Last4: "", Description: "Gift card"},
				{Amount: 5.00, Type: "pending", Last4: "", Description: "Pending adjustment"},
			},
		}, nil)
		assert.False(t, order.FullNonBankCoverage())
	})

	t.Run("false when any transaction carries card digits", func(t *testing.T) {
		order := NewOrder(&ParsedOrder{
			Total: 20.00,
			Transactions: []*ParsedTransaction{
				{Amount: 20.00, Type: "charge", Last4: "", Description: "Gift card"},
				{Amount: 5.00, Type: "refund", Last4: "1234", Description: "Card refund"},
			},
		}, nil)
		assert.False(t, order.FullNonBankCoverage())
	})

	t.Run("false when transactions unavailable or empty or nil order", func(t *testing.T) {
		var nilOrder *Order
		assert.False(t, nilOrder.FullNonBankCoverage())
		assert.False(t, NewOrder(&ParsedOrder{Total: 10}, nil).FullNonBankCoverage())
		assert.False(t, NewOrder(&ParsedOrder{
			Total:           10,
			TransactionsErr: assert.AnError,
			Transactions:    []*ParsedTransaction{{Amount: 10, Type: "charge"}},
		}, nil).FullNonBankCoverage())
	})
}
