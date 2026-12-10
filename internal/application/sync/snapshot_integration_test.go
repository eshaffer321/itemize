package sync

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	amazongo "github.com/eshaffer321/amazon-go"
	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	amazonprovider "github.com/eshaffer321/itemize/internal/adapters/providers/amazon"
	"github.com/eshaffer321/itemize/internal/application/undo"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type integProvider struct {
	name    string
	display string
	orders  []providers.Order
}

func (p *integProvider) Name() string        { return p.name }
func (p *integProvider) DisplayName() string { return p.display }
func (p *integProvider) FetchOrders(_ context.Context, _ providers.FetchOptions) ([]providers.Order, error) {
	return p.orders, nil
}
func (p *integProvider) GetOrderDetails(_ context.Context, id string) (providers.Order, error) {
	for _, o := range p.orders {
		if o.GetID() == id {
			return o, nil
		}
	}
	return nil, nil
}
func (p *integProvider) SupportsDeliveryTips() bool  { return false }
func (p *integProvider) SupportsRefunds() bool       { return false }
func (p *integProvider) SupportsBulkFetch() bool     { return true }
func (p *integProvider) GetRateLimit() time.Duration { return 0 }
func (p *integProvider) HealthCheck(context.Context) error {
	return nil
}

type integCatService struct {
	categories []*monarch.TransactionCategory
}

func (s *integCatService) List(context.Context) ([]*monarch.TransactionCategory, error) {
	return s.categories, nil
}
func (s *integCatService) Create(context.Context, *monarch.CreateCategoryParams) (*monarch.TransactionCategory, error) {
	return nil, nil
}
func (s *integCatService) Delete(context.Context, string) error            { return nil }
func (s *integCatService) DeleteMultiple(context.Context, ...string) error { return nil }
func (s *integCatService) GetGroups(context.Context) ([]*monarch.CategoryGroup, error) {
	return nil, nil
}

type integQueryBuilder struct {
	txns []*monarch.Transaction
}

func (b *integQueryBuilder) Between(time.Time, time.Time) monarch.TransactionQueryBuilder { return b }
func (b *integQueryBuilder) WithAccounts(...string) monarch.TransactionQueryBuilder       { return b }
func (b *integQueryBuilder) WithCategories(...string) monarch.TransactionQueryBuilder     { return b }
func (b *integQueryBuilder) WithTags(...string) monarch.TransactionQueryBuilder           { return b }
func (b *integQueryBuilder) WithMinAmount(float64) monarch.TransactionQueryBuilder        { return b }
func (b *integQueryBuilder) WithMaxAmount(float64) monarch.TransactionQueryBuilder        { return b }
func (b *integQueryBuilder) WithMerchant(string) monarch.TransactionQueryBuilder          { return b }
func (b *integQueryBuilder) Search(string) monarch.TransactionQueryBuilder                { return b }
func (b *integQueryBuilder) Limit(int) monarch.TransactionQueryBuilder                    { return b }
func (b *integQueryBuilder) Offset(int) monarch.TransactionQueryBuilder                   { return b }
func (b *integQueryBuilder) Stream(context.Context) (<-chan *monarch.Transaction, <-chan error) {
	return nil, nil
}
func (b *integQueryBuilder) Execute(context.Context) (*monarch.TransactionList, error) {
	return &monarch.TransactionList{Transactions: b.txns, TotalCount: len(b.txns)}, nil
}

type integTxService struct {
	txns       map[string]*monarch.Transaction
	splits     map[string][]*monarch.TransactionSplit
	categories []*monarch.TransactionCategory
	calls      []string
	redirects  map[string]string // pending ID -> posted ID, followed by Get
	getErrs    map[string]error  // failures returned by Get
}

func (s *integTxService) Query() monarch.TransactionQueryBuilder {
	list := make([]*monarch.Transaction, 0, len(s.txns))
	for _, tx := range s.txns {
		list = append(list, tx)
	}
	return &integQueryBuilder{txns: list}
}

func (s *integTxService) Get(_ context.Context, id string) (*monarch.TransactionDetails, error) {
	if err := s.getErrs[id]; err != nil {
		return nil, err
	}
	if posted, ok := s.redirects[id]; ok {
		id = posted
	}
	tx, ok := s.txns[id]
	if !ok {
		return nil, monarch.ErrNotFound
	}
	return &monarch.TransactionDetails{Transaction: tx}, nil
}

func (s *integTxService) Create(context.Context, *monarch.CreateTransactionParams) (*monarch.Transaction, error) {
	return nil, nil
}

