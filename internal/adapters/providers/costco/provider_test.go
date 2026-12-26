package costco

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	costcogo "github.com/eshaffer321/costco-go/pkg/costco"
	connectadapter "github.com/eshaffer321/itemize/internal/adapters/connect"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/domain/matcher"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestProvider(client costcoClient, logger *slog.Logger) *Provider {
	if logger == nil {
		logger = slog.Default()
	}
	return &Provider{
		client: client,
		logger: logger,
	}
}

func TestProvider_Interface(t *testing.T) {
	// Ensure Provider implements OrderProvider interface
	var _ providers.OrderProvider = (*Provider)(nil)
}

func TestProvider_Name(t *testing.T) {
	provider := &Provider{}
	assert.Equal(t, "costco", provider.Name())
}

func TestProvider_DisplayName(t *testing.T) {
	provider := &Provider{}
	assert.Equal(t, "Costco", provider.DisplayName())
}

func TestCostcoOrder_Interface(t *testing.T) {
	// Ensure CostcoOrder implements Order interface
	var _ providers.Order = (*CostcoOrder)(nil)
}

func TestCostcoOrder_Methods(t *testing.T) {
	testDate := time.Now()
	testItems := []providers.OrderItem{
		&CostcoOrderItem{
			name:     "Test Item",
			price:    10.99,
			quantity: 2,
		},
	}

	order := &CostcoOrder{
		id:           "TEST123",
		date:         testDate,
		total:        100.50,
		subtotal:     90.00,
		tax:          10.50,
		tip:          0,
		fees:         0,
		items:        testItems,
		providerName: "Costco",
		orderType:    "receipt",
	}

	assert.Equal(t, "TEST123", order.GetID())
	assert.Equal(t, testDate, order.GetDate())
	assert.Equal(t, 100.50, order.GetTotal())
	assert.Equal(t, 90.00, order.GetSubtotal())
	assert.Equal(t, 10.50, order.GetTax())
	assert.Equal(t, 0.0, order.GetTip())
	assert.Equal(t, 0.0, order.GetFees())
	assert.Equal(t, testItems, order.GetItems())
	assert.Equal(t, "Costco", order.GetProviderName())
}

func TestCostcoOrderItem_Interface(t *testing.T) {
	// Ensure CostcoOrderItem implements OrderItem interface
	var _ providers.OrderItem = (*CostcoOrderItem)(nil)
}

func TestCostcoOrderItem_Methods(t *testing.T) {
	item := &CostcoOrderItem{
		name:      "Kirkland Milk",
		price:     15.99,
		quantity:  3,
		unitPrice: 5.33,
		sku:       "KS12345",
		category:  "Dairy",
	}

	assert.Equal(t, "Kirkland Milk", item.GetName())
	assert.Equal(t, 15.99, item.GetPrice())
	assert.Equal(t, 3.0, item.GetQuantity())
	assert.Equal(t, 5.33, item.GetUnitPrice())
	assert.Equal(t, "KS12345", item.GetSKU())
	assert.Equal(t, "Dairy", item.GetCategory())
}

func TestConvertReceipt_DateParsing(t *testing.T) {
	provider := newTestProvider(nil, slog.Default())

	testCases := []struct {
		name                string
		transactionDate     string
		transactionDateTime string
		expectZero          bool
		wantDate            time.Time
	}{
		{
			name:            "Valid ISO date",
			transactionDate: "2025-09-05",
			wantDate:        time.Date(2025, 9, 5, 0, 0, 0, 0, time.UTC),
		},
		{
			name:                "Empty date with valid datetime",
			transactionDate:     "",
			transactionDateTime: "2025-09-05T13:23:00",
			wantDate:            time.Date(2025, 9, 5, 13, 23, 0, 0, time.UTC),
		},
		{
			name:                "Malformed date with valid datetime",
			transactionDate:     "not-a-date",
			transactionDateTime: "2025-09-05T13:23:00",
			wantDate:            time.Date(2025, 9, 5, 13, 23, 0, 0, time.UTC),
		},
		{
			name:                "TransactionDate takes precedence over distinct TransactionDateTime",
			transactionDate:     "2025-09-05",
			transactionDateTime: "2025-10-12T13:23:00",
			wantDate:            time.Date(2025, 9, 5, 0, 0, 0, 0, time.UTC),
		},
		{
			name:                "Both invalid returns zero time",
			transactionDate:     "invalid",
			transactionDateTime: "invalid",
			expectZero:          true,
		},
		{
			name:       "Both empty returns zero time",
			expectZero: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			receipt := &costcogo.Receipt{
				TransactionBarcode:  "TEST-DATE",
				TransactionDate:     tc.transactionDate,
				TransactionDateTime: tc.transactionDateTime,
				Total:               10.00,
				SubTotal:            10.00,
			}

			order := provider.convertReceipt(receipt, false)

			require.NotNil(t, order)
			got := order.GetDate()
			if tc.expectZero {
				assert.True(t, got.IsZero(), "expected zero date for unparseable receipt dates, got %v", got)
				return
			}
			assert.False(t, got.IsZero())
			assert.True(t, got.Equal(tc.wantDate), "expected %v, got %v", tc.wantDate, got)
			assert.Equal(t, time.UTC, got.Location())
		})
	}
}

func TestConvertReceipt_UnparseableDateNeverMatchesTodayCharge(t *testing.T) {
	provider := newTestProvider(nil, slog.Default())
	today := time.Now().UTC().Truncate(24 * time.Hour)
	txns := []*monarch.Transaction{
		{
			ID:     "costco-today",
			Amount: -42.50,
			Date:   monarch.Date{Time: today},
		},
	}
	m := matcher.NewMatcher(matcher.DefaultConfig())

	cases := []struct {
		name                string
		transactionDate     string
		transactionDateTime string
		wantZeroDate        bool
	}{
		{
			name:            "old valid date does not match today's charge",
			transactionDate: "2000-01-01",
			wantZeroDate:    false,
		},
		{
			name:            "unparseable date with empty datetime never matches today's charge",
			transactionDate: "unparseable",
			wantZeroDate:    true,
		},
		{
			name:         "both date and datetime empty never matches today's charge",
			wantZeroDate: true,
		},
		{
			name:                "both date and datetime invalid never matches today's charge",
			transactionDate:     "not-a-date",
			transactionDateTime: "also-not-a-date",
			wantZeroDate:        true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			receipt := &costcogo.Receipt{
				TransactionBarcode:  "TEST-MATCH",
				TransactionDate:     tc.transactionDate,
				TransactionDateTime: tc.transactionDateTime,
				Total:               42.50,
				SubTotal:            42.50,
				TenderArray:         []costcogo.Tender{{TenderDescription: "COSTCO VISA", AmountTender: 42.50}},
			}

			order := provider.convertReceipt(receipt, false)
			require.NotNil(t, order)
			assert.Equal(t, tc.wantZeroDate, order.GetDate().IsZero())

			res, err := m.FindMatch(order, txns, map[string]bool{})
			require.NoError(t, err)
			assert.Nil(t, res)
		})
	}
}

func TestProvider_NewProvider(t *testing.T) {
	// Test with nil logger
	provider := NewProvider(nil, "", nil)
	assert.NotNil(t, provider)
	assert.NotNil(t, provider.logger)
	assert.Equal(t, 3*time.Second, provider.rateLimit)

	// Test with custom logger
	customLogger := slog.Default().With(slog.String("test", "true"))
	provider2 := NewProvider(&config.Config{}, "", customLogger)
	assert.NotNil(t, provider2)
	assert.Equal(t, customLogger, provider2.logger)
	assert.Equal(t, 3*time.Second, provider2.rateLimit)
}

// TestConvertReceipt_DiscountNetting tests that discount line items are properly netted
// into their parent items instead of being returned as separate items
func TestConvertReceipt_DiscountNetting(t *testing.T) {
	logger := slog.Default()
	provider := newTestProvider(nil, logger)

	t.Run("single item with single discount", func(t *testing.T) {
		// Guacamole case: $13.99 item with $4.00 discount = $9.99 net
		receipt := &costcogo.Receipt{
			TransactionBarcode: "TEST123",
			TransactionDate:    "2025-10-20",
			Total:              9.99,
			SubTotal:           9.99,
			Taxes:              0.00,
			ItemArray: []costcogo.ReceiptItem{
				{
					ItemNumber:        "1553261",
					ItemDescription01: "GUAC BOWL",
					ItemDescription02: "",
					Amount:            13.99,
					Unit:              1,
				},
				{
					ItemNumber:        "363064",
					ItemDescription01: "/1553261", // References parent item
					ItemDescription02: "",
					Amount:            -4.00, // Discount
					Unit:              -1,
				},
			},
		}

		order := provider.convertReceipt(receipt, true)
		items := order.GetItems()

		// Should have only 1 item (guac with net amount)
		require.Len(t, items, 1, "Should only have 1 item after netting discount")

		// Verify the item has the net amount
		assert.Equal(t, "GUAC BOWL", items[0].GetName())
		assert.Equal(t, 9.99, items[0].GetPrice(), "Price should be net amount (13.99 - 4.00)")
		assert.Equal(t, "1553261", items[0].GetSKU())
	})

	t.Run("multiple items with multiple discounts", func(t *testing.T) {
		receipt := &costcogo.Receipt{
			TransactionBarcode: "TEST456",
			TransactionDate:    "2025-10-20",
			Total:              29.98,
			SubTotal:           29.98,
			Taxes:              0.00,
			ItemArray: []costcogo.ReceiptItem{
				{
					ItemNumber:        "111111",
					ItemDescription01: "ITEM A",
					Amount:            15.00,
					Unit:              1,
				},
				{
					ItemNumber:        "222222",
					ItemDescription01: "ITEM B",
					Amount:            20.00,
					Unit:              1,
				},
				{
					ItemNumber:        "999001",
					ItemDescription01: "/111111",
					Amount:            -5.00, // Discount on Item A
					Unit:              -1,
				},
				{
					ItemNumber:        "999002",
					ItemDescription01: "/222222",
					Amount:            -0.02, // Discount on Item B
					Unit:              -1,
				},
			},
		}

		order := provider.convertReceipt(receipt, true)
		items := order.GetItems()

		// Should have only 2 items (both with net amounts)
		require.Len(t, items, 2, "Should have 2 items after netting discounts")

		// Find items by name (order might vary)
		itemMap := make(map[string]providers.OrderItem)
		for _, item := range items {
			itemMap[item.GetName()] = item
		}

		assert.Equal(t, 10.00, itemMap["ITEM A"].GetPrice(), "Item A should be 15.00 - 5.00")
		assert.Equal(t, 19.98, itemMap["ITEM B"].GetPrice(), "Item B should be 20.00 - 0.02")
	})

	t.Run("multiple discounts on same item", func(t *testing.T) {
		// Edge case: One item with two discount line items
		receipt := &costcogo.Receipt{
			TransactionBarcode: "TEST789",
			TransactionDate:    "2025-10-20",
			Total:              8.00,
			SubTotal:           8.00,
			Taxes:              0.00,
			ItemArray: []costcogo.ReceiptItem{
				{
					ItemNumber:        "333333",
					ItemDescription01: "BULK ITEM",
					Amount:            15.00,
					Unit:              1,
				},
				{
					ItemNumber:        "999003",
					ItemDescription01: "/333333",
					Amount:            -5.00, // First discount
					Unit:              -1,
				},
				{
					ItemNumber:        "999004",
					ItemDescription01: "/333333",
					Amount:            -2.00, // Second discount
					Unit:              -1,
				},
			},
		}

		order := provider.convertReceipt(receipt, true)
		items := order.GetItems()

		// Should have only 1 item with both discounts applied
		require.Len(t, items, 1, "Should have 1 item with all discounts netted")
		assert.Equal(t, "BULK ITEM", items[0].GetName())
		assert.Equal(t, 8.00, items[0].GetPrice(), "Price should be 15.00 - 5.00 - 2.00")
	})

	t.Run("items without discounts", func(t *testing.T) {
		// Regular items with no discount line items
		receipt := &costcogo.Receipt{
			TransactionBarcode: "TEST101",
			TransactionDate:    "2025-10-20",
			Total:              25.00,
			SubTotal:           25.00,
			Taxes:              0.00,
			ItemArray: []costcogo.ReceiptItem{
				{
					ItemNumber:        "444444",
					ItemDescription01: "MILK",
					Amount:            5.00,
					Unit:              1,
				},
				{
					ItemNumber:        "555555",
					ItemDescription01: "BREAD",
					Amount:            3.50,
					Unit:              1,
				},
			},
		}

		order := provider.convertReceipt(receipt, true)
		items := order.GetItems()

		// Should have both items at full price
		require.Len(t, items, 2, "Should have 2 items")

		itemMap := make(map[string]providers.OrderItem)
		for _, item := range items {
			itemMap[item.GetName()] = item
		}

		assert.Equal(t, 5.00, itemMap["MILK"].GetPrice())
		assert.Equal(t, 3.50, itemMap["BREAD"].GetPrice())
	})

	t.Run("orphaned discount is skipped", func(t *testing.T) {
		// Discount line item with no matching parent (edge case)
		receipt := &costcogo.Receipt{
			TransactionBarcode: "TEST202",
			TransactionDate:    "2025-10-20",
			Total:              10.00,
			SubTotal:           10.00,
			Taxes:              0.00,
			ItemArray: []costcogo.ReceiptItem{
				{
					ItemNumber:        "666666",
					ItemDescription01: "CHICKEN",
					Amount:            10.00,
					Unit:              1,
				},
				{
					ItemNumber:        "999005",
					ItemDescription01: "/777777", // References non-existent item
					Amount:            -2.00,
					Unit:              -1,
				},
			},
		}

		order := provider.convertReceipt(receipt, true)
		items := order.GetItems()

		// Should only have the chicken, orphaned discount should be skipped
		require.Len(t, items, 1, "Should skip orphaned discount")
		assert.Equal(t, "CHICKEN", items[0].GetName())
		assert.Equal(t, 10.00, items[0].GetPrice(), "Price should not be affected by orphaned discount")
	})

	t.Run("discount with whitespace in reference", func(t *testing.T) {
		// Edge case: Discount description has space like "/ 1857091" instead of "/1857091"
		receipt := &costcogo.Receipt{
			TransactionBarcode: "TEST404",
			TransactionDate:    "2025-10-20",
			Total:              11.00,
			SubTotal:           11.00,
			Taxes:              0.00,
			ItemArray: []costcogo.ReceiptItem{
				{
					ItemNumber:        "1857091",
					ItemDescription01: "CHEESE",
					Amount:            14.00,
					Unit:              1,
				},
				{
					ItemNumber:        "363581",
					ItemDescription01: "/ 1857091", // Note the space after /
					Amount:            -3.00,
					Unit:              -1,
				},
			},
		}

		order := provider.convertReceipt(receipt, true)
		items := order.GetItems()

		// Should have 1 item with discount applied (whitespace trimmed)
		require.Len(t, items, 1, "Should have 1 item after netting discount with whitespace")
		assert.Equal(t, "CHEESE", items[0].GetName())
		assert.Equal(t, 11.00, items[0].GetPrice(), "Price should be 14.00 - 3.00")
	})

	t.Run("mixed scenario", func(t *testing.T) {
		// Realistic receipt: some items with discounts, some without
		receipt := &costcogo.Receipt{
			TransactionBarcode: "TEST303",
			TransactionDate:    "2025-10-20",
			Total:              44.97,
			SubTotal:           44.97,
			Taxes:              0.00,
			ItemArray: []costcogo.ReceiptItem{
				{
					ItemNumber:        "800001",
					ItemDescription01: "GUAC BOWL",
					Amount:            13.99,
					Unit:              1,
				},
				{
					ItemNumber:        "800002",
					ItemDescription01: "ORGANIC MILK",
					Amount:            6.99,
					Unit:              1,
				},
				{
					ItemNumber:        "800003",
					ItemDescription01: "ROTISSERIE CHICKEN",
					Amount:            4.99,
					Unit:              1,
				},
				{
					ItemNumber:        "800004",
					ItemDescription01: "TOILET PAPER",
					Amount:            23.00,
					Unit:              1,
				},
				{
					ItemNumber:        "999010",
					ItemDescription01: "/800001",
					Amount:            -4.00, // Guac discount
					Unit:              -1,
				},
			},
		}

		order := provider.convertReceipt(receipt, true)
		items := order.GetItems()

		// Should have 4 items (guac, milk, chicken, TP)
		require.Len(t, items, 4, "Should have 4 items after netting discount")

		itemMap := make(map[string]providers.OrderItem)
		for _, item := range items {
			itemMap[item.GetName()] = item
		}

		assert.Equal(t, 9.99, itemMap["GUAC BOWL"].GetPrice(), "Guac should be discounted")
		assert.Equal(t, 6.99, itemMap["ORGANIC MILK"].GetPrice(), "Milk at full price")
		assert.Equal(t, 4.99, itemMap["ROTISSERIE CHICKEN"].GetPrice(), "Chicken at full price")
		assert.Equal(t, 23.00, itemMap["TOILET PAPER"].GetPrice(), "TP at full price")
	})

	t.Run("discount references parent by description instead of item number", func(t *testing.T) {
		// Costco sometimes emits discount lines like "/AAA BATTERY" (description)
		// rather than "/1234567" (item number). The discount should still be applied.
		receipt := &costcogo.Receipt{
			TransactionBarcode: "TEST505",
			TransactionDate:    "2025-10-20",
			Total:              12.49,
			SubTotal:           12.49,
			Taxes:              0.00,
			ItemArray: []costcogo.ReceiptItem{
				{
					ItemNumber:        "379938",
					ItemDescription01: "AAA BATTERY",
					Amount:            14.99,
					Unit:              1,
				},
				{
					ItemNumber:        "999001",
					ItemDescription01: "/AAA BATTERY", // description ref, not item number
					Amount:            -2.50,
					Unit:              -1,
				},
			},
		}

		order := provider.convertReceipt(receipt, true)
		items := order.GetItems()

		require.Len(t, items, 1, "Should have 1 item after netting description-referenced discount")
		assert.Equal(t, "AAA BATTERY", items[0].GetName())
		assert.Equal(t, 12.49, items[0].GetPrice(), "Discount should be applied via description fallback")
	})

	t.Run("discount references parent by partial description substring", func(t *testing.T) {
		// Real receipts sometimes have the parent item named e.g. "AA/AAA BATTERY" but the
		// discount line references it as "/AAA BATTERY" — neither item-number nor exact
		// description match will succeed, so we need a substring/contains fallback.
		receipt := &costcogo.Receipt{
			TransactionBarcode: "TEST506",
			TransactionDate:    "2025-10-20",
			Total:              12.49,
			SubTotal:           12.49,
			Taxes:              0.00,
			ItemArray: []costcogo.ReceiptItem{
				{
					ItemNumber:        "379938",
					ItemDescription01: "AA/AAA BATTERY", // full name differs from discount ref
					Amount:            14.99,
					Unit:              1,
				},
				{
					ItemNumber:        "999001",
					ItemDescription01: "/AAA BATTERY", // partial description ref
					Amount:            -2.50,
					Unit:              -1,
				},
			},
		}

		order := provider.convertReceipt(receipt, true)
		items := order.GetItems()

		require.Len(t, items, 1, "Should have 1 item after netting partial-description-referenced discount")
		assert.Equal(t, "AA/AAA BATTERY", items[0].GetName())
		assert.Equal(t, 12.49, items[0].GetPrice(), "Discount should be applied via partial description fallback")
	})

	t.Run("/ MULTIPLE discount nets via FrenchItemDescription1", func(t *testing.T) {
		receipt := &costcogo.Receipt{
			TransactionBarcode: "21134300800682611201014",
			TransactionDate:    "2026-11-20",
			Total:              18.98,
			SubTotal:           18.98,
			Taxes:              0.00,
			ItemArray: []costcogo.ReceiptItem{
				{
					ItemNumber:           "1063232",
					ItemDescription01:    "KS EGG WHITE",
					ItemDepartmentNumber: 17,
					Amount:               10.99,
					Unit:                 1,
				},
				{
					ItemNumber:           "2054962",
					ItemDescription01:    "HOLIDAY DECO",
					ItemDepartmentNumber: 34,
					Amount:               9.99,
					Unit:                 1,
				},
				{
					ItemNumber:             "401402",
					ItemDescription01:      "/ MULTIPLE",
					FrenchItemDescription1: "/2054962",
					ItemDepartmentNumber:   34,
					Amount:                 -2.00,
					Unit:                   -1,
				},
			},
		}

		order := provider.convertReceipt(receipt, true)
		items := order.GetItems()

		require.Len(t, items, 2)
		assert.Equal(t, "KS EGG WHITE", items[0].GetName())
		assert.InDelta(t, 10.99, items[0].GetPrice(), 0.001)
		assert.Equal(t, "HOLIDAY DECO", items[1].GetName())
		assert.InDelta(t, 7.99, items[1].GetPrice(), 0.001)
	})

	t.Run("/ MULTIPLE discount without FrenchItemDescription1 falls back to preceding same-department item", func(t *testing.T) {
		receipt := &costcogo.Receipt{
			TransactionBarcode: "TEST507",
			TransactionDate:    "2026-11-20",
			Total:              7.99,
			SubTotal:           7.99,
			Taxes:              0.00,
			ItemArray: []costcogo.ReceiptItem{
				{
					ItemNumber:           "2054962",
					ItemDescription01:    "HOLIDAY DECO",
					ItemDepartmentNumber: 34,
					Amount:               9.99,
					Unit:                 1,
				},
				{
					ItemNumber:           "401402",
					ItemDescription01:    "/ MULTIPLE",
					ItemDepartmentNumber: 34,
					Amount:               -2.00,
					Unit:                 -1,
				},
			},
		}

		order := provider.convertReceipt(receipt, true)
		items := order.GetItems()

		require.Len(t, items, 1)
		assert.Equal(t, "HOLIDAY DECO", items[0].GetName())
		assert.InDelta(t, 7.99, items[0].GetPrice(), 0.001)
	})

	t.Run("truly orphaned discount reflected in subtotal is proportionally allocated", func(t *testing.T) {
		receipt := &costcogo.Receipt{
			TransactionBarcode: "TEST508",
			TransactionDate:    "2026-11-20",
			Total:              45.00,
			SubTotal:           45.00,
			Taxes:              0.00,
			ItemArray: []costcogo.ReceiptItem{
				{
					ItemNumber:        "111111",
					ItemDescription01: "ITEM A",
					Amount:            20.00,
					Unit:              1,
				},
				{
					ItemNumber:        "222222",
					ItemDescription01: "ITEM B",
					Amount:            30.00,
					Unit:              1,
				},
				{
					ItemNumber:        "999999",
					ItemDescription01: "/888888",
					Amount:            -5.00,
					Unit:              -1,
				},
			},
		}

		order := provider.convertReceipt(receipt, true)
		items := order.GetItems()

		require.Len(t, items, 2)
		assert.InDelta(t, 18.00, items[0].GetPrice(), 0.001)
		assert.InDelta(t, 27.00, items[1].GetPrice(), 0.001)
	})
}

