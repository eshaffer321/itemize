package cli

import (
	"bytes"
	"context"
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
	got := proposalSplits(&res, -100)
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
