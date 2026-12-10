package sync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	amazongo "github.com/eshaffer321/amazon-go"
	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	"github.com/eshaffer321/itemize/internal/application/sync/handlers"
	"github.com/eshaffer321/itemize/internal/application/undo"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// claimFixture syncs $110 orders that only their dates tell apart.
type claimFixture struct {
	t      *testing.T
	store  *storage.Storage
	txSvc  *integTxService
	client *monarch.Client
	prov   *integProvider
	orch   *Orchestrator
	date   time.Time
}

func newClaimFixture(t *testing.T) *claimFixture {
	t.Helper()
	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "itemize.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	f := &claimFixture{
		t: t, store: store,
		date: time.Now().UTC().AddDate(0, 0, -4).Truncate(24 * time.Hour),
		prov: &integProvider{name: "homedepot", display: "Home Depot"},
		txSvc: &integTxService{
			categories: []*monarch.TransactionCategory{{ID: "cat-tools", Name: "Tools", Group: &monarch.CategoryGroup{Type: "expense"}}},
			splits:     map[string][]*monarch.TransactionSplit{},
			txns:       map[string]*monarch.Transaction{},
			redirects:  map[string]string{},
			getErrs:    map[string]error{},
		},
	}
	f.client = &monarch.Client{Transactions: f.txSvc}
	llm := &stubLLMChat{response: `{"categorizations":[{"item_name":"Drill","category_id":"cat-tools","category_name":"Tools","confidence":0.95}]}`}
	f.orch = NewOrchestrator(f.prov, &clients.Clients{
		Monarch:     f.client,
		Categorizer: categorizer.NewCategorizer(llm, nil, "test-model"),
	}, store, reconciliationTestLogger())
	return f
}

func (f *claimFixture) addTx(id string, day int, pending bool) {
	f.txSvc.txns[id] = &monarch.Transaction{
		ID: id, Date: monarch.Date{Time: f.date.AddDate(0, 0, day)}, Amount: -110, Pending: pending,
		Merchant: &monarch.Merchant{Name: "The Home Depot"},
	}
}

// post replaces a pending transaction with a posted one under a new ID.
func (f *claimFixture) post(pendingID, postedID string, day int, redirect bool) {
	delete(f.txSvc.txns, pendingID)
	f.addTx(postedID, day, false)
	if redirect {
		f.txSvc.redirects[pendingID] = postedID
	}
}

func (f *claimFixture) order(id string, day int) providers.Order {
	return &mockSimpleOrder{
		id: id, date: f.date.AddDate(0, 0, day), total: 110, subtotal: 110, providerName: "homedepot",
		items: []providers.OrderItem{&mockOrderItem{name: "Drill", price: 110, quantity: 1}},
	}
}

func (f *claimFixture) sync(opts Options, orders ...providers.Order) *Result {
	f.t.Helper()
	f.prov.orders, f.txSvc.calls = orders, nil
	opts.LookbackDays = 14
	res, err := f.orch.Run(context.Background(), opts)
	require.NoError(f.t, err)
	require.Empty(f.t, res.Errors)
	return res
}

func (f *claimFixture) undo(orderID string) *undo.Plan {
	f.t.Helper()
	f.txSvc.calls = nil
	svc := &undo.Service{Monarch: clients.NewMonarchAdapter(f.client, clients.MonarchAdapterOptions{}), Store: f.store}
	plan, err := svc.Plan(context.Background(), undo.Options{OrderID: orderID})
	require.NoError(f.t, err)
	_, err = svc.Apply(context.Background(), plan)
	require.NoError(f.t, err)
	return plan
}

// owner returns the transaction a synced order owns, or "" if it is not synced.
func (f *claimFixture) owner(orderID string) string {
	f.t.Helper()
	rec, err := f.store.GetRecord(orderID)
	require.NoError(f.t, err)
	if rec == nil || rec.DryRun || (rec.Status != "success" && rec.Status != provisionalStatus) {
		return ""
	}
	return rec.TransactionID
}

// saveSynced stores a synced order without running a sync, for states that only
// earlier versions could produce.
func (f *claimFixture) saveSynced(orderID, txID string, day int) {
	f.t.Helper()
	runID, err := f.store.StartSyncRun("Home Depot", 14, false)
	require.NoError(f.t, err)
	require.NoError(f.t, f.store.SaveRecord(&storage.ProcessingRecord{
		RunID: runID, OrderID: orderID, Provider: "homedepot", TransactionID: txID, TransactionAmount: -110,
		OrderDate: f.date.AddDate(0, 0, day), ProcessedAt: time.Now(), OrderTotal: 110,
		Status: "success", CategoryID: "cat-tools", CategoryName: "Tools",
	}))
	require.NoError(f.t, f.store.SaveOrderTransaction(&storage.OrderTransaction{
		RunID: runID, OrderID: orderID, TransactionID: txID, Role: "matched", Amount: -110,
	}))
	f.txSvc.txns[txID].Category = f.txSvc.categories[0]
}

func reportFor(t *testing.T, res *Result, orderID string) OrderReport {
	t.Helper()
	for _, r := range res.OrderReports {
		if r.OrderID == orderID {
			return r
		}
	}
	require.Failf(t, "no report", "order %s", orderID)
	return OrderReport{}
}

// Case 1: NEW has no transaction yet and is listed first, as providers do.
func TestClaims_NewOrderDoesNotTakeSyncedOrdersTransaction(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("TX-OLD", 0, false)
	f.sync(Options{}, f.order("OLD", 0))
	require.Equal(t, "TX-OLD", f.owner("OLD"))

	f.sync(Options{}, f.order("NEW", 3), f.order("OLD", 0))
	assert.Empty(t, f.owner("NEW"))
	assert.Empty(t, f.txSvc.calls)

	f.addTx("TX-NEW", 3, false)
	f.sync(Options{}, f.order("NEW", 3), f.order("OLD", 0))
	assert.Equal(t, "TX-NEW", f.owner("NEW"))
	assert.Equal(t, "TX-OLD", f.owner("OLD"))
}

// Case 2: OLD's pending transaction posted under an ID that no record names.
func TestClaims_NewOrderDoesNotTakePostedReplacement(t *testing.T) {
	for name, redirect := range map[string]bool{"Monarch redirects the old ID": true, "old ID is not found": false} {
		t.Run(name, func(t *testing.T) {
			f := newClaimFixture(t)
			f.addTx("PENDING", 0, true)
			f.sync(Options{}, f.order("OLD", 0))
			f.post("PENDING", "POSTED", 1, redirect)

			f.sync(Options{}, f.order("NEW", 3), f.order("OLD", 0))
			assert.Equal(t, "POSTED", f.owner("OLD"))
			assert.Empty(t, f.owner("NEW"))
		})
		t.Run(name+", old order not fetched", func(t *testing.T) {
			f := newClaimFixture(t)
			f.addTx("PENDING", 0, true)
			f.sync(Options{}, f.order("OLD", 0))
			f.post("PENDING", "POSTED", 1, redirect)

			f.sync(Options{}, f.order("NEW", 3))
			assert.Empty(t, f.owner("NEW"))
			f.sync(Options{}, f.order("OLD", 0))
			assert.Equal(t, "POSTED", f.owner("OLD"))
		})
		t.Run(name+", both transactions posted", func(t *testing.T) {
			f := newClaimFixture(t)
			f.addTx("PENDING", 0, true)
			f.sync(Options{}, f.order("OLD", 0))
			f.post("PENDING", "POSTED", 1, redirect)
			f.addTx("TX-NEW", 3, false)

			f.sync(Options{}, f.order("NEW", 3), f.order("OLD", 0))
			assert.Equal(t, "POSTED", f.owner("OLD"))
			assert.Equal(t, "TX-NEW", f.owner("NEW"))
		})
	}
}

// Case 3: a match given up through undo or -force no longer claims anything.
func TestClaims_GivenUpMatchIsFree(t *testing.T) {
	for _, how := range []string{"undo", "force"} {
		t.Run(how, func(t *testing.T) {
			f := newClaimFixture(t)
			f.addTx("TX-OLD", 0, false)
			f.sync(Options{}, f.order("NEW", 3))
			require.Equal(t, "TX-OLD", f.owner("NEW"))

			if how == "undo" {
				f.undo("NEW")
			}
			f.addTx("TX-NEW", 3, false)
			f.sync(Options{Force: how == "force"}, f.order("NEW", 3))
			require.Equal(t, "TX-NEW", f.owner("NEW"))

			// NEW is not fetched here, so only storage can tell that TX-OLD is free.
			f.sync(Options{}, f.order("OLD", 0))
			assert.Equal(t, "TX-OLD", f.owner("OLD"))
		})
	}
}

// Case 3: dropping NEW's out-of-date claim must not drop OLD's valid claim on
// the same transaction, whether or not OLD is fetched.
func TestClaims_OutOfDateRowDoesNotReleaseAnotherOrdersClaim(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("TX-OLD", 0, false)
	f.sync(Options{}, f.order("NEW", 3))
	f.undo("NEW")
	f.addTx("TX-NEW", 3, false)
	f.sync(Options{}, f.order("NEW", 3))
	f.sync(Options{}, f.order("OLD", 0))
	require.Equal(t, "TX-OLD", f.owner("OLD"))

	f.sync(Options{}, f.order("THIRD", 1), f.order("NEW", 3))
	assert.Empty(t, f.owner("THIRD"))
	assert.Empty(t, f.txSvc.calls)
	f.sync(Options{Force: true}, f.order("NEW", 0)) // closest to TX-OLD by date
	assert.Equal(t, "TX-NEW", f.owner("NEW"))
}

// Case 4: refund credits and already-split rows stay reserved while current.
func TestClaims_SecondaryTransactionsStayReserved(t *testing.T) {
	for _, role := range []string{"refund", "reconciled"} {
		t.Run(role, func(t *testing.T) {
			f := newClaimFixture(t)
			f.addTx("PENDING", 0, true)
			f.sync(Options{}, f.order("OLD", 0))
			f.addTx("SECOND", 1, false)
			require.NoError(t, f.store.SaveOrderTransaction(&storage.OrderTransaction{OrderID: "OLD", TransactionID: "SECOND", Role: role, Amount: -110}))

			f.sync(Options{}, f.order("NEW", 1), f.order("OLD", 0))
			assert.Empty(t, f.owner("NEW"))

			// Reconciling the main transaction keeps the other one.
			f.post("PENDING", "POSTED", 0, true)
			f.sync(Options{}, f.order("OLD", 0))
			require.Equal(t, "POSTED", f.owner("OLD"))
			f.sync(Options{}, f.order("NEW", 1))
			assert.Empty(t, f.owner("NEW"))
		})
	}
}

// Case 4: a secondary transaction can also post under a new ID.
func TestClaims_SecondaryTransactionFollowsRedirect(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("TX-OLD", 0, false)
	f.sync(Options{}, f.order("OLD", 0))
	require.NoError(t, f.store.SaveOrderTransaction(&storage.OrderTransaction{OrderID: "OLD", TransactionID: "CREDIT-PENDING", Role: "refund", Amount: -110}))
	f.post("CREDIT-PENDING", "CREDIT", 1, true)

	f.sync(Options{}, f.order("NEW", 1), f.order("OLD", 0))
	assert.Empty(t, f.owner("NEW"))
	f.sync(Options{}, f.order("NEW", 1)) // the new ID was saved
	assert.Empty(t, f.owner("NEW"))
}

