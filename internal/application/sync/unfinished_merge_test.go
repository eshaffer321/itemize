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
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mergeTxService is the Monarch fake with amount updates applied and deletes
// that can fail.
type mergeTxService struct {
	*integTxService
	undeletable map[string]bool
	deleted     []string
}

func (s *mergeTxService) Update(ctx context.Context, id string, params *monarch.UpdateTransactionParams) (*monarch.Transaction, error) {
	tx, err := s.integTxService.Update(ctx, id, params)
	if err == nil && params.Amount != nil {
		tx.Amount = *params.Amount
	}
	return tx, err
}

func (s *mergeTxService) Delete(ctx context.Context, id string) error {
	if s.undeletable[id] {
		return errors.New("bad gateway")
	}
	s.deleted = append(s.deleted, id)
	return s.integTxService.Delete(ctx, id)
}

type unfinishedMergeEnv struct {
	orch  *Orchestrator
	store *storage.Storage
	txSvc *mergeTxService
	order providers.Order
	cats  []*monarch.TransactionCategory
}

// newUnfinishedMergeEnv sets up a $100 Amazon order charged $50 + $30 + $20,
// with the $20 charge undeletable.
func newUnfinishedMergeEnv(t *testing.T) *unfinishedMergeEnv {
	t.Helper()
	date := time.Now().AddDate(0, 0, -3).Truncate(24 * time.Hour)
	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "itemize.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	cats := []*monarch.TransactionCategory{
		{ID: "cat-groc", Name: "Groceries", Group: &monarch.CategoryGroup{Type: "expense"}},
		{ID: "cat-elec", Name: "Electronics", Group: &monarch.CategoryGroup{Type: "expense"}},
	}
	amazon := &monarch.Merchant{Name: "Amazon"}
	txSvc := &mergeTxService{
		undeletable: map[string]bool{"t20": true},
		integTxService: &integTxService{
			categories: cats,
			splits:     map[string][]*monarch.TransactionSplit{},
			txns: map[string]*monarch.Transaction{
				"t50": {ID: "t50", Date: monarch.Date{Time: date}, Amount: -50, Merchant: amazon},
				"t30": {ID: "t30", Date: monarch.Date{Time: date.AddDate(0, 0, 1)}, Amount: -30, Merchant: amazon},
				"t20": {ID: "t20", Date: monarch.Date{Time: date.AddDate(0, 0, 2)}, Amount: -20, Merchant: amazon},
			},
		},
	}
	mClient := &monarch.Client{Transactions: txSvc, Tags: &integTagService{txns: txSvc.txns, calls: &txSvc.calls}}
	llm := &stubLLMChat{response: `{"categorizations":[` +
		`{"item_name":"Milk","category_id":"cat-groc","category_name":"Groceries","confidence":0.95},` +
		`{"item_name":"Charger","category_id":"cat-elec","category_name":"Electronics","confidence":0.95}]}`}
	orch := NewOrchestrator(&integProvider{name: "amazon", display: "Amazon"}, &clients.Clients{
		Monarch:     mClient,
		Categorizer: categorizer.NewCategorizer(llm, nil, "test-model"),
	}, store, reconciliationTestLogger())
	runID, err := store.StartSyncRun("Amazon", 14, false)
	require.NoError(t, err)
	orch.runID = runID

	return &unfinishedMergeEnv{
		orch:  orch,
		store: store,
		txSvc: txSvc,
		cats:  cats,
		order: amazonprovider.NewOrder(&amazonprovider.ParsedOrder{
			ID: "112-MERGE", Date: date, Total: 100, Subtotal: 100,
			Items: []*amazonprovider.ParsedOrderItem{{Name: "Milk", Price: 40, Quantity: 1}, {Name: "Charger", Price: 60, Quantity: 1}},
			Transactions: []*amazonprovider.ParsedTransaction{
				{Date: date, Amount: 50, Type: "charge", Last4: "1234"},
				{Date: date.AddDate(0, 0, 1), Amount: 30, Type: "charge", Last4: "1234"},
				{Date: date.AddDate(0, 0, 2), Amount: 20, Type: "charge", Last4: "1234"},
			},
		}, nil),
	}
}

// sync processes the order against the transactions Monarch lists, less hidden.
func (e *unfinishedMergeEnv) sync(t *testing.T, opts Options, hidden ...string) error {
	t.Helper()
	var listed []*monarch.Transaction
	for _, id := range []string{"t50", "t30", "t20", "u20"} {
		tx := e.txSvc.txns[id]
		if tx == nil || contains(hidden, id) {
			continue
		}
		listed = append(listed, tx)
	}
	catCategories := []categorizer.Category{{ID: "cat-groc", Name: "Groceries"}, {ID: "cat-elec", Name: "Electronics"}}
	_, _, _, err := e.orch.processOrderWithReport(context.Background(), e.order, listed, map[string]bool{}, catCategories, e.cats, opts)
	return err
}

func (e *unfinishedMergeEnv) record(t *testing.T) (*storage.ProcessingRecord, *storage.MultiDeliveryInfo) {
	t.Helper()
	record, err := e.store.GetRecord(e.order.GetID())
	require.NoError(t, err)
	require.NotNil(t, record)
	info, err := record.GetMultiDeliveryInfo()
	require.NoError(t, err)
	return record, info
}

func contains(ids []string, id string) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

