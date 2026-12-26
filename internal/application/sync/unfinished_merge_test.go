package sync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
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
	// splitThenFail applies splits and then reports an error, as when the
	// response is lost after Monarch applied them.
	splitThenFail bool
}

func (s *mergeTxService) UpdateSplits(ctx context.Context, id string, splits []*monarch.TransactionSplit) error {
	err := s.integTxService.UpdateSplits(ctx, id, splits)
	if tx := s.txns[id]; tx != nil && err == nil {
		tx.HasSplits = len(splits) > 0
	}
	if err == nil && s.splitThenFail {
		return errors.New("gateway timeout")
	}
	return err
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
		Categorizer: newTestCategorizer(llm, nil, "test-model"),
	}, store, reconciliationTestLogger())
	runID, err := store.StartSyncRun("Amazon", 14, false)
	require.NoError(t, err)
	// As Run does, so Monarch calls are logged under the run.
	orch.runID = runID
	orch.consolidator.SetRunID(runID)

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

func TestAmazonMissingItems_LeavesPostedChargesUntouched(t *testing.T) {
	testenv.Isolate(t)
	for _, tc := range []struct {
		name string
		opts Options
	}{
		{name: "live"},
		{name: "dry run", opts: Options{DryRun: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUnfinishedMergeEnv(t)
			parsed := *e.order.GetRawData().(*amazonprovider.ParsedOrder)
			parsed.Items = nil
			parsed.Total = 70
			parsed.Subtotal = 50
			parsed.Transactions = []*amazonprovider.ParsedTransaction{parsed.Transactions[0], parsed.Transactions[2]}
			e.order = amazonprovider.NewOrder(&parsed, nil)
			delete(e.txSvc.txns, "t30")
			e.txSvc.undeletable = nil
			var logs bytes.Buffer
			e.orch.consolidator.logger = slog.New(slog.NewTextHandler(&logs, nil))

			err := e.sync(t, tc.opts)

			require.EqualError(t, err, "allocation error: no items to allocate")
			assert.Empty(t, e.txSvc.calls)
			assert.Empty(t, e.txSvc.deleted)
			assert.Empty(t, e.txSvc.splits)
			assert.NotContains(t, logs.String(), "Consolidating transactions")
			snapshots, err := e.store.GetTransactionSnapshots(parsed.ID)
			require.NoError(t, err)
			assert.Empty(t, snapshots)
			require.Contains(t, e.txSvc.txns, "t50")
			require.Contains(t, e.txSvc.txns, "t20")
			assert.InDelta(t, -50, e.txSvc.txns["t50"].Amount, 0.001)
			assert.InDelta(t, -20, e.txSvc.txns["t20"].Amount, 0.001)
		})
	}
}

