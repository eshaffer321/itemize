package learn

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	domain "github.com/eshaffer321/itemize/internal/domain/learn"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeMonarch struct {
	mu         sync.Mutex
	batch      []*monarch.Transaction
	batchErr   error
	batchCalls int32
	lastStart  time.Time
	lastEnd    time.Time
	txs        map[string]*monarch.TransactionDetails
	splits     map[string][]*monarch.TransactionSplit
	errs       map[string]error
	cats       []*monarch.TransactionCategory
	catsErr    error
	splitsErr  error
	delay      time.Duration
	inflight   int32
	maxFlight  int32
	getCalls   int32
	splitCall  []string
}

func (f *fakeMonarch) QueryTransactions(_ context.Context, start, end time.Time) ([]*monarch.Transaction, error) {
	atomic.AddInt32(&f.batchCalls, 1)
	f.mu.Lock()
	f.lastStart, f.lastEnd = start, end
	f.mu.Unlock()
	if f.batchErr != nil {
		return nil, f.batchErr
	}
	return f.batch, nil
}

func (f *fakeMonarch) GetTransaction(ctx context.Context, id string) (*monarch.TransactionDetails, error) {
	atomic.AddInt32(&f.getCalls, 1)
	n := atomic.AddInt32(&f.inflight, 1)
	defer atomic.AddInt32(&f.inflight, -1)
	for {
		m := atomic.LoadInt32(&f.maxFlight)
		if n <= m || atomic.CompareAndSwapInt32(&f.maxFlight, m, n) {
			break
		}
	}
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err := f.errs[id]; err != nil {
		return nil, err
	}
	tx, ok := f.txs[id]
	if !ok {
		return nil, monarch.ErrNotFound
	}
	return tx, nil
}

func (f *fakeMonarch) GetSplits(_ context.Context, id string) ([]*monarch.TransactionSplit, error) {
	f.mu.Lock()
	f.splitCall = append(f.splitCall, id)
	f.mu.Unlock()
	return f.splits[id], f.splitsErr
}

func (f *fakeMonarch) ListCategories(context.Context) ([]*monarch.TransactionCategory, error) {
	return f.cats, f.catsErr
}

func cat(id, name, groupType string) *monarch.TransactionCategory {
	return &monarch.TransactionCategory{ID: id, Name: name, Group: &monarch.CategoryGroup{Type: groupType, Name: groupType}}
}

func newFake() *fakeMonarch {
	return &fakeMonarch{
		txs:    map[string]*monarch.TransactionDetails{},
		splits: map[string][]*monarch.TransactionSplit{},
		errs:   map[string]error{},
		cats: []*monarch.TransactionCategory{
			cat("groc", "Groceries", "expense"),
			cat("pet", "Pets", "expense"),
			cat("home", "Home", "expense"),
			cat("pay", "Paycheck", "income"),
		},
	}
}

func setTx(f *fakeMonarch, id, catID string, mutate func(*monarch.TransactionDetails)) {
	d := &monarch.TransactionDetails{Transaction: &monarch.Transaction{ID: id, Amount: -10, Category: &monarch.TransactionCategory{ID: catID}}}
	if mutate != nil {
		mutate(d)
	}
	f.txs[id] = d
}

func saveRec(t *testing.T, repo *storage.MockRepository, orderID, txID, catID string, ago time.Duration, items ...string) {
	t.Helper()
	r := &storage.ProcessingRecord{
		OrderID: orderID, Provider: "walmart", TransactionID: txID, Status: "success",
		ProcessedAt: time.Now().Add(-ago), CategoryID: catID, CategoryName: "Groceries",
	}
	for _, i := range items {
		r.Items = append(r.Items, storage.OrderItem{Name: i})
	}
	require.NoError(t, repo.SaveRecord(r))
}

func newSvc(f *fakeMonarch, repo *storage.MockRepository) *Service {
	return &Service{Monarch: f, Store: repo}
}

func skipReasons(p *Plan) map[domain.SkipReason]int {
	m := map[domain.SkipReason]int{}
	for _, s := range p.Skips {
		m[s.Reason]++
	}
	return m
}

