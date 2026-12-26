package matcher

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// FuzzMatcherInvariants exercises FindMatch, FindUniqueMatch,
// FindMultipleMatchesWithDates, and FindSubsetByTotal* across arbitrary
// candidate slices including nil entries, zero dates, duplicate amounts, and
// already-used transaction IDs.
func FuzzMatcherInvariants(f *testing.F) {
	base := time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC)

	// Each candidate uses 4 bytes: flags, dayOffset+12 (signed window), amountLo, amountHi (cents).
	f.Add(int32(-5000), uint8(0), []byte{
		0x00, 12, 0x88, 0x13, // -$50.00 day 0
		0x00, 13, 0x88, 0x13, // -$50.00 day +1
		0x01, 12, 0x88, 0x13, // nil entry
	})
	f.Add(int32(-5000), uint8(1), []byte{
		0x02, 12, 0x88, 0x13, // zero date
		0x00, 12, 0x88, 0x13, // exact
		0x00, 12, 0x88, 0x13, // duplicate amount + date -> ambiguous
	})
	f.Add(int32(3000), uint8(0), []byte{
		0x08, 12, 0xb8, 0x0b, // refund +$30.00
		0x00, 12, 0xb8, 0x0b, // purchase -$30.00 (wrong sign for return)
		0x04, 12, 0xb8, 0x0b, // already used
	})
	f.Add(int32(-6000), uint8(2), []byte{
		0x00, 12, 0xd0, 0x07, // -$20.00
		0x00, 13, 0xa0, 0x0f, // -$40.00
		0x00, 12, 0x70, 0x17, // -$60.00
	})

	f.Fuzz(func(t *testing.T, orderTotalCents int32, permSeed uint8, raw []byte) {
		const maxTxns = 10
		n := len(raw) / 4
		if n > maxTxns {
			n = maxTxns
		}

		orderTotal := float64(orderTotalCents%100_000) / 100
		order := &mockOrder{id: "ord-fuzz", date: base, total: orderTotal}

		txns := make([]*monarch.Transaction, n)
		used := make(map[string]bool)
		var positiveAmounts []float64

		for i := 0; i < n; i++ {
			flags := raw[4*i]
			if flags&0x01 != 0 {
				txns[i] = nil
				continue
			}
			dayOffset := int(raw[4*i+1]%24) - 12
			amountCents := int(raw[4*i+2]) | int(raw[4*i+3])<<8
			amount := float64(amountCents) / 100
			if flags&0x08 == 0 {
				amount = -amount
			}
			txDate := base.AddDate(0, 0, dayOffset)
			if flags&0x02 != 0 {
				txDate = time.Time{}
			}
			id := "tx-" + string(rune('a'+i))
			if flags&0x10 != 0 && i > 0 {
				id = "tx-dup"
			}
			if flags&0x04 != 0 {
				used[id] = true
			}
			txns[i] = makeTransaction(id, amount, txDate)
			if amount < 0 && len(positiveAmounts) < 3 {
				positiveAmounts = append(positiveAmounts, -amount)
			}
		}

		m := NewMatcher(DefaultConfig())

		// 1. FindMatch invariants
		fm, err := m.FindMatch(order, txns, used)
		if err != nil {
			t.Fatalf("FindMatch unexpected error: %v", err)
		}
		if fm != nil {
			if fm.Transaction == nil {
				t.Fatalf("FindMatch returned nil transaction inside result")
			}
			if used[fm.Transaction.ID] {
				t.Fatalf("FindMatch returned used transaction %q", fm.Transaction.ID)
			}
			if fm.Transaction.Date.IsZero() {
				t.Fatalf("FindMatch returned zero-date transaction %q", fm.Transaction.ID)
			}
			if fm.DateDiff > float64(DefaultConfig().DateTolerance)+epsilon {
				t.Fatalf("FindMatch dateDiff %.4f exceeds tolerance", fm.DateDiff)
			}
			if fm.AmountDiff > DefaultConfig().AmountTolerance+epsilon {
				t.Fatalf("FindMatch amountDiff %.4f exceeds tolerance", fm.AmountDiff)
			}
		}

		// 2. FindUniqueMatch permutation invariance
		permuted := make([]*monarch.Transaction, len(txns))
		if len(txns) > 0 {
			shift := int(permSeed) % len(txns)
			for i := range txns {
				// Reverse and rotate to disturb candidate ordering.
				permuted[i] = txns[(len(txns)-1-i+shift)%len(txns)]
			}
		}
		u1, err1 := m.FindUniqueMatch(order, txns, used)
		u2, err2 := m.FindUniqueMatch(order, permuted, used)
		if errors.Is(err1, ErrAmbiguousMatch) != errors.Is(err2, ErrAmbiguousMatch) {
			t.Fatalf("FindUniqueMatch ambiguity not permutation-invariant: err1=%v err2=%v", err1, err2)
		}
		if (u1 == nil) != (u2 == nil) {
			t.Fatalf("FindUniqueMatch presence not permutation-invariant: u1=%+v u2=%+v", u1, u2)
		}
		if u1 != nil {
			if used[u1.Transaction.ID] || u1.Transaction.Date.IsZero() {
				t.Fatalf("FindUniqueMatch returned invalid transaction %+v", u1.Transaction)
			}
			if u1.Transaction.ID != u2.Transaction.ID {
				t.Fatalf("FindUniqueMatch winner not permutation-invariant: %q vs %q", u1.Transaction.ID, u2.Transaction.ID)
			}
		}

		// 3. FindMultipleMatchesWithDates: no panics, skips nil/used/zero-date, and disjoint matches
		if len(positiveAmounts) > 0 {
			if mm, err := m.FindMultipleMatchesWithDates(order, txns, used, positiveAmounts, nil); err == nil && mm != nil {
				verifyMultiMatch(t, mm, used)
			}
			// Also test with a zero orderDate so zero-date transactions would sit at
			// dateDiff == 0 without the explicit tx.Date.IsZero() guard.
			zeroOrder := &mockOrder{id: "ord-zero", date: time.Time{}, total: orderTotal}
			if mm, err := m.FindMultipleMatchesWithDates(zeroOrder, txns, used, positiveAmounts, nil); err == nil && mm != nil {
				verifyMultiMatch(t, mm, used)
			}
		}

		// 4. FindSubsetByTotal* invariants: disjoint, unclaimed, negative, exact sum within tolerance
		subset, err := m.FindSubsetByTotal(order, txns, used)
		if err == nil {
			verifySubset(t, subset, used, orderTotal, DefaultConfig().AmountTolerance)
		}
		if len(positiveAmounts) > 0 {
			if subInc, err := m.FindSubsetByTotalIncluding(order, txns, used, positiveAmounts[:1]); err == nil {
				verifySubset(t, subInc, used, orderTotal, DefaultConfig().AmountTolerance)
			}
			if subAll, err := m.FindSubsetByTotalIncludingAll(order, txns, used, positiveAmounts); err == nil {
				verifySubset(t, subAll, used, orderTotal, DefaultConfig().AmountTolerance)
			}
		}
	})
}

