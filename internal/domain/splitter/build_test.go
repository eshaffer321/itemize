package splitter

import (
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func buildFixture() (*mockOrder, []categorizer.ItemCategorization) {
	order := &mockOrder{
		id:       "B1",
		date:     time.Date(2024, 1, 20, 0, 0, 0, 0, time.UTC),
		total:    110.00,
		subtotal: 100.00,
		tax:      10.00,
		items: []providers.OrderItem{
			&mockOrderItem{name: "Milk", price: 20, quantity: 1},
			&mockOrderItem{name: "Charger", price: 30, quantity: 1},
			&mockOrderItem{name: "Shampoo", price: 50, quantity: 1},
		},
	}
	cats := []categorizer.ItemCategorization{
		{ItemName: "Milk", CategoryID: "g", CategoryName: "Groceries", Confidence: 1, Source: categorizer.SourceCache},
		{ItemName: "Charger", CategoryID: "e", CategoryName: "Electronics", Confidence: 0.5, Source: categorizer.SourceLLM},
		{ItemName: "Shampoo", CategoryID: "p", CategoryName: "Personal", Confidence: 0.9, Source: categorizer.SourceLLM},
	}
	return order, cats
}

// Regression: split order used to depend on Go map iteration order, so the
// same categorizations produced differently ordered splits on each run.
func TestBuildSplitResult_SplitOrderIsDeterministic(t *testing.T) {
	order, cats := buildFixture()
	tx := &monarch.Transaction{ID: "T", Amount: -110}

	for i := 0; i < 50; i++ {
		res, err := BuildSplitResult(order, tx, toCategorizerItems(order), cats)
		require.NoError(t, err)
		require.Len(t, res.Splits, 3)
		assert.Equal(t, []string{"g", "e", "p"}, []string{res.Splits[0].CategoryID, res.Splits[1].CategoryID, res.Splits[2].CategoryID})
	}
}

func TestBuildSplitResult_SingleCategoryCollapses(t *testing.T) {
	order, cats := buildFixture()
	for i := range cats {
		cats[i].CategoryID, cats[i].CategoryName = "g", "Groceries"
	}
	res, err := BuildSplitResult(order, &monarch.Transaction{ID: "T", Amount: -110}, toCategorizerItems(order), cats)
	require.NoError(t, err)
	assert.Nil(t, res.Splits)
	assert.Equal(t, "g", res.CategoryID)
	assert.Equal(t, "Groceries", res.CategoryName)
	assert.Contains(t, res.Notes, "Groceries:")
}

func TestBuildSplitResult_TaxAndRoundingSumToTransaction(t *testing.T) {
	order, cats := buildFixture()
	res, err := BuildSplitResult(order, &monarch.Transaction{ID: "T", Amount: -110}, toCategorizerItems(order), cats)
	require.NoError(t, err)
	sum := 0.0
	for _, s := range res.Splits {
		sum += s.Amount
	}
	assert.InDelta(t, -110.0, sum, 0.001)
	assert.InDelta(t, -22.0, res.Splits[0].Amount, 0.001) // 20 + 10% tax
}

func TestBuildSplitResult_RefundSignPositive(t *testing.T) {
	order, cats := buildFixture()
	res, err := BuildSplitResult(order, &monarch.Transaction{ID: "T", Amount: 110}, toCategorizerItems(order), cats)
	require.NoError(t, err)
	for _, s := range res.Splits {
		assert.Greater(t, s.Amount, 0.0)
	}
}

func TestBuildSplitResult_EmptyCategorizationsYieldsNoSplits(t *testing.T) {
	order, _ := buildFixture()
	res, err := BuildSplitResult(order, &monarch.Transaction{ID: "T", Amount: -110}, toCategorizerItems(order), nil)
	require.NoError(t, err)
	assert.Nil(t, res.Splits)
	assert.Empty(t, res.CategoryID)
}

func TestBuildSplitResult_CopiesCategorizations(t *testing.T) {
	order, cats := buildFixture()
	res, err := BuildSplitResult(order, &monarch.Transaction{ID: "T", Amount: -110}, toCategorizerItems(order), cats)
	require.NoError(t, err)
	cats[0].CategoryID = "mutated"
	assert.Equal(t, "g", res.Categorizations[0].CategoryID)
}

func TestBuildSplitResult_UnassignedAndMixedSafety(t *testing.T) {
	t.Run("all items unassigned emits no splits, empty category, and Unassigned notes", func(t *testing.T) {
		order, cats := buildFixture()
		for i := range cats {
			cats[i].CategoryID = ""
			cats[i].CategoryName = ""
			cats[i].Source = categorizer.SourceNone
			cats[i].NeedsReview = true
		}
		res, err := BuildSplitResult(order, &monarch.Transaction{ID: "T", Amount: -110}, toCategorizerItems(order), cats)
		require.NoError(t, err)
		assert.Nil(t, res.Splits)
		assert.Empty(t, res.CategoryID)
		assert.Empty(t, res.CategoryName)
		assert.Contains(t, res.Notes, "Unassigned:\n")
		assert.NotEqual(t, byte(':'), res.Notes[0])
	})

	t.Run("mixed mapped and unassigned items emits no splits with empty CategoryID and grouped notes", func(t *testing.T) {
		order, cats := buildFixture()
		cats[1].CategoryID = ""
		cats[1].CategoryName = ""
		cats[1].Source = categorizer.SourceNone
		cats[1].NeedsReview = true

		res, err := BuildSplitResult(order, &monarch.Transaction{ID: "T", Amount: -110}, toCategorizerItems(order), cats)
		require.NoError(t, err)
		assert.Nil(t, res.Splits, "mixed mapped + unassigned order must never emit a split with empty CategoryID")
		assert.Empty(t, res.CategoryID)
		assert.Empty(t, res.CategoryName)
		assert.Contains(t, res.Notes, "Groceries:")
		assert.Contains(t, res.Notes, "Unassigned:")
		assert.Contains(t, res.Notes, "Personal:")
		assert.Contains(t, res.Notes, "- Charger $30.00")
	})
}