func TestPlanApply_SingleCategoryIdempotent(t *testing.T) {
	f, repo := newFake(), storage.NewMockRepository()
	saveRec(t, repo, "o1", "t1", "groc", 48*time.Hour, "Dog Food")
	setTx(f, "t1", "pet", nil)
	svc := newSvc(f, repo)

	plan, err := svc.Plan(context.Background(), Options{Days: 30})
	require.NoError(t, err)
	require.Len(t, plan.Proposals, 1)
	assert.Equal(t, "dog food", plan.Proposals[0].CacheKey)
	assert.Equal(t, 1, plan.RecordsScanned)
	assert.Empty(t, f.splitCall, "GetSplits only when tx has splits")

	res, err := svc.Apply(context.Background(), plan.Proposals)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Written)

	entry, _ := repo.PeekCachedCategory("dog food")
	require.NotNil(t, entry)
	assert.Equal(t, "pet", entry.CategoryID)
	assert.Equal(t, storage.CacheSourceLearned, entry.Source)

	// Running twice yields nothing.
	plan2, err := svc.Plan(context.Background(), Options{Days: 30})
	require.NoError(t, err)
	assert.Empty(t, plan2.Proposals)
	assert.Equal(t, 1, skipReasons(plan2)[domain.SkipAlreadyLearned])
}

func TestPlan_UserOverrideProtected(t *testing.T) {
	f, repo := newFake(), storage.NewMockRepository()
	saveRec(t, repo, "o1", "t1", "groc", 48*time.Hour, "Dog Food")
	setTx(f, "t1", "pet", nil)
	require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{CacheKey: "dog food", ItemName: "Dog Food", CategoryID: "home", Source: storage.CacheSourceUser}))

	plan, err := newSvc(f, repo).Plan(context.Background(), Options{Days: 30})
	require.NoError(t, err)
	assert.Empty(t, plan.Proposals)
	assert.Equal(t, 1, skipReasons(plan)[domain.SkipManualOverride])
}

func TestPlan_ReCorrectionAndMultiOrderNoFlapping(t *testing.T) {
	f, repo := newFake(), storage.NewMockRepository()
	saveRec(t, repo, "o1", "t1", "groc", 72*time.Hour, "Dog Food")
	setTx(f, "t1", "home", nil)
	svc := newSvc(f, repo)

	// Pass 1: user categorized o1 as Home in Monarch -> learn writes Home.
	plan1, err := svc.Plan(context.Background(), Options{Days: 30})
	require.NoError(t, err)
	require.Len(t, plan1.Proposals, 1)
	_, err = svc.Apply(context.Background(), plan1.Proposals)
	require.NoError(t, err)

	// Pass 2: user realizes Pets is better, updates o1 in Monarch to Pets -> re-learned!
	setTx(f, "t1", "pet", nil)
	plan2, err := svc.Plan(context.Background(), Options{Days: 30})
	require.NoError(t, err)
	require.Len(t, plan2.Proposals, 1)
	assert.Equal(t, "pet", plan2.Proposals[0].NewCategoryID)
	_, err = svc.Apply(context.Background(), plan2.Proposals)
	require.NoError(t, err)
	e, _ := repo.PeekCachedCategory("dog food")
	assert.Equal(t, "pet", e.CategoryID)

	// Pass 3: newer order o2 (already synced 24h ago) is edited to Home in Monarch -> wins over o1!
	saveRec(t, repo, "o2", "t2", "groc", 24*time.Hour, "Dog Food")
	setTx(f, "t2", "home", nil)
	plan3, err := svc.Plan(context.Background(), Options{Days: 30})
	require.NoError(t, err)
	require.Len(t, plan3.Proposals, 1)
	assert.Equal(t, "o2", plan3.Proposals[0].OrderID)
	assert.Equal(t, "home", plan3.Proposals[0].NewCategoryID)
	assert.Equal(t, 1, skipReasons(plan3)[domain.SkipConflictingEvidence])
	_, err = svc.Apply(context.Background(), plan3.Proposals)
	require.NoError(t, err)

	// Pass 4: running again with both o1 (Pets) and o2 (Home, now in cache) does NOT flap!
	plan4, err := svc.Plan(context.Background(), Options{Days: 30})
	require.NoError(t, err)
	assert.Empty(t, plan4.Proposals, "must not flap back to older o1")
	assert.Equal(t, 1, skipReasons(plan4)[domain.SkipConflictingEvidence])
	assert.Equal(t, 1, skipReasons(plan4)[domain.SkipAlreadyLearned])
}

