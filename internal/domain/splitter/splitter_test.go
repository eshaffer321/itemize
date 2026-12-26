package splitter

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockOrder implements providers.Order interface for testing
type mockOrder struct {
	id       string
	date     time.Time
	total    float64
	subtotal float64
	tax      float64
	tip      float64
	fees     float64
	items    []providers.OrderItem
}

func (m *mockOrder) GetID() string                   { return m.id }
func (m *mockOrder) GetDate() time.Time              { return m.date }
func (m *mockOrder) GetTotal() float64               { return m.total }
func (m *mockOrder) GetSubtotal() float64            { return m.subtotal }
func (m *mockOrder) GetTax() float64                 { return m.tax }
func (m *mockOrder) GetTip() float64                 { return m.tip }
func (m *mockOrder) GetFees() float64                { return m.fees }
func (m *mockOrder) GetItems() []providers.OrderItem { return m.items }
func (m *mockOrder) GetProviderName() string         { return "Test Provider" }
func (m *mockOrder) GetRawData() interface{}         { return nil }

// mockOrderItem implements providers.OrderItem interface for testing
type mockOrderItem struct {
	name      string
	price     float64
	quantity  float64
	unitPrice float64
	sku       string
	category  string
}

func (m *mockOrderItem) GetName() string       { return m.name }
func (m *mockOrderItem) GetPrice() float64     { return m.price }
func (m *mockOrderItem) GetQuantity() float64  { return m.quantity }
func (m *mockOrderItem) GetUnitPrice() float64 { return m.unitPrice }
func (m *mockOrderItem) GetSKU() string        { return m.sku }
func (m *mockOrderItem) GetCategory() string   { return m.category }

// mockCategorizer implements categorization for testing
type mockCategorizer struct {
	result *categorizer.CategorizationResult
	err    error
}

func (m *mockCategorizer) CategorizeItems(ctx context.Context, items []categorizer.Item, categories []categorizer.Category) (*categorizer.CategorizationResult, error) {
	return m.result, m.err
}

// TestSplitter_TwoCategories tests splitting into two categories
func TestSplitter_TwoCategories(t *testing.T) {
	// Arrange: Create order with items in two categories (Groceries + Electronics)
	order := &mockOrder{
		id:       "ORDER456",
		date:     time.Date(2024, 1, 20, 0, 0, 0, 0, time.UTC),
		total:    165.00,
		subtotal: 150.00,
		tax:      15.00,
		items: []providers.OrderItem{
			&mockOrderItem{name: "Milk", price: 3.99, quantity: 1},
			&mockOrderItem{name: "Bread", price: 2.50, quantity: 1},
			&mockOrderItem{name: "Phone Charger", price: 20.00, quantity: 1},
			&mockOrderItem{name: "Batteries", price: 15.00, quantity: 1},
		},
	}

	transaction := &monarch.Transaction{
		ID:     "TXN456",
		Amount: -165.00, // Negative for purchase
	}

	categories := []categorizer.Category{
		{ID: "cat_groceries", Name: "Groceries"},
		{ID: "cat_electronics", Name: "Electronics"},
	}

	monarchCategories := []*monarch.TransactionCategory{
		{ID: "cat_groceries", Name: "Groceries"},
		{ID: "cat_electronics", Name: "Electronics"},
	}

	// Mock categorizer: 2 Groceries, 2 Electronics
	mockCat := &mockCategorizer{
		result: &categorizer.CategorizationResult{
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "Milk", CategoryID: "cat_groceries", CategoryName: "Groceries", Confidence: 1.0},
				{ItemName: "Bread", CategoryID: "cat_groceries", CategoryName: "Groceries", Confidence: 1.0},
				{ItemName: "Phone Charger", CategoryID: "cat_electronics", CategoryName: "Electronics", Confidence: 1.0},
				{ItemName: "Batteries", CategoryID: "cat_electronics", CategoryName: "Electronics", Confidence: 1.0},
			},
		},
	}

	splitter := NewSplitter(mockCat)

	// Act: Create splits
	ctx := context.Background()
	res, err := splitter.SplitOrder(ctx, order, transaction, categories, monarchCategories)

	// Assert: Should create 2 splits
	require.NoError(t, err)
	splits := res.Splits
	require.NotNil(t, splits, "Multi-category order should create splits")
	assert.Len(t, splits, 2, "Should create 2 splits for 2 categories")

	// Verify splits sum to transaction amount
	totalSplits := 0.0
	for _, split := range splits {
		totalSplits += split.Amount
	}
	assert.InDelta(t, transaction.Amount, totalSplits, 0.01, "Splits should sum to transaction amount")

	// Verify each split has correct category and proper notes format
	for _, split := range splits {
		assert.NotEmpty(t, split.CategoryID, "Split should have category ID")
		assert.NotEmpty(t, split.Notes, "Split should have notes")
		assert.Contains(t, split.Notes, ":", "Notes should contain category name with colon")
	}
}

// TestSplitter_ThreeCategories tests splitting into multiple categories with tax distribution
func TestSplitter_ThreeCategories(t *testing.T) {
	// Arrange: Create order with items in three categories
	order := &mockOrder{
		id:       "ORDER789",
		date:     time.Date(2024, 1, 25, 0, 0, 0, 0, time.UTC),
		total:    220.00,
		subtotal: 200.00,
		tax:      20.00,
		items: []providers.OrderItem{
			&mockOrderItem{name: "Milk", price: 4.00, quantity: 1},
			&mockOrderItem{name: "Phone Charger", price: 20.00, quantity: 1},
			&mockOrderItem{name: "Shampoo", price: 8.00, quantity: 1},
		},
	}

	transaction := &monarch.Transaction{
		ID:     "TXN789",
		Amount: -220.00,
	}

	categories := []categorizer.Category{
		{ID: "cat_groceries", Name: "Groceries"},
		{ID: "cat_electronics", Name: "Electronics"},
		{ID: "cat_personal_care", Name: "Personal Care"},
	}

	monarchCategories := []*monarch.TransactionCategory{
		{ID: "cat_groceries", Name: "Groceries"},
		{ID: "cat_electronics", Name: "Electronics"},
		{ID: "cat_personal_care", Name: "Personal Care"},
	}

	mockCat := &mockCategorizer{
		result: &categorizer.CategorizationResult{
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "Milk", CategoryID: "cat_groceries", CategoryName: "Groceries", Confidence: 1.0},
				{ItemName: "Phone Charger", CategoryID: "cat_electronics", CategoryName: "Electronics", Confidence: 1.0},
				{ItemName: "Shampoo", CategoryID: "cat_personal_care", CategoryName: "Personal Care", Confidence: 1.0},
			},
		},
	}

	splitter := NewSplitter(mockCat)

	// Act
	ctx := context.Background()
	res, err := splitter.SplitOrder(ctx, order, transaction, categories, monarchCategories)

	// Assert
	require.NoError(t, err)
	splits := res.Splits
	require.NotNil(t, splits)
	assert.Len(t, splits, 3, "Should create 3 splits for 3 categories")

	// Verify splits sum exactly to transaction amount
	totalSplits := 0.0
	for _, split := range splits {
		totalSplits += split.Amount
	}
	assert.InDelta(t, transaction.Amount, totalSplits, 0.01, "Splits should sum to transaction amount")
}

