package service

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	appsync "github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/application/targets"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

type applyTestCatService struct {
	categories []*monarch.TransactionCategory
}

func (s *applyTestCatService) List(context.Context) ([]*monarch.TransactionCategory, error) {
	return s.categories, nil
}
func (s *applyTestCatService) Create(context.Context, *monarch.CreateCategoryParams) (*monarch.TransactionCategory, error) {
	return nil, nil
}
func (s *applyTestCatService) Delete(context.Context, string) error            { return nil }
func (s *applyTestCatService) DeleteMultiple(context.Context, ...string) error { return nil }
func (s *applyTestCatService) GetGroups(context.Context) ([]*monarch.CategoryGroup, error) {
	return nil, nil
}

type applyTestQueryBuilder struct {
	txns []*monarch.Transaction
}

func (b *applyTestQueryBuilder) Between(time.Time, time.Time) monarch.TransactionQueryBuilder {
	return b
}
func (b *applyTestQueryBuilder) WithAccounts(...string) monarch.TransactionQueryBuilder   { return b }
func (b *applyTestQueryBuilder) WithCategories(...string) monarch.TransactionQueryBuilder { return b }
func (b *applyTestQueryBuilder) WithTags(...string) monarch.TransactionQueryBuilder       { return b }
func (b *applyTestQueryBuilder) WithMinAmount(float64) monarch.TransactionQueryBuilder    { return b }
func (b *applyTestQueryBuilder) WithMaxAmount(float64) monarch.TransactionQueryBuilder    { return b }
func (b *applyTestQueryBuilder) WithMerchant(string) monarch.TransactionQueryBuilder      { return b }
func (b *applyTestQueryBuilder) Search(string) monarch.TransactionQueryBuilder            { return b }
func (b *applyTestQueryBuilder) Limit(int) monarch.TransactionQueryBuilder                { return b }
func (b *applyTestQueryBuilder) Offset(int) monarch.TransactionQueryBuilder               { return b }
func (b *applyTestQueryBuilder) Stream(context.Context) (<-chan *monarch.Transaction, <-chan error) {
	return nil, nil
}
func (b *applyTestQueryBuilder) Execute(context.Context) (*monarch.TransactionList, error) {
	return &monarch.TransactionList{Transactions: b.txns, TotalCount: len(b.txns)}, nil
}

type applyTestTxService struct {
	mu         sync.Mutex
	txns       map[string]*monarch.Transaction
	splits     map[string][]*monarch.TransactionSplit
	categories []*monarch.TransactionCategory
	updates    map[string]*monarch.UpdateTransactionParams
}

func (s *applyTestTxService) Query() monarch.TransactionQueryBuilder {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := make([]*monarch.Transaction, 0, len(s.txns))
	for _, tx := range s.txns {
		if tx != nil && !tx.IsSplitTransaction {
			list = append(list, tx)
		}
	}
	return &applyTestQueryBuilder{txns: list}
}

func (s *applyTestTxService) Get(_ context.Context, id string) (*monarch.TransactionDetails, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, ok := s.txns[id]
	if !ok {
		return nil, monarch.ErrNotFound
	}
	return &monarch.TransactionDetails{Transaction: tx}, nil
}

func (s *applyTestTxService) Create(context.Context, *monarch.CreateTransactionParams) (*monarch.Transaction, error) {
	return nil, nil
}

func (s *applyTestTxService) Update(_ context.Context, id string, params *monarch.UpdateTransactionParams) (*monarch.Transaction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, ok := s.txns[id]
	if !ok {
		return nil, monarch.ErrNotFound
	}
	if s.updates == nil {
		s.updates = make(map[string]*monarch.UpdateTransactionParams)
	}
	cp := *params
	s.updates[id] = &cp
	if params.CategoryID != nil {
		tx.Category = &monarch.TransactionCategory{ID: *params.CategoryID}
	}
	if params.Notes != nil {
		tx.Notes = *params.Notes
	}
	if params.NeedsReview != nil {
		tx.NeedsReview = *params.NeedsReview
	}
	return tx, nil
}