func TestAmazonMissingItems_KeepsUnfinishedMerge(t *testing.T) {
	testenv.Isolate(t)
	e := newUnfinishedMergeEnv(t)
	require.Error(t, e.sync(t, Options{}))
	_, merge := e.record(t)
	require.NotNil(t, merge)
	require.True(t, merge.UnfinishedMerge)
	require.Equal(t, []string{"t20"}, merge.UndeletedTransactionIDs)

	pricedOrder := e.order
	parsed := *pricedOrder.GetRawData().(*amazonprovider.ParsedOrder)
	parsed.Items = nil
	e.order = amazonprovider.NewOrder(&parsed, nil)
	e.txSvc.undeletable = nil
	e.txSvc.calls = nil
	require.EqualError(t, e.sync(t, Options{}), "allocation error: no items to allocate")
	assert.Empty(t, e.txSvc.calls)
	assert.Equal(t, []string{"t30"}, e.txSvc.deleted)
	require.Contains(t, e.txSvc.txns, "t20")
	assert.InDelta(t, -20, e.txSvc.txns["t20"].Amount, 0.001)
	record, retryMerge := e.record(t)
	assert.Equal(t, "failed", record.Status)
	assert.Equal(t, merge, retryMerge)

	e.order = pricedOrder
	require.NoError(t, e.sync(t, Options{}))
	record, _ = e.record(t)
	assert.Equal(t, "success", record.Status)
	assert.Equal(t, []string{"t30", "t20"}, e.txSvc.deleted)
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

// The stored unfinished merge carries over inside SaveRecord's own write, so a
// failure, a pending record or a dry run keeps it even when the recorder can't
// read the stored record first.
func TestSaveRecord_KeepsUnfinishedMergeWithoutReadingIt(t *testing.T) {
	e := newUnfinishedMergeEnv(t)
	require.Error(t, e.sync(t, Options{}))
	e.orch.storage = &unreadableRecords{Repository: e.store, err: errors.New("database is locked")}

	for name, save := range map[string]func(){
		"failure": func() { e.orch.recordError(e.order, "again", nil, nil) },
		"pending": func() { e.orch.recordPending(e.order, "awaiting posting") },
		"dry run": func() { e.orch.recordSuccessWithResult(e.order, e.txSvc.txns["t50"], nil, true, nil) },
	} {
		save()
		_, info := e.record(t)
		require.NotNil(t, info, name)
		assert.True(t, info.UnfinishedMerge, name)
		assert.Equal(t, []string{"t20"}, info.UndeletedTransactionIDs, name)
	}
}

// otherOrder is a $20 Amazon order charged the same day as the recorded
// leftover t20, for an item the categorizer knows.
func (e *unfinishedMergeEnv) otherOrder() providers.Order {
	date := e.txSvc.txns["t20"].Date.Time
	return amazonprovider.NewOrder(&amazonprovider.ParsedOrder{
		ID: "112-OTHER", Date: date, Total: 20, Subtotal: 20,
		Items:        []*amazonprovider.ParsedOrderItem{{Name: "Milk", Price: 20, Quantity: 1}},
		Transactions: []*amazonprovider.ParsedTransaction{{Date: date, Amount: 20, Type: "charge", Last4: "1234"}},
	}, nil)
}

// run prepares claims and processes orders with them as Orchestrator.Run
// does, and returns each order's error.
func (e *unfinishedMergeEnv) run(t *testing.T, opts Options, orders ...providers.Order) map[string]error {
	t.Helper()
	ctx := context.Background()
	opts.LookbackDays = 14
	var listed []*monarch.Transaction
	for _, id := range []string{"t50", "t30", "t20", "u20"} {
		if tx := e.txSvc.txns[id]; tx != nil {
			listed = append(listed, tx)
		}
	}
	claims, err := e.orch.prepareClaims(ctx, orders, listed, opts)
	require.NoError(t, err)
	e.orch.claims = claims
	defer func() { e.orch.claims = nil }()
	catCategories := []categorizer.Category{{ID: "cat-groc", Name: "Groceries"}, {ID: "cat-elec", Name: "Electronics"}}
	errs := make(map[string]error)
	for _, order := range orders {
		_, _, _, err := e.orch.processClaimedOrder(ctx, claims, order, listed, catCategories, e.cats, opts)
		errs[order.GetID()] = err
	}
	return errs
}

// Regression (#217, review): a failed record claims nothing, so another order
// could match a recorded leftover, here without the merged order even being
// fetched. Recorded charges are held for their order.
func TestUnfinishedMerge_RecordedChargesHeldFromOtherOrders(t *testing.T) {
	e := newUnfinishedMergeEnv(t)
	require.Error(t, e.sync(t, Options{}))
	e.txSvc.calls = nil

	errs := e.run(t, Options{}, e.otherOrder())

	require.NoError(t, errs["112-OTHER"])
	assert.NotContains(t, e.txSvc.calls, "update:t20")
	isProcessed, err := e.store.IsProcessed("112-OTHER")
	require.NoError(t, err)
	assert.False(t, isProcessed)
}

// Regression (#217, review): skipping the merged order in review releases the
// transactions it matched, but its recorded charges stay held.
func TestUnfinishedMerge_HeldThroughReviewSkip(t *testing.T) {
	e := newUnfinishedMergeEnv(t)
	require.Error(t, e.sync(t, Options{}))
	e.txSvc.undeletable = nil
	e.txSvc.calls = nil
	e.orch.amazonHandler.SetReviewer(func(_ context.Context, req handlers.ReviewRequest) (handlers.ReviewDecision, error) {
		if req.Order.GetID() == "112-MERGE" {
			return handlers.ReviewDecision{Action: handlers.ReviewSkip}, nil
		}
		return handlers.ReviewDecision{Action: handlers.ReviewApprove}, nil
	}, handlers.ReviewPolicy{})

	errs := e.run(t, Options{}, e.order, e.otherOrder())

	require.NoError(t, errs["112-MERGE"])
	require.NoError(t, errs["112-OTHER"])
	assert.NotContains(t, e.txSvc.calls, "update:t20")
	assert.Contains(t, e.txSvc.txns, "t20", "skipped, so not deleted either")
	isProcessed, err := e.store.IsProcessed("112-OTHER")
	require.NoError(t, err)
	assert.False(t, isProcessed)
}

// Regression (#217, review): a -force run that merges a synced order's charges
// and fails partway records the merge over the order's success.
func TestUnfinishedMerge_ForceOverSuccessRecordsMerge(t *testing.T) {
	e := newUnfinishedMergeEnv(t)
	require.NoError(t, e.store.SaveRecord(&storage.ProcessingRecord{
		OrderID: e.order.GetID(), Provider: "Amazon", TransactionID: "t0", OrderDate: e.order.GetDate(), ProcessedAt: time.Now(), Status: "success",
	}))

	require.Error(t, e.sync(t, Options{Force: true}))

	record, info := e.record(t)
	assert.Equal(t, "failed", record.Status)
	require.NotNil(t, info)
	assert.Equal(t, []string{"t20"}, info.UndeletedTransactionIDs)

	e.txSvc.undeletable = nil
	require.NoError(t, e.sync(t, Options{Force: true}))
	assert.Equal(t, []string{"t30", "t20"}, e.txSvc.deleted)
}

// A recorded charge that a synced order owns stays that order's: holding it
// would keep the owner from matching its own transaction again under -force.
func TestHoldUnfinishedMerges_LeavesChargesOtherOrdersOwn(t *testing.T) {
	e := newUnfinishedMergeEnv(t)
	require.Error(t, e.sync(t, Options{}))
	require.NoError(t, e.store.SaveRecord(&storage.ProcessingRecord{
		OrderID: "112-OTHER", Provider: "Amazon", TransactionID: "t20", OrderDate: e.order.GetDate(), ProcessedAt: time.Now(), Status: "success",
	}))

	claims, err := e.orch.prepareClaims(context.Background(), nil, nil, Options{LookbackDays: 14})
	require.NoError(t, err)

	assert.False(t, claims.usedFor("112-OTHER")["t20"], "the owner can still match it")
	assert.True(t, claims.usedFor("112-OTHER")["t50"], "the merged transaction is held from others")
	assert.True(t, claims.usedFor(e.order.GetID())["t20"], "the merged order sees another order owns it")
	assert.False(t, claims.usedFor(e.order.GetID())["t50"], "its own hold doesn't block it")
}

// Regression (#217, review): a synced order whose transaction is gone from
// Monarch has a replacement inferred by amount and date. It must not infer a
// recorded leftover of an unfinished merge, even when the merged order isn't
// fetched: the hold is in place before inference.
func TestUnfinishedMerge_RecordedLeftoverIsNotInferredAsReplacement(t *testing.T) {
	e := newUnfinishedMergeEnv(t)
	require.Error(t, e.sync(t, Options{}))
	e.txSvc.calls = nil
	other := e.otherOrder()
	require.NoError(t, e.store.SaveRecord(&storage.ProcessingRecord{
		OrderID: other.GetID(), Provider: "Amazon", TransactionID: "gone20", TransactionAmount: -20,
		OrderDate: other.GetDate(), ProcessedAt: time.Now(), OrderTotal: 20, Status: "success",
	}))

	claims, err := e.orch.prepareClaims(context.Background(), []providers.Order{other}, []*monarch.Transaction{e.txSvc.txns["t50"], e.txSvc.txns["t20"]}, Options{LookbackDays: 14})
	require.NoError(t, err)
	res := claims.resolved[recordedKey{orderID: other.GetID(), transactionID: "gone20"}]
	assert.Equal(t, resolutionWaiting, res.state, "the leftover isn't inferred as its replacement")
	assert.Nil(t, res.transaction)
	assert.False(t, claims.owners["t20"][other.GetID()])
	assert.True(t, claims.usedFor(other.GetID())["t20"], "held for the merged order")
	assert.False(t, claims.usedFor(e.order.GetID())["t20"], "the merged order can still finish its merge")

	e.run(t, Options{}, other)
	record, err := e.store.GetRecord(other.GetID())
	require.NoError(t, err)
	assert.Equal(t, "gone20", record.TransactionID, "no replacement saved")
	assert.NotContains(t, e.txSvc.calls, "update:t20")
}

// Review of #230 (F5): finishing a merge settles the order as a -force rematch
// does. What the merge held for the order but the order didn't take, such as
// the transaction it was matched to before the -force run, is released for
// the run's other orders.
func TestUnfinishedMerge_FinishedMergeReleasesItsHolds(t *testing.T) {
	e := newUnfinishedMergeEnv(t)
	orderID := e.order.GetID()
	require.NoError(t, e.store.SaveRecord(&storage.ProcessingRecord{
		OrderID: orderID, Provider: "Amazon", TransactionID: "t0", OrderDate: e.order.GetDate(), ProcessedAt: time.Now(), Status: "success",
	}))
	require.NoError(t, e.store.ReplaceOrderTransactions(orderID, []storage.OrderTransaction{
		{RunID: e.orch.runID, OrderID: orderID, TransactionID: "t0", Role: "matched", Amount: -100},
	}))
	require.Error(t, e.sync(t, Options{Force: true}))
	e.txSvc.undeletable = nil

	ctx := context.Background()
	opts := Options{LookbackDays: 14}
	listed := []*monarch.Transaction{e.txSvc.txns["t50"], e.txSvc.txns["t20"]}
	claims, err := e.orch.prepareClaims(ctx, []providers.Order{e.order}, listed, opts)
	require.NoError(t, err)
	require.True(t, claims.usedFor("112-OTHER")["t0"], "held while the merge is unfinished")
	e.orch.claims = claims
	defer func() { e.orch.claims = nil }()
	catCategories := []categorizer.Category{{ID: "cat-groc", Name: "Groceries"}, {ID: "cat-elec", Name: "Electronics"}}

	processed, _, _, err := e.orch.processClaimedOrder(ctx, claims, e.order, listed, catCategories, e.cats, opts)

	require.NoError(t, err)
	require.True(t, processed)
	assert.False(t, claims.usedFor("112-OTHER")["t0"], "released once the merge is finished")
	assert.True(t, claims.usedFor("112-OTHER")["t50"], "the order owns its merged transaction")
}

// Regression (#217, review): a -force run that leaves an unfinished merge
// turns the order's success record into a failed one, which claims nothing.
// The order's refund credits stay held for it until the merge is finished.
func TestUnfinishedMerge_RefundCreditsStayHeld(t *testing.T) {
	e := newUnfinishedMergeEnv(t)
	orderID := e.order.GetID()
	require.NoError(t, e.store.SaveRecord(&storage.ProcessingRecord{
		OrderID: orderID, Provider: "Amazon", TransactionID: "t0", OrderDate: e.order.GetDate(), ProcessedAt: time.Now(), Status: "success",
	}))
	require.NoError(t, e.store.ReplaceOrderTransactions(orderID, []storage.OrderTransaction{
		{RunID: e.orch.runID, OrderID: orderID, TransactionID: "t0", Role: "matched", Amount: -100},
		{RunID: e.orch.runID, OrderID: orderID, TransactionID: "r-old", Role: storage.OrderTransactionRoleRefund, Amount: 5},
	}))
	require.NoError(t, e.store.ReplaceOrderTransactions(orderID, []storage.OrderTransaction{
		{RunID: e.orch.runID, OrderID: orderID, TransactionID: "t0", Role: "matched", Amount: -100},
		{RunID: e.orch.runID, OrderID: orderID, TransactionID: "r5", Role: storage.OrderTransactionRoleRefund, Amount: 5},
	}))
	require.Error(t, e.sync(t, Options{Force: true}))
	record, _ := e.record(t)
	require.Equal(t, "failed", record.Status)

	claims, err := e.orch.prepareClaims(context.Background(), nil, nil, Options{LookbackDays: 14})
	require.NoError(t, err)

	assert.True(t, claims.usedFor("112-OTHER")["r5"], "another order can't take the refund credit")
	assert.False(t, claims.usedFor(orderID)["r5"])
	assert.True(t, claims.heldAsRefund["r5"][orderID], "kept through a match without refunds, as storage keeps it")
	assert.False(t, claims.usedFor("112-OTHER")["r-old"], "a superseded credit isn't the order's any more")
}

// Regression (#217, review): Monarch applied the split but itemize got an
// error, so the merge was recorded as unfinished with nothing left to delete.
// The next sync confirms the split is the one itemize sent and records the
// order, without writing the split again; it used to skip the order forever.
func TestUnfinishedMerge_SplitThatLandedIsRecorded(t *testing.T) {
	e := newUnfinishedMergeEnv(t)
	e.txSvc.undeletable = nil
	e.txSvc.splitThenFail = true
	require.Error(t, e.sync(t, Options{}))
	record, info := e.record(t)
	require.Equal(t, "failed", record.Status)
	require.NotNil(t, info)
	require.True(t, info.UnfinishedMerge)
	require.Empty(t, info.UndeletedTransactionIDs)

	e.txSvc.splitThenFail = false
	e.txSvc.calls = nil
	require.NoError(t, e.sync(t, Options{}))

	record, info = e.record(t)
	assert.Equal(t, "success", record.Status)
	assert.Equal(t, "t50", record.TransactionID)
	assert.True(t, info == nil || !info.UnfinishedMerge, "the merge is finished")
	assert.NotContains(t, e.txSvc.calls, "update_splits:t50", "the split isn't written again")
	ids, err := e.store.UnfinishedMergeOrderIDs()
	require.NoError(t, err)
	assert.Empty(t, ids)
}

// A split that isn't the one itemize sent, such as one the user edited, is
// left alone and the order stays unfinished.
func TestUnfinishedMerge_SplitNotItemizesIsLeftAlone(t *testing.T) {
	e := newUnfinishedMergeEnv(t)
	e.txSvc.undeletable = nil
	e.txSvc.splitThenFail = true
	require.Error(t, e.sync(t, Options{}))
	e.txSvc.splitThenFail = false
	e.txSvc.splits["t50"] = []*monarch.TransactionSplit{
		{ID: "t50-sp-1", Amount: -70, Category: &monarch.TransactionCategory{ID: "cat-groc"}},
		{ID: "t50-sp-2", Amount: -30, Category: &monarch.TransactionCategory{ID: "cat-elec"}},
	}
	e.txSvc.calls = nil

	_ = e.sync(t, Options{})

	record, info := e.record(t)
	assert.NotEqual(t, "success", record.Status)
	require.NotNil(t, info)
	assert.True(t, info.UnfinishedMerge)
	assert.NotContains(t, e.txSvc.calls, "update_splits:t50")
}

// A split on the merged transaction can't finish a merge that still has
// charges to delete: the leftovers would stay counted twice. Such an order is
// left to the handler, which holds the set and skips it. (itemize sends no
// split before the deletes succeed; this guards a split made some other way.)
func TestUnfinishedMerge_SplitWithLeftoversIsNotRecorded(t *testing.T) {
	e := newUnfinishedMergeEnv(t)
	require.Error(t, e.sync(t, Options{}))
	_, info := e.record(t)
	require.Equal(t, []string{"t20"}, info.UndeletedTransactionIDs)
	sent := []*monarch.TransactionSplit{{Amount: -100, CategoryID: "cat-groc", Notes: "Groceries"}}
	request, err := json.Marshal(sent)
	require.NoError(t, err)
	require.NoError(t, e.store.LogAPICall(&storage.APICall{
		RunID: e.orch.runID, OrderID: e.order.GetID(), TransactionID: "t50",
		Method: "Transactions.UpdateSplits", Phase: "intent", RequestJSON: string(request),
	}))
	e.txSvc.splits["t50"] = []*monarch.TransactionSplit{{ID: "t50-sp-1", Amount: -100, CategoryID: "cat-groc", Notes: "Groceries"}}
	e.txSvc.txns["t50"].HasSplits = true
	e.txSvc.undeletable = nil
	e.txSvc.calls = nil

	_ = e.sync(t, Options{})

	record, info := e.record(t)
	assert.NotEqual(t, "success", record.Status)
	require.NotNil(t, info)
	assert.Equal(t, []string{"t20"}, info.UndeletedTransactionIDs)
	assert.Contains(t, e.txSvc.txns, "t20", "nothing deleted while the merged transaction has splits")
}

// Review (#217): Monarch's Get follows a recorded ID to the transaction that
// replaced it, and the next sync finishes the merge with that one.
func TestUnfinishedMerge_RedirectedLeftoverIsDeleted(t *testing.T) {
	e := newUnfinishedMergeEnv(t)
	require.Error(t, e.sync(t, Options{}))
	e.txSvc.undeletable = nil
	posted := *e.txSvc.txns["t20"]
	posted.ID = "t20b"
	delete(e.txSvc.txns, "t20")
	e.txSvc.txns["t20b"] = &posted
	e.txSvc.redirects = map[string]string{"t20": "t20b"}

	require.NoError(t, e.sync(t, Options{}))

	assert.Equal(t, []string{"t30", "t20b"}, e.txSvc.deleted)
	assert.Len(t, e.txSvc.splits["t50"], 2)
	record, _ := e.record(t)
	assert.Equal(t, "success", record.Status)
}

// Review (#217): the refund credit kept with a failed -force merge posts under
// a new ID while the order isn't fetched. The posted credit is held too.
func TestUnfinishedMerge_PostedRefundCreditIsHeld(t *testing.T) {
	e := newUnfinishedMergeEnv(t)
	orderID := e.order.GetID()
	require.NoError(t, e.store.SaveRecord(&storage.ProcessingRecord{
		OrderID: orderID, Provider: "Amazon", TransactionID: "t0", OrderDate: e.order.GetDate(), ProcessedAt: time.Now(), Status: "success",
	}))
	require.NoError(t, e.store.ReplaceOrderTransactions(orderID, []storage.OrderTransaction{
		{RunID: e.orch.runID, OrderID: orderID, TransactionID: "t0", Role: "matched", Amount: -100},
		{RunID: e.orch.runID, OrderID: orderID, TransactionID: "r5", Role: storage.OrderTransactionRoleRefund, Amount: 5},
	}))
	require.Error(t, e.sync(t, Options{Force: true}))
	posted := &monarch.Transaction{ID: "r5posted", Amount: 5, Date: e.txSvc.txns["t50"].Date, Merchant: e.txSvc.txns["t50"].Merchant}
	e.txSvc.txns["r5posted"] = posted
	e.txSvc.redirects = map[string]string{"r5": "r5posted"}

	claims, err := e.orch.prepareClaims(context.Background(), nil, []*monarch.Transaction{posted}, Options{LookbackDays: 14})
	require.NoError(t, err)

	assert.True(t, claims.usedFor("112-OTHER")["r5posted"], "another order can't take the posted credit")
	assert.True(t, claims.heldAsRefund["r5posted"][orderID])
	assert.False(t, claims.usedFor(orderID)["r5posted"])

	require.NoError(t, e.store.SaveRecord(&storage.ProcessingRecord{
		OrderID: "112-OTHER", Provider: "Amazon", TransactionID: "r5posted", OrderDate: e.order.GetDate(), ProcessedAt: time.Now(), Status: "success",
	}))
	claims, err = e.orch.prepareClaims(context.Background(), nil, []*monarch.Transaction{posted}, Options{LookbackDays: 14})
	require.NoError(t, err)
	assert.False(t, claims.usedFor("112-OTHER")["r5posted"], "a posted credit another order owns stays that order's")
}

// failingMergeStore fails the reads holdUnfinishedMerges makes.
type failingMergeStore struct {
	storage.Repository
	listErr, recordErr, rowsErr error
}

func (s *failingMergeStore) UnfinishedMergeOrderIDs() ([]string, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.Repository.UnfinishedMergeOrderIDs()
}

func (s *failingMergeStore) GetRecord(orderID string) (*storage.ProcessingRecord, error) {
	if s.recordErr != nil {
		return nil, s.recordErr
	}
	return s.Repository.GetRecord(orderID)
}

func (s *failingMergeStore) GetOrderTransactions(orderID string) ([]storage.OrderTransaction, error) {
	if s.rowsErr != nil {
		return nil, s.rowsErr
	}
	return s.Repository.GetOrderTransactions(orderID)
}

// An unfinished merge whose transactions can't be read stops the run before
// any order matches: without its holds, another order could take one.
func TestHoldUnfinishedMerges_UnreadableMergeStopsTheRun(t *testing.T) {
	failure := errors.New("database is locked")
	for name, setup := range map[string]func(e *unfinishedMergeEnv){
		"merge list": func(e *unfinishedMergeEnv) {
			e.orch.storage = &failingMergeStore{Repository: e.store, listErr: failure}
		},
		"merge record": func(e *unfinishedMergeEnv) {
			e.orch.storage = &failingMergeStore{Repository: e.store, recordErr: failure}
		},
		"order rows": func(e *unfinishedMergeEnv) {
			e.orch.storage = &failingMergeStore{Repository: e.store, rowsErr: failure}
		},
		"Monarch lookup": func(e *unfinishedMergeEnv) { e.txSvc.getErrs = map[string]error{"t20": failure} },
	} {
		t.Run(name, func(t *testing.T) {
			e := newUnfinishedMergeEnv(t)
			require.Error(t, e.sync(t, Options{}))
			setup(e)

			claims, err := e.orch.prepareClaims(context.Background(), nil, []*monarch.Transaction{e.txSvc.txns["t50"]}, Options{LookbackDays: 14})

			require.ErrorIs(t, err, failure)
			assert.Nil(t, claims)
		})
	}
}

// Review (#217): the merged transaction's amount was changed after the merge
// left t20 undeleted. The next sync stops rather than match afresh, keeping
// the record of t20 and writing nothing.
func TestUnfinishedMerge_ChangedMergedAmountKeepsTheRecord(t *testing.T) {
	e := newUnfinishedMergeEnv(t)
	require.Error(t, e.sync(t, Options{}))
	e.txSvc.undeletable = nil
	e.txSvc.txns["t50"].Amount = -80

	err := e.sync(t, Options{})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "t20")
	record, info := e.record(t)
	assert.Equal(t, "failed", record.Status)
	require.NotNil(t, info)
	assert.True(t, info.UnfinishedMerge)
	assert.Equal(t, []string{"t20"}, info.UndeletedTransactionIDs)
	assert.Equal(t, []string{"t30"}, e.txSvc.deleted)
	assert.Empty(t, e.txSvc.splits)
}

