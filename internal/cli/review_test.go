package cli

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/domain/splitter"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type revOrder struct{ items []providers.OrderItem }

func (o *revOrder) GetID() string                   { return "ORD-1" }
func (o *revOrder) GetDate() time.Time              { return time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC) }
func (o *revOrder) GetTotal() float64               { return 100 }
func (o *revOrder) GetSubtotal() float64            { return 100 }
func (o *revOrder) GetTax() float64                 { return 0 }
func (o *revOrder) GetTip() float64                 { return 0 }
func (o *revOrder) GetFees() float64                { return 0 }
func (o *revOrder) GetItems() []providers.OrderItem { return o.items }
func (o *revOrder) GetProviderName() string         { return "Costco" }
func (o *revOrder) GetRawData() interface{}         { return nil }

type revItem struct {
	name  string
	price float64
}

func (i *revItem) GetName() string        { return i.name }
func (i *revItem) GetPrice() float64      { return i.price }
func (i *revItem) GetQuantity() float64   { return 1 }
func (i *revItem) GetUnitPrice() float64  { return i.price }
func (i *revItem) GetDescription() string { return "" }
func (i *revItem) GetSKU() string         { return "" }
func (i *revItem) GetCategory() string    { return "" }

var revCats = []categorizer.Category{
	{ID: "groc", Name: "Groceries", GroupName: "Food"},
	{ID: "elec", Name: "Electronics", GroupName: "Shopping"},
	{ID: "home", Name: "Home Improvement", GroupName: "Shopping"},
	{ID: "pets", Name: "Pets", GroupName: "Other"},
	{ID: "pers", Name: "Personal Care", GroupName: "Shopping"},
}

func revRequest(t *testing.T) handlers.ReviewRequest {
	t.Helper()
	order := &revOrder{items: []providers.OrderItem{
		&revItem{name: "Milk", price: 20},
		&revItem{name: "Charger", price: 30},
		&revItem{name: "Charger", price: 10},
		&revItem{name: "Shampoo", price: 40},
	}}
	cats := []categorizer.ItemCategorization{
		{ItemName: "Milk", CategoryID: "groc", CategoryName: "Groceries", Confidence: 0.9, Source: categorizer.SourceLLM},
		{ItemName: "Charger", CategoryID: "elec", CategoryName: "Electronics", Confidence: 0.4, Source: categorizer.SourceLLM},
		{ItemName: "Charger", CategoryID: "elec", CategoryName: "Electronics", Confidence: 0.4, Source: categorizer.SourceLLM},
		{ItemName: "Shampoo", CategoryID: "pers", CategoryName: "Personal Care", Confidence: 1, Source: categorizer.SourceCache},
	}
	tx := &monarch.Transaction{ID: "t", Amount: -100}
	items := []categorizer.Item{
		{Name: "Milk", Price: 20, Quantity: 1}, {Name: "Charger", Price: 30, Quantity: 1},
		{Name: "Charger", Price: 10, Quantity: 1}, {Name: "Shampoo", Price: 40, Quantity: 1},
	}
	res, err := splitter.BuildSplitResult(order, tx, items, cats)
	require.NoError(t, err)
	return handlers.ReviewRequest{Order: order, Transaction: tx, Result: res, Categories: revCats, Kind: handlers.ReviewKindOrder, TransactionCount: 1}
}

func runReview(t *testing.T, input string, rules []categorizer.Rule, mutate func(*handlers.ReviewRequest)) (handlers.ReviewDecision, string) {
	t.Helper()
	req := revRequest(t)
	if mutate != nil {
		mutate(&req)
	}
	var out bytes.Buffer
	review := NewTerminalReviewer(strings.NewReader(input), &out, rules)
	dec, err := review(context.Background(), req)
	require.NoError(t, err)
	return dec, out.String()
}

func TestTerminalReviewer_Approve(t *testing.T) {
	dec, out := runReview(t, "a\n", nil, nil)
	assert.Equal(t, handlers.ReviewApprove, dec.Action)
	assert.False(t, dec.SaveOverrides)
	assert.Nil(t, dec.Categorizations)
	assert.Contains(t, out, "Review order ORD-1")
	assert.Contains(t, out, "Groceries")
	assert.Contains(t, out, "Milk")
}