func TestConvertReceipt_MixedTenderUsesCardAmount(t *testing.T) {
	logger := slog.Default()
	provider := newTestProvider(nil, logger)

	receipt := &costcogo.Receipt{
		TransactionBarcode: "MIXED123",
		TransactionDate:    "2026-05-09",
		Total:              150.00,
		SubTotal:           140.00,
		Taxes:              10.00,
		ItemArray: []costcogo.ReceiptItem{
			{
				ItemNumber:          "111111",
				ItemDescription01:   "ITEM A",
				Amount:              70.00,
				Unit:                1,
				ItemUnitPriceAmount: 70.00,
			},
			{
				ItemNumber:          "222222",
				ItemDescription01:   "ITEM B",
				Amount:              70.00,
				Unit:                1,
				ItemUnitPriceAmount: 70.00,
			},
		},
		TenderArray: []costcogo.Tender{
			{TenderDescription: "COSTCO VISA", AmountTender: 100.00},
			{TenderDescription: "CASH", AmountTender: 50.00},
		},
	}

	order := provider.convertReceipt(receipt, true)

	assert.InDelta(t, 100.00, order.GetTotal(), 0.001, "Order total should match the card charge, not the receipt total")
	assert.InDelta(t, 93.33, order.GetSubtotal(), 0.001, "Subtotal should be allocated to the card-paid portion")
	assert.InDelta(t, 6.67, order.GetTax(), 0.001, "Tax should be allocated to the card-paid portion")

	items := order.GetItems()
	require.Len(t, items, 2)
	assert.InDelta(t, 46.67, items[0].GetPrice(), 0.001)
	assert.InDelta(t, 46.67, items[0].GetUnitPrice(), 0.001)
	assert.InDelta(t, 46.67, items[1].GetPrice(), 0.001)
	assert.InDelta(t, 46.67, items[1].GetUnitPrice(), 0.001)
}

type capturedLogRecord struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

type captureLogHandler struct {
	mu      sync.Mutex
	records []capturedLogRecord
}

func (h *captureLogHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }

func (h *captureLogHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]any)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, capturedLogRecord{
		level: r.Level,
		msg:   r.Message,
		attrs: attrs,
	})
	return nil
}

func (h *captureLogHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *captureLogHandler) WithGroup(_ string) slog.Handler      { return h }

func (h *captureLogHandler) hasLevel(level slog.Level) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.records {
		if r.level == level {
			return true
		}
	}
	return false
}

func (h *captureLogHandler) findByLevel(level slog.Level) []capturedLogRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []capturedLogRecord
	for _, r := range h.records {
		if r.level == level {
			out = append(out, r)
		}
	}
	return out
}

func TestConvertReceipt_NonCardOnlyAndGuardrail(t *testing.T) {
	t.Run("100% known non-card tenders zero out order total", func(t *testing.T) {
		cases := []struct {
			name    string
			total   float64
			tenders []costcogo.Tender
		}{
			{
				name:  "100% Executive Rebate",
				total: 150.00,
				tenders: []costcogo.Tender{
					{TenderDescription: "EXEC REBATE", AmountTender: 150.00},
				},
			},
			{
				name:  "100% Executive Reward",
				total: 89.50,
				tenders: []costcogo.Tender{
					{TenderDescription: "2% REWARD", AmountTender: 89.50},
				},
			},
			{
				name:  "100% Costco Shop Card",
				total: 75.25,
				tenders: []costcogo.Tender{
					{TenderDescription: "COSTCO SHOP CARD", AmountTender: 75.25},
				},
			},
			{
				name:  "100% Gift Card",
				total: 60.00,
				tenders: []costcogo.Tender{
					{TenderDescription: "GIFT CARD", AmountTender: 60.00},
				},
			},
			{
				name:  "100% Visa Gift Card",
				total: 60.00,
				tenders: []costcogo.Tender{
					{TenderDescription: "VISA GIFT CARD", AmountTender: 60.00},
				},
			},
			{
				name:  "100% Cash with negative Change",
				total: 42.00,
				tenders: []costcogo.Tender{
					{TenderDescription: "CASH", AmountTender: 50.00},
					{TenderDescription: "CHANGE", AmountTender: -8.00},
				},
			},
			{
				name:  "100% Check",
				total: 100.00,
				tenders: []costcogo.Tender{
					{TenderDescription: "CHECK", AmountTender: 100.00},
				},
			},
			{
				name:  "TenderTypeName-only non-card tender",
				total: 55.00,
				tenders: []costcogo.Tender{
					{TenderDescription: "", TenderTypeName: "Shop Card", AmountTender: 55.00},
				},
			},
			{
				name:  "Combined Executive Rebate and Shop Card",
				total: 150.00,
				tenders: []costcogo.Tender{
					{TenderDescription: "EXEC REBATE", AmountTender: 100.00},
					{TenderDescription: "COSTCO SHOP CARD", AmountTender: 50.00},
				},
			},
			{
				name:  "Voided card tender plus Executive Rebate",
				total: 50.00,
				tenders: []costcogo.Tender{
					{TenderDescription: "COSTCO VISA", AmountTender: 50.00},
					{TenderDescription: "COSTCO VISA", AmountTender: -50.00},
					{TenderDescription: "EXEC REBATE", AmountTender: 50.00},
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				handler := &captureLogHandler{}
				provider := newTestProvider(nil, slog.New(handler))
				receipt := &costcogo.Receipt{
					TransactionBarcode: "NONCARD_" + tc.name,
					TransactionDate:    "2026-06-01",
					Total:              tc.total,
					SubTotal:           tc.total,
					Taxes:              0,
					ItemArray: []costcogo.ReceiptItem{
						{ItemNumber: "111", ItemDescription01: "GROCERY", Amount: tc.total, Unit: 1, ItemUnitPriceAmount: tc.total},
					},
					TenderArray: tc.tenders,
				}

				order := provider.convertReceipt(receipt, true)
				assert.True(t, order.nonCardOnly)
				assert.Equal(t, 0.0, order.GetTotal())
				assert.Equal(t, 0.0, order.GetSubtotal())
				assert.Equal(t, 0.0, order.GetTax())
				assert.False(t, handler.hasLevel(slog.LevelWarn))
			})
		}
	})

	t.Run("unrecognized positive tender logs warning and falls back to receipt total", func(t *testing.T) {
		cases := []struct {
			name    string
			tenders []costcogo.Tender
		}{
			{
				name: "single unrecognized tender",
				tenders: []costcogo.Tender{
					{TenderDescription: "COSTCO PAY", TenderTypeName: "WALLET", AmountTender: 120.00},
				},
			},
			{
				name: "mix of known non-card and unrecognized positive tender",
				tenders: []costcogo.Tender{
					{TenderDescription: "EXEC REBATE", AmountTender: 50.00},
					{TenderDescription: "MYSTERY PAY", AmountTender: 70.00},
				},
			},
			{
				name: "blank tender label with positive amount",
				tenders: []costcogo.Tender{
					{TenderDescription: "", TenderTypeName: "", AmountTender: 120.00},
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				handler := &captureLogHandler{}
				provider := newTestProvider(nil, slog.New(handler))
				receipt := &costcogo.Receipt{
					TransactionBarcode: "UNKNOWN123",
					TransactionDate:    "2026-06-01",
					Total:              120.00,
					SubTotal:           110.00,
					Taxes:              10.00,
					ItemArray: []costcogo.ReceiptItem{
						{ItemNumber: "111", ItemDescription01: "ITEM A", Amount: 110.00, Unit: 1, ItemUnitPriceAmount: 110.00},
					},
					TenderArray: tc.tenders,
				}

				order := provider.convertReceipt(receipt, true)
				assert.False(t, order.nonCardOnly)
				assert.InDelta(t, 120.00, order.GetTotal(), 0.001)
				assert.InDelta(t, 110.00, order.GetSubtotal(), 0.001)
				assert.InDelta(t, 10.00, order.GetTax(), 0.001)
				require.Len(t, order.GetItems(), 1)
				assert.InDelta(t, 110.00, order.GetItems()[0].GetPrice(), 0.001)

				warns := handler.findByLevel(slog.LevelWarn)
				require.Len(t, warns, 1)
				assert.Equal(t, "UNKNOWN123", warns[0].attrs["receipt_id"])
			})
		}
	})

	t.Run("recognized card plus unrecognized positive tender logs warning and uses card total", func(t *testing.T) {
		handler := &captureLogHandler{}
		provider := newTestProvider(nil, slog.New(handler))
		receipt := &costcogo.Receipt{
			TransactionBarcode: "CARD_PLUS_UNKNOWN",
			TransactionDate:    "2026-06-01",
			Total:              120.00,
			SubTotal:           120.00,
			TenderArray: []costcogo.Tender{
				{TenderDescription: "COSTCO VISA", AmountTender: 50.00},
				{TenderDescription: "MYSTERY PAY", AmountTender: 70.00},
			},
		}

		order := provider.convertReceipt(receipt, false)
		assert.False(t, order.nonCardOnly)
		assert.InDelta(t, 50.00, order.GetTotal(), 0.001)

		warns := handler.findByLevel(slog.LevelWarn)
		require.Len(t, warns, 1)
		assert.Equal(t, "CARD_PLUS_UNKNOWN", warns[0].attrs["receipt_id"])
	})

	t.Run("zero-amount non-card tender and empty TenderArray fall back without warning", func(t *testing.T) {
		cases := []struct {
			name    string
			tenders []costcogo.Tender
		}{
			{
				name: "zero-amount cash tender",
				tenders: []costcogo.Tender{
					{TenderDescription: "CASH", AmountTender: 0},
				},
			},
			{
				name:    "empty TenderArray",
				tenders: nil,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				handler := &captureLogHandler{}
				provider := newTestProvider(nil, slog.New(handler))
				receipt := &costcogo.Receipt{
					TransactionBarcode: "FALLBACK123",
					TransactionDate:    "2026-06-01",
					Total:              50.00,
					SubTotal:           50.00,
					Taxes:              0.00,
					TenderArray:        tc.tenders,
				}

				order := provider.convertReceipt(receipt, false)
				assert.False(t, order.nonCardOnly)
				assert.InDelta(t, 50.00, order.GetTotal(), 0.001)
				assert.False(t, handler.hasLevel(slog.LevelWarn))
			})
		}
	})
}