// TestSplitter_NegativeAmount tests handling of returns (positive amounts)
func TestSplitter_NegativeAmount(t *testing.T) {
	// Arrange: Order with positive total (return/refund)
	order := &mockOrder{
		id:       "ORDER999",
		date:     time.Date(2024, 1, 30, 0, 0, 0, 0, time.UTC),
		total:    -55.00, // Negative subtotal = return
		subtotal: -50.00,
		tax:      -5.00,
		items: []providers.OrderItem{
			&mockOrderItem{name: "Returned Item 1", price: -30.00, quantity: 1},
			&mockOrderItem{name: "Returned Item 2", price: -20.00, quantity: 1},
		},
	}

	transaction := &monarch.Transaction{
		ID:     "TXN999",
		Amount: 55.00, // Positive for refund
	}

	categories := []categorizer.Category{
		{ID: "cat_groceries", Name: "Groceries"},
		{ID: "cat_electronics", Name: "Electronics"},
	}

	monarchCategories := []*monarch.TransactionCategory{
		{ID: "cat_groceries", Name: "Groceries"},
		{ID: "cat_electronics", Name: "Electronics"},
	}

	mockCat := &mockCategorizer{
		result: &categorizer.CategorizationResult{
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "Returned Item 1", CategoryID: "cat_groceries", CategoryName: "Groceries", Confidence: 1.0},
				{ItemName: "Returned Item 2", CategoryID: "cat_electronics", CategoryName: "Electronics", Confidence: 1.0},
			},
		},
	}

	splitter := NewSplitter(mockCat)

	// Act
	ctx := context.Background()
	res, err := splitter.SplitOrder(ctx, order, transaction, categories, monarchCategories)

	// Assert
	require.NoError(t, err)
	splits := res.Splits
	require.NotNil(t, splits)
	assert.Len(t, splits, 2)

	// All splits should be positive (refund)
	for _, split := range splits {
		assert.Positive(t, split.Amount, "Refund splits should be positive")
	}

	// Verify sum
	totalSplits := 0.0
	for _, split := range splits {
		totalSplits += split.Amount
	}
	assert.InDelta(t, transaction.Amount, totalSplits, 0.01, "Splits should sum to transaction amount")
}

// TestSplitter_ItemDetailsInNotes tests proper formatting of item details in notes
func TestSplitter_ItemDetailsInNotes(t *testing.T) {
	// Arrange: Order with items having quantity > 1
	order := &mockOrder{
		id:       "ORDER111",
		date:     time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC),
		total:    88.00,
		subtotal: 80.00,
		tax:      8.00,
		items: []providers.OrderItem{
			&mockOrderItem{name: "Milk", price: 4.00, quantity: 2},       // Should show (x2)
			&mockOrderItem{name: "Bread", price: 2.50, quantity: 1},      // No quantity
			&mockOrderItem{name: "USB Cable", price: 10.00, quantity: 3}, // Should show (x3)
		},
	}

	transaction := &monarch.Transaction{
		ID:     "TXN111",
		Amount: -88.00,
	}

	categories := []categorizer.Category{
		{ID: "cat_groceries", Name: "Groceries"},
		{ID: "cat_electronics", Name: "Electronics"},
	}

	monarchCategories := []*monarch.TransactionCategory{
		{ID: "cat_groceries", Name: "Groceries"},
		{ID: "cat_electronics", Name: "Electronics"},
	}

	mockCat := &mockCategorizer{
		result: &categorizer.CategorizationResult{
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "Milk", CategoryID: "cat_groceries", CategoryName: "Groceries", Confidence: 1.0},
				{ItemName: "Bread", CategoryID: "cat_groceries", CategoryName: "Groceries", Confidence: 1.0},
				{ItemName: "USB Cable", CategoryID: "cat_electronics", CategoryName: "Electronics", Confidence: 1.0},
			},
		},
	}

	splitter := NewSplitter(mockCat)

	// Act
	ctx := context.Background()
	res, err := splitter.SplitOrder(ctx, order, transaction, categories, monarchCategories)

	// Assert
	require.NoError(t, err)
	splits := res.Splits
	require.NotNil(t, splits)

	// Find the Groceries split and verify notes format
	var groceriesSplit *monarch.TransactionSplit
	for _, split := range splits {
		if split.CategoryID == "cat_groceries" {
			groceriesSplit = split
			break
		}
	}
	require.NotNil(t, groceriesSplit, "Should have a Groceries split")

	// Notes should contain "Milk (x2)" and "Bread" (no quantity suffix)
	assert.Contains(t, groceriesSplit.Notes, "Milk (x2)", "Should show quantity for items > 1")
	assert.Contains(t, groceriesSplit.Notes, "Bread", "Should include item name")
	assert.NotContains(t, groceriesSplit.Notes, "Bread (x1)", "Should not show (x1) for quantity 1")

	// Find Electronics split
	var electronicsSplit *monarch.TransactionSplit
	for _, split := range splits {
		if split.CategoryID == "cat_electronics" {
			electronicsSplit = split
			break
		}
	}
	require.NotNil(t, electronicsSplit, "Should have an Electronics split")
	assert.Contains(t, electronicsSplit.Notes, "USB Cable (x3)", "Should show quantity for items > 1")
}

// TestSplitter_RoundingAdjustment tests that rounding remainders go to the largest split
// by absolute amount and that splits sum exactly to the transaction amount.
func TestSplitter_RoundingAdjustment(t *testing.T) {
	type expectedSplit struct {
		categoryID string
		amount     float64
	}

	tests := []struct {
		name              string
		orderID           string
		subtotal          float64
		tax               float64
		total             float64
		transactionAmount float64
		items             []providers.OrderItem
		categories        []categorizer.Category
		monarchCategories []*monarch.TransactionCategory
		categorizations   []categorizer.ItemCategorization
		wantSplits        []expectedSplit
	}{
		{
			name:              "unequal purchase categories (smaller first) gives leftover cent to largest",
			orderID:           "ORDER_ROUNDING_UNEQUAL",
			subtotal:          30.00,
			tax:               0.99,
			total:             31.00,
			transactionAmount: -31.00,
			items: []providers.OrderItem{
				&mockOrderItem{name: "Small Item", price: 10.00, quantity: 1},
				&mockOrderItem{name: "Large Item", price: 20.00, quantity: 1},
			},
			categories: []categorizer.Category{
				{ID: "cat_groceries", Name: "Groceries"},
				{ID: "cat_electronics", Name: "Electronics"},
			},
			monarchCategories: []*monarch.TransactionCategory{
				{ID: "cat_groceries", Name: "Groceries"},
				{ID: "cat_electronics", Name: "Electronics"},
			},
			categorizations: []categorizer.ItemCategorization{
				{ItemName: "Small Item", CategoryID: "cat_groceries", CategoryName: "Groceries", Confidence: 1.0},
				{ItemName: "Large Item", CategoryID: "cat_electronics", CategoryName: "Electronics", Confidence: 1.0},
			},
			wantSplits: []expectedSplit{
				{categoryID: "cat_groceries", amount: -10.33},
				{categoryID: "cat_electronics", amount: -20.67},
			},
		},
		{
			name:              "three purchase categories with largest in middle absorbs tax-rounding cent",
			orderID:           "ORDER_ROUNDING_THREE",
			subtotal:          60.00,
			tax:               2.00,
			total:             62.00,
			transactionAmount: -62.00,
			items: []providers.OrderItem{
				&mockOrderItem{name: "Small A", price: 10.00, quantity: 1},
				&mockOrderItem{name: "Large B", price: 40.00, quantity: 1},
				&mockOrderItem{name: "Small C", price: 10.00, quantity: 1},
			},
			categories: []categorizer.Category{
				{ID: "cat_groceries", Name: "Groceries"},
				{ID: "cat_electronics", Name: "Electronics"},
				{ID: "cat_home", Name: "Home & Garden"},
			},
			monarchCategories: []*monarch.TransactionCategory{
				{ID: "cat_groceries", Name: "Groceries"},
				{ID: "cat_electronics", Name: "Electronics"},
				{ID: "cat_home", Name: "Home & Garden"},
			},
			categorizations: []categorizer.ItemCategorization{
				{ItemName: "Small A", CategoryID: "cat_groceries", CategoryName: "Groceries", Confidence: 1.0},
				{ItemName: "Large B", CategoryID: "cat_electronics", CategoryName: "Electronics", Confidence: 1.0},
				{ItemName: "Small C", CategoryID: "cat_home", CategoryName: "Home & Garden", Confidence: 1.0},
			},
			wantSplits: []expectedSplit{
				{categoryID: "cat_groceries", amount: -10.33},
				{categoryID: "cat_electronics", amount: -41.34},
				{categoryID: "cat_home", amount: -10.33},
			},
		},
		{
			name:              "unequal return categories (positive amounts, smaller first) gives leftover cent to largest",
			orderID:           "ORDER_ROUNDING_RETURN",
			subtotal:          30.00,
			tax:               0.99,
			total:             31.00,
			transactionAmount: 31.00,
			items: []providers.OrderItem{
				&mockOrderItem{name: "Small Return", price: 10.00, quantity: 1},
				&mockOrderItem{name: "Large Return", price: 20.00, quantity: 1},
			},
			categories: []categorizer.Category{
				{ID: "cat_groceries", Name: "Groceries"},
				{ID: "cat_electronics", Name: "Electronics"},
			},
			monarchCategories: []*monarch.TransactionCategory{
				{ID: "cat_groceries", Name: "Groceries"},
				{ID: "cat_electronics", Name: "Electronics"},
			},
			categorizations: []categorizer.ItemCategorization{
				{ItemName: "Small Return", CategoryID: "cat_groceries", CategoryName: "Groceries", Confidence: 1.0},
				{ItemName: "Large Return", CategoryID: "cat_electronics", CategoryName: "Electronics", Confidence: 1.0},
			},
			wantSplits: []expectedSplit{
				{categoryID: "cat_groceries", amount: 10.33},
				{categoryID: "cat_electronics", amount: 20.67},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			order := &mockOrder{
				id:       tt.orderID,
				date:     time.Date(2024, 2, 10, 0, 0, 0, 0, time.UTC),
				total:    tt.total,
				subtotal: tt.subtotal,
				tax:      tt.tax,
				items:    tt.items,
			}
			transaction := &monarch.Transaction{
				ID:     "TXN_" + tt.orderID,
				Amount: tt.transactionAmount,
			}
			mockCat := &mockCategorizer{
				result: &categorizer.CategorizationResult{
					Categorizations: tt.categorizations,
				},
			}

			splitter := NewSplitter(mockCat)
			res, err := splitter.SplitOrder(context.Background(), order, transaction, tt.categories, tt.monarchCategories)

			require.NoError(t, err)
			require.Len(t, res.Splits, len(tt.wantSplits))

			totalSplits := 0.0
			for i, want := range tt.wantSplits {
				assert.Equal(t, want.categoryID, res.Splits[i].CategoryID, "split %d category", i)
				assert.Equal(t, want.amount, res.Splits[i].Amount, "split %d amount", i)
				totalSplits += res.Splits[i].Amount
			}
			totalSplits = math.Round(totalSplits*100) / 100
			assert.Equal(t, tt.transactionAmount, totalSplits, "splits must sum exactly to transaction amount")
		})
	}
}

