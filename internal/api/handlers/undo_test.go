package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eshaffer321/monarch-go/v2/pkg/monarch"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/eshaffer321/itemize/internal/adapters/clients"
	"github.com/eshaffer321/itemize/internal/api/dto"
	"github.com/eshaffer321/itemize/internal/infrastructure/config"
	"github.com/eshaffer321/itemize/internal/infrastructure/procguard"
	"github.com/eshaffer321/itemize/internal/infrastructure/storage"
)

type stubUndoTxService struct {
	monarch.TransactionService
	mu          sync.Mutex
	txns        map[string]*monarch.Transaction
	splits      map[string][]*monarch.TransactionSplit
	getHook     func(ctx context.Context, id string) error
	unsplitHook func(ctx context.Context, id string) error
	getErr      error
	updateErr   error
	unsplitErr  error
	calls       []string
}

func (s *stubUndoTxService) Get(ctx context.Context, id string) (*monarch.TransactionDetails, error) {
	if s.getHook != nil {
		if err := s.getHook(ctx, id); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.getErr != nil {
		return nil, s.getErr
	}
	tx, ok := s.txns[id]
	if !ok {
		return nil, monarch.ErrNotFound
	}
	cp := *tx
	return &monarch.TransactionDetails{Transaction: &cp}, nil
}

func (s *stubUndoTxService) GetSplits(_ context.Context, id string) ([]*monarch.TransactionSplit, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*monarch.TransactionSplit(nil), s.splits[id]...), nil
}

func (s *stubUndoTxService) Update(_ context.Context, id string, params *monarch.UpdateTransactionParams) (*monarch.Transaction, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, "update:"+id)
	if s.updateErr != nil {
		return nil, s.updateErr
	}
	tx, ok := s.txns[id]
	if !ok {
		return nil, monarch.ErrNotFound
	}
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

func (s *stubUndoTxService) UpdateSplits(ctx context.Context, id string, splits []*monarch.TransactionSplit) error {
	if s.unsplitHook != nil {
		if err := s.unsplitHook(ctx, id); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, "update_splits:"+id)
	if s.unsplitErr != nil {
		return s.unsplitErr
	}
	s.splits[id] = splits
	return nil
}

type stubUndoTagService struct {
	monarch.TagService
	mu    sync.Mutex
	calls []string
}

func (s *stubUndoTagService) SetTransactionTags(_ context.Context, id string, tagIDs ...string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, "set_tags:"+id+":"+strings.Join(tagIDs, ","))
	return nil
}

type recordingDeadlineWriter struct {
	*httptest.ResponseRecorder
	writeDeadline time.Time
	deadlineErr   error
}

func (w *recordingDeadlineWriter) SetWriteDeadline(t time.Time) error {
	if w.deadlineErr != nil {
		return w.deadlineErr
	}
	w.writeDeadline = t
	return nil
}

type failingUndoRepo struct {
	*storage.MockRepository
	getRecordErr error
}

func (f *failingUndoRepo) GetRecord(orderID string) (*storage.ProcessingRecord, error) {
	if f.getRecordErr != nil {
		return nil, f.getRecordErr
	}
	return f.MockRepository.GetRecord(orderID)
}

func newUndoTestRouter(h *UndoHandler) chi.Router {
	r := chi.NewRouter()
	r.Get("/api/undo/snapshots/{orderId}", h.Snapshots)
	r.Get("/api/undo/plan", h.Plan)
	r.Post("/api/undo", h.Apply)
	return r
}

func seedUndoSplitOrder(t *testing.T, repo storage.Repository, orderID, provider, txnID string, now time.Time) {
	t.Helper()
	require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
		OrderID:       orderID,
		Provider:      provider,
		TransactionID: txnID,
		OrderDate:     now.AddDate(0, 0, -1),
		ProcessedAt:   now,
		OrderTotal:    45.00,
		Status:        "success",
	}))
	require.NoError(t, repo.SaveTransactionSnapshot(&storage.TransactionSnapshot{
		OrderID:              orderID,
		TransactionID:        txnID,
		Role:                 storage.SnapshotRoleMatched,
		WasSplit:             true,
		OriginalAmount:       -45.00,
		OriginalDate:         "2026-11-19",
		OriginalMerchantName: "COSTCO",
		OriginalCategoryID:   "cat-uncat",
		OriginalCategoryName: "Uncategorized",
		OriginalNotes:        "before sync",
		OriginalNeedsReview:  true,
		OriginalTagIDs:       []string{"tag-orig"},
		OwnerModified:        false,
		CapturedAt:           now,
	}))
}

