package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/adapters/providers"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/application/service"
	"github.com/eshaffer321/itemize/internal/domain/categorizer"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
	"github.com/eshaffer321/itemize/internal/testutil/testenv"
	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
)

type syncApplyHandlerOrder struct {
	id    string
	date  time.Time
	total float64
	items []providers.OrderItem
}

func (o syncApplyHandlerOrder) GetID() string                   { return o.id }
func (o syncApplyHandlerOrder) GetDate() time.Time              { return o.date }
func (o syncApplyHandlerOrder) GetTotal() float64               { return o.total }
func (o syncApplyHandlerOrder) GetSubtotal() float64            { return o.total }
func (o syncApplyHandlerOrder) GetTax() float64                 { return 0 }
func (o syncApplyHandlerOrder) GetTip() float64                 { return 0 }
func (o syncApplyHandlerOrder) GetFees() float64                { return 0 }
func (o syncApplyHandlerOrder) GetItems() []providers.OrderItem { return o.items }
func (o syncApplyHandlerOrder) GetProviderName() string         { return "Costco" }
func (o syncApplyHandlerOrder) GetRawData() interface{}         { return nil }

type syncApplyHandlerItem struct {
	name  string
	price float64
}

func (i syncApplyHandlerItem) GetName() string       { return i.name }
func (i syncApplyHandlerItem) GetPrice() float64     { return i.price }
func (i syncApplyHandlerItem) GetQuantity() float64  { return 1 }
func (i syncApplyHandlerItem) GetUnitPrice() float64 { return i.price }
func (i syncApplyHandlerItem) GetSKU() string        { return "" }
func (i syncApplyHandlerItem) GetCategory() string   { return "" }

type syncApplyHandlerProvider struct {
	orders []providers.Order
}

func (p *syncApplyHandlerProvider) Name() string        { return "costco" }
func (p *syncApplyHandlerProvider) DisplayName() string { return "Costco" }
func (p *syncApplyHandlerProvider) FetchOrders(context.Context, providers.FetchOptions) (providers.FetchResult, error) {
	return providers.FetchResult{Orders: p.orders}, nil
}
func (p *syncApplyHandlerProvider) GetOrderDetails(context.Context, string) (providers.Order, error) {
	return p.orders[0], nil
}
func (p *syncApplyHandlerProvider) HealthCheck(context.Context) error { return nil }

type syncApplyHandlerBackend struct{}

func (syncApplyHandlerBackend) Info() categorizer.BackendInfo {
	return categorizer.BackendInfo{Provider: "test", Model: "test", DefaultReviewThreshold: 0.75}
}
func (syncApplyHandlerBackend) Classify(_ context.Context, req categorizer.ClassifyRequest) (*categorizer.ClassifyResponse, error) {
	decs := make([]categorizer.ItemDecision, len(req.Items))
	for i := range req.Items {
		decs[i] = categorizer.ItemDecision{CategoryID: "cat_groc", Confidence: 0.50}
	}
	return &categorizer.ClassifyResponse{Decisions: decs}, nil
}

type syncApplyCatSvc struct {
	cats []*monarch.TransactionCategory
}

func (s *syncApplyCatSvc) List(context.Context) ([]*monarch.TransactionCategory, error) {
	return s.cats, nil
}
func (s *syncApplyCatSvc) Create(context.Context, *monarch.CreateCategoryParams) (*monarch.TransactionCategory, error) {
	return nil, nil
}
func (s *syncApplyCatSvc) Delete(context.Context, string) error            { return nil }
func (s *syncApplyCatSvc) DeleteMultiple(context.Context, ...string) error { return nil }
func (s *syncApplyCatSvc) GetGroups(context.Context) ([]*monarch.CategoryGroup, error) {
	return nil, nil
}

type syncApplyQueryBuilder struct{ txns []*monarch.Transaction }

func (b *syncApplyQueryBuilder) Between(time.Time, time.Time) monarch.TransactionQueryBuilder {
	return b
}
func (b *syncApplyQueryBuilder) WithAccounts(...string) monarch.TransactionQueryBuilder   { return b }
func (b *syncApplyQueryBuilder) WithCategories(...string) monarch.TransactionQueryBuilder { return b }
func (b *syncApplyQueryBuilder) WithTags(...string) monarch.TransactionQueryBuilder       { return b }
func (b *syncApplyQueryBuilder) WithMinAmount(float64) monarch.TransactionQueryBuilder    { return b }
func (b *syncApplyQueryBuilder) WithMaxAmount(float64) monarch.TransactionQueryBuilder    { return b }
func (b *syncApplyQueryBuilder) WithMerchant(string) monarch.TransactionQueryBuilder      { return b }
func (b *syncApplyQueryBuilder) Search(string) monarch.TransactionQueryBuilder            { return b }
func (b *syncApplyQueryBuilder) Limit(int) monarch.TransactionQueryBuilder                { return b }
func (b *syncApplyQueryBuilder) Offset(int) monarch.TransactionQueryBuilder               { return b }
func (b *syncApplyQueryBuilder) Stream(context.Context) (<-chan *monarch.Transaction, <-chan error) {
	return nil, nil
}
func (b *syncApplyQueryBuilder) Execute(context.Context) (*monarch.TransactionList, error) {
	return &monarch.TransactionList{Transactions: b.txns, TotalCount: len(b.txns)}, nil
}