func (s *applyTestTxService) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.txns, id)
	return nil
}
func (s *applyTestTxService) GetSummary(context.Context) (*monarch.TransactionSummary, error) {
	return nil, nil
}
func (s *applyTestTxService) GetSplits(_ context.Context, id string) ([]*monarch.TransactionSplit, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.splits[id], nil
}
func (s *applyTestTxService) UpdateSplits(_ context.Context, id string, splits []*monarch.TransactionSplit) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := make([]*monarch.TransactionSplit, len(splits))
	for i, sp := range splits {
		cp := *sp
		cp.ID = id + "-sp-" + string(rune('1'+i))
		copied[i] = &cp
		if s.txns != nil {
			s.txns[cp.ID] = &monarch.Transaction{
				ID:                 cp.ID,
				Amount:             cp.Amount,
				Notes:              cp.Notes,
				IsSplitTransaction: true,
			}
		}
	}
	s.splits[id] = copied
	if tx := s.txns[id]; tx != nil {
		tx.HasSplits = len(splits) > 0
	}
	return nil
}
func (s *applyTestTxService) Categories() monarch.TransactionCategoryService {
	return &applyTestCatService{categories: s.categories}
}

type applyTestProvider struct {
	name    string
	display string
	orders  []providers.Order
	fetches atomic.Int32
}

func (p *applyTestProvider) Name() string        { return p.name }
func (p *applyTestProvider) DisplayName() string { return p.display }
func (p *applyTestProvider) FetchOrders(context.Context, providers.FetchOptions) (providers.FetchResult, error) {
	p.fetches.Add(1)
	return providers.FetchResult{Orders: p.orders}, nil
}
func (p *applyTestProvider) GetOrderDetails(_ context.Context, id string) (providers.Order, error) {
	p.fetches.Add(1)
	for _, o := range p.orders {
		if o.GetID() == id {
			return o, nil
		}
	}
	return nil, nil
}
func (p *applyTestProvider) HealthCheck(context.Context) error { return nil }

type applyTestBackend struct {
	calls atomic.Int32
}

func (b *applyTestBackend) Info() categorizer.BackendInfo {
	return categorizer.BackendInfo{Provider: "test-llm", Model: "test", DefaultReviewThreshold: 0.75}
}

func (b *applyTestBackend) Classify(_ context.Context, req categorizer.ClassifyRequest) (*categorizer.ClassifyResponse, error) {
	b.calls.Add(1)
	decs := make([]categorizer.ItemDecision, len(req.Items))
	for i := range req.Items {
		decs[i] = categorizer.ItemDecision{CategoryID: "cat_groc", Confidence: 0.55}
	}
	return &categorizer.ClassifyResponse{Decisions: decs}, nil
}

func waitJobTerminal(t *testing.T, svc *SyncService, jobID string) *SyncJob {
	t.Helper()
	var job *SyncJob
	require.Eventually(t, func() bool {
		svc.jobsMutex.RLock()
		raw, ok := svc.jobs[jobID]
		done := ok && !raw.workerRunning &&
			(raw.Status == StatusCompleted || raw.Status == StatusFailed || raw.Status == StatusCancelled)
		if done {
			job = svc.cloneSyncJob(raw)
		}
		svc.jobsMutex.RUnlock()
		return done
	}, 5*time.Second, 10*time.Millisecond)
	return job
}