func TestUndoHandler_Snapshots(t *testing.T) {
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

	t.Run("returns 503 when storage is nil", func(t *testing.T) {
		r := newUndoTestRouter(NewUndoHandler(nil, nil, nil, nil))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/undo/snapshots/ORD-1", nil))
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	})

	t.Run("works offline without Monarch and resolves Amazon refund-group snapshots", func(t *testing.T) {
		repo := storage.NewMockRepository()
		const groupID = "amazon-refund-group:111-A+111-B"
		require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
			OrderID:              "111-A",
			Provider:             "amazon",
			TransactionID:        "TXN-REF-1",
			Status:               "success",
			ProcessedAt:          now,
			MatchDiagnosticsJSON: `{"refund_group_id":"amazon-refund-group:111-A+111-B","member_order_ids":["111-A","111-B"]}`,
		}))
		require.NoError(t, repo.SaveTransactionSnapshot(&storage.TransactionSnapshot{
			OrderID:              groupID,
			TransactionID:        "TXN-REF-1",
			Role:                 storage.SnapshotRoleRefund,
			OriginalAmount:       25.00,
			OriginalDate:         "2026-11-19",
			OriginalMerchantName: "Amazon",
			OriginalCategoryID:   "cat-shop",
			OriginalCategoryName: "Shopping",
			OriginalNotes:        "orig note",
			OriginalNeedsReview:  true,
			OriginalTagIDs:       []string{"tag-1"},
			OwnerModified:        true,
			CapturedAt:           now,
		}))

		// Also seed a percent-encoded Home Depot refund ID with no snapshots.
		require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{
			OrderID:     "homedepot-refund:WN123456",
			Provider:    "homedepot",
			Status:      "reverted",
			ProcessedAt: now,
		}))

		r := newUndoTestRouter(NewUndoHandler(repo, nil, nil, slog.New(slog.DiscardHandler)))

		// Grouped Amazon return order resolves group snapshots (not []).
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/undo/snapshots/111-A", nil))
		require.Equal(t, http.StatusOK, rec.Code)

		var resp dto.UndoSnapshotsResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
		assert.Equal(t, "111-A", resp.OrderID)
		assert.Equal(t, groupID, resp.SnapshotOrderID)
		assert.Equal(t, []string{"111-A", "111-B"}, resp.RelatedOrderIDs)
		assert.Equal(t, "amazon", resp.Provider)
		assert.Equal(t, "success", resp.Status)
		assert.True(t, resp.Revertible)
		assert.True(t, resp.HasSnapshots)
		require.Len(t, resp.Snapshots, 1)
		assert.Equal(t, "TXN-REF-1", resp.Snapshots[0].TransactionID)
		assert.Equal(t, storage.SnapshotRoleRefund, resp.Snapshots[0].Role)
		assert.Equal(t, []string{"tag-1"}, resp.Snapshots[0].OriginalTagIDs)
		assert.Equal(t, "2026-11-20T10:00:00Z", resp.Snapshots[0].CapturedAt)

		// Percent-encoded Home Depot order ID decodes cleanly and returns [] (not null).
		reqHD := httptest.NewRequest(http.MethodGet, "/api/undo/snapshots/homedepot-refund%3AWN123456", nil)
		recHD := httptest.NewRecorder()
		r.ServeHTTP(recHD, reqHD)
		require.Equal(t, http.StatusOK, recHD.Code)
		assert.Contains(t, recHD.Body.String(), `"snapshots":[]`)
		var hdResp dto.UndoSnapshotsResponse
		require.NoError(t, json.NewDecoder(recHD.Body).Decode(&hdResp))
		assert.Equal(t, "homedepot-refund:WN123456", hdResp.OrderID)
		assert.False(t, hdResp.Revertible)
		assert.False(t, hdResp.HasSnapshots)

		// Missing order returns 404.
		recMiss := httptest.NewRecorder()
		r.ServeHTTP(recMiss, httptest.NewRequest(http.MethodGet, "/api/undo/snapshots/NO-SUCH-ORDER", nil))
		assert.Equal(t, http.StatusNotFound, recMiss.Code)
	})

	t.Run("maps invalid encoding, whitespace ID, and storage errors", func(t *testing.T) {
		repo := &failingUndoRepo{MockRepository: storage.NewMockRepository(), getRecordErr: errors.New("sqlite error")}
		r := newUndoTestRouter(NewUndoHandler(repo, nil, nil, slog.New(slog.DiscardHandler)))

		// Whitespace-only orderId -> 400
		recWS := httptest.NewRecorder()
		r.ServeHTTP(recWS, httptest.NewRequest(http.MethodGet, "/api/undo/snapshots/%20%20", nil))
		assert.Equal(t, http.StatusBadRequest, recWS.Code)

		// Storage error -> 500
		recDB := httptest.NewRecorder()
		r.ServeHTTP(recDB, httptest.NewRequest(http.MethodGet, "/api/undo/snapshots/ORD-1", nil))
		assert.Equal(t, http.StatusInternalServerError, recDB.Code)
	})
}

