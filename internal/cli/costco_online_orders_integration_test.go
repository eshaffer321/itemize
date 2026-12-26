package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	gosync "sync"
	"testing"
	"time"

	costcogo "github.com/eshaffer321/costco-go/pkg/costco"
	"github.com/eshaffer321/itemize/internal/adapters/clients"
	costcoprovider "github.com/eshaffer321/itemize/internal/adapters/providers/costco"
	applearn "github.com/eshaffer321/itemize/internal/application/learn"
	"github.com/eshaffer321/itemize/internal/application/sync"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	domainlearn "github.com/eshaffer321/itemize/internal/domain/learn"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type costcoOnlineQueryBuilder struct {
	txns []*monarch.Transaction
}

func (b *costcoOnlineQueryBuilder) Between(time.Time, time.Time) monarch.TransactionQueryBuilder {
	return b
}
func (b *costcoOnlineQueryBuilder) WithAccounts(...string) monarch.TransactionQueryBuilder {
	return b
}
func (b *costcoOnlineQueryBuilder) WithCategories(...string) monarch.TransactionQueryBuilder {
	return b
}
func (b *costcoOnlineQueryBuilder) WithTags(...string) monarch.TransactionQueryBuilder { return b }
func (b *costcoOnlineQueryBuilder) WithMinAmount(float64) monarch.TransactionQueryBuilder {
	return b
}
func (b *costcoOnlineQueryBuilder) WithMaxAmount(float64) monarch.TransactionQueryBuilder {
	return b
}
func (b *costcoOnlineQueryBuilder) WithMerchant(string) monarch.TransactionQueryBuilder { return b }
func (b *costcoOnlineQueryBuilder) Search(string) monarch.TransactionQueryBuilder       { return b }
func (b *costcoOnlineQueryBuilder) Limit(int) monarch.TransactionQueryBuilder           { return b }
func (b *costcoOnlineQueryBuilder) Offset(int) monarch.TransactionQueryBuilder          { return b }
func (b *costcoOnlineQueryBuilder) Stream(context.Context) (<-chan *monarch.Transaction, <-chan error) {
	return nil, nil
}
func (b *costcoOnlineQueryBuilder) Execute(context.Context) (*monarch.TransactionList, error) {
	return &monarch.TransactionList{Transactions: b.txns, TotalCount: len(b.txns)}, nil
}

type costcoOnlineCatService struct {
	monarch.TransactionCategoryService
	categories []*monarch.TransactionCategory
}

func (s *costcoOnlineCatService) List(context.Context) ([]*monarch.TransactionCategory, error) {
	return s.categories, nil
}

type costcoOnlineTxService struct {
	mu                gosync.Mutex
	txns              map[string]*monarch.Transaction
	splits            map[string][]*monarch.TransactionSplit
	redirects         map[string]string
	categories        []*monarch.TransactionCategory
	updateParamsByID  map[string]*monarch.UpdateTransactionParams
	updateSplitsCalls int
}

func (s *costcoOnlineTxService) Query() monarch.TransactionQueryBuilder {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := make([]*monarch.Transaction, 0, len(s.txns))
	for _, tx := range s.txns {
		list = append(list, tx)
	}
	return &costcoOnlineQueryBuilder{txns: list}
}

func (s *costcoOnlineTxService) Get(_ context.Context, id string) (*monarch.TransactionDetails, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if posted, ok := s.redirects[id]; ok {
		id = posted
	}
	tx, ok := s.txns[id]
	if !ok {
		return nil, monarch.ErrNotFound
	}
	return &monarch.TransactionDetails{Transaction: tx}, nil
}

func (s *costcoOnlineTxService) Create(context.Context, *monarch.CreateTransactionParams) (*monarch.Transaction, error) {
	return nil, nil
}