func TestSyncService_StagedDryRunAndApply_EndToEndAndRejectionPaths(t *testing.T) {
	testenv.Isolate(t)

	nowVal := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return nowVal
	}
	advanceTime := func(d time.Duration) {
		nowMu.Lock()
		nowVal = nowVal.Add(d)
		nowMu.Unlock()
	}

	dbPath := filepath.Join(t.TempDir(), "service_staged.db")
	store, err := storage.NewStorage(dbPath)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	orderDate := time.Now().AddDate(0, 0, -1).Truncate(24 * time.Hour)
	order := syncTestOrder{
		id:           "COSTCO-SVC-1",
		date:         orderDate,
		total:        35.00,
		providerName: "Costco",
		items: []providers.OrderItem{
			syncTestItem{name: "Organic Milk", price: 15.00},
			syncTestItem{name: "Paper Towels", price: 20.00},
		},
	}

	txSvc := &applyTestTxService{
		txns: map[string]*monarch.Transaction{
			"tx-svc-1": {
				ID:       "tx-svc-1",
				Amount:   -35.00,
				Date:     monarch.Date{Time: orderDate},
				Merchant: &monarch.Merchant{ID: "m1", Name: "Costco"},
				Category: &monarch.TransactionCategory{ID: "cat_shop", Name: "Shopping"},
				Account:  &monarch.Account{ID: "acct-1"},
			},
		},
		splits: make(map[string][]*monarch.TransactionSplit),
		categories: []*monarch.TransactionCategory{
			{ID: "cat_groc", Name: "Groceries", Group: &monarch.CategoryGroup{ID: "g1", Name: "Food", Type: "expense"}},
			{ID: "cat_home", Name: "Household", Group: &monarch.CategoryGroup{ID: "g2", Name: "Home", Type: "expense"}},
			{ID: "cat_shop", Name: "Shopping", Group: &monarch.CategoryGroup{ID: "g3", Name: "Shopping", Type: "expense"}},
		},
	}
	backend := &applyTestBackend{}
	catCache := clients.NewStorageCache(store, testLogger())
	sc := &clients.Clients{
		Monarch:     &monarch.Client{Transactions: txSvc},
		Categorizer: categorizer.NewCategorizerWithBackend(backend, catCache),
	}

	provider := &applyTestProvider{name: "costco", display: "Costco", orders: []providers.Order{order}}
	cfg := &config.Config{
		Storage: config.StorageConfig{DatabasePath: dbPath},
	}

	svc := NewSyncService(cfg, sc, store, testLogger(), map[string]ProviderFactory{
		"costco": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
			return provider, nil
		},
	}, WithNow(nowFn), WithProposalTTL(10*time.Minute))

	// 1. Start dry-run sync and wait for completion.
	dryJobID, err := svc.StartSync(context.Background(), SyncRequest{
		Provider:     "costco",
		DryRun:       true,
		LookbackDays: 14,
	})
	require.NoError(t, err)
	dryJob := waitJobTerminal(t, svc, dryJobID)
	require.Equal(t, StatusCompleted, dryJob.Status)
	require.NotNil(t, dryJob.StagedProposal)
	assert.Equal(t, ProposalStatusReady, dryJob.StagedProposal.Status)
	assert.Equal(t, 1, dryJob.StagedProposal.ApplicableOrders)
	assert.NotEmpty(t, dryJob.StagedProposal.ProposalHash)
	assert.Equal(t, int32(1), provider.fetches.Load())
	assert.Equal(t, int32(1), backend.calls.Load())

	hash := dryJob.StagedProposal.ProposalHash

	// 2. Rejections: unconfirmed, missing hash, bad hash, invalid override.
	_, err = svc.ApplyStagedProposal(context.Background(), dryJobID, ApplyProposalRequest{
		ProposalHash: hash,
		Confirm:      false,
	})
	require.ErrorIs(t, err, ErrInvalidApplyRequest)

	_, err = svc.ApplyStagedProposal(context.Background(), dryJobID, ApplyProposalRequest{
		ProposalHash: "wrong-hash",
		Confirm:      true,
	})
	require.ErrorIs(t, err, ErrProposalStale)

	_, err = svc.ApplyStagedProposal(context.Background(), dryJobID, ApplyProposalRequest{
		ProposalHash: hash,
		Confirm:      true,
		Overrides: []appsync.ItemOverrideInput{
			{OrderID: "COSTCO-SVC-1", ItemName: "Paper Towels", CategoryID: "cat_does_not_exist"},
		},
	})
	require.ErrorIs(t, err, ErrInvalidApplyRequest)

	// 3. Apply with override: Paper Towels -> Household.
	idx1 := 1
	applyStart, err := svc.ApplyStagedProposal(context.Background(), dryJobID, ApplyProposalRequest{
		ProposalHash:  hash,
		Confirm:       true,
		SaveOverrides: true,
		Overrides: []appsync.ItemOverrideInput{
			{OrderID: "COSTCO-SVC-1", ItemName: "Paper Towels", ItemIndex: &idx1, CategoryID: "cat_home"},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, dryJobID, applyStart.SourceJobID)
	assert.Equal(t, hash, applyStart.ProposalHash)

	applyJob := waitJobTerminal(t, svc, applyStart.JobID)
	require.Equal(t, StatusCompleted, applyJob.Status)
	require.NotNil(t, applyJob.Result)
	assert.Equal(t, 1, applyJob.Result.ProcessedCount)
	assert.Equal(t, 0, applyJob.Result.ErrorCount)
	assert.Equal(t, int32(1), provider.fetches.Load(), "apply must not re-fetch retailer orders")
	assert.Equal(t, int32(1), backend.calls.Load(), "apply must not re-call LLM")

	// Verify exact Monarch splits written.
	txSvc.mu.Lock()
	splits := txSvc.splits["tx-svc-1"]
	txSvc.mu.Unlock()
	require.Len(t, splits, 2)
	amounts := map[string]float64{}
	for _, sp := range splits {
		amounts[sp.CategoryID] = sp.Amount
	}
	assert.InDelta(t, -15.00, amounts["cat_groc"], 0.001)
	assert.InDelta(t, -20.00, amounts["cat_home"], 0.001)

	// Verify snapshots, processing record, and user cache override.
	snaps, err := store.GetTransactionSnapshots("COSTCO-SVC-1")
	require.NoError(t, err)
	require.Len(t, snaps, 1)

	cached, err := store.PeekCachedCategory("paper towels")
	require.NoError(t, err)
	require.NotNil(t, cached)
	assert.Equal(t, "cat_home", cached.CategoryID)
	assert.Equal(t, storage.CacheSourceUser, cached.Source)

	// Source dry-run job now shows applied status and rejects second apply with ErrProposalAlreadyApplied.
	updatedDry, err := svc.GetSyncJob(dryJobID)
	require.NoError(t, err)
	require.NotNil(t, updatedDry.StagedProposal)
	assert.Equal(t, ProposalStatusApplied, updatedDry.StagedProposal.Status)
	assert.Equal(t, applyStart.JobID, updatedDry.StagedProposal.AppliedJobID)
	assert.NotNil(t, updatedDry.StagedProposal.AppliedAt)

	_, err = svc.ApplyStagedProposal(context.Background(), dryJobID, ApplyProposalRequest{
		ProposalHash: hash,
		Confirm:      true,
	})
	require.ErrorIs(t, err, ErrProposalAlreadyApplied)

	// 4. Test TTL expiration on a fresh dry-run (with Force so it stages despite already-processed order).
	dryJob2ID, err := svc.StartSync(context.Background(), SyncRequest{
		Provider:     "costco",
		DryRun:       true,
		Force:        true,
		LookbackDays: 14,
	})
	require.NoError(t, err)
	dryJob2 := waitJobTerminal(t, svc, dryJob2ID)
	require.Equal(t, StatusCompleted, dryJob2.Status)
	// tx-svc-1 now has HasSplits=true, so dryJob2 skipped it -> 0 applicable orders -> ErrProposalNotStaged!
	assert.Nil(t, dryJob2.StagedProposal)
	_, err = svc.ApplyStagedProposal(context.Background(), dryJob2ID, ApplyProposalRequest{
		ProposalHash: "any",
		Confirm:      true,
	})
	require.ErrorIs(t, err, ErrProposalNotStaged)

	// 5. Reset HasSplits & add a new order to verify TTL expiration + Layer 1 staleness.
	order2 := syncTestOrder{
		id:           "COSTCO-SVC-2",
		date:         orderDate,
		total:        22.00,
		providerName: "Costco",
		items:        []providers.OrderItem{syncTestItem{name: "Apples", price: 22.00}},
	}
	provider.orders = []providers.Order{order2}
	txSvc.mu.Lock()
	txSvc.txns["tx-svc-2"] = &monarch.Transaction{
		ID:       "tx-svc-2",
		Amount:   -22.00,
		Date:     monarch.Date{Time: orderDate},
		Merchant: &monarch.Merchant{ID: "m1", Name: "Costco"},
		Category: &monarch.TransactionCategory{ID: "cat_shop", Name: "Shopping"},
	}
	txSvc.mu.Unlock()

	dryJob3ID, err := svc.StartSync(context.Background(), SyncRequest{Provider: "costco", DryRun: true, LookbackDays: 14})
	require.NoError(t, err)
	dryJob3 := waitJobTerminal(t, svc, dryJob3ID)
	require.NotNil(t, dryJob3.StagedProposal)

	// Advance clock past 10m TTL -> GetSyncJob reports expired and Apply rejects with ErrProposalExpired.
	advanceTime(11 * time.Minute)
	expiredView, err := svc.GetSyncJob(dryJob3ID)
	require.NoError(t, err)
	assert.Equal(t, ProposalStatusExpired, expiredView.StagedProposal.Status)

	_, err = svc.ApplyStagedProposal(context.Background(), dryJob3ID, ApplyProposalRequest{
		ProposalHash: dryJob3.StagedProposal.ProposalHash,
		Confirm:      true,
	})
	require.ErrorIs(t, err, ErrProposalExpired)

	// 6. Layer 1 staleness: another process commits order2 in SQLite before apply -> ErrProposalStale.
	dryJob4ID, err := svc.StartSync(context.Background(), SyncRequest{Provider: "costco", DryRun: true, LookbackDays: 14})
	require.NoError(t, err)
	dryJob4 := waitJobTerminal(t, svc, dryJob4ID)
	require.NotNil(t, dryJob4.StagedProposal)

	require.NoError(t, store.SaveRecord(&storage.ProcessingRecord{
		OrderID:       "COSTCO-SVC-2",
		Provider:      "Costco",
		TransactionID: "tx-svc-2",
		OrderDate:     orderDate,
		ProcessedAt:   nowFn(),
		Status:        "success",
		DryRun:        false,
	}))

	_, err = svc.ApplyStagedProposal(context.Background(), dryJob4ID, ApplyProposalRequest{
		ProposalHash: dryJob4.StagedProposal.ProposalHash,
		Confirm:      true,
	})
	require.ErrorIs(t, err, ErrProposalStale)
}

func TestSyncService_StagedMultiSyncApply(t *testing.T) {
	testenv.Isolate(t)

	dbPath := filepath.Join(t.TempDir(), "multi_staged.db")
	store, err := storage.NewStorage(dbPath)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	orderDate := time.Now().AddDate(0, 0, -1).Truncate(24 * time.Hour)
	order := syncTestOrder{
		id:           "COSTCO-MULTI-1",
		date:         orderDate,
		total:        18.00,
		providerName: "Costco",
		items:        []providers.OrderItem{syncTestItem{name: "Coffee Beans", price: 18.00}},
	}
	txSvc := &applyTestTxService{
		txns: map[string]*monarch.Transaction{
			"tx-multi-1": {
				ID:       "tx-multi-1",
				Amount:   -18.00,
				Date:     monarch.Date{Time: orderDate},
				Merchant: &monarch.Merchant{ID: "m1", Name: "Costco"},
				Category: &monarch.TransactionCategory{ID: "cat_shop", Name: "Shopping"},
			},
		},
		splits: make(map[string][]*monarch.TransactionSplit),
		categories: []*monarch.TransactionCategory{
			{ID: "cat_groc", Name: "Groceries", Group: &monarch.CategoryGroup{ID: "g1", Name: "Food", Type: "expense"}},
			{ID: "cat_home", Name: "Household", Group: &monarch.CategoryGroup{ID: "g2", Name: "Home", Type: "expense"}},
		},
	}
	sc := &clients.Clients{
		Monarch:     &monarch.Client{Transactions: txSvc},
		Categorizer: categorizer.NewCategorizerWithBackend(&applyTestBackend{}, nil),
	}
	provider := &applyTestProvider{name: "costco", display: "Costco", orders: []providers.Order{order}}
	cfg := &config.Config{Storage: config.StorageConfig{DatabasePath: dbPath}}

	svc := NewSyncService(cfg, sc, store, testLogger(), map[string]ProviderFactory{
		"costco": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
			return provider, nil
		},
	}, WithTargetDiscoverer(func(*config.Config) (targets.Discovery, error) {
		return targets.Discovery{CostcoAccounts: []string{""}}, nil
	}))

	dryJobID, err := svc.StartMultiSync(context.Background(), MultiSyncRequest{
		Providers: []string{"costco"},
		DryRun:    true,
	})
	require.NoError(t, err)
	dryJob := waitJobTerminal(t, svc, dryJobID)
	require.Equal(t, StatusCompleted, dryJob.Status)
	require.NotNil(t, dryJob.StagedProposal)
	assert.Equal(t, 1, dryJob.StagedProposal.ApplicableOrders)

	applyStart, err := svc.ApplyStagedProposal(context.Background(), dryJobID, ApplyProposalRequest{
		ProposalHash:  dryJob.StagedProposal.ProposalHash,
		Confirm:       true,
		SaveOverrides: true,
		Overrides: []appsync.ItemOverrideInput{
			{OrderID: "COSTCO-MULTI-1", ItemName: "Coffee Beans", CategoryID: "cat_home"},
		},
	})
	require.NoError(t, err)
	applyJob := waitJobTerminal(t, svc, applyStart.JobID)
	require.Equal(t, StatusCompleted, applyJob.Status)
	require.NotNil(t, applyJob.MultiResult)
	assert.Equal(t, 1, applyJob.MultiResult.TotalProcessed)

	txSvc.mu.Lock()
	upd := txSvc.updates["tx-multi-1"]
	txSvc.mu.Unlock()
	require.NotNil(t, upd)
	require.NotNil(t, upd.CategoryID)
	assert.Equal(t, "cat_home", *upd.CategoryID)
}