// TestSplitter_NotesFormatting tests the new newline-delimited format with prices
func TestSplitter_NotesFormatting(t *testing.T) {
	// Arrange: Order with multiple items to test note formatting
	order := &mockOrder{
		id:       "ORDER_NOTES",
		date:     time.Date(2024, 2, 20, 0, 0, 0, 0, time.UTC),
		total:    110.00,
		subtotal: 100.00,
		tax:      10.00,
		items: []providers.OrderItem{
			&mockOrderItem{name: "GUAC BOWL", price: 9.99, quantity: 1},
			&mockOrderItem{name: "MILK", price: 5.00, quantity: 2}, // Quantity > 1
			&mockOrderItem{name: "BREAD", price: 3.50, quantity: 1},
			&mockOrderItem{name: "USB CABLE", price: 12.00, quantity: 3}, // Electronics
		},
	}

	transaction := &monarch.Transaction{
		ID:     "TXN_NOTES",
		Amount: -110.00,
	}

	categories := []categorizer.Category{
		{ID: "cat_groceries", Name: "Groceries"},
		{ID: "cat_electronics", Name: "Electronics"},
	}

	monarchCategories := []*monarch.TransactionCategory{
		{ID: "cat_groceries", Name: "Groceries"},
		{ID: "cat_electronics", Name: "Electronics"},
	}

	mockCat := &mockCategorizer{
		result: &categorizer.CategorizationResult{
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "GUAC BOWL", CategoryID: "cat_groceries", CategoryName: "Groceries", Confidence: 1.0},
				{ItemName: "MILK", CategoryID: "cat_groceries", CategoryName: "Groceries", Confidence: 1.0},
				{ItemName: "BREAD", CategoryID: "cat_groceries", CategoryName: "Groceries", Confidence: 1.0},
				{ItemName: "USB CABLE", CategoryID: "cat_electronics", CategoryName: "Electronics", Confidence: 1.0},
			},
		},
	}

	splitter := NewSplitter(mockCat)
	ctx := context.Background()

	// Act
	res, err := splitter.SplitOrder(ctx, order, transaction, categories, monarchCategories)

	// Assert
	require.NoError(t, err)
	splits := res.Splits
	require.NotNil(t, splits)
	assert.Len(t, splits, 2)

	// Find the Groceries split
	var groceriesSplit *monarch.TransactionSplit
	for _, split := range splits {
		if split.CategoryID == "cat_groceries" {
			groceriesSplit = split
			break
		}
	}
	require.NotNil(t, groceriesSplit, "Should have a Groceries split")

	// Verify new format: newline-delimited with prices
	assert.Contains(t, groceriesSplit.Notes, "Groceries:\n", "Should have category header with newline")
	assert.Contains(t, groceriesSplit.Notes, "- GUAC BOWL $9.99", "Should show item with price")
	assert.Contains(t, groceriesSplit.Notes, "- MILK (x2) $5.00", "Should show quantity and price")
	assert.Contains(t, groceriesSplit.Notes, "- BREAD $3.50", "Should show item with price")

	// Verify items are on separate lines (not comma-separated)
	assert.NotContains(t, groceriesSplit.Notes, "GUAC BOWL, MILK", "Should NOT be comma-separated")

	// Find Electronics split
	var electronicsSplit *monarch.TransactionSplit
	for _, split := range splits {
		if split.CategoryID == "cat_electronics" {
			electronicsSplit = split
			break
		}
	}
	require.NotNil(t, electronicsSplit, "Should have an Electronics split")
	assert.Contains(t, electronicsSplit.Notes, "- USB CABLE (x3) $12.00", "Should show quantity and price")
}

// TestSplitter_SingleCategoryNoteFormatting tests note formatting for single-category orders
func TestSplitter_SingleCategoryNoteFormatting(t *testing.T) {
	// Arrange
	order := &mockOrder{
		id:       "ORDER_SINGLE_NOTES",
		date:     time.Date(2024, 2, 22, 0, 0, 0, 0, time.UTC),
		total:    33.00,
		subtotal: 30.00,
		tax:      3.00,
		items: []providers.OrderItem{
			&mockOrderItem{name: "EGGS", price: 4.99, quantity: 1},
			&mockOrderItem{name: "CHEESE", price: 8.00, quantity: 2},
		},
	}

	categories := []categorizer.Category{
		{ID: "cat_groceries", Name: "Groceries"},
	}

	mockCat := &mockCategorizer{
		result: &categorizer.CategorizationResult{
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "EGGS", CategoryID: "cat_groceries", CategoryName: "Groceries", Confidence: 1.0},
				{ItemName: "CHEESE", CategoryID: "cat_groceries", CategoryName: "Groceries", Confidence: 1.0},
			},
		},
	}

	splitter := NewSplitter(mockCat)
	ctx := context.Background()

	// Act
	res, err := splitter.SplitOrder(ctx, order, &monarch.Transaction{ID: "TXN_SINGLE_NOTES", Amount: -33.00}, categories, nil)

	// Assert
	require.NoError(t, err)
	assert.Nil(t, res.Splits)
	assert.Equal(t, "cat_groceries", res.CategoryID)
	assert.Equal(t, "Groceries", res.CategoryName)
	notes := res.Notes

	// Verify new format for single-category notes
	assert.Contains(t, notes, "Groceries:\n", "Should have category header with newline")
	assert.Contains(t, notes, "- EGGS $4.99", "Should show item with price")
	assert.Contains(t, notes, "- CHEESE (x2) $8.00", "Should show quantity and price")
	assert.NotContains(t, notes, "EGGS, CHEESE", "Should NOT be comma-separated")
}