func TestConvertReceipt_PartialRebateAndShopCard(t *testing.T) {
	provider := newTestProvider(nil, slog.Default())

	t.Run("partial executive rebate pro-rates to card amount", func(t *testing.T) {
		receipt := &costcogo.Receipt{
			TransactionBarcode: "PARTIAL_REBATE",
			TransactionDate:    "2026-06-01",
			Total:              150.00,
			SubTotal:           140.00,
			Taxes:              10.00,
			ItemArray: []costcogo.ReceiptItem{
				{ItemNumber: "111", ItemDescription01: "ITEM A", Amount: 140.00, Unit: 1, ItemUnitPriceAmount: 140.00},
			},
			TenderArray: []costcogo.Tender{
				{TenderDescription: "COSTCO VISA", AmountTender: 90.00},
				{TenderDescription: "EXEC REBATE", AmountTender: 60.00},
			},
		}

		order := provider.convertReceipt(receipt, true)
		assert.InDelta(t, 90.00, order.GetTotal(), 0.001)
		assert.InDelta(t, 84.00, order.GetSubtotal(), 0.001)
		assert.InDelta(t, 6.00, order.GetTax(), 0.001)
		require.Len(t, order.GetItems(), 1)
		assert.InDelta(t, 84.00, order.GetItems()[0].GetPrice(), 0.001)
	})

	t.Run("partial shop card pro-rates to card amount", func(t *testing.T) {
		receipt := &costcogo.Receipt{
			TransactionBarcode: "PARTIAL_SHOPCARD",
			TransactionDate:    "2026-06-01",
			Total:              150.00,
			SubTotal:           140.00,
			Taxes:              10.00,
			TenderArray: []costcogo.Tender{
				{TenderDescription: "COSTCO VISA", AmountTender: 100.00},
				{TenderDescription: "COSTCO SHOP CARD", AmountTender: 50.00},
			},
		}

		order := provider.convertReceipt(receipt, false)
		assert.InDelta(t, 100.00, order.GetTotal(), 0.001)
	})
}

func TestConvertReceipt_AbbreviatedCardTenders(t *testing.T) {
	t.Run("abbreviated card tenders are recognized without warning", func(t *testing.T) {
		cases := []struct {
			name   string
			tender costcogo.Tender
		}{
			{
				name:   "VI Acct # (fuel/warehouse Visa)",
				tender: costcogo.Tender{TenderDescription: "VI Acct #", AmountTender: 48.87},
			},
			{
				name:   "lowercase vi acct #",
				tender: costcogo.Tender{TenderDescription: "vi acct #", AmountTender: 48.87},
			},
			{
				name:   "VI ACCT #1234",
				tender: costcogo.Tender{TenderDescription: "VI ACCT #1234", AmountTender: 48.87},
			},
			{
				name:   "VI #1234",
				tender: costcogo.Tender{TenderDescription: "VI #1234", AmountTender: 48.87},
			},
			{
				name:   "MC *5678",
				tender: costcogo.Tender{TenderDescription: "MC *5678", AmountTender: 48.87},
			},
			{
				name:   "VI ACCOUNT",
				tender: costcogo.Tender{TenderDescription: "VI ACCOUNT", AmountTender: 48.87},
			},
			{
				name:   "VI CARD",
				tender: costcogo.Tender{TenderDescription: "VI CARD", AmountTender: 48.87},
			},
			{
				name:   "VI CREDIT",
				tender: costcogo.Tender{TenderDescription: "VI CREDIT", AmountTender: 48.87},
			},
			{
				name:   "VI Acct.",
				tender: costcogo.Tender{TenderDescription: "VI Acct.", AmountTender: 48.87},
			},
			{
				name:   "VI Acct#1234 without space",
				tender: costcogo.Tender{TenderDescription: "VI Acct#1234", AmountTender: 48.87},
			},
			{
				name:   "VI-ACCT",
				tender: costcogo.Tender{TenderDescription: "VI-ACCT", AmountTender: 48.87},
			},
			{
				name:   "standalone VI",
				tender: costcogo.Tender{TenderDescription: "VI", AmountTender: 48.87},
			},
			{
				name:   "MC Acct #",
				tender: costcogo.Tender{TenderDescription: "MC Acct #", AmountTender: 48.87},
			},
			{
				name:   "AX Acct #",
				tender: costcogo.Tender{TenderDescription: "AX Acct #", AmountTender: 48.87},
			},
			{
				name:   "DS Acct #",
				tender: costcogo.Tender{TenderDescription: "DS Acct #", AmountTender: 48.87},
			},
			{
				name:   "DB Acct #",
				tender: costcogo.Tender{TenderDescription: "DB Acct #", AmountTender: 48.87},
			},
			{
				name:   "TenderTypeName-only VI Acct #",
				tender: costcogo.Tender{TenderTypeName: "VI Acct #", AmountTender: 48.87},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				handler := &captureLogHandler{}
				provider := newTestProvider(nil, slog.New(handler))
				receipt := &costcogo.Receipt{
					TransactionBarcode: "21134321029612612051614",
					TransactionDate:    "2026-12-05",
					Total:              48.87,
					SubTotal:           48.87,
					Taxes:              0.00,
					TenderArray:        []costcogo.Tender{tc.tender},
				}

				order := provider.convertReceipt(receipt, false)
				assert.False(t, order.nonCardOnly)
				assert.InDelta(t, 48.87, order.GetTotal(), 0.001)
				assert.False(t, handler.hasLevel(slog.LevelWarn), "expected no warning for recognized card tender %q", tc.name)
			})
		}
	})

	t.Run("mixed tender with VI Acct # and executive rebate pro-rates to card amount", func(t *testing.T) {
		handler := &captureLogHandler{}
		provider := newTestProvider(nil, slog.New(handler))
		receipt := &costcogo.Receipt{
			TransactionBarcode: "MIXED_VI_ACCT",
			TransactionDate:    "2026-12-05",
			Total:              100.00,
			SubTotal:           90.00,
			Taxes:              10.00,
			ItemArray: []costcogo.ReceiptItem{
				{ItemNumber: "111", ItemDescription01: "ITEM A", Amount: 90.00, Unit: 1, ItemUnitPriceAmount: 90.00},
			},
			TenderArray: []costcogo.Tender{
				{TenderDescription: "VI Acct #", AmountTender: 60.00},
				{TenderDescription: "EXEC REBATE", AmountTender: 40.00},
			},
		}

		order := provider.convertReceipt(receipt, true)
		assert.False(t, order.nonCardOnly)
		assert.InDelta(t, 60.00, order.GetTotal(), 0.001)
		assert.InDelta(t, 54.00, order.GetSubtotal(), 0.001)
		assert.InDelta(t, 6.00, order.GetTax(), 0.001)
		require.Len(t, order.GetItems(), 1)
		assert.InDelta(t, 54.00, order.GetItems()[0].GetPrice(), 0.001)
		assert.False(t, handler.hasLevel(slog.LevelWarn))
	})

	t.Run("abbreviated non-card tenders still classify as non-card", func(t *testing.T) {
		cases := []struct {
			name   string
			tender costcogo.Tender
		}{
			{
				name:   "VI GIFT CARD",
				tender: costcogo.Tender{TenderDescription: "VI GIFT CARD", AmountTender: 50.00},
			},
			{
				name:   "MC REWARD",
				tender: costcogo.Tender{TenderDescription: "MC REWARD", AmountTender: 50.00},
			},
			{
				name:   "VI SHOP CARD",
				tender: costcogo.Tender{TenderDescription: "VI SHOP CARD", AmountTender: 50.00},
			},
			{
				name:   "VI ACCT REBATE (non-card precedence over VI ACCT)",
				tender: costcogo.Tender{TenderDescription: "VI ACCT REBATE", AmountTender: 50.00},
			},
			{
				name:   "VI Acct # with GIFT CARD TenderTypeName",
				tender: costcogo.Tender{TenderDescription: "VI Acct #", TenderTypeName: "GIFT CARD", AmountTender: 50.00},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				handler := &captureLogHandler{}
				provider := newTestProvider(nil, slog.New(handler))
				receipt := &costcogo.Receipt{
					TransactionBarcode: "NONCARD_ABBREV",
					TransactionDate:    "2026-12-05",
					Total:              50.00,
					SubTotal:           50.00,
					TenderArray:        []costcogo.Tender{tc.tender},
				}

				order := provider.convertReceipt(receipt, false)
				assert.True(t, order.nonCardOnly)
				assert.Equal(t, 0.0, order.GetTotal())
				assert.False(t, handler.hasLevel(slog.LevelWarn))
			})
		}
	})

	t.Run("unrelated words containing card abbreviations stay unrecognized", func(t *testing.T) {
		for _, desc := range []string{"SERVICE ACCT #", "DIVIDEND", "VI MYSTERY"} {
			t.Run(desc, func(t *testing.T) {
				handler := &captureLogHandler{}
				provider := newTestProvider(nil, slog.New(handler))
				receipt := &costcogo.Receipt{
					TransactionBarcode: "UNKNOWN_SUBSTR",
					TransactionDate:    "2026-12-05",
					Total:              50.00,
					SubTotal:           50.00,
					TenderArray: []costcogo.Tender{{
						TenderDescription: desc,
						TenderTypeCode:    "099",
						AmountTender:      50.00,
					}},
				}

				order := provider.convertReceipt(receipt, false)
				assert.False(t, order.nonCardOnly)
				assert.InDelta(t, 50.00, order.GetTotal(), 0.001)
				warns := handler.findByLevel(slog.LevelWarn)
				require.Len(t, warns, 1, "expected warning for unrecognized tender %q", desc)
				assert.Equal(t, []string{desc + " [code=099]"}, warns[0].attrs["tenders"])
			})
		}
	})
}

func TestFormatTenderLabel(t *testing.T) {
	assert.Equal(t, "COSTCO PAY (WALLET)", formatTenderLabel(costcogo.Tender{
		TenderDescription: "COSTCO PAY",
		TenderTypeName:    "WALLET",
	}))
	assert.Equal(t, "COSTCO PAY", formatTenderLabel(costcogo.Tender{
		TenderDescription: "COSTCO PAY",
		TenderTypeName:    "costco pay",
	}))
	assert.Equal(t, "WALLET", formatTenderLabel(costcogo.Tender{
		TenderDescription: "   ",
		TenderTypeName:    "WALLET",
	}))
	assert.Equal(t, "COSTCO PAY (WALLET) [code=099/CP]", formatTenderLabel(costcogo.Tender{
		TenderDescription: "COSTCO PAY",
		TenderTypeName:    "WALLET",
		TenderTypeCode:    "099",
		TenderSubTypeCode: "CP",
	}))
	assert.Equal(t, "MYSTERY [code=099]", formatTenderLabel(costcogo.Tender{
		TenderDescription: "MYSTERY",
		TenderTypeCode:    "099",
	}))
	assert.Equal(t, "MYSTERY [subtype=XX]", formatTenderLabel(costcogo.Tender{
		TenderDescription: "MYSTERY",
		TenderSubTypeCode: "XX",
	}))
	assert.Equal(t, "<empty> [code=099]", formatTenderLabel(costcogo.Tender{
		TenderTypeCode: "099",
	}))
	assert.Equal(t, "<empty>", formatTenderLabel(costcogo.Tender{
		TenderDescription: "  ",
		TenderTypeName:    "\t",
	}))
}

type onlinePageRequest struct {
	pageNumber int
	pageSize   int
}

type fakeCostcoClient struct {
	receipts    *costcogo.ReceiptsWithCountsResponse
	details     map[string]*costcogo.Receipt
	online      *costcogo.OnlineOrdersResponse
	onlinePages func(ctx context.Context, startDate, endDate string, pageNumber, pageSize int) (*costcogo.OnlineOrdersResponse, error)

	onlineErr   error
	receiptsErr error
	detailErrs  map[string]error

	onlineCalls    int
	onlineRequests []onlinePageRequest
	receiptsCalls  int
	detailCalls    []string
}

func (f *fakeCostcoClient) GetOnlineOrders(ctx context.Context, startDate, endDate string, pageNumber, pageSize int) (*costcogo.OnlineOrdersResponse, error) {
	f.onlineCalls++
	f.onlineRequests = append(f.onlineRequests, onlinePageRequest{pageNumber: pageNumber, pageSize: pageSize})
	if f.onlinePages != nil {
		return f.onlinePages(ctx, startDate, endDate, pageNumber, pageSize)
	}
	if f.onlineErr != nil {
		return nil, f.onlineErr
	}
	if f.online != nil {
		return f.online, nil
	}
	return &costcogo.OnlineOrdersResponse{}, nil
}

func (f *fakeCostcoClient) GetReceipts(_ context.Context, _, _, _, _ string) (*costcogo.ReceiptsWithCountsResponse, error) {
	f.receiptsCalls++
	if f.receiptsErr != nil {
		return nil, f.receiptsErr
	}
	if f.receipts != nil {
		return f.receipts, nil
	}
	return &costcogo.ReceiptsWithCountsResponse{}, nil
}

func (f *fakeCostcoClient) GetReceiptDetail(_ context.Context, barcode, _ string) (*costcogo.Receipt, error) {
	f.detailCalls = append(f.detailCalls, barcode)
	if err, ok := f.detailErrs[barcode]; ok {
		return nil, err
	}
	if r, ok := f.details[barcode]; ok {
		return r, nil
	}
	return nil, assert.AnError
}