// Regression (#217): the failed order records which charges the merge left
// undeleted. Dry runs and later failures keep that record, and the next sync
// deletes exactly those charges before splitting the merged transaction.
func TestUnfinishedMerge_RecordedAndFinishedByID(t *testing.T) {
	e := newUnfinishedMergeEnv(t)

	err := e.sync(t, Options{})
	require.Error(t, err)
	record, info := e.record(t)
	assert.Equal(t, "failed", record.Status)
	require.NotNil(t, info)
	assert.True(t, info.UnfinishedMerge)
	assert.Equal(t, "t50", info.ConsolidatedTransactionID)
	assert.Equal(t, []string{"t20"}, info.UndeletedTransactionIDs)
	assert.InDelta(t, 100, info.MergedTotal, 0.001)
	assert.False(t, info.IsMultiDelivery, "not a finished multi-delivery order to undo")
	assert.InDelta(t, -100, e.txSvc.txns["t50"].Amount, 0.001)
	assert.Empty(t, e.txSvc.splits)

	// A dry run changes nothing, and keeps the record of the merge.
	require.NoError(t, e.sync(t, Options{DryRun: true}))
	_, info = e.record(t)
	require.NotNil(t, info)
	assert.True(t, info.UnfinishedMerge)
	assert.Equal(t, []string{"t30"}, e.txSvc.deleted)

	// So does a sync that fails again on the same charge.
	require.Error(t, e.sync(t, Options{}))
	_, info = e.record(t)
	require.NotNil(t, info)
	assert.Equal(t, []string{"t20"}, info.UndeletedTransactionIDs)

	e.txSvc.undeletable = nil
	require.NoError(t, e.sync(t, Options{}))
	record, info = e.record(t)
	assert.Equal(t, "success", record.Status)
	assert.True(t, info == nil || !info.UnfinishedMerge)
	assert.Equal(t, []string{"t30", "t20"}, e.txSvc.deleted)
	assert.Len(t, e.txSvc.splits["t50"], 2)
}

// A recorded leftover missing from the run's list is looked up in Monarch
// before it is taken as deleted.
func TestUnfinishedMerge_LeftoverMissingFromListIsLookedUp(t *testing.T) {
	e := newUnfinishedMergeEnv(t)
	require.Error(t, e.sync(t, Options{}))
	e.txSvc.undeletable = nil

	e.txSvc.getErrs = map[string]error{"t20": errors.New("bad gateway")}
	err := e.sync(t, Options{}, "t20")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "t20")
	assert.Equal(t, []string{"t30"}, e.txSvc.deleted, "nothing deleted while t20 can't be checked")
	assert.Empty(t, e.txSvc.splits)
	_, info := e.record(t)
	require.NotNil(t, info)
	assert.True(t, info.UnfinishedMerge, "the record survives a failed check")

	e.txSvc.getErrs = nil
	require.NoError(t, e.sync(t, Options{}, "t20"))
	assert.Equal(t, []string{"t30", "t20"}, e.txSvc.deleted)
	assert.Len(t, e.txSvc.splits["t50"], 2)
}

// Regression (#217, review): the user deleted the recorded leftover, and an
// unrelated $20 Amazon charge posted the same day. It is not deleted.
func TestUnfinishedMerge_UnrelatedSameAmountChargeIsLeftAlone(t *testing.T) {
	e := newUnfinishedMergeEnv(t)
	require.Error(t, e.sync(t, Options{}))
	e.txSvc.undeletable = nil

	delete(e.txSvc.txns, "t20")
	e.txSvc.txns["u20"] = &monarch.Transaction{ID: "u20", Date: e.txSvc.txns["t50"].Date, Amount: -20, Merchant: &monarch.Merchant{Name: "Amazon"}}

	require.NoError(t, e.sync(t, Options{}))
	assert.Equal(t, []string{"t30"}, e.txSvc.deleted)
	assert.Contains(t, e.txSvc.txns, "u20")
	assert.Len(t, e.txSvc.splits["t50"], 2)
}

// A record of an unfinished merge is used under -force too, which skips the
// order's other stored state.
func TestUnfinishedMerge_FinishedUnderForce(t *testing.T) {
	e := newUnfinishedMergeEnv(t)
	require.Error(t, e.sync(t, Options{}))
	e.txSvc.undeletable = nil

	require.NoError(t, e.sync(t, Options{Force: true}))
	assert.Equal(t, []string{"t30", "t20"}, e.txSvc.deleted)
	assert.Len(t, e.txSvc.splits["t50"], 2)
}

// A pending record of the order keeps the unfinished merge too.
func TestRecordPending_KeepsUnfinishedMerge(t *testing.T) {
	e := newUnfinishedMergeEnv(t)
	require.Error(t, e.sync(t, Options{}))

	e.orch.recordPending(e.order, "awaiting posting")

	record, info := e.record(t)
	assert.Equal(t, "pending", record.Status)
	require.NotNil(t, info)
	assert.Equal(t, []string{"t20"}, info.UndeletedTransactionIDs)
}

// unreadableRecords is storage whose order records can't be read.
type unreadableRecords struct {
	storage.Repository
	err error
}

func (s *unreadableRecords) GetRecord(string) (*storage.ProcessingRecord, error) {
	return nil, s.err
}

// A record that would replace the order's stored one is not saved when the
// stored one can't be read, so its unfinished merge isn't lost.
func TestKeepUnfinishedMerge_UnreadableRecordIsNotOverwritten(t *testing.T) {
	e := newUnfinishedMergeEnv(t)
	require.Error(t, e.sync(t, Options{}))
	e.orch.storage = &unreadableRecords{Repository: e.store, err: errors.New("database is locked")}

	e.orch.recordError(e.order, "again", nil, nil)
	e.orch.recordPending(e.order, "awaiting posting")
	e.orch.recordSuccessWithResult(e.order, e.txSvc.txns["t50"], nil, 0, true, nil, nil)

	record, info := e.record(t)
	assert.Equal(t, "failed", record.Status)
	require.NotNil(t, info)
	assert.True(t, info.UnfinishedMerge)
	assert.Equal(t, []string{"t20"}, info.UndeletedTransactionIDs)
}
