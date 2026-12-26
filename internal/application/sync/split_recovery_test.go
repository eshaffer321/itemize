package sync

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	walmartprovider "github.com/eshaffer321/itemize/internal/adapters/providers/walmart"
	"github.com/eshaffer321/itemize/internal/application/undo"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	walmartclient "github.com/eshaffer321/walmart-client-go/v2"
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
	afterGetSplits   func() // runs once, after the next read
	lostSplitReply   error
	updateErr        error
}

func (s *splitTxService) Update(ctx context.Context, id string, params *monarch.UpdateTransactionParams) (*monarch.Transaction, error) {
	if s.updateErr != nil {
		return nil, s.updateErr
	}
	return s.integTxService.Update(ctx, id, params)
}

func (s *splitTxService) Query() monarch.TransactionQueryBuilder {
	var list []*monarch.Transaction
	for id, tx := range s.txns {
		if tx != nil && tx.IsSplitTransaction {
			continue
		}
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

func (s *splitTxService) GetSplits(_ context.Context, id string) ([]*monarch.TransactionSplit, error) {
	if s.getSplitsErr != nil {
		return nil, s.getSplitsErr
	}
	var splits []*monarch.TransactionSplit
	for _, split := range s.splits[id] {
		read := *split
		splits = append(splits, &read)
	}
	if edit := s.afterGetSplits; edit != nil {
		s.afterGetSplits = nil
		edit()
	}
	return splits, nil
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

func (s *flakyStore) SaveRecordWithTransactions(record *storage.ProcessingRecord, txns []storage.OrderTransaction) error {
	if s.saveRecordErr != nil {
		return s.saveRecordErr
	}
	return s.Repository.SaveRecordWithTransactions(record, txns)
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
	prov   *integProvider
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
	f.prov = &integProvider{name: "homedepot", display: "Home Depot", orders: []providers.Order{&mockSimpleOrder{
		id: interruptedOrderID, date: date, total: -165, subtotal: 150, tax: 15, providerName: "homedepot",
		items: []providers.OrderItem{
			&mockOrderItem{name: "Drill", price: 100, quantity: 1},
			&mockOrderItem{name: "Paint", price: 50, quantity: 1},
		},
	}}}
	f.orch = NewOrchestrator(f.prov, &clients.Clients{
		Monarch:     f.client,
		Categorizer: newTestCategorizer(llm, nil, "test-model"),
	}, f.store, reconciliationTestLogger())
	if setup != nil {
		setup(f)
	}

	f.store.saveRecordErr = errors.New("interrupted")
	firstRes := f.run(t, Options{})
	assert.Equal(t, 0, firstRes.ProcessedCount)
	assert.Equal(t, 1, firstRes.ErrorCount)
	require.Len(t, firstRes.OrderReports, 1)
	assert.Equal(t, OutcomeError, firstRes.OrderReports[0].Outcome)
	if f.txSvc.lostSplitReply == nil {
		assert.Equal(t, "CREDIT", firstRes.OrderReports[0].TransactionID)
		assert.Len(t, firstRes.OrderReports[0].Splits, 2)
		assert.Contains(t, firstRes.OrderReports[0].Reason, "monarch updated")
	}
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
			svc := &undo.Service{Monarch: clients.NewMonarchAdapter(f.client, clients.MonarchAdapterOptions{}), Store: f.store}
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

// If the recovered order cannot be saved either, that is reported, and the next
// run recovers it again.
func TestRun_RecoveryReportsSaveFailure(t *testing.T) {
	f := newInterruptedSplit(t, "0.95", nil)
	f.store.saveRecordErr = errors.New("disk full")

	res := f.run(t, Options{})
	assert.Equal(t, 1, res.ErrorCount)
	require.Len(t, res.OrderReports, 1)
	assert.Equal(t, OutcomeError, res.OrderReports[0].Outcome)

	f.store.saveRecordErr = nil
	assert.Equal(t, 1, f.run(t, Options{}).ProcessedCount)
	assert.Equal(t, "success", f.record(t).Status)
}

// An edit made in Monarch while recovery runs must survive it.
func TestRun_RecoveryKeepsEditMadeMeanwhile(t *testing.T) {
	f := newInterruptedSplit(t, "0.95", nil)
	f.txSvc.afterGetSplits = func() { f.txSvc.splits["CREDIT"][0].Notes = "my own note" }

	f.run(t, Options{})
	f.run(t, Options{})
	assert.Equal(t, "my own note", f.txSvc.splits["CREDIT"][0].Notes)
	assert.NotContains(t, f.txSvc.calls, "update_splits:CREDIT")
}

// Another order may have reserved the transaction in this run without being
// recorded. The order then waits; it must not take another credit instead.
func TestRun_RecoveryLeavesReservedTransaction(t *testing.T) {
	f := newInterruptedSplit(t, "0.95", nil)
	other := *f.credit
	other.ID = "OTHER"
	f.txSvc.txns["OTHER"] = &other

	claims := NewTransactionClaims()
	claims.claim("other-order", "CREDIT")
	res := f.run(t, Options{Claims: claims})
	assert.Equal(t, 1, res.SkippedCount)
	assert.Empty(t, f.txSvc.calls)
	assert.Nil(t, f.record(t))
}

// An order that is only skipped on a split transaction must not keep the order
// that made the splits from recovering it.
func TestRun_SkippedOrderDoesNotBlockRecovery(t *testing.T) {
	addFirst := func(f *interruptedSplit) {
		newer := *(f.prov.orders[0].(*mockSimpleOrder))
		newer.id = "homedepot-refund:WN2"
		f.prov.orders = append([]providers.Order{&newer}, f.prov.orders...)
	}
	t.Run("its own split had no effect", func(t *testing.T) {
		f := newInterruptedSplit(t, "0.95", nil)
		addFirst(f)
		runID, err := f.store.StartSyncRun("Home Depot", 7, false)
		require.NoError(t, err)
		require.NoError(t, f.store.SaveTransactionSnapshot(&storage.TransactionSnapshot{RunID: runID, OrderID: "homedepot-refund:WN2", TransactionID: "CREDIT"}))
		require.NoError(t, f.store.LogAPICall(&storage.APICall{
			RunID: runID, OrderID: "homedepot-refund:WN2", TransactionID: "CREDIT", Method: "Transactions.UpdateSplits", Phase: "intent",
			RequestJSON: `[{"amount":100,"categoryId":"cat-tools"},{"amount":65,"categoryId":"cat-home"}]`,
		}))
		res := f.run(t, Options{})
		assert.Equal(t, 1, res.ProcessedCount)
		assert.Equal(t, 1, res.SkippedCount)
		require.NotNil(t, f.record(t))
		assert.Equal(t, "success", f.record(t).Status)
	})
	t.Run("it matched the listed parent", func(t *testing.T) {
		f := newInterruptedSplit(t, "0.95", func(f *interruptedSplit) { f.txSvc.hideSplitParents = false })
		addFirst(f)
		res := f.run(t, Options{})
		assert.Equal(t, 1, res.ProcessedCount)
		assert.Equal(t, 1, res.SkippedCount)
		require.NotNil(t, f.record(t))
		assert.Equal(t, "success", f.record(t).Status)
	})
}

// The snapshot must say that the owner changes before Monarch is told, or a
// second interruption would make undo keep the new owner.
func TestRun_RecoveryMarksOwnerBeforeChangingIt(t *testing.T) {
	f := newInterruptedSplit(t, "0.95", nil)
	f.credit.OwnedByUser = &monarch.HouseholdUser{ID: "user-old"}
	f.client.Household = &integHouseholdService{hh: &monarch.Household{Users: []*monarch.HouseholdUser{{ID: "user-new", Name: "New"}}}}
	f.store.saveRecordErr = errors.New("disk full")

	f.run(t, Options{Owner: "New"})
	require.Equal(t, "user-new", f.credit.OwnedByUser.ID)
	snaps, err := f.store.GetTransactionSnapshots(interruptedOrderID)
	require.NoError(t, err)
	require.Len(t, snaps, 1)
	assert.True(t, snaps[0].OwnerModified)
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
	t.Run("newest attempt decides", func(t *testing.T) {
		// The first attempt had no effect, so it logged no decision. The second did.
		f := newInterruptedSplit(t, "0.95", func(f *interruptedSplit) { f.txSvc.lostSplitReply = errors.New("bad gateway") })
		delete(f.txSvc.splits, "CREDIT")
		f.store.saveRecordErr = errors.New("interrupted")
		f.run(t, Options{})
		f.store.saveRecordErr = nil
		f.run(t, Options{})
		assert.Equal(t, "success", f.record(t).Status)
		assert.False(t, f.credit.NeedsReview)
	})
	t.Run("unknown is flagged", func(t *testing.T) {
		f := newInterruptedSplit(t, "0.95", func(f *interruptedSplit) { f.txSvc.lostSplitReply = errors.New("bad gateway") })
		f.run(t, Options{})
		assert.Equal(t, "success", f.record(t).Status)
		assert.True(t, f.credit.NeedsReview)
	})
}

// If the review flag cannot be written, the order is not recorded as synced:
// a success record would stop every later sync from flagging it.
func TestRun_RecoveryMetadataFailureIsRetried(t *testing.T) {
	f := newInterruptedSplit(t, "0.1", nil)
	f.credit.NeedsReview = false
	f.txSvc.updateErr = errors.New("unavailable")

	res := f.run(t, Options{})
	assert.Equal(t, 1, res.ErrorCount)
	assert.Nil(t, f.record(t))

	f.txSvc.updateErr = nil
	assert.Equal(t, 1, f.run(t, Options{}).ProcessedCount)
	assert.Equal(t, "success", f.record(t).Status)
	assert.True(t, f.credit.NeedsReview)
	assert.NotContains(t, f.txSvc.calls, "update_splits:CREDIT")
}

// In a dry run, a transaction recovered for one order must not stay open to a
// third order because an earlier order was only skipped on it.
func TestRun_DryRunRecoveryClaimsSkippedTransaction(t *testing.T) {
	f := newInterruptedSplit(t, "0.95", func(f *interruptedSplit) { f.txSvc.hideSplitParents = false })
	original := f.prov.orders[0].(*mockSimpleOrder)
	newer, third := *original, *original
	newer.id, third.id = "homedepot-refund:WN2", "homedepot-refund:WN3"
	f.prov.orders = []providers.Order{&newer, original, &third}

	// WN3 has the same logged split as the interrupted order.
	snaps, err := f.store.GetTransactionSnapshots(interruptedOrderID)
	require.NoError(t, err)
	calls, err := f.store.GetAPICallsByOrderID(interruptedOrderID)
	require.NoError(t, err)
	for _, snap := range snaps {
		snap.ID, snap.OrderID = 0, third.id
		require.NoError(t, f.store.SaveTransactionSnapshot(&snap))
	}
	for _, call := range calls {
		call.OrderID = third.id
		require.NoError(t, f.store.LogAPICall(&call))
	}

	res := f.run(t, Options{DryRun: true})
	assert.Equal(t, 1, res.ProcessedCount)
	assert.Empty(t, f.txSvc.calls)
}

// -force skips split recovery for an ordinary order: it is matched afresh
// (here its split parent is missing from the list, so it waits as pending),
// and the split is neither recovered nor written again. Only the split of an
// unfinished merge is recognized under -force.
func TestRun_ForceSkipsRecoveryOfOrdinaryOrder(t *testing.T) {
	f := newInterruptedSplit(t, "0.95", nil)

	res := f.run(t, Options{Force: true})

	assert.Zero(t, res.ProcessedCount)
	assert.NotContains(t, f.txSvc.calls, "update_splits:CREDIT")
	record := f.record(t)
	require.NotNil(t, record)
	assert.Equal(t, "pending", record.Status)
	assert.Empty(t, record.TransactionID, "not recovered onto the split credit")
}

func newSingleTxRecoveryEnv(
	t *testing.T,
	providerName, displayName string,
	order providers.Order,
	txID, merchant string,
	amount float64,
	confidence string,
	lostReply bool,
	updateErrOnFirstRun error,
) (*Orchestrator, *flakyStore, *splitTxService, *monarch.Transaction, time.Time) {
	t.Helper()
	testenv.Isolate(t)
	date := order.GetDate()
	db, err := storage.NewStorage(filepath.Join(t.TempDir(), "itemize.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	store := &flakyStore{Repository: db}
	tx := &monarch.Transaction{
		ID:       txID,
		Date:     monarch.Date{Time: date},
		Amount:   amount,
		Notes:    "orig-note",
		Category: &monarch.TransactionCategory{ID: "cat-mine", Name: "Mine"},
		Merchant: &monarch.Merchant{Name: merchant},
	}
	txSvc := &splitTxService{
		hideSplitParents: true,
		integTxService: &integTxService{
			categories: []*monarch.TransactionCategory{
				{ID: "cat-tools", Name: "Tools", Group: &monarch.CategoryGroup{Type: "expense"}},
				{ID: "cat-home", Name: "Home", Group: &monarch.CategoryGroup{Type: "expense"}},
			},
			splits: map[string][]*monarch.TransactionSplit{},
			txns:   map[string]*monarch.Transaction{txID: tx},
		},
	}
	if lostReply {
		txSvc.lostSplitReply = errors.New("bad gateway")
	}
	if updateErrOnFirstRun != nil {
		txSvc.updateErr = updateErrOnFirstRun
	}
	llm := &stubLLMChat{response: `{"categorizations":[` +
		`{"item_name":"Drill","category_id":"cat-tools","category_name":"Tools","confidence":` + confidence + `},` +
		`{"item_name":"Paint","category_id":"cat-home","category_name":"Home","confidence":0.95}]}`}
	prov := &integProvider{name: providerName, display: displayName, orders: []providers.Order{order}}
	orch := NewOrchestrator(prov, &clients.Clients{
		Monarch:     &monarch.Client{Transactions: txSvc},
		Categorizer: newTestCategorizer(llm, nil, "test-model"),
	}, store, reconciliationTestLogger())

	firstRes, err := orch.Run(context.Background(), Options{LookbackDays: 7})
	require.NoError(t, err)
	assert.Equal(t, 0, firstRes.ProcessedCount)
	assert.Equal(t, 1, firstRes.ErrorCount)
	require.Len(t, txSvc.splits[txID], 2)
	rec, err := store.GetRecord(order.GetID())
	require.NoError(t, err)
	require.True(t, rec == nil || rec.Status != "success")

	txSvc.lostSplitReply = nil
	txSvc.updateErr = nil
	txSvc.calls = nil
	return orch, store, txSvc, tx, date
}

// B1: Single-transaction Amazon orders with a single active matched snapshot
// recover cleanly after a lost split reply (or B4 post-split metadata failure)
// without matching a competing same-amount neighbor order.
func TestRun_RecoversSingleTxAmazonSplitLostReply(t *testing.T) {
	t.Run("lost UpdateSplits reply with competing same-amount neighbor", func(t *testing.T) {
		date := time.Now().AddDate(0, 0, -2).Truncate(24 * time.Hour)
		amzOrder := amazonprovider.NewOrder(&amazonprovider.ParsedOrder{
			ID: "AMZ-REC-1", Date: date, Total: 165, Subtotal: 165,
			Items: []*amazonprovider.ParsedOrderItem{
				{Name: "Drill", Price: 100, Quantity: 1},
				{Name: "Paint", Price: 65, Quantity: 1},
			},
			Transactions: []*amazonprovider.ParsedTransaction{{Date: date, Amount: 165, Type: "charge", Last4: "1234"}},
		}, nil)
		neighborOrder := amazonprovider.NewOrder(&amazonprovider.ParsedOrder{
			ID: "AMZ-NEIGHBOR", Date: date, Total: 165, Subtotal: 165,
			Items: []*amazonprovider.ParsedOrderItem{
				{Name: "Drill", Price: 100, Quantity: 1},
				{Name: "Paint", Price: 65, Quantity: 1},
			},
			Transactions: []*amazonprovider.ParsedTransaction{{Date: date, Amount: 165, Type: "charge", Last4: "1234"}},
		}, nil)

		orch, store, txSvc, _, _ := newSingleTxRecoveryEnv(t, "amazon", "Amazon", amzOrder, "TXN-AMZ", "Amazon", -165, "0.95", true, nil)
		neighborTx := &monarch.Transaction{
			ID: "TXN-NEIGHBOR", Date: monarch.Date{Time: date}, Amount: -165,
			Notes: "neighbor", Category: &monarch.TransactionCategory{ID: "cat-mine", Name: "Mine"},
			Merchant: &monarch.Merchant{Name: "Amazon"},
		}
		txSvc.txns["TXN-NEIGHBOR"] = neighborTx
		orch.provider.(*integProvider).orders = []providers.Order{amzOrder, neighborOrder}

		res, err := orch.Run(context.Background(), Options{LookbackDays: 7})
		require.NoError(t, err)
		assert.Equal(t, 2, res.ProcessedCount)
		assert.Zero(t, res.ErrorCount)
		assert.NotContains(t, txSvc.calls, "update_splits:TXN-AMZ")
		assert.Contains(t, txSvc.calls, "update_splits:TXN-NEIGHBOR")

		rec, err := store.GetRecord("AMZ-REC-1")
		require.NoError(t, err)
		require.NotNil(t, rec)
		assert.Equal(t, "success", rec.Status)
		assert.Equal(t, "TXN-AMZ", rec.TransactionID)
		assert.Len(t, rec.Splits, 2)

		neighborRec, err := store.GetRecord("AMZ-NEIGHBOR")
		require.NoError(t, err)
		require.NotNil(t, neighborRec)
		assert.Equal(t, "success", neighborRec.Status)
		assert.Equal(t, "TXN-NEIGHBOR", neighborRec.TransactionID)
	})

	t.Run("B4 post-split metadata failure recovers and writes NeedsReview on next sync", func(t *testing.T) {
		date := time.Now().AddDate(0, 0, -2).Truncate(24 * time.Hour)
		amzOrder := amazonprovider.NewOrder(&amazonprovider.ParsedOrder{
			ID: "AMZ-META-1", Date: date, Total: 165, Subtotal: 165,
			Items: []*amazonprovider.ParsedOrderItem{
				{Name: "Drill", Price: 100, Quantity: 1},
				{Name: "Paint", Price: 65, Quantity: 1},
			},
			Transactions: []*amazonprovider.ParsedTransaction{{Date: date, Amount: 165, Type: "charge", Last4: "1234"}},
		}, nil)

		orch, store, txSvc, tx, _ := newSingleTxRecoveryEnv(t, "amazon", "Amazon", amzOrder, "TXN-AMZ-META", "Amazon", -165, "0.1", false, errors.New("parent metadata failed"))
		assert.False(t, tx.NeedsReview, "parent metadata write failed on run 1")

		res, err := orch.Run(context.Background(), Options{LookbackDays: 7})
		require.NoError(t, err)
		assert.Equal(t, 1, res.ProcessedCount)
		assert.Zero(t, res.ErrorCount)
		assert.NotContains(t, txSvc.calls, "update_splits:TXN-AMZ-META")
		assert.True(t, tx.NeedsReview, "recovery must finish failed NeedsReview metadata")

		rec, err := store.GetRecord("AMZ-META-1")
		require.NoError(t, err)
		require.NotNil(t, rec)
		assert.Equal(t, "success", rec.Status)
		assert.Equal(t, "TXN-AMZ-META", rec.TransactionID)
	})
}

// B1: Single-transaction Walmart orders without refund charges recover cleanly;
// Walmart orders WITH refund charges hold/skip the split transaction instead of
// marking success and silently skipping inline refunds.
func TestRun_SingleTxWalmartSplitRecovery(t *testing.T) {
	t.Run("without refund charges recovers cleanly", func(t *testing.T) {
		date := time.Now().AddDate(0, 0, -2).Truncate(24 * time.Hour)
		wmOrder := newTestWalmartOrder("WM-REC-NO-REF", date, 165, []float64{165}, []walmartclient.OrderItem{
			walmartFixtureItem("i1", "Drill", 100, ""),
			walmartFixtureItem("i2", "Paint", 65, ""),
		}, nil)

		orch, store, txSvc, _, _ := newSingleTxRecoveryEnv(t, "walmart", "Walmart", wmOrder, "TXN-WM", "Walmart", -165, "0.95", true, nil)
		txSvc.txns["TXN-NEIGHBOR"] = &monarch.Transaction{
			ID: "TXN-NEIGHBOR", Date: monarch.Date{Time: date}, Amount: -165,
			Notes: "neighbor", Category: &monarch.TransactionCategory{ID: "cat-mine", Name: "Mine"},
			Merchant: &monarch.Merchant{Name: "Walmart"},
		}

		res, err := orch.Run(context.Background(), Options{LookbackDays: 7})
		require.NoError(t, err)
		assert.Equal(t, 1, res.ProcessedCount)
		assert.Zero(t, res.ErrorCount)
		assert.NotContains(t, txSvc.calls, "update_splits:TXN-WM")
		assert.NotContains(t, txSvc.calls, "update_splits:TXN-NEIGHBOR")

		rec, err := store.GetRecord("WM-REC-NO-REF")
		require.NoError(t, err)
		require.NotNil(t, rec)
		assert.Equal(t, "success", rec.Status)
		assert.Equal(t, "TXN-WM", rec.TransactionID)
	})

	t.Run("with refund charges holds split transaction instead of marking success", func(t *testing.T) {
		date := time.Now().AddDate(0, 0, -2).Truncate(24 * time.Hour)
		wmOrder := newTestWalmartOrder("WM-REC-WITH-REF", date, 165, []float64{165, -25}, []walmartclient.OrderItem{
			walmartFixtureItem("i1", "Drill", 140, ""),
		}, []walmartclient.OrderItem{
			walmartFixtureItem("r1", "Paint", 25, "RET-1"),
		})

		orch, store, txSvc, tx, _ := newSingleTxRecoveryEnv(t, "walmart", "Walmart", wmOrder, "TXN-WM-REF", "Walmart", -165, "0.95", true, nil)
		txSvc.txns["TXN-NEIGHBOR"] = &monarch.Transaction{
			ID: "TXN-NEIGHBOR", Date: monarch.Date{Time: date}, Amount: -165,
			Notes: "neighbor", Category: &monarch.TransactionCategory{ID: "cat-mine", Name: "Mine"},
			Merchant: &monarch.Merchant{Name: "Walmart"},
		}
		txSvc.txns["TXN-REFUND-CREDIT"] = &monarch.Transaction{
			ID: "TXN-REFUND-CREDIT", Date: monarch.Date{Time: date}, Amount: 25,
			Notes: "refund", Category: &monarch.TransactionCategory{ID: "cat-mine", Name: "Mine"},
			Merchant: &monarch.Merchant{Name: "Walmart"},
		}

		res, err := orch.Run(context.Background(), Options{LookbackDays: 7})
		require.NoError(t, err)
		assert.Zero(t, res.ProcessedCount)
		assert.Zero(t, res.SkippedCount)
		assert.Equal(t, 1, res.ErrorCount)
		require.Len(t, res.OrderReports, 1)
		assert.Equal(t, OutcomeError, res.OrderReports[0].Outcome)
		assert.Contains(t, res.OrderReports[0].Reason, "confirmed itemize splits")
		assert.Contains(t, res.OrderReports[0].Reason, "1 refund charge(s)")
		// Lost reply left the review decision unknown, so recovery flags parent
		// and children for review without re-splitting or touching neighbor/refund.
		assert.True(t, tx.NeedsReview)
		assert.True(t, txSvc.txns["TXN-WM-REF-sp-1"].NeedsReview)
		assert.True(t, txSvc.txns["TXN-WM-REF-sp-2"].NeedsReview)
		assert.Equal(t, []string{"update:TXN-WM-REF", "update:TXN-WM-REF-sp-1", "update:TXN-WM-REF-sp-2"}, txSvc.calls)

		rec, err := store.GetRecord("WM-REC-WITH-REF")
		require.NoError(t, err)
		require.True(t, rec == nil || rec.Status != "success")
	})

	t.Run("with refund charges and B4 metadata failure finishes metadata while holding order", func(t *testing.T) {
		date := time.Now().AddDate(0, 0, -2).Truncate(24 * time.Hour)
		wmOrder := newTestWalmartOrder("WM-REC-REF-META", date, 165, []float64{165, -25}, []walmartclient.OrderItem{
			walmartFixtureItem("i1", "Drill", 140, ""),
		}, []walmartclient.OrderItem{
			walmartFixtureItem("r1", "Paint", 25, "RET-1"),
		})

		orch, store, txSvc, tx, _ := newSingleTxRecoveryEnv(t, "walmart", "Walmart", wmOrder, "TXN-WM-REF-META", "Walmart", -165, "0.1", false, errors.New("parent metadata failed"))
		assert.False(t, tx.NeedsReview, "parent metadata write failed on run 1")
		txSvc.txns["TXN-NEIGHBOR"] = &monarch.Transaction{
			ID: "TXN-NEIGHBOR", Date: monarch.Date{Time: date}, Amount: -165,
			Notes: "neighbor", Category: &monarch.TransactionCategory{ID: "cat-mine", Name: "Mine"},
			Merchant: &monarch.Merchant{Name: "Walmart"},
		}
		txSvc.txns["TXN-REFUND-CREDIT"] = &monarch.Transaction{
			ID: "TXN-REFUND-CREDIT", Date: monarch.Date{Time: date}, Amount: 25,
			Notes: "refund", Category: &monarch.TransactionCategory{ID: "cat-mine", Name: "Mine"},
			Merchant: &monarch.Merchant{Name: "Walmart"},
		}

		res, err := orch.Run(context.Background(), Options{LookbackDays: 7})
		require.NoError(t, err)
		assert.Zero(t, res.ProcessedCount)
		assert.Zero(t, res.SkippedCount)
		assert.Equal(t, 1, res.ErrorCount)
		require.Len(t, res.OrderReports, 1)
		assert.Equal(t, OutcomeError, res.OrderReports[0].Outcome)
		assert.Contains(t, res.OrderReports[0].Reason, "confirmed itemize splits")
		assert.Contains(t, res.OrderReports[0].Reason, "1 refund charge(s)")
		assert.True(t, tx.NeedsReview, "recovery must finish failed NeedsReview metadata while holding order for refunds")
		assert.NotContains(t, txSvc.calls, "update_splits:TXN-WM-REF-META")
		assert.NotContains(t, txSvc.calls, "update_splits:TXN-NEIGHBOR")
		assert.NotContains(t, txSvc.calls, "update:TXN-REFUND-CREDIT")

		rec, err := store.GetRecord("WM-REC-REF-META")
		require.NoError(t, err)
		require.True(t, rec == nil || rec.Status != "success")
	})
}

func TestFindStartedSplit_AmazonWalmartExclusions(t *testing.T) {
	date := time.Now().AddDate(0, 0, -2).Truncate(24 * time.Hour)
	setup := func(t *testing.T) (*Orchestrator, *storage.MockRepository, *reconciliationTestClient, int64) {
		t.Helper()
		store := storage.NewMockRepository()
		runID, err := store.StartSyncRun("amazon", 7, false)
		require.NoError(t, err)
		client := &reconciliationTestClient{
			detailsByID: map[string]*monarch.TransactionDetails{
				"TX-1": {Transaction: &monarch.Transaction{ID: "TX-1", Amount: -100, Date: monarch.Date{Time: date}}},
			},
			splitsByID: map[string][]*monarch.TransactionSplit{
				"TX-1": {
					{ID: "c1", Amount: -60, CategoryID: "cat-a"},
					{ID: "c2", Amount: -40, CategoryID: "cat-b"},
				},
			},
		}
		orch := &Orchestrator{
			storage:              store,
			reconciliationClient: client,
			logger:               reconciliationTestLogger(),
		}
		require.NoError(t, store.LogAPICall(&storage.APICall{
			RunID: runID, OrderID: "ORD-EX", TransactionID: "TX-1", Method: "Transactions.UpdateSplits", Phase: "intent",
			RequestJSON: `[{"amount":-60,"categoryId":"cat-a"},{"amount":-40,"categoryId":"cat-b"}]`,
		}))
		return orch, store, client, runID
	}
	amzOrder := amazonprovider.NewOrder(&amazonprovider.ParsedOrder{
		ID: "ORD-EX", Date: date, Total: 100, Subtotal: 100,
		Items:        []*amazonprovider.ParsedOrderItem{{Name: "A", Price: 60, Quantity: 1}, {Name: "B", Price: 40, Quantity: 1}},
		Transactions: []*amazonprovider.ParsedTransaction{{Date: date, Amount: 100, Type: "charge"}},
	}, nil)

	t.Run("positive control: single matched snapshot recovers", func(t *testing.T) {
		orch, store, _, runID := setup(t)
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			RunID: runID, OrderID: "ORD-EX", TransactionID: "TX-1", Role: storage.SnapshotRoleMatched,
		}))
		rec, notOurs, err := orch.findStartedSplit(context.Background(), amzOrder, nil, map[string]bool{})
		require.NoError(t, err)
		require.NotNil(t, rec)
		assert.Nil(t, notOurs)
	})

	t.Run("multi-snapshot order stays excluded", func(t *testing.T) {
		orch, store, _, runID := setup(t)
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			RunID: runID, OrderID: "ORD-EX", TransactionID: "TX-1", Role: storage.SnapshotRoleMatched,
		}))
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			RunID: runID, OrderID: "ORD-EX", TransactionID: "TX-2", Role: storage.SnapshotRoleRefund,
		}))
		rec, notOurs, err := orch.findStartedSplit(context.Background(), amzOrder, nil, map[string]bool{})
		require.NoError(t, err)
		assert.Nil(t, rec)
		assert.Nil(t, notOurs)
	})

	t.Run("non-matched single snapshot stays excluded when merge is nil", func(t *testing.T) {
		orch, store, _, runID := setup(t)
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			RunID: runID, OrderID: "ORD-EX", TransactionID: "TX-1", Role: storage.SnapshotRoleConsolidatedPrimary,
		}))
		rec, notOurs, err := orch.findStartedSplit(context.Background(), amzOrder, nil, map[string]bool{})
		require.NoError(t, err)
		assert.Nil(t, rec)
		assert.Nil(t, notOurs)
	})

	t.Run("merge with undeleted leftovers stays excluded", func(t *testing.T) {
		orch, store, _, runID := setup(t)
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			RunID: runID, OrderID: "ORD-EX", TransactionID: "TX-1", Role: storage.SnapshotRoleMatched,
		}))
		stored := &storage.ProcessingRecord{OrderID: "ORD-EX"}
		require.NoError(t, stored.SetMultiDeliveryInfo(&storage.MultiDeliveryInfo{
			UnfinishedMerge:           true,
			ConsolidatedTransactionID: "TX-1",
			UndeletedTransactionIDs:   []string{"TX-EXTRA"},
		}))
		rec, notOurs, err := orch.findStartedSplit(context.Background(), amzOrder, stored, map[string]bool{})
		require.NoError(t, err)
		assert.Nil(t, rec)
		assert.Nil(t, notOurs)
	})

	t.Run("walmart non-ErrPaymentPending refund lookup error fails loudly", func(t *testing.T) {
		orch, store, _, runID := setup(t)
		wmErrOrder := walmartprovider.NewOrder(&walmartclient.Order{ID: "ORD-EX", OrderDate: date.Format(time.RFC3339)}, nil, reconciliationTestLogger())
		require.NoError(t, store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			RunID: runID, OrderID: "ORD-EX", TransactionID: "TX-1", Role: storage.SnapshotRoleMatched,
		}))
		rec, notOurs, err := orch.findStartedSplit(context.Background(), wmErrOrder, nil, map[string]bool{})
		require.ErrorContains(t, err, "check Walmart refund charges for split recovery")
		assert.Nil(t, rec)
		assert.Nil(t, notOurs)
	})
}
