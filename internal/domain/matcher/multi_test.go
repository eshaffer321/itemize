package matcher

import (
	"fmt"
	"testing"
	"time"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMatcher_FindMultipleMatches tests multi-transaction matching
func TestMatcher_FindMultipleMatches(t *testing.T) {
	config := Config{
		AmountTolerance: 0.01,
		DateTolerance:   5,
	}
	matcher := NewMatcher(config)

	baseDate := time.Date(2025, 10, 16, 0, 0, 0, 0, time.UTC)

	t.Run("finds two matching transactions", func(t *testing.T) {
		order := &mockOrder{
			id:    "ORDER123",
			date:  baseDate,
			total: 126.98,
		}

		transactions := []*monarch.Transaction{
			{
				ID:     "txn1",
				Amount: -118.67,
				Date:   monarch.Date{Time: baseDate},
			},
			{
				ID:     "txn2",
				Amount: -8.31,
				Date:   monarch.Date{Time: baseDate.AddDate(0, 0, 1)}, // Next day
			},
			{
				ID:     "txn3",
				Amount: -50.00, // Different amount
				Date:   monarch.Date{Time: baseDate},
			},
		}

		usedIDs := make(map[string]bool)
		amounts := []float64{118.67, 8.31}

		result, err := matcher.FindMultipleMatches(order, transactions, usedIDs, amounts)
		require.NoError(t, err)

		assert.True(t, result.AllFound, "Should find all matches")
		assert.Len(t, result.Matches, 2, "Should have 2 matches")
		assert.Equal(t, "txn1", result.Matches[0].Transaction.ID)
		assert.Equal(t, "txn2", result.Matches[1].Transaction.ID)
		assert.Equal(t, amounts, result.Amounts)
	})

	t.Run("finds three matching transactions", func(t *testing.T) {
		order := &mockOrder{
			id:    "ORDER456",
			date:  baseDate,
			total: 100.00,
		}

		transactions := []*monarch.Transaction{
			{ID: "txn1", Amount: -50.00, Date: monarch.Date{Time: baseDate}},
			{ID: "txn2", Amount: -30.00, Date: monarch.Date{Time: baseDate}},
			{ID: "txn3", Amount: -20.00, Date: monarch.Date{Time: baseDate}},
		}

		usedIDs := make(map[string]bool)
		amounts := []float64{50.00, 30.00, 20.00}

		result, err := matcher.FindMultipleMatches(order, transactions, usedIDs, amounts)
		require.NoError(t, err)

		assert.True(t, result.AllFound)
		assert.Len(t, result.Matches, 3)
	})

	t.Run("partial match - only finds some transactions", func(t *testing.T) {
		order := &mockOrder{
			id:    "ORDER789",
			date:  baseDate,
			total: 126.98,
		}

		transactions := []*monarch.Transaction{
			{ID: "txn1", Amount: -118.67, Date: monarch.Date{Time: baseDate}},
			// Missing txn for $8.31
		}

		usedIDs := make(map[string]bool)
		amounts := []float64{118.67, 8.31}

		result, err := matcher.FindMultipleMatches(order, transactions, usedIDs, amounts)
		require.NoError(t, err)

		assert.False(t, result.AllFound, "Should not find all matches")
		assert.Len(t, result.Matches, 2, "Should still return 2 slots")
		assert.NotNil(t, result.Matches[0], "First match should be found")
		assert.Nil(t, result.Matches[1], "Second match should be nil")
	})

	t.Run("prevents duplicate matches within operation", func(t *testing.T) {
		order := &mockOrder{
			id:    "ORDER999",
			date:  baseDate,
			total: 200.00,
		}

		// Two charges of same amount, but only one matching transaction
		transactions := []*monarch.Transaction{
			{ID: "txn1", Amount: -100.00, Date: monarch.Date{Time: baseDate}},
		}

		usedIDs := make(map[string]bool)
		amounts := []float64{100.00, 100.00} // Same amount twice

		result, err := matcher.FindMultipleMatches(order, transactions, usedIDs, amounts)
		require.NoError(t, err)

		assert.False(t, result.AllFound, "Should not match same txn twice")
		assert.Len(t, result.Matches, 2)
		// First charge gets the match
		assert.NotNil(t, result.Matches[0])
		assert.Equal(t, "txn1", result.Matches[0].Transaction.ID)
		// Second charge doesn't (already matched)
		assert.Nil(t, result.Matches[1])
	})

	t.Run("respects globally used transaction IDs", func(t *testing.T) {
		order := &mockOrder{
			id:    "ORDER111",
			date:  baseDate,
			total: 100.00,
		}

		transactions := []*monarch.Transaction{
			{ID: "txn1", Amount: -100.00, Date: monarch.Date{Time: baseDate}},
		}

		usedIDs := map[string]bool{
			"txn1": true, // Already used
		}
		amounts := []float64{100.00}

		result, err := matcher.FindMultipleMatches(order, transactions, usedIDs, amounts)
		require.NoError(t, err)

		assert.False(t, result.AllFound)
		assert.Nil(t, result.Matches[0], "Should skip used transaction")
	})

	t.Run("matches within amount tolerance", func(t *testing.T) {
		order := &mockOrder{
			id:    "ORDER222",
			date:  baseDate,
			total: 126.98,
		}

		// Slightly off amounts (within tolerance)
		transactions := []*monarch.Transaction{
			{ID: "txn1", Amount: -118.68, Date: monarch.Date{Time: baseDate}}, // Off by 1 cent
			{ID: "txn2", Amount: -8.30, Date: monarch.Date{Time: baseDate}},   // Off by 1 cent
		}

		usedIDs := make(map[string]bool)
		amounts := []float64{118.67, 8.31}

		result, err := matcher.FindMultipleMatches(order, transactions, usedIDs, amounts)
		require.NoError(t, err)

		assert.True(t, result.AllFound, "Should match within tolerance")
		assert.Len(t, result.Matches, 2)
	})

	t.Run("error - cumulative +$0.01 drift exceeds tolerance", func(t *testing.T) {
		order := &mockOrder{
			id:    "ORDER223",
			date:  baseDate,
			total: 126.98,
		}

		// Each charge is +$0.01 off (individually accepted via float64 epsilon),
		// but the cumulative $0.02 drift must be rejected by validateMultiMatchSum.
		transactions := []*monarch.Transaction{
			{ID: "txn1", Amount: -118.68, Date: monarch.Date{Time: baseDate}},
			{ID: "txn2", Amount: -8.32, Date: monarch.Date{Time: baseDate}},
		}

		result, err := matcher.FindMultipleMatches(order, transactions, make(map[string]bool), []float64{118.67, 8.31})
		require.Error(t, err)
		assert.Nil(t, result)
		assert.Contains(t, err.Error(), "matched sum")
	})

	t.Run("error - cumulative -$0.01 drift exceeds tolerance", func(t *testing.T) {
		order := &mockOrder{
			id:    "ORDER224",
			date:  baseDate,
			total: 126.98,
		}

		// Mirror case: each charge is -$0.01 off, cumulative $0.02 under.
		transactions := []*monarch.Transaction{
			{ID: "txn1", Amount: -118.66, Date: monarch.Date{Time: baseDate}},
			{ID: "txn2", Amount: -8.30, Date: monarch.Date{Time: baseDate}},
		}

		result, err := matcher.FindMultipleMatches(order, transactions, make(map[string]bool), []float64{118.67, 8.31})
		require.Error(t, err)
		assert.Nil(t, result)
		assert.Contains(t, err.Error(), "matched sum")
	})

	t.Run("matches within date tolerance", func(t *testing.T) {
		order := &mockOrder{
			id:    "ORDER333",
			date:  baseDate,
			total: 126.98,
		}

		// Transactions on different dates
		transactions := []*monarch.Transaction{
			{ID: "txn1", Amount: -118.67, Date: monarch.Date{Time: baseDate.AddDate(0, 0, -3)}}, // 3 days before
			{ID: "txn2", Amount: -8.31, Date: monarch.Date{Time: baseDate.AddDate(0, 0, 4)}},    // 4 days after
		}

		usedIDs := make(map[string]bool)
		amounts := []float64{118.67, 8.31}

		result, err := matcher.FindMultipleMatches(order, transactions, usedIDs, amounts)
		require.NoError(t, err)

		assert.True(t, result.AllFound, "Should match within 5 day tolerance")
	})

	t.Run("skips transactions outside date tolerance", func(t *testing.T) {
		order := &mockOrder{
			id:    "ORDER444",
			date:  baseDate,
			total: 118.67,
		}

		// Transaction 6 days away (outside 5 day tolerance)
		transactions := []*monarch.Transaction{
			{ID: "txn1", Amount: -118.67, Date: monarch.Date{Time: baseDate.AddDate(0, 0, 6)}},
		}

		usedIDs := make(map[string]bool)
		amounts := []float64{118.67}

		result, err := matcher.FindMultipleMatches(order, transactions, usedIDs, amounts)
		require.NoError(t, err)

		assert.False(t, result.AllFound, "Should skip transactions outside date tolerance")
		assert.Nil(t, result.Matches[0])
	})

	t.Run("prefers closest date match", func(t *testing.T) {
		order := &mockOrder{
			id:    "ORDER555",
			date:  baseDate,
			total: 100.00,
		}

		// Multiple transactions with same amount, different dates
		transactions := []*monarch.Transaction{
			{ID: "txn1", Amount: -100.00, Date: monarch.Date{Time: baseDate.AddDate(0, 0, -3)}}, // 3 days before
			{ID: "txn2", Amount: -100.00, Date: monarch.Date{Time: baseDate}},                   // Same day
			{ID: "txn3", Amount: -100.00, Date: monarch.Date{Time: baseDate.AddDate(0, 0, 2)}},  // 2 days after
		}

		usedIDs := make(map[string]bool)
		amounts := []float64{100.00}

		result, err := matcher.FindMultipleMatches(order, transactions, usedIDs, amounts)
		require.NoError(t, err)

		assert.True(t, result.AllFound)
		assert.Equal(t, "txn2", result.Matches[0].Transaction.ID, "Should pick same-day transaction")
		assert.Equal(t, 0.0, result.Matches[0].DateDiff, "Date diff should be 0")
	})

	t.Run("error - no amounts provided", func(t *testing.T) {
		order := &mockOrder{id: "ORDER", date: baseDate, total: 100}
		transactions := []*monarch.Transaction{}
		usedIDs := make(map[string]bool)
		amounts := []float64{}

		_, err := matcher.FindMultipleMatches(order, transactions, usedIDs, amounts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no amounts provided")
	})

	t.Run("error - negative amount", func(t *testing.T) {
		order := &mockOrder{id: "ORDER", date: baseDate, total: 100}
		transactions := []*monarch.Transaction{}
		usedIDs := make(map[string]bool)
		amounts := []float64{100.00, -50.00}

		_, err := matcher.FindMultipleMatches(order, transactions, usedIDs, amounts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid amount at index 1")
	})

	t.Run("error - zero amount", func(t *testing.T) {
		order := &mockOrder{id: "ORDER", date: baseDate, total: 100}
		transactions := []*monarch.Transaction{}
		usedIDs := make(map[string]bool)
		amounts := []float64{100.00, 0.00}

		_, err := matcher.FindMultipleMatches(order, transactions, usedIDs, amounts)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid amount at index 1")
	})

	t.Run("succeeds when charges match requested amounts even if order total differs", func(t *testing.T) {
		// This tests that we validate against requested amounts, NOT order total
		// Order total may differ due to gift cards, refunds, etc.
		order := &mockOrder{
			id:    "ORDER666",
			date:  baseDate,
			total: 126.98, // Order total (irrelevant for matching)
		}

		// We're looking for these specific charge amounts
		transactions := []*monarch.Transaction{
			{ID: "txn1", Amount: -118.00, Date: monarch.Date{Time: baseDate}},
			{ID: "txn2", Amount: -8.00, Date: monarch.Date{Time: baseDate}},
		}

		usedIDs := make(map[string]bool)
		amounts := []float64{118.00, 8.00} // Sum = 126.00, not 126.98 - but that's fine!

		result, err := matcher.FindMultipleMatches(order, transactions, usedIDs, amounts)
		require.NoError(t, err) // Should succeed - we found what we asked for
		assert.True(t, result.AllFound)
		assert.Len(t, result.Matches, 2)
	})

	t.Run("succeeds when charges match but order total includes gift card", func(t *testing.T) {
		// Real scenario: Order 200014108147932
		// Order total: $69.38 (includes $3.50 gift card)
		// Credit card charges: $1.69 + $64.19 = $65.88
		// Gift card doesn't appear in bank, so we only look for credit card charges
		order := &mockOrder{
			id:    "ORDER-GIFTCARD",
			date:  baseDate,
			total: 69.38, // Order total includes $3.50 gift card
		}

		// Bank only sees credit card charges
		transactions := []*monarch.Transaction{
			{ID: "txn1", Amount: -1.69, Date: monarch.Date{Time: baseDate}},
			{ID: "txn2", Amount: -64.19, Date: monarch.Date{Time: baseDate}},
		}

		usedIDs := make(map[string]bool)
		amounts := []float64{1.69, 64.19} // Credit card charges only = $65.88

		result, err := matcher.FindMultipleMatches(order, transactions, usedIDs, amounts)
		require.NoError(t, err) // Should NOT error - we found what we were looking for
		assert.True(t, result.AllFound)
		assert.Len(t, result.Matches, 2)
		assert.Equal(t, "txn1", result.Matches[0].Transaction.ID)
		assert.Equal(t, "txn2", result.Matches[1].Transaction.ID)
	})
}

// TestMatcher_validateMultiMatchSum tests sum validation logic
func TestMatcher_validateMultiMatchSum(t *testing.T) {
	config := DefaultConfig()
	matcher := NewMatcher(config)

	t.Run("valid sum within tolerance", func(t *testing.T) {
		result := &MultiMatchResult{
			Amounts: []float64{118.67, 8.31}, // What we asked for
			Matches: []*MatchResult{
				{Transaction: &monarch.Transaction{Amount: -118.67}},
				{Transaction: &monarch.Transaction{Amount: -8.31}},
			},
		}

		err := matcher.validateMultiMatchSum(result)
		assert.NoError(t, err)
	})

	t.Run("floating-point safe validation", func(t *testing.T) {
		// Amounts that might not sum exactly due to floating-point
		result := &MultiMatchResult{
			Amounts: []float64{0.1, 0.2}, // What we asked for
			Matches: []*MatchResult{
				{Transaction: &monarch.Transaction{Amount: -0.1}},
				{Transaction: &monarch.Transaction{Amount: -0.2}},
			},
		}

		err := matcher.validateMultiMatchSum(result)
		assert.NoError(t, err, "Should handle floating-point arithmetic")
	})

	t.Run("error - matched sum differs from requested amounts", func(t *testing.T) {
		result := &MultiMatchResult{
			Amounts: []float64{118.67, 8.31}, // Requested $126.98
			Matches: []*MatchResult{
				{Transaction: &monarch.Transaction{Amount: -118.00}}, // Found $126.00
				{Transaction: &monarch.Transaction{Amount: -8.00}},
			},
		}

		err := matcher.validateMultiMatchSum(result)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "matched sum")
	})

	t.Run("error - no matches", func(t *testing.T) {
		result := &MultiMatchResult{
			Amounts: []float64{100.00},
			Matches: []*MatchResult{},
		}

		err := matcher.validateMultiMatchSum(result)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no matches to validate")
	})

	t.Run("error - nil match in result", func(t *testing.T) {
		result := &MultiMatchResult{
			Amounts: []float64{100.00, 50.00},
			Matches: []*MatchResult{
				{Transaction: &monarch.Transaction{Amount: -100.00}},
				nil, // Partial match
			},
		}

		err := matcher.validateMultiMatchSum(result)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "nil match at index 1")
	})
}

// Regression: Amazon multi-shipment orders charge each shipment when it ships,
// which can be more than DateTolerance days after the order date. The charge
// date Amazon reports must be honored, not just the order date.
func TestMatcher_FindMultipleMatchesWithDates_UsesChargeDate(t *testing.T) {
	m := NewMatcher(Config{AmountTolerance: 0.01, DateTolerance: 5})
	orderDate := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	order := &mockOrder{id: "112-8585165-6989818", date: orderDate, total: 492.65}

	transactions := []*monarch.Transaction{
		{ID: "late", Amount: -198.19, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 6)}},
		{ID: "early", Amount: -294.46, Date: monarch.Date{Time: orderDate}},
	}
	amounts := []float64{198.19, 294.46}
	chargeDates := []time.Time{orderDate.AddDate(0, 0, 6), orderDate.AddDate(0, 0, 1)}

	result, err := m.FindMultipleMatchesWithDates(order, transactions, map[string]bool{}, amounts, chargeDates)
	require.NoError(t, err)
	require.True(t, result.AllFound, "charge 6 days after the order should match by its own charge date")
	assert.Equal(t, "late", result.Matches[0].Transaction.ID)
	assert.Equal(t, "early", result.Matches[1].Transaction.ID)
}