func TestUndoHandler_Plan(t *testing.T) {
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

	t.Run("returns 503 when storage or Monarch is unconfigured and 400 on bad params", func(t *testing.T) {
		rNilRepo := newUndoTestRouter(NewUndoHandler(nil, nil, nil, nil))
		recNil := httptest.NewRecorder()
		rNilRepo.ServeHTTP(recNil, httptest.NewRequest(http.MethodGet, "/api/undo/plan?order_id=ORD-1", nil))
		assert.Equal(t, http.StatusServiceUnavailable, recNil.Code)

		repo := storage.NewMockRepository()
		rNoMonarch := newUndoTestRouter(NewUndoHandler(repo, nil, nil, nil))

		// Invalid boolean -> 400
		recBool := httptest.NewRecorder()
		rNoMonarch.ServeHTTP(recBool, httptest.NewRequest(http.MethodGet, "/api/undo/plan?last=nope", nil))
		assert.Equal(t, http.StatusBadRequest, recBool.Code)

		// Missing both order_id and last -> 400
		recEmpty := httptest.NewRecorder()
		rNoMonarch.ServeHTTP(recEmpty, httptest.NewRequest(http.MethodGet, "/api/undo/plan", nil))
		assert.Equal(t, http.StatusBadRequest, recEmpty.Code)

		// Both order_id and last -> 400
		recBoth := httptest.NewRecorder()
		rNoMonarch.ServeHTTP(recBoth, httptest.NewRequest(http.MethodGet, "/api/undo/plan?order_id=ORD-1&last=true", nil))
		assert.Equal(t, http.StatusBadRequest, recBoth.Code)

		// Valid options with unconfigured Monarch -> 503
		recUnconf := httptest.NewRecorder()
		rNoMonarch.ServeHTTP(recUnconf, httptest.NewRequest(http.MethodGet, "/api/undo/plan?order_id=ORD-1", nil))
		assert.Equal(t, http.StatusServiceUnavailable, recUnconf.Code)
	})

	t.Run("returns structured plan without UpdateParams or cookies and extends write deadline", func(t *testing.T) {
		repo := storage.NewMockRepository()
		seedUndoSplitOrder(t, repo, "ORD-1", "costco", "TXN-1", now)

		txSvc := &stubUndoTxService{
			txns: map[string]*monarch.Transaction{
				"TXN-1": {
					ID:          "TXN-1",
					Amount:      -45.00,
					Date:        monarch.Date{Time: now.AddDate(0, 0, -1)},
					Merchant:    &monarch.Merchant{Name: "COSTCO"},
					Category:    &monarch.TransactionCategory{ID: "cat-groc", Name: "Groceries"},
					Notes:       "split notes",
					NeedsReview: false,
					Tags:        []*monarch.Tag{{ID: "tag-orig", Name: "Orig"}, {ID: "sync-tag", Name: "itemize"}},
				},
			},
			splits: map[string][]*monarch.TransactionSplit{
				"TXN-1": {{ID: "sp-1", Amount: -30.0}, {ID: "sp-2", Amount: -15.0}},
			},
		}
		mClient := &monarch.Client{Transactions: txSvc, Tags: &stubUndoTagService{}}
		h := NewUndoHandler(repo, &config.Config{}, func() (*monarch.Client, error) { return mClient, nil }, slog.New(slog.DiscardHandler))
		r := newUndoTestRouter(h)

		w := &recordingDeadlineWriter{ResponseRecorder: httptest.NewRecorder()}
		before := time.Now()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/undo/plan?order_id=ORD-1", nil))
		require.Equal(t, http.StatusOK, w.Code)
		assert.WithinDuration(t, before.Add(undoRequestTimeout+undoWriteGrace), w.writeDeadline, 2*time.Second)

		rawJSON := w.Body.String()
		assert.NotContains(t, rawJSON, "UpdateParams")
		assert.NotContains(t, rawJSON, "update_params")
		assert.NotContains(t, rawJSON, "session_id=")

		var resp dto.UndoPlanResponse
		require.NoError(t, json.Unmarshal([]byte(rawJSON), &resp))
		assert.Equal(t, "ORD-1", resp.OrderID)
		assert.Equal(t, "ORD-1", resp.SnapshotOrderID)
		assert.Equal(t, "costco", resp.Provider)
		assert.Equal(t, "success", resp.Status)
		assert.Equal(t, "2026-11-19", resp.OrderDate)
		assert.Equal(t, "2026-11-20T10:00:00Z", resp.ProcessedAt)
		assert.Equal(t, 45.00, resp.OrderTotal)
		assert.True(t, resp.HasSnapshots)
		require.Len(t, resp.Actions, 1)
		assert.Equal(t, "restore", resp.Actions[0].Kind)
		assert.Equal(t, "TXN-1", resp.Actions[0].TargetTransactionID)
		assert.True(t, resp.Actions[0].NeedUnsplit)
		assert.Equal(t, 2, resp.Actions[0].CurrentSplitCount)
		assert.NotEmpty(t, resp.Actions[0].Changes)

		// Also works with last=true&provider=costco.
		recLast := httptest.NewRecorder()
		r.ServeHTTP(recLast, httptest.NewRequest(http.MethodGet, "/api/undo/plan?last=true&provider=costco", nil))
		require.Equal(t, http.StatusOK, recLast.Code)

		// Deadline setter failure -> 500.
		wFail := &recordingDeadlineWriter{ResponseRecorder: httptest.NewRecorder(), deadlineErr: errors.New("broken conn")}
		r.ServeHTTP(wFail, httptest.NewRequest(http.MethodGet, "/api/undo/plan?order_id=ORD-1", nil))
		assert.Equal(t, http.StatusInternalServerError, wFail.Code)
	})

	t.Run("maps 404, 409 not_revertible/already_reverted, and 502 auth/upstream errors", func(t *testing.T) {
		repo := storage.NewMockRepository()
		seedUndoSplitOrder(t, repo, "ORD-OK", "costco", "TXN-1", now)
		require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{OrderID: "ORD-DRY", Provider: "walmart", Status: "dry-run", DryRun: true}))
		require.NoError(t, repo.SaveRecord(&storage.ProcessingRecord{OrderID: "ORD-REV", Provider: "walmart", Status: "reverted"}))

		txSvc := &stubUndoTxService{txns: map[string]*monarch.Transaction{}}
		mClient := &monarch.Client{Transactions: txSvc, Tags: &stubUndoTagService{}}
		r := newUndoTestRouter(NewUndoHandler(repo, nil, func() (*monarch.Client, error) { return mClient, nil }, slog.New(slog.DiscardHandler)))

		// 404 not found
		rec404 := httptest.NewRecorder()
		r.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, "/api/undo/plan?order_id=MISSING", nil))
		assert.Equal(t, http.StatusNotFound, rec404.Code)

		// 409 not revertible
		recDry := httptest.NewRecorder()
		r.ServeHTTP(recDry, httptest.NewRequest(http.MethodGet, "/api/undo/plan?order_id=ORD-DRY", nil))
		assert.Equal(t, http.StatusConflict, recDry.Code)
		var dryErr dto.APIError
		require.NoError(t, json.NewDecoder(recDry.Body).Decode(&dryErr))
		assert.Equal(t, dto.ErrCodeOrderNotRevertible, dryErr.Code)

		// 409 already reverted
		recRev := httptest.NewRecorder()
		r.ServeHTTP(recRev, httptest.NewRequest(http.MethodGet, "/api/undo/plan?order_id=ORD-REV", nil))
		assert.Equal(t, http.StatusConflict, recRev.Code)
		var revErr dto.APIError
		require.NoError(t, json.NewDecoder(recRev.Body).Decode(&revErr))
		assert.Equal(t, dto.ErrCodeOrderAlreadyReverted, revErr.Code)

		// 502 monarch_auth_failed via HTTP 401 from Monarch
		authClient := newTestMonarchClient(t, func(*http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusUnauthorized, map[string]any{"detail": "not authenticated"}), nil
		})
		rAuth := newUndoTestRouter(NewUndoHandler(repo, nil, func() (*monarch.Client, error) { return authClient, nil }, slog.New(slog.DiscardHandler)))
		recAuth := httptest.NewRecorder()
		rAuth.ServeHTTP(recAuth, httptest.NewRequest(http.MethodGet, "/api/undo/plan?order_id=ORD-OK", nil))
		assert.Equal(t, http.StatusBadGateway, recAuth.Code)
		var authErr dto.APIError
		require.NoError(t, json.NewDecoder(recAuth.Body).Decode(&authErr))
		assert.Equal(t, dto.ErrCodeMonarchAuthFailed, authErr.Code)

		// 502 bad_gateway with sanitized message (no secret leakage)
		errClient := newTestMonarchClient(t, func(*http.Request) (*http.Response, error) {
			return nil, errors.New("dial error session_id=supersecretcookie")
		})
		rErr := newUndoTestRouter(NewUndoHandler(repo, nil, func() (*monarch.Client, error) { return errClient, nil }, slog.New(slog.DiscardHandler)))
		recGW := httptest.NewRecorder()
		rErr.ServeHTTP(recGW, httptest.NewRequest(http.MethodGet, "/api/undo/plan?order_id=ORD-OK", nil))
		assert.Equal(t, http.StatusBadGateway, recGW.Code)
		assert.NotContains(t, recGW.Body.String(), "supersecretcookie")
		var gwErr dto.APIError
		require.NoError(t, json.NewDecoder(recGW.Body).Decode(&gwErr))
		assert.Equal(t, dto.ErrCodeBadGateway, gwErr.Code)
	})
}

