package sync

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A provider can report a return as its own order with a negative total and
// positive items (Home Depot does). It must split the credit, not a charge of
// the same amount, and be reported as a refund.
func TestRun_NegativeTotalOrderSplitsCreditAsRefund(t *testing.T) {
	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "itemize.db"))
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	date := time.Now().AddDate(0, 0, -2).Truncate(24 * time.Hour)
	tx := func(id string, amount float64) *monarch.Transaction {
		return &monarch.Transaction{ID: id, Date: monarch.Date{Time: date}, Amount: amount, Merchant: &monarch.Merchant{Name: "The Home Depot"}}
	}
	txSvc := &integTxService{
		categories: []*monarch.TransactionCategory{
			{ID: "cat-tools", Name: "Tools", Group: &monarch.CategoryGroup{Type: "expense"}},
			{ID: "cat-home", Name: "Home", Group: &monarch.CategoryGroup{Type: "expense"}},
		},
		splits: map[string][]*monarch.TransactionSplit{},
		txns:   map[string]*monarch.Transaction{"CHARGE": tx("CHARGE", -165), "CREDIT": tx("CREDIT", 165)},
	}
	llm := &stubLLMChat{response: `{"categorizations":[` +
		`{"item_name":"Drill","category_id":"cat-tools","category_name":"Tools","confidence":0.95},` +
		`{"item_name":"Paint","category_id":"cat-home","category_name":"Home","confidence":0.95}]}`}
	prov := &integProvider{name: "homedepot", display: "Home Depot", orders: []providers.Order{&mockSimpleOrder{
		id: "homedepot-refund:WN1", date: date, total: -165, subtotal: 150, tax: 15, providerName: "homedepot",
		items: []providers.OrderItem{
			&mockOrderItem{name: "Drill", price: 100, quantity: 1},
			&mockOrderItem{name: "Paint", price: 50, quantity: 2},
		},
	}}}
	orch := NewOrchestrator(prov, &clients.Clients{
		Monarch:     &monarch.Client{Transactions: txSvc},
		Categorizer: categorizer.NewCategorizer(llm, nil, "test-model"),
	}, store, reconciliationTestLogger())

	res, err := orch.Run(context.Background(), Options{LookbackDays: 7})
	require.NoError(t, err)
	assert.Equal(t, 1, res.ProcessedCount)
	require.Len(t, res.OrderReports, 1)
	assert.Equal(t, OutcomeRefund, res.OrderReports[0].Outcome)

	assert.Empty(t, txSvc.splits["CHARGE"])
	amounts := map[string]float64{}
	for _, s := range txSvc.splits["CREDIT"] {
		amounts[s.CategoryID] = s.Amount
	}
	assert.Equal(t, map[string]float64{"cat-tools": 110, "cat-home": 55}, amounts)
	assert.True(t, store.IsProcessed("homedepot-refund:WN1"))

	again, err := orch.Run(context.Background(), Options{LookbackDays: 7})
	require.NoError(t, err)
	assert.Zero(t, again.ProcessedCount, "a second run must not split the credit again")
}

// When a pending transaction disappears, its posted replacement must have the
// same sign and must not already be in use.
func TestFindPostedReplacement_SkipsOppositeSignAndUsed(t *testing.T) {
	date := time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)
	record := &storage.ProcessingRecord{TransactionID: "gone", TransactionAmount: 110, OrderDate: date}
	charge := &monarch.Transaction{ID: "charge", Amount: -110, Date: monarch.Date{Time: date}}
	other := &monarch.Transaction{ID: "other-refund", Amount: 110, Date: monarch.Date{Time: date}}
	credit := &monarch.Transaction{ID: "credit", Amount: 110, Date: monarch.Date{Time: date}}
	used := map[string]bool{"other-refund": true}

	got, ambiguous := findPostedReplacement(record, []*monarch.Transaction{charge, other}, used)
	assert.Nil(t, got)
	assert.False(t, ambiguous)

	got, ambiguous = findPostedReplacement(record, []*monarch.Transaction{charge, other, credit}, used)
	assert.Equal(t, credit, got)
	assert.False(t, ambiguous)
}