func TestTerminalReviewer_SkipQuitAndInvalid(t *testing.T) {
	dec, out := runReview(t, "x\ns\n", nil, nil)
	assert.Equal(t, handlers.ReviewSkip, dec.Action)
	assert.Contains(t, out, "Please answer")

	dec, _ = runReview(t, "q\n", nil, nil)
	assert.Equal(t, handlers.ReviewQuit, dec.Action)
}

func TestTerminalReviewer_EOFQuitsAndNeverApproves(t *testing.T) {
	dec, out := runReview(t, "", nil, nil)
	assert.Equal(t, handlers.ReviewQuit, dec.Action)
	assert.Contains(t, out, "Input closed")
}

func TestTerminalReviewer_EditBySubstring_ExpandsSameNameAndSaves(t *testing.T) {
	// edit item 2 (Charger) -> "home" (unique substring), default save, approve.
	dec, out := runReview(t, "e\n2\nhome\n\na\n", nil, nil)
	require.Equal(t, handlers.ReviewApprove, dec.Action)
	assert.True(t, dec.SaveOverrides)
	require.Len(t, dec.Categorizations, 4)
	assert.Equal(t, "home", dec.Categorizations[1].CategoryID)
	assert.Equal(t, "home", dec.Categorizations[2].CategoryID, "same-name item moves too")
	assert.Equal(t, categorizer.SourceUser, dec.Categorizations[1].Source)
	assert.Equal(t, "groc", dec.Categorizations[0].CategoryID)
	assert.Contains(t, out, "Applying to:")
	assert.Contains(t, out, "Home Improvement")
}

func TestTerminalReviewer_EditRangeAndNumberedPicklist(t *testing.T) {
	// "shop" matches 3 categories by group -> pick #1 from list (sorted by name:
	// Electronics, Home Improvement, Personal Care).
	dec, _ := runReview(t, "e\n1,4\nshop\n1\nn\na\n", nil, nil)
	require.Equal(t, handlers.ReviewApprove, dec.Action)
	assert.False(t, dec.SaveOverrides, "answered n to saving")
	assert.Equal(t, "elec", dec.Categorizations[0].CategoryID)
	assert.Equal(t, "elec", dec.Categorizations[3].CategoryID)
}

func TestTerminalReviewer_EditFuzzySubsequence(t *testing.T) {
	dec, _ := runReview(t, "e\n1\ngrcs\n\na\n", nil, nil)
	assert.Equal(t, "groc", dec.Categorizations[0].CategoryID)
	dec, _ = runReview(t, "e\n4\nelec\ny\na\n", nil, nil)
	assert.Equal(t, "elec", dec.Categorizations[3].CategoryID)
}

func TestTerminalReviewer_EditCancelPaths(t *testing.T) {
	for _, input := range []string{
		"e\n\na\n",            // blank item selection
		"e\n1\n\na\n",         // blank category
		"e\n9\na\n",           // out of range item, then approve
		"e\nabc\na\n",         // invalid selection
		"e\n1\nzzzzzz\n\na\n", // no match then cancel
	} {
		dec, _ := runReview(t, input, nil, nil)
		assert.Equal(t, handlers.ReviewApprove, dec.Action, input)
		assert.Nil(t, dec.Categorizations, "nothing edited: %q", input)
	}
}

func TestTerminalReviewer_EOFDuringEdit(t *testing.T) {
	for _, input := range []string{"e\n", "e\n1\n", "e\n1\npets\n"} {
		dec, _ := runReview(t, input, nil, nil)
		assert.Equal(t, handlers.ReviewQuit, dec.Action, input)
	}
}

func TestTerminalReviewer_PickNumberOutOfRangeThenValid(t *testing.T) {
	dec, out := runReview(t, "e\n1\nshop\n9\n2\n\na\n", nil, nil)
	assert.Contains(t, out, "Number out of range")
	assert.Equal(t, "home", dec.Categorizations[0].CategoryID)
}