// A recorded leftover missing from the run's list can't be checked without a
// Monarch client: the order fails, nothing is written, and the record stays.
func TestUnfinishedMerge_NoMonarchClientKeepsTheRecord(t *testing.T) {
	e := newUnfinishedMergeEnv(t)
	require.Error(t, e.sync(t, Options{}))
	e.txSvc.undeletable = nil
	e.orch.reconciliationClient = nil

	err := e.sync(t, Options{}, "t20")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "no Monarch client")
	assert.Equal(t, []string{"t30"}, e.txSvc.deleted)
	assert.Empty(t, e.txSvc.splits)
	record, info := e.record(t)
	assert.Equal(t, "failed", record.Status)
	require.NotNil(t, info)
	assert.Equal(t, []string{"t20"}, info.UndeletedTransactionIDs)
}

// Review (#217): -force skips split recovery, but a split that landed for an
// unfinished merge is still recognized: the handler would skip the order as
// already split, and its holds would stay forever. A split that isn't the one
// itemize logged sending is still left alone.
func TestUnfinishedMerge_SplitThatLandedIsRecordedUnderForce(t *testing.T) {
	e := newUnfinishedMergeEnv(t)
	e.txSvc.undeletable = nil
	e.txSvc.splitThenFail = true
	require.Error(t, e.sync(t, Options{Force: true}))
	_, info := e.record(t)
	require.NotNil(t, info)
	require.True(t, info.UnfinishedMerge)
	require.Empty(t, info.UndeletedTransactionIDs)

	e.txSvc.splitThenFail = false
	e.txSvc.calls = nil
	require.NoError(t, e.sync(t, Options{Force: true}))

	record, info := e.record(t)
	assert.Equal(t, "success", record.Status)
	assert.Equal(t, "t50", record.TransactionID)
	assert.True(t, info == nil || !info.UnfinishedMerge, "the merge is finished")
	assert.NotContains(t, e.txSvc.calls, "update_splits:t50", "the split isn't written again")
}

