package splitter

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/learn"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

// FuzzBuildMultiCategorySplits verifies split safety, exact cent conservation,
// deterministic ordering, and learn.Detect round-trip behavior on positive and
// negative non-gift-card orders.
func FuzzBuildMultiCategorySplits(f *testing.F) {
	// Seeds: [isRefund, taxCents, raw item descriptors (4 bytes: catIdx, qty, priceLo, priceHi)]
	f.Add(false, uint16(1000), []byte{0, 1, 0xd0, 0x07, 1, 1, 0xb8, 0x0b, 2, 1, 0x88, 0x13}) // 3 cats, $100+$10 tax
	f.Add(true, uint16(333), []byte{0, 2, 0xe8, 0x03, 1, 1, 0xe8, 0x03, 2, 1, 0xe8, 0x03})   // refund with odd tax
	f.Add(false, uint16(0), []byte{0, 1, 0x01, 0x00, 1, 1, 0x01, 0x00, 2, 1, 0x01, 0x00})    // penny items, zero tax
	f.Add(false, uint16(1), []byte{0, 1, 0x00, 0x00, 1, 1, 0x64, 0x00})                      // one free + one priced
	f.Add(false, uint16(500), []byte{0, 3, 0x64, 0x00, 0, 1, 0xc8, 0x00, 1, 2, 0x90, 0x01})  // grouped category + qty

	catCatalog := []struct{ id, name string }{
		{"cat-a", "Groceries"},
		{"cat-b", "Electronics"},
		{"cat-c", "Household"},
		{"cat-d", "Personal"},
	}

	f.Fuzz(func(t *testing.T, isRefund bool, taxCents uint16, raw []byte) {
		const maxItems = 16
		n := len(raw) / 4
		if n < 2 {
			return
		}
		if n > maxItems {
			n = maxItems
		}

		orderItems := make([]providers.OrderItem, n)
		cats := make([]categorizer.ItemCategorization, n)
		seenCats := make(map[string]bool)
		wantOrder := make([]string, 0, len(catCatalog))
		var subtotalCents int64
		hasPriced := false

		for i := 0; i < n; i++ {
			catEntry := catCatalog[int(raw[4*i])%len(catCatalog)]
			qty := float64(1 + int(raw[4*i+1])%5)
			priceCents := int64(raw[4*i+2]) | int64(raw[4*i+3])<<8
			if priceCents > 0 {
				hasPriced = true
			}
			subtotalCents += priceCents

			name := "Item " + string(rune('A'+i))
			orderItems[i] = &mockOrderItem{
				name:     name,
				price:    float64(priceCents) / 100,
				quantity: qty,
			}
			cats[i] = categorizer.ItemCategorization{
				ItemName:     name,
				CategoryID:   catEntry.id,
				CategoryName: catEntry.name,
				Confidence:   0.9,
				Source:       categorizer.SourceLLM,
			}
			if !seenCats[catEntry.id] {
				seenCats[catEntry.id] = true
				wantOrder = append(wantOrder, catEntry.id)
			}
		}
		if len(seenCats) < 2 || !hasPriced {
			return
		}

		tax := float64(taxCents%10_000) / 100
		subtotal := float64(subtotalCents) / 100
		total := roundTo2(subtotal + tax)
		txAmount := -total
		if isRefund {
			txAmount = total
		}
		if txAmount == 0 {
			return
		}

		order := &mockOrder{
			id:       "ORD-FUZZ",
			date:     time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC),
			total:    total,
			subtotal: subtotal,
			tax:      tax,
			items:    orderItems,
		}
		tx := &monarch.Transaction{ID: "TX-FUZZ", Amount: txAmount}
		catItems := toCategorizerItems(order)

		res1, err := BuildSplitResult(order, tx, catItems, cats)
		if err != nil {
			t.Fatalf("BuildSplitResult unexpected error: %v", err)
		}
		res2, err := BuildSplitResult(order, tx, catItems, cats)
		if err != nil {
			t.Fatalf("second BuildSplitResult unexpected error: %v", err)
		}
		if len(res1.Splits) != len(wantOrder) {
			t.Fatalf("split count=%d, want %d", len(res1.Splits), len(wantOrder))
		}
		if len(res2.Splits) != len(res1.Splits) {
			t.Fatalf("nondeterministic split count: %d vs %d", len(res1.Splits), len(res2.Splits))
		}

		var sumCents int64
		for i, sp := range res1.Splits {
			if math.IsNaN(sp.Amount) || math.IsInf(sp.Amount, 0) {
				t.Fatalf("split[%d] invalid amount %v", i, sp.Amount)
			}
			if sp.CategoryID != wantOrder[i] {
				t.Fatalf("split[%d].CategoryID=%q, want first-appearance order %q", i, sp.CategoryID, wantOrder[i])
			}
			if res2.Splits[i].CategoryID != sp.CategoryID || res2.Splits[i].Amount != sp.Amount || res2.Splits[i].Notes != sp.Notes {
				t.Fatalf("nondeterministic split[%d]: %+v vs %+v", i, sp, res2.Splits[i])
			}
			sumCents += int64(math.Round(sp.Amount * 100))
		}
		wantCents := int64(math.Round(txAmount * 100))
		if sumCents != wantCents {
			t.Fatalf("split sum cents=%d != tx cents=%d (isRefund=%v, subtotal=%.2f, tax=%.2f)", sumCents, wantCents, isRefund, subtotal, tax)
		}

		// Round-trip through learn.Detect using legacy notes parsing: unchanged
		// splits must report SkipUnchanged (never mis-learn or panic).
		recSplits := make([]learn.RecordSplit, len(res1.Splits))
		curSplits := make([]learn.CurrentSplit, len(res1.Splits))
		eligibleCats := make([]learn.Category, 0, len(catCatalog))
		for _, c := range catCatalog {
			eligibleCats = append(eligibleCats, learn.Category{ID: c.id, Name: c.name})
		}
		recItems := make([]learn.RecordItem, len(catItems))
		for i, it := range catItems {
			recItems[i] = learn.RecordItem{Name: it.Name}
		}
		for i, sp := range res1.Splits {
			recSplits[i] = learn.RecordSplit{
				CategoryID:   sp.CategoryID,
				CategoryName: strings.SplitN(sp.Notes, ":", 2)[0],
				Amount:       sp.Amount,
				Notes:        sp.Notes,
			}
			curSplits[i] = learn.CurrentSplit{
				CategoryID: sp.CategoryID,
				Amount:     sp.Amount,
				Notes:      sp.Notes,
			}
		}
		props, skips := learn.Detect(
			learn.Record{OrderID: order.id, Provider: "Test", Items: recItems, Splits: recSplits},
			&learn.Transaction{ID: tx.ID, Amount: tx.Amount, HasSplits: true},
			curSplits,
			eligibleCats,
			learn.Options{IncludeMultiItem: true},
		)
		if len(props) != 0 {
			t.Fatalf("unchanged round-trip produced proposals: %+v", props)
		}
		if len(skips) != 1 || skips[0].Reason != learn.SkipUnchanged {
			t.Fatalf("unchanged round-trip expected SkipUnchanged, got %+v", skips)
		}
	})
}
