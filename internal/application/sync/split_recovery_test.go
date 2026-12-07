package sync

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/application/undo"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const interruptedOrderID = "homedepot-refund:WN1"

// splitTxService can hide a split parent from the transaction list, as Monarch
// does, and can fail reads or lose the reply to a split that took effect.
type splitTxService struct {
	*integTxService
	hideSplitParents bool
	getErr           error
	getSplitsErr     error
	getSplitsOK      int // reads that succeed before getSplitsErr
	lostSplitReply   error
}

func (s *splitTxService) Query() monarch.TransactionQueryBuilder {
	var list []*monarch.Transaction
	for id, tx := range s.txns {
		if len(s.splits[id]) == 0 {
			list = append(list, tx)
		} else if !s.hideSplitParents {
			listed := *tx
			listed.HasSplits = true
			list = append(list, &listed)
		}
	}
	return &integQueryBuilder{txns: list}
}

func (s *splitTxService) Get(ctx context.Context, id string) (*monarch.TransactionDetails, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	return s.integTxService.Get(ctx, id)
}

func (s *splitTxService) GetSplits(ctx context.Context, id string) ([]*monarch.TransactionSplit, error) {
	if s.getSplitsErr != nil {
		if s.getSplitsOK == 0 {
			return nil, s.getSplitsErr
		}
		s.getSplitsOK--
	}
	return s.integTxService.GetSplits(ctx, id)
}

func (s *splitTxService) UpdateSplits(ctx context.Context, id string, splits []*monarch.TransactionSplit) error {
	if err := s.integTxService.UpdateSplits(ctx, id, splits); err != nil {
		return err
	}
	return s.lostSplitReply
}

// flakyStore is a real database that can fail to save records or log calls.
type flakyStore struct {
	storage.Repository
	saveRecordErr error
	logCallErr    error
}

func (s *flakyStore) SaveRecord(record *storage.ProcessingRecord) error {
	if s.saveRecordErr != nil {
		return s.saveRecordErr
	}
	return s.Repository.SaveRecord(record)
}

func (s *flakyStore) LogAPICall(call *storage.APICall) error {
	if s.logCallErr != nil {
		return s.logCallErr
	}
	return s.Repository.LogAPICall(call)
}

type interruptedSplit struct {
	orch   *Orchestrator
	store  *flakyStore
	txSvc  *splitTxService
	client *monarch.Client
	credit *monarch.Transaction
}