func (s *integTxService) Update(_ context.Context, id string, params *monarch.UpdateTransactionParams) (*monarch.Transaction, error) {
	s.calls = append(s.calls, "update:"+id)
	tx, ok := s.txns[id]
	if !ok {
		return nil, monarch.ErrNotFound
	}
	if params.CategoryID != nil {
		name := *params.CategoryID
		for _, c := range s.categories {
			if c.ID == *params.CategoryID {
				name = c.Name
			}
		}
		tx.Category = &monarch.TransactionCategory{ID: *params.CategoryID, Name: name}
	}
	if params.Notes != nil {
		tx.Notes = *params.Notes
	}
	if params.NeedsReview != nil {
		tx.NeedsReview = *params.NeedsReview
	}
	if params.OwnerUserID != nil {
		if *params.OwnerUserID == "" {
			tx.OwnedByUser = nil
		} else {
			tx.OwnedByUser = &monarch.HouseholdUser{ID: *params.OwnerUserID}
		}
	}
	return tx, nil
}

func (s *integTxService) Delete(_ context.Context, id string) error {
	delete(s.txns, id)
	return nil
}
func (s *integTxService) GetSummary(context.Context) (*monarch.TransactionSummary, error) {
	return nil, nil
}
func (s *integTxService) GetSplits(_ context.Context, id string) ([]*monarch.TransactionSplit, error) {
	return s.splits[id], nil
}
func (s *integTxService) UpdateSplits(_ context.Context, id string, splits []*monarch.TransactionSplit) error {
	s.calls = append(s.calls, "update_splits:"+id)
	if len(splits) == 0 {
		delete(s.splits, id)
		return nil
	}
	copied := make([]*monarch.TransactionSplit, len(splits))
	for i, sp := range splits {
		cp := *sp
		cp.ID = id + "-sp-" + string(rune('1'+i))
		copied[i] = &cp
	}
	s.splits[id] = copied
	return nil
}
func (s *integTxService) Categories() monarch.TransactionCategoryService {
	return &integCatService{categories: s.categories}
}

type integTagService struct {
	txns  map[string]*monarch.Transaction
	tags  []*monarch.Tag
	calls *[]string
}

func (s *integTagService) List(context.Context) ([]*monarch.Tag, error) { return s.tags, nil }
func (s *integTagService) Create(_ context.Context, name, color string) (*monarch.Tag, error) {
	t := &monarch.Tag{ID: "sync-tag", Name: name, Color: color}
	s.tags = append(s.tags, t)
	return t, nil
}
func (s *integTagService) SetTransactionTags(_ context.Context, id string, tagIDs ...string) error {
	*s.calls = append(*s.calls, "set_tags:"+id)
	tx, ok := s.txns[id]
	if !ok {
		return monarch.ErrNotFound
	}
	tx.Tags = nil
	for _, tid := range tagIDs {
		tx.Tags = append(tx.Tags, &monarch.Tag{ID: tid, Name: tid})
	}
	return nil
}

type integHouseholdService struct {
	hh *monarch.Household
}

func (s *integHouseholdService) Get(context.Context) (*monarch.Household, error) {
	return s.hh, nil
}