// Case 5: the order without a redirect must not take the other one's
// transaction, whichever is listed first.
func TestClaims_TwoProvisionalOrdersBothResolve(t *testing.T) {
	// Synced orders are looked up by ID, fetched ones as listed. Try both ways.
	for _, ids := range [][2]string{{"A", "B"}, {"B", "A"}} {
		for _, reversed := range []bool{false, true} {
			t.Run(fmt.Sprintf("redirected %s, reversed=%t", ids[0], reversed), func(t *testing.T) {
				f := newClaimFixture(t)
				redirected, gone := f.order(ids[0], 0), f.order(ids[1], 1)
				f.addTx("PENDING-1", 0, true)
				f.sync(Options{}, redirected)
				f.addTx("PENDING-2", 1, true)
				f.sync(Options{}, redirected, gone)
				require.Equal(t, "PENDING-2", f.owner(ids[1]))

				orders := []providers.Order{redirected, gone}
				if reversed {
					orders[0], orders[1] = orders[1], orders[0]
				}
				f.post("PENDING-1", "POSTED-1", 1, true) // as close to the other order's date as it gets
				delete(f.txSvc.txns, "PENDING-2")
				f.sync(Options{}, orders...)
				assert.Equal(t, "POSTED-1", f.owner(ids[0]))
				assert.Equal(t, "PENDING-2", f.owner(ids[1]))

				f.addTx("POSTED-2", 1, false)
				f.sync(Options{}, orders...)
				assert.Equal(t, "POSTED-2", f.owner(ids[1]))
			})
		}
	}
}

// Case 5: a failed read only delays the orders involved.
func TestClaims_FailedReadDoesNotLoseTransaction(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING-A", 0, true)
	f.sync(Options{}, f.order("A", 0))
	f.addTx("PENDING-B", 1, true)
	f.sync(Options{}, f.order("B", 1))
	f.post("PENDING-A", "POSTED-A", 1, true)
	delete(f.txSvc.txns, "PENDING-B")
	f.txSvc.getErrs["PENDING-A"] = errors.New("temporary failure")

	all := []providers.Order{f.order("NEW", 2), f.order("B", 1), f.order("A", 0)}
	f.sync(Options{}, all...)
	assert.Empty(t, f.txSvc.calls, "nothing may take POSTED-A while its order is unresolved")

	delete(f.txSvc.getErrs, "PENDING-A")
	f.addTx("POSTED-B", 1, false)
	f.addTx("TX-NEW", 2, false)
	f.sync(Options{}, all...)
	assert.Equal(t, "POSTED-A", f.owner("A"))
	assert.Equal(t, "POSTED-B", f.owner("B"))
	assert.Equal(t, "TX-NEW", f.owner("NEW"))
}

// Case 5: two accounts of a retailer in one `itemize sync`, live and dry-run.
func TestClaims_TwoAccountsResolveBeforeMatching(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING-A", 0, true)
	f.sync(Options{}, f.order("A", 0))
	f.addTx("PENDING-B", 1, true)
	f.sync(Options{}, f.order("B", 1))
	f.post("PENDING-A", "POSTED-A", 1, false)
	f.post("PENDING-B", "POSTED-B", 1, true)

	for _, dryRun := range []bool{true, false} {
		claims := NewTransactionClaims()
		first := f.sync(Options{DryRun: dryRun, Claims: claims}, f.order("NEW", 3), f.order("A", 0))
		second := f.sync(Options{DryRun: dryRun, Claims: claims}, f.order("B", 1))
		assert.Equal(t, "POSTED-A", reportFor(t, first, "A").TransactionID)
		assert.Equal(t, "POSTED-B", reportFor(t, second, "B").TransactionID)
		assert.Equal(t, OutcomePending, reportFor(t, first, "NEW").Outcome)
	}
	assert.Equal(t, "POSTED-A", f.owner("A"))
	assert.Equal(t, "POSTED-B", f.owner("B"))
}

// A dry run saves nothing, so accounts share what earlier ones matched.
func TestClaims_DryRunMatchIsSharedAcrossAccounts(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("TX", 0, false)
	claims := NewTransactionClaims()
	first := f.sync(Options{DryRun: true, Claims: claims}, f.order("A", 0))
	second := f.sync(Options{DryRun: true, Claims: claims}, f.order("B", 0))
	assert.Equal(t, OutcomeProcessed, reportFor(t, first, "A").Outcome)
	assert.Equal(t, OutcomePending, reportFor(t, second, "B").Outcome)
}

// Case 6: undoing OLD must leave the transaction that OTHER owns unchanged.
func TestClaims_UndoLeavesAnotherOrdersTransaction(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING", 0, true)
	f.sync(Options{}, f.order("OLD", 0))
	f.post("PENDING", "POSTED", 1, true)
	f.saveSynced("OTHER", "POSTED", 1)

	plan := f.undo("OLD")
	require.Len(t, plan.Actions, 1)
	assert.Equal(t, undo.ActionOwnedByOtherOrder, plan.Actions[0].Kind)
	assert.Empty(t, f.txSvc.calls)
	assert.Empty(t, f.owner("OLD"))
	assert.Equal(t, "POSTED", f.owner("OTHER"))
}

// When another order already owns the posted transaction, the sync writes
// nothing, says why, and the recovery it names works.
func TestClaims_RedirectToAnotherOrdersTransactionIsReported(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING", 0, true)
	f.sync(Options{}, f.order("OLD", 0))
	f.post("PENDING", "POSTED", 1, true)
	f.saveSynced("OTHER", "POSTED", 1)

	res := f.sync(Options{}, f.order("OTHER", 1), f.order("OLD", 0))
	assert.Empty(t, f.txSvc.calls)
	rep := reportFor(t, res, "OLD")
	assert.Equal(t, OutcomeSkipped, rep.Outcome)
	assert.Contains(t, rep.Reason, "itemize undo OTHER")

	f.undo("OTHER")
	f.addTx("TX-OTHER", 1, false)
	f.sync(Options{}, f.order("OTHER", 1), f.order("OLD", 0))
	assert.Equal(t, "POSTED", f.owner("OLD"))
	assert.Equal(t, "TX-OTHER", f.owner("OTHER"))
}

// Earlier versions could record one transaction for two orders.
func TestClaims_SharedTransactionIsReportedAndRecoverable(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("TX-OLD", 0, false)
	f.saveSynced("OLD", "TX-OLD", 0)
	f.saveSynced("NEW", "TX-OLD", 3)
	f.addTx("TX-NEW", 3, false)

	res := f.sync(Options{}, f.order("NEW", 3), f.order("OLD", 0))
	assert.Empty(t, f.txSvc.calls)
	assert.Contains(t, reportFor(t, res, "NEW").Reason, "itemize undo OLD")
	assert.Contains(t, reportFor(t, res, "OLD").Reason, "itemize undo NEW")

	f.undo("NEW")
	f.undo("OLD")
	f.sync(Options{}, f.order("NEW", 3), f.order("OLD", 0))
	assert.Equal(t, "TX-NEW", f.owner("NEW"))
	assert.Equal(t, "TX-OLD", f.owner("OLD"))
}

// Two replacements that fit equally well are not guessed at. The report names a
// recovery that works.
func TestClaims_AmbiguousReplacementIsReportedAndRecoverable(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING", 0, true)
	f.sync(Options{}, f.order("OLD", 0))
	f.post("PENDING", "POSTED-1", 1, false)
	f.addTx("POSTED-2", 1, false)

	res := f.sync(Options{}, f.order("NEW", 1), f.order("OLD", 0))
	assert.Empty(t, f.txSvc.calls)
	assert.Contains(t, reportFor(t, res, "OLD").Reason, "itemize undo OLD")

	f.undo("OLD")
	f.sync(Options{}, f.order("NEW", 1), f.order("OLD", 0))
	assert.ElementsMatch(t, []string{"POSTED-1", "POSTED-2"}, []string{f.owner("NEW"), f.owner("OLD")})
}

// Case 7: the first account's run must not block the second account's orders
// from matching again.
func TestClaims_ForceRematchesSecondAccount(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		f := newClaimFixture(t)
		f.addTx("TX-A", 0, false)
		f.sync(Options{}, f.order("A", 0))
		f.addTx("TX-B", 1, false)
		f.sync(Options{}, f.order("B", 1))
		require.Equal(t, "TX-B", f.owner("B"))

		claims := NewTransactionClaims()
		first := f.sync(Options{Force: true, DryRun: dryRun, Claims: claims}, f.order("A", 0))
		second := f.sync(Options{Force: true, DryRun: dryRun, Claims: claims}, f.order("B", 1))
		assert.Equal(t, "TX-A", reportFor(t, first, "A").TransactionID)
		assert.Equal(t, "TX-B", reportFor(t, second, "B").TransactionID)
	}
}

// -force releases only the claims of the order being matched, including one
// whose pending transaction posted under a new ID.
func TestClaims_ForceKeepsOtherOrdersTransactions(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING", 0, true)
	f.sync(Options{}, f.order("OLD", 0))
	f.post("PENDING", "POSTED", 1, true)

	f.sync(Options{Force: true}, f.order("NEW", 1), f.order("OLD", 0))
	assert.Empty(t, f.owner("NEW"))
	assert.Equal(t, "POSTED", f.owner("OLD"))
}

func TestFindPostedReplacement_ComparesSignedAmounts(t *testing.T) {
	date := time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC)
	record := &storage.ProcessingRecord{OrderID: "O", TransactionID: "gone", TransactionAmount: 110, OrderDate: date}
	charge := &monarch.Transaction{ID: "charge", Amount: -110, Date: monarch.Date{Time: date}}
	owned := &monarch.Transaction{ID: "owned", Amount: 110, Date: monarch.Date{Time: date}}
	credit := &monarch.Transaction{ID: "credit", Amount: 110, Date: monarch.Date{Time: date}}
	used := map[string]bool{"owned": true}

	got, ambiguous := findPostedReplacement(record, []*monarch.Transaction{charge, owned}, used)
	assert.Nil(t, got)
	assert.False(t, ambiguous)

	got, ambiguous = findPostedReplacement(record, []*monarch.Transaction{charge, owned, credit}, used)
	assert.Equal(t, credit, got)
	assert.False(t, ambiguous)
}

// Case 6: the other order's claim can still be stored under the pending ID.
func TestClaims_UndoLeavesTransactionOwnedUnderSamePendingID(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING", 0, true)
	f.sync(Options{}, f.order("A", 2))
	f.addTx("TX-A", 2, false)
	f.sync(Options{Force: true}, f.order("A", 2))
	f.sync(Options{}, f.order("B", 0))
	require.Equal(t, "TX-A", f.owner("A"))
	require.Equal(t, "PENDING", f.owner("B"))
	f.post("PENDING", "POSTED", 0, true)

	f.undo("A")
	assert.Equal(t, []string{"update:TX-A"}, f.txSvc.calls)
}

// An order that was not fetched can keep transactions from new orders. The sync
// must name it, or the new order waits for no visible reason.
func TestClaims_UnfetchedOrderThatHoldsTransactionsIsReported(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING", 0, true)
	f.sync(Options{}, f.order("OLD", 0))
	f.post("PENDING", "POSTED-1", 1, false)
	f.addTx("POSTED-2", 1, false)
	res := f.sync(Options{}, f.order("NEW", 1))
	assert.Contains(t, reportFor(t, res, "OLD").Reason, "itemize undo OLD")

	f.txSvc.getErrs["PENDING"] = errors.New("temporary failure")
	res = f.sync(Options{}, f.order("NEW", 1))
	assert.Contains(t, reportFor(t, res, "OLD").Reason, "will retry")

	// A fetched order is reported once.
	res = f.sync(Options{}, f.order("NEW", 1), f.order("OLD", 0))
	assert.Len(t, res.OrderReports, 2)
}

