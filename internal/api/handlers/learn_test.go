package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/api/dto"
	domainlearn "github.com/eshaffer321/itemize/internal/domain/learn"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

type stubLearnCatService struct {
	monarch.TransactionCategoryService
	cats   []*monarch.TransactionCategory
	err    error
	listFn func(ctx context.Context) ([]*monarch.TransactionCategory, error)
}

func (s *stubLearnCatService) List(ctx context.Context) ([]*monarch.TransactionCategory, error) {
	if s.listFn != nil {
		return s.listFn(ctx)
	}
	if s.err != nil {
		return nil, s.err
	}
	return s.cats, nil
}

type stubLearnQueryBuilder struct {
	monarch.TransactionQueryBuilder
	txns []*monarch.Transaction
	err  error
}

func (b *stubLearnQueryBuilder) Between(time.Time, time.Time) monarch.TransactionQueryBuilder {
	return b
}
func (b *stubLearnQueryBuilder) Limit(int) monarch.TransactionQueryBuilder  { return b }
func (b *stubLearnQueryBuilder) Offset(int) monarch.TransactionQueryBuilder { return b }
func (b *stubLearnQueryBuilder) Execute(context.Context) (*monarch.TransactionList, error) {
	if b.err != nil {
		return nil, b.err
	}
	return &monarch.TransactionList{Transactions: b.txns, TotalCount: len(b.txns)}, nil
}

type stubLearnTxService struct {
	monarch.TransactionService
	cats      []*monarch.TransactionCategory
	catErr    error
	catFn     func(ctx context.Context) ([]*monarch.TransactionCategory, error)
	txns      []*monarch.Transaction
	queryErr  error
	getErr    map[string]error
	splits    map[string][]*monarch.TransactionSplit
	splitsErr error
}

func (s *stubLearnTxService) Categories() monarch.TransactionCategoryService {
	return &stubLearnCatService{cats: s.cats, err: s.catErr, listFn: s.catFn}
}

func (s *stubLearnTxService) Query() monarch.TransactionQueryBuilder {
	return &stubLearnQueryBuilder{txns: s.txns, err: s.queryErr}
}

func (s *stubLearnTxService) Get(_ context.Context, id string) (*monarch.TransactionDetails, error) {
	if err, ok := s.getErr[id]; ok {
		return nil, err
	}
	for _, tx := range s.txns {
		if tx.ID == id {
			return &monarch.TransactionDetails{Transaction: tx}, nil
		}
	}
	return nil, monarch.ErrNotFound
}

func (s *stubLearnTxService) GetSplits(_ context.Context, id string) ([]*monarch.TransactionSplit, error) {
	if s.splitsErr != nil {
		return nil, s.splitsErr
	}
	return s.splits[id], nil
}

type failingLearnRepo struct {
	*storage.MockRepository
	listErr   error
	upsertErr error
}

func (f *failingLearnRepo) ListRecentRecords(since time.Time, provider string) ([]storage.ProcessingRecord, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.MockRepository.ListRecentRecords(since, provider)
}

func (f *failingLearnRepo) UpsertCachedCategoryPreserving(entry *storage.CategoryCacheEntry) (bool, error) {
	if f.upsertErr != nil {
		return false, f.upsertErr
	}
	return f.MockRepository.UpsertCachedCategoryPreserving(entry)
}