func TestPlan_ConflictingEvidenceKeepsMostRecent(t *testing.T) {
	f, repo := newFake(), storage.NewMockRepository()
	saveRec(t, repo, "old", "t1", "groc", 72*time.Hour, "Widget")
	saveRec(t, repo, "new", "t2", "groc", 24*time.Hour, "Widget")
	setTx(f, "t1", "pet", nil)
	setTx(f, "t2", "home", nil)

	plan, err := newSvc(f, repo).Plan(context.Background(), Options{Days: 30})
	require.NoError(t, err)
	require.Len(t, plan.Proposals, 1)
	assert.Equal(t, "new", plan.Proposals[0].OrderID)
	assert.Equal(t, "home", plan.Proposals[0].NewCategoryID)
	assert.Equal(t, 1, skipReasons(plan)[domain.SkipConflictingEvidence])
}

func TestResolveConflicts(t *testing.T) {
	ts := time.Now()
	mk := func(order, cat string, at time.Time) domain.Proposal {
		return domain.Proposal{CacheKey: "k", ItemName: "K", OrderID: order, NewCategoryID: cat, NewCategoryName: cat, ProcessedAt: at, Provider: "p"}
	}
	t.Run("tie drops all", func(t *testing.T) {
		out, skips := resolveConflicts([]domain.Proposal{mk("a", "x", ts), mk("b", "y", ts)})
		assert.Empty(t, out)
		assert.Len(t, skips, 2)
	})
	t.Run("same category dedupes", func(t *testing.T) {
		out, skips := resolveConflicts([]domain.Proposal{mk("a", "x", ts), mk("b", "x", ts.Add(time.Hour))})
		require.Len(t, out, 1)
		assert.Equal(t, "b", out[0].OrderID)
		assert.Empty(t, skips)
	})
}

func TestPlan_RuleConflict(t *testing.T) {
	f, repo := newFake(), storage.NewMockRepository()
	saveRec(t, repo, "o1", "t1", "groc", 48*time.Hour, "Dog Food")
	setTx(f, "t1", "pet", nil)
	rules, err := categorizer.CompileRules([]categorizer.RuleSpec{{Contains: "dog", Category: "Groceries"}})
	require.NoError(t, err)
	svc := newSvc(f, repo)
	svc.Rules = rules

	plan, err := svc.Plan(context.Background(), Options{Days: 30})
	require.NoError(t, err)
	assert.Empty(t, plan.Proposals)
	assert.Equal(t, 1, skipReasons(plan)[domain.SkipRuleConflict])
}

func TestPlan_DeletedPendingFailedAndExcluded(t *testing.T) {
	f, repo := newFake(), storage.NewMockRepository()
	saveRec(t, repo, "del", "gone", "groc", 48*time.Hour, "a")
	saveRec(t, repo, "pend", "t2", "groc", 48*time.Hour, "b")
	saveRec(t, repo, "boom", "t3", "groc", 48*time.Hour, "c")
	saveRec(t, repo, "inc", "t4", "groc", 48*time.Hour, "d")
	saveRec(t, repo, "notx", "", "groc", 48*time.Hour, "e")
	setTx(f, "t2", "pet", func(d *monarch.TransactionDetails) { d.Pending = true })
	f.errs["t3"] = errors.New("500")
	setTx(f, "t4", "pay", nil)

	plan, err := newSvc(f, repo).Plan(context.Background(), Options{Days: 30})
	require.NoError(t, err)
	assert.Empty(t, plan.Proposals)
	got := skipReasons(plan)
	assert.Equal(t, 2, got[domain.SkipTransactionDeleted]) // 404 + no transaction id
	assert.Equal(t, 1, got[domain.SkipPending])
	assert.Equal(t, 1, got[domain.SkipFetchFailed])
	assert.Equal(t, 1, got[domain.SkipCategoryExcluded])
}