// A replacement is searched around the pending transaction's date, which can be
// days after the order's.
func TestClaims_LatePostingIsFound(t *testing.T) {
	f := newClaimFixture(t)
	f.date = f.date.AddDate(0, 0, -3)
	f.addTx("PENDING", 5, true)
	f.sync(Options{}, f.order("OLD", 0))
	require.Equal(t, "PENDING", f.owner("OLD"))
	f.post("PENDING", "POSTED", 6, false)

	f.sync(Options{}, f.order("NEW", 3), f.order("OLD", 0)) // it could be NEW's too
	assert.Empty(t, f.txSvc.calls)
	_, err := f.store.DismissUnmatchedOrder("NEW", "other card", time.Now())
	require.NoError(t, err)
	f.sync(Options{}, f.order("OLD", 0))
	assert.Equal(t, "POSTED", f.owner("OLD"))
}

// A pending transaction can be replaced by another pending one before it posts.
func TestClaims_NewPendingIDIsKeptForItsOrder(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING-1", 0, true)
	f.sync(Options{}, f.order("OLD", 0))
	delete(f.txSvc.txns, "PENDING-1")
	f.addTx("PENDING-2", 0, true)
	f.sync(Options{}, f.order("NEW", 1), f.order("OLD", 0))
	assert.Empty(t, f.owner("NEW"))

	f.post("PENDING-2", "POSTED", 0, true)
	f.sync(Options{}, f.order("NEW", 1), f.order("OLD", 0))
	assert.Equal(t, "POSTED", f.owner("OLD"))
}

// Case 4: the redirect is followed even if the credit's order is not fetched.
func TestClaims_SecondaryTransactionOfUnfetchedOrderFollowsRedirect(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("TX-OLD", 0, false)
	f.sync(Options{}, f.order("OLD", 0))
	require.NoError(t, f.store.SaveOrderTransaction(&storage.OrderTransaction{OrderID: "OLD", TransactionID: "CREDIT-PENDING", Role: "refund", Amount: -110}))
	f.post("CREDIT-PENDING", "CREDIT", 1, true)

	f.sync(Options{}, f.order("NEW", 1))
	assert.Empty(t, f.owner("NEW"))
}

// Case 4: two equal credits of one order need two transactions.
func TestClaims_EqualSecondaryTransactionsDoNotCollapse(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("TX-OLD", 0, false)
	f.sync(Options{}, f.order("OLD", 0))
	for _, id := range []string{"CP1", "CP2"} {
		require.NoError(t, f.store.SaveOrderTransaction(&storage.OrderTransaction{OrderID: "OLD", TransactionID: id, Role: "refund", Amount: -110}))
	}
	f.post("CP1", "C1", 1, true)
	f.sync(Options{}, f.order("OLD", 0))
	f.addTx("C2", 1, false)
	f.sync(Options{}, f.order("NEW", 1), f.order("OLD", 0))
	assert.Empty(t, f.owner("NEW"))
}

// Orders that share a recorded pending ID are reported, not decided by ID order.
func TestClaims_SharedPendingIDIsReported(t *testing.T) {
	for name, fetchBoth := range map[string]bool{"both fetched": true, "one fetched": false} {
		t.Run(name, func(t *testing.T) {
			f := newClaimFixture(t)
			f.addTx("PENDING", 0, true)
			f.saveSynced("OLD", "PENDING", 0)
			f.saveSynced("NEW", "PENDING", 1)
			f.post("PENDING", "POSTED", 0, true)

			orders := []providers.Order{f.order("OLD", 0)}
			if fetchBoth {
				orders = append(orders, f.order("NEW", 1))
			}
			res := f.sync(Options{}, orders...)
			assert.Empty(t, f.txSvc.calls)
			assert.Contains(t, reportFor(t, res, "OLD").Reason, "`itemize undo OLD` and `itemize undo NEW`")
		})
	}
}

// -force leaves the old transaction as it is. Undo restores it and the new one.
func TestClaims_UndoAfterForceRestoresBothTransactions(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("TX-OLD", 0, false)
	f.sync(Options{}, f.order("NEW", 3))
	f.addTx("TX-NEW", 3, false)
	f.sync(Options{Force: true}, f.order("NEW", 3))
	f.undo("NEW")
	assert.ElementsMatch(t, []string{"update:TX-OLD", "update:TX-NEW"}, f.txSvc.calls)
}

// Without a redirect, orders that share a pending ID still get one replacement
// between them, so neither takes a third order's transaction.
func TestClaims_SharedPendingIDWithoutRedirectIsReported(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING", 0, true)
	f.saveSynced("OLD", "PENDING", 0)
	f.saveSynced("NEW", "PENDING", 1)
	f.post("PENDING", "POSTED", 0, false)
	f.addTx("OTHER", 3, false)

	res := f.sync(Options{}, f.order("NEW", 1), f.order("OLD", 0))
	assert.Empty(t, f.txSvc.calls)
	assert.Contains(t, reportFor(t, res, "OLD").Reason, "itemize undo NEW")
	assert.Contains(t, reportFor(t, res, "NEW").Reason, "itemize undo OLD")
}

// Once -force has matched an order, it no longer keeps other candidates back.
func TestClaims_ForceDropsHeldTransactions(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING", 0, true)
	f.sync(Options{}, f.order("OLD", 0))
	f.post("PENDING", "POSTED-1", 1, false)
	f.addTx("POSTED-2", 1, false)

	f.sync(Options{Force: true}, f.order("OLD", 0), f.order("NEW", 1))
	assert.ElementsMatch(t, []string{"POSTED-1", "POSTED-2"}, []string{f.owner("OLD"), f.owner("NEW")})
}

func TestTransactionClaims_SettleReturnsTransactionsLeftBehind(t *testing.T) {
	c := NewTransactionClaims()
	c.claim("A", "PENDING")
	c.claim("A", "POSTED")
	c.resolved[recordedKey{"A", "PENDING"}] = resolution{transaction: &monarch.Transaction{ID: "POSTED"}}
	assert.Empty(t, c.settle(map[string]bool{"POSTED": true}, true, false, "A"), "kept under its new ID")
	assert.Equal(t, []string{"POSTED"}, c.settle(map[string]bool{"TX": true}, true, false, "A"))
}

// A vanished charge must not take the transaction of a newer order that fits it
// better. It may have been canceled.
func TestClaims_VanishedChargeDoesNotTakeNewerOrdersTransaction(t *testing.T) {
	setup := func(t *testing.T) *claimFixture {
		f := newClaimFixture(t)
		f.addTx("PENDING", 0, true)
		f.sync(Options{}, f.order("OLD", 0))
		delete(f.txSvc.txns, "PENDING")
		f.addTx("TX", 3, false)
		res := f.sync(Options{}, f.order("NEW", 3), f.order("OLD", 0))
		assert.Empty(t, f.txSvc.calls)
		assert.Contains(t, reportFor(t, res, "OLD").Reason, "order NEW")
		assert.Contains(t, reportFor(t, res, "OLD").Reason, "itemize undo OLD")
		return f
	}
	t.Run("canceled", func(t *testing.T) {
		f := setup(t)
		f.undo("OLD")
		f.sync(Options{}, f.order("NEW", 3), f.order("OLD", 0))
		assert.Equal(t, "TX", f.owner("NEW"))
		assert.Empty(t, f.owner("OLD"))
	})
	t.Run("posted late", func(t *testing.T) {
		f := setup(t)
		f.addTx("TX-2", 4, false)
		f.sync(Options{}, f.order("NEW", 3), f.order("OLD", 0))
		assert.Equal(t, "TX", f.owner("OLD"))
		assert.Equal(t, "TX-2", f.owner("NEW"))
	})
}

// A previously failed Amazon fetch still competes with a vanished charge when
// a later sync does not fetch the failed order.
func TestClaims_VanishedChargeContestedByPriorAmazonFetchFailure(t *testing.T) {
	f := newClaimFixture(t)
	ctx := context.Background()
	f.prov.name, f.prov.display = "amazon", "Amazon"
	old := f.order("OLD", 0).(*mockSimpleOrder)
	old.providerName = "amazon"
	f.addTx("PENDING", 0, true)
	f.txSvc.txns["PENDING"].Merchant.Name = "Amazon"
	f.sync(Options{}, old)
	require.Equal(t, "PENDING", f.owner("OLD"))

	client := transactionFailureClient{
		orders: []*amazongo.Order{{ID: "NEW", Date: f.date.AddDate(0, 0, 3), Total: 110}},
		err:    errors.New("request failed"),
	}
	orders, err := amazonprovider.NewProviderWithClient(reconciliationTestLogger(), nil, client).FetchOrders(ctx, providers.FetchOptions{})
	require.NoError(t, err)
	f.prov.orders = orders
	res, err := f.orch.Run(ctx, Options{LookbackDays: 14})
	require.NoError(t, err)
	require.Equal(t, 1, res.ErrorCount)
	unmatched, err := f.store.GetUnmatchedOrder("NEW")
	require.NoError(t, err)
	require.Nil(t, unmatched, "a failed read isn't a pending payment")

	// A preview of NEW can see a matching charge but must not settle it.
	f.addTx("PREVIEW", 3, false)
	f.txSvc.txns["PREVIEW"].Merchant.Name = "Amazon"
	previewed := amazonprovider.NewOrder(&amazonprovider.ParsedOrder{
		ID: "NEW", Date: f.date.AddDate(0, 0, 3), Total: 110, Subtotal: 110,
		Items:        []*amazonprovider.ParsedOrderItem{{Name: "Drill", Price: 110, Quantity: 1}},
		Transactions: []*amazonprovider.ParsedTransaction{{Type: "charge", Amount: 110, Last4: "0123"}},
	}, nil)
	preview := f.sync(Options{DryRun: true}, previewed)
	require.Equal(t, 1, preview.ProcessedCount)
	assert.Empty(t, f.txSvc.calls, "preview does not change Monarch")
	delete(f.txSvc.txns, "PREVIEW")

	f.post("PENDING", "POSTED", 3, false)
	f.txSvc.txns["POSTED"].Merchant.Name = "Amazon"
	res = f.sync(Options{}, old)
	assert.Contains(t, reportFor(t, res, "OLD").Reason, "order NEW")
	assert.Equal(t, "PENDING", f.owner("OLD"))
	assert.Empty(t, f.txSvc.calls, "do not categorize the competing charge")
	assert.Contains(t, reportFor(t, res, "OLD").Reason, "whose charge lookup failed")

	// If NEW is fetched and still fails, the report must retain that reason
	// rather than telling the user to dismiss a nonexistent unmatched row.
	f.prov.orders = append(orders, old)
	res, err = f.orch.Run(ctx, Options{LookbackDays: 14})
	require.NoError(t, err)
	require.Equal(t, 1, res.ErrorCount)
	assert.Contains(t, reportFor(t, res, "OLD").Reason, "whose charge lookup failed")
	assert.NotContains(t, reportFor(t, res, "OLD").Reason, "unmatched dismiss")
	assert.Empty(t, f.txSvc.calls)

	// A fully non-bank payment must also clear the old evidence for subsequent runs.
	giftCardOnly := amazonprovider.NewOrder(&amazonprovider.ParsedOrder{
		ID: "NEW", Date: f.date.AddDate(0, 0, 3), Total: 110,
		Transactions: []*amazonprovider.ParsedTransaction{{Type: "charge", Amount: 110}},
	}, nil)
	f.sync(Options{DryRun: true}, giftCardOnly)
	f.sync(Options{}, old)
	require.Equal(t, "PENDING", f.owner("OLD"), "gift-card preview is not durable")
	f.sync(Options{}, giftCardOnly)
	f.sync(Options{}, old)
	assert.Equal(t, "POSTED", f.owner("OLD"))
}