func TestSnapshotAndUndo_EndToEndWithSQLite(t *testing.T) {
	ctx := context.Background()
	orderDate := time.Now().AddDate(0, 0, -2).Truncate(24 * time.Hour)

	cats := []*monarch.TransactionCategory{
		{ID: "cat-uncat", Name: "Uncategorized", Group: &monarch.CategoryGroup{Type: "expense"}},
		{ID: "cat-groc", Name: "Groceries", Group: &monarch.CategoryGroup{Type: "expense"}},
		{ID: "cat-home", Name: "Home", Group: &monarch.CategoryGroup{Type: "expense"}},
	}

	t.Run("dry-run writes zero snapshots; live single sync captures snapshot, undo restores, resync runs without -force", func(t *testing.T) {
		store, err := storage.NewStorage(filepath.Join(t.TempDir(), "itemize.db"))
		require.NoError(t, err)
		defer func() { _ = store.Close() }()

		txSvc := &integTxService{
			categories: cats,
			splits:     map[string][]*monarch.TransactionSplit{},
			txns: map[string]*monarch.Transaction{
				"TXN-1": {
					ID:          "TXN-1",
					Date:        monarch.Date{Time: orderDate},
					Amount:      -25.00,
					Merchant:    &monarch.Merchant{Name: "COSTCO"},
					Category:    &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
					Notes:       "initial note",
					NeedsReview: true,
					Tags:        []*monarch.Tag{{ID: "tag-user", Name: "KeepMe"}},
					OwnedByUser: &monarch.HouseholdUser{ID: "user-1", DisplayName: "Alice"},
				},
			},
		}
		tagSvc := &integTagService{
			txns:  txSvc.txns,
			tags:  []*monarch.Tag{{ID: "sync-tag", Name: "itemize"}},
			calls: &txSvc.calls,
		}
		hhSvc := &integHouseholdService{
			hh: &monarch.Household{
				Users: []*monarch.HouseholdUser{
					{ID: "user-1", DisplayName: "Alice"},
					{ID: "user-2", DisplayName: "Bob"},
				},
			},
		}
		mClient := &monarch.Client{Transactions: txSvc, Tags: tagSvc, Household: hhSvc}

		llm := &stubLLMChat{
			response: `{"categorizations":[{"item_name":"Organic Milk","category_id":"cat-groc","category_name":"Groceries","confidence":0.95}]}`,
		}
		cat := categorizer.NewCategorizer(llm, nil, "test-model")
		svcClients := &clients.Clients{
			Monarch:     mClient,
			Categorizer: cat,
			SyncTag:     "itemize",
		}
		prov := &integProvider{
			name:    "costco",
			display: "Costco",
			orders: []providers.Order{
				&mockSimpleOrder{
					id:           "ORD-INT-1",
					date:         orderDate,
					total:        25.00,
					subtotal:     25.00,
					providerName: "Costco",
					items:        []providers.OrderItem{&mockOrderItem{name: "Organic Milk", price: 25.00, quantity: 1}},
				},
			},
		}

		orch := NewOrchestrator(prov, svcClients, store, reconciliationTestLogger())

		// 1. Dry-run must write zero snapshots.
		dryRes, err := orch.Run(ctx, Options{DryRun: true, LookbackDays: 7, Owner: "Bob"})
		require.NoError(t, err)
		assert.Equal(t, 1, dryRes.ProcessedCount)
		drySnaps, err := store.GetTransactionSnapshots("ORD-INT-1")
		require.NoError(t, err)
		assert.Empty(t, drySnaps)
		assert.Empty(t, txSvc.calls)
		assert.False(t, store.IsProcessed("ORD-INT-1"))

		// 2. Live sync captures pre-mutation snapshot and updates Monarch.
		liveRes, err := orch.Run(ctx, Options{DryRun: false, LookbackDays: 7, Owner: "Bob"})
		require.NoError(t, err)
		assert.Equal(t, 1, liveRes.ProcessedCount)
		assert.True(t, store.IsProcessed("ORD-INT-1"))
		assert.Equal(t, "cat-groc", txSvc.txns["TXN-1"].Category.ID)
		assert.False(t, txSvc.txns["TXN-1"].NeedsReview)
		assert.Equal(t, "user-2", txSvc.txns["TXN-1"].OwnedByUser.ID)
		assert.Len(t, txSvc.txns["TXN-1"].Tags, 2)

		snaps, err := store.GetTransactionSnapshots("ORD-INT-1")
		require.NoError(t, err)
		require.Len(t, snaps, 1)
		assert.Equal(t, "cat-uncat", snaps[0].OriginalCategoryID)
		assert.Equal(t, "initial note", snaps[0].OriginalNotes)
		assert.True(t, snaps[0].OriginalNeedsReview)
		assert.Equal(t, []string{"tag-user"}, snaps[0].OriginalTagIDs)
		assert.Equal(t, "user-1", snaps[0].OriginalOwnerUserID)
		assert.True(t, snaps[0].OwnerModified)

		// 3. Undo restores original Monarch state and resets local dedup state.
		undoSvc := &undo.Service{Monarch: clients.NewMonarchAdapter(mClient, clients.MonarchAdapterOptions{}), Store: store}
		plan, err := undoSvc.Plan(ctx, undo.Options{OrderID: "ORD-INT-1"})
		require.NoError(t, err)
		applyRes, err := undoSvc.Apply(ctx, plan)
		require.NoError(t, err)
		assert.Equal(t, 1, applyRes.TransactionsRestored)
		assert.True(t, applyRes.LocalStateReset)
		assert.False(t, store.IsProcessed("ORD-INT-1"))
		claims, err := store.TransactionClaims()
		require.NoError(t, err)
		assert.Empty(t, claims)

		assert.Equal(t, "cat-uncat", txSvc.txns["TXN-1"].Category.ID)
		assert.Equal(t, "initial note", txSvc.txns["TXN-1"].Notes)
		assert.True(t, txSvc.txns["TXN-1"].NeedsReview)
		assert.Equal(t, "user-1", txSvc.txns["TXN-1"].OwnedByUser.ID)
		require.Len(t, txSvc.txns["TXN-1"].Tags, 1)
		assert.Equal(t, "tag-user", txSvc.txns["TXN-1"].Tags[0].ID)

		// 4. Second sync without -force re-processes the reverted order and captures a new snapshot.
		reRes, err := orch.Run(ctx, Options{DryRun: false, LookbackDays: 7, Owner: "Bob"})
		require.NoError(t, err)
		assert.Equal(t, 1, reRes.ProcessedCount)
		assert.True(t, store.IsProcessed("ORD-INT-1"))
		newSnaps, err := store.GetTransactionSnapshots("ORD-INT-1")
		require.NoError(t, err)
		require.Len(t, newSnaps, 1)
		assert.Equal(t, "cat-uncat", newSnaps[0].OriginalCategoryID)
	})

	t.Run("live split sync -> undo unsplits before updating metadata and resets dedup", func(t *testing.T) {
		store, err := storage.NewStorage(filepath.Join(t.TempDir(), "itemize_split.db"))
		require.NoError(t, err)
		defer func() { _ = store.Close() }()

		txSvc := &integTxService{
			categories: cats,
			splits:     map[string][]*monarch.TransactionSplit{},
			txns: map[string]*monarch.Transaction{
				"TXN-SP": {
					ID:          "TXN-SP",
					Date:        monarch.Date{Time: orderDate},
					Amount:      -60.00,
					Merchant:    &monarch.Merchant{Name: "COSTCO"},
					Category:    &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
					Notes:       "pre-split",
					NeedsReview: true,
					Tags:        []*monarch.Tag{{ID: "tag-orig", Name: "Orig"}},
				},
			},
		}
		tagSvc := &integTagService{
			txns:  txSvc.txns,
			tags:  []*monarch.Tag{{ID: "sync-tag", Name: "itemize"}},
			calls: &txSvc.calls,
		}
		mClient := &monarch.Client{Transactions: txSvc, Tags: tagSvc}

		llm := &stubLLMChat{
			response: `{"categorizations":[` +
				`{"item_name":"Milk","category_id":"cat-groc","category_name":"Groceries","confidence":0.95},` +
				`{"item_name":"Lamp","category_id":"cat-home","category_name":"Home","confidence":0.95}` +
				`]}`,
		}
		cat := categorizer.NewCategorizer(llm, nil, "test-model")
		svcClients := &clients.Clients{Monarch: mClient, Categorizer: cat, SyncTag: "itemize"}
		prov := &integProvider{
			name:    "costco",
			display: "Costco",
			orders: []providers.Order{
				&mockSimpleOrder{
					id:           "ORD-SPLIT-INT",
					date:         orderDate,
					total:        60.00,
					subtotal:     60.00,
					providerName: "Costco",
					items: []providers.OrderItem{
						&mockOrderItem{name: "Milk", price: 20.00, quantity: 1},
						&mockOrderItem{name: "Lamp", price: 40.00, quantity: 1},
					},
				},
			},
		}

		orch := NewOrchestrator(prov, svcClients, store, reconciliationTestLogger())
		liveRes, err := orch.Run(ctx, Options{DryRun: false, LookbackDays: 7})
		require.NoError(t, err)
		assert.Equal(t, 1, liveRes.ProcessedCount)
		assert.Len(t, txSvc.splits["TXN-SP"], 2)

		txSvc.calls = nil
		undoSvc := &undo.Service{Monarch: clients.NewMonarchAdapter(mClient, clients.MonarchAdapterOptions{}), Store: store}
		plan, err := undoSvc.Plan(ctx, undo.Options{Last: true, Provider: "costco"})
		require.NoError(t, err)
		assert.Equal(t, "ORD-SPLIT-INT", plan.OrderID)

		applyRes, err := undoSvc.Apply(ctx, plan)
		require.NoError(t, err)
		assert.Equal(t, 1, applyRes.TransactionsRestored)
		assert.Equal(t, 1, applyRes.TransactionsUnsplit)
		assert.Equal(t, []string{"update_splits:TXN-SP", "update:TXN-SP", "set_tags:TXN-SP"}, txSvc.calls)
		assert.Empty(t, txSvc.splits["TXN-SP"])
		assert.Equal(t, "cat-uncat", txSvc.txns["TXN-SP"].Category.ID)
		assert.Equal(t, "pre-split", txSvc.txns["TXN-SP"].Notes)
		assert.True(t, txSvc.txns["TXN-SP"].NeedsReview)
		assert.False(t, store.IsProcessed("ORD-SPLIT-INT"))
	})

	t.Run("pending-to-posted reconciliation with stateMatches==true and dropped pending ID -> undo restores TXN-POST", func(t *testing.T) {
		store, err := storage.NewStorage(filepath.Join(t.TempDir(), "itemize_reconcile.db"))
		require.NoError(t, err)
		defer func() { _ = store.Close() }()

		txSvc := &integTxService{
			categories: cats,
			splits:     map[string][]*monarch.TransactionSplit{},
			txns: map[string]*monarch.Transaction{
				"TXN-PEND": {
					ID:          "TXN-PEND",
					Date:        monarch.Date{Time: orderDate},
					Amount:      -25.00,
					Pending:     true,
					Merchant:    &monarch.Merchant{Name: "COSTCO"},
					Category:    &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
					Notes:       "orig pending note",
					NeedsReview: true,
					Tags:        []*monarch.Tag{{ID: "tag-orig", Name: "Orig"}},
				},
			},
		}
		tagSvc := &integTagService{txns: txSvc.txns, tags: []*monarch.Tag{{ID: "sync-tag", Name: "itemize"}}, calls: &txSvc.calls}
		mClient := &monarch.Client{Transactions: txSvc, Tags: tagSvc}
		llm := &stubLLMChat{
			response: `{"categorizations":[{"item_name":"Organic Milk","category_id":"cat-groc","category_name":"Groceries","confidence":0.95}]}`,
		}
		svcClients := &clients.Clients{Monarch: mClient, Categorizer: categorizer.NewCategorizer(llm, nil, "test-model"), SyncTag: "itemize"}
		prov := &integProvider{
			name: "costco", display: "Costco",
			orders: []providers.Order{
				&mockSimpleOrder{
					id: "ORD-PEND-INT", date: orderDate, total: 25.00, subtotal: 25.00, providerName: "Costco",
					items: []providers.OrderItem{&mockOrderItem{name: "Organic Milk", price: 25.00, quantity: 1}},
				},
			},
		}

		orch := NewOrchestrator(prov, svcClients, store, reconciliationTestLogger())
		res1, err := orch.Run(ctx, Options{DryRun: false, LookbackDays: 7})
		require.NoError(t, err)
		assert.Equal(t, 1, res1.ProcessedCount)

		// Monarch drops TXN-PEND and replaces it with TXN-POST carrying itemize's synced category & notes.
		syncedNotes := txSvc.txns["TXN-PEND"].Notes
		delete(txSvc.txns, "TXN-PEND")
		txSvc.txns["TXN-POST"] = &monarch.Transaction{
			ID:          "TXN-POST",
			Date:        monarch.Date{Time: orderDate},
			Amount:      -25.00,
			Pending:     false,
			Merchant:    &monarch.Merchant{Name: "COSTCO"},
			Category:    &monarch.TransactionCategory{ID: "cat-groc", Name: "Groceries"},
			Notes:       syncedNotes,
			NeedsReview: false,
			Tags:        []*monarch.Tag{{ID: "tag-orig", Name: "Orig"}, {ID: "sync-tag", Name: "itemize"}},
		}

		res2, err := orch.Run(ctx, Options{DryRun: false, LookbackDays: 7})
		require.NoError(t, err)
		assert.Equal(t, 1, res2.ProcessedCount)

		undoSvc := &undo.Service{Monarch: clients.NewMonarchAdapter(mClient, clients.MonarchAdapterOptions{}), Store: store}
		plan, err := undoSvc.Plan(ctx, undo.Options{OrderID: "ORD-PEND-INT"})
		require.NoError(t, err)
		require.Len(t, plan.Actions, 1)
		assert.Equal(t, undo.ActionRestore, plan.Actions[0].Kind)
		assert.Equal(t, "TXN-POST", plan.Actions[0].TargetTransactionID)

		_, err = undoSvc.Apply(ctx, plan)
		require.NoError(t, err)
		assert.Equal(t, "cat-uncat", txSvc.txns["TXN-POST"].Category.ID)
		assert.Equal(t, "orig pending note", txSvc.txns["TXN-POST"].Notes)
		assert.True(t, txSvc.txns["TXN-POST"].NeedsReview)
		require.Len(t, txSvc.txns["TXN-POST"].Tags, 1)
		assert.Equal(t, "tag-orig", txSvc.txns["TXN-POST"].Tags[0].ID)
		assert.False(t, store.IsProcessed("ORD-PEND-INT"))
	})

	t.Run("-force resync preserves original pre-first-sync snapshot", func(t *testing.T) {
		store, err := storage.NewStorage(filepath.Join(t.TempDir(), "itemize_force.db"))
		require.NoError(t, err)
		defer func() { _ = store.Close() }()

		txSvc := &integTxService{
			categories: cats,
			splits:     map[string][]*monarch.TransactionSplit{},
			txns: map[string]*monarch.Transaction{
				"TXN-F": {
					ID:          "TXN-F",
					Date:        monarch.Date{Time: orderDate},
					Amount:      -25.00,
					Merchant:    &monarch.Merchant{Name: "COSTCO"},
					Category:    &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
					Notes:       "very first note",
					NeedsReview: true,
				},
			},
		}
		tagSvc := &integTagService{txns: txSvc.txns, calls: &txSvc.calls}
		mClient := &monarch.Client{Transactions: txSvc, Tags: tagSvc}
		llm := &stubLLMChat{
			response: `{"categorizations":[{"item_name":"Organic Milk","category_id":"cat-groc","category_name":"Groceries","confidence":0.95}]}`,
		}
		svcClients := &clients.Clients{Monarch: mClient, Categorizer: categorizer.NewCategorizer(llm, nil, "test-model")}
		prov := &integProvider{
			name: "costco", display: "Costco",
			orders: []providers.Order{
				&mockSimpleOrder{
					id: "ORD-FORCE-INT", date: orderDate, total: 25.00, subtotal: 25.00, providerName: "Costco",
					items: []providers.OrderItem{&mockOrderItem{name: "Organic Milk", price: 25.00, quantity: 1}},
				},
			},
		}

		orch := NewOrchestrator(prov, svcClients, store, reconciliationTestLogger())
		firstRes, err := orch.Run(ctx, Options{DryRun: false, LookbackDays: 7})
		require.NoError(t, err)
		assert.Equal(t, 1, firstRes.ProcessedCount)
		assert.True(t, store.IsProcessed("ORD-FORCE-INT"))
		assert.Equal(t, "cat-groc", txSvc.txns["TXN-F"].Category.ID)

		// Repeat non-force run skips already processed orders with zero Monarch writes.
		callsBeforeSkip := len(txSvc.calls)
		skipRes, err := orch.Run(ctx, Options{DryRun: false, LookbackDays: 7, Force: false})
		require.NoError(t, err)
		assert.Equal(t, 0, skipRes.ProcessedCount)
		assert.Equal(t, 1, skipRes.SkippedCount)
		require.Len(t, skipRes.OrderReports, 1)
		assert.Equal(t, OutcomeSkippedProcessed, skipRes.OrderReports[0].Outcome)
		assert.Len(t, txSvc.calls, callsBeforeSkip)

		// Force re-sync after Monarch already holds itemize's synced values.
		forceRes, err := orch.Run(ctx, Options{DryRun: false, LookbackDays: 7, Force: true})
		require.NoError(t, err)
		assert.Equal(t, 1, forceRes.ProcessedCount)
		assert.Equal(t, 0, forceRes.SkippedCount)

		undoSvc := &undo.Service{Monarch: clients.NewMonarchAdapter(mClient, clients.MonarchAdapterOptions{}), Store: store}
		plan, err := undoSvc.Plan(ctx, undo.Options{OrderID: "ORD-FORCE-INT"})
		require.NoError(t, err)
		_, err = undoSvc.Apply(ctx, plan)
		require.NoError(t, err)
		assert.Equal(t, "cat-uncat", txSvc.txns["TXN-F"].Category.ID)
		assert.Equal(t, "very first note", txSvc.txns["TXN-F"].Notes)
		assert.True(t, txSvc.txns["TXN-F"].NeedsReview)
	})

	t.Run("Amazon refund group undo restores all credits and resets all members", func(t *testing.T) {
		store, err := storage.NewStorage(filepath.Join(t.TempDir(), "itemize_amz_group.db"))
		require.NoError(t, err)
		defer func() { _ = store.Close() }()

		issuedAt := time.Now().AddDate(0, 0, -2).Truncate(24 * time.Hour)
		amzCats := []*monarch.TransactionCategory{
			{ID: "temp-amz", Name: "[TEMP] Amazon", Group: &monarch.CategoryGroup{Type: "expense"}},
			{ID: "cat-home", Name: "Home", Group: &monarch.CategoryGroup{Type: "expense"}},
		}
		txSvc := &integTxService{
			categories: amzCats,
			splits:     map[string][]*monarch.TransactionSplit{},
			txns: map[string]*monarch.Transaction{
				"TXN-R1": {ID: "TXN-R1", Date: monarch.Date{Time: issuedAt}, Amount: 31.24, Category: amzCats[0], NeedsReview: true},
				"TXN-R2": {ID: "TXN-R2", Date: monarch.Date{Time: issuedAt}, Amount: 31.24, Category: amzCats[0], NeedsReview: true},
			},
		}
		tagSvc := &integTagService{txns: txSvc.txns, calls: &txSvc.calls}
		mClient := &monarch.Client{Transactions: txSvc, Tags: tagSvc}
		llm := &stubLLMChat{
			response: `{"categorizations":[{"item_name":"Tumbler","category_id":"cat-home","category_name":"Home","confidence":0.95},{"item_name":"Mug","category_id":"cat-home","category_name":"Home","confidence":0.95}]}`,
		}
		svcClients := &clients.Clients{Monarch: mClient, Categorizer: categorizer.NewCategorizer(llm, nil, "test-model")}
		prov := &integProvider{name: "amazon", display: "Amazon"}
		orch := NewOrchestrator(prov, svcClients, store, reconciliationTestLogger())
		runID, err := store.StartSyncRun("Amazon", 14, false)
		require.NoError(t, err)
		orch.runID = runID

		records := []amazonprovider.ReturnRecord{
			{OrderID: "112-111", RMAID: "RMA1", RefundAmount: 31.24, HasRefundTotal: true, RefundIssuedAt: &issuedAt, Items: []amazonprovider.ReturnedItem{{ASIN: "A1", Name: "Tumbler", Price: 31.24}}},
			{OrderID: "112-222", RMAID: "RMA2", RefundAmount: 31.24, HasRefundTotal: true, RefundIssuedAt: &issuedAt, Items: []amazonprovider.ReturnedItem{{ASIN: "A2", Name: "Mug", Price: 31.24}}},
		}
		res := &Result{}
		orch.processAmazonReturns(
			ctx,
			records,
			[]*monarch.Transaction{txSvc.txns["TXN-R1"], txSvc.txns["TXN-R2"]},
			NewTransactionClaims(),
			[]categorizer.Category{{ID: "cat-home", Name: "Home"}},
			amzCats,
			Options{DryRun: false, LookbackDays: 14},
			time.Now(),
			res,
		)
		assert.Equal(t, 2, res.RefundProcessedCount)
		assert.Equal(t, "cat-home", txSvc.txns["TXN-R1"].Category.ID)
		assert.Equal(t, "cat-home", txSvc.txns["TXN-R2"].Category.ID)

		undoSvc := &undo.Service{Monarch: clients.NewMonarchAdapter(mClient, clients.MonarchAdapterOptions{}), Store: store}
		plan, err := undoSvc.Plan(ctx, undo.Options{OrderID: "amazon-refund:RMA1"})
		require.NoError(t, err)
		assert.True(t, plan.HasSnapshots)
		assert.Len(t, plan.Actions, 2)

		applyRes, err := undoSvc.Apply(ctx, plan)
		require.NoError(t, err)
		assert.Equal(t, 2, applyRes.TransactionsRestored)
		assert.Equal(t, "temp-amz", txSvc.txns["TXN-R1"].Category.ID)
		assert.Equal(t, "temp-amz", txSvc.txns["TXN-R2"].Category.ID)
		assert.False(t, store.IsProcessed("amazon-refund:RMA1"))
		assert.False(t, store.IsProcessed("amazon-refund:RMA2"))
		groupSnaps, err := store.GetTransactionSnapshots(plan.SnapshotOrderID)
		require.NoError(t, err)
		assert.Empty(t, groupSnaps)
	})

	t.Run("Walmart inline refund (#refund) captures under parent order with role=refund and undoes both", func(t *testing.T) {
		store, err := storage.NewStorage(filepath.Join(t.TempDir(), "itemize_walmart_ref.db"))
		require.NoError(t, err)
		defer func() { _ = store.Close() }()

		txSvc := &integTxService{
			categories: cats,
			splits:     map[string][]*monarch.TransactionSplit{},
			txns: map[string]*monarch.Transaction{
				"TXN-PURCH": {ID: "TXN-PURCH", Date: monarch.Date{Time: orderDate}, Amount: -50.00, Category: cats[0], NeedsReview: true},
				"TXN-REF":   {ID: "TXN-REF", Date: monarch.Date{Time: orderDate}, Amount: 15.00, Category: cats[0], NeedsReview: true},
			},
		}
		tagSvc := &integTagService{txns: txSvc.txns, calls: &txSvc.calls}
		mClient := &monarch.Client{Transactions: txSvc, Tags: tagSvc}
		llm := &stubLLMChat{
			response: `{"categorizations":[{"item_name":"Blender","category_id":"cat-home","category_name":"Home","confidence":0.95}]}`,
		}
		svcClients := &clients.Clients{Monarch: mClient, Categorizer: categorizer.NewCategorizer(llm, nil, "test-model")}
		prov := &integProvider{name: "walmart", display: "Walmart"}
		orch := NewOrchestrator(prov, svcClients, store, reconciliationTestLogger())
		runID, err := store.StartSyncRun("Walmart", 14, false)
		require.NoError(t, err)
		orch.runID = runID

		wOrder := &integWalmartOrder{
			mockSimpleOrder: &mockSimpleOrder{
				id: "WM-ORD-1", date: orderDate, total: 50.00, subtotal: 50.00, providerName: "Walmart",
				items: []providers.OrderItem{&mockOrderItem{name: "Blender", price: 50.00, quantity: 1}},
			},
			charges:       []float64{50.00},
			refundCharges: []float64{15.00},
			refundItems:   []providers.OrderItem{&mockOrderItem{name: "Blender", price: 15.00, quantity: 1}},
		}
		procRes, err := orch.walmartHandler.ProcessOrder(
			withAuditContext(ctx, wOrder.GetID(), false),
			wOrder,
			[]*monarch.Transaction{txSvc.txns["TXN-PURCH"], txSvc.txns["TXN-REF"]},
			map[string]bool{},
			[]categorizer.Category{{ID: "cat-home", Name: "Home"}},
			cats,
			false,
		)
		require.NoError(t, err)
		_, _, _, err = orch.handleResult(wOrder, procRes, nil, cats, Options{DryRun: false})
		require.NoError(t, err)

		snaps, err := store.GetTransactionSnapshots("WM-ORD-1")
		require.NoError(t, err)
		require.Len(t, snaps, 2)
		assert.Equal(t, storage.SnapshotRoleMatched, snaps[0].Role)
		assert.Equal(t, storage.SnapshotRoleRefund, snaps[1].Role)

		undoSvc := &undo.Service{Monarch: clients.NewMonarchAdapter(mClient, clients.MonarchAdapterOptions{}), Store: store}
		plan, err := undoSvc.Plan(ctx, undo.Options{OrderID: "WM-ORD-1"})
		require.NoError(t, err)
		applyRes, err := undoSvc.Apply(ctx, plan)
		require.NoError(t, err)
		assert.Equal(t, 2, applyRes.TransactionsRestored)
		assert.Equal(t, "cat-uncat", txSvc.txns["TXN-PURCH"].Category.ID)
		assert.Equal(t, "cat-uncat", txSvc.txns["TXN-REF"].Category.ID)
	})
}