func TestPlan_SplitOrderFetchesSplits(t *testing.T) {
	f, repo := newFake(), storage.NewMockRepository()
	rec := &storage.ProcessingRecord{
		OrderID: "s1", Provider: "costco", TransactionID: "t1", Status: "success", ProcessedAt: time.Now().Add(-time.Hour),
		Splits: []storage.SplitDetail{
			{CategoryID: "groc", Amount: -6, Notes: "Groceries:\n- Apples $6.00"},
			{CategoryID: "home", Amount: -4, Notes: "Home:\n- Sponge $4.00"},
		},
	}
	require.NoError(t, repo.SaveRecord(rec))
	setTx(f, "t1", "", func(d *monarch.TransactionDetails) { d.HasSplits = true; d.Category = nil })
	f.splits["t1"] = []*monarch.TransactionSplit{
		{CategoryID: "groc", Amount: -6, Notes: "Groceries:\n- Apples $6.00"},
		{Category: &monarch.TransactionCategory{ID: "pet"}, Amount: -4, Notes: "Home:\n- Sponge $4.00"},
	}

	plan, err := newSvc(f, repo).Plan(context.Background(), Options{Days: 30})
	require.NoError(t, err)
	require.Len(t, plan.Proposals, 1)
	assert.Equal(t, "sponge", plan.Proposals[0].CacheKey)
	assert.Equal(t, []string{"t1"}, f.splitCall)

	f.splitsErr = errors.New("boom")
	plan, err = newSvc(f, repo).Plan(context.Background(), Options{Days: 30})
	require.NoError(t, err)
	assert.Equal(t, 1, skipReasons(plan)[domain.SkipFetchFailed])
}

func TestPlan_BoundedConcurrencyAndCancel(t *testing.T) {
	f, repo := newFake(), storage.NewMockRepository()
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("t%d", i)
		saveRec(t, repo, "o"+id, id, "groc", time.Hour, "item"+id)
		setTx(f, id, "groc", nil)
	}
	f.delay = 5 * time.Millisecond
	svc := newSvc(f, repo)
	_, err := svc.Plan(context.Background(), Options{Days: 30})
	require.NoError(t, err)
	assert.LessOrEqual(t, atomic.LoadInt32(&f.maxFlight), int32(DefaultConcurrency))
	assert.Greater(t, atomic.LoadInt32(&f.maxFlight), int32(1))

	svc.Concurrency = 2
	atomic.StoreInt32(&f.maxFlight, 0)
	_, err = svc.Plan(context.Background(), Options{Days: 30})
	require.NoError(t, err)
	assert.LessOrEqual(t, atomic.LoadInt32(&f.maxFlight), int32(2))

	f.delay = time.Second
	atomic.StoreInt32(&f.getCalls, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err = svc.Plan(ctx, Options{Days: 30})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, atomic.LoadInt32(&f.getCalls), int32(20), "cancellation stops dispatching lookups")
}

func TestPlan_ErrorsAndEmpty(t *testing.T) {
	f, repo := newFake(), storage.NewMockRepository()
	plan, err := newSvc(f, repo).Plan(context.Background(), Options{Days: 7})
	require.NoError(t, err)
	assert.Empty(t, plan.Proposals)
	assert.Zero(t, plan.RecordsScanned)

	saveRec(t, repo, "o1", "t1", "groc", time.Hour, "x")
	f.catsErr = errors.New("not authenticated")
	_, err = newSvc(f, repo).Plan(context.Background(), Options{Days: 7})
	assert.ErrorContains(t, err, "MONARCH_COOKIE")

	// provider filter and window
	f.catsErr = nil
	setTx(f, "t1", "pet", nil)
	plan, err = newSvc(f, repo).Plan(context.Background(), Options{Days: 7, Provider: "costco"})
	require.NoError(t, err)
	assert.Zero(t, plan.RecordsScanned)
	plan, err = newSvc(f, repo).Plan(context.Background(), Options{Days: 7, Provider: "walmart"})
	require.NoError(t, err)
	assert.Len(t, plan.Proposals, 1)
}