func TestClaims_InferredReplacementOfUnfetchedOrderIsReported(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING", 0, true)
	f.sync(Options{}, f.order("OLD", 0))
	f.post("PENDING", "TX", 1, false)

	for range 2 {
		res := f.sync(Options{}, f.order("NEW", 2))
		assert.Contains(t, reportFor(t, res, "OLD").Reason, "itemize undo OLD")
		assert.Empty(t, f.owner("NEW"))
		assert.Equal(t, 2, res.SkippedCount)
	}
	f.undo("OLD")
	f.sync(Options{}, f.order("NEW", 2))
	assert.Equal(t, "TX", f.owner("NEW"))
}

// Any account's run can be the last one to succeed, so each names the orders
// that nothing has reported yet.
func TestClaims_HoldingOrderIsReportedAcrossAccounts(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING", 0, true)
	f.sync(Options{}, f.order("OLD", 0))
	f.post("PENDING", "POSTED-1", 1, false)
	f.addTx("POSTED-2", 1, false)

	claims := NewTransactionClaims()
	first := f.sync(Options{Claims: claims}, f.order("NEW", 1))
	second := f.sync(Options{Claims: claims}, f.order("THIRD", 1))
	assert.Contains(t, reportFor(t, first, "OLD").Reason, "itemize undo OLD")
	assert.Len(t, second.OrderReports, 1)

	claims = NewTransactionClaims()
	f.sync(Options{Claims: claims}, f.order("OLD", 0))
	second = f.sync(Options{Claims: claims}, f.order("NEW", 1))
	assert.Len(t, second.OrderReports, 1)
}

// Undo cannot lead to a new match if the candidates are too far from the order date.
func TestClaims_AmbiguousLatePostingNamesWorkingRecovery(t *testing.T) {
	f := newClaimFixture(t)
	f.date = f.date.AddDate(0, 0, -3)
	f.addTx("PENDING", 5, true)
	f.sync(Options{}, f.order("OLD", 0))
	f.post("PENDING", "POSTED-1", 6, false)
	f.addTx("POSTED-2", 6, false)

	reason := reportFor(t, f.sync(Options{}, f.order("OLD", 0)), "OLD").Reason
	assert.Contains(t, reason, "in Monarch yourself")
	assert.NotContains(t, reason, "sync again")
}

func TestClaims_ForceDryRunAcrossAccountsMatchesLiveRun(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING", 0, true)
	f.sync(Options{}, f.order("OLD", 0))
	f.post("PENDING", "POSTED-1", 1, false)
	f.addTx("POSTED-2", 1, false)
	for _, dryRun := range []bool{true, false} {
		claims := NewTransactionClaims()
		f.sync(Options{Force: true, DryRun: dryRun, Claims: claims}, f.order("OLD", 0))
		second := f.sync(Options{Force: true, DryRun: dryRun, Claims: claims}, f.order("NEW", 1))
		assert.Equal(t, OutcomeProcessed, reportFor(t, second, "NEW").Outcome)
	}
}

// The row of a pending transaction stays behind if saving its new ID failed.
func TestClaims_LeftoverMatchedRowTakesNothing(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("POSTED", 0, false)
	f.sync(Options{}, f.order("OLD", 0))
	require.NoError(t, f.store.SaveOrderTransaction(&storage.OrderTransaction{OrderID: "OLD", TransactionID: "PENDING", Role: "matched", Amount: -110}))
	f.addTx("TX-NEW", 1, false)
	f.sync(Options{}, f.order("NEW", 1), f.order("OLD", 0))
	assert.Equal(t, "TX-NEW", f.owner("NEW"))
}

// When dates cannot tell whose transaction it is, nothing is guessed.
func TestClaims_VanishedChargeTiedWithNewerOrder(t *testing.T) {
	for name, days := range map[string][3]int{ // pending charge, new order, posted transaction
		"same day":                        {0, 0, 0},
		"charged the day after the order": {1, 1, 2},
	} {
		t.Run(name, func(t *testing.T) {
			f := newClaimFixture(t)
			f.addTx("PENDING", days[0], true)
			f.sync(Options{}, f.order("OLD", 0))
			delete(f.txSvc.txns, "PENDING")
			f.addTx("TX", days[2], false)
			res := f.sync(Options{}, f.order("NEW", days[1]), f.order("OLD", 0))
			assert.Empty(t, f.txSvc.calls)
			assert.Contains(t, reportFor(t, res, "OLD").Reason, "order NEW")
		})
	}
}

// A transaction that another new order needs is no spare.
func TestClaims_VanishedChargeAmongThreeEqualOrders(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING", 0, true)
	f.sync(Options{}, f.order("OLD", 0))
	delete(f.txSvc.txns, "PENDING")
	f.addTx("TX1", 2, false)
	f.addTx("TX2", 4, false)
	f.sync(Options{}, f.order("NEW2", 5), f.order("NEW1", 2), f.order("OLD", 0))
	assert.Equal(t, "PENDING", f.owner("OLD"))
}

// -force does not decide whose transaction it is either.
func TestClaims_ForceLeavesContestedTransaction(t *testing.T) {
	for name, pending := range map[string]bool{"posted": false, "pending": true} {
		for _, accounts := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s, %d accounts", name, accounts), func(t *testing.T) {
				f := newClaimFixture(t)
				f.addTx("PENDING", 0, true)
				f.sync(Options{}, f.order("OLD", 0))
				delete(f.txSvc.txns, "PENDING")
				f.addTx("TX", 3, pending)
				opts := Options{Force: true, Claims: NewTransactionClaims()}
				var res *Result
				if accounts == 1 {
					res = f.sync(opts, f.order("NEW", 3), f.order("OLD", 0))
				} else {
					f.sync(opts, f.order("NEW", 3))
					res = f.sync(opts, f.order("OLD", 0))
				}
				assert.Empty(t, f.txSvc.calls)
				assert.Equal(t, "PENDING", f.owner("OLD"))
				assert.Contains(t, reportFor(t, res, "OLD").Reason, "order NEW")

				// The recovery works whichever order the retailer lists first.
				f.undo("OLD")
				f.sync(Options{OrderID: "NEW"}, f.order("OLD", 0), f.order("NEW", 3))
				assert.Equal(t, "TX", f.owner("NEW"))
			})
		}
	}
}

// Spare transactions help only the orders that they fit.
func TestClaims_SparesOfOneOrderDoNotServeAnother(t *testing.T) {
	f := newClaimFixture(t)
	f.date = f.date.AddDate(0, 0, -6)
	f.addTx("PENDING", 0, true)
	f.sync(Options{}, f.order("OLD", 0))
	delete(f.txSvc.txns, "PENDING")
	f.addTx("TX1", 2, false)
	f.addTx("TX2", 8, false)
	f.addTx("TX3", 9, false)
	f.sync(Options{}, f.order("NEW2", 10), f.order("NEW1", 2), f.order("OLD", 0))
	assert.Equal(t, "PENDING", f.owner("OLD"))
}

type chargedOrder struct {
	providers.Order
	charges []float64
	err     error
}

func (o chargedOrder) GetFinalCharges() ([]float64, error) { return o.charges, o.err }

// The bank shows card charges, not order totals.
func TestClaims_RivalIsComparedByCardCharge(t *testing.T) {
	for name, tt := range map[string]struct {
		total   float64
		charges []float64
		err     error
		want    string
	}{
		"part paid by gift card":     {120, []float64{110}, nil, "PENDING"},
		"one of several charges":     {200, []float64{90, 110}, nil, "PENDING"},
		"other charge":               {110, []float64{50}, nil, "TX"},
		"not charged yet":            {110, nil, amazonprovider.ErrPaymentPending, "PENDING"},
		"paid by gift card":          {110, nil, amazonprovider.ErrGiftCardOrder, "TX"},
		"paid by gift card, Walmart": {110, nil, errors.New("no positive charges found (order may be fully refunded or paid entirely with gift card)"), "TX"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newClaimFixture(t)
			f.addTx("PENDING", 0, true)
			f.sync(Options{}, f.order("OLD", 0))
			f.post("PENDING", "TX", 3, false)
			order := f.order("NEW", 3).(*mockSimpleOrder)
			order.total = tt.total
			f.sync(Options{}, f.order("OLD", 0), chargedOrder{order, tt.charges, tt.err})
			assert.Equal(t, tt.want, f.owner("OLD"))
		})
	}
}

func TestClaims_DismissedOrderContestsNothing(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING", 0, true)
	f.sync(Options{}, f.order("OLD", 0))
	f.post("PENDING", "POSTED", 2, false)
	res := f.sync(Options{}, f.order("NEW", 2), f.order("OLD", 0))
	require.Contains(t, reportFor(t, res, "OLD").Reason, "itemize unmatched dismiss NEW")
	assert.Contains(t, reportFor(t, res, "OLD").Reason, "`itemize homedepot -order-id NEW`")

	dismissed, err := f.store.DismissUnmatchedOrder("NEW", "other card", time.Now())
	require.NoError(t, err)
	require.True(t, dismissed)
	f.sync(Options{}, f.order("NEW", 2), f.order("OLD", 0))
	assert.Equal(t, "POSTED", f.owner("OLD"))
}

// An order that an earlier account's run left unmatched still counts.
func TestClaims_VanishedChargeContestedAcrossAccounts(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING", 0, true)
	f.sync(Options{}, f.order("OLD", 0))
	delete(f.txSvc.txns, "PENDING")
	f.addTx("TX", 3, false)
	claims := NewTransactionClaims()
	first := f.sync(Options{Claims: claims}, f.order("NEW", 3))
	assert.Contains(t, reportFor(t, first, "OLD").Reason, "order NEW")
	f.sync(Options{Claims: claims}, f.order("OLD", 0))
	assert.Empty(t, f.txSvc.calls)
}

// A guess is not saved, so every sync says that it was one.
func TestClaims_InferredSecondaryReplacementStaysReported(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("TX-OLD", 0, false)
	f.sync(Options{}, f.order("OLD", 0))
	require.NoError(t, f.store.SaveOrderTransaction(&storage.OrderTransaction{OrderID: "OLD", TransactionID: "GONE", Role: "reconciled", Amount: -110}))
	f.addTx("TX", 1, false)
	for range 2 {
		res := f.sync(Options{}, f.order("NEW", 2))
		assert.Contains(t, reportFor(t, res, "OLD").Reason, "itemize undo OLD")
	}
}

