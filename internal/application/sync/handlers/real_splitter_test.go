package handlers

import (
	"context"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/matcher"
	"github.com/eshaffer321/itemize/internal/domain/splitter"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests drive each purchase handler with the real *splitter.Splitter,
// the split path production takes. They name no splitter fake, so they pin
// handler output across changes to the CategorySplitter interface.

const realSplitRef = "https://example.test/orders/O1"

var realSplitCategories = []categorizer.Category{
	{ID: "groc", Name: "Groceries"},
	{ID: "elec", Name: "Electronics"},
	{ID: "home", Name: "Home"},
}

var realSplitCategoryNames = map[string]string{"groc": "Groceries", "elec": "Electronics", "home": "Home"}

type realSplitLine struct {
	name       string
	price      float64
	categoryID string // "" leaves the item unassigned
}

type realSplitWant struct {
	amount     float64
	categoryID string
	notes      string
}

type simpleOrderWithRef struct {
	simpleTestOrder
	ref string
}

func (o *simpleOrderWithRef) GetOrderReference() string { return o.ref }

var realSplitHandlers = []string{"simple", "walmart", "amazon"}

// runWithRealSplitter processes a one-charge order of the given handler kind
// against a single matching transaction and returns the result and Monarch writes.
func runWithRealSplitter(t *testing.T, kind string, spl *splitter.Splitter, lines []realSplitLine, tax float64) (*ProcessResult, *rvMonarch) {
	t.Helper()
	subtotal := 0.0
	for _, l := range lines {
		subtotal += l.price
	}
	return runWithRealSplitterTotal(t, kind, spl, lines, subtotal, tax, subtotal+tax)
}

func runWithRealSplitterTotal(t *testing.T, kind string, spl *splitter.Splitter, lines []realSplitLine, subtotal, tax, total float64) (*ProcessResult, *rvMonarch) {
	t.Helper()
	cats := make([]categorizer.ItemCategorization, len(lines))
	for i, l := range lines {
		name := realSplitCategoryNames[l.categoryID]
		if l.categoryID == "" {
			name = "Gizmos" // a name the categorizer could not map to a Monarch category
		}
		cats[i] = categorizer.ItemCategorization{ItemName: l.name, CategoryID: l.categoryID, CategoryName: name, Confidence: 1.0, Source: categorizer.SourceCache}
	}
	date := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	txns := []*monarch.Transaction{{ID: "t1", Amount: -total, Date: monarch.Date{Time: date}}}
	mon := &rvMonarch{}
	m := matcher.NewMatcher(matcher.Config{AmountTolerance: 0.01, DateTolerance: 5})
	if spl == nil {
		spl = splitter.NewSplitter(&rvCategorizer{cats: cats})
	}

	var res *ProcessResult
	var err error
	switch kind {
	case "simple":
		items := make([]providers.OrderItem, len(lines))
		for i, l := range lines {
			items[i] = &simpleTestItem{name: l.name, price: l.price, quantity: 1}
		}
		order := &simpleOrderWithRef{simpleTestOrder: simpleTestOrder{id: "O1", date: date, total: total, subtotal: subtotal, tax: tax, items: items, providerName: "Costco"}, ref: realSplitRef}
		res, err = NewSimpleHandler(m, spl, mon, nil).ProcessOrder(context.Background(), order, txns, map[string]bool{}, realSplitCategories, nil, false)
	case "walmart":
		items := make([]providers.OrderItem, len(lines))
		for i, l := range lines {
			items[i] = &walmartTestItem{name: l.name, price: l.price, quantity: 1}
		}
		order := &walmartOrderWithRef{walmartTestOrder: walmartTestOrder{id: "O1", date: date, total: total, subtotal: subtotal, tax: tax, items: items, charges: []float64{total}}, ref: realSplitRef}
		res, err = NewWalmartHandler(m, &rvConsolidator{}, spl, mon, nil).ProcessOrder(context.Background(), order, txns, map[string]bool{}, realSplitCategories, nil, false)
	case "amazon":
		items := make([]providers.OrderItem, len(lines))
		for i, l := range lines {
			items[i] = &mockItem{name: l.name, price: l.price}
		}
		order := &amazonOrderWithRef{mockAmazonOrder: mockAmazonOrder{id: "O1", date: date, total: total, subtotal: subtotal, tax: tax, items: items, bankCharges: []float64{total}, chargeDates: []time.Time{date}}, ref: realSplitRef}
		res, err = NewAmazonHandler(m, &rvConsolidator{}, spl, mon, nil).ProcessOrder(context.Background(), order, txns, map[string]bool{}, realSplitCategories, nil, false)
	default:
		t.Fatalf("unknown handler kind %q", kind)
	}
	require.NoError(t, err)
	require.NotNil(t, res)
	require.True(t, res.Processed, "skip reason: %s", res.SkipReason)
	return res, mon
}

func realSplitTuples(splits []*monarch.TransactionSplit) []realSplitWant {
	out := make([]realSplitWant, len(splits))
	for i, s := range splits {
		out[i] = realSplitWant{amount: s.Amount, categoryID: s.CategoryID, notes: s.Notes}
	}
	return out
}

// assertSingleCategoryWrite checks a notes-only or single-category update:
// no splits, and one UpdateTransaction carrying the notes, category and review flag.
func assertSingleCategoryWrite(t *testing.T, res *ProcessResult, mon *rvMonarch, categoryID, categoryName, notes string, needsReview bool) {
	t.Helper()
	assert.Nil(t, res.Splits)
	assert.Equal(t, categoryID, res.CategoryID)
	assert.Equal(t, categoryName, res.CategoryName)
	assert.Equal(t, notes, res.MonarchNotes)

	assert.Empty(t, mon.updateSplits)
	assert.Equal(t, []string{"t1"}, mon.updateTxn)
	require.NotNil(t, mon.lastParams)
	require.NotNil(t, mon.lastParams.Notes)
	assert.Equal(t, notes, *mon.lastParams.Notes)
	if categoryID == "" {
		assert.Nil(t, mon.lastParams.CategoryID)
	} else {
		require.NotNil(t, mon.lastParams.CategoryID)
		assert.Equal(t, categoryID, *mon.lastParams.CategoryID)
	}
	require.NotNil(t, mon.lastParams.NeedsReview)
	assert.Equal(t, needsReview, *mon.lastParams.NeedsReview)
}

// assertSplitWrite checks a multi-category split: the splits on the result and
// on the Monarch write, then a parent update that only sets the review flag.
func assertSplitWrite(t *testing.T, res *ProcessResult, mon *rvMonarch, want []realSplitWant) {
	t.Helper()
	assert.Equal(t, want, realSplitTuples(res.Splits))
	assert.Empty(t, res.CategoryID)
	assert.Empty(t, res.CategoryName)
	assert.Empty(t, res.MonarchNotes)

	assert.Equal(t, []string{"t1"}, mon.updateSplits)
	assert.Equal(t, want, realSplitTuples(mon.lastSplits))
	assert.Equal(t, []string{"t1"}, mon.updateTxn)
	require.NotNil(t, mon.lastParams)
	assert.Nil(t, mon.lastParams.Notes)
	assert.Nil(t, mon.lastParams.CategoryID)
	require.NotNil(t, mon.lastParams.NeedsReview)
	assert.False(t, *mon.lastParams.NeedsReview)
}

func TestRealSplitter_SingleCategory(t *testing.T) {
	lines := []realSplitLine{{"Milk", 40, "groc"}, {"Bread", 60, "groc"}}
	// Amazon allocates the $10 tax across items (110/100), so its notes show allocated prices.
	want := map[string]string{
		"simple":  "Groceries:\n- Milk $40.00\n- Bread $60.00\n\n" + realSplitRef,
		"walmart": "Groceries:\n- Milk $40.00\n- Bread $60.00\n\n" + realSplitRef,
		"amazon":  "Groceries:\n- Milk $44.00\n- Bread $66.00\n\n" + realSplitRef,
	}
	for _, kind := range realSplitHandlers {
		t.Run(kind, func(t *testing.T) {
			res, mon := runWithRealSplitter(t, kind, nil, lines, 10)
			assertSingleCategoryWrite(t, res, mon, "groc", "Groceries", want[kind], false)
		})
	}
}

func TestRealSplitter_MultiCategory_ProportionalTaxAndRounding(t *testing.T) {
	// Groceries holds $40 of the $60 subtotal, so it carries 2/3 of the $1 tax:
	// 40.67 + 10.17 + 10.17 = 61.01, and the extra cent comes off the largest split.
	lines := []realSplitLine{{"Milk", 10, "groc"}, {"Charger", 10, "elec"}, {"Lamp", 10, "home"}, {"Steak", 30, "groc"}}
	simpleWant := []realSplitWant{
		{-40.66, "groc", "Groceries:\n- Milk $10.00\n- Steak $30.00\n\n" + realSplitRef},
		{-10.17, "elec", "Electronics:\n- Charger $10.00\n\n" + realSplitRef},
		{-10.17, "home", "Home:\n- Lamp $10.00\n\n" + realSplitRef},
	}
	// Amazon folds tax and the rounding cent into item allocation (Steak 30.50 -> 30.49)
	// before splitting, so the split amounts match and the notes show allocated prices.
	amazonWant := []realSplitWant{
		{-40.66, "groc", "Groceries:\n- Milk $10.17\n- Steak $30.49\n\n" + realSplitRef},
		{-10.17, "elec", "Electronics:\n- Charger $10.17\n\n" + realSplitRef},
		{-10.17, "home", "Home:\n- Lamp $10.17\n\n" + realSplitRef},
	}
	want := map[string][]realSplitWant{"simple": simpleWant, "walmart": simpleWant, "amazon": amazonWant}
	for _, kind := range realSplitHandlers {
		t.Run(kind, func(t *testing.T) {
			res, mon := runWithRealSplitter(t, kind, nil, lines, 1)
			assertSplitWrite(t, res, mon, want[kind])
		})
	}
}

func TestRealSplitter_AllUnassigned_NotesOnlyNeedsReview(t *testing.T) {
	lines := []realSplitLine{{"Widget", 15, ""}, {"Gadget", 25, ""}}
	want := map[string]string{
		"simple":  "Unassigned:\n- Widget $15.00\n- Gadget $25.00\n\n" + realSplitRef,
		"walmart": "Unassigned:\n- Widget $15.00\n- Gadget $25.00\n\n" + realSplitRef,
		"amazon":  "Unassigned:\n- Widget $15.75\n- Gadget $26.25\n\n" + realSplitRef,
	}
	for _, kind := range realSplitHandlers {
		t.Run(kind, func(t *testing.T) {
			res, mon := runWithRealSplitter(t, kind, nil, lines, 2)
			// CategoryName comes from the notes header, not the categorizer's unmapped name.
			assertSingleCategoryWrite(t, res, mon, "", "Unassigned", want[kind], true)
		})
	}
}

func TestRealSplitter_MixedMappedAndUnassigned_NotesOnlyNeedsReview(t *testing.T) {
	lines := []realSplitLine{{"Milk", 15, "groc"}, {"Widget", 25, ""}}
	want := map[string]string{
		"simple":  "Groceries:\n- Milk $15.00\n\nUnassigned:\n- Widget $25.00\n\n" + realSplitRef,
		"walmart": "Groceries:\n- Milk $15.00\n\nUnassigned:\n- Widget $25.00\n\n" + realSplitRef,
		"amazon":  "Groceries:\n- Milk $15.75\n\nUnassigned:\n- Widget $26.25\n\n" + realSplitRef,
	}
	for _, kind := range realSplitHandlers {
		t.Run(kind, func(t *testing.T) {
			res, mon := runWithRealSplitter(t, kind, nil, lines, 2)
			// No split is written with an empty CategoryID, and multi-section notes
			// must not mislabel the whole order with the first section's category.
			assertSingleCategoryWrite(t, res, mon, "", "", want[kind], true)
		})
	}
}

func TestRealSplitter_UnpricedMultiCategory_NotesOnlyNeedsReview(t *testing.T) {
	lines := []realSplitLine{{"Kirkland Coffee", 0, "groc"}, {"Wi-Fi Router", 0, "elec"}}
	wantNotes := "Groceries:\n- Kirkland Coffee\n\nElectronics:\n- Wi-Fi Router\n\n" + realSplitRef
	for _, kind := range realSplitHandlers {
		t.Run(kind, func(t *testing.T) {
			res, mon := runWithRealSplitterTotal(t, kind, nil, lines, 0, 0, 125.00)
			assertSingleCategoryWrite(t, res, mon, "", "", wantNotes, true)
		})
	}
}

func TestRealSplitter_IncludeOrderLinksFalse_OmitsFooter(t *testing.T) {
	newSplitter := func(lines []realSplitLine) *splitter.Splitter {
		cats := make([]categorizer.ItemCategorization, len(lines))
		for i, l := range lines {
			cats[i] = categorizer.ItemCategorization{ItemName: l.name, CategoryID: l.categoryID, CategoryName: realSplitCategoryNames[l.categoryID], Confidence: 1.0, Source: categorizer.SourceCache}
		}
		spl := splitter.NewSplitter(&rvCategorizer{cats: cats})
		spl.SetIncludeOrderLinks(false)
		return spl
	}

	for _, kind := range realSplitHandlers {
		t.Run(kind+"/single", func(t *testing.T) {
			lines := []realSplitLine{{"Milk", 40, "groc"}, {"Bread", 60, "groc"}}
			res, mon := runWithRealSplitter(t, kind, newSplitter(lines), lines, 0)
			assertSingleCategoryWrite(t, res, mon, "groc", "Groceries", "Groceries:\n- Milk $40.00\n- Bread $60.00", false)
		})
		t.Run(kind+"/multi", func(t *testing.T) {
			lines := []realSplitLine{{"Milk", 40, "groc"}, {"Charger", 60, "elec"}}
			res, mon := runWithRealSplitter(t, kind, newSplitter(lines), lines, 0)
			assertSplitWrite(t, res, mon, []realSplitWant{
				{-40, "groc", "Groceries:\n- Milk $40.00"},
				{-60, "elec", "Electronics:\n- Charger $60.00"},
			})
		})
	}
}