type failStore struct {
	Store
	peekErr, upsertErr, listErr error
}

func (s failStore) ListRecentRecords(since time.Time, p string) ([]storage.ProcessingRecord, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.Store.ListRecentRecords(since, p)
}
func (s failStore) PeekCachedCategory(k string) (*storage.CategoryCacheEntry, error) {
	if s.peekErr != nil {
		return nil, s.peekErr
	}
	return s.Store.PeekCachedCategory(k)
}
func (s failStore) UpsertCachedCategoryPreserving(e *storage.CategoryCacheEntry) (bool, error) {
	if s.upsertErr != nil {
		return false, s.upsertErr
	}
	return s.Store.UpsertCachedCategoryPreserving(e)
}

func TestStoreErrors(t *testing.T) {
	f, repo := newFake(), storage.NewMockRepository()
	saveRec(t, repo, "o1", "t1", "groc", time.Hour, "x")
	setTx(f, "t1", "pet", nil)

	_, err := (&Service{Monarch: f, Store: failStore{Store: repo, listErr: errors.New("db")}}).Plan(context.Background(), Options{Days: 1})
	assert.ErrorContains(t, err, "list recent records")
	_, err = (&Service{Monarch: f, Store: failStore{Store: repo, peekErr: errors.New("db")}}).Plan(context.Background(), Options{Days: 1})
	assert.ErrorContains(t, err, "read cache")
	_, err = (&Service{Monarch: f, Store: failStore{Store: repo, upsertErr: errors.New("db")}}).Apply(context.Background(), []domain.Proposal{{CacheKey: "x", NewCategoryID: "pet"}})
	assert.ErrorContains(t, err, "save learned")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = newSvc(f, repo).Apply(ctx, []domain.Proposal{{CacheKey: "x", NewCategoryID: "pet"}})
	assert.ErrorIs(t, err, context.Canceled)
}

func TestApply_PreservesUserEntryAddedAfterPlan(t *testing.T) {
	f, repo := newFake(), storage.NewMockRepository()
	require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{CacheKey: "x", CategoryID: "home", Source: storage.CacheSourceUser}))
	res, err := newSvc(f, repo).Apply(context.Background(), []domain.Proposal{{CacheKey: "x", ItemName: "X", NewCategoryID: "pet", NewCategoryName: "Pets"}})
	require.NoError(t, err)
	assert.Equal(t, ApplyResult{Written: 0, Preserved: 1}, res)
	e, _ := repo.PeekCachedCategory("x")
	assert.Equal(t, "home", e.CategoryID)
}

func TestNormalizeKeyMatchesCategorizer(t *testing.T) {
	for _, n := range []string{"Dog Food", "  MiXed  ", ""} {
		assert.Equal(t, categorizer.NormalizeItemName(n), domain.NormalizeKey(n))
	}
}

func TestServiceDefaults(t *testing.T) {
	s := &Service{}
	assert.NotNil(t, s.logger())
	assert.WithinDuration(t, time.Now(), s.now(), time.Second)
}

