package matcher

import (
	"fmt"
	"testing"
	"time"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSubsetSummingTo_PrefersExactTotalOverSmallerToleratedSubset(t *testing.T) {
	transactions := []*monarch.Transaction{
		{ID: "near", Amount: -9.99},
		{ID: "penny", Amount: -0.01},
	}

	matches := subsetSummingTo(transactions, 10.00, 0.01, nil)

	require.Len(t, matches, 2)
	assert.Equal(t, []string{"near", "penny"}, []string{matches[0].ID, matches[1].ID})
}

// Regression: order 112-7815140-3755432 ($55.31 total, one $59.36 card charge).
// Unanchored discovery paired two unrelated charges from other orders
// ($25.44 + $29.87) because they happened to sum to the order total.
func TestFindSubsetByTotalIncluding_RejectsSubsetWithoutOrderCharge(t *testing.T) {
	orderDate := time.Date(2026, 9, 24, 0, 0, 0, 0, time.UTC)
	order := &mockOrder{id: "112-7815140-3755432", date: orderDate, total: 55.31}
	transactions := []*monarch.Transaction{
		{ID: "own-charge", Amount: -59.36, Date: monarch.Date{Time: orderDate}},
		{ID: "other-order-a", Amount: -25.44, Date: monarch.Date{Time: orderDate}},
		{ID: "other-order-b", Amount: -29.87, Date: monarch.Date{Time: orderDate}},
	}
	m := NewMatcher(DefaultConfig())

	matches, err := m.FindSubsetByTotalIncluding(order, transactions, map[string]bool{}, []float64{59.36})

	assert.Error(t, err)
	assert.Nil(t, matches)
}

func TestFindSubsetByTotalIncluding_AcceptsSubsetContainingOrderCharge(t *testing.T) {
	orderDate := time.Date(2026, 9, 24, 0, 0, 0, 0, time.UTC)
	order := &mockOrder{id: "multi-shipment", date: orderDate, total: 103.27}
	transactions := []*monarch.Transaction{
		{ID: "known", Amount: -52.55, Date: monarch.Date{Time: orderDate}},
		{ID: "late", Amount: -50.72, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 3)}},
		{ID: "unrelated", Amount: -12.00, Date: monarch.Date{Time: orderDate}},
	}
	m := NewMatcher(DefaultConfig())

	matches, err := m.FindSubsetByTotalIncluding(order, transactions, map[string]bool{}, []float64{52.55})

	require.NoError(t, err)
	require.Len(t, matches, 2)
	assert.ElementsMatch(t, []string{"known", "late"}, []string{matches[0].ID, matches[1].ID})
}

// Regression: a busy account had 56 Amazon charges inside the discovery
// window. Monarch lists newest first, so the order's own $58.11 was candidate
// 33 and the search only looked at the first 20.
func TestFindSubsetByTotalIncluding_IgnoresChargesLargerThanTotal(t *testing.T) {
	orderDate := time.Date(2026, 9, 13, 0, 0, 0, 0, time.UTC)
	order := &mockOrder{id: "112-1111111-1111111", date: orderDate, total: 58.11}
	var transactions []*monarch.Transaction
	for i := 0; i < 25; i++ {
		transactions = append(transactions, &monarch.Transaction{
			ID: fmt.Sprintf("bigger-%d", i), Amount: -100 - float64(i), Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1+i%9)},
		})
	}
	transactions = append(transactions, &monarch.Transaction{ID: "own", Amount: -58.11, Date: monarch.Date{Time: orderDate}})
	m := NewMatcher(DefaultConfig())

	matches, err := m.FindSubsetByTotalIncluding(order, transactions, map[string]bool{}, []float64{58.11})

	require.NoError(t, err)
	require.Len(t, matches, 1)
	assert.Equal(t, "own", matches[0].ID)
}