type syncApplyTxSvc struct {
	mu      sync.Mutex
	txns    map[string]*monarch.Transaction
	updates map[string]*monarch.UpdateTransactionParams
	cats    []*monarch.TransactionCategory
}

func (s *syncApplyTxSvc) Query() monarch.TransactionQueryBuilder {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := make([]*monarch.Transaction, 0, len(s.txns))
	for _, tx := range s.txns {
		list = append(list, tx)
	}
	return &syncApplyQueryBuilder{txns: list}
}
func (s *syncApplyTxSvc) Get(_ context.Context, id string) (*monarch.TransactionDetails, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tx, ok := s.txns[id]; ok {
		return &monarch.TransactionDetails{Transaction: tx}, nil
	}
	return nil, monarch.ErrNotFound
}
func (s *syncApplyTxSvc) Create(context.Context, *monarch.CreateTransactionParams) (*monarch.Transaction, error) {
	return nil, nil
}
func (s *syncApplyTxSvc) Update(_ context.Context, id string, params *monarch.UpdateTransactionParams) (*monarch.Transaction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.updates == nil {
		s.updates = make(map[string]*monarch.UpdateTransactionParams)
	}
	cp := *params
	s.updates[id] = &cp
	return s.txns[id], nil
}
func (s *syncApplyTxSvc) Delete(context.Context, string) error { return nil }
func (s *syncApplyTxSvc) GetSummary(context.Context) (*monarch.TransactionSummary, error) {
	return nil, nil
}
func (s *syncApplyTxSvc) GetSplits(context.Context, string) ([]*monarch.TransactionSplit, error) {
	return nil, nil
}
func (s *syncApplyTxSvc) UpdateSplits(context.Context, string, []*monarch.TransactionSplit) error {
	return nil
}
func (s *syncApplyTxSvc) Categories() monarch.TransactionCategoryService {
	return &syncApplyCatSvc{cats: s.cats}
}

func callApplyHandler(h *SyncHandler, jobID, body, contentType string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/sync/"+jobID+"/apply", bytes.NewBufferString(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("jobId", jobID)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	rec := httptest.NewRecorder()
	h.ApplySync(rec, req)
	return rec
}