func TestPlan_BatchQueryAvoidsNPlusOneGetTransactionCalls(t *testing.T) {
	f, repo := newFake(), storage.NewMockRepository()
	now := time.Now()
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("tx-%d", i)
		rec := &storage.ProcessingRecord{
			OrderID: fmt.Sprintf("ord-%d", i), Provider: "costco", TransactionID: id,
			Status: "success", OrderDate: now.AddDate(0, 0, -5), ProcessedAt: now.Add(-time.Hour),
			CategoryID: "groc", CategoryName: "Groceries",
			Items: []storage.OrderItem{{Name: fmt.Sprintf("Item %d", i)}},
		}
		require.NoError(t, repo.SaveRecord(rec))
		f.batch = append(f.batch, &monarch.Transaction{
			ID: id, Amount: -25, Category: &monarch.TransactionCategory{ID: "pet"},
		})
	}
	// Plus one split transaction in the batch: GetSplits should be called only for it.
	require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
		OrderID: "ord-split", Provider: "costco", TransactionID: "tx-split",
		Status: "success", OrderDate: now.AddDate(0, 0, -3), ProcessedAt: now.Add(-time.Hour),
		Splits: []storage.SplitDetail{
			{CategoryID: "groc", Amount: -10, Notes: "Groceries:\n- Milk $10.00"},
			{CategoryID: "home", Amount: -15, Notes: "Home:\n- Towel $15.00"},
		},
	}))
	f.batch = append(f.batch, &monarch.Transaction{ID: "tx-split", Amount: -25, HasSplits: true})
	f.splits["tx-split"] = []*monarch.TransactionSplit{
		{CategoryID: "groc", Amount: -10, Notes: "Groceries:\n- Milk $10.00"},
		{CategoryID: "pet", Amount: -15, Notes: "Home:\n- Towel $15.00"},
	}

	plan, err := newSvc(f, repo).Plan(context.Background(), Options{Days: 30})
	require.NoError(t, err)
	assert.Equal(t, int32(1), atomic.LoadInt32(&f.batchCalls), "single batch window query")
	assert.Zero(t, atomic.LoadInt32(&f.getCalls), "in-window records must not trigger N+1 GetTransaction calls")
	assert.Equal(t, []string{"tx-split"}, f.splitCall, "GetSplits called only for split transactions")
	assert.Len(t, plan.Proposals, 11)
	assert.True(t, f.lastStart.Before(now.AddDate(0, 0, -11)))
	assert.True(t, f.lastEnd.After(now.AddDate(0, 0, 6)))

	f.batchErr = errors.New("gateway timeout")
	_, err = newSvc(f, repo).Plan(context.Background(), Options{Days: 30})
	assert.ErrorContains(t, err, "query transactions")
}

type learnStubTxService struct {
	queryFn func(ctx context.Context, start, end time.Time, offset, limit int) (*monarch.TransactionList, error)
}

func (s *learnStubTxService) Query() monarch.TransactionQueryBuilder {
	return &learnStubQueryBuilder{queryFn: s.queryFn}
}
func (s *learnStubTxService) Get(context.Context, string) (*monarch.TransactionDetails, error) {
	return nil, monarch.ErrNotFound
}
func (s *learnStubTxService) Create(context.Context, *monarch.CreateTransactionParams) (*monarch.Transaction, error) {
	return nil, nil
}
func (s *learnStubTxService) Update(context.Context, string, *monarch.UpdateTransactionParams) (*monarch.Transaction, error) {
	return nil, nil
}
func (s *learnStubTxService) Delete(context.Context, string) error { return nil }
func (s *learnStubTxService) GetSummary(context.Context) (*monarch.TransactionSummary, error) {
	return nil, nil
}
func (s *learnStubTxService) GetSplits(context.Context, string) ([]*monarch.TransactionSplit, error) {
	return nil, nil
}
func (s *learnStubTxService) UpdateSplits(context.Context, string, []*monarch.TransactionSplit) error {
	return nil
}
func (s *learnStubTxService) Categories() monarch.TransactionCategoryService { return nil }

type learnStubQueryBuilder struct {
	start, end time.Time
	limit      int
	offset     int
	queryFn    func(ctx context.Context, start, end time.Time, offset, limit int) (*monarch.TransactionList, error)
}

func (b *learnStubQueryBuilder) Between(start, end time.Time) monarch.TransactionQueryBuilder {
	b.start, b.end = start, end
	return b
}
func (b *learnStubQueryBuilder) WithAccounts(...string) monarch.TransactionQueryBuilder   { return b }
func (b *learnStubQueryBuilder) WithCategories(...string) monarch.TransactionQueryBuilder { return b }
func (b *learnStubQueryBuilder) WithTags(...string) monarch.TransactionQueryBuilder       { return b }
func (b *learnStubQueryBuilder) WithMinAmount(float64) monarch.TransactionQueryBuilder    { return b }
func (b *learnStubQueryBuilder) WithMaxAmount(float64) monarch.TransactionQueryBuilder    { return b }
func (b *learnStubQueryBuilder) Search(string) monarch.TransactionQueryBuilder            { return b }
func (b *learnStubQueryBuilder) Limit(limit int) monarch.TransactionQueryBuilder {
	b.limit = limit
	return b
}
func (b *learnStubQueryBuilder) Offset(offset int) monarch.TransactionQueryBuilder {
	b.offset = offset
	return b
}
func (b *learnStubQueryBuilder) Stream(context.Context) (<-chan *monarch.Transaction, <-chan error) {
	return nil, nil
}
func (b *learnStubQueryBuilder) Execute(ctx context.Context) (*monarch.TransactionList, error) {
	return b.queryFn(ctx, b.start, b.end, b.offset, b.limit)
}