func TestFindSubsetByTotalIncluding_PrefersChargesClosestToOrderDate(t *testing.T) {
	orderDate := time.Date(2026, 9, 13, 0, 0, 0, 0, time.UTC)
	order := &mockOrder{id: "112-1111111-1111111", date: orderDate, total: 58.11}
	var transactions []*monarch.Transaction
	for i := 0; i < 25; i++ {
		transactions = append(transactions, &monarch.Transaction{
			ID: fmt.Sprintf("later-%d", i), Amount: -7.00, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 9-i%9)},
		})
	}
	transactions = append(transactions, &monarch.Transaction{ID: "own", Amount: -58.11, Date: monarch.Date{Time: orderDate}})
	m := NewMatcher(DefaultConfig())

	matches, err := m.FindSubsetByTotalIncluding(order, transactions, map[string]bool{}, []float64{58.11})

	require.NoError(t, err)
	require.Len(t, matches, 1)
	assert.Equal(t, "own", matches[0].ID)
}

// Regression: order 112-9102277-9319441 ($209.79 total) had two reported charges
// ($132.43 + $38.15 = $170.58) with $39.21 unshipped. Discovery using "contains any"
// dropped $38.15 and paired $132.43 with two unrelated orders' charges ($61.46 + $15.89
// = $209.78, within $0.01 tolerance).
func TestFindSubsetByTotalIncludingAll_RequiresEveryReportedCharge(t *testing.T) {
	orderDate := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	order := &mockOrder{id: "112-9102277-9319441", date: orderDate, total: 209.79}
	m := NewMatcher(DefaultConfig())

	t.Run("rejects subset that drops one reported charge and steals other orders", func(t *testing.T) {
		transactions := []*monarch.Transaction{
			{ID: "own-1", Amount: -132.43, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}},
			{ID: "own-2", Amount: -38.15, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 4)}},
			{ID: "other-1", Amount: -61.46, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 4)}},
			{ID: "other-2", Amount: -15.89, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 5)}},
		}

		matches, err := m.FindSubsetByTotalIncludingAll(order, transactions, map[string]bool{}, []float64{38.15, 132.43})

		assert.Error(t, err)
		assert.Nil(t, matches)
	})

	t.Run("accepts subset once missing charge arrives alongside all reported charges", func(t *testing.T) {
		transactions := []*monarch.Transaction{
			{ID: "own-1", Amount: -132.43, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}},
			{ID: "own-2", Amount: -38.15, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 4)}},
			{ID: "own-3", Amount: -39.21, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 7)}},
			{ID: "other-1", Amount: -61.46, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 4)}},
			{ID: "other-2", Amount: -15.89, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 5)}},
		}

		matches, err := m.FindSubsetByTotalIncludingAll(order, transactions, map[string]bool{}, []float64{38.15, 132.43})

		require.NoError(t, err)
		require.Len(t, matches, 3)
		assert.ElementsMatch(t, []string{"own-1", "own-2", "own-3"}, []string{matches[0].ID, matches[1].ID, matches[2].ID})
	})

	t.Run("enforces multiplicity for duplicate reported charge amounts", func(t *testing.T) {
		dupOrder := &mockOrder{id: "dup-charges", date: orderDate, total: 30.00}
		onlyOneTen := []*monarch.Transaction{
			{ID: "ten-1", Amount: -10.00, Date: monarch.Date{Time: orderDate}},
			{ID: "twenty", Amount: -20.00, Date: monarch.Date{Time: orderDate}},
		}

		matches, err := m.FindSubsetByTotalIncludingAll(dupOrder, onlyOneTen, map[string]bool{}, []float64{10.00, 10.00})
		assert.Error(t, err)
		assert.Nil(t, matches)

		threeTens := []*monarch.Transaction{
			{ID: "ten-1", Amount: -10.00, Date: monarch.Date{Time: orderDate}},
			{ID: "ten-2", Amount: -10.00, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 1)}},
			{ID: "ten-3", Amount: -10.00, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 2)}},
			{ID: "twenty", Amount: -20.00, Date: monarch.Date{Time: orderDate}},
		}

		matches, err = m.FindSubsetByTotalIncludingAll(dupOrder, threeTens, map[string]bool{}, []float64{10.00, 10.00})
		require.NoError(t, err)
		require.Len(t, matches, 3)
		assert.ElementsMatch(t, []string{"ten-1", "ten-2", "ten-3"}, []string{matches[0].ID, matches[1].ID, matches[2].ID})
	})
}