// TestSplitter_RoundingAdjustment_LargeDiscrepancy tests handling of larger rounding errors
func TestSplitter_RoundingAdjustment_LargeDiscrepancy(t *testing.T) {
	// Arrange: Simulate a scenario where calculated splits differ from transaction by 0.05
	order := &mockOrder{
		id:       "ORDER_LARGE_ROUND",
		date:     time.Date(2024, 2, 15, 0, 0, 0, 0, time.UTC),
		total:    100.05, // Will be -100.05 in transaction
		subtotal: 91.00,
		tax:      9.05, // 9.95% tax rate = awkward rounding
		items: []providers.OrderItem{
			&mockOrderItem{name: "Product X", price: 45.50, quantity: 1},
			&mockOrderItem{name: "Product Y", price: 45.50, quantity: 1},
		},
	}

	transaction := &monarch.Transaction{
		ID:     "TXN_LARGE_ROUND",
		Amount: -100.05,
	}

	categories := []categorizer.Category{
		{ID: "cat_groceries", Name: "Groceries"},
		{ID: "cat_electronics", Name: "Electronics"},
	}

	monarchCategories := []*monarch.TransactionCategory{
		{ID: "cat_groceries", Name: "Groceries"},
		{ID: "cat_electronics", Name: "Electronics"},
	}

	mockCat := &mockCategorizer{
		result: &categorizer.CategorizationResult{
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "Product X", CategoryID: "cat_groceries", CategoryName: "Groceries", Confidence: 1.0},
				{ItemName: "Product Y", CategoryID: "cat_electronics", CategoryName: "Electronics", Confidence: 1.0},
			},
		},
	}

	splitter := NewSplitter(mockCat)
	ctx := context.Background()

	// Act
	res, err := splitter.SplitOrder(ctx, order, transaction, categories, monarchCategories)

	// Assert
	require.NoError(t, err)
	splits := res.Splits
	require.NotNil(t, splits)
	require.Len(t, splits, 2)

	// Both categories round to -50.03 before adjustment; strict '>' keeps the
	// tie on the first split (cat_groceries), which absorbs the +0.01 adjustment.
	assert.Equal(t, "cat_groceries", splits[0].CategoryID)
	assert.Equal(t, -50.02, splits[0].Amount)
	assert.Equal(t, "cat_electronics", splits[1].CategoryID)
	assert.Equal(t, -50.03, splits[1].Amount)

	// Calculate sum (round to avoid floating point precision issues)
	totalSplits := 0.0
	for _, split := range splits {
		totalSplits += split.Amount
	}
	totalSplits = math.Round(totalSplits*100) / 100

	// Even with awkward tax rates, splits should sum to transaction amount
	assert.Equal(t, transaction.Amount, totalSplits,
		"Rounding adjustment should handle larger discrepancies (up to a few cents)")
}

// TestSplitter_RoundingToTwoDecimals tests that splits are rounded to 2 decimal places
// and still sum exactly to the transaction amount.
// This reproduces a production bug where Monarch API rejects splits because:
// 1. Splitter calculates splits with full float precision that sum correctly
// 2. Monarch rounds each split to 2 decimals before validating
// 3. The rounded sum differs from transaction amount by 1 cent
// Example: order 200014170484382 with transaction -47.57
func TestSplitter_RoundingToTwoDecimals(t *testing.T) {
	// Arrange: Reproduce exact production scenario
	// Order with gift card payment: total $48.32, gift card $0.75, bank charge $47.57
	// Items sum to $44.88 (less than subtotal due to how Walmart reports)
	order := &mockOrder{
		id:       "200014170484382",
		date:     time.Date(2024, 11, 26, 0, 0, 0, 0, time.UTC),
		total:    48.32,
		subtotal: 45.59,
		tax:      2.73,
		items: []providers.OrderItem{
			// Kid Needs
			&mockOrderItem{name: "Training Pants", price: 19.97, quantity: 1},
			// Groceries
			&mockOrderItem{name: "Red Onions", price: 3.24, quantity: 1},
			&mockOrderItem{name: "Lettuce", price: 3.84, quantity: 1},
			&mockOrderItem{name: "Marinara Sauce", price: 13.94, quantity: 2},
			&mockOrderItem{name: "Sesame Seeds", price: 2.96, quantity: 1},
			&mockOrderItem{name: "Cucumber", price: 0.16, quantity: 1},
			// Personal Care
			&mockOrderItem{name: "Toothbrush", price: 1.48, quantity: 1},
		},
	}

	// Transaction amount is the ledger charge (after gift card)
	transaction := &monarch.Transaction{
		ID:     "TXN_ROUND_TEST",
		Amount: -47.57, // Bank charge after $0.75 gift card
	}

	categories := []categorizer.Category{
		{ID: "cat_kid_needs", Name: "Kid Needs"},
		{ID: "cat_groceries", Name: "Groceries"},
		{ID: "cat_personal_care", Name: "Personal Care"},
	}

	monarchCategories := []*monarch.TransactionCategory{
		{ID: "cat_kid_needs", Name: "Kid Needs"},
		{ID: "cat_groceries", Name: "Groceries"},
		{ID: "cat_personal_care", Name: "Personal Care"},
	}

	// Mock categorizer returns 3 categories
	mockCat := &mockCategorizer{
		result: &categorizer.CategorizationResult{
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "Training Pants", CategoryID: "cat_kid_needs", CategoryName: "Kid Needs", Confidence: 1.0},
				{ItemName: "Red Onions", CategoryID: "cat_groceries", CategoryName: "Groceries", Confidence: 1.0},
				{ItemName: "Lettuce", CategoryID: "cat_groceries", CategoryName: "Groceries", Confidence: 1.0},
				{ItemName: "Marinara Sauce", CategoryID: "cat_groceries", CategoryName: "Groceries", Confidence: 1.0},
				{ItemName: "Sesame Seeds", CategoryID: "cat_groceries", CategoryName: "Groceries", Confidence: 1.0},
				{ItemName: "Cucumber", CategoryID: "cat_groceries", CategoryName: "Groceries", Confidence: 1.0},
				{ItemName: "Toothbrush", CategoryID: "cat_personal_care", CategoryName: "Personal Care", Confidence: 1.0},
			},
		},
	}

	splitter := NewSplitter(mockCat)
	ctx := context.Background()

	// Act
	res, err := splitter.SplitOrder(ctx, order, transaction, categories, monarchCategories)

	// Assert
	require.NoError(t, err)
	splits := res.Splits
	require.NotNil(t, splits)
	assert.Len(t, splits, 3)

	// KEY ASSERTION: Each split must be rounded to exactly 2 decimal places
	for i, split := range splits {
		rounded := math.Round(split.Amount*100) / 100
		assert.Equal(t, rounded, split.Amount,
			"Split %d should be rounded to 2 decimal places, got %.15f", i, split.Amount)
	}

	// KEY ASSERTION: Rounded splits must sum EXACTLY to transaction amount
	totalSplits := 0.0
	for _, split := range splits {
		totalSplits += split.Amount
	}

	// Use exact equality - the rounded splits must sum to exactly -47.57
	assert.Equal(t, transaction.Amount, totalSplits,
		"Rounded splits must sum exactly to transaction amount (Monarch will reject otherwise)")
}

type capturingCategorizer struct {
	capturedItems []categorizer.Item
	result        *categorizer.CategorizationResult
}

func (c *capturingCategorizer) CategorizeItems(
	_ context.Context,
	items []categorizer.Item,
	_ []categorizer.Category,
) (*categorizer.CategorizationResult, error) {
	c.capturedItems = append([]categorizer.Item(nil), items...)
	return c.result, nil
}