func TestPaginateTransactions(t *testing.T) {
	start := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 4, 30, 0, 0, 0, 0, time.UTC)
	pages := []*monarch.TransactionList{
		{
			Transactions: []*monarch.Transaction{
				{ID: "p1"},
				{ID: "child", IsSplitTransaction: true},
				nil,
			},
			HasMore:    true,
			NextOffset: 500,
		},
		{
			Transactions: []*monarch.Transaction{{ID: "p2"}},
			HasMore:      true, // NextOffset omitted -> advances by len(Transactions)
		},
		{
			Transactions: nil,
			HasMore:      true, // empty page terminates safely
		},
	}
	var offsets []int
	var adapter MonarchAPI = clients.NewMonarchAdapter(&monarch.Client{
		Transactions: &learnStubTxService{
			queryFn: func(_ context.Context, gotStart, gotEnd time.Time, offset, _ int) (*monarch.TransactionList, error) {
				assert.True(t, gotStart.Equal(start))
				assert.True(t, gotEnd.Equal(end))
				offsets = append(offsets, offset)
				return pages[len(offsets)-1], nil
			},
		},
	}, clients.MonarchAdapterOptions{})

	got, err := adapter.QueryTransactions(context.Background(), start, end)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, []string{"p1", "p2"}, []string{got[0].ID, got[1].ID})
	assert.Equal(t, []int{0, 500, 501}, offsets)

	nilAdapter := clients.NewMonarchAdapter(&monarch.Client{
		Transactions: &learnStubTxService{
			queryFn: func(context.Context, time.Time, time.Time, int, int) (*monarch.TransactionList, error) {
				return nil, nil
			},
		},
	}, clients.MonarchAdapterOptions{})
	nilGot, err := nilAdapter.QueryTransactions(context.Background(), start, end)
	require.NoError(t, err)
	assert.Empty(t, nilGot)

	errAdapter := clients.NewMonarchAdapter(&monarch.Client{
		Transactions: &learnStubTxService{
			queryFn: func(context.Context, time.Time, time.Time, int, int) (*monarch.TransactionList, error) {
				return nil, errors.New("boom")
			},
		},
	}, clients.MonarchAdapterOptions{})
	_, err = errAdapter.QueryTransactions(context.Background(), start, end)
	assert.ErrorContains(t, err, "boom")
}

func TestPlan_QueryTransactionsMonarchAuthWrapped(t *testing.T) {
	f, repo := newFake(), storage.NewMockRepository()
	saveRec(t, repo, "o1", "t1", "groc", 24*time.Hour, "Dog Food")
	f.batchErr = errors.New("not authenticated")

	_, err := newSvc(f, repo).Plan(context.Background(), Options{Days: 30})
	require.Error(t, err)
	assert.ErrorIs(t, err, clients.ErrMonarchAuth)
	assert.True(t, clients.IsMonarchAuthError(err))
}