// Review of #230 (F3): each provider holds only its own unfinished merges.
// Another provider's orders don't match that provider's charges, and a failed
// lookup of one of its charges would stop this provider's run.
func TestHoldUnfinishedMerges_LeavesAnotherProvidersMerge(t *testing.T) {
	e := newUnfinishedMergeEnv(t)
	record := &storage.ProcessingRecord{OrderID: "W-1", Provider: "Walmart", OrderDate: e.order.GetDate(), ProcessedAt: time.Now(), Status: "failed"}
	require.NoError(t, record.SetMultiDeliveryInfo(&storage.MultiDeliveryInfo{UnfinishedMerge: true, ConsolidatedTransactionID: "t50", UndeletedTransactionIDs: []string{"t20"}, MergedTotal: 70}))
	require.NoError(t, e.store.SaveRecord(record))
	e.txSvc.getErrs = map[string]error{"t50": errors.New("bad gateway"), "t20": errors.New("bad gateway")}

	claims, err := e.orch.prepareClaims(context.Background(), nil, nil, Options{LookbackDays: 14})
	require.NoError(t, err)

	assert.False(t, claims.usedFor(e.order.GetID())["t20"])
	assert.False(t, claims.usedFor(e.order.GetID())["t50"])
}

// Review of #230 (F3): a recorded merge with nothing left in Monarch (the
// merged transaction and every recorded leftover are gone, as when the user
// cleaned up by hand) is cleared, so it no longer holds anything or makes
// every run look it up. While anything is left, or in a dry run, it stays.
func TestHoldUnfinishedMerges_ClearsAMergeWithNothingLeft(t *testing.T) {
	for name, tc := range map[string]struct {
		gone   []string
		credit bool // the order still has a refund credit in Monarch
		dryRun bool
		kept   bool
	}{
		"nothing left":           {gone: []string{"t50", "t20"}},
		"only the refund credit": {gone: []string{"t50", "t20"}, credit: true},
		"dry run":                {gone: []string{"t50", "t20"}, dryRun: true, kept: true},
		"leftover left":          {gone: []string{"t50"}, kept: true},
		"merged left":            {gone: []string{"t20"}, kept: true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newUnfinishedMergeEnv(t)
			require.Error(t, e.sync(t, Options{}))
			for _, id := range tc.gone {
				delete(e.txSvc.txns, id)
			}
			if tc.credit {
				e.txSvc.txns["r5"] = &monarch.Transaction{ID: "r5", Amount: 5, Date: monarch.Date{Time: e.order.GetDate()}}
				require.NoError(t, e.store.ReplaceOrderTransactions(e.order.GetID(), []storage.OrderTransaction{
					{RunID: e.orch.runID, OrderID: e.order.GetID(), TransactionID: "r5", Role: storage.OrderTransactionRoleRefund, Amount: 5},
				}))
			}

			_, err := e.orch.prepareClaims(context.Background(), nil, nil, Options{LookbackDays: 14, DryRun: tc.dryRun})
			require.NoError(t, err)

			ids, err := e.store.UnfinishedMergeOrderIDs()
			require.NoError(t, err)
			if tc.kept {
				assert.Equal(t, []string{e.order.GetID()}, ids)
			} else {
				assert.Empty(t, ids)
				record, _ := e.record(t)
				assert.Equal(t, "failed", record.Status)
			}
		})
	}
}