func TestSplitter_ForwardsRetailerCategoryAndProviderToCategorizer(t *testing.T) {
	order := &mockOrder{
		id:       "TARGET-1",
		date:     time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		total:    10.00,
		subtotal: 10.00,
		items: []providers.OrderItem{
			&mockOrderItem{name: "Organic Milk", price: 5.00, quantity: 1, sku: " SKU-MILK ", category: "Dairy"},
			&mockOrderItem{name: "Dog Treats", price: 5.00, quantity: 2, sku: "SKU-DOG", category: "Pet Supplies"},
		},
	}
	tx := &monarch.Transaction{ID: "TXN-1", Amount: -10.00}
	cats := []categorizer.Category{
		{ID: "cat_groc", Name: "Groceries"},
		{ID: "cat_pets", Name: "Pets"},
	}

	capCat := &capturingCategorizer{
		result: &categorizer.CategorizationResult{
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "Organic Milk", CategoryID: "cat_groc", CategoryName: "Groceries", Confidence: 1.0},
				{ItemName: "Dog Treats", CategoryID: "cat_pets", CategoryName: "Pets", Confidence: 1.0},
			},
		},
	}

	s := NewSplitter(capCat)
	_, err := s.SplitOrder(context.Background(), order, tx, cats, nil)
	require.NoError(t, err)

	require.Len(t, capCat.capturedItems, 2)
	assert.Equal(t, "SKU-MILK", capCat.capturedItems[0].SKU)
	assert.Equal(t, "Dairy", capCat.capturedItems[0].RetailerCategory)
	assert.Equal(t, "Test Provider", capCat.capturedItems[0].Provider)
	assert.Equal(t, "SKU-DOG", capCat.capturedItems[1].SKU)
	assert.Equal(t, "Pet Supplies", capCat.capturedItems[1].RetailerCategory)
	assert.Equal(t, "Test Provider", capCat.capturedItems[1].Provider)
}

func TestSplitter_SplitOrder_SingleAndMultiCategoryWithProvenance(t *testing.T) {
	tx := &monarch.Transaction{ID: "TXN-SPLIT", Amount: -15.00}
	cats := []categorizer.Category{
		{ID: "cat_groc", Name: "Groceries"},
		{ID: "cat_pets", Name: "Pets"},
	}

	t.Run("single category returns category metadata and provenance", func(t *testing.T) {
		order := &mockOrder{
			id:       "ORD-1",
			date:     time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
			total:    15.00,
			subtotal: 15.00,
			items:    []providers.OrderItem{&mockOrderItem{name: "Milk", price: 15.00, quantity: 1}},
		}
		capCat := &capturingCategorizer{
			result: &categorizer.CategorizationResult{
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Milk", CategoryID: "cat_groc", CategoryName: "Groceries", Confidence: 1.0, Source: categorizer.SourceCache},
				},
			},
		}
		res, err := NewSplitter(capCat).SplitOrder(context.Background(), order, tx, cats, nil)
		require.NoError(t, err)
		assert.Nil(t, res.Splits)
		assert.Equal(t, "cat_groc", res.CategoryID)
		assert.Equal(t, "Groceries", res.CategoryName)
		assert.Contains(t, res.Notes, "Groceries:")
		require.Len(t, res.Categorizations, 1)
		assert.Equal(t, categorizer.SourceCache, res.Categorizations[0].Source)
	})

	t.Run("multi category returns splits and provenance", func(t *testing.T) {
		order := &mockOrder{
			id:       "ORD-2",
			date:     time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
			total:    15.00,
			subtotal: 15.00,
			items: []providers.OrderItem{
				&mockOrderItem{name: "Milk", price: 5.00, quantity: 1},
				&mockOrderItem{name: "Dog Food", price: 10.00, quantity: 1},
			},
		}
		capCat := &capturingCategorizer{
			result: &categorizer.CategorizationResult{
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Milk", CategoryID: "cat_groc", CategoryName: "Groceries", Confidence: 1.0, Source: categorizer.SourceCache},
					{ItemName: "Dog Food", CategoryID: "cat_pets", CategoryName: "Pets", Confidence: 1.0, Source: categorizer.SourceRule},
				},
			},
		}
		res, err := NewSplitter(capCat).SplitOrder(context.Background(), order, tx, cats, nil)
		require.NoError(t, err)
		assert.Len(t, res.Splits, 2)
		assert.Empty(t, res.CategoryID)
		require.Len(t, res.Categorizations, 2)
		assert.Equal(t, categorizer.SourceRule, res.Categorizations[1].Source)
	})
}

func TestSplitter_SplitOrder_ReturnsCategorizerError(t *testing.T) {
	unavailable := errors.New("categorizer unavailable")
	order := &mockOrder{
		id:    "ORD-ERR",
		total: 5.00,
		items: []providers.OrderItem{&mockOrderItem{name: "Milk", price: 5.00, quantity: 1}},
	}
	res, err := NewSplitter(&mockCategorizer{err: unavailable}).SplitOrder(context.Background(), order, &monarch.Transaction{ID: "T", Amount: -5.00}, nil, nil)
	assert.Nil(t, res)
	assert.ErrorIs(t, err, unavailable)
}

func TestSplitter_SplitOrder_UnassignedSafety(t *testing.T) {
	tx := &monarch.Transaction{ID: "TXN-UNASSIGNED", Amount: -15.00}
	cats := []categorizer.Category{
		{ID: "cat_groc", Name: "Groceries"},
	}

	t.Run("all items unassigned returns nil splits and Unassigned notes", func(t *testing.T) {
		order := &mockOrder{
			id:       "ORD-U1",
			date:     time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
			total:    15.00,
			subtotal: 15.00,
			items:    []providers.OrderItem{&mockOrderItem{name: "Mystery", price: 15.00, quantity: 1}},
		}
		capCat := &capturingCategorizer{
			result: &categorizer.CategorizationResult{
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Mystery", CategoryID: "", CategoryName: "", Source: categorizer.SourceNone, NeedsReview: true},
				},
			},
		}
		res, err := NewSplitter(capCat).SplitOrder(context.Background(), order, tx, cats, nil)
		require.NoError(t, err)
		assert.Nil(t, res.Splits)
		assert.Empty(t, res.CategoryID)
		assert.Empty(t, res.CategoryName)
		assert.Equal(t, "Unassigned:\n- Mystery $15.00", res.Notes)
	})

	t.Run("mixed mapped and unassigned returns nil splits and grouped notes", func(t *testing.T) {
		order := &mockOrder{
			id:       "ORD-U2",
			date:     time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
			total:    15.00,
			subtotal: 15.00,
			items: []providers.OrderItem{
				&mockOrderItem{name: "Milk", price: 5.00, quantity: 1},
				&mockOrderItem{name: "Mystery", price: 10.00, quantity: 1},
			},
		}
		capCat := &capturingCategorizer{
			result: &categorizer.CategorizationResult{
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Milk", CategoryID: "cat_groc", CategoryName: "Groceries", Confidence: 1.0, Source: categorizer.SourceRule},
					{ItemName: "Mystery", CategoryID: "", CategoryName: "", Source: categorizer.SourceNone, NeedsReview: true},
				},
			},
		}
		res, err := NewSplitter(capCat).SplitOrder(context.Background(), order, tx, cats, nil)
		require.NoError(t, err)
		assert.Nil(t, res.Splits, "SplitOrder must never emit a split with empty CategoryID")
		assert.Empty(t, res.CategoryID)
		assert.Empty(t, res.CategoryName)
		assert.Equal(t, "Groceries:\n- Milk $5.00\n\nUnassigned:\n- Mystery $10.00", res.Notes)
	})
}

