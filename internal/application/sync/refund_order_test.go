package sync

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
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
		Categorizer: newTestCategorizer(llm, nil, "test-model"),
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
	isProcessed, err := store.IsProcessed("homedepot-refund:WN1")
	require.NoError(t, err)
	assert.True(t, isProcessed)

	again, err := orch.Run(context.Background(), Options{LookbackDays: 7})
	require.NoError(t, err)
	assert.Zero(t, again.ProcessedCount, "a second run must not split the credit again")
}

// If a run changes the credit but cannot record the order, the retry must not
// take itemize's own values for the user's original ones.
func TestRun_RetryKeepsOriginalSnapshot(t *testing.T) {
	store := storage.NewMockRepository()
	date := time.Now().AddDate(0, 0, -2).Truncate(24 * time.Hour)
	credit := &monarch.Transaction{
		ID: "CREDIT", Date: monarch.Date{Time: date}, Amount: 110, Notes: "mine",
		Category: &monarch.TransactionCategory{ID: "cat-mine", Name: "Mine"}, Merchant: &monarch.Merchant{Name: "The Home Depot"},
	}
	txSvc := &integTxService{
		categories: []*monarch.TransactionCategory{{ID: "cat-tools", Name: "Tools", Group: &monarch.CategoryGroup{Type: "expense"}}},
		splits:     map[string][]*monarch.TransactionSplit{},
		txns:       map[string]*monarch.Transaction{"CREDIT": credit},
	}
	prov := &integProvider{name: "homedepot", display: "Home Depot", orders: []providers.Order{&mockSimpleOrder{
		id: "homedepot-refund:WN1", date: date, total: -110, subtotal: 100, tax: 10, providerName: "homedepot",
		items: []providers.OrderItem{&mockOrderItem{name: "Drill", price: 100, quantity: 1}},
	}}}
	llm := &stubLLMChat{response: `{"categorizations":[{"item_name":"Drill","category_id":"cat-tools","category_name":"Tools","confidence":0.95}]}`}
	orch := NewOrchestrator(prov, &clients.Clients{
		Monarch:     &monarch.Client{Transactions: txSvc},
		Categorizer: newTestCategorizer(llm, nil, "test-model"),
	}, store, reconciliationTestLogger())

	store.SaveRecordErr = errors.New("interrupted")
	_, err := orch.Run(context.Background(), Options{LookbackDays: 7})
	require.NoError(t, err)
	require.Equal(t, "cat-tools", credit.Category.ID)
	isProcessed, err := store.IsProcessed("homedepot-refund:WN1")
	require.NoError(t, err)
	require.False(t, isProcessed)

	store.SaveRecordErr = nil
	_, err = orch.Run(context.Background(), Options{LookbackDays: 7})
	require.NoError(t, err)
	isProcessed, err = store.IsProcessed("homedepot-refund:WN1")
	require.NoError(t, err)
	require.True(t, isProcessed)
	snaps, err := store.GetTransactionSnapshots("homedepot-refund:WN1")
	require.NoError(t, err)
	require.Len(t, snaps, 1)
	assert.Equal(t, "cat-mine", snaps[0].OriginalCategoryID)
	assert.Equal(t, "mine", snaps[0].OriginalNotes)
}

// Reapplying a synced order to its posted transaction also needs a snapshot.
func TestApplyCachedState_SnapshotFailureStopsWrite(t *testing.T) {
	errDisk := errors.New("disk full")
	txSvc := &integTxService{txns: map[string]*monarch.Transaction{"POSTED": {ID: "POSTED", Amount: 110}}, splits: map[string][]*monarch.TransactionSplit{}}
	orch := &Orchestrator{
		logger:               reconciliationTestLogger(),
		reconciliationClient: clients.NewMonarchAdapter(&monarch.Client{Transactions: txSvc}, clients.MonarchAdapterOptions{}),
	}
	orch.syncMeta.RecordSnapshot = func(context.Context, handlers.TransactionSnapshotData) error { return errDisk }
	for name, record := range map[string]*storage.ProcessingRecord{
		"category": {OrderID: "O", TransactionID: "PENDING", CategoryID: "cat-tools"},
		"notes":    {OrderID: "O", TransactionID: "PENDING", MonarchNotes: "Drill"},
		"splits":   {OrderID: "O", TransactionID: "PENDING", Splits: []storage.SplitDetail{{CategoryID: "a", Amount: 60}, {CategoryID: "b", Amount: 50}}},
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorIs(t, orch.applyCachedState(context.Background(), record, txSvc.txns["POSTED"]), errDisk)
			assert.Empty(t, txSvc.calls)
		})
	}
}

// When a pending transaction disappears, its posted replacement must have the
// same sign and must not already be in use. Among free candidates, notes take
// precedence over date, and ties are ambiguous.
func TestFindPostedReplacement_SkipsOppositeSignAndUsed(t *testing.T) {
	date := time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)
	tx := func(id string, amount float64, notes string) *monarch.Transaction {
		return &monarch.Transaction{ID: id, Amount: amount, Notes: notes, Date: monarch.Date{Time: date}}
	}
	charge, other, credit, credit2 := tx("charge", -110, ""), tx("other-refund", 110, ""), tx("credit", 110, ""), tx("credit-2", 110, "")
	noted, noted2 := tx("credit", 110, "Drill"), tx("credit-2", 110, "Drill")
	tests := map[string]struct {
		transactions []*monarch.Transaction
		want         *monarch.Transaction
		ambiguous    bool
	}{
		"opposite sign":                 {[]*monarch.Transaction{charge}, nil, false},
		"only candidate is used":        {[]*monarch.Transaction{other}, nil, false},
		"only candidate is free":        {[]*monarch.Transaction{charge, credit}, credit, false},
		"used candidate is skipped":     {[]*monarch.Transaction{other, credit}, credit, false},
		"two free candidates tie":       {[]*monarch.Transaction{credit, credit2}, nil, true},
		"notes identify one free match": {[]*monarch.Transaction{credit2, noted}, noted, false},
		"notes identify both free ones": {[]*monarch.Transaction{noted, noted2}, nil, true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			record := &storage.ProcessingRecord{TransactionID: "gone", TransactionAmount: 110, OrderDate: date, MonarchNotes: "Drill"}
			got, ambiguous := findPostedReplacement(record, tt.transactions, map[string]bool{"other-refund": true})
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.ambiguous, ambiguous)
		})
	}
}