func TestMatcher_FindMultipleMatchesWithDates_PrefersChargeDateOverOrderDate(t *testing.T) {
	m := NewMatcher(Config{AmountTolerance: 0.01, DateTolerance: 5})
	orderDate := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	order := &mockOrder{id: "equal-amounts", date: orderDate, total: 100.00}

	for _, offsetDays := range []int{4, 6} {
		chargeDate := orderDate.AddDate(0, 0, offsetDays)
		nearOrder := &monarch.Transaction{ID: "near-order", Amount: -50.00, Date: monarch.Date{Time: orderDate}}
		nearCharge := &monarch.Transaction{ID: "near-charge", Amount: -50.00, Date: monarch.Date{Time: chargeDate}}

		for _, tc := range []struct {
			name string
			txns []*monarch.Transaction
		}{
			{name: "order-day first", txns: []*monarch.Transaction{nearOrder, nearCharge}},
			{name: "charge-day first", txns: []*monarch.Transaction{nearCharge, nearOrder}},
		} {
			t.Run(fmt.Sprintf("%s offset %dd single charge", tc.name, offsetDays), func(t *testing.T) {
				result, err := m.FindMultipleMatchesWithDates(order, tc.txns, map[string]bool{}, []float64{50.00}, []time.Time{chargeDate})
				require.NoError(t, err)
				require.True(t, result.AllFound)
				require.Len(t, result.Matches, 1)
				assert.Equal(t, "near-charge", result.Matches[0].Transaction.ID)
				assert.Equal(t, 0.0, result.Matches[0].DateDiff)
			})

			t.Run(fmt.Sprintf("%s offset %dd two equal charges", tc.name, offsetDays), func(t *testing.T) {
				result, err := m.FindMultipleMatchesWithDates(order, tc.txns, map[string]bool{}, []float64{50.00, 50.00}, []time.Time{chargeDate, orderDate})
				require.NoError(t, err)
				require.True(t, result.AllFound)
				require.Len(t, result.Matches, 2)
				assert.Equal(t, "near-charge", result.Matches[0].Transaction.ID)
				assert.Equal(t, 0.0, result.Matches[0].DateDiff)
				assert.Equal(t, "near-order", result.Matches[1].Transaction.ID)
				assert.Equal(t, 0.0, result.Matches[1].DateDiff)
			})
		}
	}
}