func TestSplitter_SetIncludeOrderLinks_ControlsAllMethods(t *testing.T) {
	tx := &monarch.Transaction{ID: "TXN-LINKS", Amount: -15.00}
	cats := []categorizer.Category{
		{ID: "cat_groc", Name: "Groceries"},
		{ID: "cat_pets", Name: "Pets"},
	}
	base := &mockOrder{
		id:       "ORD-LINKS",
		date:     time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
		total:    15.00,
		subtotal: 15.00,
		items: []providers.OrderItem{
			&mockOrderItem{name: "Milk", price: 5.00, quantity: 1},
			&mockOrderItem{name: "Dog Food", price: 10.00, quantity: 1},
		},
	}
	order := &orderWithRef{mockOrder: base, ref: "https://www.target.com/orders/912002749053897"}

	t.Run("SplitOrder respects SetIncludeOrderLinks(false)", func(t *testing.T) {
		capCat := &capturingCategorizer{
			result: &categorizer.CategorizationResult{
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Milk", CategoryID: "cat_groc", CategoryName: "Groceries"},
					{ItemName: "Dog Food", CategoryID: "cat_pets", CategoryName: "Pets"},
				},
			},
		}
		sp := NewSplitter(capCat)
		assert.True(t, sp.IncludeOrderLinks())
		sp.SetIncludeOrderLinks(false)
		assert.False(t, sp.IncludeOrderLinks())

		res, err := sp.SplitOrder(context.Background(), order, tx, cats, nil)
		require.NoError(t, err)
		require.Len(t, res.Splits, 2)
		assert.NotContains(t, res.Splits[0].Notes, "target.com")
		assert.NotContains(t, res.Splits[1].Notes, "target.com")
	})

	t.Run("SplitOrder and BuildSplitResult respect SetIncludeOrderLinks", func(t *testing.T) {
		const footer = "\n\nhttps://www.target.com/orders/912002749053897"
		singleCat := &capturingCategorizer{
			result: &categorizer.CategorizationResult{
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Milk", CategoryID: "cat_groc", CategoryName: "Groceries"},
					{ItemName: "Dog Food", CategoryID: "cat_groc", CategoryName: "Groceries"},
				},
			},
		}
		sp := NewSplitter(singleCat)
		singleOn, err := sp.SplitOrder(context.Background(), order, tx, cats, nil)
		require.NoError(t, err)
		assert.Nil(t, singleOn.Splits)
		assert.Equal(t, "Groceries:\n- Milk $5.00\n- Dog Food $10.00"+footer, singleOn.Notes)

		sp.SetIncludeOrderLinks(false)
		singleOff, err := sp.BuildSplitResult(order, tx, singleOn.Items, singleOn.Categorizations)
		require.NoError(t, err)
		assert.Equal(t, "Groceries:\n- Milk $5.00\n- Dog Food $10.00", singleOff.Notes)

		multiCat := &capturingCategorizer{
			result: &categorizer.CategorizationResult{
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Milk", CategoryID: "cat_groc", CategoryName: "Groceries"},
					{ItemName: "Dog Food", CategoryID: "cat_pets", CategoryName: "Pets"},
				},
			},
		}
		spMulti := NewSplitter(multiCat)
		multiOn, err := spMulti.SplitOrder(context.Background(), order, tx, cats, nil)
		require.NoError(t, err)
		require.Len(t, multiOn.Splits, 2)
		assert.Equal(t, "Groceries:\n- Milk $5.00"+footer, multiOn.Splits[0].Notes)

		spMulti.SetIncludeOrderLinks(false)
		multiOff, err := spMulti.BuildSplitResult(order, tx, multiOn.Items, multiOn.Categorizations)
		require.NoError(t, err)
		require.Len(t, multiOff.Splits, 2)
		assert.Equal(t, "Groceries:\n- Milk $5.00", multiOff.Splits[0].Notes)
		assert.Equal(t, "Pets:\n- Dog Food $10.00", multiOff.Splits[1].Notes)
	})
}