func TestProvider_FetchReceipts_SkipsNonCardReceipts(t *testing.T) {
	summaryReceipts := []costcogo.Receipt{
		{
			TransactionBarcode: "VISA_001",
			TransactionDate:    "2026-06-01",
			Total:              45.00,
			SubTotal:           42.00,
			Taxes:              3.00,
			TenderArray:        []costcogo.Tender{{TenderDescription: "COSTCO VISA", AmountTender: 45.00}},
		},
		{
			TransactionBarcode: "PARTIAL_002",
			TransactionDate:    "2026-06-02",
			Total:              150.00,
			SubTotal:           140.00,
			Taxes:              10.00,
			TenderArray: []costcogo.Tender{
				{TenderDescription: "COSTCO VISA", AmountTender: 90.00},
				{TenderDescription: "EXEC REBATE", AmountTender: 60.00},
			},
		},
		{
			TransactionBarcode: "REBATE_003",
			TransactionDate:    "2026-06-03",
			Total:              120.00,
			SubTotal:           120.00,
			TenderArray:        []costcogo.Tender{{TenderDescription: "EXEC REBATE", AmountTender: 120.00}},
		},
		{
			TransactionBarcode: "SHOPCARD_004",
			TransactionDate:    "2026-06-04",
			Total:              65.00,
			SubTotal:           65.00,
			TenderArray:        []costcogo.Tender{{TenderDescription: "COSTCO SHOP CARD", AmountTender: 65.00}},
		},
		{
			TransactionBarcode: "CASH_005",
			TransactionDate:    "2026-06-05",
			Total:              32.00,
			SubTotal:           32.00,
			TenderArray: []costcogo.Tender{
				{TenderDescription: "CASH", AmountTender: 40.00},
				{TenderDescription: "CHANGE", AmountTender: -8.00},
			},
		},
		{
			TransactionBarcode: "UNKNOWN_006",
			TransactionDate:    "2026-06-06",
			Total:              88.00,
			SubTotal:           80.00,
			Taxes:              8.00,
			TenderArray:        []costcogo.Tender{{TenderDescription: "COSTCO PAY", TenderTypeName: "WALLET", AmountTender: 88.00}},
		},
	}

	details := make(map[string]*costcogo.Receipt, len(summaryReceipts))
	for i := range summaryReceipts {
		copyReceipt := summaryReceipts[i]
		copyReceipt.ItemArray = []costcogo.ReceiptItem{
			{ItemNumber: "ITEM1", ItemDescription01: "ITEM", Amount: copyReceipt.SubTotal, Unit: 1, ItemUnitPriceAmount: copyReceipt.SubTotal},
		}
		details[copyReceipt.TransactionBarcode] = &copyReceipt
	}

	for _, includeDetails := range []bool{true, false} {
		name := "IncludeDetails=false"
		if includeDetails {
			name = "IncludeDetails=true"
		}
		t.Run(name, func(t *testing.T) {
			handler := &captureLogHandler{}
			provider := &Provider{
				client: &fakeCostcoClient{
					receipts: &costcogo.ReceiptsWithCountsResponse{Receipts: summaryReceipts},
					details:  details,
				},
				logger: slog.New(handler),
			}

			orders, partialErrors, err := provider.fetchReceipts(context.Background(), provider.client, providers.FetchOptions{
				StartDate:      time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
				EndDate:        time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC),
				IncludeDetails: includeDetails,
			})
			require.NoError(t, err)
			assert.Empty(t, partialErrors)
			require.Len(t, orders, 3)

			assert.Equal(t, "VISA_001", orders[0].GetID())
			assert.InDelta(t, 45.00, orders[0].GetTotal(), 0.001)
			assert.Equal(t, "PARTIAL_002", orders[1].GetID())
			assert.InDelta(t, 90.00, orders[1].GetTotal(), 0.001)
			assert.Equal(t, "UNKNOWN_006", orders[2].GetID())
			assert.InDelta(t, 88.00, orders[2].GetTotal(), 0.001)

			infos := handler.findByLevel(slog.LevelInfo)
			require.Len(t, infos, 3)

			warns := handler.findByLevel(slog.LevelWarn)
			require.Len(t, warns, 1)
			assert.Equal(t, "UNKNOWN_006", warns[0].attrs["receipt_id"])
		})
	}
}

func TestProvider_GetOrderDetails_NonCardReceipt(t *testing.T) {
	client := &fakeCostcoClient{
		details: map[string]*costcogo.Receipt{
			"21134300800682611201014": {
				TransactionBarcode: "21134300800682611201014",
				TransactionDate:    "2026-06-03",
				Total:              120.00,
				SubTotal:           120.00,
				TenderArray:        []costcogo.Tender{{TenderDescription: "EXEC REBATE", AmountTender: 120.00}},
			},
			"21134300800682611201015": {
				TransactionBarcode: "21134300800682611201015",
				TransactionDate:    "2026-06-03",
				Total:              50.00,
				SubTotal:           50.00,
				TenderArray:        []costcogo.Tender{{TenderDescription: "COSTCO VISA", AmountTender: 50.00}},
			},
		},
	}

	provider := &Provider{
		client: client,
		logger: slog.Default(),
	}

	order, err := provider.GetOrderDetails(context.Background(), "21134300800682611201014")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrNonCardReceipt)
	assert.Nil(t, order)

	order, err = provider.GetOrderDetails(context.Background(), "21134300800682611201015")
	require.NoError(t, err)
	require.NotNil(t, order)
	assert.InDelta(t, 50.00, order.GetTotal(), 0.001)
}

func TestCostcoOrder_GetOrderReference(t *testing.T) {
	assert.Equal(t, "Order #987654321", (&CostcoOrder{id: "987654321", orderType: "online"}).GetOrderReference())
	assert.Equal(t, "Receipt #21134300800682611201015", (&CostcoOrder{id: "21134300800682611201015", orderType: "receipt"}).GetOrderReference())
	assert.Equal(t, "", (&CostcoOrder{id: "  ", orderType: "online"}).GetOrderReference())

	var nilOrder *CostcoOrder
	assert.Equal(t, "", nilOrder.GetOrderReference())
}

func TestProvider_FetchOrders_LookupFailures(t *testing.T) {
	authErr := &costcogo.AuthError{StatusCode: 401, Description: "token expired"}
	netErr := errors.New("connection reset by peer")
	receipts := &costcogo.ReceiptsWithCountsResponse{
		Receipts: []costcogo.Receipt{{
			TransactionBarcode: "VISA_001",
			DocumentType:       "WarehouseReceipts",
			TransactionDate:    "2026-12-01",
			Total:              10,
			TenderArray:        []costcogo.Tender{{TenderDescription: "VISA", TenderTypeName: "VISA"}},
		}},
	}
	online := &costcogo.OnlineOrdersResponse{
		BCOrders: []costcogo.OnlineOrder{{OrderNumber: "ONLINE_1", OrderPlacedDate: "2026-12-01"}},
	}
	opts := providers.FetchOptions{
		StartDate: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		EndDate:   time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
	}

	tests := []struct {
		name        string
		client      *fakeCostcoClient
		wantCount   int
		wantErr     bool
		wantPartial []error // each PartialErrors entry must wrap the matching error
	}{
		{name: "both succeed with no data returns empty and nil", client: &fakeCostcoClient{}},
		{name: "both succeed with data has no partial errors", client: &fakeCostcoClient{online: online, receipts: receipts}, wantCount: 2},
		{name: "both fail returns an error", client: &fakeCostcoClient{onlineErr: authErr, receiptsErr: authErr}, wantErr: true},
		{name: "online fails, receipts kept", client: &fakeCostcoClient{onlineErr: netErr, receipts: receipts}, wantCount: 1, wantPartial: []error{netErr}},
		{name: "receipts fail, online kept", client: &fakeCostcoClient{receiptsErr: netErr, online: online}, wantCount: 1, wantPartial: []error{netErr}},
		{name: "receipts auth failure fails fast even when online succeeds", client: &fakeCostcoClient{receiptsErr: authErr, online: online}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Provider{client: tt.client, logger: slog.Default()}
			fetchResult, err := p.FetchOrders(context.Background(), opts)
			orders := fetchResult.Orders
			if tt.wantErr {
				require.Error(t, err)
				assert.Empty(t, orders)
				assert.Empty(t, fetchResult.PartialErrors, "a fatal fetch must not also report partial errors")
				return
			}
			require.NoError(t, err)
			assert.Len(t, orders, tt.wantCount)
			require.Len(t, fetchResult.PartialErrors, len(tt.wantPartial))
			for i, want := range tt.wantPartial {
				assert.ErrorIs(t, fetchResult.PartialErrors[i], want)
			}
		})
	}

	t.Run("max orders truncation keeps the partial failure", func(t *testing.T) {
		p := &Provider{client: &fakeCostcoClient{receiptsErr: netErr, online: &costcogo.OnlineOrdersResponse{
			BCOrders: []costcogo.OnlineOrder{
				{OrderNumber: "ONLINE_1", OrderPlacedDate: "2026-12-01"},
				{OrderNumber: "ONLINE_2", OrderPlacedDate: "2026-12-02"},
			},
		}}, logger: slog.Default()}
		capped := opts
		capped.MaxOrders = 1
		fetchResult, err := p.FetchOrders(context.Background(), capped)
		require.NoError(t, err)
		assert.Len(t, fetchResult.Orders, 1)
		require.Len(t, fetchResult.PartialErrors, 1)
		assert.ErrorIs(t, fetchResult.PartialErrors[0], netErr)
	})

	t.Run("partial failures are not logged by the provider", func(t *testing.T) {
		var buf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		p := &Provider{client: &fakeCostcoClient{receiptsErr: netErr, online: online}, logger: logger}
		_, err := p.FetchOrders(context.Background(), opts)
		require.NoError(t, err)
		assert.NotContains(t, buf.String(), "level=ERROR", "the orchestrator is the only logger of a partial failure")
	})

	t.Run("both failures stay classifiable", func(t *testing.T) {
		client := &fakeCostcoClient{onlineErr: netErr, receiptsErr: authErr}
		p := &Provider{
			client: client,
			logger: slog.Default(),
		}
		_, err := p.FetchOrders(context.Background(), opts)
		require.Error(t, err)
		assert.Equal(t, 1, client.onlineCalls)
		assert.Equal(t, 1, client.receiptsCalls, "non-auth online failure must still try receipts")
		assert.ErrorIs(t, err, netErr)
		assert.ErrorIs(t, err, costcogo.ErrAuth)
		assert.Contains(t, err.Error(), "failed to get online orders")
		assert.Contains(t, err.Error(), "failed to get receipts")
	})
}

func TestProvider_FetchOrders_FailFast(t *testing.T) {
	opts := providers.FetchOptions{
		StartDate: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		EndDate:   time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
	}

	cases := []struct {
		name           string
		makeCtx        func() (context.Context, context.CancelFunc)
		onlineErr      error
		wantErr        error
		wantOnlineWrap bool
	}{
		{
			name:           "auth error fails fast without calling receipts",
			onlineErr:      &costcogo.AuthError{StatusCode: 401, Description: "token expired"},
			wantErr:        costcogo.ErrAuth,
			wantOnlineWrap: true,
		},
		{
			name:           "context canceled fails fast without calling receipts",
			onlineErr:      context.Canceled,
			wantErr:        context.Canceled,
			wantOnlineWrap: true,
		},
		{
			name: "caller deadline exceeded fails fast without calling receipts",
			makeCtx: func() (context.Context, context.CancelFunc) {
				return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			},
			onlineErr:      context.DeadlineExceeded,
			wantErr:        context.DeadlineExceeded,
			wantOnlineWrap: true,
		},
		{
			name: "caller deadline exceeded overrides non-context online error",
			makeCtx: func() (context.Context, context.CancelFunc) {
				return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			},
			onlineErr: errors.New("unexpected EOF"),
			wantErr:   context.DeadlineExceeded,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.makeCtx != nil {
				var cancel context.CancelFunc
				ctx, cancel = tc.makeCtx()
				defer cancel()
			}
			handler := &captureLogHandler{}
			client := &fakeCostcoClient{
				onlineErr:   tc.onlineErr,
				receiptsErr: errors.New("should not be called"),
			}
			p := &Provider{client: client, logger: slog.New(handler)}

			res, err := p.FetchOrders(ctx, opts)
			require.Error(t, err)
			assert.ErrorIs(t, err, tc.wantErr)
			assert.Equal(t, errors.Is(tc.wantErr, costcogo.ErrAuth), IsAuthError(err))
			assert.Empty(t, res.Orders)
			assert.Empty(t, res.PartialErrors)
			assert.Equal(t, 1, client.onlineCalls)
			assert.Equal(t, 0, client.receiptsCalls, "GetReceipts must not be called after a fail-fast online error")
			if tc.wantOnlineWrap {
				assert.Contains(t, err.Error(), "failed to get online orders")
			}
			assert.NotContains(t, err.Error(), "failed to get receipts")
			assert.False(t, handler.hasLevel(slog.LevelError), "provider must not log ERROR when returning a fetch error")
		})
	}

	t.Run("per-request timeout while caller ctx is live still calls receipts", func(t *testing.T) {
		client := &fakeCostcoClient{
			onlineErr: context.DeadlineExceeded,
			receipts: &costcogo.ReceiptsWithCountsResponse{
				Receipts: []costcogo.Receipt{{
					TransactionBarcode: "VISA_002",
					DocumentType:       "WarehouseReceipts",
					TransactionDate:    "2026-12-02",
					Total:              25,
					TenderArray:        []costcogo.Tender{{TenderDescription: "VISA", TenderTypeName: "VISA"}},
				}},
			},
		}
		p := &Provider{client: client, logger: slog.Default()}

		res, err := p.FetchOrders(context.Background(), opts)
		require.NoError(t, err)
		assert.Equal(t, 1, client.onlineCalls)
		assert.Equal(t, 1, client.receiptsCalls)
		require.Len(t, res.Orders, 1)
		require.Len(t, res.PartialErrors, 1)
		assert.ErrorIs(t, res.PartialErrors[0], context.DeadlineExceeded)
	})

	t.Run("non-auth online error still calls receipts", func(t *testing.T) {
		netErr := errors.New("connection reset by peer")
		client := &fakeCostcoClient{
			onlineErr: netErr,
			receipts: &costcogo.ReceiptsWithCountsResponse{
				Receipts: []costcogo.Receipt{{
					TransactionBarcode: "VISA_001",
					DocumentType:       "WarehouseReceipts",
					TransactionDate:    "2026-12-01",
					Total:              10,
					TenderArray:        []costcogo.Tender{{TenderDescription: "VISA", TenderTypeName: "VISA"}},
				}},
			},
		}
		p := &Provider{client: client, logger: slog.Default()}

		res, err := p.FetchOrders(context.Background(), opts)
		require.NoError(t, err)
		assert.Equal(t, 1, client.onlineCalls)
		assert.Equal(t, 1, client.receiptsCalls)
		require.Len(t, res.Orders, 1)
		require.Len(t, res.PartialErrors, 1)
		assert.ErrorIs(t, res.PartialErrors[0], netErr)
	})
}