func TestFindSubsetByTotalIncluding_RejectsTransactionsTooFarBeforeOrderDate(t *testing.T) {
	orderDate := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	order := &mockOrder{id: "asymmetric-window", date: orderDate, total: 100.00}
	m := NewMatcher(DefaultConfig())

	t.Run("rejects charge dated 7 days before order", func(t *testing.T) {
		transactions := []*monarch.Transaction{
			{ID: "own", Amount: -60.00, Date: monarch.Date{Time: orderDate}},
			{ID: "too-early", Amount: -40.00, Date: monarch.Date{Time: orderDate.AddDate(0, 0, -7)}},
		}

		matches, err := m.FindSubsetByTotalIncludingAll(order, transactions, map[string]bool{}, []float64{60.00})
		assert.Error(t, err)
		assert.Nil(t, matches)
	})

	t.Run("allows 1-2 day pre-order timezone skew", func(t *testing.T) {
		transactions := []*monarch.Transaction{
			{ID: "own", Amount: -60.00, Date: monarch.Date{Time: orderDate}},
			{ID: "skewed", Amount: -40.00, Date: monarch.Date{Time: orderDate.AddDate(0, 0, -1)}},
		}

		matches, err := m.FindSubsetByTotalIncludingAll(order, transactions, map[string]bool{}, []float64{60.00})
		require.NoError(t, err)
		require.Len(t, matches, 2)
		assert.ElementsMatch(t, []string{"own", "skewed"}, []string{matches[0].ID, matches[1].ID})
	})

	t.Run("FindSubsetByTotal matches without required amounts and rejects single txn when multiple charges required", func(t *testing.T) {
		single := []*monarch.Transaction{
			{ID: "full", Amount: -100.00, Date: monarch.Date{Time: orderDate}},
		}

		matches, err := m.FindSubsetByTotal(order, single, map[string]bool{})
		require.NoError(t, err)
		require.Len(t, matches, 1)
		assert.Equal(t, "full", matches[0].ID)

		matches, err = m.FindSubsetByTotalIncludingAll(order, single, map[string]bool{}, []float64{60.00, 40.00})
		assert.Error(t, err)
		assert.Nil(t, matches)
	})
}

func TestContainsAllAmounts_BipartiteMatching(t *testing.T) {
	t.Run("handles many equal required amounts with trailing unmatchable amount in polynomial time", func(t *testing.T) {
		txns := make([]*monarch.Transaction, 20)
		for i := range txns {
			txns[i] = &monarch.Transaction{ID: fmt.Sprintf("t-%d", i), Amount: -1.00}
		}
		required := make([]float64, 19)
		for i := 0; i < 18; i++ {
			required[i] = 1.00
		}
		required[18] = 1.50

		assert.False(t, containsAllAmounts(txns, required, 0.01))
	})

	t.Run("augments earlier tolerance match so both required amounts pair distinctly", func(t *testing.T) {
		txns := []*monarch.Transaction{
			{ID: "exact-10", Amount: -10.00},
			{ID: "plus-2c", Amount: -10.02},
		}
		// 10.01 initially pairs with 10.00; 10.00 must augment 10.01 -> 10.02.
		assert.True(t, containsAllAmounts(txns, []float64{10.01, 10.00}, 0.01))
	})
}

func TestFindSubsetByTotal_ZeroDate_NoMatch(t *testing.T) {
	m := NewMatcher(DefaultConfig())
	today := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)

	t.Run("zero-dated order returns error even against zero-dated or dated transactions", func(t *testing.T) {
		order := &mockOrder{id: "zero-order", total: 50.00}
		txns := []*monarch.Transaction{
			{ID: "tx-zero", Amount: -50.00},
			{ID: "tx-dated", Amount: -50.00, Date: monarch.Date{Time: today}},
		}

		matches, err := m.FindSubsetByTotal(order, txns, map[string]bool{})
		require.Error(t, err)
		assert.Nil(t, matches)
	})

	t.Run("dated order skips zero-dated transactions", func(t *testing.T) {
		order := &mockOrder{id: "dated-order", date: today, total: 50.00}
		txns := []*monarch.Transaction{
			{ID: "tx-zero-1", Amount: -20.00},
			{ID: "tx-zero-2", Amount: -30.00},
		}

		matches, err := m.FindSubsetByTotal(order, txns, map[string]bool{})
		require.Error(t, err)
		assert.Nil(t, matches)
	})
}