func TestTerminalReviewer_ListAllCategories(t *testing.T) {
	_, out := runReview(t, "e\n1\n?\n\na\n", nil, nil)
	assert.Contains(t, out, "Personal Care")
	assert.Contains(t, out, "(Food)")
}

func TestTerminalReviewer_RuleConflictWarnsAndDefaultsToNoSave(t *testing.T) {
	rules, err := categorizer.CompileRules([]categorizer.RuleSpec{{Contains: "charger", Category: "Electronics"}})
	require.NoError(t, err)
	dec, out := runReview(t, "e\n2\nhome\n\na\n", rules, nil)
	assert.Contains(t, out, "config rule")
	assert.False(t, dec.SaveOverrides, "default is not to save when a rule shadows it")

	dec, _ = runReview(t, "e\n2\nhome\ny\na\n", rules, nil)
	assert.True(t, dec.SaveOverrides, "explicit yes still saves")
}

func TestTerminalReviewer_DryRunAndConsolidatingNotes(t *testing.T) {
	_, out := runReview(t, "s\n", nil, func(r *handlers.ReviewRequest) {
		r.DryRun = true
		r.Consolidating = true
		r.TransactionCount = 3
	})
	assert.Contains(t, out, "dry-run")
	assert.Contains(t, out, "merges 3 Monarch charges")
}

func TestTerminalReviewer_ContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	review := NewTerminalReviewer(strings.NewReader("a\n"), &bytes.Buffer{}, nil)
	dec, err := review(ctx, revRequest(t))
	assert.Error(t, err)
	assert.Equal(t, handlers.ReviewQuit, dec.Action)
}

func TestProposalSplits_SingleCategoryUsesTransactionAmount(t *testing.T) {
	req := revRequest(t)
	res := *req.Result
	res.Splits = nil
	res.CategoryID = "groc"
	for i := range res.Categorizations {
		res.Categorizations[i].CategoryID = "groc"
		res.Categorizations[i].CategoryName = "Groceries"
	}
	got, unpricedMulti := proposalSplits(&res, -100)
	assert.False(t, unpricedMulti)
	require.Len(t, got, 1)
	assert.Equal(t, -100.0, got[0].Amount)
	assert.Len(t, got[0].Items, 4)
}

func TestParseItemSelection(t *testing.T) {
	got, err := parseItemSelection("3, 1-2,2", 4)
	require.NoError(t, err)
	assert.Equal(t, []int{0, 1, 2}, got)

	got, err = parseItemSelection("  ", 4)
	require.NoError(t, err)
	assert.Nil(t, got)

	for _, bad := range []string{"0", "5", "a", "3-1", "x-2", "1-9"} {
		_, err = parseItemSelection(bad, 4)
		assert.Error(t, err, bad)
	}
}

func TestSearchCategories(t *testing.T) {
	assert.Equal(t, "Pets", searchCategories(revCats, "pets")[0].Name)
	assert.Len(t, searchCategories(revCats, "Shopping"), 3, "matches group name")
	assert.Equal(t, "Groceries", searchCategories(revCats, "grcs")[0].Name)
	assert.Empty(t, searchCategories(revCats, "qqq"))
	assert.False(t, isSubsequence("", "abc"))
}

func TestValidateReviewFlags(t *testing.T) {
	assert.NoError(t, ValidateReviewFlags(SyncFlags{}, false))
	assert.NoError(t, ValidateReviewFlags(SyncFlags{Interactive: true}, true))
	assert.NoError(t, ValidateReviewFlags(SyncFlags{Interactive: true, DryRun: true}, true))
	err := ValidateReviewFlags(SyncFlags{Interactive: true}, false)
	assert.ErrorContains(t, err, "not a TTY")
	assert.Error(t, ValidateReviewFlags(SyncFlags{ReviewLow: true}, false))
}

func TestConfigureReview(t *testing.T) {
	var opts sync.Options
	assert.False(t, ConfigureReview(&opts, SyncFlags{}, strings.NewReader(""), &bytes.Buffer{}, nil))
	assert.Nil(t, opts.Reviewer)

	assert.True(t, ConfigureReview(&opts, SyncFlags{ReviewLow: true}, strings.NewReader(""), &bytes.Buffer{}, nil))
	assert.NotNil(t, opts.Reviewer)
	assert.True(t, opts.ReviewLow)

	var opts2 sync.Options
	assert.True(t, ConfigureReview(&opts2, SyncFlags{Interactive: true}, strings.NewReader(""), &bytes.Buffer{}, nil))
	assert.False(t, opts2.ReviewLow)
}