func (s *costcoOnlineTxService) Update(_ context.Context, id string, params *monarch.UpdateTransactionParams) (*monarch.Transaction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, ok := s.txns[id]
	if !ok {
		return nil, monarch.ErrNotFound
	}
	cp := *params
	if s.updateParamsByID == nil {
		s.updateParamsByID = make(map[string]*monarch.UpdateTransactionParams)
	}
	s.updateParamsByID[id] = &cp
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
	return tx, nil
}

func (s *costcoOnlineTxService) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.txns, id)
	return nil
}

func (s *costcoOnlineTxService) GetSummary(context.Context) (*monarch.TransactionSummary, error) {
	return nil, nil
}

func (s *costcoOnlineTxService) GetSplits(_ context.Context, id string) ([]*monarch.TransactionSplit, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.splits[id], nil
}

func (s *costcoOnlineTxService) UpdateSplits(_ context.Context, id string, splits []*monarch.TransactionSplit) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updateSplitsCalls++
	s.splits[id] = splits
	return nil
}

func (s *costcoOnlineTxService) Categories() monarch.TransactionCategoryService {
	return &costcoOnlineCatService{categories: s.categories}
}

type costcoOnlineTagService struct{}

func (s *costcoOnlineTagService) List(context.Context) ([]*monarch.Tag, error) { return nil, nil }
func (s *costcoOnlineTagService) Create(_ context.Context, name, color string) (*monarch.Tag, error) {
	return &monarch.Tag{ID: "sync-tag", Name: name, Color: color}, nil
}
func (s *costcoOnlineTagService) SetTransactionTags(context.Context, string, ...string) error {
	return nil
}

type costcoOnlineCatBackend struct {
	byName map[string]categorizer.ItemDecision
}

func (b *costcoOnlineCatBackend) Info() categorizer.BackendInfo {
	return categorizer.BackendInfo{Provider: "stub", Model: "stub-model"}
}

func (b *costcoOnlineCatBackend) Classify(_ context.Context, req categorizer.ClassifyRequest) (*categorizer.ClassifyResponse, error) {
	decisions := make([]categorizer.ItemDecision, len(req.Items))
	for i, item := range req.Items {
		decisions[i] = b.byName[item.Name]
	}
	return &categorizer.ClassifyResponse{Decisions: decisions}, nil
}