func TestSyncService_ApplyStagedProposal_ConflictRollbackAndCleanup(t *testing.T) {
	testenv.Isolate(t)

	nowVal := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return nowVal
	}

	orderDate := time.Now().AddDate(0, 0, -1).Truncate(24 * time.Hour)
	order := syncTestOrder{
		id:           "COSTCO-LOCK-1",
		date:         orderDate,
		total:        14.00,
		providerName: "Costco",
		items:        []providers.OrderItem{syncTestItem{name: "Oat Milk", price: 14.00}},
	}
	txSvc := &applyTestTxService{
		txns: map[string]*monarch.Transaction{
			"tx-lock-1": {
				ID:       "tx-lock-1",
				Amount:   -14.00,
				Date:     monarch.Date{Time: orderDate},
				Merchant: &monarch.Merchant{ID: "m1", Name: "Costco"},
			},
		},
		splits: make(map[string][]*monarch.TransactionSplit),
		categories: []*monarch.TransactionCategory{
			{ID: "cat_groc", Name: "Groceries", Group: &monarch.CategoryGroup{ID: "g1", Name: "Food", Type: "expense"}},
		},
	}
	sc := &clients.Clients{
		Monarch:     &monarch.Client{Transactions: txSvc},
		Categorizer: categorizer.NewCategorizerWithBackend(&applyTestBackend{}, nil),
	}
	repo := storage.NewMockRepository()
	svc := NewSyncService(&config.Config{}, sc, repo, testLogger(), map[string]ProviderFactory{
		"costco": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
			return &applyTestProvider{name: "costco", display: "Costco", orders: []providers.Order{order}}, nil
		},
	}, WithNow(nowFn), WithProposalTTL(5*time.Minute))

	dryID, err := svc.StartSync(context.Background(), SyncRequest{Provider: "costco", DryRun: true, LookbackDays: 14})
	require.NoError(t, err)
	dryJob := waitJobTerminal(t, svc, dryID)
	require.NotNil(t, dryJob.StagedProposal)
	hash := dryJob.StagedProposal.ProposalHash

	// Hold the costco provider lock -> apply fails with ErrSyncAlreadyRunning and rolls back to ready.
	require.True(t, svc.tryLockProvider("costco"))
	_, err = svc.ApplyStagedProposal(context.Background(), dryID, ApplyProposalRequest{
		ProposalHash: hash,
		Confirm:      true,
	})
	require.ErrorIs(t, err, ErrSyncAlreadyRunning)
	svc.unlockProvider("costco")

	afterConflict, err := svc.GetSyncJob(dryID)
	require.NoError(t, err)
	assert.Equal(t, ProposalStatusReady, afterConflict.StagedProposal.Status, "conflict must roll back reservation to ready")

	// CleanupOldJobs transitions expired proposals and clears staged payloads.
	nowMu.Lock()
	nowVal = nowVal.Add(10 * time.Minute)
	nowMu.Unlock()
	svc.CleanupOldJobs(24 * time.Hour)

	expiredJob, err := svc.GetSyncJob(dryID)
	require.NoError(t, err)
	assert.Equal(t, ProposalStatusExpired, expiredJob.StagedProposal.Status)

	// Shutdown rejects apply cleanly.
	require.NoError(t, svc.Shutdown(context.Background()))
	_, err = svc.ApplyStagedProposal(context.Background(), dryID, ApplyProposalRequest{
		ProposalHash: hash,
		Confirm:      true,
	})
	require.ErrorIs(t, err, ErrServiceShuttingDown)
}