func TestMatcher_FindMultipleMatchesWithDates_ZeroDateFallsBackToOrderDate(t *testing.T) {
	m := NewMatcher(Config{AmountTolerance: 0.01, DateTolerance: 5})
	orderDate := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	order := &mockOrder{id: "o", date: orderDate, total: 30}

	transactions := []*monarch.Transaction{
		{ID: "far", Amount: -10, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 6)}},
		{ID: "near", Amount: -20, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 2)}},
	}

	result, err := m.FindMultipleMatchesWithDates(order, transactions, map[string]bool{},
		[]float64{10, 20}, []time.Time{{}, {}})
	require.NoError(t, err)
	assert.False(t, result.AllFound, "without a charge date the order-date window still applies")
	assert.Nil(t, result.Matches[0])
	assert.Equal(t, "near", result.Matches[1].Transaction.ID)
}

func TestMatcher_FindMultipleMatchesWithDates_OneCentFloatPrecisionTolerance(t *testing.T) {
	m := NewMatcher(Config{AmountTolerance: 0.01, DateTolerance: 5})
	orderDate := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	order := &mockOrder{id: "penny-diff", date: orderDate, total: 1.00}

	// math.Abs(1.00 - 0.99) == 0.010000000000000009 in float64; validateMultiMatchSum
	// must apply the same epsilon as findBestMatchForAmount.
	transactions := []*monarch.Transaction{
		{ID: "tx-99c", Amount: -0.99, Date: monarch.Date{Time: orderDate}},
	}

	result, err := m.FindMultipleMatchesWithDates(order, transactions, map[string]bool{},
		[]float64{1.00}, []time.Time{orderDate})
	require.NoError(t, err)
	require.True(t, result.AllFound)
	assert.Equal(t, "tx-99c", result.Matches[0].Transaction.ID)
}