func TestStdinIsTerminal_NotATTYInTests(t *testing.T) {
	assert.False(t, StdinIsTerminal(), "go test does not attach a terminal to stdin")
	assert.False(t, isReaderTerminal(strings.NewReader("x")))
	if f, err := os.Open("/dev/zero"); err == nil {
		defer f.Close()
		assert.False(t, isReaderTerminal(f), "non-TTY character device must not be treated as a terminal")
	}
	assert.True(t, HasVerboseFlag([]string{"-days", "7", "-verbose"}))
	assert.True(t, HasVerboseFlag([]string{"--verbose=1"}))
	assert.False(t, HasVerboseFlag([]string{"-days", "7"}))
}

func TestTerminalReviewer_MultiEditMixedSaveAnswersAndConfirmSameCategory(t *testing.T) {
	// Edit 1: item 1 (Milk, already Groceries) -> confirm Groceries with "y" (lock in as user)
	// Edit 2: item 4 (Shampoo) -> Pets with "n" (do not save)
	dec, _ := runReview(t, "e\n1\ngroc\ny\ne\n4\npets\nn\na\n", nil, nil)
	require.Equal(t, handlers.ReviewApprove, dec.Action)
	require.NotNil(t, dec.SaveByIndex)
	assert.True(t, dec.SaveByIndex[0], "item 1 answered y -> saved")
	assert.False(t, dec.SaveByIndex[3], "item 4 answered n -> not saved")
	assert.Equal(t, categorizer.SourceUser, dec.Categorizations[0].Source)
	assert.Equal(t, "pets", dec.Categorizations[3].CategoryID)

	// Reverse order (n first, then y) keeps item 1 false and item 4 true.
	dec2, _ := runReview(t, "e\n1\nhome\nn\ne\n4\npets\ny\na\n", nil, nil)
	require.NotNil(t, dec2.SaveByIndex)
	assert.False(t, dec2.SaveByIndex[0])
	assert.True(t, dec2.SaveByIndex[3])
}

func TestSearchCategories_DuplicateExactNamesAndListAll(t *testing.T) {
	dup := []categorizer.Category{
		{ID: "o1", Name: "Other", GroupName: "Food"},
		{ID: "o2", Name: "Other", GroupName: "Shopping"},
		{ID: "os", Name: "Other Shopping", GroupName: "Shopping"},
	}
	matches := searchCategories(dup, "other")
	require.Len(t, matches, 2, "duplicate exact matches must not drop into substring match")
	assert.Equal(t, []string{"o1", "o2"}, []string{matches[0].ID, matches[1].ID})

	// Generate 25 categories so "?" lists all 25 (beyond maxPickList=20) and lets us pick #25.
	var many []categorizer.Category
	for i := 0; i < 25; i++ {
		many = append(many, categorizer.Category{ID: strings.Repeat("c", 1) + string(rune('a'+i)), Name: "Cat-" + string(rune('A'+i))})
	}
	dec, out := runReview(t, "e\n1\n?\n25\ny\na\n", nil, func(r *handlers.ReviewRequest) {
		r.Categories = many
	})
	assert.Contains(t, out, "25. Cat-Y")
	assert.Equal(t, "cy", dec.Categorizations[0].CategoryID)
}