func TestSyncService_ApplyStagedProposal_DriftMarksSourceFailedAndChecksRefundDedup(t *testing.T) {
	testenv.Isolate(t)

	orderDate := time.Now().AddDate(0, 0, -1).Truncate(24 * time.Hour)
	order := syncTestOrder{
		id:           "COSTCO-DRIFT-1",
		date:         orderDate,
		total:        22.00,
		providerName: "Costco",
		items:        []providers.OrderItem{syncTestItem{name: "Almonds", price: 22.00}},
	}
	txSvc := &applyTestTxService{
		txns: map[string]*monarch.Transaction{
			"tx-orig": {
				ID:       "tx-orig",
				Amount:   -22.00,
				Date:     monarch.Date{Time: orderDate},
				Merchant: &monarch.Merchant{ID: "m1", Name: "Costco"},
			},
		},
		splits: make(map[string][]*monarch.TransactionSplit),
		categories: []*monarch.TransactionCategory{
			{ID: "cat_groc", Name: "Groceries", Group: &monarch.CategoryGroup{ID: "g1", Name: "Food", Type: "expense"}},
		},
	}
	sc := &clients.Clients{
		Monarch:     &monarch.Client{Transactions: txSvc},
		Categorizer: categorizer.NewCategorizerWithBackend(&applyTestBackend{}, nil),
	}
	repo := storage.NewMockRepository()
	svc := NewSyncService(&config.Config{}, sc, repo, testLogger(), map[string]ProviderFactory{
		"costco": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
			return &applyTestProvider{name: "costco", display: "Costco", orders: []providers.Order{order}}, nil
		},
	})

	dryID, err := svc.StartSync(context.Background(), SyncRequest{Provider: "costco", DryRun: true, LookbackDays: 14})
	require.NoError(t, err)
	dryJob := waitJobTerminal(t, svc, dryID)
	require.NotNil(t, dryJob.StagedProposal)
	hash := dryJob.StagedProposal.ProposalHash

	// Replace Monarch transaction tx-orig with tx-different before applying -> drift error during replay.
	txSvc.mu.Lock()
	delete(txSvc.txns, "tx-orig")
	txSvc.txns["tx-different"] = &monarch.Transaction{
		ID:       "tx-different",
		Amount:   -22.00,
		Date:     monarch.Date{Time: orderDate},
		Merchant: &monarch.Merchant{ID: "m1", Name: "Costco"},
	}
	txSvc.mu.Unlock()

	applyStart, err := svc.ApplyStagedProposal(context.Background(), dryID, ApplyProposalRequest{
		ProposalHash: hash,
		Confirm:      true,
	})
	require.NoError(t, err)
	applyJob := waitJobTerminal(t, svc, applyStart.JobID)
	require.Equal(t, StatusCompleted, applyJob.Status)
	require.NotNil(t, applyJob.Result)
	assert.Equal(t, 1, applyJob.Result.ErrorCount)
	assert.Equal(t, 0, applyJob.Result.ProcessedCount)

	// Source proposal must be marked failed (NOT applied) with AppliedAt unset, and retry must return ErrProposalStale.
	sourceAfter, err := svc.GetSyncJob(dryID)
	require.NoError(t, err)
	require.NotNil(t, sourceAfter.StagedProposal)
	assert.Equal(t, ProposalStatusFailed, sourceAfter.StagedProposal.Status)
	assert.Nil(t, sourceAfter.StagedProposal.AppliedAt)

	_, err = svc.ApplyStagedProposal(context.Background(), dryID, ApplyProposalRequest{
		ProposalHash: hash,
		Confirm:      true,
	})
	require.ErrorIs(t, err, ErrProposalStale)

	// Direct checkStagedOrdersUnprocessed checks Walmart #refund parent ID and Amazon refund-group returns.
	issued := orderDate
	ret1 := amazonprovider.ReturnRecord{OrderID: "AMZ-G1", RMAID: "RMA-G1", RefundAmount: 10.0, HasRefundTotal: true, RefundIssuedAt: &issued}
	require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
		OrderID:     amazonprovider.NewRefundOrder(ret1).GetID(),
		Provider:    "amazon",
		Status:      "success",
		ProcessedAt: time.Now(),
	}))
	err = svc.checkStagedOrdersUnprocessed([]appsync.StagedTargetData{
		{
			Target:        targets.Target{Provider: "amazon"},
			Entries:       []appsync.StagedOrderEntry{{OrderID: "refund-group-2026-12-20-$10.00"}},
			AmazonReturns: []amazonprovider.ReturnRecord{ret1},
		},
	})
	require.ErrorIs(t, err, ErrProposalStale)

	require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
		OrderID:     "WM-REF-PARENT",
		Provider:    "walmart",
		Status:      "success",
		ProcessedAt: time.Now(),
	}))
	err = svc.checkStagedOrdersUnprocessed([]appsync.StagedTargetData{
		{
			Target:  targets.Target{Provider: "walmart"},
			Entries: []appsync.StagedOrderEntry{{OrderID: "WM-REF-PARENT#refund"}},
		},
	})
	require.ErrorIs(t, err, ErrProposalStale)
}