// A transaction that fits no new order is taken even if another one is contested,
// also with -force, in either listing order and across accounts.
func TestClaims_UncontestedReplacementIsTaken(t *testing.T) {
	for name, days := range map[string][2]int{"farther": {-1, 5}, "equally far": {-3, 3}} {
		for _, force := range []bool{false, true} {
			for _, run := range []string{"NEW first", "OLD first", "NEW's account first"} {
				t.Run(fmt.Sprintf("%s, force=%t, %s", name, force, run), func(t *testing.T) {
					f := newClaimFixture(t)
					f.addTx("PENDING", 0, true)
					f.sync(Options{}, f.order("OLD", 0))
					delete(f.txSvc.txns, "PENDING")
					f.addTx("TXA", days[0], false)
					f.addTx("TXB", days[1], false)
					opts := Options{Force: force, Claims: NewTransactionClaims()}
					newOrder, oldOrder := f.order("NEW", days[0]), f.order("OLD", 0)
					switch run {
					case "NEW first":
						f.sync(opts, newOrder, oldOrder)
					case "OLD first":
						f.sync(opts, oldOrder, newOrder)
					default:
						f.sync(opts, newOrder)
						f.sync(opts, oldOrder)
					}
					assert.Equal(t, "TXB", f.owner("OLD"))
					assert.Equal(t, "TXA", f.owner("NEW"))
				})
			}
		}
	}
}

type partlyChargedOrder struct {
	chargedOrder
	nonBank float64
}

func (o partlyChargedOrder) GetNonBankAmount() (float64, error) { return o.nonBank, nil }

// Amazon can report some charges of an order later than the bank does.
func TestClaims_UnreportedChargeIsExpected(t *testing.T) {
	for name, tt := range map[string]struct {
		nonBank float64
		want    string
	}{"charge missing": {0, "PENDING"}, "charge missing, with a promotion that did not reduce it": {5, "PENDING"}, "rest paid by gift card": {110, "TX"}} {
		t.Run(name, func(t *testing.T) {
			f := newClaimFixture(t)
			f.addTx("PENDING", 0, true)
			f.sync(Options{}, f.order("OLD", 0))
			f.post("PENDING", "TX", 3, false)
			order := f.order("NEW", 3).(*mockSimpleOrder)
			order.total = 170
			f.sync(Options{}, f.order("OLD", 0), partlyChargedOrder{chargedOrder{order, []float64{60}, nil}, tt.nonBank})
			assert.Equal(t, tt.want, f.owner("OLD"))
		})
	}
}

type countedOrder struct {
	providers.Order
	calls *int
}

func (o countedOrder) GetFinalCharges() ([]float64, error) {
	*o.calls++
	return nil, errors.New("ledger unavailable")
}

// For Walmart each lookup is a request, and failures are not cached.
func TestClaims_ChargesAreLookedUpOnce(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING", 0, true)
	f.sync(Options{}, f.order("OLD", 0))
	f.post("PENDING", "TX", 3, false)
	calls := 0
	claims := NewTransactionClaims()
	for run := 1; run <= 2; run++ { // a failed lookup is tried again for the next account
		f.sync(Options{Claims: claims}, f.order("OLD", 0), countedOrder{f.order("NEW", 3), &calls})
		assert.Equal(t, run, calls)
	}
}

// A new order counts even if -order-id, -days or -max leaves it out.
func TestClaims_UnfetchedNewOrderContests(t *testing.T) {
	for _, force := range []bool{false, true} {
		f := newClaimFixture(t)
		f.addTx("PENDING", 0, true)
		f.sync(Options{}, f.order("OLD", 0))
		delete(f.txSvc.txns, "PENDING")
		f.addTx("TX", 3, false)
		f.sync(Options{}, f.order("NEW", 3), f.order("OLD", 0))

		res := f.sync(Options{Force: force, OrderID: "OLD"}, f.order("OLD", 0))
		assert.Empty(t, f.txSvc.calls)
		assert.Contains(t, reportFor(t, res, "OLD").Reason, "order NEW")

		_, err := f.store.DismissUnmatchedOrder("NEW", "other card", time.Now())
		require.NoError(t, err)
		f.sync(Options{OrderID: "OLD"}, f.order("OLD", 0))
		assert.Equal(t, "TX", f.owner("OLD"))
	}
}

// After undo, an order that matches nothing is unmatched again, so it can be
// dismissed and still counts when it is not fetched.
func TestClaims_UndoneOrderCanBeUnmatchedAgain(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING", 0, true)
	f.sync(Options{}, f.order("OLD", 0))
	f.sync(Options{}, f.order("NEW", 3)) // unmatched
	f.addTx("WRONG", 4, false)
	f.sync(Options{}, f.order("NEW", 3))
	require.Equal(t, "WRONG", f.owner("NEW"))
	f.undo("NEW")
	delete(f.txSvc.txns, "WRONG")
	delete(f.txSvc.txns, "PENDING")
	f.addTx("TX", 3, false)
	f.sync(Options{}, f.order("NEW", 3), f.order("OLD", 0))

	res := f.sync(Options{OrderID: "OLD"}, f.order("OLD", 0))
	assert.Empty(t, f.txSvc.calls)
	assert.Contains(t, reportFor(t, res, "OLD").Reason, "order NEW")
	dismissed, err := f.store.DismissUnmatchedOrder("NEW", "other card", time.Now())
	require.NoError(t, err)
	assert.True(t, dismissed)
}

// One posted transaction that fits two vanished ones equally well is not given to
// either by chance. Once there is one for each, both orders settle.
func TestClaims_TwoVanishedChargesWithOneReplacement(t *testing.T) {
	setup := func(t *testing.T) *claimFixture {
		f := newClaimFixture(t)
		f.addTx("PENDING-A", 0, true)
		f.sync(Options{}, f.order("A", 0))
		f.addTx("PENDING-B", 0, true)
		f.sync(Options{}, f.order("B", 0))
		require.Equal(t, "PENDING-B", f.owner("B"))
		f.post("PENDING-A", "TX-1", 1, false)
		delete(f.txSvc.txns, "PENDING-B")
		for _, force := range []bool{false, true} {
			res := f.sync(Options{Force: force}, f.order("A", 0), f.order("B", 0))
			assert.Empty(t, f.txSvc.calls)
			assert.Contains(t, reportFor(t, res, "A").Reason, "order B")
			assert.Contains(t, reportFor(t, res, "B").Reason, "order A")
			assert.Contains(t, reportFor(t, res, "A").Reason, "`itemize undo A`")
		}
		return f
	}
	t.Run("both post", func(t *testing.T) {
		f := setup(t)
		f.addTx("TX-2", 2, false)
		f.sync(Options{}, f.order("A", 0), f.order("B", 0))
		assert.ElementsMatch(t, []string{"TX-1", "TX-2"}, []string{f.owner("A"), f.owner("B")})
	})
	t.Run("one was canceled", func(t *testing.T) {
		f := setup(t)
		f.undo("A")
		f.sync(Options{}, f.order("B", 0)) // the retailer no longer lists A
		assert.Equal(t, "TX-1", f.owner("B"))
	})
}

// A pending transaction can post between the runs of two accounts.
func TestClaims_PendingTransactionPostsBetweenAccounts(t *testing.T) {
	for name, synced := range map[string]bool{"synced before": true, "synced by the first account": false} {
		t.Run(name, func(t *testing.T) {
			f := newClaimFixture(t)
			f.addTx("PENDING", 0, true)
			if synced {
				f.sync(Options{}, f.order("OLD", 0))
			}
			claims := NewTransactionClaims()
			f.sync(Options{Claims: claims}, f.order("OLD", 0))
			require.Equal(t, "PENDING", f.owner("OLD"))
			f.post("PENDING", "POSTED", 1, true)
			f.sync(Options{Claims: claims}, f.order("NEW", 1))
			assert.Empty(t, f.owner("NEW"))
		})
	}
}

// Without a lookup by prepareClaims, the report still names real orders.
func TestResolutionFor_NamesRealOwners(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING", 0, true)
	f.sync(Options{}, f.order("OLD", 0))
	f.post("PENDING", "POSTED", 1, true)
	record, err := f.store.GetRecord("OLD")
	require.NoError(t, err)
	f.orch.claims = NewTransactionClaims()
	f.orch.claims.claim("OTHER", "POSTED")
	_, claims, err := f.orch.resolutionFor(context.Background(), record, nil, f.orch.claims.usedFor("OLD"), true)
	require.NoError(t, err)
	assert.Equal(t, []string{"OTHER"}, claims.otherOwners("OLD", "POSTED"))
}

// The bank can post several charges of an order as one.
func TestClaims_SumOfChargesIsExpected(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING", 0, true)
	f.sync(Options{}, f.order("OLD", 0))
	f.post("PENDING", "TX", 3, false)
	f.sync(Options{}, f.order("OLD", 0), chargedOrder{f.order("NEW", 3), []float64{60, 50}, nil})
	assert.Equal(t, "PENDING", f.owner("OLD"))
}

// -force cannot settle who owns a transaction, so it names the recovery too.
func TestClaims_ForceReportsOwnershipConflict(t *testing.T) {
	t.Run("same transaction recorded twice", func(t *testing.T) {
		f := newClaimFixture(t)
		f.addTx("TX", 0, false)
		f.saveSynced("A", "TX", 0)
		f.saveSynced("B", "TX", 1)
		res := f.sync(Options{Force: true}, f.order("A", 0), f.order("B", 1))
		assert.Empty(t, f.txSvc.calls)
		assert.Contains(t, reportFor(t, res, "A").Reason, "`itemize undo B`")
		assert.Contains(t, reportFor(t, res, "B").Reason, "`itemize undo A`")
	})
	t.Run("redirect to another order's transaction", func(t *testing.T) {
		f := newClaimFixture(t)
		f.addTx("PENDING", 0, true)
		f.sync(Options{}, f.order("OLD", 0))
		f.post("PENDING", "POSTED", 1, true)
		f.saveSynced("OTHER", "POSTED", 1)
		res := f.sync(Options{Force: true}, f.order("OLD", 0))
		assert.Empty(t, f.txSvc.calls)
		assert.Contains(t, reportFor(t, res, "OLD").Reason, "`itemize undo OTHER`")
	})
}

// A conflict is reported for refund credits and unfetched orders too.
func TestClaims_RedirectConflictIsReportedWithoutReconciliation(t *testing.T) {
	t.Run("secondary transaction", func(t *testing.T) {
		f := newClaimFixture(t)
		f.addTx("TX-OLD", 0, false)
		f.sync(Options{}, f.order("OLD", 0))
		require.NoError(t, f.store.SaveOrderTransaction(&storage.OrderTransaction{OrderID: "OLD", TransactionID: "CREDIT-PENDING", Role: "refund", Amount: -110}))
		f.post("CREDIT-PENDING", "CREDIT", 1, true)
		f.saveSynced("OTHER", "CREDIT", 1)
		res := f.sync(Options{}, f.order("OLD", 0))
		require.Len(t, res.OrderReports, 2)
		assert.Contains(t, res.OrderReports[1].Reason, "`itemize undo OTHER`")
	})
	t.Run("unfetched order", func(t *testing.T) {
		f := newClaimFixture(t)
		f.addTx("PENDING", 0, true)
		f.sync(Options{}, f.order("OLD", 0))
		f.post("PENDING", "POSTED", 1, true)
		f.saveSynced("OTHER", "POSTED", 1)
		res := f.sync(Options{}, f.order("OTHER", 1))
		assert.Contains(t, reportFor(t, res, "OLD").Reason, "`itemize undo OTHER`")
	})
}