func TestProvider_TokenFileLeaseAndSafety(t *testing.T) {
	t.Run("missing token directory returns ErrCostcoTokenNotFound without creating directory", func(t *testing.T) {
		testenv.Isolate(t)
		costcoDir := filepath.Join(t.TempDir(), ".costco")
		t.Setenv("COSTCO_TEST_CONFIG_PATH", costcoDir)
		p := NewProvider(nil, "", nil)

		err := p.HealthCheck(t.Context())
		require.ErrorIs(t, err, connectadapter.ErrCostcoTokenNotFound)
		assert.Contains(t, err.Error(), "itemize connect costco")
		_, statErr := os.Stat(costcoDir)
		assert.True(t, errors.Is(statErr, os.ErrNotExist), "HealthCheck must not create missing ~/.costco directory")
	})

	t.Run("deleted token file after disconnect fails cleanly without resurrecting file", func(t *testing.T) {
		testenv.Isolate(t)
		costcoDir := filepath.Join(t.TempDir(), ".costco")
		require.NoError(t, os.MkdirAll(costcoDir, 0o700))
		t.Setenv("COSTCO_TEST_CONFIG_PATH", costcoDir)
		tokenPath := filepath.Join(costcoDir, "tokens.json")
		p := NewProvider(nil, "", slog.Default())

		_, err := p.FetchOrders(t.Context(), providers.FetchOptions{
			StartDate: time.Now().AddDate(0, 0, -7),
			EndDate:   time.Now(),
		})
		require.ErrorIs(t, err, connectadapter.ErrCostcoTokenNotFound)
		assert.NoFileExists(t, tokenPath)
	})

	t.Run("contends cleanly with AcquireCostcoTokenLease during active connect or disconnect", func(t *testing.T) {
		testenv.Isolate(t)
		costcoDir := filepath.Join(t.TempDir(), ".costco")
		require.NoError(t, os.MkdirAll(costcoDir, 0o700))
		t.Setenv("COSTCO_TEST_CONFIG_PATH", costcoDir)
		tokenPath := filepath.Join(costcoDir, "tokens.json")
		require.NoError(t, os.WriteFile(tokenPath, []byte(`{"id_token":"a","refresh_token":"b"}`), 0o600))

		lease, err := connectadapter.AcquireCostcoTokenLease(tokenPath, "connect costco")
		require.NoError(t, err)
		defer lease.Release()

		p := NewProvider(nil, "", slog.Default())
		err = p.HealthCheck(t.Context())
		require.ErrorIs(t, err, procguard.ErrLocked)
		_, err = p.GetOrderDetails(t.Context(), "21104839201948372610492")
		require.ErrorIs(t, err, procguard.ErrLocked)
	})

	t.Run("refuses symlink token file under lease", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink test requires POSIX")
		}
		testenv.Isolate(t)
		costcoDir := filepath.Join(t.TempDir(), ".costco")
		require.NoError(t, os.MkdirAll(costcoDir, 0o700))
		t.Setenv("COSTCO_TEST_CONFIG_PATH", costcoDir)
		realFile := filepath.Join(t.TempDir(), "real.json")
		require.NoError(t, os.WriteFile(realFile, []byte(`{"id_token":"a","refresh_token":"b"}`), 0o600))
		tokenPath := filepath.Join(costcoDir, "tokens.json")
		require.NoError(t, os.Symlink(realFile, tokenPath))

		p := NewProvider(nil, "", slog.Default())
		err := p.HealthCheck(t.Context())
		require.ErrorIs(t, err, connectadapter.ErrCostcoTokenSymlink)
	})

	t.Run("reloads saved warehouse under lease and applies DefaultWarehouse fallback at runtime", func(t *testing.T) {
		testenv.Isolate(t)
		t.Setenv("COSTCO_WAREHOUSE", "")
		costcoDir := filepath.Join(t.TempDir(), ".costco")
		require.NoError(t, os.MkdirAll(costcoDir, 0o700))
		t.Setenv("COSTCO_TEST_CONFIG_PATH", costcoDir)
		tokenPath := filepath.Join(costcoDir, "tokens.json")
		cfgPath := filepath.Join(costcoDir, "config.json")

		require.NoError(t, os.WriteFile(tokenPath, []byte(`{"id_token":"tok-a","refresh_token":"rt-a"}`), 0o600))
		require.NoError(t, os.WriteFile(cfgPath, []byte(`{"email":"member@example.com"}`), 0o600))

		var seenCfgs []costcogo.Config
		p := NewProvider(&config.Config{}, "", slog.Default())
		p.newSDKClient = func(cfg costcogo.Config) costcoClient {
			seenCfgs = append(seenCfgs, cfg)
			return &fakeCostcoClient{}
		}

		// 1. Unset saved warehouse falls back to costcogo.DefaultWarehouse ("847") at runtime.
		require.NoError(t, p.HealthCheck(t.Context()))
		require.Len(t, seenCfgs, 1)
		assert.Equal(t, costcogo.DefaultWarehouse, seenCfgs[0].WarehouseNumber)

		// 2. Intervening reconnect writes new warehouse "421" -> same provider instance observes "421" under lease.
		require.NoError(t, os.WriteFile(cfgPath, []byte(`{"email":"new@example.com","warehouse_number":"421"}`), 0o600))
		require.NoError(t, p.HealthCheck(t.Context()))
		require.Len(t, seenCfgs, 2)
		assert.Equal(t, "421", seenCfgs[1].WarehouseNumber)

		// 3. Explicit app config / COSTCO_WAREHOUSE overrides saved warehouse.
		pExplicit := NewProvider(&config.Config{
			Providers: config.ProvidersConfig{Costco: config.CostcoConfig{WarehouseNumber: "333"}},
		}, "", slog.Default())
		var explicitCfg costcogo.Config
		pExplicit.newSDKClient = func(cfg costcogo.Config) costcoClient {
			explicitCfg = cfg
			return &fakeCostcoClient{}
		}
		require.NoError(t, pExplicit.HealthCheck(t.Context()))
		assert.Equal(t, "333", explicitCfg.WarehouseNumber)
	})
}

func TestProvider_FetchReceipts_SkipsUnparseableDates(t *testing.T) {
	summaryReceipts := []costcogo.Receipt{
		{
			TransactionBarcode: "VALID_DATE_001",
			TransactionDate:    "2026-06-01",
			Total:              45.00,
			SubTotal:           45.00,
			TenderArray:        []costcogo.Tender{{TenderDescription: "COSTCO VISA", AmountTender: 45.00}},
		},
		{
			TransactionBarcode:  "VALID_DATETIME_002",
			TransactionDateTime: "2026-06-02T14:30:00",
			Total:               55.00,
			SubTotal:            55.00,
			TenderArray:         []costcogo.Tender{{TenderDescription: "COSTCO VISA", AmountTender: 55.00}},
		},
		{
			TransactionBarcode:  "BAD_DATE_001",
			TransactionDate:     "unparseable",
			TransactionDateTime: "also-bad",
			Total:               65.00,
			SubTotal:            65.00,
			TenderArray:         []costcogo.Tender{{TenderDescription: "COSTCO VISA", AmountTender: 65.00}},
		},
		{
			TransactionBarcode: "EMPTY_DATE_002",
			Total:              75.00,
			SubTotal:           75.00,
			TenderArray:        []costcogo.Tender{{TenderDescription: "COSTCO VISA", AmountTender: 75.00}},
		},
		{
			TransactionBarcode: "NONCARD_NODATE",
			Total:              85.00,
			SubTotal:           85.00,
			TenderArray:        []costcogo.Tender{{TenderDescription: "EXEC REBATE", AmountTender: 85.00}},
		},
	}

	details := make(map[string]*costcogo.Receipt, len(summaryReceipts))
	for i := range summaryReceipts {
		copyReceipt := summaryReceipts[i]
		copyReceipt.ItemArray = []costcogo.ReceiptItem{
			{ItemNumber: "ITEM1", ItemDescription01: "ITEM", Amount: copyReceipt.SubTotal, Unit: 1, ItemUnitPriceAmount: copyReceipt.SubTotal},
		}
		details[copyReceipt.TransactionBarcode] = &copyReceipt
	}

	for _, includeDetails := range []bool{false, true} {
		name := "IncludeDetails=false"
		if includeDetails {
			name = "IncludeDetails=true"
		}
		t.Run(name, func(t *testing.T) {
			handler := &captureLogHandler{}
			provider := &Provider{
				client: &fakeCostcoClient{
					receipts: &costcogo.ReceiptsWithCountsResponse{Receipts: summaryReceipts},
					details:  details,
				},
				logger: slog.New(handler),
			}

			orders, partialErrors, err := provider.fetchReceipts(context.Background(), provider.client, providers.FetchOptions{
				StartDate:      time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
				EndDate:        time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC),
				IncludeDetails: includeDetails,
			})
			require.NoError(t, err)
			assert.Empty(t, partialErrors)
			require.Len(t, orders, 2)
			assert.Equal(t, "VALID_DATE_001", orders[0].GetID())
			assert.Equal(t, "VALID_DATETIME_002", orders[1].GetID())
			assert.True(t, orders[1].GetDate().Equal(time.Date(2026, 6, 2, 14, 30, 0, 0, time.UTC)))

			infos := handler.findByLevel(slog.LevelInfo)
			require.Len(t, infos, 1)
			assert.Equal(t, "NONCARD_NODATE", infos[0].attrs["receipt_id"])

			warns := handler.findByLevel(slog.LevelWarn)
			var skippedIDs []string
			for _, w := range warns {
				if w.msg == "skipping Costco receipt with unparseable date" {
					id, _ := w.attrs["receipt_id"].(string)
					skippedIDs = append(skippedIDs, id)
					assert.Contains(t, w.attrs, "transaction_date")
					assert.Contains(t, w.attrs, "transaction_date_time")
					assert.Contains(t, w.attrs, "receipt_total")
				}
			}
			assert.ElementsMatch(t, []string{"BAD_DATE_001", "EMPTY_DATE_002"}, skippedIDs)
		})
	}
}

func TestProvider_GetOrderDetails_UnparseableDate(t *testing.T) {
	handler := &captureLogHandler{}
	client := &fakeCostcoClient{
		details: map[string]*costcogo.Receipt{
			"21134300800682611201020": {
				TransactionBarcode:  "21134300800682611201020",
				TransactionDate:     "bad-date",
				TransactionDateTime: "bad-datetime",
				Total:               42.50,
				SubTotal:            42.50,
				TenderArray:         []costcogo.Tender{{TenderDescription: "COSTCO VISA", AmountTender: 42.50}},
			},
			"21134300800682611201021": {
				TransactionBarcode:  "21134300800682611201021",
				TransactionDateTime: "2026-06-03T11:22:33",
				Total:               50.00,
				SubTotal:            50.00,
				TenderArray:         []costcogo.Tender{{TenderDescription: "COSTCO VISA", AmountTender: 50.00}},
			},
			"21134300800682611201022": nil,
		},
	}

	provider := &Provider{
		client: client,
		logger: slog.New(handler),
	}

	order, err := provider.GetOrderDetails(context.Background(), "21134300800682611201020")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUnparseableReceiptDate)
	assert.Nil(t, order)

	warns := handler.findByLevel(slog.LevelWarn)
	require.Len(t, warns, 1)
	assert.Equal(t, "21134300800682611201020", warns[0].attrs["receipt_id"])

	order, err = provider.GetOrderDetails(context.Background(), "21134300800682611201021")
	require.NoError(t, err)
	require.NotNil(t, order)
	assert.True(t, order.GetDate().Equal(time.Date(2026, 6, 3, 11, 22, 33, 0, time.UTC)))

	order, err = provider.GetOrderDetails(context.Background(), "21134300800682611201022")
	require.Error(t, err)
	assert.Nil(t, order)
}