// Regression: in IEEE-754 float64, 0.06+0.01 == 0.06999999999999999 < 0.07 and
// math.Abs(103.28-103.27) == 0.010000000000005116 > 0.01. Both the candidate
// upper-bound filter and the subset-sum comparison must apply epsilon so a genuine
// $0.01 difference is accepted while $0.02 is rejected.
func TestFindSubsetByTotal_OneCentFloatPrecisionTolerance(t *testing.T) {
	orderDate := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	order := &mockOrder{id: "ieee754-one-cent", date: orderDate, total: 103.27}
	m := NewMatcher(DefaultConfig())

	t.Run("accepts single charge when target+tolerance rounds below charge", func(t *testing.T) {
		// 0.06 + 0.01 == 0.06999999999999999 < 0.07 in float64, so without epsilon
		// the candidate upper-bound filter (-txn.Amount > target+AmountTolerance) drops -0.07.
		smallOrder := &mockOrder{id: "ieee754-candidate-filter", date: orderDate, total: 0.06}
		txns := []*monarch.Transaction{
			{ID: "filter-over-1c", Amount: -0.07, Date: monarch.Date{Time: orderDate}},
		}

		matches, err := m.FindSubsetByTotal(smallOrder, txns, map[string]bool{})

		require.NoError(t, err)
		require.Len(t, matches, 1)
		assert.Equal(t, "filter-over-1c", matches[0].ID)

		// $0.02 above 0.06 must still be rejected.
		over2c := []*monarch.Transaction{
			{ID: "filter-over-2c", Amount: -0.08, Date: monarch.Date{Time: orderDate}},
		}
		matches, err = m.FindSubsetByTotal(smallOrder, over2c, map[string]bool{})
		assert.Error(t, err)
		assert.Nil(t, matches)
	})

	t.Run("accepts single charge $0.01 above total", func(t *testing.T) {
		txns := []*monarch.Transaction{
			{ID: "single-over-1c", Amount: -103.28, Date: monarch.Date{Time: orderDate}},
		}

		matches, err := m.FindSubsetByTotal(order, txns, map[string]bool{})

		require.NoError(t, err)
		require.Len(t, matches, 1)
		assert.Equal(t, "single-over-1c", matches[0].ID)
	})

	t.Run("accepts multi-charge subset summing $0.01 above total", func(t *testing.T) {
		txns := []*monarch.Transaction{
			{ID: "part-a", Amount: -52.55, Date: monarch.Date{Time: orderDate}},
			{ID: "part-b", Amount: -50.73, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 2)}},
		}

		matches, err := m.FindSubsetByTotal(order, txns, map[string]bool{})

		require.NoError(t, err)
		require.Len(t, matches, 2)
		assert.ElementsMatch(t, []string{"part-a", "part-b"}, []string{matches[0].ID, matches[1].ID})
	})

	t.Run("preserves fewer-transactions tie-breaker across IEEE-754 noise", func(t *testing.T) {
		// Both -$103.28 (diff ~0.010000000000005116) and -$50.02 + -$53.24 = -$103.26
		// (diff ~0.009999999999990905) are mathematically $0.01 from $103.27.
		txns := []*monarch.Transaction{
			{ID: "single-plus-1c", Amount: -103.28, Date: monarch.Date{Time: orderDate}},
			{ID: "pair-a", Amount: -50.02, Date: monarch.Date{Time: orderDate}},
			{ID: "pair-b", Amount: -53.24, Date: monarch.Date{Time: orderDate}},
		}

		matches, err := m.FindSubsetByTotal(order, txns, map[string]bool{})

		require.NoError(t, err)
		require.Len(t, matches, 1)
		assert.Equal(t, "single-plus-1c", matches[0].ID)
	})

	t.Run("preserves closer-date tie-breaker across IEEE-754 noise", func(t *testing.T) {
		// Earlier candidate is +$0.01 off; later candidate is -$0.01 off. Both are
		// equally $0.01 from $103.27, so the charge closer to orderDate must win.
		txns := []*monarch.Transaction{
			{ID: "far-minus-1c", Amount: -103.26, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 5)}},
			{ID: "near-plus-1c", Amount: -103.28, Date: monarch.Date{Time: orderDate}},
		}

		matches, err := m.FindSubsetByTotal(order, txns, map[string]bool{})

		require.NoError(t, err)
		require.Len(t, matches, 1)
		assert.Equal(t, "near-plus-1c", matches[0].ID)
	})

	t.Run("rejects single and multi-charge subsets $0.02 off", func(t *testing.T) {
		singleOver2c := []*monarch.Transaction{
			{ID: "single-over-2c", Amount: -103.29, Date: monarch.Date{Time: orderDate}},
		}
		matches, err := m.FindSubsetByTotal(order, singleOver2c, map[string]bool{})
		assert.Error(t, err)
		assert.Nil(t, matches)

		pairOver2c := []*monarch.Transaction{
			{ID: "part-a", Amount: -52.55, Date: monarch.Date{Time: orderDate}},
			{ID: "part-b", Amount: -50.74, Date: monarch.Date{Time: orderDate}},
		}
		matches, err = m.FindSubsetByTotal(order, pairOver2c, map[string]bool{})
		assert.Error(t, err)
		assert.Nil(t, matches)

		singleUnder2c := []*monarch.Transaction{
			{ID: "single-under-2c", Amount: -103.25, Date: monarch.Date{Time: orderDate}},
		}
		matches, err = m.FindSubsetByTotal(order, singleUnder2c, map[string]bool{})
		assert.Error(t, err)
		assert.Nil(t, matches)
	})
}