// vanish syncs an order per entry of days to a pending transaction, then drops those.
func (f *claimFixture) vanish(days map[string]int) {
	f.t.Helper()
	for id, day := range days {
		f.addTx("PENDING-"+id, day, true)
		f.sync(Options{}, f.order(id, day))
		require.Equal(f.t, "PENDING-"+id, f.owner(id))
	}
	for id := range days {
		delete(f.txSvc.txns, "PENDING-"+id)
	}
}

func TestClaims_SeveralVanishedCharges(t *testing.T) {
	for name, tt := range map[string]struct {
		vanished, posted, fresh map[string]int
		want                    map[string]string // synced orders that get a transaction
		reasons                 map[string]string
	}{
		"a tied transaction is no spare for a new order": {
			vanished: map[string]int{"A": 0, "B": 0, "C": 4},
			posted:   map[string]int{"T1": 1, "T2": 6},
			fresh:    map[string]int{"X": 5},
			reasons:  map[string]string{"A": "order B", "B": "order A", "C": "order X"},
		},
		"a contested transaction is no spare for a tied order": {
			vanished: map[string]int{"A": 0, "B": 0},
			posted:   map[string]int{"T1": 1, "T2": 4},
			fresh:    map[string]int{"X": 4},
			reasons:  map[string]string{"A": "may belong to it or to order", "B": "may belong to it or to order"},
		},
		"the order that fits nothing else goes first": {
			vanished: map[string]int{"A": 4, "B": 0},
			posted:   map[string]int{"T1": 2, "T2": 8},
			want:     map[string]string{"A": "T2", "B": "T1"},
		},
		"a settled order is not named": {
			vanished: map[string]int{"A": 2, "B": 0, "C": 0},
			posted:   map[string]int{"T1": 1, "T2": 6},
			want:     map[string]string{"A": "T2"},
			reasons:  map[string]string{"B": "order C", "C": "order B"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newClaimFixture(t)
			f.date = f.date.AddDate(0, 0, -5)
			f.vanish(tt.vanished)
			for id, day := range tt.posted {
				f.addTx(id, day, false)
			}
			var orders []providers.Order
			for _, days := range []map[string]int{tt.fresh, tt.vanished} {
				for id, day := range days {
					orders = append(orders, f.order(id, day))
				}
			}
			res := f.sync(Options{}, orders...)
			for id := range tt.vanished {
				want := tt.want[id]
				if want == "" {
					want = "PENDING-" + id
				}
				assert.Equal(t, want, f.owner(id), id)
			}
			for id, reason := range tt.reasons {
				assert.Contains(t, reportFor(t, res, id).Reason, reason)
			}
		})
	}
}

// Two orders that hold the same candidates need undo together, also with -force.
func TestClaims_AmbiguousOrdersNameEachOther(t *testing.T) {
	for _, force := range []bool{false, true} {
		f := newClaimFixture(t)
		f.vanish(map[string]int{"A": 0, "B": 0})
		f.addTx("T1", 1, false)
		f.addTx("T2", 1, false)
		res := f.sync(Options{Force: force}, f.order("A", 0), f.order("B", 0))
		assert.Empty(t, f.txSvc.calls)
		assert.Contains(t, reportFor(t, res, "A").Reason, "`itemize undo A` and `itemize undo B`")
		assert.Contains(t, reportFor(t, res, "B").Reason, "`itemize undo B` and `itemize undo A`")

		f.undo("A")
		f.undo("B")
		f.sync(Options{}, f.order("A", 0), f.order("B", 0))
		assert.ElementsMatch(t, []string{"T1", "T2"}, []string{f.owner("A"), f.owner("B")})
	}
}

// Monarch can start to redirect a pending transaction between two accounts' runs.
func TestClaims_GuessIsCheckedAgainForNextAccount(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING", 0, true)
	f.sync(Options{}, f.order("OLD", 0))
	f.post("PENDING", "GUESS", 1, false)
	claims := NewTransactionClaims()
	f.sync(Options{Claims: claims})
	require.True(t, claims.owners["GUESS"]["OLD"])

	f.addTx("POSTED", 1, false)
	f.txSvc.redirects["PENDING"] = "POSTED"
	f.sync(Options{Claims: claims}, f.order("NEW", 1))
	assert.Equal(t, "GUESS", f.owner("NEW"))
}

// What a dry run reconciled stays as it was for the next account, as in a live run.
func TestClaims_DryRunKeepsReconciledGuess(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING", 0, true)
	f.sync(Options{}, f.order("OLD", 0))
	f.post("PENDING", "TX", 2, false)
	claims := NewTransactionClaims()
	f.sync(Options{DryRun: true, Claims: claims}, f.order("OLD", 0))
	f.sync(Options{DryRun: true, Claims: claims}, f.order("NEW", 2))
	assert.True(t, claims.owners["TX"]["OLD"])
}

// An order fetched for two accounts needs one transaction, not two.
func TestClaims_OrderFetchedTwiceCountsOnce(t *testing.T) {
	f := newClaimFixture(t)
	claims := NewTransactionClaims()
	for range 2 {
		f.sync(Options{Claims: claims}, f.order("NEW", 1))
	}
	assert.Len(t, claims.expectedCharges(), 1)
}

type failingSaves struct {
	storage.Repository
	orderID string
}

func (s failingSaves) SaveRecord(record *storage.ProcessingRecord) error {
	if record.OrderID == s.orderID {
		return errors.New("disk full")
	}
	return s.Repository.SaveRecord(record)
}

// If a re-match cannot be saved, the order keeps what its record names.
func TestClaims_FailedSaveKeepsEarlierTransaction(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("TX-1", 0, false)
	f.sync(Options{}, f.order("A", 3))
	f.addTx("TX-2", 3, false)
	f.orch.storage = failingSaves{f.store, "A"}
	f.sync(Options{Force: true}, f.order("A", 3), f.order("B", 0))
	assert.Equal(t, "TX-1", f.owner("A"))
	assert.Empty(t, f.owner("B"))
}

// Case 6: an order can have snapshots under both IDs of one transaction.
func TestClaims_UndoChecksEveryIDOfATransaction(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING", 0, true)
	f.sync(Options{}, f.order("A", 0))
	require.NoError(t, f.store.SaveTransactionSnapshot(&storage.TransactionSnapshot{
		OrderID: "A", TransactionID: "POSTED", Role: storage.SnapshotRolePostedReplacement, OriginalAmount: -110,
	}))
	f.saveSynced("B", "PENDING", 0)
	f.post("PENDING", "POSTED", 0, true)

	plan := f.undo("A")
	assert.Empty(t, f.txSvc.calls)
	require.Len(t, plan.Actions, 1)
	assert.Equal(t, undo.ActionOwnedByOtherOrder, plan.Actions[0].Kind)
}

// Notes that a sync wrote identify a transaction better than its date does.
func TestClaims_NotesDecideBeforeDates(t *testing.T) {
	f := newClaimFixture(t)
	f.vanish(map[string]int{"A": 0, "B": 2})
	record, err := f.store.GetRecord("A")
	require.NoError(t, err)
	record.MonarchNotes = "notes of A"
	require.NoError(t, f.store.SaveRecord(record))
	f.addTx("TX-A", 2, false)
	f.txSvc.txns["TX-A"].Notes = "notes of A"
	f.addTx("TX-B", 3, false)
	f.sync(Options{}, f.order("B", 2), f.order("A", 0))
	assert.Equal(t, "TX-A", f.owner("A"))
	assert.Equal(t, "TX-B", f.owner("B"))
}

// The bank shows either the separate charges or their sum, not both.
func TestClaims_SumIsNotExpectedBesideItsCharges(t *testing.T) {
	f := newClaimFixture(t)
	f.vanish(map[string]int{"OLD": 0})
	f.addTx("TX", 3, false)
	for id, amount := range map[string]float64{"TX-60": -60, "TX-50": -50} {
		f.addTx(id, 3, false)
		f.txSvc.txns[id].Amount = amount
	}
	f.sync(Options{}, f.order("OLD", 0), chargedOrder{f.order("NEW", 3), []float64{60, 50}, nil})
	assert.Equal(t, "TX", f.owner("OLD"))
}

type failingReplace struct{ storage.Repository }

func (failingReplace) ReplaceOrderTransactions(string, []storage.OrderTransaction) error {
	return errors.New("disk full")
}

// If the new rows cannot be saved, the earlier ones still count in storage.
func TestClaims_FailedRowsKeepEarlierTransactions(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("TX-1", 0, false)
	f.sync(Options{}, f.order("A", 3))
	f.addTx("TX-2", 3, false)
	f.orch.storage = failingReplace{f.store}
	claims := NewTransactionClaims()
	f.sync(Options{Force: true, Claims: claims}, f.order("A", 3))
	assert.True(t, claims.owners["TX-1"]["A"])
	assert.True(t, claims.owners["TX-2"]["A"])
}

// Storage keeps the refund credits of a match when the next one has none.
func TestClaims_RefundCreditOfThisRunIsKept(t *testing.T) {
	f := newClaimFixture(t)
	f.orch.claims = NewTransactionClaims()
	credit := &monarch.Transaction{ID: "CREDIT", Amount: 20}
	f.orch.recordSuccessWithResult(f.order("A", 0), &monarch.Transaction{ID: "TX", Amount: -110}, nil, 1, false,
		&handlers.ProcessResult{Transaction: &monarch.Transaction{ID: "TX"}, Refunds: []handlers.RefundProcessResult{{Transaction: credit}}}, nil)
	f.orch.claims.settle(map[string]bool{"TX": true, "CREDIT": true}, true, true, "A")
	f.orch.claims.settle(map[string]bool{"TX": true}, true, false, "A")
	assert.True(t, f.orch.claims.owners["CREDIT"]["A"])
}

// The flag for a failed save must not outlive the next one that works.
func TestClaims_LaterSaveReleasesEarlierTransaction(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("TX-1", 0, false)
	f.sync(Options{}, f.order("A", 3))
	f.addTx("TX-2", 3, false)
	claims := NewTransactionClaims()
	f.orch.storage = failingSaves{f.store, "A"}
	f.sync(Options{Force: true, Claims: claims}, f.order("A", 3))
	f.orch.storage = f.store
	f.sync(Options{Force: true, Claims: claims}, f.order("A", 3), f.order("B", 0))
	assert.Equal(t, "TX-2", f.owner("A"))
	assert.Equal(t, "TX-1", f.owner("B"))
}

// Only a saved match settles an unmatched order.
func TestClaims_FailedSaveLeavesOrderUnmatched(t *testing.T) {
	f := newClaimFixture(t)
	f.sync(Options{}, f.order("NEW", 0))
	f.addTx("TX", 0, false)
	f.orch.storage = failingSaves{f.store, "NEW"}
	f.sync(Options{}, f.order("NEW", 0))
	entry, err := f.store.GetUnmatchedOrder("NEW")
	require.NoError(t, err)
	require.NotNil(t, entry)
	assert.Equal(t, storage.UnmatchedStateOpen, entry.State)
}

