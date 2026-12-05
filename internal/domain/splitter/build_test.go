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

type orderWithRef struct {
	*mockOrder
	ref string
}

func (o *orderWithRef) GetOrderReference() string {
	return o.ref
}

func TestBuildSplitResultWithOptions_OrderLinks(t *testing.T) {
	baseOrder, cats := buildFixture()

	refs := []struct {
		name string
		ref  string
	}{
		{name: "amazon", ref: "https://www.amazon.com/gp/css/order-details?orderID=112-1234567-8901234"},
		{name: "walmart", ref: "https://www.walmart.com/orders/20001234567890"},
		{name: "target", ref: "https://www.target.com/orders/912002800000001"},
		{name: "costco", ref: "Receipt #21134300800682611201015"},
	}

	for _, tc := range refs {
		t.Run(tc.name+" single and multi-category with links enabled/disabled", func(t *testing.T) {
			order := &orderWithRef{mockOrder: baseOrder, ref: tc.ref}
			tx := &monarch.Transaction{ID: "T", Amount: -110}

			// Multi-category splits on
			res, err := BuildSplitResultWithOptions(order, tx, toCategorizerItems(order), cats, BuildOptions{IncludeOrderLinks: true})
			require.NoError(t, err)
			require.Len(t, res.Splits, 3)
			for _, sp := range res.Splits {
				assert.Contains(t, sp.Notes, "\n\n"+tc.ref)
			}

			// Multi-category splits off
			resOff, err := BuildSplitResultWithOptions(order, tx, toCategorizerItems(order), cats, BuildOptions{IncludeOrderLinks: false})
			require.NoError(t, err)
			require.Len(t, resOff.Splits, 3)
			for _, sp := range resOff.Splits {
				assert.NotContains(t, sp.Notes, tc.ref)
			}

			// Single-category on/off
			singleCats := append([]categorizer.ItemCategorization(nil), cats...)
			for i := range singleCats {
				singleCats[i].CategoryID, singleCats[i].CategoryName = "g", "Groceries"
			}
			singleOn, err := BuildSplitResultWithOptions(order, tx, toCategorizerItems(order), singleCats, BuildOptions{IncludeOrderLinks: true})
			require.NoError(t, err)
			assert.Equal(t, "Groceries:\n- Milk $20.00\n- Charger $30.00\n- Shampoo $50.00\n\n"+tc.ref, singleOn.Notes)

			singleOff, err := BuildSplitResultWithOptions(order, tx, toCategorizerItems(order), singleCats, BuildOptions{IncludeOrderLinks: false})
			require.NoError(t, err)
			assert.Equal(t, "Groceries:\n- Milk $20.00\n- Charger $30.00\n- Shampoo $50.00", singleOff.Notes)

			// Unassigned single-category on/off
			unassignedCats := append([]categorizer.ItemCategorization(nil), cats...)
			for i := range unassignedCats {
				unassignedCats[i].CategoryID, unassignedCats[i].CategoryName = "", ""
			}
			unassignedOn, err := BuildSplitResultWithOptions(order, tx, toCategorizerItems(order), unassignedCats, BuildOptions{IncludeOrderLinks: true})
			require.NoError(t, err)
			assert.Contains(t, unassignedOn.Notes, "Unassigned:\n")
			assert.Contains(t, unassignedOn.Notes, "\n\n"+tc.ref)

			// Mixed mapped + unassigned on/off
			mixedCats := append([]categorizer.ItemCategorization(nil), cats...)
			mixedCats[1].CategoryID, mixedCats[1].CategoryName = "", ""
			mixedOn, err := BuildSplitResultWithOptions(order, tx, toCategorizerItems(order), mixedCats, BuildOptions{IncludeOrderLinks: true})
			require.NoError(t, err)
			assert.Contains(t, mixedOn.Notes, "\n\n"+tc.ref)
			mixedOff, err := BuildSplitResultWithOptions(order, tx, toCategorizerItems(order), mixedCats, BuildOptions{IncludeOrderLinks: false})
			require.NoError(t, err)
			assert.NotContains(t, mixedOff.Notes, tc.ref)
		})
	}

	t.Run("sanitizes newlines in order reference footer", func(t *testing.T) {
		order := &orderWithRef{mockOrder: baseOrder, ref: "https://www.amazon.com/gp/css/order-details?orderID=112\nEvil"}
		singleCats := []categorizer.ItemCategorization{
			{ItemName: "Milk", CategoryID: "g", CategoryName: "Groceries"},
			{ItemName: "Charger", CategoryID: "g", CategoryName: "Groceries"},
			{ItemName: "Shampoo", CategoryID: "g", CategoryName: "Groceries"},
		}
		res, err := BuildSplitResult(order, &monarch.Transaction{ID: "T", Amount: -110}, toCategorizerItems(order), singleCats)
		require.NoError(t, err)
		assert.Contains(t, res.Notes, "\n\nhttps://www.amazon.com/gp/css/order-details?orderID=112 Evil")
	})
}