// TestCostcoOnlineOrders_EndToEndPaginationNotesOnlyReconcileAndLearn verifies
// #282 end-to-end across costco.Provider -> Orchestrator -> SimpleHandler ->
// real splitter.Splitter -> SQLite storage -> RenderOrderReport ->
// pending-to-posted reconciliation -> learn.Service / learn.Detect.
func TestCostcoOnlineOrders_EndToEndPaginationNotesOnlyReconcileAndLearn(t *testing.T) {
	home := testenv.Isolate(t)
	costcoDir := filepath.Join(home, ".costco")
	require.NoError(t, os.MkdirAll(costcoDir, 0o700))

	validJWT := makeCostcoTestJWT(t, time.Now().Add(2*time.Hour), "member-1")
	require.NoError(t, costcogo.SaveTokensToDir(costcoDir, &costcogo.StoredTokens{
		IDToken:      validJWT,
		RefreshToken: "rt-valid",
		TokenExpiry:  time.Now().Add(2 * time.Hour).UTC(),
	}))

	now := time.Now().UTC().Truncate(24 * time.Hour)
	singleDate := now.AddDate(0, 0, -4)
	multiDate := now.AddDate(0, 0, -3).Add(14*time.Hour + 30*time.Minute)

	type pageReq struct {
		pageNumber int
		pageSize   int
	}
	var mu gosync.Mutex
	var requestedPages []pageReq

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var gql struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&gql)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		switch {
		case strings.Contains(gql.Query, "getOnlineOrders"):
			pageNum := int(gql.Variables["pageNumber"].(float64))
			pageSize := int(gql.Variables["pageSize"].(float64))
			mu.Lock()
			requestedPages = append(requestedPages, pageReq{pageNumber: pageNum, pageSize: pageSize})
			mu.Unlock()

			var resp costcogo.OnlineOrdersResponse
			switch pageNum {
			case 1:
				resp = costcogo.OnlineOrdersResponse{
					PageNumber:           1,
					PageSize:             pageSize,
					TotalNumberOfRecords: 3,
					BCOrders: []costcogo.OnlineOrder{
						{
							OrderNumber:     "ONL-SINGLE",
							OrderPlacedDate: singleDate.Format("2006-01-02"),
							OrderTotal:      49.99,
							OrderLineItems: []costcogo.OrderLineItem{
								{ItemNumber: "1001", ItemDescription: "Kirkland Paper Towels"},
								{ItemNumber: "1002", ItemDescription: "Dish Soap"},
							},
						},
						{
							OrderNumber:     "ONL-BAD-DATE",
							OrderPlacedDate: "not-a-date",
							OrderTotal:      33.25,
							OrderLineItems: []costcogo.OrderLineItem{
								{ItemNumber: "1003", ItemDescription: "Mystery Item"},
							},
						},
					},
				}
			case 2:
				resp = costcogo.OnlineOrdersResponse{
					PageNumber:           2,
					PageSize:             pageSize,
					TotalNumberOfRecords: 3,
					BCOrders: []costcogo.OnlineOrder{
						{
							OrderNumber:     "ONL-MULTI",
							OrderPlacedDate: multiDate.Format(time.RFC3339),
							OrderTotal:      125.00,
							OrderLineItems: []costcogo.OrderLineItem{
								{ItemNumber: "2001", ItemDescription: "Kirkland Coffee"},
								{ItemNumber: "2002", ItemDescription: "Wi-Fi Router"},
							},
						},
					},
				}
			default:
				t.Errorf("unexpected online orders page %d", pageNum)
			}
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"getOnlineOrders": []costcogo.OnlineOrdersResponse{resp},
				},
			}))
		case strings.Contains(gql.Query, "receiptsWithCounts"):
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"receiptsWithCounts": costcogo.ReceiptsWithCountsResponse{},
				},
			}))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	srvURL, err := url.Parse(srv.URL)
	require.NoError(t, err)
	origTransport := http.DefaultTransport
	http.DefaultTransport = &redirectTransport{target: srvURL, base: origTransport}
	t.Cleanup(func() { http.DefaultTransport = origTransport })

	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "itemize.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	cats := []*monarch.TransactionCategory{
		{ID: "cat-uncat", Name: "Uncategorized", Group: &monarch.CategoryGroup{Type: "expense"}},
		{ID: "cat-groc", Name: "Groceries", Group: &monarch.CategoryGroup{Type: "expense"}},
		{ID: "cat-elec", Name: "Electronics", Group: &monarch.CategoryGroup{Type: "expense"}},
	}
	txSvc := &costcoOnlineTxService{
		categories: cats,
		splits:     map[string][]*monarch.TransactionSplit{},
		redirects:  map[string]string{},
		txns: map[string]*monarch.Transaction{
			"TXN-SINGLE": {
				ID:          "TXN-SINGLE",
				Date:        monarch.Date{Time: singleDate},
				Amount:      -49.99,
				Merchant:    &monarch.Merchant{Name: "COSTCO.COM"},
				Category:    &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
				NeedsReview: true,
			},
			"TXN-MULTI-PENDING": {
				ID:          "TXN-MULTI-PENDING",
				Date:        monarch.Date{Time: multiDate.Truncate(24 * time.Hour)},
				Amount:      -125.00,
				Pending:     true,
				Merchant:    &monarch.Merchant{Name: "COSTCO.COM"},
				Category:    &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
				NeedsReview: false,
			},
		},
	}
	mClient := &monarch.Client{
		Transactions: txSvc,
		Tags:         &costcoOnlineTagService{},
	}
	catBackend := &costcoOnlineCatBackend{
		byName: map[string]categorizer.ItemDecision{
			"Kirkland Paper Towels": {CategoryID: "cat-groc", CategoryName: "Groceries", Confidence: 0.95},
			"Dish Soap":             {CategoryID: "cat-groc", CategoryName: "Groceries", Confidence: 0.95},
			"Kirkland Coffee":       {CategoryID: "cat-groc", CategoryName: "Groceries", Confidence: 0.95},
			"Wi-Fi Router":          {CategoryID: "cat-elec", CategoryName: "Electronics", Confidence: 0.95},
		},
	}

	logger := slog.New(slog.DiscardHandler)
	prov := costcoprovider.NewProvider(&config.Config{}, "", logger)
	orch := sync.NewOrchestrator(prov, &clients.Clients{
		Monarch:     mClient,
		Categorizer: categorizer.NewCategorizerWithBackend(catBackend, nil),
	}, store, logger)

	// Run 1: fetches 2 pages, skips bad-date order, assigns single-category,
	// writes notes-only + NeedsReview=true + undo snapshot for unpriced multi-category.
	res1, err := orch.Run(context.Background(), sync.Options{LookbackDays: 14})
	require.NoError(t, err)
	assert.Equal(t, 2, res1.ProcessedCount)
	assert.Equal(t, 0, res1.SkippedCount)
	assert.Equal(t, 0, res1.ErrorCount)
	assert.Equal(t, []pageReq{{pageNumber: 1, pageSize: 10}, {pageNumber: 2, pageSize: 10}}, requestedPages)

	// Unparseable-date order must be skipped cleanly without polluting unmatched_orders.
	unmatched, err := store.ListUnmatchedOrders(storage.UnmatchedFilter{})
	require.NoError(t, err)
	assert.Empty(t, unmatched)

	// Zero UpdateSplits calls across the entire run.
	assert.Equal(t, 0, txSvc.updateSplitsCalls)

	// Single-category online order: assigned CategoryID, NeedsReview=false, notes omit $0.00.
	singleUpdate := txSvc.updateParamsByID["TXN-SINGLE"]
	require.NotNil(t, singleUpdate)
	require.NotNil(t, singleUpdate.CategoryID)
	assert.Equal(t, "cat-groc", *singleUpdate.CategoryID)
	require.NotNil(t, singleUpdate.NeedsReview)
	assert.False(t, *singleUpdate.NeedsReview)
	require.NotNil(t, singleUpdate.Notes)
	assert.Equal(t, "Groceries:\n- Kirkland Paper Towels\n- Dish Soap\n\nOrder #ONL-SINGLE", *singleUpdate.Notes)
	assert.NotContains(t, *singleUpdate.Notes, "$0.00")

	// Multi-category unpriced online order: notes-only, CategoryID=nil, NeedsReview=true, no $0.00.
	multiUpdate := txSvc.updateParamsByID["TXN-MULTI-PENDING"]
	require.NotNil(t, multiUpdate)
	assert.Nil(t, multiUpdate.CategoryID)
	require.NotNil(t, multiUpdate.NeedsReview)
	assert.True(t, *multiUpdate.NeedsReview)
	require.NotNil(t, multiUpdate.Notes)
	wantMultiNotes := "Groceries:\n- Kirkland Coffee\n\nElectronics:\n- Wi-Fi Router\n\nOrder #ONL-MULTI"
	assert.Equal(t, wantMultiNotes, *multiUpdate.Notes)
	assert.NotContains(t, *multiUpdate.Notes, "$0.00")

	// Undo snapshot recorded for the notes-only multi-category write.
	snaps, err := store.GetTransactionSnapshots("ONL-MULTI")
	require.NoError(t, err)
	require.Len(t, snaps, 1)
	assert.Equal(t, "TXN-MULTI-PENDING", snaps[0].TransactionID)
	assert.Equal(t, "cat-uncat", snaps[0].OriginalCategoryID)

	// Processing record stays provisional with empty CategoryID and CategoryName.
	rec1, err := store.GetRecord("ONL-MULTI")
	require.NoError(t, err)
	require.NotNil(t, rec1)
	assert.Equal(t, "provisional", rec1.Status)
	assert.Empty(t, rec1.CategoryID)
	assert.Empty(t, rec1.CategoryName)

	// CLI report renders "Mixed (no item prices)" for the multi-category order.
	var reportBuf bytes.Buffer
	for _, rep := range res1.OrderReports {
		RenderOrderReport(&reportBuf, rep, false, true)
	}
	rendered := reportBuf.String()
	assert.Contains(t, rendered, "Order ONL-SINGLE")
	assert.Contains(t, rendered, "Groceries")
	assert.Contains(t, rendered, "Order ONL-MULTI")
	assert.Contains(t, rendered, "Mixed (no item prices)")

	// Run 2: pending multi-category transaction posts under a new posted ID ->
	// reconciles cleanly with grouped notes and NeedsReview=true.
	delete(txSvc.txns, "TXN-MULTI-PENDING")
	txSvc.txns["TXN-MULTI-POSTED"] = &monarch.Transaction{
		ID:          "TXN-MULTI-POSTED",
		Date:        monarch.Date{Time: multiDate.Truncate(24*time.Hour).AddDate(0, 0, 1)},
		Amount:      -125.00,
		Pending:     false,
		Merchant:    &monarch.Merchant{Name: "COSTCO.COM"},
		Category:    &monarch.TransactionCategory{ID: "cat-uncat", Name: "Uncategorized"},
		NeedsReview: false,
	}
	txSvc.redirects["TXN-MULTI-PENDING"] = "TXN-MULTI-POSTED"

	res2, err := orch.Run(context.Background(), sync.Options{LookbackDays: 14})
	require.NoError(t, err)
	assert.Equal(t, 1, res2.ProcessedCount, "only provisional ONL-MULTI should reconcile")
	assert.Equal(t, 0, res2.ErrorCount)
	assert.Equal(t, 0, txSvc.updateSplitsCalls)

	postedUpdate := txSvc.updateParamsByID["TXN-MULTI-POSTED"]
	require.NotNil(t, postedUpdate)
	assert.Nil(t, postedUpdate.CategoryID)
	require.NotNil(t, postedUpdate.NeedsReview)
	assert.True(t, *postedUpdate.NeedsReview)
	require.NotNil(t, postedUpdate.Notes)
	assert.Equal(t, wantMultiNotes, *postedUpdate.Notes)

	rec2, err := store.GetRecord("ONL-MULTI")
	require.NoError(t, err)
	require.NotNil(t, rec2)
	assert.Equal(t, "success", rec2.Status)
	assert.Equal(t, "TXN-MULTI-POSTED", rec2.TransactionID)
	assert.Empty(t, rec2.CategoryID)
	assert.Empty(t, rec2.CategoryName)

	var reconciledBuf bytes.Buffer
	for _, rep := range res2.OrderReports {
		if rep.OrderID == "ONL-MULTI" {
			RenderOrderReport(&reconciledBuf, rep, false, true)
		}
	}
	assert.Contains(t, reconciledBuf.String(), "Mixed (no item prices)")

	// learn.Service / learn.Detect skips the notes-only order with SkipNoBaseline
	// even if the user later assigns a category in Monarch.
	txSvc.txns["TXN-MULTI-POSTED"].Category = &monarch.TransactionCategory{ID: "cat-groc", Name: "Groceries"}
	learnSvc, err := applearn.NewService(mClient, store, nil, logger)
	require.NoError(t, err)
	plan, err := learnSvc.Plan(context.Background(), applearn.Options{
		Days:     30,
		Provider: "Costco",
	})
	require.NoError(t, err)
	assert.Empty(t, plan.Proposals)
	var multiSkip *domainlearn.Skip
	for i := range plan.Skips {
		if plan.Skips[i].OrderID == "ONL-MULTI" {
			multiSkip = &plan.Skips[i]
			break
		}
	}
	require.NotNil(t, multiSkip, "expected ONL-MULTI to appear in learn skips")
	assert.Equal(t, domainlearn.SkipNoBaseline, multiSkip.Reason)
}