// Two purchases of the same item have the same notes, so only dates tell them apart.
func TestClaims_EqualNotesDoNotDecide(t *testing.T) {
	setup := func(t *testing.T, dayB int) *claimFixture {
		f := newClaimFixture(t)
		f.vanish(map[string]int{"A": 0, "B": dayB})
		for _, id := range []string{"A", "B"} {
			record, err := f.store.GetRecord(id)
			require.NoError(t, err)
			record.MonarchNotes = "Tools:\n- Drill $110.00"
			require.NoError(t, f.store.SaveRecord(record))
		}
		f.addTx("TX-B", dayB, false)
		f.txSvc.txns["TX-B"].Notes = "Tools:\n- Drill $110.00"
		return f
	}
	t.Run("closer order", func(t *testing.T) {
		f := setup(t, 3)
		f.sync(Options{}, f.order("A", 0), f.order("B", 3))
		assert.Equal(t, "PENDING-A", f.owner("A"))
		assert.Equal(t, "TX-B", f.owner("B"))
	})
	t.Run("each has a replacement", func(t *testing.T) {
		f := setup(t, 3)
		f.addTx("TX-A", 0, false)
		f.sync(Options{}, f.order("A", 0), f.order("B", 3))
		assert.Equal(t, "TX-A", f.owner("A"))
		assert.Equal(t, "TX-B", f.owner("B"))
	})
	t.Run("both replacements carry them", func(t *testing.T) {
		f := setup(t, 3)
		f.addTx("TX-A", 0, false)
		f.txSvc.txns["TX-A"].Notes = f.txSvc.txns["TX-B"].Notes
		f.sync(Options{}, f.order("B", 3), f.order("A", 0))
		assert.Equal(t, "TX-A", f.owner("A"))
		assert.Equal(t, "TX-B", f.owner("B"))
	})
	t.Run("equally close", func(t *testing.T) {
		f := setup(t, 0)
		res := f.sync(Options{}, f.order("A", 0), f.order("B", 0))
		assert.Equal(t, "PENDING-A", f.owner("A"))
		assert.Equal(t, "PENDING-B", f.owner("B"))
		assert.Contains(t, reportFor(t, res, "A").Reason, "may belong to it or to order B")
	})
}

// The separate transactions can belong to other new orders.
func TestClaims_SumIsExpectedWhenOthersNeedTheCharges(t *testing.T) {
	f := newClaimFixture(t)
	f.vanish(map[string]int{"OLD": 0})
	f.addTx("TX", 3, false)
	orders := []providers.Order{f.order("OLD", 0), chargedOrder{f.order("NEW", 3), []float64{60, 50}, nil}}
	for id, amount := range map[string]float64{"60": 60, "50": 50} {
		f.addTx("TX-"+id, 3, false)
		f.txSvc.txns["TX-"+id].Amount = -amount
		order := f.order("NEW-"+id, 3).(*mockSimpleOrder)
		order.total = amount
		orders = append(orders, order)
	}
	f.sync(Options{}, orders...)
	assert.Equal(t, "PENDING-OLD", f.owner("OLD"))
}

// An order fetched again can have other charges than before.
func TestClaims_RefetchedOrderHasItsNewCharges(t *testing.T) {
	f := newClaimFixture(t)
	f.vanish(map[string]int{"OLD": 0})
	f.addTx("TX", 3, false)
	claims := NewTransactionClaims()
	f.sync(Options{Claims: claims, DryRun: true}, f.order("OLD", 0), chargedOrder{f.order("NEW", 3), []float64{110}, nil})
	require.False(t, claims.owners["TX"]["OLD"])
	f.sync(Options{Claims: claims, DryRun: true}, chargedOrder{f.order("NEW", 3), []float64{100}, nil})
	assert.True(t, claims.owners["TX"]["OLD"])
}

// Reconciling an order does not save a guess about its other transactions.
func TestClaims_SecondaryGuessIsCheckedAgain(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("MAIN", 0, false)
	f.saveSynced("OLD", "MAIN", 0)
	require.NoError(t, f.store.SaveOrderTransaction(&storage.OrderTransaction{
		OrderID: "OLD", TransactionID: "SECOND", Role: "reconciled", Amount: -110,
	}))
	f.addTx("GUESS", 1, false)
	claims := NewTransactionClaims()
	f.sync(Options{Claims: claims}, f.order("OLD", 0))
	require.True(t, claims.owners["GUESS"]["OLD"])

	f.addTx("POSTED", 2, false)
	f.txSvc.redirects["SECOND"] = "POSTED"
	f.sync(Options{Claims: claims})
	assert.True(t, claims.owners["POSTED"]["OLD"])
	assert.False(t, claims.owners["GUESS"]["OLD"])
}

// A dry run moves nothing, so there is nothing to correct in Monarch.
func TestClaims_DryRunDoesNotWarnAboutEarlierTransaction(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		f := newClaimFixture(t)
		f.addTx("TX-1", 0, false)
		f.sync(Options{}, f.order("A", 3))
		f.addTx("TX-2", 3, false)
		var logs bytes.Buffer
		f.orch.logger = slog.New(slog.NewTextHandler(&logs, nil))
		f.sync(Options{Force: true, DryRun: dryRun}, f.order("A", 3))
		assert.Equal(t, !dryRun, strings.Contains(logs.String(), "Order moved to another transaction"))
	}
}

// An order whose notes a transaction carries comes before one with other notes,
// even if a third order has the same notes.
func TestClaims_NotesRankOrders(t *testing.T) {
	type vanished struct {
		day  int
		item string
	}
	for name, tt := range map[string]struct {
		orders map[string]vanished
		day    int
		want   string
	}{
		"same notes too far away":   {map[string]vanished{"A": {-5, "Drill"}, "B": {-3, "Saw"}, "C": {4, "Drill"}}, -2, "A"},
		"closest of the same notes": {map[string]vanished{"A": {0, "Drill"}, "B": {3, "Saw"}, "C": {1, "Drill"}}, 3, "C"},
		"otherwise tied":            {map[string]vanished{"A": {-5, "Drill"}, "B": {-5, "Saw"}, "C": {4, "Drill"}}, -4, "A"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newClaimFixture(t)
			for id, v := range tt.orders {
				f.addTx("PENDING-"+id, v.day, true)
				f.saveSynced(id, "PENDING-"+id, v.day)
				record, err := f.store.GetRecord(id)
				require.NoError(t, err)
				record.Status, record.MonarchNotes = provisionalStatus, v.item
				require.NoError(t, f.store.SaveRecord(record))
			}
			for id := range tt.orders {
				delete(f.txSvc.txns, "PENDING-"+id)
			}
			f.addTx("TX", tt.day, false)
			f.txSvc.txns["TX"].Notes = "Drill"
			claims := NewTransactionClaims()
			f.sync(Options{Claims: claims})
			assert.Equal(t, map[string]bool{tt.want: true}, claims.owners["TX"])
		})
	}
}

// A re-match without refunds keeps the earlier credit, so also what may replace it.
func TestClaims_ForceKeepsHoldsOfRefundCredit(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("TX", 0, false)
	f.saveSynced("A", "TX", 0)
	require.NoError(t, f.store.SaveOrderTransaction(&storage.OrderTransaction{
		OrderID: "A", TransactionID: "CREDIT", Role: storage.OrderTransactionRoleRefund, Amount: 20,
	}))
	for _, id := range []string{"CREDIT-1", "CREDIT-2"} {
		f.addTx(id, 1, false)
		f.txSvc.txns[id].Amount = 20
	}
	claims := NewTransactionClaims()
	f.sync(Options{Force: true, Claims: claims}, f.order("A", 0))
	used := claims.usedFor("B")
	assert.True(t, used["CREDIT-1"])
	assert.True(t, used["CREDIT-2"])
}

// Monarch has dates only, so the time of an order does not bring it closer.
func TestClaims_TimeOfDayDoesNotBreakTie(t *testing.T) {
	f := newClaimFixture(t)
	for hour, id := range []string{"A", "B"} {
		f.addTx("PENDING-"+id, 0, true)
		f.saveSynced(id, "PENDING-"+id, 0) // no snapshot, so the order date counts
		record, err := f.store.GetRecord(id)
		require.NoError(t, err)
		record.Status, record.OrderDate = provisionalStatus, record.OrderDate.Add(time.Duration(9+hour)*time.Hour)
		require.NoError(t, f.store.SaveRecord(record))
		delete(f.txSvc.txns, "PENDING-"+id)
	}
	f.addTx("TX", 1, false)
	claims := NewTransactionClaims()
	f.sync(Options{Claims: claims})
	assert.Empty(t, claims.owners["TX"])
}

// The holds of the main transaction end with the re-match, whatever its refund does.
func TestClaims_ForceReleasesHoldsOfMainTransaction(t *testing.T) {
	f := newClaimFixture(t)
	f.vanish(map[string]int{"A": 0})
	require.NoError(t, f.store.SaveOrderTransaction(&storage.OrderTransaction{
		OrderID: "A", TransactionID: "CREDIT", Role: storage.OrderTransactionRoleRefund, Amount: 20,
	}))
	f.addTx("TX-1", 1, false)
	f.addTx("TX-2", 1, false)
	f.sync(Options{Force: true}, f.order("A", 0), f.order("B", 2))
	assert.NotEqual(t, "PENDING-A", f.owner("A"))
	assert.NotEmpty(t, f.owner("B"))
}

// -force only reconciles a contested order, so it keeps its other transactions.
func TestClaims_ForceReconcileKeepsSecondaryTransaction(t *testing.T) {
	f := newClaimFixture(t)
	f.vanish(map[string]int{"A": 0})
	f.addTx("SECOND", 0, false)
	f.txSvc.txns["SECOND"].Amount = -50
	require.NoError(t, f.store.SaveOrderTransaction(&storage.OrderTransaction{
		OrderID: "A", TransactionID: "SECOND", Role: "reconciled", Amount: -50,
	}))
	f.addTx("TX-A", -3, false)
	f.addTx("TX-NEW", 3, false)
	claims := NewTransactionClaims()
	f.sync(Options{Force: true, Claims: claims}, f.order("A", 0), f.order("NEW", 3))
	require.True(t, claims.contested["A"])
	require.Equal(t, "TX-A", f.owner("A"))
	assert.True(t, claims.owners["SECOND"]["A"])
}

// A reconciliation that failed settles nothing for the next account.
func TestClaims_GuessIsCheckedAgainAfterFailedReconciliation(t *testing.T) {
	f := newClaimFixture(t)
	f.vanish(map[string]int{"A": 0})
	f.addTx("GUESS", 1, false)
	claims := NewTransactionClaims()
	f.orch.storage = failingSaves{f.store, "A"}
	f.prov.orders = []providers.Order{f.order("A", 0)}
	res, err := f.orch.Run(context.Background(), Options{LookbackDays: 14, Claims: claims})
	require.NoError(t, err)
	require.NotEmpty(t, res.Errors)
	f.orch.storage = f.store

	f.addTx("POSTED", 2, false)
	f.txSvc.redirects["PENDING-A"] = "POSTED"
	f.sync(Options{Claims: claims})
	assert.True(t, claims.owners["POSTED"]["A"])
}

// -force must not match an order again while its transaction cannot be read: the
// order's own hold would not stop it from taking another order's charge.
func TestClaims_ForceDoesNotRematchOrderWhoseLookupFailed(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING-A", 0, true)
	f.sync(Options{}, f.order("A", 0))
	delete(f.txSvc.txns, "PENDING-A")
	f.txSvc.getErrs["PENDING-A"] = errors.New("timeout")
	f.addTx("TX-B", 1, false)

	res := f.sync(Options{Force: true}, f.order("B", 1), f.order("A", 0))
	assert.Empty(t, f.txSvc.calls)
	assert.Equal(t, "PENDING-A", f.owner("A"))
	assert.Contains(t, reportFor(t, res, "A").Reason, "will retry")
}

