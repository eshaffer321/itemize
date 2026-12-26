package learn

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var cats = []Category{{ID: "groc", Name: "Groceries"}, {ID: "pet", Name: "Pets"}, {ID: "home", Name: "Home"}}

var t0 = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func single(items ...string) Record {
	r := Record{OrderID: "o1", Provider: "walmart", ProcessedAt: t0, CategoryID: "groc", CategoryName: "Groceries"}
	for _, i := range items {
		r.Items = append(r.Items, RecordItem{Name: i})
	}
	return r
}

func reasons(s []Skip) []SkipReason {
	out := []SkipReason{}
	for _, x := range s {
		out = append(out, x.Reason)
	}
	return out
}

func TestDetect_SingleCategory(t *testing.T) {
	tests := []struct {
		name       string
		rec        Record
		tx         *Transaction
		splits     []CurrentSplit
		opts       Options
		wantProps  int
		wantReason []SkipReason
	}{
		{"changed single item", single("Dog Food"), &Transaction{CategoryID: "pet"}, nil, Options{}, 1, nil},
		{"deleted", single("Dog Food"), nil, nil, Options{}, 0, []SkipReason{SkipTransactionDeleted}},
		{"pending", single("Dog Food"), &Transaction{CategoryID: "pet", Pending: true}, nil, Options{}, 0, []SkipReason{SkipPending}},
		{"unchanged", single("Dog Food"), &Transaction{CategoryID: "groc"}, nil, Options{}, 0, []SkipReason{SkipUnchanged}},
		{"income category excluded", single("Dog Food"), &Transaction{CategoryID: "paycheck"}, nil, Options{}, 0, []SkipReason{SkipCategoryExcluded}},
		{"uncategorized excluded", single("Dog Food"), &Transaction{CategoryID: ""}, nil, Options{}, 0, []SkipReason{SkipCategoryExcluded}},
		{"multi item skipped by default", single("a", "b"), &Transaction{CategoryID: "pet"}, nil, Options{}, 0, []SkipReason{SkipMultiItem}},
		{"multi item opt-in", single("a", "B", "b "), &Transaction{CategoryID: "pet"}, nil, Options{IncludeMultiItem: true}, 2, nil},
		{"resplit by user", single("a"), &Transaction{CategoryID: "pet", HasSplits: true}, nil, Options{}, 0, []SkipReason{SkipAmbiguousResplit}},
		{"no baseline category", Record{OrderID: "o", Items: []RecordItem{{Name: "a"}}}, &Transaction{CategoryID: "pet"}, nil, Options{}, 0, []SkipReason{SkipNoBaseline}},
		{"no items", single(), &Transaction{CategoryID: "pet"}, nil, Options{}, 0, []SkipReason{SkipNoBaseline}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			props, skips := Detect(tc.rec, tc.tx, tc.splits, cats, tc.opts)
			assert.Len(t, props, tc.wantProps)
			if tc.wantReason == nil {
				assert.Empty(t, skips)
			} else {
				assert.Equal(t, tc.wantReason, reasons(skips))
			}
		})
	}
}

func TestDetect_SingleProposalFields(t *testing.T) {
	props, _ := Detect(single("  Dog Food "), &Transaction{CategoryID: "pet"}, nil, cats, Options{})
	require.Len(t, props, 1)
	p := props[0]
	assert.Equal(t, "dog food", p.CacheKey)
	assert.Equal(t, "Dog Food", p.ItemName)
	assert.Equal(t, "groc", p.OldCategoryID)
	assert.Equal(t, "Groceries", p.OldCategoryName)
	assert.Equal(t, "pet", p.NewCategoryID)
	assert.Equal(t, "Pets", p.NewCategoryName)
	assert.Equal(t, "o1", p.OrderID)
	assert.Equal(t, "walmart", p.Provider)
	assert.Equal(t, t0, p.ProcessedAt)
}