func TestMatcher_FindMultipleMatchesWithDates_NilAndZeroDates(t *testing.T) {
	m := NewMatcher(Config{AmountTolerance: 0.01, DateTolerance: 5})
	orderDate := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)

	t.Run("skips nil and zero-date transactions safely", func(t *testing.T) {
		order := &mockOrder{id: "nil-and-zero", date: orderDate, total: 50.00}
		txns := []*monarch.Transaction{
			nil,
			{ID: "zero-date", Amount: -50.00},
			{ID: "valid", Amount: -50.00, Date: monarch.Date{Time: orderDate}},
		}
		res, err := m.FindMultipleMatchesWithDates(order, txns, map[string]bool{}, []float64{50.00}, []time.Time{orderDate})
		require.NoError(t, err)
		require.True(t, res.AllFound)
		assert.Equal(t, "valid", res.Matches[0].Transaction.ID)
	})

	t.Run("zero orderDate matches using chargeDate when set", func(t *testing.T) {
		order := &mockOrder{id: "zero-order", total: 50.00}
		chargeDate := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
		txns := []*monarch.Transaction{
			{ID: "far", Amount: -50.00, Date: monarch.Date{Time: time.Time{}.AddDate(0, 0, 1)}},
			{ID: "near-charge", Amount: -50.00, Date: monarch.Date{Time: chargeDate.AddDate(0, 0, 1)}},
		}
		res, err := m.FindMultipleMatchesWithDates(order, txns, map[string]bool{}, []float64{50.00}, []time.Time{chargeDate})
		require.NoError(t, err)
		require.True(t, res.AllFound)
		assert.Equal(t, "near-charge", res.Matches[0].Transaction.ID)
		assert.Equal(t, 1.0, res.Matches[0].DateDiff)
	})

	t.Run("zero orderDate and zero chargeDate leaves charge unmatched", func(t *testing.T) {
		order := &mockOrder{id: "both-zero", total: 50.00}
		txns := []*monarch.Transaction{
			{ID: "any-tx", Amount: -50.00, Date: monarch.Date{Time: orderDate}},
		}
		res, err := m.FindMultipleMatchesWithDates(order, txns, map[string]bool{}, []float64{50.00}, nil)
		require.NoError(t, err)
		assert.False(t, res.AllFound)
		assert.Nil(t, res.Matches[0])
	})

	t.Run("deduplicates distinct transaction pointers sharing the same ID", func(t *testing.T) {
		order := &mockOrder{id: "dup-id", date: orderDate, total: 100.00}
		txns := []*monarch.Transaction{
			{ID: "same-id", Amount: -50.00, Date: monarch.Date{Time: orderDate}},
			{ID: "same-id", Amount: -50.00, Date: monarch.Date{Time: orderDate}},
		}
		res, err := m.FindMultipleMatchesWithDates(order, txns, map[string]bool{}, []float64{50.00, 50.00}, []time.Time{orderDate, orderDate})
		require.NoError(t, err)
		assert.False(t, res.AllFound, "two pointers with the same transaction ID must not match two charges")
		assert.NotNil(t, res.Matches[0])
		assert.Nil(t, res.Matches[1])
	})
}