// A transaction resolved by an earlier account is read again before a later
// account reconciles its order with it.
func TestClaims_LaterAccountUsesFreshTransaction(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING-A", 0, true)
	f.sync(Options{}, f.order("A", 0))
	f.post("PENDING-A", "POSTED-A", 1, true)

	claims := NewTransactionClaims()
	f.sync(Options{Claims: claims}, f.order("OTHER", 9))
	changed := *f.txSvc.txns["POSTED-A"]
	changed.Amount = -120
	f.txSvc.txns["POSTED-A"] = &changed

	f.prov.orders, f.txSvc.calls = []providers.Order{f.order("A", 0)}, nil
	res, err := f.orch.Run(context.Background(), Options{LookbackDays: 14, Claims: claims})
	require.NoError(t, err)
	assert.Empty(t, f.txSvc.calls)
	assert.Equal(t, OutcomeError, reportFor(t, res, "A").Outcome)
	assert.Equal(t, "PENDING-A", f.owner("A"))
}

// When two orders' pending transactions both redirect to one posted transaction,
// neither takes it: which one wins must not depend on the order of lookups.
func TestClaims_TwoRedirectsToOnePostedTransactionBlockBoth(t *testing.T) {
	for _, reversed := range []bool{false, true} {
		t.Run(fmt.Sprintf("reversed=%t", reversed), func(t *testing.T) {
			f := newClaimFixture(t)
			f.addTx("PENDING-A", 0, true)
			f.sync(Options{}, f.order("A", 0))
			f.addTx("PENDING-B", 1, true)
			f.sync(Options{}, f.order("B", 1))
			f.post("PENDING-A", "POSTED", 1, true)
			delete(f.txSvc.txns, "PENDING-B")
			f.txSvc.redirects["PENDING-B"] = "POSTED"

			orders := []providers.Order{f.order("A", 0), f.order("B", 1)}
			if reversed {
				orders[0], orders[1] = orders[1], orders[0]
			}
			for _, force := range []bool{false, true} {
				res := f.sync(Options{Force: force}, orders...)
				assert.Empty(t, f.txSvc.calls, "force=%t", force)
				assert.Equal(t, "PENDING-A", f.owner("A"))
				assert.Equal(t, "PENDING-B", f.owner("B"))
				assert.Equal(t, OutcomeSkipped, reportFor(t, res, "A").Outcome)
				assert.Equal(t, OutcomeSkipped, reportFor(t, res, "B").Outcome)
				assert.Contains(t, reportFor(t, res, "A").Reason, "itemize undo B")
			}

			f.undo("B")
			f.sync(Options{}, orders...)
			assert.Equal(t, "POSTED", f.owner("A"))
		})
	}
}

// refundOnlyWalmartOrder reports refunds and no charges, as Walmart does.
type refundOnlyWalmartOrder struct{ *integWalmartOrder }

func (w *refundOnlyWalmartOrder) GetFinalCharges() ([]float64, error) {
	return nil, errors.New("no positive charges found in ledger")
}

// A Walmart refund that the handler will match is a credit that other orders
// compete for, whether or not the order also has charges.
func TestChargesOf_IncludesWalmartRefundCredit(t *testing.T) {
	date := time.Now().UTC().Truncate(24 * time.Hour)
	base := &integWalmartOrder{
		mockSimpleOrder: &mockSimpleOrder{id: "WM", date: date, total: 50, providerName: "walmart"},
		refundCharges:   []float64{20},
		refundItems:     []providers.OrderItem{&mockOrderItem{name: "Socks", price: 20, quantity: 1}},
	}
	credit := &monarch.Transaction{ID: "CREDIT", Amount: 20, Date: monarch.Date{Time: date.AddDate(0, 0, 2)}}

	for name, order := range map[string]providers.Order{
		"refund only": &refundOnlyWalmartOrder{base},
		"with charge": &integWalmartOrder{mockSimpleOrder: base.mockSimpleOrder, charges: []float64{50}, refundCharges: base.refundCharges, refundItems: base.refundItems},
	} {
		t.Run(name, func(t *testing.T) {
			charges, known := chargesOf(order)
			require.True(t, known)
			fits := false
			for _, c := range charges {
				fits = fits || c.fits(credit)
			}
			assert.True(t, fits, "charges %+v", charges)
		})
	}

	// Without item detail the handler leaves the refund alone, so nothing competes.
	noItems := &refundOnlyWalmartOrder{&integWalmartOrder{mockSimpleOrder: base.mockSimpleOrder, refundCharges: base.refundCharges}}
	charges, known := chargesOf(noItems)
	assert.True(t, known)
	assert.Empty(t, charges)
}

// Walmart cannot look up one order, and Costco only warehouse receipts, so the
// recovery for them is a sync whose -days reaches the order.
func TestUnresolvedReason_RematchCommandFitsProvider(t *testing.T) {
	record := &storage.ProcessingRecord{OrderID: "OLD"}
	res := resolution{state: resolutionContested, transaction: &monarch.Transaction{ID: "TX"}, rival: "NEW"}
	for name, want := range map[string]string{
		"homedepot": "`itemize homedepot -order-id NEW`",
		"walmart":   "`itemize walmart -days N`",
		"costco":    "`itemize costco -days N`",
	} {
		o := &Orchestrator{provider: &integProvider{name: name}}
		_, reason := o.unresolvedReason(record, res)
		assert.Contains(t, reason, want, name)
		if name != "homedepot" {
			assert.NotContains(t, reason, "-order-id", name)
		}
	}
}

// Undoing one of two orders whose pending transactions redirect to one posted
// transaction leaves it unchanged: it may be the other order's.
func TestClaims_UndoLeavesPostedTransactionSharedByRedirects(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING-A", 0, true)
	f.sync(Options{}, f.order("A", 0))
	f.addTx("PENDING-B", 1, true)
	f.sync(Options{}, f.order("B", 1))
	f.post("PENDING-A", "POSTED", 1, true)
	delete(f.txSvc.txns, "PENDING-B")
	f.txSvc.redirects["PENDING-B"] = "POSTED"

	plan := f.undo("B")
	require.Len(t, plan.Actions, 1)
	assert.Equal(t, undo.ActionOwnedByOtherOrder, plan.Actions[0].Kind)
	assert.Empty(t, f.txSvc.calls)
}

// Undoing an order whose transaction kept its ID must still leave it alone when
// another order's pending transaction has since posted as it.
func TestClaims_UndoLeavesUnchangedTransactionAnotherPendingPostedAs(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("POSTED", 0, false)
	f.sync(Options{}, f.order("A", 0))
	require.Equal(t, "POSTED", f.owner("A"))
	f.addTx("PENDING-B", 1, true)
	f.sync(Options{}, f.order("B", 1))
	require.Equal(t, "PENDING-B", f.owner("B"))
	delete(f.txSvc.txns, "PENDING-B")
	f.txSvc.redirects["PENDING-B"] = "POSTED"

	plan := f.undo("A")
	require.Len(t, plan.Actions, 1)
	assert.Equal(t, undo.ActionOwnedByOtherOrder, plan.Actions[0].Kind)
	assert.Empty(t, f.txSvc.calls)
}

// A synced order's secondary transaction, such as a pending refund credit, can
// post as the same transaction as another order's pending one.
func TestClaims_UndoLeavesPostedTransactionASecondaryClaimRedirectsTo(t *testing.T) {
	f := newClaimFixture(t)
	f.addTx("PENDING-A", 0, true)
	f.sync(Options{}, f.order("A", 0))
	f.addTx("SALE", -3, false)
	f.saveSynced("OLD", "SALE", -3)
	require.NoError(t, f.store.SaveOrderTransaction(&storage.OrderTransaction{OrderID: "OLD", TransactionID: "CREDIT-PENDING", Role: "refund", Amount: 110}))
	f.post("PENDING-A", "POSTED", 1, true)
	f.txSvc.redirects["CREDIT-PENDING"] = "POSTED"

	plan := f.undo("A")
	require.Len(t, plan.Actions, 1)
	assert.Equal(t, undo.ActionOwnedByOtherOrder, plan.Actions[0].Kind)
	assert.Empty(t, f.txSvc.calls)
}

func TestClaims_ResolutionWaitingMessages(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	orch := &Orchestrator{now: func() time.Time { return now }}

	t.Run("fresh waiting order explains missing matched transaction", func(t *testing.T) {
		rec := &storage.ProcessingRecord{OrderID: "112-FRESH", OrderDate: now.AddDate(0, 0, -2)}
		outcome, reason := orch.unresolvedReason(rec, resolution{state: resolutionWaiting})
		assert.Equal(t, OutcomePending, outcome)
		assert.Equal(t, "previously matched transaction missing in Monarch; awaiting posted replacement", reason)
	})

	t.Run("stale waiting order includes undo hint", func(t *testing.T) {
		rec := &storage.ProcessingRecord{OrderID: "112-9781574-1779414", OrderDate: now.AddDate(0, 0, -11)}
		outcome, reason := orch.unresolvedReason(rec, resolution{state: resolutionWaiting})
		assert.Equal(t, OutcomePending, outcome)
		assert.Equal(t, "previously matched transaction missing in Monarch; if canceled or changed, run `itemize undo 112-9781574-1779414`, then sync again", reason)
	})

	t.Run("reportHolding formats main and secondary waiting records clearly", func(t *testing.T) {
		claims := NewTransactionClaims()
		mainRec := &storage.ProcessingRecord{OrderID: "ORD-MAIN", OrderDate: now.AddDate(0, 0, -2), OrderTotal: 38.77, TransactionID: "tx-main"}
		secRec := &storage.ProcessingRecord{OrderID: "ORD-SEC", OrderDate: now.AddDate(0, 0, -10), OrderTotal: 50.00, TransactionID: "tx-ref"}
		secRow := &storage.OrderTransaction{OrderID: "ORD-SEC", TransactionID: "tx-ref", Role: storage.OrderTransactionRoleRefund, Amount: 12.00}

		claims.resolved[recordedKey{orderID: "ORD-MAIN", transactionID: "tx-main"}] = resolution{state: resolutionWaiting}
		claims.resolved[recordedKey{orderID: "ORD-SEC", transactionID: "tx-ref"}] = resolution{state: resolutionWaiting}
		addTo(claims.held, "cand-1", "ORD-MAIN")
		addTo(claims.held, "cand-2", "ORD-SEC")
		claims.holding = []recordedTransaction{
			{record: mainRec, orderDate: mainRec.OrderDate},
			{record: secRec, row: secRow, orderDate: secRec.OrderDate},
		}

		res := &Result{}
		orch.reportHolding(claims, Options{}, res)
		require.Len(t, res.OrderReports, 2)
		assert.Equal(t, OutcomePending, res.OrderReports[0].Outcome)
		assert.Equal(t, "previously matched transaction missing in Monarch; awaiting posted replacement (until this is settled, other orders cannot match what may be its transaction)", res.OrderReports[0].Reason)
		assert.Equal(t, OutcomePending, res.OrderReports[1].Outcome)
		assert.Equal(t, "refund transaction tx-ref: previously matched transaction missing in Monarch; if canceled or changed, run `itemize undo ORD-SEC`, then sync again (until this is settled, other orders cannot match what may be its transaction)", res.OrderReports[1].Reason)
	})
}