func TestTerminalReviewer_UnassignedBlockedUntilEditedAndPreviewSplitsProportional(t *testing.T) {
	t.Run("proposalSplits labels empty CategoryID as (unassigned) and computes proportional totals when Splits is nil", func(t *testing.T) {
		order := &revOrder{items: []providers.OrderItem{
			&revItem{name: "Milk", price: 25},
			&revItem{name: "Mystery", price: 75},
		}}
		cats := []categorizer.ItemCategorization{
			{ItemName: "Milk", CategoryID: "groc", CategoryName: "Groceries", Confidence: 1.0, Source: categorizer.SourceRule},
			{ItemName: "Mystery", CategoryID: "", CategoryName: "", Confidence: 0.0, Source: categorizer.SourceNone, NeedsReview: true},
		}
		res := &splitter.SplitResult{
			Splits:          nil, // Mixed mapped + unassigned does not emit Monarch splits
			CategoryID:      "",
			CategoryName:    "",
			Items:           []categorizer.Item{{Name: "Milk", Price: 25, Quantity: 1}, {Name: "Mystery", Price: 75, Quantity: 1}},
			Categorizations: cats,
		}
		_ = order
		got, unpricedMulti := proposalSplits(res, -100)
		assert.False(t, unpricedMulti)
		require.Len(t, got, 2)
		assert.Equal(t, "Groceries", got[0].CategoryName)
		assert.InDelta(t, -25.0, got[0].Amount, 0.01)
		assert.Equal(t, "(unassigned)", got[1].CategoryName)
		assert.InDelta(t, -75.0, got[1].Amount, 0.01)
	})

	t.Run("approve is blocked while any item is unassigned and succeeds after edit", func(t *testing.T) {
		order := &revOrder{items: []providers.OrderItem{
			&revItem{name: "Milk", price: 20},
			&revItem{name: "Mystery", price: 80},
		}}
		tx := &monarch.Transaction{ID: "t", Amount: -100}
		items := []categorizer.Item{
			{Name: "Milk", Price: 20, Quantity: 1},
			{Name: "Mystery", Price: 80, Quantity: 1},
		}
		cats := []categorizer.ItemCategorization{
			{ItemName: "Milk", CategoryID: "groc", CategoryName: "Groceries", Confidence: 1.0, Source: categorizer.SourceRule},
			{ItemName: "Mystery", CategoryID: "", CategoryName: "", Confidence: 0.0, Source: categorizer.SourceNone, NeedsReview: true},
		}
		res := &splitter.SplitResult{Items: items, Categorizations: cats}
		req := handlers.ReviewRequest{Order: order, Transaction: tx, Result: res, Categories: revCats, Kind: handlers.ReviewKindOrder, TransactionCount: 1}

		// Try approve first -> blocked; then edit item 2 -> pets -> save -> approve.
		var out bytes.Buffer
		review := NewTerminalReviewer(strings.NewReader("a\ne\n2\npets\ny\na\n"), &out, nil)
		dec, err := review(context.Background(), req)
		require.NoError(t, err)
		assert.Equal(t, handlers.ReviewApprove, dec.Action)
		assert.Contains(t, out.String(), "Cannot approve with unassigned items")
		assert.Contains(t, out.String(), "-> (unassigned)")
		require.Len(t, dec.Categorizations, 2)
		assert.Equal(t, "pets", dec.Categorizations[1].CategoryID)
		assert.False(t, dec.Categorizations[1].NeedsReview)
		assert.Empty(t, dec.Categorizations[1].CacheSource)
	})

	t.Run("proposalSplits preserves CacheSource and NeedsReview and balances rounding remainder on largest group", func(t *testing.T) {
		res := &splitter.SplitResult{
			Items: []categorizer.Item{
				{Name: "A", Price: 10, Quantity: 1},
				{Name: "B", Price: 20, Quantity: 1},
				{Name: "C", Price: 10, Quantity: 1},
			},
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "A", CategoryID: "groc", CategoryName: "Groceries", Confidence: 0.52, Source: categorizer.SourceCache, CacheSource: categorizer.SourceLLM, NeedsReview: true},
				{ItemName: "B", CategoryID: "pets", CategoryName: "Pets", Confidence: 1.0, Source: categorizer.SourceRule},
				{ItemName: "C", CategoryID: "", CategoryName: "", Confidence: 0.0, Source: categorizer.SourceNone, NeedsReview: true},
			},
		}
		// 10/40 * -10 = -2.50, 20/40 * -10 = -5.00, 10/40 * -10 = -2.50; test odd total -10.01:
		// 10/40 * 10.01 = 2.5025 -> -2.50, 20/40 * 10.01 = 5.005 -> -5.01, 10/40 * 10.01 = 2.5025 -> -2.50; sum = -10.01
		// Use -10.02: 2.505 -> -2.51, 5.01, 2.505 -> -2.51 => -10.03 -> diff +0.01 balanced onto largest (-5.01 -> -5.00).
		got, unpricedMulti := proposalSplits(res, -10.02)
		assert.False(t, unpricedMulti)
		require.Len(t, got, 3)
		assert.Equal(t, categorizer.SourceLLM, got[0].Items[0].CacheSource)
		assert.True(t, got[0].Items[0].NeedsReview)
		assert.Equal(t, "(unassigned)", got[2].CategoryName)
		assert.True(t, got[2].Items[0].NeedsReview)
		total := got[0].Amount + got[1].Amount + got[2].Amount
		assert.InDelta(t, -10.02, total, 0.0001)
	})

	t.Run("render passes ReviewThreshold into renderSplits", func(t *testing.T) {
		_, out := runReview(t, "s\n", nil, func(r *handlers.ReviewRequest) {
			r.ReviewThreshold = 0.46
			r.Result.Categorizations[1].Confidence = 0.60
			r.Result.Categorizations[2].Confidence = 0.60
		})
		// At threshold 0.46, 0.60 is NOT flagged for review
		assert.NotContains(t, out, "review · 60%")
		assert.NotContains(t, out, "?0.60")
	})

	t.Run("proposalSplits distributes small cent remainders without reversing sign", func(t *testing.T) {
		res := &splitter.SplitResult{
			Items: []categorizer.Item{
				{Name: "A", Price: 1.00},
				{Name: "B", Price: 1.00},
				{Name: "C", Price: 1.00},
				{Name: "D", Price: 1.00},
			},
			Categorizations: []categorizer.ItemCategorization{
				{ItemName: "A", CategoryID: "c1", CategoryName: "Cat 1", Source: categorizer.SourceLLM},
				{ItemName: "B", CategoryID: "c2", CategoryName: "Cat 2", Source: categorizer.SourceLLM},
				{ItemName: "C", CategoryID: "c3", CategoryName: "Cat 3", Source: categorizer.SourceLLM},
				{ItemName: "D", CategoryID: "c4", CategoryName: "Cat 4", Source: categorizer.SourceLLM},
			},
		}
		splits, unpricedMulti := proposalSplits(res, -0.02)
		assert.False(t, unpricedMulti)
		require.Len(t, splits, 4)
		var total float64
		for _, sp := range splits {
			assert.LessOrEqual(t, sp.Amount, 0.0, "allocation %s must not reverse sign to positive", sp.CategoryID)
			total += sp.Amount
		}
		assert.InDelta(t, -0.02, total, 1e-9)
	})
}