func splitRec() Record {
	return Record{
		OrderID: "o2", Provider: "costco", ProcessedAt: t0,
		Splits: []RecordSplit{
			{CategoryID: "groc", Amount: -10.00, Notes: "Groceries:\n- Apples $4.00\n- Milk (x2) $6.00"},
			{CategoryID: "home", Amount: -5.50, Notes: "Home:\n- Sponge $5.00"},
		},
	}
}

func curSplits() []CurrentSplit {
	return []CurrentSplit{
		{CategoryID: "groc", Amount: -10.00, Notes: "Groceries:\n- Apples $4.00\n- Milk (x2) $6.00"},
		{CategoryID: "home", Amount: -5.50, Notes: "Home:\n- Sponge $5.00"},
	}
}

func TestDetect_Split(t *testing.T) {
	multi := Options{IncludeMultiItem: true}

	t.Run("unique single-item split changed", func(t *testing.T) {
		cur := curSplits()
		cur[1].CategoryID = "pet"
		props, skips := Detect(splitRec(), &Transaction{HasSplits: true}, cur, cats, Options{})
		require.Len(t, props, 1)
		assert.Empty(t, skips)
		assert.Equal(t, "sponge", props[0].CacheKey)
		assert.Equal(t, "Home", props[0].OldCategoryName) // looked up; recorded name empty
		assert.Equal(t, "pet", props[0].NewCategoryID)
	})
	t.Run("multi-item split skipped by default", func(t *testing.T) {
		cur := curSplits()
		cur[0].CategoryID = "pet"
		props, skips := Detect(splitRec(), &Transaction{HasSplits: true}, cur, cats, Options{})
		assert.Empty(t, props)
		assert.Equal(t, []SkipReason{SkipMultiItem}, reasons(skips))
	})
	t.Run("multi-item split opt-in", func(t *testing.T) {
		cur := curSplits()
		cur[0].CategoryID = "pet"
		props, _ := Detect(splitRec(), &Transaction{HasSplits: true}, cur, cats, multi)
		assert.Len(t, props, 2)
	})
	t.Run("order of current splits irrelevant", func(t *testing.T) {
		cur := curSplits()
		cur[0], cur[1] = cur[1], cur[0]
		cur[0].CategoryID = "pet"
		props, _ := Detect(splitRec(), &Transaction{HasSplits: true}, cur, cats, Options{})
		require.Len(t, props, 1)
		assert.Equal(t, "sponge", props[0].CacheKey)
	})
	t.Run("amount within tolerance and refund sign", func(t *testing.T) {
		cur := curSplits()
		cur[1].CategoryID = "pet"
		cur[0].Amount, cur[1].Amount = 10.005, 5.49 // positive: refund; within 0.01
		props, _ := Detect(splitRec(), &Transaction{HasSplits: true}, cur, cats, Options{})
		assert.Len(t, props, 1)
	})
	t.Run("one-cent IEEE-754 float precision boundary in split matching", func(t *testing.T) {
		// math.Abs(103.27-103.28) == 0.010000000000005116 > 0.01 in float64.
		rec := Record{
			OrderID: "o-ieee754", Provider: "amazon", ProcessedAt: t0,
			Splits: []RecordSplit{
				{CategoryID: "groc", Amount: -10.00, Notes: "Groceries:\n- Apples $10.00"},
				{CategoryID: "home", Amount: -103.27, Notes: "Home:\n- Vacuum $103.27"},
			},
		}

		// $0.01 above recorded amount should still match and propose the category change.
		curOver1c := []CurrentSplit{
			{CategoryID: "groc", Amount: -10.00, Notes: "Groceries:\n- Apples $10.00"},
			{CategoryID: "pet", Amount: -103.28, Notes: "Home:\n- Vacuum $103.27"},
		}
		props, skips := Detect(rec, &Transaction{HasSplits: true}, curOver1c, cats, Options{})
		assert.Empty(t, skips)
		require.Len(t, props, 1)
		assert.Equal(t, "vacuum", props[0].CacheKey)
		assert.Equal(t, "pet", props[0].NewCategoryID)

		// $0.01 below recorded amount (103.28 recorded vs 103.27 current) also matches.
		recHigher := rec
		recHigher.Splits = []RecordSplit{
			rec.Splits[0],
			{CategoryID: "home", Amount: -103.28, Notes: "Home:\n- Vacuum $103.27"},
		}
		curUnder1c := []CurrentSplit{
			{CategoryID: "groc", Amount: -10.00, Notes: "Groceries:\n- Apples $10.00"},
			{CategoryID: "pet", Amount: -103.27, Notes: "Home:\n- Vacuum $103.27"},
		}
		props, skips = Detect(recHigher, &Transaction{HasSplits: true}, curUnder1c, cats, Options{})
		assert.Empty(t, skips)
		require.Len(t, props, 1)
		assert.Equal(t, "vacuum", props[0].CacheKey)
		assert.Equal(t, "pet", props[0].NewCategoryID)

		// $0.02 off must still be rejected as ambiguous_resplit.
		curOver2c := []CurrentSplit{
			{CategoryID: "groc", Amount: -10.00, Notes: "Groceries:\n- Apples $10.00"},
			{CategoryID: "pet", Amount: -103.29, Notes: "Home:\n- Vacuum $103.27"},
		}
		props, skips = Detect(rec, &Transaction{HasSplits: true}, curOver2c, cats, Options{})
		assert.Empty(t, props)
		assert.Equal(t, []SkipReason{SkipAmbiguousResplit}, reasons(skips))
	})
	t.Run("unchanged", func(t *testing.T) {
		props, skips := Detect(splitRec(), &Transaction{HasSplits: true}, curSplits(), cats, Options{})
		assert.Empty(t, props)
		assert.Equal(t, []SkipReason{SkipUnchanged}, reasons(skips))
	})
	t.Run("count differs", func(t *testing.T) {
		props, skips := Detect(splitRec(), &Transaction{HasSplits: true}, curSplits()[:1], cats, Options{})
		assert.Empty(t, props)
		assert.Equal(t, []SkipReason{SkipAmbiguousResplit}, reasons(skips))
	})
	t.Run("more splits than recorded", func(t *testing.T) {
		cur := append(curSplits(), CurrentSplit{CategoryID: "pet", Amount: -2.00, Notes: "Pets:\n- Toy $2.00"})
		// Mutate a matched split's category so removing len(current) != len(rec.Splits)
		// would emit a bogus proposal instead of returning SkipUnchanged.
		cur[1].CategoryID = "pet"
		props, skips := Detect(splitRec(), &Transaction{HasSplits: true}, cur, cats, Options{})
		assert.Empty(t, props)
		assert.Equal(t, []SkipReason{SkipAmbiguousResplit}, reasons(skips))
	})
	t.Run("collapsed to unsplit", func(t *testing.T) {
		_, skips := Detect(splitRec(), &Transaction{HasSplits: false, CategoryID: "pet"}, nil, cats, Options{})
		assert.Equal(t, []SkipReason{SkipAmbiguousResplit}, reasons(skips))
	})
	t.Run("amount edited so unmatched", func(t *testing.T) {
		cur := curSplits()
		cur[1].Amount = -7
		cur[1].CategoryID = "pet"
		props, skips := Detect(splitRec(), &Transaction{HasSplits: true}, cur, cats, Options{})
		assert.Empty(t, props)
		assert.Equal(t, []SkipReason{SkipAmbiguousResplit}, reasons(skips))
	})
	t.Run("notes cleared so unmatched", func(t *testing.T) {
		cur := curSplits()
		cur[1].Notes = ""
		cur[1].CategoryID = "pet"
		_, skips := Detect(splitRec(), &Transaction{HasSplits: true}, cur, cats, Options{})
		assert.Equal(t, []SkipReason{SkipAmbiguousResplit}, reasons(skips))
	})
	t.Run("tie: identical amounts and items", func(t *testing.T) {
		rec := Record{OrderID: "o3", Splits: []RecordSplit{
			{CategoryID: "groc", Amount: -5, Notes: "G:\n- Same $5.00"},
			{CategoryID: "home", Amount: -5, Notes: "H:\n- Same $5.00"},
		}}
		cur := []CurrentSplit{
			{CategoryID: "pet", Amount: -5, Notes: "G:\n- Same $5.00"},
			{CategoryID: "home", Amount: -5, Notes: "H:\n- Same $5.00"},
		}
		props, skips := Detect(rec, &Transaction{HasSplits: true}, cur, cats, Options{})
		assert.Empty(t, props)
		assert.Equal(t, []SkipReason{SkipAmbiguousResplit}, reasons(skips))
	})
	t.Run("excluded new category", func(t *testing.T) {
		cur := curSplits()
		cur[1].CategoryID = "income"
		props, skips := Detect(splitRec(), &Transaction{HasSplits: true}, cur, cats, Options{})
		assert.Empty(t, props)
		assert.Equal(t, []SkipReason{SkipCategoryExcluded}, reasons(skips))
	})
	t.Run("items header form and no items in split", func(t *testing.T) {
		rec := Record{OrderID: "o4", Splits: []RecordSplit{
			{CategoryID: "groc", Amount: -1, Notes: "Groceries: (4 items)\n- a $0.25\n- b $0.25\n- c $0.25\n- d $0.25"},
			{CategoryID: "home", Amount: -2, Notes: "no parsable lines"},
		}}
		cur := []CurrentSplit{
			{CategoryID: "groc", Amount: -1, Notes: "Groceries: (4 items)\n- a $0.25\n- b $0.25\n- c $0.25\n- d $0.25"},
			{CategoryID: "pet", Amount: -2, Notes: "no parsable lines"},
		}
		_, skips := Detect(rec, &Transaction{HasSplits: true}, cur, cats, Options{})
		// notes without items can't be matched confidently
		assert.Equal(t, []SkipReason{SkipAmbiguousResplit}, reasons(skips))
	})
	t.Run("pending and deleted short-circuit", func(t *testing.T) {
		_, s := Detect(splitRec(), &Transaction{Pending: true}, nil, cats, Options{})
		assert.Equal(t, []SkipReason{SkipPending}, reasons(s))
		_, s = Detect(splitRec(), nil, nil, cats, Options{})
		assert.Equal(t, []SkipReason{SkipTransactionDeleted}, reasons(s))
	})
	t.Run("4-item header split learns when IncludeMultiItem enabled", func(t *testing.T) {
		notes4 := "Groceries: (4 items)\n- Milk $2.00\n- Bread, Wheat $3.00\n- $5 Gift Bag $5.00\n- Eggs $4.00"
		rec := Record{OrderID: "o5", Provider: "costco", Splits: []RecordSplit{
			{CategoryID: "groc", Amount: -14, Notes: notes4},
			{CategoryID: "home", Amount: -6, Notes: "Home:\n- Sponge $6.00"},
		}}
		cur := []CurrentSplit{
			{CategoryID: "pet", Amount: -14, Notes: notes4},
			{CategoryID: "home", Amount: -6, Notes: "Home:\n- Sponge $6.00"},
		}
		props, skips := Detect(rec, &Transaction{HasSplits: true}, cur, cats, Options{IncludeMultiItem: true})
		assert.Empty(t, skips)
		require.Len(t, props, 4)
		assert.Equal(t, []string{"milk", "bread, wheat", "$5 gift bag", "eggs"}, []string{
			props[0].CacheKey, props[1].CacheKey, props[2].CacheKey, props[3].CacheKey,
		})
	})
	t.Run("preserves product names ending in (x12) via recorded items and authoritative Split.Items", func(t *testing.T) {
		// Legacy record without Split.Items reconciles against rec.Items.
		legacy := Record{
			OrderID:  "o6",
			Provider: "walmart",
			Items:    []RecordItem{{Name: "AA Batteries (x12)"}, {Name: "Milk"}},
			Splits: []RecordSplit{
				{CategoryID: "groc", Amount: -3, Notes: "Groceries:\n- Milk (x2) $3.00"},
				{CategoryID: "home", Amount: -10, Notes: "Home:\n- AA Batteries (x12) $10.00"},
			},
		}
		cur := []CurrentSplit{
			{CategoryID: "groc", Amount: -3, Notes: "Groceries:\n- Milk (x2) $3.00"},
			{CategoryID: "pet", Amount: -10, Notes: "Home:\n- AA Batteries (x12) $10.00"},
		}
		props, skips := Detect(legacy, &Transaction{HasSplits: true}, cur, cats, Options{})
		assert.Empty(t, skips)
		require.Len(t, props, 1)
		assert.Equal(t, "aa batteries (x12)", props[0].CacheKey)
		assert.Equal(t, "AA Batteries (x12)", props[0].ItemName)

		// Authoritative Split.Items takes precedence directly.
		legacy.Splits[1].Items = []RecordItem{{Name: "Energizer AA (x24)"}}
		props, skips = Detect(legacy, &Transaction{HasSplits: true}, cur, cats, Options{})
		assert.Empty(t, skips)
		require.Len(t, props, 1)
		assert.Equal(t, "energizer aa (x24)", props[0].CacheKey)
	})
	t.Run("ignores appended retailer order URL and receipt reference footers", func(t *testing.T) {
		grocNotes := "Groceries:\n- Milk $3.00\n\nhttps://www.amazon.com/gp/css/order-details?orderID=112-1234567-8901234"
		homeNotes := "Home:\n- Sponge $10.00\n\nhttps://www.amazon.com/gp/css/order-details?orderID=112-1234567-8901234"

		// Legacy Notes-only fallback (empty RecordSplit.Items)
		legacySplit := Record{
			OrderID:  "112-1234567-8901234",
			Provider: "amazon",
			Items:    []RecordItem{{Name: "Milk"}, {Name: "Sponge"}},
			Splits: []RecordSplit{
				{CategoryID: "groc", Amount: -3, Notes: grocNotes},
				{CategoryID: "home", Amount: -10, Notes: homeNotes},
			},
		}
		cur := []CurrentSplit{
			{CategoryID: "groc", Amount: -3, Notes: grocNotes},
			{CategoryID: "pet", Amount: -10, Notes: homeNotes},
		}
		props, skips := Detect(legacySplit, &Transaction{HasSplits: true}, cur, cats, Options{})
		assert.Empty(t, skips)
		require.Len(t, props, 1)
		assert.Equal(t, "sponge", props[0].CacheKey)
		assert.Equal(t, "pet", props[0].NewCategoryID)

		// Authoritative Split.Items with Target URL / Costco Receipt footer
		targetNotes1 := "Groceries:\n- Milk $3.00\n\nhttps://www.target.com/orders/912002800000001"
		targetNotes2 := "Home:\n- Sponge $10.00\n\nReceipt #21134300800682611201015"
		withItems := Record{
			OrderID:  "912002800000001-2",
			Provider: "target",
			Splits: []RecordSplit{
				{CategoryID: "groc", Amount: -3, Notes: targetNotes1, Items: []RecordItem{{Name: "Milk"}}},
				{CategoryID: "home", Amount: -10, Notes: targetNotes2, Items: []RecordItem{{Name: "Sponge"}}},
			},
		}
		curWithItems := []CurrentSplit{
			{CategoryID: "groc", Amount: -3, Notes: targetNotes1},
			{CategoryID: "pet", Amount: -10, Notes: targetNotes2},
		}
		props, skips = Detect(withItems, &Transaction{HasSplits: true}, curWithItems, cats, Options{})
		assert.Empty(t, skips)
		require.Len(t, props, 1)
		assert.Equal(t, "sponge", props[0].CacheKey)

		// Single-category round-trip with order link footer
		singleRec := Record{
			OrderID:      "o-single-link",
			Provider:     "walmart",
			CategoryID:   "groc",
			CategoryName: "Groceries",
			Items:        []RecordItem{{Name: "Milk"}},
		}
		props, skips = Detect(singleRec, &Transaction{CategoryID: "pet"}, nil, cats, Options{})
		assert.Empty(t, skips)
		require.Len(t, props, 1)
		assert.Equal(t, "milk", props[0].CacheKey)
	})
}

func TestNormalizeKey(t *testing.T) {
	assert.Equal(t, "dog food", NormalizeKey("  Dog FOOD "))
}