func TestSplitter_UnpricedOrdersAndZeroPriceRebates(t *testing.T) {
	cats := []categorizer.Category{
		{ID: "cat_groc", Name: "Groceries"},
		{ID: "cat_elec", Name: "Electronics"},
		{ID: "cat_care", Name: "Personal Care"},
	}

	t.Run("unpriced multi-category order writes grouped notes only without $0.00", func(t *testing.T) {
		order := &orderWithRef{
			mockOrder: &mockOrder{
				id:       "ONL-MULTI-1",
				date:     time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC),
				total:    125.00,
				subtotal: 0,
				tax:      0,
				items: []providers.OrderItem{
					&mockOrderItem{name: "Kirkland Coffee", price: 0, quantity: 2},
					&mockOrderItem{name: "Wi-Fi Router", price: 0, quantity: 1},
				},
			},
			ref: "Order #ONL-MULTI-1",
		}
		cat := &capturingCategorizer{
			result: &categorizer.CategorizationResult{
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Kirkland Coffee", CategoryID: "cat_groc", CategoryName: "Groceries", Confidence: 0.95, Source: categorizer.SourceLLM},
					{ItemName: "Wi-Fi Router", CategoryID: "cat_elec", CategoryName: "Electronics", Confidence: 0.95, Source: categorizer.SourceLLM},
				},
			},
		}

		res, err := NewSplitter(cat).SplitOrder(context.Background(), order, &monarch.Transaction{ID: "TXN-1", Amount: -125.00}, cats, nil)
		require.NoError(t, err)
		assert.Nil(t, res.Splits, "unpriced multi-category order must not fabricate splits")
		assert.Empty(t, res.CategoryID)
		assert.Empty(t, res.CategoryName)
		assert.Equal(t, "Groceries:\n- Kirkland Coffee (x2)\n\nElectronics:\n- Wi-Fi Router\n\nOrder #ONL-MULTI-1", res.Notes)
		assert.NotContains(t, res.Notes, "$0.00")
	})

	t.Run("unpriced single-category order assigns category and omits $0.00 in notes", func(t *testing.T) {
		order := &orderWithRef{
			mockOrder: &mockOrder{
				id:    "ONL-SINGLE-1",
				date:  time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
				total: 49.99,
				items: []providers.OrderItem{
					&mockOrderItem{name: "Paper Towels", price: 0, quantity: 1},
					&mockOrderItem{name: "Dish Soap", price: 0, quantity: 1},
				},
			},
			ref: "Order #ONL-SINGLE-1",
		}
		cat := &capturingCategorizer{
			result: &categorizer.CategorizationResult{
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Paper Towels", CategoryID: "cat_groc", CategoryName: "Groceries", Confidence: 0.95, Source: categorizer.SourceLLM},
					{ItemName: "Dish Soap", CategoryID: "cat_groc", CategoryName: "Groceries", Confidence: 0.95, Source: categorizer.SourceLLM},
				},
			},
		}

		res, err := NewSplitter(cat).SplitOrder(context.Background(), order, &monarch.Transaction{ID: "TXN-2", Amount: -49.99}, cats, nil)
		require.NoError(t, err)
		assert.Nil(t, res.Splits)
		assert.Equal(t, "cat_groc", res.CategoryID)
		assert.Equal(t, "Groceries", res.CategoryName)
		assert.Equal(t, "Groceries:\n- Paper Towels\n- Dish Soap\n\nOrder #ONL-SINGLE-1", res.Notes)
		assert.NotContains(t, res.Notes, "$0.00")
	})

	t.Run("unpriced all-unassigned order omits $0.00 in Unassigned notes", func(t *testing.T) {
		order := &orderWithRef{
			mockOrder: &mockOrder{
				id:    "ONL-UNASSIGNED-1",
				date:  time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
				total: 39.99,
				items: []providers.OrderItem{
					&mockOrderItem{name: "Mystery Box", price: 0, quantity: 1},
				},
			},
			ref: "Order #ONL-UNASSIGNED-1",
		}
		cat := &capturingCategorizer{
			result: &categorizer.CategorizationResult{
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Mystery Box", CategoryID: "", CategoryName: "", Source: categorizer.SourceNone, NeedsReview: true},
				},
			},
		}

		res, err := NewSplitter(cat).SplitOrder(context.Background(), order, &monarch.Transaction{ID: "TXN-3", Amount: -39.99}, cats, nil)
		require.NoError(t, err)
		assert.Nil(t, res.Splits)
		assert.Empty(t, res.CategoryID)
		assert.Empty(t, res.CategoryName)
		assert.Equal(t, "Unassigned:\n- Mystery Box\n\nOrder #ONL-UNASSIGNED-1", res.Notes)
		assert.NotContains(t, res.Notes, "$0.00")
	})

	t.Run("priced multi-category order with $0.00 rebated item still splits proportionally and retains prices", func(t *testing.T) {
		order := &mockOrder{
			id:       "ORD-PROMO-1",
			date:     time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			total:    25.00,
			subtotal: 25.00,
			items: []providers.OrderItem{
				&mockOrderItem{name: "Milk", price: 25.00, quantity: 1},
				&mockOrderItem{name: "Free Sample", price: 0.00, quantity: 1},
			},
		}
		cat := &capturingCategorizer{
			result: &categorizer.CategorizationResult{
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Milk", CategoryID: "cat_groc", CategoryName: "Groceries", Confidence: 1.0, Source: categorizer.SourceCache},
					{ItemName: "Free Sample", CategoryID: "cat_care", CategoryName: "Personal Care", Confidence: 1.0, Source: categorizer.SourceCache},
				},
			},
		}

		res, err := NewSplitter(cat).SplitOrder(context.Background(), order, &monarch.Transaction{ID: "TXN-4", Amount: -25.00}, cats, nil)
		require.NoError(t, err)
		require.Len(t, res.Splits, 2)
		assert.Equal(t, -25.00, res.Splits[0].Amount)
		assert.Contains(t, res.Splits[0].Notes, "- Milk $25.00")
		assert.Equal(t, 0.0, res.Splits[1].Amount)
		assert.Contains(t, res.Splits[1].Notes, "- Free Sample $0.00")
	})

	t.Run("genuinely $0.00 total orders retain $0.00 in notes", func(t *testing.T) {
		multiOrder := &mockOrder{
			id:    "ORD-FREE-MULTI",
			date:  time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			total: 0,
			items: []providers.OrderItem{
				&mockOrderItem{name: "Free A", price: 0, quantity: 1},
				&mockOrderItem{name: "Free B", price: 0, quantity: 1},
			},
		}
		multiCat := &capturingCategorizer{
			result: &categorizer.CategorizationResult{
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Free A", CategoryID: "cat_groc", CategoryName: "Groceries", Confidence: 1.0},
					{ItemName: "Free B", CategoryID: "cat_elec", CategoryName: "Electronics", Confidence: 1.0},
				},
			},
		}
		res, err := NewSplitter(multiCat).SplitOrder(context.Background(), multiOrder, &monarch.Transaction{ID: "TXN-5", Amount: 0}, cats, nil)
		require.NoError(t, err)
		assert.Nil(t, res.Splits)
		assert.Equal(t, "Groceries:\n- Free A $0.00\n\nElectronics:\n- Free B $0.00", res.Notes)

		singleOrder := &mockOrder{
			id:    "ORD-FREE-SINGLE",
			date:  time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			total: 0,
			items: []providers.OrderItem{&mockOrderItem{name: "Free A", price: 0, quantity: 1}},
		}
		singleCat := &capturingCategorizer{
			result: &categorizer.CategorizationResult{
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Free A", CategoryID: "cat_groc", CategoryName: "Groceries", Confidence: 1.0},
				},
			},
		}
		resSingle, err := NewSplitter(singleCat).SplitOrder(context.Background(), singleOrder, &monarch.Transaction{ID: "TXN-6", Amount: 0}, cats, nil)
		require.NoError(t, err)
		assert.Nil(t, resSingle.Splits)
		assert.Equal(t, "cat_groc", resSingle.CategoryID)
		assert.Equal(t, "Groceries:\n- Free A $0.00", resSingle.Notes)
	})

	t.Run("hasAnyPricedItem respects shorter of orderItems and categorizations", func(t *testing.T) {
		items := []providers.OrderItem{
			&mockOrderItem{name: "Unpriced", price: 0, quantity: 1},
			&mockOrderItem{name: "Priced", price: 15.00, quantity: 1},
		}
		oneCat := []categorizer.ItemCategorization{
			{ItemName: "Unpriced", CategoryID: "cat_groc", CategoryName: "Groceries"},
		}
		assert.False(t, hasAnyPricedItem(items, oneCat), "priced item beyond categorizations length must not count")
		assert.False(t, hasAnyPricedItem(items[:1], []categorizer.ItemCategorization{
			{ItemName: "Unpriced", CategoryID: "cat_groc"},
			{ItemName: "Extra", CategoryID: "cat_elec"},
		}), "extra categorizations beyond orderItems length must not panic or return true")
	})
}

func TestExtractSingleCategoryHeader(t *testing.T) {
	assert.Equal(t, "Groceries", ExtractSingleCategoryHeader("Groceries:\n- Milk $5.00\n\nhttps://www.target.com/orders/912002749053897"))
	assert.Equal(t, "Unassigned", ExtractSingleCategoryHeader("Unassigned:\n- Mystery\n\nOrder #12345"))
	assert.Equal(t, "Groceries", ExtractSingleCategoryHeader("Groceries: Milk"))
	assert.Equal(t, "", ExtractSingleCategoryHeader("Groceries:\n- Coffee\n\nElectronics:\n- Router\n\nOrder #12345"))
	assert.Equal(t, "", ExtractSingleCategoryHeader("Groceries: (4 items)\n- A\n- B\n- C\n- D\n\nUnassigned:\n- Mystery\n\nOrder #12345"))
	assert.Equal(t, "", ExtractSingleCategoryHeader("plain note without header"))
	assert.Equal(t, "", ExtractSingleCategoryHeader(""))
}