// newInterruptedSplit runs a sync that splits CREDIT but cannot record the order.
func newInterruptedSplit(t *testing.T, confidence string, setup func(*interruptedSplit)) *interruptedSplit {
	t.Helper()
	date := time.Now().AddDate(0, 0, -2).Truncate(24 * time.Hour)
	db, err := storage.NewStorage(filepath.Join(t.TempDir(), "itemize.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	f := &interruptedSplit{store: &flakyStore{Repository: db}}
	f.credit = &monarch.Transaction{
		ID: "CREDIT", Date: monarch.Date{Time: date}, Amount: 165, Notes: "mine",
		Category: &monarch.TransactionCategory{ID: "cat-mine", Name: "Mine"}, Merchant: &monarch.Merchant{Name: "The Home Depot"},
	}
	f.txSvc = &splitTxService{hideSplitParents: true, integTxService: &integTxService{
		categories: []*monarch.TransactionCategory{
			{ID: "cat-tools", Name: "Tools", Group: &monarch.CategoryGroup{Type: "expense"}},
			{ID: "cat-home", Name: "Home", Group: &monarch.CategoryGroup{Type: "expense"}},
		},
		splits: map[string][]*monarch.TransactionSplit{},
		txns:   map[string]*monarch.Transaction{"CREDIT": f.credit},
	}}
	f.client = &monarch.Client{Transactions: f.txSvc}
	llm := &stubLLMChat{response: `{"categorizations":[` +
		`{"item_name":"Drill","category_id":"cat-tools","category_name":"Tools","confidence":` + confidence + `},` +
		`{"item_name":"Paint","category_id":"cat-home","category_name":"Home","confidence":0.95}]}`}
	prov := &integProvider{name: "homedepot", display: "Home Depot", orders: []providers.Order{&mockSimpleOrder{
		id: interruptedOrderID, date: date, total: -165, subtotal: 150, tax: 15, providerName: "homedepot",
		items: []providers.OrderItem{
			&mockOrderItem{name: "Drill", price: 100, quantity: 1},
			&mockOrderItem{name: "Paint", price: 50, quantity: 1},
		},
	}}}
	f.orch = NewOrchestrator(prov, &clients.Clients{
		Monarch:     f.client,
		Categorizer: categorizer.NewCategorizer(llm, nil, "test-model"),
	}, f.store, reconciliationTestLogger())
	if setup != nil {
		setup(f)
	}

	f.store.saveRecordErr = errors.New("interrupted")
	f.run(t, Options{})
	f.store.saveRecordErr = nil
	f.txSvc.lostSplitReply = nil
	require.Len(t, f.txSvc.splits["CREDIT"], 2)
	require.Nil(t, f.record(t))
	f.txSvc.calls = nil
	return f
}

func (f *interruptedSplit) run(t *testing.T, opts Options) *Result {
	t.Helper()
	opts.LookbackDays = 7
	res, err := f.orch.Run(context.Background(), opts)
	require.NoError(t, err)
	return res
}

func (f *interruptedSplit) record(t *testing.T) *storage.ProcessingRecord {
	t.Helper()
	record, err := f.store.GetRecord(interruptedOrderID)
	require.NoError(t, err)
	return record
}

// A run that split the credit but could not record the order is finished by the
// next run, without splitting again, and can then be undone.
func TestRun_RecoversInterruptedSplit(t *testing.T) {
	tests := map[string]func(*interruptedSplit){
		"parent hidden from the list": nil,
		"parent listed":               func(f *interruptedSplit) { f.txSvc.hideSplitParents = false },
		"reply to the split was lost": func(f *interruptedSplit) { f.txSvc.lostSplitReply = errors.New("bad gateway") },
	}
	for name, setup := range tests {
		t.Run(name, func(t *testing.T) {
			f := newInterruptedSplit(t, "0.95", setup)

			res := f.run(t, Options{})
			assert.Equal(t, 1, res.ProcessedCount)
			assert.NotContains(t, f.txSvc.calls, "update_splits:CREDIT")
			record := f.record(t)
			require.NotNil(t, record)
			assert.Equal(t, "success", record.Status)
			assert.Equal(t, "CREDIT", record.TransactionID)
			assert.Len(t, record.Splits, 2)

			ctx := context.Background()
			svc := &undo.Service{Monarch: undo.MonarchAdapter{Client: f.client}, Store: f.store}
			plan, err := svc.Plan(ctx, undo.Options{OrderID: interruptedOrderID})
			require.NoError(t, err)
			_, err = svc.Apply(ctx, plan)
			require.NoError(t, err)
			assert.Empty(t, f.txSvc.splits["CREDIT"])
			assert.Equal(t, "cat-mine", f.credit.Category.ID)
			assert.Equal(t, "mine", f.credit.Notes)
		})
	}
}

// Splits that differ from what itemize sent belong to the user. The order must
// not take them over, nor move on to another credit of the same amount.
func TestRun_DoesNotAdoptUserSplits(t *testing.T) {
	tests := map[string]func(splits []*monarch.TransactionSplit){
		"category changed": func(s []*monarch.TransactionSplit) { s[0].CategoryID = "cat-mine" },
		"notes changed":    func(s []*monarch.TransactionSplit) { s[0].Notes = "my own note" },
		"amounts changed":  func(s []*monarch.TransactionSplit) { s[0].Amount++; s[1].Amount-- },
	}
	for name, edit := range tests {
		t.Run(name, func(t *testing.T) {
			f := newInterruptedSplit(t, "0.95", nil)
			edit(f.txSvc.splits["CREDIT"])
			other := *f.credit
			other.ID = "OTHER"
			f.txSvc.txns["OTHER"] = &other

			res := f.run(t, Options{})
			assert.Zero(t, res.ProcessedCount)
			assert.Equal(t, 1, res.SkippedCount)
			assert.Empty(t, f.txSvc.calls)
			assert.Nil(t, f.record(t))
		})
	}

	t.Run("itemize never started a split", func(t *testing.T) {
		f := newInterruptedSplit(t, "0.95", func(f *interruptedSplit) {
			f.txSvc.hideSplitParents = false
			f.store.logCallErr = errors.New("not logged")
		})
		res := f.run(t, Options{})
		assert.Zero(t, res.ProcessedCount)
		assert.Empty(t, f.txSvc.calls)
		assert.Nil(t, f.record(t))
	})
}

// If the split did not take effect, the order is processed as usual.
func TestRun_SplitThatDidNotTakeEffectIsRetried(t *testing.T) {
	f := newInterruptedSplit(t, "0.95", nil)
	delete(f.txSvc.splits, "CREDIT")

	assert.Equal(t, 1, f.run(t, Options{}).ProcessedCount)
	assert.Contains(t, f.txSvc.calls, "update_splits:CREDIT")
	assert.Equal(t, "success", f.record(t).Status)
}

// A transaction that another order has since synced is not taken back.
func TestRun_RecoveryLeavesTransactionOfAnotherOrder(t *testing.T) {
	f := newInterruptedSplit(t, "0.95", nil)
	require.NoError(t, f.store.SaveRecord(&storage.ProcessingRecord{OrderID: "OTHER", Status: "success", TransactionID: "CREDIT"}))

	assert.Zero(t, f.run(t, Options{}).ProcessedCount)
	assert.Empty(t, f.txSvc.calls)
	if record := f.record(t); record != nil {
		assert.NotEqual(t, "success", record.Status)
	}
}

// Without knowing the state in Monarch, the order must not be matched again.
func TestRun_RecoveryReadFailureStopsOrder(t *testing.T) {
	for name, fail := range map[string]func(*splitTxService){
		"transaction": func(s *splitTxService) { s.getErr = errors.New("unavailable") },
		"splits":      func(s *splitTxService) { s.getSplitsErr = errors.New("unavailable") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newInterruptedSplit(t, "0.95", nil)
			other := *f.credit
			other.ID = "OTHER"
			f.txSvc.txns["OTHER"] = &other
			fail(f.txSvc)

			assert.Equal(t, 1, f.run(t, Options{}).ErrorCount)
			assert.Empty(t, f.txSvc.calls)
			assert.Nil(t, f.record(t))
		})
	}
}

// A failure after the order was recovered is reported, and the next run finishes it.
func TestRun_RecoveryReportsLateFailure(t *testing.T) {
	f := newInterruptedSplit(t, "0.95", nil)
	f.txSvc.getSplitsErr, f.txSvc.getSplitsOK = errors.New("unavailable"), 1

	res := f.run(t, Options{})
	assert.Equal(t, 1, res.ErrorCount)
	require.Len(t, res.OrderReports, 1)
	assert.Equal(t, OutcomeError, res.OrderReports[0].Outcome)
	assert.Equal(t, "provisional", f.record(t).Status)

	f.txSvc.getSplitsErr = nil
	assert.Equal(t, 1, f.run(t, Options{}).ProcessedCount)
	assert.Equal(t, "success", f.record(t).Status)
}

func TestRun_RecoveryDryRunWritesNothing(t *testing.T) {
	f := newInterruptedSplit(t, "0.95", nil)
	f.run(t, Options{DryRun: true})
	assert.Empty(t, f.txSvc.calls)
	assert.Nil(t, f.record(t))
}

// A pending credit stays provisional, so a later sync follows it when it posts.
func TestRun_RecoversPendingSplitAsProvisional(t *testing.T) {
	f := newInterruptedSplit(t, "0.95", func(f *interruptedSplit) { f.credit.Pending = true })
	f.run(t, Options{})
	require.NotNil(t, f.record(t))
	assert.Equal(t, "provisional", f.record(t).Status)

	f.credit.Pending = false
	f.run(t, Options{})
	assert.Equal(t, "success", f.record(t).Status)
	assert.NotContains(t, f.txSvc.calls, "update_splits:CREDIT")
}

// Recovery has no categorization confidence, so it reuses the review decision
// itemize logged. If the run stopped before that, the order is flagged.
func TestRun_RecoveryKeepsReviewDecision(t *testing.T) {
	t.Run("low confidence stays flagged", func(t *testing.T) {
		f := newInterruptedSplit(t, "0.1", nil)
		require.True(t, f.credit.NeedsReview)
		f.run(t, Options{})
		assert.Equal(t, "success", f.record(t).Status)
		assert.True(t, f.credit.NeedsReview)
	})
	t.Run("high confidence stays unflagged", func(t *testing.T) {
		f := newInterruptedSplit(t, "0.95", nil)
		f.run(t, Options{})
		assert.False(t, f.credit.NeedsReview)
	})
	t.Run("unknown is flagged", func(t *testing.T) {
		f := newInterruptedSplit(t, "0.95", func(f *interruptedSplit) { f.txSvc.lostSplitReply = errors.New("bad gateway") })
		f.run(t, Options{})
		assert.Equal(t, "success", f.record(t).Status)
		assert.True(t, f.credit.NeedsReview)
	})
}