func TestTerminalReviewer_UnpricedMultiCategory_NotesOnlyNoticeAndSingleCategoryEdit(t *testing.T) {
	unpricedReq := func(t *testing.T) handlers.ReviewRequest {
		t.Helper()
		order := &revOrder{items: []providers.OrderItem{
			&revItem{name: "Kirkland Coffee", price: 0},
			&revItem{name: "Wi-Fi Router", price: 0},
		}}
		tx := &monarch.Transaction{ID: "t-unpriced", Amount: -100}
		items := []categorizer.Item{
			{Name: "Kirkland Coffee", Price: 0, Quantity: 1},
			{Name: "Wi-Fi Router", Price: 0, Quantity: 1},
		}
		cats := []categorizer.ItemCategorization{
			{ItemName: "Kirkland Coffee", CategoryID: "groc", CategoryName: "Groceries", Confidence: 0.95, Source: categorizer.SourceLLM},
			{ItemName: "Wi-Fi Router", CategoryID: "elec", CategoryName: "Electronics", Confidence: 0.95, Source: categorizer.SourceLLM},
		}
		res := &splitter.SplitResult{
			Splits:          nil,
			CategoryID:      "",
			CategoryName:    "",
			Notes:           "Groceries:\n- Kirkland Coffee\n\nElectronics:\n- Wi-Fi Router",
			Items:           items,
			Categorizations: cats,
		}
		return handlers.ReviewRequest{
			Order:            order,
			Transaction:      tx,
			Result:           res,
			Categories:       revCats,
			Kind:             handlers.ReviewKindOrder,
			TransactionCount: 1,
		}
	}

	t.Run("proposalSplits does not fabricate 1/N split dollars when item prices are zero", func(t *testing.T) {
		req := unpricedReq(t)
		got, unpricedMulti := proposalSplits(req.Result, -100)
		assert.True(t, unpricedMulti)
		require.Len(t, got, 2)
		assert.Equal(t, "Groceries", got[0].CategoryName)
		assert.Equal(t, 0.0, got[0].Amount, "must not fabricate -$50.00 split")
		assert.Equal(t, "Electronics", got[1].CategoryName)
		assert.Equal(t, 0.0, got[1].Amount, "must not fabricate -$50.00 split")
	})

	t.Run("render shows notes-only review notice without fabricated split dollars and allows approve", func(t *testing.T) {
		req := unpricedReq(t)
		var out bytes.Buffer
		review := NewTerminalReviewer(strings.NewReader("a\n"), &out, nil)
		dec, err := review(context.Background(), req)
		require.NoError(t, err)
		assert.Equal(t, handlers.ReviewApprove, dec.Action)
		rendered := out.String()
		assert.Contains(t, rendered, "grouped item notes only")
		assert.Contains(t, rendered, "flags for review in Monarch")
		assert.Contains(t, rendered, "- Kirkland Coffee [llm]")
		assert.Contains(t, rendered, "- Wi-Fi Router [llm]")
		assert.NotContains(t, rendered, "-$50.00")
		assert.NotContains(t, rendered, "+$0.00")
		assert.NotContains(t, rendered, "$0.00")
	})

	t.Run("editing all items to one category removes notice and assigns single CategoryID", func(t *testing.T) {
		req := unpricedReq(t)
		var out bytes.Buffer
		review := NewTerminalReviewer(strings.NewReader("e\n2\ngroc\ny\na\n"), &out, nil)
		dec, err := review(context.Background(), req)
		require.NoError(t, err)
		require.Equal(t, handlers.ReviewApprove, dec.Action)
		require.Len(t, dec.Categorizations, 2)
		assert.Equal(t, "groc", dec.Categorizations[0].CategoryID)
		assert.Equal(t, "groc", dec.Categorizations[1].CategoryID)

		// Verify re-splitting assigns the single CategoryID cleanly.
		final, err := splitter.BuildSplitResult(req.Order, req.Transaction, req.Result.Items, dec.Categorizations)
		require.NoError(t, err)
		assert.Nil(t, final.Splits)
		assert.Equal(t, "groc", final.CategoryID)
		assert.Equal(t, "Groceries", final.CategoryName)

		// The second render (after editing item 2 to Groceries) shows -$100.00 under Groceries
		// and does not repeat the unpriced multi-category notice.
		rendered := out.String()
		assert.Equal(t, 1, strings.Count(rendered, "grouped item notes only"), "notice should appear only before editing into one category")
		assert.Contains(t, rendered, "-$100.00")
	})

	t.Run("unpriced order with an unassigned item suppresses approve notice without fabricating split dollars", func(t *testing.T) {
		req := unpricedReq(t)
		req.Result.Categorizations[1].CategoryID = ""
		req.Result.Categorizations[1].CategoryName = ""
		req.Result.Categorizations[1].Source = categorizer.SourceNone

		got, unpricedMulti := proposalSplits(req.Result, -100)
		assert.False(t, unpricedMulti, "approve notice must not show while unassigned items block approval")
		require.Len(t, got, 2)
		assert.Equal(t, 0.0, got[0].Amount)
		assert.Equal(t, 0.0, got[1].Amount)

		var out bytes.Buffer
		review := NewTerminalReviewer(strings.NewReader("s\n"), &out, nil)
		dec, err := review(context.Background(), req)
		require.NoError(t, err)
		assert.Equal(t, handlers.ReviewSkip, dec.Action)
		assert.NotContains(t, out.String(), "grouped item notes only")
		assert.NotContains(t, out.String(), "-$50.00")
	})
}