func TestUndoHandler_Apply(t *testing.T) {
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

	t.Run("enforces Content-Type 415, 64KiB body limit 413, strict JSON 400, and 503", func(t *testing.T) {
		rNil := newUndoTestRouter(NewUndoHandler(nil, nil, nil, nil))
		recNil := httptest.NewRecorder()
		rNil.ServeHTTP(recNil, httptest.NewRequest(http.MethodPost, "/api/undo", strings.NewReader(`{"order_id":"ORD-1"}`)))
		assert.Equal(t, http.StatusServiceUnavailable, recNil.Code)

		repo := storage.NewMockRepository()
		r := newUndoTestRouter(NewUndoHandler(repo, nil, nil, nil))

		// Missing Content-Type -> 415
		rec415 := httptest.NewRecorder()
		r.ServeHTTP(rec415, httptest.NewRequest(http.MethodPost, "/api/undo", strings.NewReader(`{"order_id":"ORD-1"}`)))
		assert.Equal(t, http.StatusUnsupportedMediaType, rec415.Code)

		// Oversized body -> 413
		bigBody := `{"order_id":"` + strings.Repeat("a", maxJSONRequestBytes+10) + `"}`
		req413 := httptest.NewRequest(http.MethodPost, "/api/undo", strings.NewReader(bigBody))
		req413.Header.Set("Content-Type", "application/json")
		rec413 := httptest.NewRecorder()
		r.ServeHTTP(rec413, req413)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec413.Code)

		// Unknown field -> 400
		reqUnk := httptest.NewRequest(http.MethodPost, "/api/undo", strings.NewReader(`{"order_id":"ORD-1","bogus":true}`))
		reqUnk.Header.Set("Content-Type", "application/json")
		recUnk := httptest.NewRecorder()
		r.ServeHTTP(recUnk, reqUnk)
		assert.Equal(t, http.StatusBadRequest, recUnk.Code)

		// Invalid options -> 400
		reqBadOpt := httptest.NewRequest(http.MethodPost, "/api/undo", strings.NewReader(`{}`))
		reqBadOpt.Header.Set("Content-Type", "application/json")
		recBadOpt := httptest.NewRecorder()
		r.ServeHTTP(recBadOpt, reqBadOpt)
		assert.Equal(t, http.StatusBadRequest, recBadOpt.Code)

		// Valid options, unconfigured Monarch -> 503
		req503 := httptest.NewRequest(http.MethodPost, "/api/undo", strings.NewReader(`{"order_id":"ORD-1"}`))
		req503.Header.Set("Content-Type", "application/json")
		rec503 := httptest.NewRecorder()
		r.ServeHTTP(rec503, req503)
		assert.Equal(t, http.StatusServiceUnavailable, rec503.Code)
	})

	t.Run("cross-process procguard contention returns 409 undo_conflict while plan and dry_run succeed 200", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "itemize.db")
		repo := storage.NewMockRepository()
		seedUndoSplitOrder(t, repo, "ORD-LOCK", "walmart", "TXN-L1", now)

		txSvc := &stubUndoTxService{
			txns: map[string]*monarch.Transaction{
				"TXN-L1": {
					ID:       "TXN-L1",
					Amount:   -45.00,
					Date:     monarch.Date{Time: now.AddDate(0, 0, -1)},
					Merchant: &monarch.Merchant{Name: "WALMART"},
					Category: &monarch.TransactionCategory{ID: "cat-groc", Name: "Groceries"},
				},
			},
			splits: map[string][]*monarch.TransactionSplit{
				"TXN-L1": {{ID: "sp-1", Amount: -45.0}},
			},
		}
		mClient := &monarch.Client{Transactions: txSvc, Tags: &stubUndoTagService{}}
		cfg := &config.Config{Storage: config.StorageConfig{DatabasePath: dbPath}}
		h := NewUndoHandler(repo, cfg, func() (*monarch.Client, error) { return mClient, nil }, slog.New(slog.DiscardHandler))
		r := newUndoTestRouter(h)

		// Hold cross-process procguard lock as "walmart".
		extLock, err := procguard.TryAcquire(dbPath, "walmart")
		require.NoError(t, err)
		defer extLock.Release()

		// Live POST /api/undo -> 409 undo_conflict naming "walmart".
		reqLive := httptest.NewRequest(http.MethodPost, "/api/undo", strings.NewReader(`{"order_id":"ORD-LOCK"}`))
		reqLive.Header.Set("Content-Type", "application/json")
		recLive := httptest.NewRecorder()
		r.ServeHTTP(recLive, reqLive)
		require.Equal(t, http.StatusConflict, recLive.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(recLive.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeUndoConflict, apiErr.Code)
		assert.Contains(t, apiErr.Message, "walmart")
		assert.Empty(t, txSvc.calls, "conflicted undo must not mutate Monarch")

		// GET /api/undo/plan succeeds 200 while lock is held.
		recPlan := httptest.NewRecorder()
		r.ServeHTTP(recPlan, httptest.NewRequest(http.MethodGet, "/api/undo/plan?order_id=ORD-LOCK", nil))
		assert.Equal(t, http.StatusOK, recPlan.Code)

		// POST /api/undo with dry_run: true succeeds 200 while lock is held and makes zero writes.
		reqDry := httptest.NewRequest(http.MethodPost, "/api/undo", strings.NewReader(`{"order_id":"ORD-LOCK","dry_run":true}`))
		reqDry.Header.Set("Content-Type", "application/json")
		recDry := httptest.NewRecorder()
		r.ServeHTTP(recDry, reqDry)
		require.Equal(t, http.StatusOK, recDry.Code)
		var dryResp dto.UndoResponse
		require.NoError(t, json.NewDecoder(recDry.Body).Decode(&dryResp))
		assert.True(t, dryResp.DryRun)
		assert.Equal(t, "ORD-LOCK", dryResp.OrderID)
		assert.Zero(t, dryResp.TransactionsRestored)
		assert.False(t, dryResp.LocalStateReset)
		assert.Equal(t, "ORD-LOCK", dryResp.Plan.OrderID)
		assert.Len(t, dryResp.Plan.Actions, 1)
		assert.Empty(t, txSvc.calls)
		processed, err := repo.IsProcessed("ORD-LOCK")
		require.NoError(t, err)
		assert.True(t, processed)

		// Release lock -> live POST /api/undo succeeds 200 and resets local state.
		extLock.Release()
		reqApply := httptest.NewRequest(http.MethodPost, "/api/undo", strings.NewReader(`{"order_id":"ORD-LOCK"}`))
		reqApply.Header.Set("Content-Type", "application/json")
		recApply := httptest.NewRecorder()
		r.ServeHTTP(recApply, reqApply)
		require.Equal(t, http.StatusOK, recApply.Code)
		var applyResp dto.UndoResponse
		require.NoError(t, json.NewDecoder(recApply.Body).Decode(&applyResp))
		assert.False(t, applyResp.DryRun)
		assert.Equal(t, "ORD-LOCK", applyResp.OrderID)
		assert.Equal(t, 1, applyResp.TransactionsRestored)
		assert.Equal(t, 1, applyResp.TransactionsUnsplit)
		assert.True(t, applyResp.LocalStateReset)
		assert.Equal(t, "ORD-LOCK", applyResp.Plan.OrderID)
		processed, err = repo.IsProcessed("ORD-LOCK")
		require.NoError(t, err)
		assert.False(t, processed)

		// Second live POST /api/undo -> 409 order_already_reverted.
		reqAgain := httptest.NewRequest(http.MethodPost, "/api/undo", strings.NewReader(`{"order_id":"ORD-LOCK"}`))
		reqAgain.Header.Set("Content-Type", "application/json")
		recAgain := httptest.NewRecorder()
		r.ServeHTTP(recAgain, reqAgain)
		require.Equal(t, http.StatusConflict, recAgain.Code)
		var againErr dto.APIError
		require.NoError(t, json.NewDecoder(recAgain.Body).Decode(&againErr))
		assert.Equal(t, dto.ErrCodeOrderAlreadyReverted, againErr.Code)
	})

	t.Run("in-process mutex blocks concurrent live undo on :memory: DB through Apply UpdateSplits with 409 undo_conflict", func(t *testing.T) {
		repo := storage.NewMockRepository()
		seedUndoSplitOrder(t, repo, "ORD-MEM", "costco", "TXN-M1", now)

		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseWorker := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseWorker()
		txSvc := &stubUndoTxService{
			txns: map[string]*monarch.Transaction{
				"TXN-M1": {ID: "TXN-M1", Amount: -45.00, Date: monarch.Date{Time: now}},
			},
			splits: map[string][]*monarch.TransactionSplit{
				"TXN-M1": {{ID: "sp-1", Amount: -45.00}},
			},
			unsplitHook: func(ctx context.Context, _ string) error {
				select {
				case entered <- struct{}{}:
				default:
				}
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		}
		mClient := &monarch.Client{Transactions: txSvc, Tags: &stubUndoTagService{}}
		cfg := &config.Config{Storage: config.StorageConfig{DatabasePath: ":memory:"}}
		h := NewUndoHandler(repo, cfg, func() (*monarch.Client, error) { return mClient, nil }, slog.New(slog.DiscardHandler))
		r := newUndoTestRouter(h)

		done := make(chan int, 1)
		go func() {
			req1 := httptest.NewRequest(http.MethodPost, "/api/undo", strings.NewReader(`{"order_id":"ORD-MEM"}`))
			req1.Header.Set("Content-Type", "application/json")
			rec1 := httptest.NewRecorder()
			r.ServeHTTP(rec1, req1)
			done <- rec1.Code
		}()

		<-entered

		req2 := httptest.NewRequest(http.MethodPost, "/api/undo", strings.NewReader(`{"order_id":"ORD-MEM"}`))
		req2.Header.Set("Content-Type", "application/json")
		rec2 := httptest.NewRecorder()
		r.ServeHTTP(rec2, req2)
		require.Equal(t, http.StatusConflict, rec2.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec2.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeUndoConflict, apiErr.Code)
		assert.Contains(t, apiErr.Message, "serve:undo")

		releaseWorker()
		assert.Equal(t, http.StatusOK, <-done)
	})

	t.Run("holds both mutex and procguard file lock through Apply UpdateSplits and releases on completion", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "apply_lock.db")
		repo := storage.NewMockRepository()
		seedUndoSplitOrder(t, repo, "ORD-APPLY-LOCK", "costco", "TXN-AL1", now)

		inApply := make(chan struct{}, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseWorker := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseWorker()

		txSvc := &stubUndoTxService{
			txns: map[string]*monarch.Transaction{
				"TXN-AL1": {ID: "TXN-AL1", Amount: -45.00, Date: monarch.Date{Time: now}},
			},
			splits: map[string][]*monarch.TransactionSplit{
				"TXN-AL1": {{ID: "sp-1", Amount: -45.00}},
			},
			unsplitHook: func(ctx context.Context, _ string) error {
				select {
				case inApply <- struct{}{}:
				default:
				}
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		}
		mClient := &monarch.Client{Transactions: txSvc, Tags: &stubUndoTagService{}}
		cfg := &config.Config{Storage: config.StorageConfig{DatabasePath: dbPath}}
		h := NewUndoHandler(repo, cfg, func() (*monarch.Client, error) { return mClient, nil }, slog.New(slog.DiscardHandler))
		r := newUndoTestRouter(h)

		done := make(chan int, 1)
		go func() {
			req1 := httptest.NewRequest(http.MethodPost, "/api/undo", strings.NewReader(`{"order_id":"ORD-APPLY-LOCK"}`))
			req1.Header.Set("Content-Type", "application/json")
			rec1 := httptest.NewRecorder()
			r.ServeHTTP(rec1, req1)
			done <- rec1.Code
		}()

		<-inApply

		// 1. Concurrent HTTP live undo fails with 409 undo_conflict while Apply is in flight.
		req2 := httptest.NewRequest(http.MethodPost, "/api/undo", strings.NewReader(`{"order_id":"ORD-APPLY-LOCK"}`))
		req2.Header.Set("Content-Type", "application/json")
		rec2 := httptest.NewRecorder()
		r.ServeHTTP(rec2, req2)
		require.Equal(t, http.StatusConflict, rec2.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec2.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeUndoConflict, apiErr.Code)

		// 2. Separate cross-process procguard acquisition fails with ErrLocked naming "serve:undo".
		_, lockErr := procguard.TryAcquire(dbPath, "walmart")
		require.ErrorIs(t, lockErr, procguard.ErrLocked)
		assert.Contains(t, lockErr.Error(), "serve:undo")

		// 3. Releasing Apply lets the first request finish 200 and releases the file lock.
		releaseWorker()
		assert.Equal(t, http.StatusOK, <-done)

		afterLock, err := procguard.TryAcquire(dbPath, "walmart")
		require.NoError(t, err, "procguard lock must be released after Apply completes")
		afterLock.Release()
	})

	t.Run("Monarch Apply failure returns 502 and leaves local record processed", func(t *testing.T) {
		repo := storage.NewMockRepository()
		seedUndoSplitOrder(t, repo, "ORD-FAIL-APPLY", "costco", "TXN-F1", now)

		txSvc := &stubUndoTxService{
			txns: map[string]*monarch.Transaction{
				"TXN-F1": {ID: "TXN-F1", Amount: -45.00, Date: monarch.Date{Time: now}},
			},
			splits:     map[string][]*monarch.TransactionSplit{"TXN-F1": {{ID: "sp-1"}}},
			unsplitErr: errors.New("monarch 500 internal error with secret=xyz"),
		}
		mClient := &monarch.Client{Transactions: txSvc, Tags: &stubUndoTagService{}}
		h := NewUndoHandler(repo, nil, func() (*monarch.Client, error) { return mClient, nil }, slog.New(slog.DiscardHandler))
		r := newUndoTestRouter(h)

		req := httptest.NewRequest(http.MethodPost, "/api/undo", strings.NewReader(`{"order_id":"ORD-FAIL-APPLY"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadGateway, rec.Code)
		assert.NotContains(t, rec.Body.String(), "secret=xyz")
		processed, err := repo.IsProcessed("ORD-FAIL-APPLY")
		require.NoError(t, err)
		assert.True(t, processed, "local record must remain processed when Monarch write fails")
	})

	t.Run("enforces bounded request timeout on slow Monarch call", func(t *testing.T) {
		repo := storage.NewMockRepository()
		seedUndoSplitOrder(t, repo, "ORD-SLOW", "costco", "TXN-S1", now)

		txSvc := &stubUndoTxService{
			txns: map[string]*monarch.Transaction{"TXN-S1": {ID: "TXN-S1"}},
			getHook: func(ctx context.Context, _ string) error {
				<-ctx.Done()
				return ctx.Err()
			},
		}
		mClient := &monarch.Client{Transactions: txSvc, Tags: &stubUndoTagService{}}
		h := NewUndoHandler(repo, nil, func() (*monarch.Client, error) { return mClient, nil }, slog.New(slog.DiscardHandler))
		h.timeout = 40 * time.Millisecond
		r := newUndoTestRouter(h)

		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/undo/plan?order_id=ORD-SLOW", nil))
		assert.Equal(t, http.StatusBadGateway, rec.Code)
		var apiErr dto.APIError
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&apiErr))
		assert.Equal(t, dto.ErrCodeBadGateway, apiErr.Code)

		// Verify client-side Monarch auth error from provider is mapped to 502 monarch_auth_failed.
		hProvAuth := NewUndoHandler(repo, nil, func() (*monarch.Client, error) {
			return nil, clients.ErrMonarchAuth
		}, slog.New(slog.DiscardHandler))
		recAuth := httptest.NewRecorder()
		reqAuth := httptest.NewRequest(http.MethodPost, "/api/undo", bytes.NewBufferString(`{"order_id":"ORD-SLOW","dry_run":true}`))
		reqAuth.Header.Set("Content-Type", "application/json")
		newUndoTestRouter(hProvAuth).ServeHTTP(recAuth, reqAuth)
		assert.Equal(t, http.StatusBadGateway, recAuth.Code)
		var authErr dto.APIError
		require.NoError(t, json.NewDecoder(recAuth.Body).Decode(&authErr))
		assert.Equal(t, dto.ErrCodeMonarchAuthFailed, authErr.Code)
	})
}