func TestSyncService_ApplyStagedProposal_PartialSkipMarksSourceFailed(t *testing.T) {
	testenv.Isolate(t)

	orderDate := time.Now().AddDate(0, 0, -1).Truncate(24 * time.Hour)
	order1 := syncTestOrder{
		id:           "COSTCO-PART-1",
		date:         orderDate,
		total:        20.00,
		providerName: "Costco",
		items:        []providers.OrderItem{syncTestItem{name: "Coffee", price: 20.00}},
	}
	order2 := syncTestOrder{
		id:           "COSTCO-PART-2",
		date:         orderDate,
		total:        30.00,
		providerName: "Costco",
		items:        []providers.OrderItem{syncTestItem{name: "Olive Oil", price: 30.00}},
	}

	txSvc := &applyTestTxService{
		txns: map[string]*monarch.Transaction{
			"tx-part-1": {
				ID:       "tx-part-1",
				Amount:   -20.00,
				Date:     monarch.Date{Time: orderDate},
				Merchant: &monarch.Merchant{ID: "m1", Name: "Costco"},
			},
			"tx-part-2": {
				ID:       "tx-part-2",
				Amount:   -30.00,
				Date:     monarch.Date{Time: orderDate},
				Merchant: &monarch.Merchant{ID: "m1", Name: "Costco"},
			},
		},
		splits: make(map[string][]*monarch.TransactionSplit),
		categories: []*monarch.TransactionCategory{
			{ID: "cat_groc", Name: "Groceries", Group: &monarch.CategoryGroup{ID: "g1", Name: "Food", Type: "expense"}},
		},
	}
	sc := &clients.Clients{
		Monarch:     &monarch.Client{Transactions: txSvc},
		Categorizer: categorizer.NewCategorizerWithBackend(&applyTestBackend{}, nil),
	}
	repo := storage.NewMockRepository()
	svc := NewSyncService(&config.Config{}, sc, repo, testLogger(), map[string]ProviderFactory{
		"costco": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
			return &applyTestProvider{name: "costco", display: "Costco", orders: []providers.Order{order1, order2}}, nil
		},
	})

	dryID, err := svc.StartSync(context.Background(), SyncRequest{Provider: "costco", DryRun: true, LookbackDays: 14})
	require.NoError(t, err)
	dryJob := waitJobTerminal(t, svc, dryID)
	require.NotNil(t, dryJob.StagedProposal)
	assert.Equal(t, 2, dryJob.StagedProposal.ApplicableOrders)

	// Before apply, tx-part-1 gains HasSplits in Monarch -> order1 skips before review while order2 applies.
	txSvc.mu.Lock()
	txSvc.txns["tx-part-1"].HasSplits = true
	txSvc.mu.Unlock()

	applyStart, err := svc.ApplyStagedProposal(context.Background(), dryID, ApplyProposalRequest{
		ProposalHash: dryJob.StagedProposal.ProposalHash,
		Confirm:      true,
	})
	require.NoError(t, err)
	applyJob := waitJobTerminal(t, svc, applyStart.JobID)
	require.Equal(t, StatusCompleted, applyJob.Status)
	require.NotNil(t, applyJob.Result)
	assert.Equal(t, 1, applyJob.Result.ProcessedCount)
	assert.Equal(t, 1, applyJob.Result.SkippedCount)

	// Because only 1 of 2 staged entries applied, source proposal must NOT be marked applied.
	sourceAfter, err := svc.GetSyncJob(dryID)
	require.NoError(t, err)
	require.NotNil(t, sourceAfter.StagedProposal)
	assert.Equal(t, ProposalStatusFailed, sourceAfter.StagedProposal.Status)
	assert.Nil(t, sourceAfter.StagedProposal.AppliedAt)
}