func verifyMultiMatch(t *testing.T, mm *MultiMatchResult, used map[string]bool) {
	t.Helper()
	seen := make(map[string]bool)
	for i, match := range mm.Matches {
		if match == nil {
			continue
		}
		if match.Transaction == nil {
			t.Fatalf("FindMultipleMatchesWithDates match[%d] has nil transaction", i)
		}
		if used[match.Transaction.ID] {
			t.Fatalf("FindMultipleMatchesWithDates returned used transaction %q", match.Transaction.ID)
		}
		if match.Transaction.Date.IsZero() {
			t.Fatalf("FindMultipleMatchesWithDates returned zero-date transaction %q", match.Transaction.ID)
		}
		if seen[match.Transaction.ID] {
			t.Fatalf("FindMultipleMatchesWithDates returned duplicate transaction %q", match.Transaction.ID)
		}
		seen[match.Transaction.ID] = true
	}
}

func verifySubset(t *testing.T, subset []*monarch.Transaction, used map[string]bool, target, tol float64) {
	t.Helper()
	seenPtr := make(map[*monarch.Transaction]bool, len(subset))
	var sum float64
	for i, tx := range subset {
		if tx == nil {
			t.Fatalf("subset[%d] is nil", i)
		}
		if seenPtr[tx] {
			t.Fatalf("subset reused transaction pointer %q", tx.ID)
		}
		seenPtr[tx] = true
		if used[tx.ID] {
			t.Fatalf("subset returned used transaction %q", tx.ID)
		}
		if tx.Date.IsZero() {
			t.Fatalf("subset returned zero-date transaction %q", tx.ID)
		}
		if tx.Amount >= 0 {
			t.Fatalf("subset returned non-negative transaction %q: %.2f", tx.ID, tx.Amount)
		}
		sum += math.Abs(tx.Amount)
	}
	if math.Abs(sum-target) > tol+epsilon {
		t.Fatalf("subset sum %.4f differs from target %.4f by more than %.4f", sum, target, tol)
	}
}