func TestLearnHandler_Run(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

	t.Run("enforces 503, 415, 413, and 400 request/parameter validation", func(t *testing.T) {
		hNil := NewLearnHandler(nil, nil, nil, nil, nil)
		recNil := httptest.NewRecorder()
		hNil.Run(recNil, httptest.NewRequest(http.MethodPost, "/api/learn", strings.NewReader(`{}`)))
		assert.Equal(t, http.StatusServiceUnavailable, recNil.Code)

		repo := storage.NewMockRepository()
		h := NewLearnHandler(repo, nil, nil, nil, nil)

		// Missing Content-Type -> 415
		rec415 := httptest.NewRecorder()
		h.Run(rec415, httptest.NewRequest(http.MethodPost, "/api/learn", strings.NewReader(`{}`)))
		assert.Equal(t, http.StatusUnsupportedMediaType, rec415.Code)

		// Oversized body -> 413
		req413 := httptest.NewRequest(http.MethodPost, "/api/learn", strings.NewReader(`{"provider":"`+strings.Repeat("x", maxJSONRequestBytes+10)+`"}`))
		req413.Header.Set("Content-Type", "application/json")
		rec413 := httptest.NewRecorder()
		h.Run(rec413, req413)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec413.Code)

		// Invalid bodies / bounds / providers -> 400
		for _, body := range []string{
			`{"unknown_field":1}`,
			`{"days":-1}`,
			`{"days":366}`,
			`{"provider":"bogus"}`,
			`{"provider":"amazon:wife"}`,
		} {
			req := httptest.NewRequest(http.MethodPost, "/api/learn", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.Run(rec, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code, "body=%s", body)
		}

		// Valid empty body with unconfigured Monarch -> 503 (nil provider, nil client, generic error)
		for _, tc := range []struct {
			name     string
			provider MonarchProvider
			wantMsg  string
		}{
			{"nil provider", nil, "Monarch is not configured"},
			{"nil client", func() (*monarch.Client, error) { return nil, nil }, "Monarch is not configured"},
			{"generic provider error", func() (*monarch.Client, error) { return nil, errors.New("keyring unavailable") }, "Monarch client is unavailable"},
		} {
			hProv := NewLearnHandler(repo, nil, tc.provider, slog.New(slog.DiscardHandler), nil)
			req503 := httptest.NewRequest(http.MethodPost, "/api/learn", nil)
			req503.Header.Set("Content-Type", "application/json")
			rec503 := httptest.NewRecorder()
			hProv.Run(rec503, req503)
			assert.Equal(t, http.StatusServiceUnavailable, rec503.Code, tc.name)
			var apiErr dto.APIError
			require.NoError(t, json.NewDecoder(rec503.Body).Decode(&apiErr))
			assert.Equal(t, dto.ErrCodeServiceUnavailable, apiErr.Code, tc.name)
			assert.Equal(t, tc.wantMsg, apiErr.Message, tc.name)
		}
	})

	t.Run("plans dry-run, applies learned cache preserving user overrides, enforces rules, and extends write deadline", func(t *testing.T) {
		repo := storage.NewMockRepository()
		// Order 1: Dog Food changed from Groceries -> Pets (should be learned).
		require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
			OrderID:       "ORD-LEARN-1",
			Provider:      "walmart",
			TransactionID: "TXN-1",
			OrderDate:     now.AddDate(0, 0, -2),
			ProcessedAt:   now.Add(-2 * time.Hour),
			Status:        "success",
			CategoryID:    "cat-groc",
			CategoryName:  "Groceries",
			Items:         []storage.OrderItem{{Name: "Dog Food"}},
		}))
		// Order 2: Cat Litter has a manual user override (should be skipped as manual_override).
		require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
			OrderID:       "ORD-LEARN-2",
			Provider:      "walmart",
			TransactionID: "TXN-2",
			OrderDate:     now.AddDate(0, 0, -2),
			ProcessedAt:   now.Add(-3 * time.Hour),
			Status:        "success",
			CategoryID:    "cat-groc",
			CategoryName:  "Groceries",
			Items:         []storage.OrderItem{{Name: "Cat Litter"}},
		}))
		require.NoError(t, repo.UpsertCachedCategory(&storage.CategoryCacheEntry{
			CacheKey:     domainlearn.NormalizeKey("Cat Litter"),
			ItemName:     "Cat Litter",
			CategoryID:   "cat-home",
			CategoryName: "Household",
			Source:       storage.CacheSourceUser,
		}))
		// Order 3: Paper Towels matches a config rule (should be skipped as rule_conflict).
		require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
			OrderID:       "ORD-LEARN-3",
			Provider:      "walmart",
			TransactionID: "TXN-3",
			OrderDate:     now.AddDate(0, 0, -2),
			ProcessedAt:   now.Add(-4 * time.Hour),
			Status:        "success",
			CategoryID:    "cat-groc",
			CategoryName:  "Groceries",
			Items:         []storage.OrderItem{{Name: "Paper Towels"}},
		}))

		txSvc := &stubLearnTxService{
			cats: []*monarch.TransactionCategory{
				{ID: "cat-groc", Name: "Groceries", Group: &monarch.CategoryGroup{Type: "expense"}},
				{ID: "cat-pets", Name: "Pets", Group: &monarch.CategoryGroup{Type: "expense"}},
				{ID: "cat-home", Name: "Household", Group: &monarch.CategoryGroup{Type: "expense"}},
			},
			txns: []*monarch.Transaction{
				{ID: "TXN-1", Amount: -20.0, Category: &monarch.TransactionCategory{ID: "cat-pets", Name: "Pets"}},
				{ID: "TXN-2", Amount: -15.0, Category: &monarch.TransactionCategory{ID: "cat-pets", Name: "Pets"}},
				{ID: "TXN-3", Amount: -10.0, Category: &monarch.TransactionCategory{ID: "cat-home", Name: "Household"}},
			},
		}
		mClient := &monarch.Client{Transactions: txSvc}
		cfg := &config.Config{
			Categorizer: config.CategorizerConfig{
				Rules: []config.CategorizationRule{
					{Exact: "Paper Towels", Category: "Household"},
				},
			},
		}
		h := NewLearnHandler(repo, cfg, func() (*monarch.Client, error) { return mClient, nil }, slog.New(slog.DiscardHandler), nil)
		h.now = func() time.Time { return now }

		// 1. Dry-run preview with mixed-case provider -> normalizes provider, writes nothing, extends write deadline to 65s.
		reqDry := httptest.NewRequest(http.MethodPost, "/api/learn", strings.NewReader(`{"provider":"Walmart","dry_run":true}`))
		reqDry.Header.Set("Content-Type", "application/json")
		wDry := &recordingDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
		before := time.Now()
		h.Run(wDry, reqDry)
		require.Equal(t, http.StatusOK, wDry.Code)
		assert.WithinDuration(t, before.Add(learnRequestTimeout+learnWriteGrace), wDry.writeDeadline, 2*time.Second)

		var dryResp dto.LearnResponse
		require.NoError(t, json.NewDecoder(wDry.Body).Decode(&dryResp))
		assert.True(t, dryResp.DryRun)
		assert.Equal(t, defaultLearnDays, dryResp.Days)
		assert.Equal(t, "walmart", dryResp.Provider)
		assert.False(t, dryResp.IncludeMultiItem)
		assert.Equal(t, 3, dryResp.Summary.RecordsScanned)
		assert.Equal(t, 1, dryResp.Summary.Proposals)
		assert.Equal(t, 2, dryResp.Summary.Skipped)
		assert.Equal(t, 0, dryResp.Summary.Applied)
		assert.Equal(t, 1, dryResp.Summary.SkipCounts[string(domainlearn.SkipManualOverride)])
		assert.Equal(t, 1, dryResp.Summary.SkipCounts[string(domainlearn.SkipRuleConflict)])
		require.Len(t, dryResp.Proposals, 1)
		assert.Equal(t, "Dog Food", dryResp.Proposals[0].ItemName)
		assert.Equal(t, "cat-pets", dryResp.Proposals[0].NewCategoryID)
		assert.Equal(t, "2026-11-20T10:00:00Z", dryResp.Proposals[0].ProcessedAt)

		// Dry-run must NOT have written Dog Food to the cache.
		cachedDry, err := repo.PeekCachedCategory(domainlearn.NormalizeKey("Dog Food"))
		require.NoError(t, err)
		assert.Nil(t, cachedDry)

		// 2. Boundary days values (1 and 365) are accepted cleanly in dry-run.
		for _, boundaryDays := range []int{1, maxLearnDays} {
			reqBound := httptest.NewRequest(http.MethodPost, "/api/learn", strings.NewReader(
				fmt.Sprintf(`{"days":%d,"dry_run":true}`, boundaryDays)))
			reqBound.Header.Set("Content-Type", "application/json")
			recBound := httptest.NewRecorder()
			h.Run(recBound, reqBound)
			require.Equal(t, http.StatusOK, recBound.Code, "days=%d", boundaryDays)
			var boundResp dto.LearnResponse
			require.NoError(t, json.NewDecoder(recBound.Body).Decode(&boundResp))
			assert.Equal(t, boundaryDays, boundResp.Days)
		}

		// 3. Live apply -> writes Dog Food as source="learned", keeps Cat Litter as source="user".
		reqApply := httptest.NewRequest(http.MethodPost, "/api/learn", strings.NewReader(`{"days":14,"provider":"walmart"}`))
		reqApply.Header.Set("Content-Type", "application/json")
		recApply := httptest.NewRecorder()
		h.Run(recApply, reqApply)
		require.Equal(t, http.StatusOK, recApply.Code)

		var applyResp dto.LearnResponse
		require.NoError(t, json.NewDecoder(recApply.Body).Decode(&applyResp))
		assert.False(t, applyResp.DryRun)
		assert.Equal(t, 14, applyResp.Days)
		assert.Equal(t, 1, applyResp.Summary.Applied)
		assert.Equal(t, 0, applyResp.Summary.Preserved)

		dogCached, err := repo.PeekCachedCategory(domainlearn.NormalizeKey("Dog Food"))
		require.NoError(t, err)
		require.NotNil(t, dogCached)
		assert.Equal(t, "cat-pets", dogCached.CategoryID)
		assert.Equal(t, storage.CacheSourceLearned, dogCached.Source)

		catCached, err := repo.PeekCachedCategory(domainlearn.NormalizeKey("Cat Litter"))
		require.NoError(t, err)
		require.NotNil(t, catCached)
		assert.Equal(t, "cat-home", catCached.CategoryID)
		assert.Equal(t, storage.CacheSourceUser, catCached.Source)
	})

	t.Run("maps Monarch 502 auth/upstream errors, invalid rules 500, and storage errors 500", func(t *testing.T) {
		repo := storage.NewMockRepository()
		require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
			OrderID: "ORD-1", Provider: "costco", TransactionID: "TXN-1",
			ProcessedAt: now.Add(-time.Hour), Status: "success",
			CategoryID: "cat-groc", CategoryName: "Groceries",
			Items: []storage.OrderItem{{Name: "Eggs"}},
		}))

		// Invalid regex rule in config -> 500
		badCfg := &config.Config{
			Categorizer: config.CategorizerConfig{
				Rules: []config.CategorizationRule{{Regex: "[unclosed", Category: "Groceries"}},
			},
		}
		hBadRules := NewLearnHandler(repo, badCfg, func() (*monarch.Client, error) {
			return &monarch.Client{Transactions: &stubLearnTxService{}}, nil
		}, slog.New(slog.DiscardHandler), nil)
		reqBad := httptest.NewRequest(http.MethodPost, "/api/learn", strings.NewReader(`{}`))
		reqBad.Header.Set("Content-Type", "application/json")
		recBad := httptest.NewRecorder()
		hBadRules.Run(recBad, reqBad)
		assert.Equal(t, http.StatusInternalServerError, recBad.Code)

		// Monarch HTTP 401 -> 502 monarch_auth_failed
		authClient := newTestMonarchClient(t, func(*http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusUnauthorized, map[string]any{"detail": "not authenticated"}), nil
		})
		hAuth := NewLearnHandler(repo, nil, func() (*monarch.Client, error) { return authClient, nil }, slog.New(slog.DiscardHandler), nil)
		hAuth.now = func() time.Time { return now }
		reqAuth := httptest.NewRequest(http.MethodPost, "/api/learn", strings.NewReader(`{}`))
		reqAuth.Header.Set("Content-Type", "application/json")
		recAuth := httptest.NewRecorder()
		hAuth.Run(recAuth, reqAuth)
		assert.Equal(t, http.StatusBadGateway, recAuth.Code)
		var authErr dto.APIError
		require.NoError(t, json.NewDecoder(recAuth.Body).Decode(&authErr))
		assert.Equal(t, dto.ErrCodeMonarchAuthFailed, authErr.Code)

		// Monarch non-auth upstream error -> 502 bad_gateway (sanitized)
		errClient := newTestMonarchClient(t, func(*http.Request) (*http.Response, error) {
			return nil, errors.New("dial failure session_id=secret999")
		})
		hGW := NewLearnHandler(repo, nil, func() (*monarch.Client, error) { return errClient, nil }, slog.New(slog.DiscardHandler), nil)
		hGW.now = func() time.Time { return now }
		reqGW := httptest.NewRequest(http.MethodPost, "/api/learn", strings.NewReader(`{}`))
		reqGW.Header.Set("Content-Type", "application/json")
		recGW := httptest.NewRecorder()
		hGW.Run(recGW, reqGW)
		assert.Equal(t, http.StatusBadGateway, recGW.Code)
		assert.NotContains(t, recGW.Body.String(), "secret999")
		var gwErr dto.APIError
		require.NoError(t, json.NewDecoder(recGW.Body).Decode(&gwErr))
		assert.Equal(t, dto.ErrCodeBadGateway, gwErr.Code)

		// Storage list error -> 500
		failList := &failingLearnRepo{MockRepository: repo, listErr: errors.New("sqlite locked")}
		hListErr := NewLearnHandler(failList, nil, func() (*monarch.Client, error) {
			return &monarch.Client{Transactions: &stubLearnTxService{}}, nil
		}, slog.New(slog.DiscardHandler), nil)
		reqList := httptest.NewRequest(http.MethodPost, "/api/learn", strings.NewReader(`{}`))
		reqList.Header.Set("Content-Type", "application/json")
		recList := httptest.NewRecorder()
		hListErr.Run(recList, reqList)
		assert.Equal(t, http.StatusInternalServerError, recList.Code)

		// Storage upsert error during Apply -> 500
		failUpsert := &failingLearnRepo{MockRepository: repo, upsertErr: errors.New("disk full")}
		txSvc := &stubLearnTxService{
			cats: []*monarch.TransactionCategory{{ID: "cat-pets", Name: "Pets", Group: &monarch.CategoryGroup{Type: "expense"}}},
			txns: []*monarch.Transaction{{ID: "TXN-1", Amount: -10.0, Category: &monarch.TransactionCategory{ID: "cat-pets", Name: "Pets"}}},
		}
		hUpsertErr := NewLearnHandler(failUpsert, nil, func() (*monarch.Client, error) {
			return &monarch.Client{Transactions: txSvc}, nil
		}, slog.New(slog.DiscardHandler), nil)
		hUpsertErr.now = func() time.Time { return now }
		reqUpsert := httptest.NewRequest(http.MethodPost, "/api/learn", strings.NewReader(`{}`))
		reqUpsert.Header.Set("Content-Type", "application/json")
		recUpsert := httptest.NewRecorder()
		hUpsertErr.Run(recUpsert, reqUpsert)
		assert.Equal(t, http.StatusInternalServerError, recUpsert.Code)

		// Deadline setter failure -> 500
		hDeadline := NewLearnHandler(repo, nil, func() (*monarch.Client, error) {
			return &monarch.Client{Transactions: txSvc}, nil
		}, slog.New(slog.DiscardHandler), nil)
		reqDL := httptest.NewRequest(http.MethodPost, "/api/learn", strings.NewReader(`{}`))
		reqDL.Header.Set("Content-Type", "application/json")
		wDL := &recordingDeadlineWriter{ResponseRecorder: httptest.NewRecorder(), deadlineErr: errors.New("deadline unsupported")}
		hDeadline.Run(wDL, reqDL)
		assert.Equal(t, http.StatusInternalServerError, wDL.Code)

		// Bounded request timeout on slow Monarch call -> 502 bad_gateway
		slowTxSvc := &stubLearnTxService{
			catFn: func(ctx context.Context) ([]*monarch.TransactionCategory, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		hSlow := NewLearnHandler(repo, nil, func() (*monarch.Client, error) {
			return &monarch.Client{Transactions: slowTxSvc}, nil
		}, slog.New(slog.DiscardHandler), nil)
		hSlow.timeout = 40 * time.Millisecond
		hSlow.now = func() time.Time { return now }
		reqSlow := httptest.NewRequest(http.MethodPost, "/api/learn", strings.NewReader(`{}`))
		reqSlow.Header.Set("Content-Type", "application/json")
		recSlow := httptest.NewRecorder()
		hSlow.Run(recSlow, reqSlow)
		assert.Equal(t, http.StatusBadGateway, recSlow.Code)
	})

	t.Run("sanitizes fetch_failed skip details and maps mid-scan Monarch auth failures to 502", func(t *testing.T) {
		repo := storage.NewMockRepository()
		require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
			OrderID: "ORD-FALLBACK", Provider: "walmart", TransactionID: "TXN-MISSING",
			OrderDate: now.AddDate(0, 0, -1), ProcessedAt: now.Add(-time.Hour),
			Status: "success", CategoryID: "cat-groc", CategoryName: "Groceries",
			Items: []storage.OrderItem{{Name: "Paper Clips"}},
		}))

		// 1. Non-auth per-order fallback GetTransaction error -> 200 with fetch_failed skip and redacted Detail.
		txRedacted := &stubLearnTxService{
			cats:   []*monarch.TransactionCategory{{ID: "cat-groc", Name: "Groceries", Group: &monarch.CategoryGroup{Type: "expense"}}},
			txns:   nil, // empty batch forces fallback GetTransaction
			getErr: map[string]error{"TXN-MISSING": errors.New("upstream 500 session_id=secret999 Authorization: Bearer tok123")},
		}
		hRedacted := NewLearnHandler(repo, nil, func() (*monarch.Client, error) {
			return &monarch.Client{Transactions: txRedacted}, nil
		}, slog.New(slog.DiscardHandler), nil)
		hRedacted.now = func() time.Time { return now }
		reqRedacted := httptest.NewRequest(http.MethodPost, "/api/learn", strings.NewReader(`{"dry_run":true}`))
		reqRedacted.Header.Set("Content-Type", "application/json")
		recRedacted := httptest.NewRecorder()
		hRedacted.Run(recRedacted, reqRedacted)
		require.Equal(t, http.StatusOK, recRedacted.Code)
		rawBody := recRedacted.Body.String()
		assert.NotContains(t, rawBody, "secret999")
		assert.NotContains(t, rawBody, "tok123")
		var respRedacted dto.LearnResponse
		require.NoError(t, json.Unmarshal([]byte(rawBody), &respRedacted))
		require.Len(t, respRedacted.Skips, 1)
		assert.Equal(t, string(domainlearn.SkipFetchFailed), respRedacted.Skips[0].Reason)
		assert.Contains(t, respRedacted.Skips[0].Detail, "session_id=[redacted]")

		// 2. Mid-scan fallback GetTransaction auth rejection -> 502 monarch_auth_failed.
		txAuthGet := &stubLearnTxService{
			cats:   []*monarch.TransactionCategory{{ID: "cat-groc", Name: "Groceries", Group: &monarch.CategoryGroup{Type: "expense"}}},
			txns:   nil,
			getErr: map[string]error{"TXN-MISSING": monarch.ErrNotAuthenticated},
		}
		hAuthGet := NewLearnHandler(repo, nil, func() (*monarch.Client, error) {
			return &monarch.Client{Transactions: txAuthGet}, nil
		}, slog.New(slog.DiscardHandler), nil)
		hAuthGet.now = func() time.Time { return now }
		reqAuthGet := httptest.NewRequest(http.MethodPost, "/api/learn", strings.NewReader(`{}`))
		reqAuthGet.Header.Set("Content-Type", "application/json")
		recAuthGet := httptest.NewRecorder()
		hAuthGet.Run(recAuthGet, reqAuthGet)
		require.Equal(t, http.StatusBadGateway, recAuthGet.Code)
		var authGetErr dto.APIError
		require.NoError(t, json.NewDecoder(recAuthGet.Body).Decode(&authGetErr))
		assert.Equal(t, dto.ErrCodeMonarchAuthFailed, authGetErr.Code)

		// 3. Mid-scan GetSplits auth rejection -> 502 monarch_auth_failed.
		repoSplits := storage.NewMockRepository()
		require.NoError(t, repoSplits.SaveRecord(&storage.ProcessingRecord{
			OrderID: "ORD-SPLIT", Provider: "costco", TransactionID: "TXN-SPLIT",
			OrderDate: now.AddDate(0, 0, -1), ProcessedAt: now.Add(-time.Hour),
			Status: "success",
			Splits: []storage.SplitDetail{{CategoryID: "cat-groc", Amount: -10, Notes: "Groceries:\n- Apples $10.00"}},
		}))
		txAuthSplits := &stubLearnTxService{
			cats:      []*monarch.TransactionCategory{{ID: "cat-groc", Name: "Groceries", Group: &monarch.CategoryGroup{Type: "expense"}}},
			txns:      []*monarch.Transaction{{ID: "TXN-SPLIT", Amount: -10, HasSplits: true}},
			splitsErr: errors.New("session expired"),
		}
		hAuthSplits := NewLearnHandler(repoSplits, nil, func() (*monarch.Client, error) {
			return &monarch.Client{Transactions: txAuthSplits}, nil
		}, slog.New(slog.DiscardHandler), nil)
		hAuthSplits.now = func() time.Time { return now }
		reqAuthSplits := httptest.NewRequest(http.MethodPost, "/api/learn", strings.NewReader(`{}`))
		reqAuthSplits.Header.Set("Content-Type", "application/json")
		recAuthSplits := httptest.NewRecorder()
		hAuthSplits.Run(recAuthSplits, reqAuthSplits)
		require.Equal(t, http.StatusBadGateway, recAuthSplits.Code)
		var authSplitsErr dto.APIError
		require.NoError(t, json.NewDecoder(recAuthSplits.Body).Decode(&authSplitsErr))
		assert.Equal(t, dto.ErrCodeMonarchAuthFailed, authSplitsErr.Code)
	})
}