func TestSyncHandler_ApplySync(t *testing.T) {
	testenv.Isolate(t)

	orderDate := time.Now().AddDate(0, 0, -1).Truncate(24 * time.Hour)
	order := syncApplyHandlerOrder{
		id:    "COSTCO-H-1",
		date:  orderDate,
		total: 12.00,
		items: []providers.OrderItem{syncApplyHandlerItem{name: "Coffee", price: 12.00}},
	}
	txSvc := &syncApplyTxSvc{
		txns: map[string]*monarch.Transaction{
			"tx-h-1": {
				ID:       "tx-h-1",
				Amount:   -12.00,
				Date:     monarch.Date{Time: orderDate},
				Merchant: &monarch.Merchant{ID: "m1", Name: "Costco"},
			},
		},
		cats: []*monarch.TransactionCategory{
			{ID: "cat_groc", Name: "Groceries", Group: &monarch.CategoryGroup{ID: "g1", Name: "Food", Type: "expense"}},
			{ID: "cat_home", Name: "Household", Group: &monarch.CategoryGroup{ID: "g2", Name: "Home", Type: "expense"}},
		},
	}
	sc := &clients.Clients{
		Monarch:     &monarch.Client{Transactions: txSvc},
		Categorizer: categorizer.NewCategorizerWithBackend(syncApplyHandlerBackend{}, nil),
	}
	repo := storage.NewMockRepository()
	svc := service.NewSyncService(&config.Config{}, sc, repo, nil, map[string]service.ProviderFactory{
		"costco": func(context.Context, *config.Config, string, bool) (providers.OrderProvider, error) {
			return &syncApplyHandlerProvider{orders: []providers.Order{order}}, nil
		},
	})
	h := NewSyncHandler(svc)

	// Start and finish a dry-run sync.
	dryID, err := svc.StartSync(context.Background(), service.SyncRequest{Provider: "costco", DryRun: true, LookbackDays: 14})
	require.NoError(t, err)
	var dryJob *service.SyncJob
	require.Eventually(t, func() bool {
		j, err := svc.GetSyncJob(dryID)
		if err != nil {
			return false
		}
		dryJob = j
		return j.Status == service.StatusCompleted
	}, 3*time.Second, 10*time.Millisecond)
	require.NotNil(t, dryJob.StagedProposal)
	hash := dryJob.StagedProposal.ProposalHash

	t.Run("415 on missing content-type, 400 on unknown field or confirm=false, 404 on unknown job", func(t *testing.T) {
		assert.Equal(t, http.StatusUnsupportedMediaType, callApplyHandler(h, dryID, `{}`, "").Code)
		assert.Equal(t, http.StatusBadRequest, callApplyHandler(h, dryID, `{"proposal_hash":"x","confirm":true,"extra":1}`, "application/json").Code)
		assert.Equal(t, http.StatusBadRequest, callApplyHandler(h, dryID, `{"proposal_hash":"`+hash+`","confirm":false}`, "application/json").Code)

		rec404 := callApplyHandler(h, "missing-job", `{"proposal_hash":"`+hash+`","confirm":true}`, "application/json")
		assert.Equal(t, http.StatusNotFound, rec404.Code)
	})

	t.Run("409 proposal_stale on hash mismatch", func(t *testing.T) {
		rec := callApplyHandler(h, dryID, `{"proposal_hash":"bad-hash","confirm":true}`, "application/json")
		require.Equal(t, http.StatusConflict, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeProposalStale, apiErr.Code)
	})

	t.Run("202 Accepted starts live apply job and subsequent apply returns 409 proposal_already_applied", func(t *testing.T) {
		body := `{"proposal_hash":"` + hash + `","confirm":true,"overrides":[{"order_id":"COSTCO-H-1","item_name":"Coffee","category_id":"cat_home"}]}`
		rec := callApplyHandler(h, dryID, body, "application/json")
		require.Equal(t, http.StatusAccepted, rec.Code)

		var resp dto.ApplySyncProposalResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.NotEmpty(t, resp.JobID)
		assert.Equal(t, dryID, resp.SourceJobID)
		assert.Equal(t, hash, resp.ProposalHash)
		assert.Equal(t, "costco", resp.Provider)

		// Wait for apply job to complete.
		require.Eventually(t, func() bool {
			j, err := svc.GetSyncJob(resp.JobID)
			return err == nil && j.Status == service.StatusCompleted
		}, 3*time.Second, 10*time.Millisecond)

		// Assert the HTTP override actually reached Monarch Update with cat_home.
		txSvc.mu.Lock()
		upd := txSvc.updates["tx-h-1"]
		txSvc.mu.Unlock()
		require.NotNil(t, upd, "Monarch Update must have been called for tx-h-1")
		require.NotNil(t, upd.CategoryID)
		assert.Equal(t, "cat_home", *upd.CategoryID)

		// GET /api/sync/{dryID} reflects applied state and RFC3339 UTC timestamps.
		statusReq := httptest.NewRequest(http.MethodGet, "/api/sync/"+dryID, nil)
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("jobId", dryID)
		statusReq = statusReq.WithContext(context.WithValue(statusReq.Context(), chi.RouteCtxKey, rctx))
		statusRec := httptest.NewRecorder()
		h.GetSyncStatus(statusRec, statusReq)
		require.Equal(t, http.StatusOK, statusRec.Code)
		var jobResp dto.SyncJobResponse
		require.NoError(t, json.NewDecoder(statusRec.Body).Decode(&jobResp))
		require.NotNil(t, jobResp.StagedProposal)
		assert.Equal(t, "applied", jobResp.StagedProposal.Status)
		assert.Equal(t, resp.JobID, jobResp.StagedProposal.AppliedJobID)
		assert.True(t, strings.HasSuffix(jobResp.StagedProposal.StagedAt, "Z"), "staged_at must be RFC3339 UTC")
		assert.True(t, strings.HasSuffix(jobResp.StagedProposal.ExpiresAt, "Z"), "expires_at must be RFC3339 UTC")
		stagedAt, err := time.Parse(time.RFC3339, jobResp.StagedProposal.StagedAt)
		require.NoError(t, err)
		expiresAt, err := time.Parse(time.RFC3339, jobResp.StagedProposal.ExpiresAt)
		require.NoError(t, err)
		assert.True(t, expiresAt.After(stagedAt))
		require.NotNil(t, jobResp.StagedProposal.AppliedAt)
		assert.True(t, strings.HasSuffix(*jobResp.StagedProposal.AppliedAt, "Z"), "applied_at must be RFC3339 UTC")
		_, err = time.Parse(time.RFC3339, *jobResp.StagedProposal.AppliedAt)
		require.NoError(t, err)

		// Second apply returns 409 proposal_already_applied.
		rec2 := callApplyHandler(h, dryID, body, "application/json")
		require.Equal(t, http.StatusConflict, rec2.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec2.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeProposalAlreadyApplied, apiErr.Code)
	})
}