type integWalmartOrder struct {
	*mockSimpleOrder
	charges       []float64
	refundCharges []float64
	refundItems   []providers.OrderItem
}

func (w *integWalmartOrder) GetFinalCharges() ([]float64, error)  { return w.charges, nil }
func (w *integWalmartOrder) IsMultiDelivery() (bool, error)       { return false, nil }
func (w *integWalmartOrder) GetRefundCharges() ([]float64, error) { return w.refundCharges, nil }
func (w *integWalmartOrder) GetRefundItems() ([]providers.OrderItem, error) {
	return w.refundItems, nil
}

// transactionFailureClient only supports the methods the bulk order fetch uses.
type transactionFailureClient struct {
	orders []*amazongo.Order
	err    error
}

func (c transactionFailureClient) FetchOrders(context.Context, amazongo.FetchOptions) ([]*amazongo.Order, error) {
	return c.orders, nil
}

func (c transactionFailureClient) FetchOrderWithTransactions(context.Context, string) (*amazongo.Order, []*amazongo.Transaction, error) {
	return nil, nil, errors.New("unexpected single-order fetch")
}

func (c transactionFailureClient) FetchTransactions(_ context.Context, id string) ([]*amazongo.Transaction, error) {
	if id == c.orders[0].ID {
		return nil, c.err
	}
	return nil, nil
}

