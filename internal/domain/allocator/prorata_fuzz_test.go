package allocator

import (
	"math"
	"testing"
)

// FuzzAllocate checks numerical safety, non-negativity, TotalAllocated
// consistency, and exact cent conservation below main's 20-item / $0.10 cutoff.
func FuzzAllocate(f *testing.F) {
	// Seeds: [orderTotalCents (uint32), packed item prices (uint16 cents pairs, LE)]
	f.Add(uint32(1000), []byte{0xe8, 0x03, 0xe8, 0x03, 0xe8, 0x03}) // 3 x $10.00 -> $10.00
	f.Add(uint32(2000), []byte{0xe8, 0x03, 0xa0, 0x0f, 0xe8, 0x03}) // $10, $40, $10 -> $20
	f.Add(uint32(0), []byte{0x00, 0x00, 0x00, 0x00})                // all free items -> $0
	f.Add(uint32(1909), makeUniformCentBytes(19, 100))              // 19 x $1.00 -> $19.09 (+$0.09 drift)
	f.Add(uint32(2110), makeUniformCentBytes(21, 100))              // 21 x $1.00 -> $21.10 ($0.10 cutoff)
	f.Add(uint32(10), makeUniformCentBytes(19, 1))                  // 19 x $0.01 -> $0.10 (negative-adjustment boundary)
	f.Add(uint32(10327), []byte{0xcf, 0x07, 0xf8, 0x04, 0xa3, 0x06, 0x1f, 0x03, 0x89, 0x02, 0x8b, 0x0a, 0x49, 0x06})
	f.Add(uint32(500), []byte{}) // empty items error path

	f.Fuzz(func(t *testing.T, orderTotalCents uint32, raw []byte) {
		const maxItems = 32
		n := len(raw) / 2
		if n > maxItems {
			n = maxItems
		}
		items := make([]Item, n)
		var listCents int64
		for i := 0; i < n; i++ {
			priceCents := int64(raw[2*i]) | int64(raw[2*i+1])<<8
			listCents += priceCents
			items[i] = Item{Name: "Item", ListPrice: float64(priceCents) / 100}
		}
		orderTotal := float64(orderTotalCents%10_000_000) / 100

		res, err := Allocate(items, orderTotal)
		if n == 0 {
			if err == nil {
				t.Fatalf("expected error for empty items")
			}
			return
		}
		if err != nil {
			t.Fatalf("unexpected error for %d valid items and total %.2f: %v", n, orderTotal, err)
		}
		if len(res.Allocations) != n {
			t.Fatalf("allocation count mismatch: got %d, want %d", len(res.Allocations), n)
		}
		if math.IsNaN(res.Multiplier) || math.IsInf(res.Multiplier, 0) {
			t.Fatalf("invalid multiplier %v", res.Multiplier)
		}
		if math.IsNaN(res.TotalAllocated) || math.IsInf(res.TotalAllocated, 0) {
			t.Fatalf("invalid total allocated %v", res.TotalAllocated)
		}

		var sumCents int64
		for i, a := range res.Allocations {
			if math.IsNaN(a.AllocatedCost) || math.IsInf(a.AllocatedCost, 0) {
				t.Fatalf("alloc[%d] invalid cost %v", i, a.AllocatedCost)
			}
			if a.AllocatedCost < 0 {
				t.Fatalf("alloc[%d] negative cost %.2f (n=%d, listCents=%d, orderTotal=%.2f)", i, a.AllocatedCost, n, listCents, orderTotal)
			}
			sumCents += int64(math.Round(a.AllocatedCost * 100))
		}

		reportedCents := int64(math.Round(res.TotalAllocated * 100))
		if sumCents != reportedCents {
			t.Fatalf("sumCents=%d != reported TotalAllocated cents=%d", sumCents, reportedCents)
		}
		// Below 20 items, per-item rounding drift is bounded by 19 * 0.5c = 9.5c < 10c,
		// so Step 4 always adjusts to match orderTotal when list prices are non-zero.
		if listCents > 0 && n < 20 {
			wantCents := int64(math.Round(orderTotal * 100))
			if sumCents != wantCents {
				t.Fatalf("sumCents=%d != orderTotal cents=%d for n=%d < 20", sumCents, wantCents, n)
			}
		}
	})
}

func makeUniformCentBytes(count int, cents uint16) []byte {
	b := make([]byte, count*2)
	for i := 0; i < count; i++ {
		b[2*i] = byte(cents)
		b[2*i+1] = byte(cents >> 8)
	}
	return b
}