func TestProvider_NewProvider_ConfigDirAndWarehouseIsolation(t *testing.T) {
	home := testenv.Isolate(t)
	baseDir := filepath.Join(home, ".costco")
	partnerDir := filepath.Join(baseDir, "accounts", "partner")
	require.NoError(t, os.MkdirAll(baseDir, 0o700))
	require.NoError(t, os.MkdirAll(partnerDir, 0o700))

	require.NoError(t, os.WriteFile(filepath.Join(baseDir, "tokens.json"), []byte(`{"id_token":"legacy-id","refresh_token":"legacy-rt"}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(baseDir, "config.json"), []byte(`{"warehouse_number":"111"}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(partnerDir, "tokens.json"), []byte(`{"id_token":"partner-id","refresh_token":"partner-rt"}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(partnerDir, "config.json"), []byte(`{"warehouse_number":"222"}`), 0o600))

	t.Setenv("COSTCO_WAREHOUSE", "999")
	appCfg := &config.Config{
		Providers: config.ProvidersConfig{
			Costco: config.CostcoConfig{WarehouseNumber: "888"},
		},
	}

	var legacySDKCfg, partnerSDKCfg costcogo.Config
	legacyProv := NewProvider(appCfg, "", slog.New(slog.DiscardHandler))
	legacyProv.newSDKClient = func(cfg costcogo.Config) costcoClient {
		legacySDKCfg = cfg
		return &fakeCostcoClient{}
	}
	require.NoError(t, legacyProv.HealthCheck(context.Background()))
	assert.Equal(t, baseDir, legacySDKCfg.ConfigDir)
	assert.Equal(t, "888", legacySDKCfg.WarehouseNumber, "unnamed default honors global warehouse override")

	partnerProv := NewProvider(appCfg, "partner", slog.New(slog.DiscardHandler))
	partnerProv.newSDKClient = func(cfg costcogo.Config) costcoClient {
		partnerSDKCfg = cfg
		return &fakeCostcoClient{}
	}
	require.NoError(t, partnerProv.HealthCheck(context.Background()))
	assert.Equal(t, partnerDir, partnerSDKCfg.ConfigDir)
	assert.Equal(t, "222", partnerSDKCfg.WarehouseNumber, "named account uses its own config.json and ignores global warehouse")

	// Invalid account name fails loudly in openClient.
	badProv := NewProvider(appCfg, "../evil", slog.New(slog.DiscardHandler))
	err := badProv.HealthCheck(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid Costco account name")

	// Missing named account emits account-scoped fix hint.
	missingProv := NewProvider(appCfg, "absent", slog.New(slog.DiscardHandler))
	err = missingProv.HealthCheck(context.Background())
	require.ErrorIs(t, err, connectadapter.ErrCostcoTokenNotFound)
	assert.Contains(t, err.Error(), "itemize connect costco -account absent")
}

func TestConvertOnlineOrder_DateParsingAndNilGuard(t *testing.T) {
	provider := newTestProvider(nil, slog.Default())

	t.Run("nil online order returns empty online CostcoOrder without panicking", func(t *testing.T) {
		order := provider.convertOnlineOrder(nil, true)
		require.NotNil(t, order)
		assert.Equal(t, "Costco", order.GetProviderName())
		assert.Equal(t, "", order.GetID())
		assert.True(t, order.GetDate().IsZero())
		assert.Empty(t, order.GetItems())
	})

	cases := []struct {
		name       string
		placedDate string
		expectZero bool
		wantDate   time.Time
	}{
		{
			name:       "RFC3339 UTC",
			placedDate: "2026-12-01T14:30:00Z",
			wantDate:   time.Date(2026, 12, 1, 14, 30, 0, 0, time.UTC),
		},
		{
			name:       "RFC3339 with negative offset converts to UTC",
			placedDate: "2026-12-01T14:30:00-05:00",
			wantDate:   time.Date(2026, 12, 1, 19, 30, 0, 0, time.UTC),
		},
		{
			name:       "RFC3339Nano fractional seconds",
			placedDate: "2026-12-01T14:30:00.123456789Z",
			wantDate:   time.Date(2026, 12, 1, 14, 30, 0, 123456789, time.UTC),
		},
		{
			name:       "naive ISO datetime with fractional seconds",
			placedDate: "2026-12-01T14:30:00.500",
			wantDate:   time.Date(2026, 12, 1, 14, 30, 0, 500000000, time.UTC),
		},
		{
			name:       "naive ISO datetime without fractional seconds",
			placedDate: "2026-12-01T14:30:00",
			wantDate:   time.Date(2026, 12, 1, 14, 30, 0, 0, time.UTC),
		},
		{
			name:       "date-only ISO format",
			placedDate: "2026-12-01",
			wantDate:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			name:       "trimmed whitespace around date",
			placedDate: "  2026-12-01  ",
			wantDate:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			name:       "empty date returns zero time",
			placedDate: "",
			expectZero: true,
		},
		{
			name:       "whitespace-only date returns zero time",
			placedDate: "   \t ",
			expectZero: true,
		},
		{
			name:       "malformed date returns zero time",
			placedDate: "12/01/2026",
			expectZero: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			order := provider.convertOnlineOrder(&costcogo.OnlineOrder{
				OrderNumber:     "ONL-DATE-1",
				OrderPlacedDate: tc.placedDate,
				OrderTotal:      42.50,
			}, false)
			require.NotNil(t, order)
			got := order.GetDate()
			if tc.expectZero {
				assert.True(t, got.IsZero(), "expected zero date for %q, got %v", tc.placedDate, got)
				return
			}
			assert.False(t, got.IsZero())
			assert.True(t, got.Equal(tc.wantDate), "expected %v, got %v", tc.wantDate, got)
			assert.Equal(t, time.UTC, got.Location())
		})
	}
}

func TestProvider_FetchOnlineOrders_SkipsUnparseableDates(t *testing.T) {
	handler := &captureLogHandler{}
	client := &fakeCostcoClient{
		online: &costcogo.OnlineOrdersResponse{
			PageNumber:           1,
			PageSize:             10,
			TotalNumberOfRecords: 4,
			BCOrders: []costcogo.OnlineOrder{
				{
					OrderNumber:     "ONL-VALID-DATE",
					OrderPlacedDate: "2026-12-01",
					OrderTotal:      49.99,
					OrderLineItems:  []costcogo.OrderLineItem{{ItemNumber: "1001", ItemDescription: "Kirkland Coffee"}},
				},
				{
					OrderNumber:     "ONL-BAD-DATE",
					OrderPlacedDate: "not-a-date",
					OrderTotal:      33.25,
				},
				{
					OrderNumber:     "ONL-EMPTY-DATE",
					OrderPlacedDate: "",
					OrderTotal:      19.00,
				},
				{
					OrderNumber:     "ONL-VALID-RFC3339",
					OrderPlacedDate: "2026-12-02T14:30:00-05:00",
					OrderTotal:      125.00,
				},
			},
		},
	}

	provider := newTestProvider(client, slog.New(handler))
	orders, err := provider.fetchOnlineOrders(context.Background(), client, providers.FetchOptions{
		StartDate:      time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		EndDate:        time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
		IncludeDetails: true,
	})
	require.NoError(t, err)
	require.Len(t, orders, 2)

	assert.Equal(t, "ONL-VALID-DATE", orders[0].GetID())
	assert.True(t, orders[0].GetDate().Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)))
	assert.Equal(t, "ONL-VALID-RFC3339", orders[1].GetID())
	assert.True(t, orders[1].GetDate().Equal(time.Date(2026, 12, 2, 19, 30, 0, 0, time.UTC)))

	warns := handler.findByLevel(slog.LevelWarn)
	require.Len(t, warns, 2)
	var skippedIDs []string
	for _, w := range warns {
		assert.Equal(t, "skipping Costco online order with unparseable date", w.msg)
		id, _ := w.attrs["order_id"].(string)
		skippedIDs = append(skippedIDs, id)
		assert.Contains(t, w.attrs, "order_placed_date")
		assert.Contains(t, w.attrs, "order_total")
	}
	assert.ElementsMatch(t, []string{"ONL-BAD-DATE", "ONL-EMPTY-DATE"}, skippedIDs)
}

func TestProvider_FetchOnlineOrders_Pagination(t *testing.T) {
	baseOpts := providers.FetchOptions{
		StartDate: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		EndDate:   time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC),
	}

	makeOrder := func(id, date string, total float64) costcogo.OnlineOrder {
		return costcogo.OnlineOrder{
			OrderNumber:     id,
			OrderPlacedDate: date,
			OrderTotal:      total,
		}
	}

	t.Run("fetches all pages until TotalNumberOfRecords is reached", func(t *testing.T) {
		client := &fakeCostcoClient{
			onlinePages: func(_ context.Context, _, _ string, page, size int) (*costcogo.OnlineOrdersResponse, error) {
				switch page {
				case 1:
					return &costcogo.OnlineOrdersResponse{
						PageNumber: 1, PageSize: size, TotalNumberOfRecords: 5,
						BCOrders: []costcogo.OnlineOrder{
							makeOrder("ONL-1", "2026-12-01", 10),
							makeOrder("ONL-2", "2026-12-02", 20),
						},
					}, nil
				case 2:
					return &costcogo.OnlineOrdersResponse{
						PageNumber: 2, PageSize: size, TotalNumberOfRecords: 5,
						BCOrders: []costcogo.OnlineOrder{
							makeOrder("ONL-3", "2026-12-03", 30),
							makeOrder("ONL-4", "2026-12-04", 40),
						},
					}, nil
				case 3:
					return &costcogo.OnlineOrdersResponse{
						PageNumber: 3, PageSize: size, TotalNumberOfRecords: 5,
						BCOrders: []costcogo.OnlineOrder{
							makeOrder("ONL-5", "2026-12-05", 50),
						},
					}, nil
				default:
					return nil, errors.New("unexpected extra page")
				}
			},
		}
		p := newTestProvider(client, slog.New(slog.DiscardHandler))
		p.onlinePageSize = 2

		orders, err := p.fetchOnlineOrders(context.Background(), client, baseOpts)
		require.NoError(t, err)
		require.Len(t, orders, 5)
		assert.Equal(t, []onlinePageRequest{
			{pageNumber: 1, pageSize: 2},
			{pageNumber: 2, pageSize: 2},
			{pageNumber: 3, pageSize: 2},
		}, client.onlineRequests)
		for i, wantID := range []string{"ONL-1", "ONL-2", "ONL-3", "ONL-4", "ONL-5"} {
			assert.Equal(t, wantID, orders[i].GetID())
		}
	})

	t.Run("stops after page 1 when TotalNumberOfRecords is zero or met", func(t *testing.T) {
		for _, total := range []int{0, -1, 2} {
			client := &fakeCostcoClient{
				online: &costcogo.OnlineOrdersResponse{
					PageNumber: 1, PageSize: 2, TotalNumberOfRecords: total,
					BCOrders: []costcogo.OnlineOrder{
						makeOrder("ONL-1", "2026-12-01", 10),
						makeOrder("ONL-2", "2026-12-02", 20),
					},
				},
			}
			p := newTestProvider(client, slog.New(slog.DiscardHandler))
			p.onlinePageSize = 2

			orders, err := p.fetchOnlineOrders(context.Background(), client, baseOpts)
			require.NoError(t, err)
			require.Len(t, orders, 2)
			assert.Equal(t, 1, client.onlineCalls)
		}
	})

	t.Run("keeps pageSize constant across pages when MaxOrders exceeds pageSize", func(t *testing.T) {
		client := &fakeCostcoClient{
			onlinePages: func(_ context.Context, _, _ string, page, size int) (*costcogo.OnlineOrdersResponse, error) {
				switch page {
				case 1:
					return &costcogo.OnlineOrdersResponse{
						PageNumber: 1, PageSize: size, TotalNumberOfRecords: 5,
						BCOrders: []costcogo.OnlineOrder{
							makeOrder("ONL-1", "2026-12-01", 10),
							makeOrder("ONL-2", "2026-12-02", 20),
						},
					}, nil
				case 2:
					return &costcogo.OnlineOrdersResponse{
						PageNumber: 2, PageSize: size, TotalNumberOfRecords: 5,
						BCOrders: []costcogo.OnlineOrder{
							makeOrder("ONL-3", "2026-12-03", 30),
							makeOrder("ONL-4", "2026-12-04", 40),
						},
					}, nil
				default:
					return nil, errors.New("should have stopped at MaxOrders=3")
				}
			},
		}
		p := newTestProvider(client, slog.New(slog.DiscardHandler))
		p.onlinePageSize = 2
		opts := baseOpts
		opts.MaxOrders = 3

		orders, err := p.fetchOnlineOrders(context.Background(), client, opts)
		require.NoError(t, err)
		require.Len(t, orders, 3)
		assert.Equal(t, []onlinePageRequest{
			{pageNumber: 1, pageSize: 2},
			{pageNumber: 2, pageSize: 2},
		}, client.onlineRequests, "pageSize must stay constant across offset-paginated requests")
		assert.Equal(t, "ONL-3", orders[2].GetID())
	})

	t.Run("tracks raw fetchedRecords separately from date-skipped orders", func(t *testing.T) {
		handler := &captureLogHandler{}
		client := &fakeCostcoClient{
			onlinePages: func(_ context.Context, _, _ string, page, size int) (*costcogo.OnlineOrdersResponse, error) {
				switch page {
				case 1:
					return &costcogo.OnlineOrdersResponse{
						PageNumber: 1, PageSize: size, TotalNumberOfRecords: 3,
						BCOrders: []costcogo.OnlineOrder{
							makeOrder("ONL-1", "2026-12-01", 10),
							makeOrder("ONL-BAD", "invalid-date", 20),
						},
					}, nil
				case 2:
					return &costcogo.OnlineOrdersResponse{
						PageNumber: 2, PageSize: size, TotalNumberOfRecords: 3,
						BCOrders: []costcogo.OnlineOrder{
							makeOrder("ONL-3", "2026-12-03", 30),
						},
					}, nil
				default:
					return nil, errors.New("should terminate once raw fetchedRecords == TotalNumberOfRecords")
				}
			},
		}
		p := newTestProvider(client, slog.New(handler))
		p.onlinePageSize = 2

		orders, err := p.fetchOnlineOrders(context.Background(), client, baseOpts)
		require.NoError(t, err)
		require.Len(t, orders, 2)
		assert.Equal(t, "ONL-1", orders[0].GetID())
		assert.Equal(t, "ONL-3", orders[1].GetID())
		assert.Equal(t, 2, client.onlineCalls)
		assert.Len(t, handler.findByLevel(slog.LevelWarn), 1)
	})

	t.Run("early empty page logs warning and returns already-fetched orders cleanly", func(t *testing.T) {
		handler := &captureLogHandler{}
		client := &fakeCostcoClient{
			onlinePages: func(_ context.Context, _, _ string, page, size int) (*costcogo.OnlineOrdersResponse, error) {
				if page == 1 {
					return &costcogo.OnlineOrdersResponse{
						PageNumber: 1, PageSize: size, TotalNumberOfRecords: 4,
						BCOrders: []costcogo.OnlineOrder{
							makeOrder("ONL-1", "2026-12-01", 10),
							makeOrder("ONL-2", "2026-12-02", 20),
						},
					}, nil
				}
				return &costcogo.OnlineOrdersResponse{PageNumber: page, PageSize: size, TotalNumberOfRecords: 4}, nil
			},
		}
		p := newTestProvider(client, slog.New(handler))
		p.onlinePageSize = 2

		orders, err := p.fetchOnlineOrders(context.Background(), client, baseOpts)
		require.NoError(t, err)
		require.Len(t, orders, 2)
		assert.Equal(t, 2, client.onlineCalls)
		assert.Len(t, handler.findByLevel(slog.LevelWarn), 1)
	})

	t.Run("duplicate page returns ErrOnlineOrdersPaginationIncomplete and keeps unique orders", func(t *testing.T) {
		handler := &captureLogHandler{}
		client := &fakeCostcoClient{
			onlinePages: func(_ context.Context, _, _ string, page, size int) (*costcogo.OnlineOrdersResponse, error) {
				// Misbehaving server ignores pageNumber and repeats page 1 forever.
				return &costcogo.OnlineOrdersResponse{
					PageNumber: page, PageSize: size, TotalNumberOfRecords: 4,
					BCOrders: []costcogo.OnlineOrder{
						makeOrder("ONL-1", "2026-12-01", 10),
						makeOrder("ONL-2", "2026-12-02", 20),
					},
				}, nil
			},
		}
		p := newTestProvider(client, slog.New(handler))
		p.onlinePageSize = 2

		orders, err := p.fetchOnlineOrders(context.Background(), client, baseOpts)
		require.ErrorIs(t, err, ErrOnlineOrdersPaginationIncomplete)
		require.Len(t, orders, 2)
		assert.Equal(t, 2, client.onlineCalls)
		assert.Len(t, handler.findByLevel(slog.LevelWarn), 1)
	})

	t.Run("partial overlap across pages deduplicates and still fetches remaining distinct orders", func(t *testing.T) {
		client := &fakeCostcoClient{
			onlinePages: func(_ context.Context, _, _ string, page, size int) (*costcogo.OnlineOrdersResponse, error) {
				switch page {
				case 1:
					return &costcogo.OnlineOrdersResponse{
						PageNumber: 1, PageSize: size, TotalNumberOfRecords: 4,
						BCOrders: []costcogo.OnlineOrder{
							makeOrder("ONL-1", "2026-12-01", 10),
							makeOrder("ONL-2", "2026-12-02", 20),
						},
					}, nil
				case 2:
					return &costcogo.OnlineOrdersResponse{
						PageNumber: 2, PageSize: size, TotalNumberOfRecords: 4,
						BCOrders: []costcogo.OnlineOrder{
							makeOrder("ONL-2", "2026-12-02", 20),
							makeOrder("ONL-3", "2026-12-03", 30),
						},
					}, nil
				case 3:
					return &costcogo.OnlineOrdersResponse{
						PageNumber: 3, PageSize: size, TotalNumberOfRecords: 4,
						BCOrders: []costcogo.OnlineOrder{
							makeOrder("ONL-4", "2026-12-04", 40),
						},
					}, nil
				default:
					return nil, errors.New("unexpected extra page")
				}
			},
		}
		p := newTestProvider(client, slog.New(slog.DiscardHandler))
		p.onlinePageSize = 2

		orders, err := p.fetchOnlineOrders(context.Background(), client, baseOpts)
		require.NoError(t, err)
		require.Len(t, orders, 4)
		assert.Equal(t, []string{"ONL-1", "ONL-2", "ONL-3", "ONL-4"}, []string{orders[0].GetID(), orders[1].GetID(), orders[2].GetID(), orders[3].GetID()})
		assert.Equal(t, 3, client.onlineCalls)
	})

	t.Run("retains page 1 TotalNumberOfRecords when later pages omit it", func(t *testing.T) {
		client := &fakeCostcoClient{
			onlinePages: func(_ context.Context, _, _ string, page, size int) (*costcogo.OnlineOrdersResponse, error) {
				switch page {
				case 1:
					return &costcogo.OnlineOrdersResponse{
						PageNumber: 1, PageSize: size, TotalNumberOfRecords: 6,
						BCOrders: []costcogo.OnlineOrder{
							makeOrder("ONL-1", "2026-12-01", 10),
							makeOrder("ONL-2", "2026-12-02", 20),
						},
					}, nil
				case 2:
					return &costcogo.OnlineOrdersResponse{
						PageNumber: 2, PageSize: size, TotalNumberOfRecords: 0,
						BCOrders: []costcogo.OnlineOrder{
							makeOrder("ONL-3", "2026-12-03", 30),
							makeOrder("ONL-4", "2026-12-04", 40),
						},
					}, nil
				case 3:
					return &costcogo.OnlineOrdersResponse{
						PageNumber: 3, PageSize: size, TotalNumberOfRecords: 0,
						BCOrders: []costcogo.OnlineOrder{
							makeOrder("ONL-5", "2026-12-05", 50),
							makeOrder("ONL-6", "2026-12-06", 60),
						},
					}, nil
				default:
					return nil, errors.New("unexpected extra page")
				}
			},
		}
		p := newTestProvider(client, slog.New(slog.DiscardHandler))
		p.onlinePageSize = 2

		orders, err := p.fetchOnlineOrders(context.Background(), client, baseOpts)
		require.NoError(t, err)
		require.Len(t, orders, 6)
		assert.Equal(t, 3, client.onlineCalls)
	})

	t.Run("stops at maxOnlinePages cap with ErrOnlineOrdersPaginationIncomplete", func(t *testing.T) {
		client := &fakeCostcoClient{
			onlinePages: func(_ context.Context, _, _ string, page, size int) (*costcogo.OnlineOrdersResponse, error) {
				return &costcogo.OnlineOrdersResponse{
					PageNumber: page, PageSize: size, TotalNumberOfRecords: 10,
					BCOrders: []costcogo.OnlineOrder{
						makeOrder("ONL-"+string(rune('A'+page*2-2)), "2026-12-01", 10),
						makeOrder("ONL-"+string(rune('A'+page*2-1)), "2026-12-01", 20),
					},
				}, nil
			},
		}
		p := newTestProvider(client, slog.New(slog.DiscardHandler))
		p.onlinePageSize = 2
		p.maxOnlinePages = 2

		orders, err := p.fetchOnlineOrders(context.Background(), client, baseOpts)
		require.ErrorIs(t, err, ErrOnlineOrdersPaginationIncomplete)
		assert.Contains(t, err.Error(), "stopped after 2 pages (4/10 records fetched)")
		require.Len(t, orders, 4)
		assert.Equal(t, 2, client.onlineCalls)
	})

	t.Run("checks ctx.Err between pages and fails fast before page 2", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		client := &fakeCostcoClient{
			onlinePages: func(_ context.Context, _, _ string, page, size int) (*costcogo.OnlineOrdersResponse, error) {
				cancel()
				return &costcogo.OnlineOrdersResponse{
					PageNumber: page, PageSize: size, TotalNumberOfRecords: 4,
					BCOrders: []costcogo.OnlineOrder{
						makeOrder("ONL-1", "2026-12-01", 10),
						makeOrder("ONL-2", "2026-12-02", 20),
					},
				}, nil
			},
		}
		p := newTestProvider(client, slog.New(slog.DiscardHandler))
		p.onlinePageSize = 2

		orders, err := p.fetchOnlineOrders(ctx, client, baseOpts)
		require.ErrorIs(t, err, context.Canceled)
		require.Len(t, orders, 2)
		assert.Equal(t, 1, client.onlineCalls, "must check ctx.Err() before requesting page 2")
	})
}

func TestProvider_FetchOrders_PaginationErrorsAndMerge(t *testing.T) {
	opts := providers.FetchOptions{
		StartDate: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		EndDate:   time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC),
	}
	page1Orders := []costcogo.OnlineOrder{
		{OrderNumber: "ONL-1", OrderPlacedDate: "2026-12-01", OrderTotal: 40},
		{OrderNumber: "ONL-2", OrderPlacedDate: "2026-12-02", OrderTotal: 50},
	}
	receipts := &costcogo.ReceiptsWithCountsResponse{
		Receipts: []costcogo.Receipt{{
			TransactionBarcode: "VISA_001",
			DocumentType:       "WarehouseReceipts",
			TransactionDate:    "2026-12-03",
			Total:              60,
			TenderArray:        []costcogo.Tender{{TenderDescription: "COSTCO VISA", AmountTender: 60}},
		}},
	}
	netErr := errors.New("temporary 502 bad gateway")
	authErr := &costcogo.AuthError{StatusCode: 401, Description: "token expired"}

	t.Run("page 2 transient error keeps page 1 online orders and receipts with PartialErrors", func(t *testing.T) {
		client := &fakeCostcoClient{
			receipts: receipts,
			onlinePages: func(_ context.Context, _, _ string, page, size int) (*costcogo.OnlineOrdersResponse, error) {
				if page == 1 {
					return &costcogo.OnlineOrdersResponse{PageNumber: 1, PageSize: size, TotalNumberOfRecords: 4, BCOrders: page1Orders}, nil
				}
				return nil, netErr
			},
		}
		p := newTestProvider(client, slog.New(slog.DiscardHandler))
		p.onlinePageSize = 2

		res, err := p.FetchOrders(context.Background(), opts)
		require.NoError(t, err)
		require.Len(t, res.Orders, 3)
		assert.Equal(t, []string{"ONL-1", "ONL-2", "VISA_001"}, []string{res.Orders[0].GetID(), res.Orders[1].GetID(), res.Orders[2].GetID()})
		require.Len(t, res.PartialErrors, 1)
		assert.ErrorIs(t, res.PartialErrors[0], netErr)
		assert.Contains(t, res.PartialErrors[0].Error(), "page 2")
	})

	t.Run("page 2 transient error plus receipts failure keeps page 1 online orders and reports both PartialErrors", func(t *testing.T) {
		receiptErr := errors.New("receipts 503")
		client := &fakeCostcoClient{
			receiptsErr: receiptErr,
			onlinePages: func(_ context.Context, _, _ string, page, size int) (*costcogo.OnlineOrdersResponse, error) {
				if page == 1 {
					return &costcogo.OnlineOrdersResponse{PageNumber: 1, PageSize: size, TotalNumberOfRecords: 4, BCOrders: page1Orders}, nil
				}
				return nil, netErr
			},
		}
		p := newTestProvider(client, slog.New(slog.DiscardHandler))
		p.onlinePageSize = 2

		res, err := p.FetchOrders(context.Background(), opts)
		require.NoError(t, err)
		require.Len(t, res.Orders, 2)
		require.Len(t, res.PartialErrors, 2)
		assert.ErrorIs(t, res.PartialErrors[0], netErr)
		assert.ErrorIs(t, res.PartialErrors[1], receiptErr)
	})

	t.Run("page 2 auth error fails fast without calling receipts", func(t *testing.T) {
		client := &fakeCostcoClient{
			receipts: receipts,
			onlinePages: func(_ context.Context, _, _ string, page, size int) (*costcogo.OnlineOrdersResponse, error) {
				if page == 1 {
					return &costcogo.OnlineOrdersResponse{PageNumber: 1, PageSize: size, TotalNumberOfRecords: 4, BCOrders: page1Orders}, nil
				}
				return nil, authErr
			},
		}
		p := newTestProvider(client, slog.New(slog.DiscardHandler))
		p.onlinePageSize = 2

		res, err := p.FetchOrders(context.Background(), opts)
		require.Error(t, err)
		assert.ErrorIs(t, err, costcogo.ErrAuth)
		assert.True(t, IsAuthError(err))
		assert.Empty(t, res.Orders)
		assert.Empty(t, res.PartialErrors)
		assert.Equal(t, 0, client.receiptsCalls)
	})

	t.Run("page 2 context canceled fails fast without calling receipts", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		client := &fakeCostcoClient{
			receipts: receipts,
			onlinePages: func(_ context.Context, _, _ string, page, size int) (*costcogo.OnlineOrdersResponse, error) {
				cancel()
				return &costcogo.OnlineOrdersResponse{PageNumber: 1, PageSize: size, TotalNumberOfRecords: 4, BCOrders: page1Orders}, nil
			},
		}
		p := newTestProvider(client, slog.New(slog.DiscardHandler))
		p.onlinePageSize = 2

		res, err := p.FetchOrders(ctx, opts)
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, res.Orders)
		assert.Empty(t, res.PartialErrors)
		assert.Equal(t, 1, client.onlineCalls)
		assert.Equal(t, 0, client.receiptsCalls)
	})

	t.Run("maxOnlinePages cap exhaustion keeps fetched pages and receipts with PartialErrors", func(t *testing.T) {
		client := &fakeCostcoClient{
			receipts: receipts,
			onlinePages: func(_ context.Context, _, _ string, page, size int) (*costcogo.OnlineOrdersResponse, error) {
				return &costcogo.OnlineOrdersResponse{PageNumber: page, PageSize: size, TotalNumberOfRecords: 10, BCOrders: page1Orders}, nil
			},
		}
		p := newTestProvider(client, slog.New(slog.DiscardHandler))
		p.onlinePageSize = 2
		p.maxOnlinePages = 1

		res, err := p.FetchOrders(context.Background(), opts)
		require.NoError(t, err)
		require.Len(t, res.Orders, 3)
		require.Len(t, res.PartialErrors, 1)
		assert.ErrorIs(t, res.PartialErrors[0], ErrOnlineOrdersPaginationIncomplete)
	})
}

type recordingCostcoClient struct {
	calls []recordedCostcoCall
}

type recordedCostcoCall struct {
	op string
	at time.Time
}

func (c *recordingCostcoClient) GetOnlineOrders(_ context.Context, _, _ string, page, size int) (*costcogo.OnlineOrdersResponse, error) {
	c.calls = append(c.calls, recordedCostcoCall{op: "online", at: time.Now()})
	orders := []costcogo.OnlineOrder{
		{OrderNumber: "ONLINE_1", OrderPlacedDate: "2026-12-01", OrderTotal: 10},
	}
	if page > 1 {
		orders = []costcogo.OnlineOrder{
			{OrderNumber: "ONLINE_2", OrderPlacedDate: "2026-12-02", OrderTotal: 20},
		}
	}
	return &costcogo.OnlineOrdersResponse{
		PageNumber:           page,
		PageSize:             size,
		TotalNumberOfRecords: 2,
		BCOrders:             orders,
	}, nil
}

func (c *recordingCostcoClient) GetReceipts(_ context.Context, _, _, _, _ string) (*costcogo.ReceiptsWithCountsResponse, error) {
	c.calls = append(c.calls, recordedCostcoCall{op: "receipts", at: time.Now()})
	return &costcogo.ReceiptsWithCountsResponse{
		Receipts: []costcogo.Receipt{
			{TransactionBarcode: "BARCODE_00001", DocumentType: "WarehouseReceipts", TransactionDate: "2026-12-01", Total: 15},
			{TransactionBarcode: "BARCODE_00002", DocumentType: "WarehouseReceipts", TransactionDate: "2026-12-02", Total: 25},
		},
	}, nil
}

func (c *recordingCostcoClient) GetReceiptDetail(_ context.Context, barcode, _ string) (*costcogo.Receipt, error) {
	c.calls = append(c.calls, recordedCostcoCall{op: "detail:" + barcode, at: time.Now()})
	return &costcogo.Receipt{
		TransactionBarcode: barcode,
		DocumentType:       "WarehouseReceipts",
		TransactionDate:    "2026-12-01",
		Total:              15,
		TenderArray:        []costcogo.Tender{{TenderDescription: "VISA", TenderTypeName: "VISA", AmountTender: 15}},
	}, nil
}

func TestProvider_FetchOrders_EnforcesRateLimit(t *testing.T) {
	const limit = 30 * time.Millisecond
	client := &recordingCostcoClient{}
	p := &Provider{
		client:         client,
		logger:         slog.New(slog.DiscardHandler),
		rateLimit:      limit,
		onlinePageSize: 1,
	}

	_, err := p.FetchOrders(context.Background(), providers.FetchOptions{
		StartDate:      time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		EndDate:        time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
		IncludeDetails: true,
	})
	require.NoError(t, err)
	require.Len(t, client.calls, 5, "expected 2 online pages + 1 receipts list + 2 receipt details")
	for i := 1; i < len(client.calls); i++ {
		gap := client.calls[i].at.Sub(client.calls[i-1].at)
		assert.GreaterOrEqualf(t, gap, limit-5*time.Millisecond,
			"gap between %s and %s was %v, expected >= %v",
			client.calls[i-1].op, client.calls[i].op, gap, limit)
	}
}

func TestProvider_RateLimit_PacingAndCancellation(t *testing.T) {
	opts := providers.FetchOptions{
		StartDate:      time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		EndDate:        time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
		IncludeDetails: true,
	}

	t.Run("subtracts elapsed request time and skips sleep once interval passed", func(t *testing.T) {
		current := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		var sleeps []time.Duration
		var calls []string
		client := &fakeCostcoClient{
			onlinePages: func(_ context.Context, _, _ string, page, size int) (*costcogo.OnlineOrdersResponse, error) {
				calls = append(calls, "online")
				if page == 1 {
					current = current.Add(1200 * time.Millisecond)
					return &costcogo.OnlineOrdersResponse{
						PageNumber:           1,
						PageSize:             size,
						TotalNumberOfRecords: 2,
						BCOrders:             []costcogo.OnlineOrder{{OrderNumber: "O1", OrderPlacedDate: "2026-12-01", OrderTotal: 10}},
					}, nil
				}
				current = current.Add(4 * time.Second)
				return &costcogo.OnlineOrdersResponse{
					PageNumber:           2,
					PageSize:             size,
					TotalNumberOfRecords: 2,
					BCOrders:             []costcogo.OnlineOrder{{OrderNumber: "O2", OrderPlacedDate: "2026-12-02", OrderTotal: 20}},
				}, nil
			},
			receipts: &costcogo.ReceiptsWithCountsResponse{
				Receipts: []costcogo.Receipt{
					{TransactionBarcode: "B1", DocumentType: "WarehouseReceipts", TransactionDate: "2026-12-01", Total: 15},
				},
			},
			details: map[string]*costcogo.Receipt{
				"B1": {
					TransactionBarcode: "B1",
					DocumentType:       "WarehouseReceipts",
					TransactionDate:    "2026-12-01",
					Total:              15,
					TenderArray:        []costcogo.Tender{{TenderDescription: "VISA", TenderTypeName: "VISA", AmountTender: 15}},
				},
				"BARCODE_00001": {
					TransactionBarcode: "BARCODE_00001",
					DocumentType:       "WarehouseReceipts",
					TransactionDate:    "2026-12-01",
					Total:              20,
					TenderArray:        []costcogo.Tender{{TenderDescription: "VISA", TenderTypeName: "VISA", AmountTender: 20}},
				},
			},
		}
		p := &Provider{
			client:         client,
			logger:         slog.New(slog.DiscardHandler),
			rateLimit:      3 * time.Second,
			onlinePageSize: 1,
			now:            func() time.Time { return current },
			sleep: func(_ context.Context, d time.Duration) error {
				sleeps = append(sleeps, d)
				current = current.Add(d)
				return nil
			},
		}

		res, err := p.FetchOrders(context.Background(), opts)
		require.NoError(t, err)
		assert.Len(t, res.Orders, 3)
		assert.Equal(t, []time.Duration{
			3 * time.Second, // online page 1 -> online page 2 (elapsed 0 after call completed)
			3 * time.Second, // online page 2 -> receipts
			3 * time.Second, // receipts -> detail B1
		}, sleeps)
		assert.Equal(t, []string{"online", "online"}, calls)

		// Advance less than rateLimit before a follow-up GetOrderDetails call to verify elapsed subtraction.
		sleeps = nil
		current = current.Add(1200 * time.Millisecond)
		order, err := p.GetOrderDetails(context.Background(), "BARCODE_00001")
		require.NoError(t, err)
		assert.Equal(t, "BARCODE_00001", order.GetID())
		assert.Equal(t, []time.Duration{1800 * time.Millisecond}, sleeps)

		// Advance less than rateLimit before HealthCheck to verify HealthCheck also paces.
		sleeps = nil
		current = current.Add(1200 * time.Millisecond)
		require.NoError(t, p.HealthCheck(context.Background()))
		assert.Equal(t, []time.Duration{1800 * time.Millisecond}, sleeps)

		// Advance past rateLimit before HealthCheck to verify no sleep is issued.
		sleeps = nil
		current = current.Add(3 * time.Second)
		require.NoError(t, p.HealthCheck(context.Background()))
		assert.Empty(t, sleeps)
	})

	t.Run("non-fatal online error still paces subsequent receipts request", func(t *testing.T) {
		current := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		var sleeps []time.Duration
		netErr := errors.New("temporary failure")
		client := &fakeCostcoClient{
			onlineErr: netErr,
			receipts:  &costcogo.ReceiptsWithCountsResponse{},
		}
		p := &Provider{
			client:    client,
			logger:    slog.New(slog.DiscardHandler),
			rateLimit: 3 * time.Second,
			now:       func() time.Time { return current },
			sleep: func(_ context.Context, d time.Duration) error {
				sleeps = append(sleeps, d)
				current = current.Add(d)
				return nil
			},
		}

		res, err := p.FetchOrders(context.Background(), opts)
		require.NoError(t, err)
		require.Len(t, res.PartialErrors, 1)
		assert.ErrorIs(t, res.PartialErrors[0], netErr)
		assert.Equal(t, 1, client.onlineCalls)
		assert.Equal(t, 1, client.receiptsCalls)
		assert.Equal(t, []time.Duration{3 * time.Second}, sleeps)
	})

	t.Run("context cancel during wait before receipts fails fast without partial errors", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		current := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		client := &fakeCostcoClient{
			online: &costcogo.OnlineOrdersResponse{
				TotalNumberOfRecords: 1,
				BCOrders:             []costcogo.OnlineOrder{{OrderNumber: "O1", OrderPlacedDate: "2026-12-01", OrderTotal: 10}},
			},
			receipts: &costcogo.ReceiptsWithCountsResponse{},
		}
		p := &Provider{
			client:    client,
			logger:    slog.New(slog.DiscardHandler),
			rateLimit: 3 * time.Second,
			now:       func() time.Time { return current },
			sleep: func(_ context.Context, _ time.Duration) error {
				cancel()
				return context.Canceled
			},
		}

		res, err := p.FetchOrders(ctx, opts)
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, res.Orders)
		assert.Empty(t, res.PartialErrors)
		assert.Equal(t, 1, client.onlineCalls)
		assert.Equal(t, 0, client.receiptsCalls)
	})

	t.Run("context cancel during wait before receipt detail fails fast", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		current := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		sleepCount := 0
		client := &fakeCostcoClient{
			receipts: &costcogo.ReceiptsWithCountsResponse{
				Receipts: []costcogo.Receipt{
					{TransactionBarcode: "B1", DocumentType: "WarehouseReceipts", TransactionDate: "2026-12-01", Total: 15},
				},
			},
		}
		p := &Provider{
			client:    client,
			logger:    slog.New(slog.DiscardHandler),
			rateLimit: 3 * time.Second,
			now:       func() time.Time { return current },
			sleep: func(_ context.Context, d time.Duration) error {
				sleepCount++
				if sleepCount == 2 {
					cancel()
					return context.Canceled
				}
				current = current.Add(d)
				return nil
			},
		}

		res, err := p.FetchOrders(ctx, opts)
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, res.Orders)
		assert.Empty(t, res.PartialErrors)
		assert.Equal(t, 1, client.receiptsCalls)
		assert.Empty(t, client.detailCalls)
	})

	t.Run("context cancel during wait before online page 2 fails fast", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		current := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
		client := &fakeCostcoClient{
			onlinePages: func(_ context.Context, _, _ string, page, size int) (*costcogo.OnlineOrdersResponse, error) {
				return &costcogo.OnlineOrdersResponse{
					PageNumber:           page,
					PageSize:             size,
					TotalNumberOfRecords: 2,
					BCOrders:             []costcogo.OnlineOrder{{OrderNumber: "O1", OrderPlacedDate: "2026-12-01", OrderTotal: 10}},
				}, nil
			},
		}
		p := &Provider{
			client:         client,
			logger:         slog.New(slog.DiscardHandler),
			rateLimit:      3 * time.Second,
			onlinePageSize: 1,
			now:            func() time.Time { return current },
			sleep: func(_ context.Context, _ time.Duration) error {
				cancel()
				return context.Canceled
			},
		}

		res, err := p.FetchOrders(ctx, opts)
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, res.Orders)
		assert.Empty(t, res.PartialErrors)
		assert.Equal(t, 1, client.onlineCalls)
		assert.Equal(t, 0, client.receiptsCalls)
	})
	t.Run("context cancel during GetReceiptDetail fails fast without summary fallback", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client := &cancelingDetailCostcoClient{
			cancel: cancel,
			receipts: &costcogo.ReceiptsWithCountsResponse{
				Receipts: []costcogo.Receipt{
					{
						TransactionBarcode: "B1",
						DocumentType:       "WarehouseReceipts",
						TransactionDate:    "2026-12-01",
						Total:              15,
						TenderArray:        []costcogo.Tender{{TenderDescription: "VISA", TenderTypeName: "VISA", AmountTender: 15}},
					},
					{
						TransactionBarcode: "B2",
						DocumentType:       "WarehouseReceipts",
						TransactionDate:    "2026-12-02",
						Total:              25,
						TenderArray:        []costcogo.Tender{{TenderDescription: "VISA", TenderTypeName: "VISA", AmountTender: 25}},
					},
				},
			},
		}
		p := &Provider{
			client: client,
			logger: slog.New(slog.DiscardHandler),
		}

		res, err := p.FetchOrders(ctx, opts)
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, res.Orders)
		assert.Empty(t, res.PartialErrors)
		assert.Equal(t, []string{"B1"}, client.detailCalls)
	})
}

func TestProvider_FetchOrders_ReceiptDetailErrors(t *testing.T) {
	opts := providers.FetchOptions{
		StartDate:      time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		EndDate:        time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
		IncludeDetails: true,
	}
	authErr := &costcogo.AuthError{StatusCode: 401, Description: "token expired"}
	netErr1 := errors.New("gateway timeout")
	netErr2 := errors.New("service unavailable")
	onlineResp := &costcogo.OnlineOrdersResponse{
		BCOrders: []costcogo.OnlineOrder{
			{OrderNumber: "ONLINE_1", OrderPlacedDate: "2026-12-01", OrderTotal: 30},
		},
	}
	summaryR1 := costcogo.Receipt{
		TransactionBarcode: "BAR_OK_1",
		DocumentType:       "WarehouseReceipts",
		TransactionDate:    "2026-12-01",
		Total:              15,
		SubTotal:           15,
		TenderArray:        []costcogo.Tender{{TenderDescription: "VISA", TenderTypeName: "VISA", AmountTender: 15}},
	}
	summaryR2 := costcogo.Receipt{
		TransactionBarcode: "BAR_FAIL_2",
		DocumentType:       "WarehouseReceipts",
		TransactionDate:    "2026-12-02",
		Total:              25,
		SubTotal:           25,
		TenderArray:        []costcogo.Tender{{TenderDescription: "VISA", TenderTypeName: "VISA", AmountTender: 25}},
	}
	fullR1 := &costcogo.Receipt{
		TransactionBarcode: "BAR_OK_1",
		DocumentType:       "WarehouseReceipts",
		TransactionDate:    "2026-12-01",
		Total:              15,
		SubTotal:           15,
		TenderArray:        []costcogo.Tender{{TenderDescription: "VISA", TenderTypeName: "VISA", AmountTender: 15}},
		ItemArray:          []costcogo.ReceiptItem{{ItemNumber: "1001", ItemDescription01: "ITEM ONE", Amount: 15, Unit: 1}},
	}

	t.Run("mixed receipt detail success and failure keeps usable receipt and reports barcode in PartialErrors", func(t *testing.T) {
		handler := &captureLogHandler{}
		client := &fakeCostcoClient{
			receipts:   &costcogo.ReceiptsWithCountsResponse{Receipts: []costcogo.Receipt{summaryR1, summaryR2}},
			details:    map[string]*costcogo.Receipt{"BAR_OK_1": fullR1},
			detailErrs: map[string]error{"BAR_FAIL_2": netErr1},
		}
		p := newTestProvider(client, slog.New(handler))

		res, err := p.FetchOrders(context.Background(), opts)
		require.NoError(t, err)
		require.Len(t, res.Orders, 1)
		assert.Equal(t, "BAR_OK_1", res.Orders[0].GetID())
		require.Len(t, res.Orders[0].GetItems(), 1)
		require.Len(t, res.PartialErrors, 1)
		assert.ErrorIs(t, res.PartialErrors[0], netErr1)
		assert.Contains(t, res.PartialErrors[0].Error(), "BAR_FAIL_2")
		assert.Equal(t, []string{"BAR_OK_1", "BAR_FAIL_2"}, client.detailCalls)
		assert.False(t, handler.hasLevel(slog.LevelError), "provider must not log ERROR for PartialErrors")
	})

	t.Run("all receipt details failing with no usable online orders returns fatal error", func(t *testing.T) {
		client := &fakeCostcoClient{
			receipts: &costcogo.ReceiptsWithCountsResponse{Receipts: []costcogo.Receipt{summaryR1, summaryR2}},
			detailErrs: map[string]error{
				"BAR_OK_1":   netErr1,
				"BAR_FAIL_2": netErr2,
			},
		}
		p := newTestProvider(client, slog.New(slog.DiscardHandler))

		res, err := p.FetchOrders(context.Background(), opts)
		require.Error(t, err)
		assert.ErrorIs(t, err, netErr1)
		assert.ErrorIs(t, err, netErr2)
		assert.Contains(t, err.Error(), "BAR_OK_1")
		assert.Contains(t, err.Error(), "BAR_FAIL_2")
		assert.Empty(t, res.Orders)
		assert.Empty(t, res.PartialErrors)
	})

	t.Run("all receipt details failing when online order succeeded retains online order and surfaces PartialErrors", func(t *testing.T) {
		client := &fakeCostcoClient{
			online:   onlineResp,
			receipts: &costcogo.ReceiptsWithCountsResponse{Receipts: []costcogo.Receipt{summaryR1, summaryR2}},
			detailErrs: map[string]error{
				"BAR_OK_1":   netErr1,
				"BAR_FAIL_2": netErr2,
			},
		}
		p := newTestProvider(client, slog.New(slog.DiscardHandler))

		res, err := p.FetchOrders(context.Background(), opts)
		require.NoError(t, err)
		require.Len(t, res.Orders, 1)
		assert.Equal(t, "ONLINE_1", res.Orders[0].GetID())
		require.Len(t, res.PartialErrors, 2)
		assert.ErrorIs(t, res.PartialErrors[0], netErr1)
		assert.Contains(t, res.PartialErrors[0].Error(), "BAR_OK_1")
		assert.ErrorIs(t, res.PartialErrors[1], netErr2)
		assert.Contains(t, res.PartialErrors[1].Error(), "BAR_FAIL_2")
	})

	t.Run("nil receipt detail with nil error is treated as detail failure", func(t *testing.T) {
		client := &fakeCostcoClient{
			receipts: &costcogo.ReceiptsWithCountsResponse{Receipts: []costcogo.Receipt{summaryR1, summaryR2}},
			details: map[string]*costcogo.Receipt{
				"BAR_OK_1":   fullR1,
				"BAR_FAIL_2": nil,
			},
		}
		p := newTestProvider(client, slog.New(slog.DiscardHandler))

		res, err := p.FetchOrders(context.Background(), opts)
		require.NoError(t, err)
		require.Len(t, res.Orders, 1)
		assert.Equal(t, "BAR_OK_1", res.Orders[0].GetID())
		require.Len(t, res.PartialErrors, 1)
		assert.Contains(t, res.PartialErrors[0].Error(), "BAR_FAIL_2")
		assert.Contains(t, res.PartialErrors[0].Error(), "empty receipt detail")
	})

	t.Run("all nil receipt details with no online orders returns fatal error", func(t *testing.T) {
		client := &fakeCostcoClient{
			receipts: &costcogo.ReceiptsWithCountsResponse{Receipts: []costcogo.Receipt{summaryR2}},
			details:  map[string]*costcogo.Receipt{"BAR_FAIL_2": nil},
		}
		p := newTestProvider(client, slog.New(slog.DiscardHandler))

		res, err := p.FetchOrders(context.Background(), opts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "BAR_FAIL_2")
		assert.Empty(t, res.Orders)
		assert.Empty(t, res.PartialErrors)
	})

	t.Run("auth error on GetReceiptDetail fails fast without calling subsequent receipts or returning summary fallback", func(t *testing.T) {
		client := &fakeCostcoClient{
			online:     onlineResp,
			receipts:   &costcogo.ReceiptsWithCountsResponse{Receipts: []costcogo.Receipt{summaryR1, summaryR2}},
			details:    map[string]*costcogo.Receipt{"BAR_FAIL_2": fullR1},
			detailErrs: map[string]error{"BAR_OK_1": authErr},
		}
		p := newTestProvider(client, slog.New(slog.DiscardHandler))

		res, err := p.FetchOrders(context.Background(), opts)
		require.Error(t, err)
		assert.True(t, IsAuthError(err))
		assert.ErrorIs(t, err, costcogo.ErrAuth)
		assert.Contains(t, err.Error(), "BAR_OK_1")
		assert.Empty(t, res.Orders)
		assert.Empty(t, res.PartialErrors)
		assert.Equal(t, []string{"BAR_OK_1"}, client.detailCalls)
	})

	t.Run("deadline exceeded on GetReceiptDetail fails fast without calling subsequent receipts", func(t *testing.T) {
		client := &fakeCostcoClient{
			online:     onlineResp,
			receipts:   &costcogo.ReceiptsWithCountsResponse{Receipts: []costcogo.Receipt{summaryR1, summaryR2}},
			detailErrs: map[string]error{"BAR_OK_1": context.DeadlineExceeded},
		}
		p := newTestProvider(client, slog.New(slog.DiscardHandler))

		res, err := p.FetchOrders(context.Background(), opts)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Contains(t, err.Error(), "BAR_OK_1")
		assert.Empty(t, res.Orders)
		assert.Empty(t, res.PartialErrors)
		assert.Equal(t, []string{"BAR_OK_1"}, client.detailCalls)
	})

	t.Run("auth error on GetReceipts when GetOnlineOrders succeeds fails fast", func(t *testing.T) {
		client := &fakeCostcoClient{
			online:      onlineResp,
			receiptsErr: authErr,
		}
		p := newTestProvider(client, slog.New(slog.DiscardHandler))

		res, err := p.FetchOrders(context.Background(), opts)
		require.Error(t, err)
		assert.True(t, IsAuthError(err))
		assert.ErrorIs(t, err, costcogo.ErrAuth)
		assert.Empty(t, res.Orders)
		assert.Empty(t, res.PartialErrors)
	})

	t.Run("online error plus all receipt details failing returns fatal error joining both", func(t *testing.T) {
		client := &fakeCostcoClient{
			onlineErr:  netErr1,
			receipts:   &costcogo.ReceiptsWithCountsResponse{Receipts: []costcogo.Receipt{summaryR1}},
			detailErrs: map[string]error{"BAR_OK_1": netErr2},
		}
		p := newTestProvider(client, slog.New(slog.DiscardHandler))

		res, err := p.FetchOrders(context.Background(), opts)
		require.Error(t, err)
		assert.ErrorIs(t, err, netErr1)
		assert.ErrorIs(t, err, netErr2)
		assert.Contains(t, err.Error(), "BAR_OK_1")
		assert.Empty(t, res.Orders)
		assert.Empty(t, res.PartialErrors)
	})

	t.Run("IncludeDetails=false keeps summary receipts without calling GetReceiptDetail or adding PartialErrors", func(t *testing.T) {
		noDetails := opts
		noDetails.IncludeDetails = false
		client := &fakeCostcoClient{
			receipts:   &costcogo.ReceiptsWithCountsResponse{Receipts: []costcogo.Receipt{summaryR1, summaryR2}},
			detailErrs: map[string]error{"BAR_OK_1": netErr1, "BAR_FAIL_2": netErr2},
		}
		p := newTestProvider(client, slog.New(slog.DiscardHandler))

		res, err := p.FetchOrders(context.Background(), noDetails)
		require.NoError(t, err)
		require.Len(t, res.Orders, 2)
		assert.Empty(t, res.PartialErrors)
		assert.Empty(t, client.detailCalls)
	})

	t.Run("only intentionally skipped non-card receipts with no errors returns empty without error", func(t *testing.T) {
		nonCard := costcogo.Receipt{
			TransactionBarcode: "NONCARD_1",
			DocumentType:       "WarehouseReceipts",
			TransactionDate:    "2026-12-03",
			Total:              50,
			SubTotal:           50,
			TenderArray:        []costcogo.Tender{{TenderDescription: "EXEC REBATE", AmountTender: 50}},
		}
		client := &fakeCostcoClient{
			receipts: &costcogo.ReceiptsWithCountsResponse{Receipts: []costcogo.Receipt{nonCard}},
			details:  map[string]*costcogo.Receipt{"NONCARD_1": &nonCard},
		}
		p := newTestProvider(client, slog.New(slog.DiscardHandler))

		res, err := p.FetchOrders(context.Background(), opts)
		require.NoError(t, err)
		assert.Empty(t, res.Orders)
		assert.Empty(t, res.PartialErrors)
	})
}

type cancelingDetailCostcoClient struct {
	cancel      context.CancelFunc
	receipts    *costcogo.ReceiptsWithCountsResponse
	detailCalls []string
}

func (c *cancelingDetailCostcoClient) GetOnlineOrders(_ context.Context, _, _ string, _, _ int) (*costcogo.OnlineOrdersResponse, error) {
	return &costcogo.OnlineOrdersResponse{}, nil
}

func (c *cancelingDetailCostcoClient) GetReceipts(_ context.Context, _, _, _, _ string) (*costcogo.ReceiptsWithCountsResponse, error) {
	return c.receipts, nil
}

func (c *cancelingDetailCostcoClient) GetReceiptDetail(_ context.Context, barcode, _ string) (*costcogo.Receipt, error) {
	c.detailCalls = append(c.detailCalls, barcode)
	c.cancel()
	return nil, context.Canceled
}