func (transactionFailureClient) HealthCheck() error { return nil }
func (transactionFailureClient) SaveCookies() error { return nil }

func TestRun_AmazonTransactionFetchFailureIsNotPending(t *testing.T) {
	ctx := context.Background()
	date := time.Now().Add(-24 * time.Hour)
	fetchErr := errors.New("request failed")
	client := transactionFailureClient{
		orders: []*amazongo.Order{
			{ID: "failed-fetch", Date: date, Total: 50},
			{ID: "unbilled", Date: date, Total: 30},
		},
		err: fetchErr,
	}
	logger := reconciliationTestLogger()
	orders, err := amazonprovider.NewProviderWithClient(logger, nil, client).FetchOrders(ctx, providers.FetchOptions{})
	require.NoError(t, err)

	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "itemize.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	// Use the fetched orders without running the independent Amazon returns fetch.
	prov := &integProvider{name: "amazon", display: "Amazon", orders: orders}
	orch := NewOrchestrator(prov, &clients.Clients{
		Monarch: &monarch.Client{Transactions: &integTxService{categories: []*monarch.TransactionCategory{
			{ID: "cat-books", Name: "Books", Group: &monarch.CategoryGroup{Type: "expense"}},
		}}},
		Categorizer: categorizer.NewCategorizer(&stubLLMChat{}, nil, "test-model"),
	}, store, logger)

	res, err := orch.Run(ctx, Options{LookbackDays: 7, Account: "default"})
	require.NoError(t, err)
	assert.Equal(t, 1, res.ErrorCount)
	assert.Equal(t, 1, res.PendingCount)
	require.Len(t, res.Errors, 1)
	assert.ErrorIs(t, res.Errors[0], fetchErr)
	require.Len(t, res.OrderReports, 2)
	assert.Equal(t, OutcomeError, res.OrderReports[0].Outcome)
	assert.Contains(t, res.OrderReports[0].Reason, "Amazon transactions unavailable")
	assert.Equal(t, OutcomePending, res.OrderReports[1].Outcome)

	failed, err := store.GetUnmatchedOrder("failed-fetch")
	require.NoError(t, err)
	assert.Nil(t, failed)
	pending, err := store.GetUnmatchedOrder("unbilled")
	require.NoError(t, err)
	require.NotNil(t, pending)
	assert.Equal(t, storage.UnmatchedStateOpen, pending.State)
}