func TestFindSubsetByTotal_RejectsPositiveRefundCredits(t *testing.T) {
	orderDate := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	order := &mockOrder{id: "refund-credit-order", date: orderDate, total: 50.00}
	m := NewMatcher(DefaultConfig())

	t.Run("rejects sole positive refund credit", func(t *testing.T) {
		txns := []*monarch.Transaction{
			{ID: "refund", Amount: 50.00, Date: monarch.Date{Time: orderDate}},
		}

		matches, err := m.FindSubsetByTotal(order, txns, map[string]bool{})
		assert.Error(t, err)
		assert.Nil(t, matches)
	})

	t.Run("rejects positive credit combined with negative charge summing to total", func(t *testing.T) {
		// closestSubsetOfSize sums math.Abs(t.Amount), so |-30| + |+20| == 50
		// would match if the txn.Amount >= 0 filter were removed.
		txns := []*monarch.Transaction{
			{ID: "charge", Amount: -30.00, Date: monarch.Date{Time: orderDate}},
			{ID: "credit", Amount: 20.00, Date: monarch.Date{Time: orderDate}},
		}

		matches, err := m.FindSubsetByTotal(order, txns, map[string]bool{})
		assert.Error(t, err)
		assert.Nil(t, matches)
	})

	t.Run("rejects zero-amount transaction alone or paired with charge", func(t *testing.T) {
		alone := []*monarch.Transaction{
			{ID: "zero", Amount: 0.00, Date: monarch.Date{Time: orderDate}},
		}
		matches, err := m.FindSubsetByTotal(order, alone, map[string]bool{})
		assert.Error(t, err)
		assert.Nil(t, matches)

		// Use FindSubsetByTotalIncludingAll with required {50.00, 0.00} so that
		// if txn.Amount >= 0 were weakened to >, the zero-amount txn would be
		// paired with the charge instead of being excluded before subset search.
		paired := []*monarch.Transaction{
			{ID: "zero", Amount: 0.00, Date: monarch.Date{Time: orderDate}},
			{ID: "charge", Amount: -50.00, Date: monarch.Date{Time: orderDate}},
		}
		matches, err = m.FindSubsetByTotalIncludingAll(order, paired, map[string]bool{}, []float64{50.00, 0.00})
		assert.Error(t, err)
		assert.Nil(t, matches)
	})
}