func TestPlan_PerOrderMonarchAuthErrorFailsLoudly(t *testing.T) {
	t.Run("fallback GetTransaction auth rejection returns ErrMonarchAuth", func(t *testing.T) {
		f, repo := newFake(), storage.NewMockRepository()
		saveRec(t, repo, "o1", "t-missing-from-batch", "groc", 24*time.Hour, "Dog Food")
		f.errs["t-missing-from-batch"] = errors.New("not authenticated")

		_, err := newSvc(f, repo).Plan(context.Background(), Options{Days: 30})
		require.Error(t, err)
		assert.ErrorIs(t, err, clients.ErrMonarchAuth)
	})

	t.Run("GetSplits auth rejection returns ErrMonarchAuth", func(t *testing.T) {
		f, repo := newFake(), storage.NewMockRepository()
		require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
			OrderID: "s1", Provider: "costco", TransactionID: "t1", Status: "success",
			ProcessedAt: time.Now().Add(-time.Hour),
			Splits:      []storage.SplitDetail{{CategoryID: "groc", Amount: -10, Notes: "Groceries:\n- Apples $10.00"}},
		}))
		setTx(f, "t1", "", func(d *monarch.TransactionDetails) { d.HasSplits = true; d.Category = nil })
		f.splitsErr = monarch.ErrNotAuthenticated

		_, err := newSvc(f, repo).Plan(context.Background(), Options{Days: 30})
		require.Error(t, err)
		assert.ErrorIs(t, err, clients.ErrMonarchAuth)
	})
}

func TestProject_SanitizesSkipDetailAndHandlesNilPlan(t *testing.T) {
	nilProj := Project(nil, ApplyResult{})
	assert.Zero(t, nilProj.Summary.RecordsScanned)
	assert.NotNil(t, nilProj.Proposals)
	assert.NotNil(t, nilProj.Skips)
	assert.NotNil(t, nilProj.Summary.SkipCounts)

	processedAt := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	proj := Project(&Plan{
		RecordsScanned: 2,
		Proposals: []domain.Proposal{{
			ItemName:        "Dog Food",
			CacheKey:        "dog food",
			OldCategoryID:   "cat-groc",
			OldCategoryName: "Groceries",
			NewCategoryID:   "cat-pets",
			NewCategoryName: "Pets",
			OrderID:         "ORD-1",
			Provider:        "walmart",
			ProcessedAt:     processedAt,
		}},
		Skips: []domain.Skip{{
			OrderID:  "ORD-2",
			Provider: "walmart",
			Reason:   domain.SkipFetchFailed,
			Detail:   "request failed with session_id=secret999 token=tok123",
		}},
	}, ApplyResult{Written: 1, Preserved: 0})

	assert.Equal(t, 2, proj.Summary.RecordsScanned)
	assert.Equal(t, 1, proj.Summary.Proposals)
	assert.Equal(t, 1, proj.Summary.Skipped)
	assert.Equal(t, 1, proj.Summary.Applied)
	assert.Equal(t, 1, proj.Summary.SkipCounts[string(domain.SkipFetchFailed)])
	require.Len(t, proj.Proposals, 1)
	assert.Equal(t, "2026-11-20T10:00:00Z", proj.Proposals[0].ProcessedAt)
	require.Len(t, proj.Skips, 1)
	assert.NotContains(t, proj.Skips[0].Detail, "secret999")
	assert.NotContains(t, proj.Skips[0].Detail, "tok123")
	assert.Contains(t, proj.Skips[0].Detail, "session_id=[redacted]")
	assert.Contains(t, proj.Skips[0].Detail, "token=[redacted]")
}

func TestNewService(t *testing.T) {
	store := storage.NewMockRepository()

	svc, err := NewService(&monarch.Client{}, store, &config.Config{
		Categorizer: config.CategorizerConfig{
			Rules:             []config.CategorizationRule{{Exact: "Milk", Category: "Groceries"}},
			ExcludeCategories: []string{"Uncategorized"},
		},
	}, nil)
	require.NoError(t, err)
	assert.NotNil(t, svc.Monarch)
	assert.Equal(t, store, svc.Store)
	assert.Len(t, svc.Rules, 1)
	assert.Equal(t, []string{"Uncategorized"}, svc.Excluded)

	nilCfgSvc, err := NewService(&monarch.Client{}, store, nil, nil)
	require.NoError(t, err)
	assert.Empty(t, nilCfgSvc.Rules)
	assert.Empty(t, nilCfgSvc.Excluded)

	_, err = NewService(&monarch.Client{}, store, &config.Config{
		Categorizer: config.CategorizerConfig{
			Rules: []config.CategorizationRule{{Regex: "[unclosed", Category: "Groceries"}},
		},
	}, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid categorizer rules")
}