func TestMatcher_FindMultipleMatchesWithDates_BipartiteReversesGreedyStarvation(t *testing.T) {
	m := NewMatcher(Config{AmountTolerance: 0.01, DateTolerance: 5})
	orderDate := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	order := &mockOrder{id: "greedy-starve", date: orderDate, total: 100.00}

	t.Run("matches both charges instead of starving second charge", func(t *testing.T) {
		// Charge 0 (d+5) prefers txA (d+5, diff 0) over txB (d+6, diff 1).
		// Charge 1 (d+0) can only match txA (d+5, orderDiff=5, chargeDiff=5);
		// txB (d+6) is outside tolerance for both orderDate and charge 1.
		// Greedy leaves Charge 1 unmatched; maximum-cardinality matching assigns 0->txB, 1->txA.
		txA := &monarch.Transaction{ID: "txA", Amount: -50.00, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 5)}}
		txB := &monarch.Transaction{ID: "txB", Amount: -50.00, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 6)}}

		res, err := m.FindMultipleMatchesWithDates(
			order,
			[]*monarch.Transaction{txA, txB},
			map[string]bool{},
			[]float64{50.00, 50.00},
			[]time.Time{orderDate.AddDate(0, 0, 5), orderDate},
		)
		require.NoError(t, err)
		require.True(t, res.AllFound)
		assert.Equal(t, "txB", res.Matches[0].Transaction.ID)
		assert.Equal(t, 1.0, res.Matches[0].DateDiff)
		assert.Equal(t, "txA", res.Matches[1].Transaction.ID)
		assert.Equal(t, 5.0, res.Matches[1].DateDiff)
	})

	t.Run("minimizes total date diff across equal-cardinality assignments", func(t *testing.T) {
		// Charge 0 (d+2): tx0 (d+0, diff 2) vs tx1 (d+5, diff 3).
		// Charge 1 (d+1): tx0 (d+0, diff 1) vs tx1 (d+5, diff 4).
		// Greedy takes 0->tx0 (2), 1->tx1 (4) = total 6;
		// min-cost matching takes 0->tx1 (3), 1->tx0 (1) = total 4.
		tx0 := &monarch.Transaction{ID: "tx0", Amount: -50.00, Date: monarch.Date{Time: orderDate}}
		tx1 := &monarch.Transaction{ID: "tx1", Amount: -50.00, Date: monarch.Date{Time: orderDate.AddDate(0, 0, 5)}}

		res, err := m.FindMultipleMatchesWithDates(
			order,
			[]*monarch.Transaction{tx0, tx1},
			map[string]bool{},
			[]float64{50.00, 50.00},
			[]time.Time{orderDate.AddDate(0, 0, 2), orderDate.AddDate(0, 0, 1)},
		)
		require.NoError(t, err)
		require.True(t, res.AllFound)
		assert.Equal(t, "tx1", res.Matches[0].Transaction.ID)
		assert.Equal(t, "tx0", res.Matches[1].Transaction.ID)
		assert.Equal(t, 4.0, res.Matches[0].DateDiff+res.Matches[1].DateDiff)
	})
}