// Review of #230 (F3): only a sync that fetches the order finishes its merge,
// so one whose order is older than the sync window would hold its charges
// unseen. Each run warns about it, naming what is left and how to finish it.
func TestHoldUnfinishedMerges_WarnsAboutAMergeOutsideTheWindow(t *testing.T) {
	e := newUnfinishedMergeEnv(t) // the order is 3 days old
	require.Error(t, e.sync(t, Options{}))
	var logs bytes.Buffer
	e.orch.logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))

	_, err := e.orch.prepareClaims(context.Background(), nil, nil, Options{LookbackDays: 14})
	require.NoError(t, err)
	_, err = e.orch.prepareClaims(context.Background(), []providers.Order{e.order}, nil, Options{LookbackDays: 1})
	require.NoError(t, err)
	_, err = e.orch.prepareClaims(context.Background(), nil, nil, Options{})
	require.NoError(t, err)
	assert.NotContains(t, logs.String(), e.order.GetID(), "no warning inside the window, for a fetched order, or without a window")

	claims, err := e.orch.prepareClaims(context.Background(), nil, nil, Options{LookbackDays: 1})
	require.NoError(t, err)
	out := logs.String()
	for _, want := range []string{e.order.GetID(), "t50", "t20", "-days"} {
		assert.Contains(t, out, want)
	}
	assert.True(t, claims.usedFor(e.otherOrder().GetID())["t20"], "its charges are still held")
}

// Review (#217): the record keeps each leftover's amount, and a leftover that
// Monarch has since corrected, into a credit or to another amount, isn't
// deleted by the next sync.
func TestUnfinishedMerge_CorrectedLeftoverIsNotDeleted(t *testing.T) {
	for name, corrected := range map[string]float64{"credit": 20, "another amount": -15} {
		t.Run(name, func(t *testing.T) {
			e := newUnfinishedMergeEnv(t)
			require.Error(t, e.sync(t, Options{}))
			_, info := e.record(t)
			require.NotNil(t, info)
			assert.Equal(t, map[string]float64{"t20": -20}, info.UndeletedAmounts)

			e.txSvc.undeletable = nil
			e.txSvc.txns["t20"].Amount = corrected

			require.Error(t, e.sync(t, Options{}))

			assert.Equal(t, []string{"t30"}, e.txSvc.deleted, "t20 is left for the user")
			assert.Empty(t, e.txSvc.splits)
			_, info = e.record(t)
			require.NotNil(t, info)
			assert.True(t, info.UnfinishedMerge)
		})
	}
}