func TestSplitter_ProportionalTipFeesAndTransactionScaling(t *testing.T) {
	cats := []categorizer.Category{
		{ID: "cat_groc", Name: "Groceries"},
		{ID: "cat_home", Name: "Household"},
		{ID: "cat_elec", Name: "Electronics"},
	}

	assertSplits := func(t *testing.T, splits []*monarch.TransactionSplit, txAmount float64, want []float64) {
		t.Helper()
		require.Len(t, splits, len(want))
		sum := 0.0
		for i, exp := range want {
			assert.Equal(t, exp, splits[i].Amount, "split %d amount", i)
			if txAmount < 0 {
				assert.LessOrEqual(t, splits[i].Amount, 0.0, "purchase split %d must not flip positive", i)
			} else if txAmount > 0 {
				assert.GreaterOrEqual(t, splits[i].Amount, 0.0, "refund split %d must not flip negative", i)
			}
			sum += splits[i].Amount
		}
		assert.Equal(t, txAmount, math.Round(sum*100)/100, "splits must sum exactly to transaction amount")
	}

	t.Run("partial gift card larger than largest category scales proportionally without sign flip", func(t *testing.T) {
		order := &mockOrder{
			id:       "ORD-GC-FLIP",
			date:     time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			total:    110.00,
			subtotal: 100.00,
			tax:      10.00,
			items: []providers.OrderItem{
				&mockOrderItem{name: "Milk", price: 40.00, quantity: 1},
				&mockOrderItem{name: "Detergent", price: 60.00, quantity: 1},
			},
		}
		cat := &mockCategorizer{
			result: &categorizer.CategorizationResult{
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Milk", CategoryID: "cat_groc", CategoryName: "Groceries"},
					{ItemName: "Detergent", CategoryID: "cat_home", CategoryName: "Household"},
				},
			},
		}
		// $77 gift card > $66 largest category; only $33 charged to bank.
		res, err := NewSplitter(cat).SplitOrder(context.Background(), order, &monarch.Transaction{ID: "TXN-GC", Amount: -33.00}, cats, nil)
		require.NoError(t, err)
		assertSplits(t, res.Splits, -33.00, []float64{-13.20, -19.80})
	})

	t.Run("partial gift card across three categories rounds cleanly and preserves sign", func(t *testing.T) {
		order := &mockOrder{
			id:       "ORD-GC-THREE",
			date:     time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			total:    60.00,
			subtotal: 60.00,
			items: []providers.OrderItem{
				&mockOrderItem{name: "Apples", price: 10.00, quantity: 1},
				&mockOrderItem{name: "Soap", price: 20.00, quantity: 1},
				&mockOrderItem{name: "Cable", price: 30.00, quantity: 1},
			},
		}
		cat := &mockCategorizer{
			result: &categorizer.CategorizationResult{
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Apples", CategoryID: "cat_groc", CategoryName: "Groceries"},
					{ItemName: "Soap", CategoryID: "cat_home", CategoryName: "Household"},
					{ItemName: "Cable", CategoryID: "cat_elec", CategoryName: "Electronics"},
				},
			},
		}
		// $40 gift card > $30 largest category; only $20 charged to bank.
		res, err := NewSplitter(cat).SplitOrder(context.Background(), order, &monarch.Transaction{ID: "TXN-GC-3", Amount: -20.00}, cats, nil)
		require.NoError(t, err)
		assertSplits(t, res.Splits, -20.00, []float64{-3.33, -6.67, -10.00})
	})

	t.Run("tip and fees are distributed proportionally alongside tax", func(t *testing.T) {
		order := &mockOrder{
			id:       "ORD-TIP-FEES",
			date:     time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			total:    120.00,
			subtotal: 100.00,
			tax:      8.00,
			tip:      10.00,
			fees:     2.00,
			items: []providers.OrderItem{
				&mockOrderItem{name: "Produce", price: 25.00, quantity: 1},
				&mockOrderItem{name: "Paper Towels", price: 75.00, quantity: 1},
			},
		}
		cat := &mockCategorizer{
			result: &categorizer.CategorizationResult{
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Produce", CategoryID: "cat_groc", CategoryName: "Groceries"},
					{ItemName: "Paper Towels", CategoryID: "cat_home", CategoryName: "Household"},
				},
			},
		}
		res, err := NewSplitter(cat).SplitOrder(context.Background(), order, &monarch.Transaction{ID: "TXN-TIP", Amount: -120.00}, cats, nil)
		require.NoError(t, err)
		assertSplits(t, res.Splits, -120.00, []float64{-30.00, -90.00})
	})

	t.Run("tip and fees combined with partial gift card scale proportionally", func(t *testing.T) {
		order := &mockOrder{
			id:       "ORD-TIP-GC",
			date:     time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			total:    120.00,
			subtotal: 100.00,
			tax:      8.00,
			tip:      10.00,
			fees:     2.00,
			items: []providers.OrderItem{
				&mockOrderItem{name: "Produce", price: 25.00, quantity: 1},
				&mockOrderItem{name: "Paper Towels", price: 75.00, quantity: 1},
			},
		}
		cat := &mockCategorizer{
			result: &categorizer.CategorizationResult{
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Produce", CategoryID: "cat_groc", CategoryName: "Groceries"},
					{ItemName: "Paper Towels", CategoryID: "cat_home", CategoryName: "Household"},
				},
			},
		}
		res, err := NewSplitter(cat).SplitOrder(context.Background(), order, &monarch.Transaction{ID: "TXN-TIP-GC", Amount: -60.00}, cats, nil)
		require.NoError(t, err)
		assertSplits(t, res.Splits, -60.00, []float64{-15.00, -45.00})
	})

	t.Run("zero subtotal falls back to item sum for proportional fees", func(t *testing.T) {
		order := &mockOrder{
			id:       "ORD-ZERO-SUBTOTAL",
			date:     time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			total:    110.00,
			subtotal: 0,
			fees:     10.00,
			items: []providers.OrderItem{
				&mockOrderItem{name: "Bread", price: 20.00, quantity: 1},
				&mockOrderItem{name: "Vacuum", price: 80.00, quantity: 1},
			},
		}
		cat := &mockCategorizer{
			result: &categorizer.CategorizationResult{
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Bread", CategoryID: "cat_groc", CategoryName: "Groceries"},
					{ItemName: "Vacuum", CategoryID: "cat_home", CategoryName: "Household"},
				},
			},
		}
		res, err := NewSplitter(cat).SplitOrder(context.Background(), order, &monarch.Transaction{ID: "TXN-ZERO-SUB", Amount: -110.00}, cats, nil)
		require.NoError(t, err)
		assertSplits(t, res.Splits, -110.00, []float64{-22.00, -88.00})
	})

	t.Run("refund with negative items and partial adjustment stays positive and proportional", func(t *testing.T) {
		order := &mockOrder{
			id:       "ORD-REF-NEG",
			date:     time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			total:    -55.00,
			subtotal: -50.00,
			tax:      -5.00,
			items: []providers.OrderItem{
				&mockOrderItem{name: "Item A", price: -30.00, quantity: 1},
				&mockOrderItem{name: "Item B", price: -20.00, quantity: 1},
			},
		}
		cat := &mockCategorizer{
			result: &categorizer.CategorizationResult{
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Item A", CategoryID: "cat_groc", CategoryName: "Groceries"},
					{ItemName: "Item B", CategoryID: "cat_home", CategoryName: "Household"},
				},
			},
		}
		res, err := NewSplitter(cat).SplitOrder(context.Background(), order, &monarch.Transaction{ID: "TXN-REF-NEG", Amount: 33.00}, cats, nil)
		require.NoError(t, err)
		assertSplits(t, res.Splits, 33.00, []float64{19.80, 13.20})
	})

	t.Run("refund with positive items and adjustment larger than largest category stays positive", func(t *testing.T) {
		order := &mockOrder{
			id:       "ORD-REF-POS",
			date:     time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			total:    60.00,
			subtotal: 50.00,
			tax:      5.00,
			tip:      2.00,
			fees:     3.00,
			items: []providers.OrderItem{
				&mockOrderItem{name: "Item A", price: 30.00, quantity: 1},
				&mockOrderItem{name: "Item B", price: 20.00, quantity: 1},
			},
		}
		cat := &mockCategorizer{
			result: &categorizer.CategorizationResult{
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Item A", CategoryID: "cat_groc", CategoryName: "Groceries"},
					{ItemName: "Item B", CategoryID: "cat_home", CategoryName: "Household"},
				},
			},
		}
		// $48 adjustment > $36 largest category; only $12 refunded to card.
		res, err := NewSplitter(cat).SplitOrder(context.Background(), order, &monarch.Transaction{ID: "TXN-REF-POS", Amount: 12.00}, cats, nil)
		require.NoError(t, err)
		assertSplits(t, res.Splits, 12.00, []float64{7.20, 4.80})
	})

	t.Run("single category order with tip and fees does not emit synthetic splits", func(t *testing.T) {
		order := &mockOrder{
			id:       "ORD-SINGLE-TIP",
			date:     time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			total:    60.00,
			subtotal: 50.00,
			tax:      4.00,
			tip:      4.00,
			fees:     2.00,
			items: []providers.OrderItem{
				&mockOrderItem{name: "Milk", price: 20.00, quantity: 1},
				&mockOrderItem{name: "Bread", price: 30.00, quantity: 1},
			},
		}
		cat := &mockCategorizer{
			result: &categorizer.CategorizationResult{
				Categorizations: []categorizer.ItemCategorization{
					{ItemName: "Milk", CategoryID: "cat_groc", CategoryName: "Groceries"},
					{ItemName: "Bread", CategoryID: "cat_groc", CategoryName: "Groceries"},
				},
			},
		}
		res, err := NewSplitter(cat).SplitOrder(context.Background(), order, &monarch.Transaction{ID: "TXN-SINGLE-TIP", Amount: -60.00}, cats, nil)
		require.NoError(t, err)
		assert.Nil(t, res.Splits)
		assert.Equal(t, "cat_groc", res.CategoryID)
	})
}
